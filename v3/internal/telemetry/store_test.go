package telemetry

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"df3/internal/book"
	"df3/internal/telemetry/meter"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func testStorePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "private", "telemetry.db")
}

func openTestStore(t *testing.T, gen string) (*Store, string) {
	t.Helper()
	p := testStorePath(t)
	s, err := OpenStore(p, gen)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, p
}

func testSample(machine string, at int64) meter.Sample {
	hb := at - 100
	if hb < 0 {
		hb = 0
	}
	return meter.Sample{
		Machine: machine, Role: "worker", At: at, Heartbeat: hb, Online: true,
		Total: 4096, Free: 2048, CPU: 25, Load: 1.5, Disk: 40, Other: 5,
		Runs: map[string]meter.Usage{"run-a": {CPU: 10, MiB: 128}},
	}
}

func intPtr(v int) *int { return &v }

func mustMeta(t *testing.T, s *Store) Meta {
	t.Helper()
	m, err := s.Meta(context.Background())
	if err != nil {
		t.Fatalf("Meta: %v", err)
	}
	return m
}

func mustCounts(t *testing.T, s *Store) map[string]int64 {
	t.Helper()
	var out map[string]int64
	if err := s.Snapshot(context.Background(), func(sn *Snapshot) error {
		var err error
		out, err = sn.Counts()
		return err
	}); err != nil {
		t.Fatalf("Snapshot counts: %v", err)
	}
	return out
}

func TestStoreSchemaPragmasAndReadOnly(t *testing.T) {
	s, p := openTestStore(t, "gen-1")
	dir := filepath.Dir(p)
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
		t.Fatalf("dir mode: %v %v", st, err)
	}
	if st, err := os.Lstat(p); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("db mode: %v %v", st, err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if st, err := os.Lstat(p + suffix); err == nil && st.Mode().Perm() != 0600 {
			t.Fatalf("sidecar %s mode %o", suffix, st.Mode().Perm())
		}
	}

	meta := mustMeta(t, s)
	if meta.Generation != "gen-1" || meta.Revision != 0 || meta.Lost != 0 || meta.MaintenanceMs != 0 {
		t.Fatalf("meta=%+v", meta)
	}
	counts := mustCounts(t, s)
	for _, table := range []string{"samples", "heartbeats", "subscriptions", "lease_heartbeats", "reconcile_ticks", "quota_snapshots"} {
		if counts[table] != 0 {
			t.Fatalf("table %s count=%d", table, counts[table])
		}
	}

	raw, err := sql.Open("sqlite", storeURI(p, "mode=ro&vfs=unix"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	pragmas := map[string]int{"page_size": 4096, "auto_vacuum": 2, "user_version": 1}
	for name, want := range pragmas {
		var got int
		if err := raw.QueryRow("PRAGMA " + name).Scan(&got); err != nil {
			t.Fatalf("pragma %s: %v", name, err)
		}
		if got != want {
			t.Fatalf("pragma %s=%d want %d", name, got, want)
		}
	}
	var mode string
	if err := raw.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode=%q err=%v", mode, err)
	}
	rows, err := raw.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT GLOB 'sqlite_*' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	rows.Close()
	wantNames := []string{"heartbeats", "lease_heartbeats", "quota_snapshots", "reconcile_ticks", "samples", "subscriptions", "telemetry_meta"}
	if strings.Join(names, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("tables=%v want %v", names, wantNames)
	}

	ro, err := OpenStoreReadOnly(p, "gen-1")
	if err != nil {
		t.Fatalf("OpenStoreReadOnly: %v", err)
	}
	defer ro.Close()
	if got := mustMeta(t, ro).Generation; got != "gen-1" {
		t.Fatalf("ro generation=%q", got)
	}
	if err := ro.PutSample(context.Background(), testSample("h1", 1000)); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only write err=%v", err)
	}
	if _, err := OpenStoreReadOnly(p, "other"); !errors.Is(err, ErrGeneration) {
		t.Fatalf("ro generation mismatch err=%v", err)
	}
	if _, err := OpenStore(p, "other"); !errors.Is(err, ErrGeneration) {
		t.Fatalf("writer generation mismatch err=%v", err)
	}
	if got := mustMeta(t, s).Revision; got != 0 {
		t.Fatalf("revision changed on generation mismatch: %d", got)
	}
}

func TestStorePinnedWriterPragmas(t *testing.T) {
	s, p := openTestStore(t, "gen-pinned")
	ctx := context.Background()
	// An unpinned pool would replace the session after every operation.
	s.writer.pool.SetMaxIdleConns(0)
	s.writer.pool.SetConnMaxLifetime(time.Nanosecond)
	if err := s.AddHeartbeat(ctx, "p1", 10); err != nil {
		t.Fatal(err)
	}
	if err := verifyWriterPragmas(s.writer); err != nil {
		t.Fatal(err)
	}
	if err := s.writer.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("discard writer: %v", err)
	}
	if err := s.AddHeartbeat(ctx, "p1", 20); !errors.Is(err, ErrClosed) {
		t.Fatalf("lost connection silently replaced: %v", err)
	}
	if err := s.Close(); !errors.Is(err, ErrClosed) {
		t.Fatalf("close discarded writer: %v", err)
	}
	reopened, err := OpenStore(p, "gen-pinned")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := verifyWriterPragmas(reopened.writer); err != nil {
		t.Fatal(err)
	}
	if got := mustMeta(t, reopened).Revision; got != 1 {
		t.Fatalf("revision=%d after discarded writer", got)
	}
}

func TestStoreRejectsUnsafePathsAndSchema(t *testing.T) {
	t.Run("lstat_failure", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "private", strings.Repeat("a", 256))
		if s, err := OpenStore(path, "g"); s != nil || !errors.Is(err, unix.ENAMETOOLONG) {
			t.Fatalf("overlong filename: store=%v err=%v", s, err)
		}
	})
	t.Run("symlink_ancestor", func(t *testing.T) {
		root := t.TempDir()
		real, link := filepath.Join(root, "real"), filepath.Join(root, "alias")
		if err := os.Mkdir(real, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		viaLink := filepath.Join(link, "nested", "private", "telemetry.db")
		if _, err := OpenStore(viaLink, "g"); err == nil {
			t.Fatal("created a store through a symlink ancestor")
		}
		if _, err := os.Lstat(filepath.Join(real, "nested")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("created nested directory: %v", err)
		}
		path := filepath.Join(real, "nested", "private", "telemetry.db")
		s, err := OpenStore(path, "g")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(viaLink, "g"); err == nil {
			t.Fatal("opened writer through ancestor symlink")
		}
		if _, err := OpenStoreReadOnly(viaLink, "g"); err == nil {
			t.Fatal("opened reader through ancestor symlink")
		}
		if _, err := QuarantineStore(viaLink); err == nil {
			t.Fatal("quarantined through ancestor symlink")
		}
		if _, err := RecoverStore(viaLink, "new"); err == nil {
			t.Fatal("recovered through ancestor symlink")
		}
		if err := checkStoreIdentity(path, s.fileID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("sqlite_non_internal_object", func(t *testing.T) {
		s, p := openTestStore(t, "g")
		if _, err := s.writer.ExecContext(context.Background(), `CREATE TABLE sqliteX(x INTEGER)`); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(p, "g"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("writer accepted sqliteX: %v", err)
		}
		if _, err := OpenStoreReadOnly(p, "g"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("reader accepted sqliteX: %v", err)
		}
	})
	t.Run("dir_permissions", func(t *testing.T) {
		base := t.TempDir()
		dir := filepath.Join(base, "open")
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(filepath.Join(dir, "telemetry.db"), "g"); err == nil {
			t.Fatal("expected non-private dir rejection")
		}
	})
	t.Run("symlink_dir", func(t *testing.T) {
		base := t.TempDir()
		real := filepath.Join(base, "real")
		if err := os.Mkdir(real, 0700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(base, "link")
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(filepath.Join(link, "telemetry.db"), "g"); err == nil {
			t.Fatal("expected symlink dir rejection")
		}
	})
	t.Run("symlink_file", func(t *testing.T) {
		base := t.TempDir()
		dir := filepath.Join(base, "private")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(base, "target.db")
		if err := os.WriteFile(target, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "telemetry.db")); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(filepath.Join(dir, "telemetry.db"), "g"); err == nil {
			t.Fatal("expected symlink file rejection")
		}
	})
	t.Run("file_permissions_and_hardlink", func(t *testing.T) {
		base := t.TempDir()
		dir := filepath.Join(base, "private")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "telemetry.db")
		if err := os.WriteFile(p, []byte("not-a-db"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(p, "g"); err == nil {
			t.Fatal("expected non-0600 rejection")
		}
		if err := os.Chmod(p, 0600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "hard.db")
		if err := os.Link(p, link); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(p, "g"); err == nil {
			t.Fatal("expected hardlink rejection")
		}
	})
	t.Run("sidecar_symlink", func(t *testing.T) {
		s, p := openTestStore(t, "g")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "x")
		if err := os.WriteFile(target, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p+"-wal"); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(p, "g"); err == nil {
			t.Fatal("expected symlink sidecar rejection")
		}
	})
	t.Run("extra_object_and_no_repair", func(t *testing.T) {
		s, p := openTestStore(t, "g")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", storeURI(p, "mode=rw&vfs=unix"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE extra(x INTEGER)`); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if _, err := OpenStore(p, "g"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("expected corrupt schema, got %v", err)
		}
		// The damaged object must remain untouched (no silent repair).
		db, err = sql.Open("sqlite", storeURI(p, "mode=ro&vfs=unix"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var name string
		if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='extra'`).Scan(&name); err != nil || name != "extra" {
			t.Fatalf("repair mutated schema: name=%q err=%v", name, err)
		}
	})
	t.Run("altered_table_definition", func(t *testing.T) {
		s, p := openTestStore(t, "g")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", storeURI(p, "mode=rw&vfs=unix"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DROP TABLE subscriptions; CREATE TABLE subscriptions(seat TEXT PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if _, err := OpenStore(p, "g"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("expected altered schema rejection, got %v", err)
		}
	})
	t.Run("wrong_user_version", func(t *testing.T) {
		s, p := openTestStore(t, "g")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", storeURI(p, "mode=rw&vfs=unix"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`PRAGMA user_version=2`); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if _, err := OpenStore(p, "g"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("expected schema version rejection, got %v", err)
		}
	})
	t.Run("corrupt_bytes", func(t *testing.T) {
		s, p := openTestStore(t, "g")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("garbage-not-sqlite"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(p, "g"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("expected corrupt bytes rejection, got %v", err)
		}
		if _, err := OpenStoreReadOnly(p, "g"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("expected read-only corrupt bytes rejection, got %v", err)
		}
	})
	t.Run("altered_journal_mode", func(t *testing.T) {
		s, p := openTestStore(t, "g")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", storeURI(p, "mode=rw&vfs=unix"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`PRAGMA journal_mode=DELETE`); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if _, err := OpenStore(p, "g"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("expected journal-mode rejection, got %v", err)
		}
	})
}

func TestStoreValidationAndNoSideEffects(t *testing.T) {
	s, _ := openTestStore(t, "gen-validation")
	base := floorBucket(int64(1_750_000_000_000))

	badSamples := []meter.Sample{
		func() meter.Sample { v := testSample("bad machine", base+1000); return v }(),
		func() meter.Sample { v := testSample("h1", -1); return v }(),
		func() meter.Sample { v := testSample("h1", base+1000); v.Free = v.Total + 1; return v }(),
		func() meter.Sample { v := testSample("h1", base+1000); v.Total = 0; return v }(),
		func() meter.Sample { v := testSample("h1", base+1000); v.CPU = 101; return v }(),
		func() meter.Sample { v := testSample("h1", base+1000); v.CPU = math.NaN(); return v }(),
		func() meter.Sample { v := testSample("h1", base+1000); v.Other = v.CPU + 1; return v }(),
		func() meter.Sample { v := testSample("h1", base+1000); v.Load = -1; return v }(),
		func() meter.Sample { v := testSample("h1", base+1000); v.Disk = math.Inf(1); return v }(),
		func() meter.Sample { v := testSample("h1", base+1000); v.Role = "bad role"; return v }(),
		func() meter.Sample {
			v := testSample("h1", base+1000)
			v.Runs = map[string]meter.Usage{}
			for i := 0; i < storeMaxRuns+1; i++ {
				v.Runs[fmt.Sprintf("r%d", i)] = meter.Usage{CPU: 1, MiB: 1}
			}
			return v
		}(),
		func() meter.Sample {
			v := testSample("h1", base+1000)
			v.Runs = map[string]meter.Usage{"bad id": {CPU: 1, MiB: 1}}
			return v
		}(),
		func() meter.Sample {
			v := testSample("h1", base+1000)
			v.Runs = map[string]meter.Usage{"r": {CPU: 101, MiB: 1}}
			return v
		}(),
	}
	for i, v := range badSamples {
		if err := s.PutSample(context.Background(), v); !errors.Is(err, ErrInvalid) {
			t.Fatalf("bad sample %d err=%v", i, err)
		}
	}
	ctx := context.Background()
	if err := s.PutSamples(ctx, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty batch err=%v", err)
	}
	batch := make([]meter.Sample, storeMaxBatch+1)
	for i := range batch {
		batch[i] = testSample("h1", base+int64(i+1)*1000)
	}
	if err := s.PutSamples(ctx, batch); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversize batch err=%v", err)
	}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"heartbeat_bad_project", s.AddHeartbeat(ctx, "bad project", base+10)},
		{"heartbeat_negative_at", s.AddHeartbeat(ctx, "p1", -1)},
		{"heartbeat_zero_n", s.AddHeartbeatN(ctx, "p1", base+10, 0)},
		{"lease_bad_ref", s.AddLeaseHeartbeat(ctx, "token-not-digest", base+10)},
		{"lease_upper_ref", s.AddLeaseHeartbeat(ctx, strings.Repeat("A", 64), base+10)},
		{"reconcile_negative_live", s.AddReconcileTick(ctx, "p1", base+10, -1)},
		{"subscription_seat", s.PutSubscription(ctx, "../seat", base+10, intPtr(50), "observed", make([]byte, 32))},
		{"subscription_status", s.PutSubscription(ctx, "pi/model", base+10, intPtr(50), "bad status", make([]byte, 32))},
		{"subscription_mac", s.PutSubscription(ctx, "pi/model", base+10, intPtr(50), "observed", make([]byte, 16))},
		{"subscription_remaining", s.PutSubscription(ctx, "pi/model", base+10, intPtr(101), "observed", make([]byte, 32))},
		{"quota_remaining", s.PutQuotaSnapshot(ctx, "pi/model", base+10, intPtr(-1), "observed")},
		{"quota_status", s.PutQuotaSnapshot(ctx, "pi/model", base+10, intPtr(1), "bad status")},
	} {
		if !errors.Is(tc.err, ErrInvalid) {
			t.Fatalf("%s err=%v", tc.name, tc.err)
		}
	}
	meta := mustMeta(t, s)
	if meta.Revision != 0 || meta.Lost != 0 {
		t.Fatalf("invalid inputs mutated metadata: %+v", meta)
	}
	counts := mustCounts(t, s)
	for table, n := range counts {
		if n != 0 {
			t.Fatalf("invalid inputs wrote %s=%d", table, n)
		}
	}
}

func TestStoreWritesCoalesceAndRevision(t *testing.T) {
	s, _ := openTestStore(t, "gen-writes")
	ctx := context.Background()
	base := floorBucket(int64(1_750_000_000_000))
	revision := int64(0)
	expectRev := func(want int64) {
		t.Helper()
		if got := mustMeta(t, s).Revision; got != want {
			t.Fatalf("revision=%d want %d", got, want)
		}
	}

	// Raw samples keep step_ms=0,bucket_ms=At and canonical run detail.
	v := testSample("h1", base+1000)
	if err := s.PutSample(ctx, v); err != nil {
		t.Fatal(err)
	}
	revision++
	expectRev(revision)
	batch := []meter.Sample{
		testSample("h1", base+2000),
		testSample("h1", base+3000),
		testSample("h2", base+2000),
	}
	if err := s.PutSamples(ctx, batch); err != nil {
		t.Fatal(err)
	}
	revision++
	expectRev(revision)
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		rows, err := sn.SamplesBetween("h1", base, base+10_000)
		if err != nil {
			return err
		}
		if len(rows) != 3 || rows[0].StepMs != 0 || rows[0].BucketMs != base+1000 || rows[0].N != 1 || !rows[0].Online {
			t.Fatalf("rows=%+v", rows)
		}
		var runs map[string]meter.Usage
		if err := json.Unmarshal(rows[0].RunsJSON, &runs); err != nil || runs["run-a"].MiB != 128 {
			t.Fatalf("runs=%v err=%v", runs, err)
		}
		if _, err := sn.SamplesBetween("bad machine", 0, 1); !errors.Is(err, ErrInvalid) {
			t.Fatalf("bad query err=%v", err)
		}
		if _, err := sn.SamplesBetween("h1", 10, 5); !errors.Is(err, ErrInvalid) {
			t.Fatalf("bad range err=%v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Duplicate / out-of-order raw samples reject without revision movement.
	if err := s.PutSample(ctx, v); !errors.Is(err, ErrDuplicate) || !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate sample err=%v", err)
	}
	if err := s.PutSample(ctx, testSample("h1", base+1500)); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("older sample err=%v", err)
	}
	expectRev(revision)

	// Atomic batch: first sample for h1 would succeed, then h2 duplicate fails.
	if err := s.PutSample(ctx, testSample("h2", base+5000)); err != nil {
		t.Fatal(err)
	}
	revision++
	badBatch := []meter.Sample{
		testSample("h1", base+6000),
		testSample("h2", base+4500),
	}
	if err := s.PutSamples(ctx, badBatch); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("atomic batch err=%v", err)
	}
	expectRev(revision)
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		rows, err := sn.SamplesBetween("h1", base+6000, base+6000)
		if err != nil {
			return err
		}
		if len(rows) != 0 {
			t.Fatalf("partial batch committed: %+v", rows)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Heartbeats coalesce per 5-minute UTC floor; latest actual observation
	// moves at_ms while n sums.
	if err := s.AddHeartbeat(ctx, "p1", base+10); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.AddHeartbeat(ctx, "p1", base+250); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.AddHeartbeatN(ctx, "p1", base+StoreBucketMs+5, 3); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.AddHeartbeat(ctx, "p1", base+200); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("stale heartbeat err=%v", err)
	}
	expectRev(revision)

	// Lease heartbeats key opaque grant digests.
	ref := strings.Repeat("ab", 32)
	if err := s.AddLeaseHeartbeat(ctx, ref, base+10); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.AddLeaseHeartbeat(ctx, ref, base+20); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.AddLeaseHeartbeat(ctx, strings.Repeat("0", 63), base+30); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad lease ref err=%v", err)
	}
	expectRev(revision)

	// Reconcile ticks keep the bucket peak live count.
	if err := s.AddReconcileTick(ctx, "p1", base+10, 1); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.AddReconcileTick(ctx, "p1", base+20, 0); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.AddReconcileTick(ctx, "p1", base+30, 3); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.AddReconcileTick(ctx, "p1", base+15, 1); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("stale reconcile err=%v", err)
	}
	expectRev(revision)

	// Latest-only subscriptions reject stale duplicates.
	macA := bytes.Repeat([]byte{7}, 32)
	macB := bytes.Repeat([]byte{8}, 32)
	if err := s.PutSubscription(ctx, "pi/model-x", base+10, intPtr(80), "observed", macA); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.PutSubscription(ctx, "pi/model-x", base+20, intPtr(50), "QUOTA_UNAVAILABLE", macB); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.PutSubscription(ctx, "pi/model-x", base+20, intPtr(50), "QUOTA_UNAVAILABLE", macB); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate subscription err=%v", err)
	}
	if err := s.PutSubscription(ctx, "agy/neon", base+10, nil, "observed", macA); err != nil {
		t.Fatal(err)
	}
	revision++
	expectRev(revision)

	// Quota snapshots coalesce last value within a bucket.
	if err := s.PutQuotaSnapshot(ctx, "pi/model-x", base+10, intPtr(90), "observed"); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.PutQuota(ctx, "pi/model-x", base+250, intPtr(70), "QUOTA_UNAVAILABLE"); err != nil {
		t.Fatal(err)
	}
	revision++
	if err := s.PutQuotaSnapshot(ctx, "pi/model-x", base+200, intPtr(60), "observed"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("stale quota err=%v", err)
	}
	if err := s.PutQuotaSnapshot(ctx, "pi/model-x", base+StoreBucketMs+10, intPtr(30), "observed"); err != nil {
		t.Fatal(err)
	}
	revision++
	expectRev(revision)

	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		hb, err := sn.Heartbeats()
		if err != nil {
			return err
		}
		if len(hb) != 2 || hb[0].BucketMs != base || hb[0].N != 2 || hb[0].AtMs != base+250 || hb[1].N != 3 {
			t.Fatalf("heartbeats=%+v", hb)
		}
		lh, err := sn.LeaseHeartbeats()
		if err != nil {
			return err
		}
		if len(lh) != 1 || lh[0].N != 2 || lh[0].AtMs != base+20 {
			t.Fatalf("lease heartbeats=%+v", lh)
		}
		rt, err := sn.ReconcileTicks()
		if err != nil {
			return err
		}
		if len(rt) != 1 || rt[0].N != 3 || rt[0].Live != 3 || rt[0].AtMs != base+30 {
			t.Fatalf("reconcile=%+v", rt)
		}
		subs, err := sn.Subscriptions()
		if err != nil {
			return err
		}
		if len(subs) != 2 || subs[0].Seat != "agy/neon" || subs[0].Remaining != nil ||
			subs[1].Status != "QUOTA_UNAVAILABLE" || subs[1].Remaining == nil || *subs[1].Remaining != 50 || !bytes.Equal(subs[1].MAC, macB) {
			t.Fatalf("subscriptions=%+v", subs)
		}
		q, err := sn.QuotaSnapshots()
		if err != nil {
			return err
		}
		if len(q) != 2 || q[0].BucketMs != base || q[0].AtMs != base+250 || q[0].Remaining == nil || *q[0].Remaining != 70 ||
			q[1].BucketMs != base+StoreBucketMs || *q[1].Remaining != 30 {
			t.Fatalf("quota=%+v", q)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoreRejectsGenerationSwapInPlace(t *testing.T) {
	s, p := openTestStore(t, "old")
	ctx := context.Background()
	s.maxTotalBytes = 1
	if err := s.AddHeartbeatN(ctx, "p1", 10, 7); !errors.Is(err, ErrFull) {
		t.Fatalf("expected pending gap: %v", err)
	}
	s.maxTotalBytes = StoreMaxTotalBytes
	db, err := sql.Open("sqlite", storeURI(p, "mode=rw&vfs=unix"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE telemetry_meta SET generation='new' WHERE singleton=1`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSample(ctx, testSample("h1", 1000)); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale write: %v", err)
	}
	if err := s.Maintain(ctx); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale maintenance: %v", err)
	}
	if err := s.Close(); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale close/backfill: %v", err)
	}
	if _, err := s.Quarantine(); !errors.Is(err, ErrGeneration) {
		t.Fatalf("quarantine of swapped generation: %v", err)
	}
	fresh, err := OpenStoreReadOnly(p, "new")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if m := mustMeta(t, fresh); m != (Meta{Generation: "new"}) || mustCounts(t, fresh)["samples"] != 0 {
		t.Fatalf("stale mutation committed: %+v", m)
	}
}

func TestStoreFailedAggregateMergeRollsBack(t *testing.T) {
	s, _ := openTestStore(t, "merge")
	ctx := context.Background()
	now := floorBucket(1_750_000_000_000)
	s.now = func() time.Time { return time.UnixMilli(now) }
	at := now - StoreRawRetentionMs - StoreBucketMs
	if err := s.PutSample(ctx, testSample("h1", at)); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSample(ctx, testSample("h1", at+1000)); err != nil {
		t.Fatal(err)
	}
	before := mustMeta(t, s)
	// TEMP keeps the fault injection local to the pinned connection.
	if _, err := s.writer.ExecContext(ctx, `CREATE TEMP TRIGGER fail_merge BEFORE UPDATE OF n ON main.samples
		WHEN OLD.step_ms=300000 BEGIN SELECT RAISE(ABORT, 'forced aggregate failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(ctx); err == nil || !strings.Contains(err.Error(), "forced aggregate failure") {
		t.Fatalf("aggregate update error lost: %v", err)
	}
	if got := mustMeta(t, s); got != before {
		t.Fatalf("failed merge advanced meta: %+v -> %+v", before, got)
	}
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		rows, err := sn.Samples()
		if err != nil {
			return err
		}
		if len(rows) != 2 || rows[0].StepMs != 0 || rows[0].AtMs != at+1000 || rows[1].StepMs != StoreBucketMs || rows[1].AtMs != at || rows[1].N != 1 {
			t.Fatalf("failed merge changed inputs: %+v", rows)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoreCompactionRetentionAndShedding(t *testing.T) {
	ctx := context.Background()
	hour := int64(60 * 60 * 1000)
	day := int64(24 * hour)
	base := floorBucket(int64(1_750_000_000_000))
	nowMs := base
	clock := func() time.Time { return time.UnixMilli(nowMs) }
	p := testStorePath(t)
	s, err := OpenStoreWithOptions(p, StoreOptions{Generation: "gen-maint", Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	oldT1 := floorBucket(nowMs-25*hour) + 1000
	oldT2 := oldT1 + 60_000 // same 5-minute bucket
	newT := nowMs - 2*hour
	if floorBucket(oldT1) != floorBucket(oldT2) {
		t.Fatalf("test timestamps crossed bucket: %d %d", oldT1, oldT2)
	}
	v1 := testSample("h1", oldT1)
	v1.Total = 4000
	v1.CPU, v1.Load, v1.Disk, v1.Other, v1.Free = 20, 1, 30, 3, 1000
	v1.Online = true
	v2 := testSample("h1", oldT2)
	v2.Total = 4000
	v2.CPU, v2.Load, v2.Disk, v2.Other, v2.Free = 60, 3, 90, 7, 500
	v2.Online = false
	v2.Role = "worker-last"
	if err := s.PutSamples(ctx, []meter.Sample{v1, v2, testSample("h1", newT)}); err != nil {
		t.Fatal(err)
	}
	revBefore := mustMeta(t, s).Revision
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	revAfter := mustMeta(t, s).Revision
	if revAfter <= revBefore {
		t.Fatalf("maintenance commit did not advance revision: %d -> %d", revBefore, revAfter)
	}
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		rows, err := sn.Samples()
		if err != nil {
			return err
		}
		if len(rows) != 2 {
			t.Fatalf("want compacted+recent rows, got %+v", rows)
		}
		var compacted, raw *SampleRow
		for i := range rows {
			if rows[i].StepMs == StoreBucketMs {
				compacted = &rows[i]
			} else if rows[i].StepMs == 0 {
				raw = &rows[i]
			}
		}
		if compacted == nil || raw == nil {
			t.Fatalf("rows=%+v", rows)
		}
		if compacted.BucketMs != floorBucket(oldT1) || compacted.AtMs != oldT2 || compacted.N != 2 ||
			compacted.CPU != 40 || compacted.Load != 2 || compacted.Other != 5 ||
			compacted.Disk != 90 || compacted.FreeMiB != 500 ||
			compacted.TotalMiB != 4000 || compacted.Role != "worker-last" || compacted.Online ||
			string(compacted.RunsJSON) != "{}" {
			t.Fatalf("compacted=%+v", compacted)
		}
		if raw.AtMs != newT || raw.StepMs != 0 {
			t.Fatalf("recent raw=%+v", raw)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// An idle maintenance run must not create a revision.
	revIdle := mustMeta(t, s).Revision
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if got := mustMeta(t, s).Revision; got != revIdle {
		t.Fatalf("idle maintenance advanced revision %d -> %d", revIdle, got)
	}

	// TTL deletion across all six operational series older than 14 days.
	oldObs := nowMs - 15*day
	newObs := nowMs - 2*day
	ref := strings.Repeat("c", 64)
	mac := bytes.Repeat([]byte{1}, 32)
	if err := s.PutSample(ctx, testSample("h2", oldObs)); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSample(ctx, testSample("h2", newObs)); err != nil {
		t.Fatal(err)
	}
	for _, at := range []int64{oldObs, newObs} {
		if err := s.AddHeartbeat(ctx, "p-ret", at); err != nil {
			t.Fatal(err)
		}
		if err := s.AddLeaseHeartbeat(ctx, ref, at); err != nil {
			t.Fatal(err)
		}
		if err := s.AddReconcileTick(ctx, "p-ret", at, 1); err != nil {
			t.Fatal(err)
		}
		if err := s.PutQuotaSnapshot(ctx, "pi/model-z", at, intPtr(55), "observed"); err != nil {
			t.Fatal(err)
		}
		if err := s.PutSubscription(ctx, "agy/old", at, intPtr(44), "observed", mac); err != nil {
			t.Fatal(err)
		}
	}
	// A seat whose only observation is stale is deleted by TTL.
	if err := s.PutSubscription(ctx, "agy/stale", oldObs, intPtr(44), "observed", mac); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		counts, err := sn.Counts()
		if err != nil {
			return err
		}
		for table, n := range counts {
			want := int64(1)
			if table == "samples" {
				want = 3
			}
			if n != want {
				t.Fatalf("after TTL table %s has %d rows, want %d", table, n, want)
			}
		}
		oldRows, err := sn.SamplesBetween("h2", oldObs, oldObs)
		if err != nil {
			return err
		}
		if len(oldRows) != 0 {
			t.Fatalf("expired h2 sample retained: %+v", oldRows)
		}
		q, err := sn.QuotaSnapshots()
		if err != nil {
			return err
		}
		if len(q) != 1 || q[0].AtMs != newObs {
			t.Fatalf("quota TTL=%+v", q)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Compaction merges later raw observations for an existing compacted
	// bucket without losing weighted means or extrema.
	h3a := testSample("h3", oldT1)
	h3a.Total = 4000
	h3a.CPU, h3a.Load, h3a.Disk, h3a.Other, h3a.Free = 10, 1, 20, 2, 1500
	if err := s.PutSample(ctx, h3a); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	h3b := testSample("h3", oldT2)
	h3b.Total = 4000
	h3b.CPU, h3b.Load, h3b.Disk, h3b.Other, h3b.Free = 30, 3, 80, 6, 500
	if err := s.PutSample(ctx, h3b); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		rows, err := sn.SamplesBetween("h3", oldT1, oldT2)
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].StepMs != StoreBucketMs || rows[0].N != 2 ||
			rows[0].CPU != 20 || rows[0].Load != 2 || rows[0].Other != 4 ||
			rows[0].Disk != 80 || rows[0].FreeMiB != 500 || rows[0].AtMs != oldT2 {
			t.Fatalf("merged compacted rows=%+v", rows)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// High-water maintenance sheds optional per-run detail first.
	s2, err := OpenStoreWithOptions(testStorePath(t), StoreOptions{
		Generation: "gen-shed",
		Now:        func() time.Time { return time.UnixMilli(base) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.PutSamples(ctx, []meter.Sample{testSample("h9", base+1000), testSample("h9", base+2000)}); err != nil {
		t.Fatal(err)
	}
	s2.highWaterMain = 1 // force maintenance admission path
	if err := s2.PutSample(ctx, testSample("h9", base+3000)); err != nil {
		t.Fatal(err)
	}
	if err := s2.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s2.Snapshot(ctx, func(sn *Snapshot) error {
		rows, err := sn.Samples()
		if err != nil {
			return err
		}
		if len(rows) != 3 {
			t.Fatalf("rows=%+v", rows)
		}
		for _, r := range rows {
			if string(r.RunsJSON) != "{}" {
				t.Fatalf("run detail was not shed: %+v", r)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoreBoundedQuotaLostRecoveryAndAlerts(t *testing.T) {
	ctx := context.Background()
	p := testStorePath(t)
	var alerts []string
	s, err := OpenStoreWithOptions(p, StoreOptions{
		Generation: "gen-full",
		Alert:      func(code string) { alerts = append(alerts, code) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := floorBucket(int64(1_750_000_000_000))
	s.highWaterMain = 1 << 40 // disable automatic maintenance
	// Include the initialized schema and B-tree headroom, even while those
	// pages are still only in the WAL.
	s.maxMainBytes = 18 * StorePageSize

	var fullErr error
	written := 0
	at := base + 1000
	for i := 0; i < 2000; i++ {
		v := testSample("h1", at)
		v.Runs = map[string]meter.Usage{fmt.Sprintf("run-%d", i): {CPU: 1, MiB: 1}}
		at += 1000
		if err := s.PutSample(ctx, v); err != nil {
			fullErr = err
			break
		}
		written++
	}
	if !errors.Is(fullErr, ErrFull) {
		t.Fatalf("expected TELEMETRY_FULL, got %v after %d writes", fullErr, written)
	}
	if written == 0 {
		t.Fatal("expected some writes before full")
	}
	if s.FullAlerts() != 1 || len(alerts) != 1 || alerts[0] != "TELEMETRY_FULL" {
		t.Fatalf("alerts=%v count=%d", alerts, s.FullAlerts())
	}
	counts := mustCounts(t, s)
	if counts["samples"] != int64(written) {
		t.Fatalf("failed write leaked row: %v want %d", counts["samples"], written)
	}
	if m := mustMeta(t, s); m.Revision != int64(written) || m.Lost != 0 || s.pendingLost != 1 {
		t.Fatalf("refusal wrote metadata: %+v pending=%d", m, s.pendingLost)
	}
	s.maxMainBytes = StoreMaxMainBytes
	if err := s.PutSample(ctx, testSample("h1", at)); err != nil {
		t.Fatalf("post-recovery write: %v", err)
	}
	meta := mustMeta(t, s)
	if meta.Lost != 1 || meta.Revision != int64(written+1) || s.pendingLost != 0 {
		t.Fatalf("gap not backfilled atomically: %+v pending=%d", meta, s.pendingLost)
	}
	if got := mustCounts(t, s)["samples"]; got != int64(written+1) {
		t.Fatalf("samples=%d want %d", got, written+1)
	}
}

func heavySampleBatch(at int64, n int) []meter.Sample {
	runs := make(map[string]meter.Usage, storeMaxRuns)
	for i := 0; i < storeMaxRuns; i++ {
		runs[fmt.Sprintf("%064d", i)] = meter.Usage{CPU: 1, MiB: 128}
	}
	batch := make([]meter.Sample, n)
	for i := range batch {
		batch[i] = testSample("h1", at+int64(i))
		batch[i].Runs = runs
	}
	return batch
}

func TestStoreBatchAdmissionChargesPayload(t *testing.T) {
	ctx := context.Background()
	for _, limit := range []string{"main", "WAL", "total"} {
		t.Run(limit, func(t *testing.T) {
			s, _ := openTestStore(t, "payload")
			if err := s.Maintain(ctx); err != nil {
				t.Fatal(err)
			}
			main, _, shm, err := s.storeSizesLocked()
			if err != nil {
				t.Fatal(err)
			}
			// Enough for four small rows, but not four full run maps.
			switch limit {
			case "main":
				s.maxMainBytes = main + 26*StorePageSize
			case "WAL":
				s.maxWALBytes = 144 << 10
			case "total":
				s.maxTotalBytes = main + shm + 256<<10
			}
			batch := heavySampleBatch(1, 4)
			if err := s.PutSamples(ctx, batch); !errors.Is(err, ErrFull) {
				t.Fatalf("large payload: %v", err)
			}
			if m := mustMeta(t, s); m.Revision != 0 || m.Lost != 0 || s.pendingLost != 4 {
				t.Fatalf("refusal wrote metadata: %+v pending=%d", m, s.pendingLost)
			}
			for i := range batch {
				batch[i].Runs = nil
			}
			if err := s.PutSamples(ctx, batch); err != nil {
				t.Fatalf("small payload: %v", err)
			}
			if m := mustMeta(t, s); m.Revision != 1 || m.Lost != 4 {
				t.Fatalf("non-atomic gap recovery: %+v", m)
			}
		})
	}
}

func TestStorePinnedWALLargeBatchRecovery(t *testing.T) {
	s, _ := openTestStore(t, "wal-large")
	ctx := context.Background()
	at := s.now().UnixMilli()
	var committed int64
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		for i := 0; i < 16; i++ {
			err := s.PutSamples(ctx, heavySampleBatch(at, storeMaxBatch))
			_, wal, _, statErr := s.storeSizesLocked()
			if statErr != nil || wal > StoreMaxWALBytes {
				t.Fatalf("WAL excursion: %d, %v", wal, statErr)
			}
			if errors.Is(err, ErrFull) {
				if m := mustMeta(t, s); committed == 0 || m.Revision != committed || m.Lost != 0 || s.pendingLost != storeMaxBatch {
					t.Fatalf("batch refusal: %+v committed=%d pending=%d", m, committed, s.pendingLost)
				}
				return nil
			}
			if err != nil {
				return err
			}
			committed++
			at += storeMaxBatch
		}
		return errors.New("reader did not pin the WAL")
	}); err != nil {
		t.Fatal(err)
	}
	// With the snapshot released, the identical batch must fit without a
	// quota change. A stale WAL size must not permanently block admission.
	if err := s.PutSamples(ctx, heavySampleBatch(at, storeMaxBatch)); err != nil {
		t.Fatal(err)
	}
	if m := mustMeta(t, s); m.Revision != committed+1 || m.Lost != storeMaxBatch {
		t.Fatalf("batch recovery: %+v", m)
	}
}

func TestStoreStandaloneLossFlushRequiresAdmission(t *testing.T) {
	s, p := openTestStore(t, "flush")
	ctx := context.Background()
	s.maxTotalBytes = 1
	if err := s.AddHeartbeatN(ctx, "p1", 1, 8); !errors.Is(err, ErrFull) {
		t.Fatalf("refusal: %v", err)
	}
	if err := s.Maintain(ctx); !errors.Is(err, ErrFull) {
		t.Fatalf("maintenance flush skipped admission: %v", err)
	}
	if err := s.Close(); !errors.Is(err, ErrFull) {
		t.Fatalf("close flush skipped admission: %v", err)
	}
	fresh, err := OpenStore(p, "flush")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if m := mustMeta(t, fresh); m.Revision != 0 || m.Lost != 0 {
		t.Fatalf("unadmitted standalone flush: %+v", m)
	}
	fresh.maxTotalBytes = 1
	if err := fresh.AddHeartbeatN(ctx, "p1", 2, 9); !errors.Is(err, ErrFull) {
		t.Fatalf("refusal: %v", err)
	}
	fresh.maxTotalBytes = StoreMaxTotalBytes
	if err := fresh.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if m := mustMeta(t, fresh); m.Revision != 1 || m.Lost != 9 || fresh.pendingLost != 0 {
		t.Fatalf("admitted standalone flush: %+v pending=%d", m, fresh.pendingLost)
	}
}

func TestStorePinnedReaderWALAdmissionAndWeightedLoss(t *testing.T) {
	s, p := openTestStore(t, "wal")
	ctx := context.Background()
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenStoreReadOnly(p, "wal")
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	s.maxWALBytes = 160 << 10
	walSize := func() int64 {
		t.Helper()
		_, wal, _, err := s.storeSizesLocked()
		if err != nil || wal > s.maxWALBytes {
			t.Fatalf("wal=%d max=%d err=%v", wal, s.maxWALBytes, err)
		}
		return wal
	}
	var committed int64
	const lost = 8 + 1 + 11 + 13 + 17
	if err := ro.Snapshot(ctx, func(sn *Snapshot) error {
		before, err := sn.Meta()
		if err != nil {
			return err
		}
		if err := s.AddHeartbeat(ctx, "p1", 1); err != nil {
			return err
		}
		committed++
		if err := s.Maintain(ctx); !errors.Is(err, ErrBusy) {
			t.Fatalf("pinned TRUNCATE: %v", err)
		}
		// The same remaining budget can fit a single observation, not a batch.
		batch := make([]meter.Sample, 8)
		for i := range batch {
			batch[i] = testSample("h1", int64(i+1))
		}
		wal := walSize()
		if err := s.PutSamples(ctx, batch); !errors.Is(err, ErrFull) || walSize() != wal {
			t.Fatalf("oversize batch err=%v wal=%d -> %d", err, wal, walSize())
		}
		// Keep filling with small writes until even one more won't fit.
		for at := int64(2); at < 100; at++ {
			wal = walSize()
			err := s.AddHeartbeat(ctx, "p1", at)
			if errors.Is(err, ErrFull) {
				break
			}
			if err != nil {
				return err
			}
			committed++
		}
		if committed < 2 || s.pendingLost != 1 || s.FullAlerts() != 2 {
			t.Fatalf("wal never filled: committed=%d pending=%d alerts=%d", committed, s.pendingLost, s.FullAlerts())
		}
		for _, err := range []error{
			s.AddHeartbeatN(ctx, "p1", 101, 11),
			s.AddLeaseHeartbeatN(ctx, strings.Repeat("a", 64), 101, 13),
			s.AddReconcileTickN(ctx, "p1", 101, 1, 17),
		} {
			if !errors.Is(err, ErrFull) {
				t.Fatalf("full counter error=%v", err)
			}
		}
		if m := mustMeta(t, s); m.Revision != committed || m.Lost != 8 || s.pendingLost != lost-8 || walSize() != wal || s.FullAlerts() != 5 {
			t.Fatalf("refusal mutated disk: meta=%+v pending=%d WAL=%d -> %d alerts=%d", m, s.pendingLost, wal, walSize(), s.FullAlerts())
		}
		after, err := sn.Meta()
		if err != nil || after != before {
			t.Fatalf("pinned snapshot changed: %+v -> %+v, %v", before, after, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.maxWALBytes = StoreMaxWALBytes
	if err := s.AddHeartbeat(ctx, "p1", 102); err != nil {
		t.Fatal(err)
	}
	if m := mustMeta(t, s); m.Revision != committed+1 || m.Lost != lost || s.pendingLost != 0 {
		t.Fatalf("weighted loss not backfilled: %+v pending=%d", m, s.pendingLost)
	}
}

func TestStoreSnapshotIsolationPinnedReaderAndContext(t *testing.T) {
	s, p := openTestStore(t, "gen-snap")
	ctx := context.Background()
	base := floorBucket(int64(1_750_000_000_000))
	if err := s.PutSample(ctx, testSample("h1", base+1000)); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		before, err := sn.Meta()
		if err != nil {
			return err
		}
		countsBefore, err := sn.Counts()
		if err != nil {
			return err
		}
		// A concurrent commit from the writer must stay invisible in the
		// already-pinned read snapshot.
		if err := s.PutSample(ctx, testSample("h1", base+2000)); err != nil {
			return err
		}
		after, err := sn.Meta()
		if err != nil {
			return err
		}
		countsAfter, err := sn.Counts()
		if err != nil {
			return err
		}
		if before.Revision != 1 || after.Revision != 1 || countsAfter["samples"] != countsBefore["samples"] {
			t.Fatalf("snapshot changed: before=%+v after=%+v counts=%v/%v", before, after, countsBefore, countsAfter)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := mustMeta(t, s).Revision; got != 2 {
		t.Fatalf("revision=%d want 2", got)
	}
	// A pinned read-only reader sees only committed state across a reopen.
	ro, err := OpenStoreReadOnly(p, "gen-snap")
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := ro.Snapshot(ctx, func(sn *Snapshot) error {
		rows, err := sn.Samples()
		if err != nil {
			return err
		}
		if len(rows) != 2 {
			t.Fatalf("ro rows=%d", len(rows))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSample(ctx, testSample("h1", base+3000)); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after close err=%v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	// Cancelled context never commits.
	s2, _ := openTestStore(t, "gen-ctx")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s2.PutSample(canceled, testSample("h1", base+1000)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write err=%v", err)
	}
	if got := mustMeta(t, s2).Revision; got != 0 {
		t.Fatalf("canceled write revision=%d", got)
	}
}

func TestStoreConcurrentWritersAndBookIsolation(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "state")
	bookPath := filepath.Join(baseDir, "book.db")
	b, err := book.Open(bookPath)
	if err != nil {
		t.Fatalf("book.Open: %v", err)
	}
	defer b.Close()
	if err := b.Change(0, "project", func(x *book.Tx) error {
		x.Put(book.Project{ID: "p1", Name: "P1"})
		return nil
	}); err != nil {
		t.Fatalf("book.Change: %v", err)
	}
	bookBefore, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if bookBefore.Seq != 1 || bookBefore.Projects["p1"].ID != "p1" {
		t.Fatalf("bookBefore=%+v", bookBefore)
	}

	telPath := filepath.Join(baseDir, "telemetry.db")
	s1, err := OpenStore(telPath, "migration-head-1")
	if err != nil {
		t.Fatalf("open store1: %v", err)
	}
	defer s1.Close()
	s2, err := OpenStore(telPath, "migration-head-1")
	if err != nil {
		t.Fatalf("open store2: %v", err)
	}
	defer s2.Close()

	ctx := context.Background()
	base := floorBucket(int64(1_750_000_000_000))
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	successes := make(chan int, 4)
	retry := func(fn func() error) error {
		for i := 0; i < 200; i++ {
			err := fn()
			if err == nil || !errors.Is(err, ErrBusy) {
				return err
			}
			time.Sleep(2 * time.Millisecond)
		}
		return ErrBusy
	}
	// Writer 1 owns sample ingress (serve), writer 2 owns daemon tables.
	wg.Add(1)
	go func() {
		defer wg.Done()
		n := 0
		for i := 0; i < 30; i++ {
			v := testSample("h1", base+int64(i+1)*1000)
			if err := retry(func() error { return s1.PutSample(ctx, v) }); err != nil {
				errCh <- fmt.Errorf("sample %d: %w", i, err)
				return
			}
			n++
		}
		successes <- n
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		n := 0
		ref := strings.Repeat("d", 64)
		for i := 0; i < 30; i++ {
			at := base + int64(i+1)*1000
			if err := retry(func() error { return s2.AddHeartbeat(ctx, "p1", at) }); err != nil {
				errCh <- fmt.Errorf("heartbeat %d: %w", i, err)
				return
			}
			n++
			if err := retry(func() error { return s2.AddLeaseHeartbeat(ctx, ref, at) }); err != nil {
				errCh <- fmt.Errorf("lease %d: %w", i, err)
				return
			}
			n++
			if err := retry(func() error { return s2.AddReconcileTick(ctx, "p1", at, 1) }); err != nil {
				errCh <- fmt.Errorf("reconcile %d: %w", i, err)
				return
			}
			n++
			if err := retry(func() error { return s2.PutQuotaSnapshot(ctx, "pi/model-x", at, intPtr(50), "observed") }); err != nil {
				errCh <- fmt.Errorf("quota %d: %w", i, err)
				return
			}
			n++
		}
		successes <- n
	}()
	// Concurrent dedicated read-only snapshots.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ro, err := OpenStoreReadOnly(telPath, "migration-head-1")
		if err != nil {
			errCh <- err
			return
		}
		defer ro.Close()
		for i := 0; i < 30; i++ {
			if err := retry(func() error {
				return ro.Snapshot(ctx, func(sn *Snapshot) error {
					_, err := sn.Counts()
					return err
				})
			}); err != nil {
				errCh <- err
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()
	close(errCh)
	close(successes)
	for err := range errCh {
		t.Fatalf("concurrent writer: %v", err)
	}
	total := 0
	for n := range successes {
		total += n
	}
	if total != 30+30*4 {
		t.Fatalf("unexpected successes %d", total)
	}
	meta := mustMeta(t, s1)
	if meta.Generation != "migration-head-1" || meta.Revision != int64(total) || meta.Lost != 0 {
		t.Fatalf("meta=%+v want revision %d", meta, total)
	}
	counts := mustCounts(t, s1)
	if counts["samples"] != 30 || counts["heartbeats"] != 1 || counts["lease_heartbeats"] != 1 ||
		counts["reconcile_ticks"] != 1 || counts["quota_snapshots"] != 1 {
		t.Fatalf("counts=%v", counts)
	}

	// Book remains intact and independent of telemetry writes.
	bookAfter, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if bookAfter.Seq != 1 || bookAfter.Projects["p1"].Name != "P1" || len(bookAfter.Samples) != 0 {
		t.Fatalf("book mutated or affected: %+v", bookAfter)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	// Reopen verifies schema and committed state after simultaneous writers.
	ro, err := OpenStoreReadOnly(telPath, "migration-head-1")
	if err != nil {
		t.Fatalf("reopen read-only: %v", err)
	}
	defer ro.Close()
	if err := ro.Snapshot(ctx, func(sn *Snapshot) error {
		if _, err := sn.Counts(); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Book still opens cleanly after telemetry close.
	b.Close()
	b2, err := book.Open(bookPath)
	if err != nil {
		t.Fatalf("reopen book: %v", err)
	}
	defer b2.Close()
	state, err := b2.View(0)
	if err != nil || state.Seq != 1 || state.Projects["p1"].Name != "P1" {
		t.Fatalf("book reopened state=%+v err=%v", state, err)
	}
}

func TestStoreQuarantineRequiresExclusiveLifecycle(t *testing.T) {
	a, p := openTestStore(t, "same")
	b, err := OpenStore(p, "same")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := a.Quarantine(); !errors.Is(err, ErrBusy) {
		t.Fatalf("quarantine with a second writer: %v", err)
	}
	if _, err := QuarantineStore(p); !errors.Is(err, ErrBusy) {
		t.Fatalf("path quarantine with a writer: %v", err)
	}
	if _, err := RecoverStore(p, "next"); !errors.Is(err, ErrBusy) {
		t.Fatalf("recovery with a writer: %v", err)
	}
	if err := b.AddHeartbeat(context.Background(), "p1", 10); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Quarantine(); err != nil {
		t.Fatalf("retry after close: %v", err)
	}
	// Even a replacement with an identical generation has a different inode.
	replacement, err := OpenStore(p, "same")
	if err != nil {
		t.Fatal(err)
	}
	if err := replacement.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Quarantine(); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale handle moved replacement: %v", err)
	}
	if err := checkStoreIdentity(p, replacement.fileID); err != nil {
		t.Fatal(err)
	}
}

func TestStoreQuarantineAndRecovery(t *testing.T) {
	ctx := context.Background()
	s, p := openTestStore(t, "gen-old")
	base := floorBucket(int64(1_750_000_000_000))
	if err := s.PutSample(ctx, testSample("h1", base+1000)); err != nil {
		t.Fatal(err)
	}
	// Quarantine closes the open store and moves the entire file set privately.
	prefix, err := s.Quarantine()
	if err != nil {
		t.Fatalf("Quarantine: %v", err)
	}
	if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original path still exists: %v", err)
	}
	st, err := os.Lstat(prefix)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("quarantine file: %v %v", st, err)
	}
	if err := s.PutSample(ctx, testSample("h1", base+2000)); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after quarantine err=%v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close after quarantine: %v", err)
	}

	// A fresh generation starts empty and is bound to the new generation.
	s2, err := OpenStore(p, "gen-new")
	if err != nil {
		t.Fatalf("fresh after quarantine: %v", err)
	}
	m := mustMeta(t, s2)
	if m.Generation != "gen-new" || m.Revision != 0 || m.Lost != 0 {
		t.Fatalf("fresh meta=%+v", m)
	}
	if _, err := OpenStore(p, "gen-old"); !errors.Is(err, ErrGeneration) {
		t.Fatalf("old generation after quarantine err=%v", err)
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Quarantine(); !errors.Is(err, ErrGeneration) {
		t.Fatalf("old quarantine retried against new generation: %v", err)
	}
	if err := checkStoreIdentity(p, s2.fileID); err != nil {
		t.Fatal(err)
	}

	// Corrupt bytes can be isolated with QuarantineStore and recreated.
	if err := os.WriteFile(p, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(p, "gen-new"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corrupt store err=%v", err)
	}
	qprefix, err := QuarantineStore(p)
	if err != nil || qprefix == "" {
		t.Fatalf("QuarantineStore: %q %v", qprefix, err)
	}
	if _, err := os.Lstat(qprefix); err != nil {
		t.Fatalf("quarantined corrupt file missing: %v", err)
	}
	// RecoverStore explicitly isolates and recreates an empty generation.
	if err := os.WriteFile(p, []byte("corrupt-again"), 0600); err != nil {
		t.Fatal(err)
	}
	s3, err := RecoverStore(p, "gen-recovered")
	if err != nil {
		t.Fatalf("RecoverStore: %v", err)
	}
	m = mustMeta(t, s3)
	if m.Generation != "gen-recovered" || m.Revision != 0 {
		t.Fatalf("recovered meta=%+v", m)
	}
	_ = s3.Close()
}

func TestStoreDesignLoadBoundedSimulation(t *testing.T) {
	ctx := context.Background()
	const (
		hour                          = int64(60 * 60 * 1000)
		day                           = 24 * hour
		endMs                         = int64(1_750_000_000_000) / StoreBucketMs * StoreBucketMs
		startMs                       = endMs - 28*day
		hosts, projects, slots, seats = 4, 10, 8, 4
	)
	clockMs := startMs
	p := testStorePath(t)
	opt := StoreOptions{Generation: "gen-load", Now: func() time.Time { return time.UnixMilli(clockMs) }}
	open := func() *Store {
		t.Helper()
		s, err := OpenStoreWithOptions(p, opt)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	defer func() { _ = s.Close() }()
	var peakMain, peakWAL, peakSHM, peakTotal int64
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("day %d: %v", (clockMs-startMs)/day, err)
		}
		main, wal, shm, err := s.storeSizesLocked()
		if err != nil {
			t.Fatal(err)
		}
		peakMain, peakWAL = max(peakMain, main), max(peakWAL, wal)
		peakSHM, peakTotal = max(peakSHM, shm), max(peakTotal, main+wal+shm)
		if peakMain > StoreMaxMainBytes || peakWAL > StoreMaxWALBytes || peakSHM > StoreMaxAuxBytes || peakTotal > StoreMaxTotalBytes {
			t.Fatalf("peak bytes main=%d WAL=%d SHM=%d total=%d", peakMain, peakWAL, peakSHM, peakTotal)
		}
	}
	mac := bytes.Repeat([]byte{9}, 32)
	windows, readerHits := 0, 0
	// Exercise one complete five-minute window per day at the real 10 s
	// cadence, plus a burst. Keep the endpoint independent of the fake clock.
	for at := startMs; at <= endMs; at += day {
		windows++
		clockMs = at
		var batch []meter.Sample
		for dt := int64(0); dt < StoreBucketMs && at+dt <= endMs; dt += 10_000 {
			for h := 0; h < hosts; h++ {
				machine := fmt.Sprintf("host%d", h)
				batch = append(batch, testSample(machine, at+dt))
				if dt == 0 && at < endMs {
					batch = append(batch, testSample(machine, at+1000))
				}
			}
		}
		writeWindow := func(restart bool) {
			for len(batch) > 0 {
				n := min(len(batch), storeMaxBatch)
				clockMs = batch[n-1].At
				check(s.PutSamples(ctx, batch[:n]))
				batch = batch[n:]
				if restart {
					// The active reader prevents truncation, not close/reopen.
					if err := s.Close(); !errors.Is(err, ErrBusy) {
						t.Fatalf("pinned writer checkpoint: %v", err)
					}
					s = open()
					restart = false
				}
			}
		}
		if at-startMs == 14*day || at-startMs == 15*day {
			ro, err := OpenStoreReadOnly(p, opt.Generation)
			if err != nil {
				t.Fatal(err)
			}
			var before Meta
			check(ro.Snapshot(ctx, func(sn *Snapshot) error {
				before, err = sn.Meta()
				if err != nil {
					return err
				}
				writeWindow(true)
				after, err := sn.Meta()
				if err != nil || after != before {
					t.Fatalf("snapshot changed across restart: %+v -> %+v, %v", before, after, err)
				}
				return nil
			}))
			check(ro.Close())
			if m := mustMeta(t, s); m.Revision != before.Revision+2 {
				t.Fatalf("commits lost across restart: %+v -> %+v", before, m)
			}
			readerHits++
		} else {
			writeWindow(false)
		}
		n := (clockMs-at)/10_000 + 1
		// Coalesce a daemon pulse into one bounded transaction.
		check(s.withWrite(ctx, n*(projects+slots), (projects+slots)*estimateRowBytes(64), func(tx *sql.Tx) (bool, error) {
			for pr := 0; pr < projects; pr++ {
				if err := addCounterTx(ctx, tx, "heartbeats", "project", fmt.Sprintf("p%d", pr), clockMs, n); err != nil {
					return false, err
				}
			}
			for slot := 1; slot <= slots; slot++ {
				if err := addCounterTx(ctx, tx, "lease_heartbeats", "lease_ref", fmt.Sprintf("%064x", slot), clockMs, n); err != nil {
					return false, err
				}
			}
			return true, nil
		}))
		check(s.AddReconcileTickN(ctx, "p0", clockMs, slots, n))
		for i := 0; i < seats; i++ {
			seat := fmt.Sprintf("seat/model-%d", i)
			check(s.PutQuotaSnapshot(ctx, seat, clockMs, intPtr(80), "observed"))
			check(s.PutSubscription(ctx, seat, clockMs, intPtr(80), "observed", mac))
		}
		check(s.Maintain(ctx))
	}
	if clockMs-startMs != 28*day || windows != 29 || readerHits != 2 {
		t.Fatalf("elapsed=%d windows=%d reader milestones=%d", clockMs-startMs, windows, readerHits)
	}
	check(s.Snapshot(ctx, func(sn *Snapshot) error {
		counts, err := sn.Counts()
		if err != nil {
			return err
		}
		if counts["heartbeats"] != 15*projects || counts["lease_heartbeats"] != 15*slots || counts["quota_snapshots"] != 15*seats || counts["reconcile_ticks"] != 15 || counts["subscriptions"] != seats {
			t.Fatalf("retained windows: %v", counts)
		}
		for h := 0; h < hosts; h++ {
			rows, err := sn.SamplesBetween(fmt.Sprintf("host%d", h), 0, endMs)
			if err != nil {
				return err
			}
			var raw, compacted, observations int64
			for _, row := range rows {
				observations += row.N
				if row.StepMs == 0 {
					raw++
					if row.AtMs < endMs-StoreRawRetentionMs {
						t.Fatalf("expired raw sample: %+v", row)
					}
				} else {
					if row.BucketMs != endMs-StoreRetentionMs+compacted*day || row.N != 31 {
						t.Fatalf("compacted coverage gap: %+v", row)
					}
					compacted++
				}
			}
			if raw != 32 || compacted != 13 || observations != 14*31+1 {
				t.Fatalf("host%d raw=%d compacted=%d observations=%d", h, raw, compacted, observations)
			}
		}
		return nil
	}))
	// The daily windows exercise ingestion, merge and expiry. Also charge the
	// entire intervening steady-state footprint, not just those windows. Use
	// bounded, sorted ranges of one key per transaction to avoid a million
	// individual fsyncs under -race. Leave the observed daily buckets intact.
	fill := func(key, insert string, from, until, step int64) {
		t.Helper()
		const ticks = `WITH RECURSIVE ticks(at) AS (
			VALUES(?1) UNION ALL SELECT at+?2 FROM ticks WHERE at+?2<?3
		) `
		const gaps = ` FROM ticks WHERE (at-?5)%86400000 >= 300000`
		for lo := from; lo < until; lo += 1024 * step {
			hi := min(until, lo+1024*step)
			n := (hi - lo) / step
			check(s.withWrite(ctx, n, estimateRowBytes(int(n)*512), func(tx *sql.Tx) (bool, error) {
				_, err := tx.ExecContext(ctx, ticks+insert+gaps, lo, step, hi, key, startMs)
				return true, err
			}))
		}
	}
	oldest, rawStart := endMs-StoreRetentionMs, endMs-StoreRawRetentionMs
	for h := 0; h < hosts; h++ {
		key := fmt.Sprintf("host%d", h)
		fill(key, `INSERT INTO samples SELECT ?4,at,300000,at+290000,30,'worker',1,at+289900,4096,2048,25,1.5,40,5,CAST('{}' AS BLOB)`, oldest, rawStart, StoreBucketMs)
		fill(key, `INSERT INTO samples SELECT ?4,at,0,at,1,'worker',1,at-100,4096,2048,25,1.5,40,5,CAST('{"run-a":{"CPU":10,"MiB":128}}' AS BLOB)`, rawStart, endMs, 10_000)
	}
	for pr := 0; pr < projects; pr++ {
		fill(fmt.Sprintf("p%d", pr), `INSERT INTO heartbeats SELECT ?4,at,at+290000,30`, oldest, endMs, StoreBucketMs)
	}
	for slot := 1; slot <= slots; slot++ {
		fill(fmt.Sprintf("%064x", slot), `INSERT INTO lease_heartbeats SELECT ?4,at,at+290000,30`, oldest, endMs, StoreBucketMs)
	}
	fill("p0", `INSERT INTO reconcile_ticks SELECT ?4,at,at+290000,30,8`, oldest, endMs, hour)
	for i := 0; i < seats; i++ {
		fill(fmt.Sprintf("seat/model-%d", i), `INSERT INTO quota_snapshots SELECT ?4,at,at+290000,80,'observed'`, oldest, endMs, hour)
	}
	check(s.Maintain(ctx))
	const buckets = StoreRetentionMs/StoreBucketMs + 1
	const hours = StoreRetentionMs/hour + 1
	const samples = (StoreRetentionMs-StoreRawRetentionMs)/StoreBucketMs + StoreRawRetentionMs/10_000 + 2 // burst and endpoint
	counts := mustCounts(t, s)
	if counts["samples"] != hosts*samples || counts["heartbeats"] != projects*buckets || counts["lease_heartbeats"] != slots*buckets || counts["reconcile_ticks"] != hours || counts["quota_snapshots"] != seats*hours {
		t.Fatalf("incomplete design load: %v", counts)
	}
	if m := mustMeta(t, s); m.Generation != opt.Generation || m.Revision <= 0 || m.Lost != 0 || s.FullAlerts() > 0 {
		t.Fatalf("meta=%+v alerts=%d", m, s.FullAlerts())
	}
	if peakMain == 0 || peakWAL == 0 || peakSHM == 0 || peakTotal == 0 {
		t.Fatal("missing file-set peak measurement")
	}
	t.Logf("days=%d reader milestones=%d peak bytes main=%d WAL=%d SHM=%d total=%d", (clockMs-startMs)/day, readerHits, peakMain, peakWAL, peakSHM, peakTotal)
}
