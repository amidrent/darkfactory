package book

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMigrationReceiptImmutableAcrossEveryReader(t *testing.T) {
	b, path := openTestBook(t)
	head := strings.Repeat("a", 64)
	r := MigrationReceipt{ID: head, SourceHeadSHA256: head, SourceSeq: 4, DroppedTelemetryRows: 4, AtMs: 10, BackupSHA256: strings.Repeat("b", 64), PolicyVersion: migrationPolicy}
	for _, mutate := range []func(*MigrationReceipt){
		func(v *MigrationReceipt) { v.ID = "other" }, func(v *MigrationReceipt) { v.DroppedTelemetryRows-- },
		func(v *MigrationReceipt) { v.AtMs++ }, func(v *MigrationReceipt) { v.KeptRows = -1 },
		func(v *MigrationReceipt) { v.SplitMembers = 1 }, func(v *MigrationReceipt) { v.BackupSHA256 = "" },
		func(v *MigrationReceipt) { v.PolicyVersion = "" },
	} {
		bad := r
		mutate(&bad)
		if err := b.Change(10, "migration_receipt", func(x *Tx) error { x.Put(bad); return nil }); !errors.Is(err, ErrDenied) {
			t.Fatalf("invalid receipt: %v", err)
		}
	}
	if err := b.Change(10, "migration_receipt", func(x *Tx) error { x.Put(Project{ID: "P"}); x.Put(r); return nil }); !errors.Is(err, ErrDenied) {
		t.Fatal("mixed receipt admitted")
	}
	if err := b.Change(10, "migration_receipt", func(x *Tx) error { x.Put(r); return nil }); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{head, strings.Repeat("c", 64)} {
		bad := r
		bad.KeptRows, bad.DroppedTelemetryRows, bad.AtMs = 1, 3, 11
		bad.ID, bad.SourceHeadSHA256 = key, key
		if err := b.Change(11, "migration_receipt", func(x *Tx) error { delete(x.MigrationReceipts, head); x.Put(bad); return nil }); !errors.Is(err, ErrDenied) {
			t.Fatalf("mutation admitted via callback: %v", err)
		}
		state := verifyTestState(t, b)
		p, err := marshalPatch(State{MigrationReceipts: map[string]MigrationReceipt{key: bad}})
		if err != nil {
			t.Fatal(err)
		}
		if err := reduceEvent(&state, 2, Mark{11, "migration_receipt", key}, "book.MigrationReceipt", p, reduceReplay); !errors.Is(err, ErrDenied) {
			t.Fatal("duplicate generation replayed")
		}
	}
	for _, raw := range []string{`{"MigrationReceipts":null}`, `{"MigrationReceipts":{"x":null}}`, `{"MigrationReceipts":{}}`} {
		if _, _, err := decodePatch([]byte(raw)); err == nil {
			t.Fatal("receipt deletion accepted")
		}
	}
	if err := b.Change(12, "append", func(x *Tx) error { delete(x.MigrationReceipts, head); x.Put(Project{ID: "P"}); return nil }); err != nil {
		t.Fatal(err)
	}
	v := verifyTestState(t, b)
	delete(v.MigrationReceipts, head)
	if _, err := b.EventsSince(0, 0, 10); err != nil {
		t.Fatalf("event projection: %v", err)
	}
	b.Close()
	full, err := Verify(path)
	if err != nil || full.State.MigrationReceipts[head] != r || full.Seq != 2 {
		t.Fatalf("full verification: %v", err)
	}
	s, _, err := ReadCurrent(t.Context(), path)
	if err != nil || !reflect.DeepEqual(s, full.State) {
		t.Fatalf("cold read: %v", err)
	}
	delete(s.MigrationReceipts, head)
	s, _, err = ReadCurrent(t.Context(), path)
	if err != nil || s.MigrationReceipts[head] != r {
		t.Fatal("current cache aliases caller")
	}
	b, err = OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	for _, at := range []int64{9, 10, 11, 12, 0} {
		got, err := b.View(at)
		if err != nil || at == 9 && got.MigrationReceipts != nil || at != 9 && got.MigrationReceipts[head] != r {
			t.Fatalf("cut %d: %v", at, err)
		}
	}
}

func dryOptions(path string) MigrationOptions {
	return MigrationOptions{Book: path, Telemetry: filepath.Join(filepath.Dir(path), "telemetry.db"), BackupDir: filepath.Join(filepath.Dir(path), "backups"), DryRun: true,
		DecisionSHA256: func(State, Queue) (string, error) { return "", ErrDenied }, CheckEquality: func(State, State) error { return nil }}
}

func TestMigrationFailsClosedBeforeActivation(t *testing.T) {
	for _, tc := range []struct {
		name, typ, id, payload string
		want                   error
	}{
		{"map", "book.Task", "T", `{"Tasks":{"T":{"ID":"T"}},"Unknown":{"F":{"ID":"F"}}}`, ErrBookReduce},
		{"field", "book.Task", "T", `{"Tasks":{"T":{"ID":"T","Future":true}}}`, ErrBookReduce},
		{"unknown signal", "book.Signal", "future:x", `{"Signals":{"future:x":{"ID":"future:x","Kind":"future"}}}`, ErrBookReduce},
		{"ambiguous pulse", "book.Signal", "pulse:P", `{"Signals":{"pulse:P":{"ID":"pulse:P","Kind":"miss","Ref":"P"}}}`, ErrBookReduce},
		{"wrong mark", "book.Signal", "miss:1", `{"Tasks":{"T":{"ID":"T"}}}`, ErrBookReduce},
		{"bad hash", "book.Task", "T", `{"Tasks":{"T":{"ID":"T"}}}`, ErrBookChain},
		{"schema", "book.Task", "T", `{"Tasks":{"T":{"ID":"T"}}}`, ErrBookSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, path := openTestBook(t)
			tx, err := b.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			insertRawEvent(t, tx, tc.typ, tc.id, "heartbeat", []byte(tc.payload))
			if _, err := tx.Exec(`DROP TABLE book_state; PRAGMA user_version=0`); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if tc.want == ErrBookChain {
				if _, err := b.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET sha256='bad' WHERE seq=1`); err != nil {
					t.Fatal(err)
				}
				if err := ensureBookObjects(b.db); err != nil {
					t.Fatal(err)
				}
			}
			if tc.want == ErrBookSchema {
				if _, err := b.db.Exec(`CREATE TABLE unrelated(x)`); err != nil {
					t.Fatal(err)
				}
			}
			b.Close()
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Migrate(t.Context(), dryOptions(path)); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(original, got) {
				t.Fatal("corrupt source was changed")
			}
			if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
				t.Fatalf("unexpected target creation: %v %v", entries, err)
			}
		})
	}
}

func TestMigrationMaintenanceFenceAndUnsafePaths(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 1)
	o := dryOptions(path)
	if _, err := Migrate(t.Context(), o); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("live Book admitted: %v", err)
	}
	b.Close()
	raw, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Migrate(t.Context(), o)
	raw.Close()
	if !errors.Is(err, ErrBookBusy) {
		t.Fatalf("idle descriptor admitted: %v", err)
	}
	for _, alias := range []string{path, path + "-wal", path + "-shm", path + ".migration", path + ".migration.enabled", filepath.Join(path+"-wal", "nested")} {
		bad := o
		bad.Telemetry = alias
		if _, err := Migrate(t.Context(), bad); !errors.Is(err, ErrMigrationUnsafe) {
			t.Fatalf("alias accepted: %s: %v", alias, err)
		}
	}
	if err := os.Symlink(path, o.Telemetry); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(t.Context(), o); !errors.Is(err, ErrMigrationUnsafe) {
		t.Fatalf("target link: %v", err)
	}
	if err := os.WriteFile(path+migrationJournalSuffix, []byte(`{"phase":"swapp`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(t.Context(), o); !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("incomplete journal accepted: %v", err)
	}
	if err := RollbackMigration(t.Context(), path); !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("torn recovery: %v", err)
	}
	if _, err := OpenExisting(path); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("startup admitted: %v", err)
	}
	if _, _, err := ReadCurrent(t.Context(), path); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("reader admitted: %v", err)
	}
}

func TestMigrationClassifiesDurableSignalsAndGuardsBindings(t *testing.T) {
	b, path := openTestBook(t)
	grant := Lease{ID: "T", Project: "P", Branch: "b", Token: rand.Text(), Run: "R", Until: 30001}
	if err := b.Change(1, "audit", func(x *Tx) error {
		x.Put(Decision{ID: "D1", Actor: "owner"})
		x.Put(Decision{ID: "D2", Actor: "owner"})
		for id, kind := range map[string]string{
			"decision_consumed:D1": SignalDecisionConsumed, "decision_revoked:D2": SignalDecisionRevoked,
			"enqueue:p:1": "enqueue", "bridge:handoff:k": "bridge_handoff", "bridge:op:k": "bridge_op",
			"bridge:ack:k": "bridge_ack", "pause:p": "project_pause", "rate_limit:key": "rate_limit",
			"miss:1": "miss", "repeat:T": "repeat", "intake_error:p": "intake_error", "forum:1": "cursor", "post:1": "sent",
		} {
			x.Put(Signal{ID: id, Kind: kind, At: x.At, Ref: "fact"})
		}
		x.Put(grant)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	renew := grant
	renew.Until++
	regrant := renew
	regrant.Token, regrant.Until = rand.Text(), 30003
	rebind := regrant
	rebind.Run, rebind.Until = "Q", 30004
	expire := rebind
	expire.Until = 5
	release := expire
	release.Token, release.Until = "", 0
	for i, l := range []Lease{renew, regrant, rebind, expire, release} {
		if err := b.Change(int64(i+2), "heartbeat", func(x *Tx) error { x.Put(l); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	b.Close()
	o := dryOptions(path)
	o.CheckEquality = func(before, after State) error {
		if revoked, _, _ := after.DecisionStatus("D2", 9); !revoked {
			return ErrDenied
		}
		if _, _, used := after.DecisionStatus("D1", 9); used != "fact" {
			return ErrDenied
		}
		if len(after.Signals) != 13 || !reflect.DeepEqual(before.Signals, after.Signals) || !reflect.DeepEqual(before.Leases, after.Leases) {
			return ErrDenied
		}
		return nil
	}
	r, err := Migrate(t.Context(), o)
	if err != nil || r.DroppedTelemetryRows != 1 || r.KeptRows != 5 || r.Members["keep.Leases"] != 5 {
		t.Fatalf("bindings: %v %+v", err, r)
	}
	o.CheckEquality = func(_, after State) error {
		if len(after.MigrationReceipts) > 0 {
			return ErrDenied
		}
		return nil
	}
	if _, err := Migrate(t.Context(), o); !errors.Is(err, ErrMigrationDiff) {
		t.Fatalf("mismatch: %v", err)
	}
}

func TestMigrationMixedLegacyEncodingAndDeterministicMark(t *testing.T) {
	b, path := openTestBook(t)
	tx, err := b.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// Legacy case aliases and explicit [] must not be lost to a typed
	// omitempty round trip. The last Put moves out of this transaction.
	p := []byte(`{"tasks":{"Z":{"id":"Z","Status":"queued","AllowedPaths":[]},"A":{"ID":"A","Status":"running","Created":9007199254740993}},"Signals":{"pulse:p":{"ID":"pulse:p","Kind":"pulse","At":1}}}`)
	insertRawEvent(t, tx, "book.Signal", "pulse:p", "heartbeat", p)
	if _, err := tx.Exec(`DROP TABLE book_state; PRAGMA user_version=0`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	b.Close()
	o := dryOptions(path)
	o.CheckEquality = func(before, after State) error {
		if !reflect.DeepEqual(before.Tasks, after.Tasks) || after.Tasks["Z"].AllowedPaths == nil || after.Tasks["A"].Created != 9007199254740993 {
			return ErrDenied
		}
		if len(after.MigrationReceipts) > 0 && after.History[0].ID != "A" {
			return ErrDenied
		}
		return nil
	}
	var head string
	for range 3 {
		plan, err := Migrate(t.Context(), o)
		if err != nil || plan.KeptRows != 1 || plan.SplitMembers != 1 || head != "" && plan.HeadSHA256 != head {
			t.Fatalf("noncanonical split: %+v %v", plan, err)
		}
		head = plan.HeadSHA256
	}
}

func TestMigrationAllTelemetryIsOneReceipt(t *testing.T) {
	b, path := openTestBook(t)
	at := time.Now().UnixMilli()
	if err := b.Change(at, "heartbeat", func(x *Tx) error { x.Put(Signal{ID: "pulse:P", Kind: "pulse", At: x.At}); return nil }); err != nil {
		t.Fatal(err)
	}
	b.Close()
	p, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	o := dryOptions(path)
	o.CheckEquality = func(before, after State) error {
		if len(after.MigrationReceipts) != 0 {
			for _, v := range after.MigrationReceipts {
				if v.BackupSHA256 != fmt.Sprintf("%x", sha256.Sum256(p)) || v.AtMs != before.Last+1 {
					return ErrDenied
				}
			}
		}
		return nil
	}
	r, err := Migrate(t.Context(), o)
	if err != nil || r.NewSeq != 1 || r.KeptRows != 0 || r.DroppedTelemetryRows != 1 || r.SplitMembers != 0 || r.Eligible["heartbeats"] != 1 {
		t.Fatalf("%+v: %v", r, err)
	}
}

// testTelemetryStore mirrors the strict monotonicity and input validation of
// internal/telemetry.Store and materializes a minimal closed telemetry image so
// Migrate's --write path can run its durable verification gate.
type testTelemetryStore struct {
	path, generation string
	closed           bool
	samplesHigh      map[string]int64
	samples          []Sample
	pulseHigh        map[string]int64
	pulseRows        []testCounterRow
	leaseHigh        map[string]int64
	leaseRows        []testCounterRow
	tickHigh         map[string]int64
	tickRows         []testTickRow
	subsHigh         map[string]int64
	subRows          map[string]testTelemetryRow
	quotaMax         map[string]int64
	quotaBuckets     map[testQuotaKey]testTelemetryRow
	quotaRows        map[string]testTelemetryRow
}

type testCounterRow struct {
	key string
	at  int64
}

type testTickRow struct {
	project  string
	at, live int64
}

type testTelemetryRow struct {
	at     int64
	value  int
	status string
}

type testQuotaKey struct {
	seat   string
	bucket int64
}

func newTestTelemetryStore(path, generation string) *testTelemetryStore {
	return &testTelemetryStore{
		path: path, generation: generation,
		samplesHigh: map[string]int64{}, pulseHigh: map[string]int64{}, leaseHigh: map[string]int64{}, tickHigh: map[string]int64{},
		subsHigh: map[string]int64{}, subRows: map[string]testTelemetryRow{},
		quotaMax: map[string]int64{}, quotaBuckets: map[testQuotaKey]testTelemetryRow{}, quotaRows: map[string]testTelemetryRow{},
	}
}

func (t *testTelemetryStore) PutSamples(_ context.Context, vs []Sample) error {
	if len(vs) == 0 || len(vs) > 64 {
		return errors.New("invalid sample batch size")
	}
	last := map[string]int64{}
	for _, v := range vs {
		if !validMigrationSample(v) {
			return errors.New("invalid sample")
		}
		if prev, ok := last[v.Machine]; ok && v.At <= prev {
			return errors.New("duplicate or reordered batch sample")
		}
		last[v.Machine] = v.At
	}
	for _, v := range vs {
		if prev, ok := t.samplesHigh[v.Machine]; ok && v.At <= prev {
			return errors.New("duplicate or stale sample")
		}
		t.samplesHigh[v.Machine] = v.At
		t.samples = append(t.samples, cloneSample(v))
	}
	return nil
}

func (t *testTelemetryStore) AddHeartbeat(_ context.Context, project string, atMs int64) error {
	if !validMigrationProject(project) || atMs < 0 || atMs > migrationMaxTimestamp {
		return errors.New("invalid heartbeat")
	}
	if prev, ok := t.pulseHigh[project]; ok && atMs <= prev {
		return errors.New("duplicate or stale counter observation")
	}
	t.pulseHigh[project] = atMs
	t.pulseRows = append(t.pulseRows, testCounterRow{project, atMs})
	return nil
}

func (t *testTelemetryStore) AddLeaseHeartbeat(_ context.Context, leaseRef string, atMs int64) error {
	if !validMigrationLeaseRef(leaseRef) || atMs < 0 || atMs > migrationMaxTimestamp {
		return errors.New("invalid lease heartbeat")
	}
	if prev, ok := t.leaseHigh[leaseRef]; ok && atMs <= prev {
		return errors.New("duplicate or stale counter observation")
	}
	t.leaseHigh[leaseRef] = atMs
	t.leaseRows = append(t.leaseRows, testCounterRow{leaseRef, atMs})
	return nil
}

func (t *testTelemetryStore) AddReconcileTick(_ context.Context, project string, atMs, live int64) error {
	if !validMigrationProject(project) || atMs < 0 || atMs > migrationMaxTimestamp || live < 0 || live > migrationMaxTimestamp {
		return errors.New("invalid reconcile tick")
	}
	if prev, ok := t.tickHigh[project]; ok && atMs <= prev {
		return errors.New("duplicate or stale reconcile tick")
	}
	t.tickHigh[project] = atMs
	t.tickRows = append(t.tickRows, testTickRow{project, atMs, live})
	return nil
}

func (t *testTelemetryStore) PutQuotaSnapshot(_ context.Context, seat string, atMs int64, remaining *int, status string) error {
	if !validMigrationSeat(seat) || atMs < 0 || atMs > migrationMaxTimestamp || remaining == nil || *remaining < 0 || *remaining > 100 || !validMigrationStatus(status) {
		return errors.New("invalid quota snapshot")
	}
	if prev, ok := t.quotaMax[seat]; ok && atMs <= prev {
		return errors.New("duplicate or stale quota snapshot")
	}
	t.quotaMax[seat] = atMs
	row := testTelemetryRow{atMs, *remaining, status}
	t.quotaBuckets[testQuotaKey{seat, atMs / 300000 * 300000}] = row
	t.quotaRows[seat] = row
	return nil
}

func (t *testTelemetryStore) PutSubscription(_ context.Context, seat string, atMs int64, remaining *int, status string, mac []byte) error {
	if !validMigrationSeat(seat) || atMs < 0 || atMs > migrationMaxTimestamp || remaining == nil || *remaining < 0 || *remaining > 100 || !validMigrationStatus(status) || len(mac) != 32 {
		return errors.New("invalid subscription")
	}
	if prev, ok := t.subsHigh[seat]; ok && atMs <= prev {
		return errors.New("duplicate or stale subscription")
	}
	t.subsHigh[seat] = atMs
	t.subRows[seat] = testTelemetryRow{atMs, *remaining, status}
	return nil
}

func (t *testTelemetryStore) Maintain(context.Context) error { return nil }

func (t *testTelemetryStore) Close() error {
	if t.closed {
		return nil
	}
	t.closed = true
	f, err := os.OpenFile(t.path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+t.path+"?mode=rw")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	exec := func(q string, args ...any) error {
		_, err := db.Exec(q, args...)
		return err
	}
	for _, q := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA user_version=1`,
		`CREATE TABLE telemetry_meta(singleton INTEGER PRIMARY KEY, generation TEXT NOT NULL, lost INTEGER NOT NULL)`,
		`CREATE TABLE samples(machine TEXT, bucket_ms INTEGER, step_ms INTEGER, at_ms INTEGER, n INTEGER, role TEXT, online INTEGER, heartbeat_ms INTEGER, total_mib INTEGER, free_mib INTEGER, cpu REAL, load REAL, disk REAL, other REAL, runs_json TEXT)`,
		`CREATE TABLE heartbeats(project TEXT, bucket_ms INTEGER, at_ms INTEGER, n INTEGER)`,
		`CREATE TABLE lease_heartbeats(lease_ref TEXT, bucket_ms INTEGER, at_ms INTEGER, n INTEGER)`,
		`CREATE TABLE reconcile_ticks(project TEXT, bucket_ms INTEGER, at_ms INTEGER, n INTEGER, live INTEGER)`,
		`CREATE TABLE subscriptions(seat TEXT PRIMARY KEY, at_ms INTEGER, remaining INTEGER, status TEXT, mac BLOB)`,
		`CREATE TABLE quota_snapshots(seat TEXT, bucket_ms INTEGER, at_ms INTEGER, remaining INTEGER, status TEXT)`,
	} {
		if err := exec(q); err != nil {
			_ = db.Close()
			return err
		}
	}
	fail := func(err error) error { _ = db.Close(); return err }
	if err := exec(`INSERT INTO telemetry_meta(singleton,generation,lost) VALUES(1,?,0)`, t.generation); err != nil {
		return fail(err)
	}
	for _, v := range t.samples {
		if err := exec(`INSERT INTO samples(machine,at_ms,n) VALUES(?,?,1)`, v.Machine, v.At); err != nil {
			return fail(err)
		}
	}
	for _, r := range t.pulseRows {
		if err := exec(`INSERT INTO heartbeats(project,at_ms,n) VALUES(?,?,1)`, r.key, r.at); err != nil {
			return fail(err)
		}
	}
	for _, r := range t.leaseRows {
		if err := exec(`INSERT INTO lease_heartbeats(lease_ref,at_ms,n) VALUES(?,?,1)`, r.key, r.at); err != nil {
			return fail(err)
		}
	}
	for _, r := range t.tickRows {
		if err := exec(`INSERT INTO reconcile_ticks(project,at_ms,n,live) VALUES(?,?,1,?)`, r.project, r.at, r.live); err != nil {
			return fail(err)
		}
	}
	for seat, r := range t.subRows {
		if err := exec(`INSERT INTO subscriptions(seat,at_ms,remaining,status,mac) VALUES(?,?,?,?,?)`, seat, r.at, r.value, r.status, make([]byte, 32)); err != nil {
			return fail(err)
		}
	}
	for k, r := range t.quotaBuckets {
		if err := exec(`INSERT INTO quota_snapshots(seat,bucket_ms,at_ms,remaining,status) VALUES(?,?,?,?,?)`, k.seat, k.bucket, r.at, r.value, r.status); err != nil {
			return fail(err)
		}
	}
	if err := exec(`PRAGMA main.wal_checkpoint(TRUNCATE)`); err != nil {
		return fail(err)
	}
	if err := db.Close(); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(t.path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Chmod(t.path, 0600)
}

func migrationTestOptions(path string, write bool, open func(string, string, time.Time) (MigrationStore, error)) MigrationOptions {
	o := dryOptions(path)
	o.DecisionSHA256 = func(State, Queue) (string, error) { return strings.Repeat("a", 64), nil }
	o.CheckEquality = func(State, State) error { return nil }
	o.DryRun, o.Write = !write, write
	if write {
		o.OpenStore = open
	}
	return o
}

func TestMigrationDeduplicatesCrossTransactionTelemetry(t *testing.T) {
	b, path := openTestBook(t)
	now := time.Now().UnixMilli()
	base := now - 10*60*1000
	t0 := base + 10_000
	const project, seat, machine = "agent-catalog", "agy/gemini-4-neon", "lab"
	sub := Signal{ID: "subscription:" + seat, Kind: "subscription", At: t0, Ref: "80"}
	pulse := Signal{ID: "pulse:" + project, Kind: "pulse", At: t0}
	sample := Sample{ID: "s1", Machine: machine, Role: "worker", Total: 2048, Free: 1024, At: t0}
	if err := b.Change(base+1000, "heartbeat", func(x *Tx) error { x.Put(sub); x.Put(pulse); x.Put(sample); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(base+2000, "heartbeat", func(x *Tx) error { x.Put(sub); x.Put(pulse); x.Put(sample); return nil }); err != nil {
		t.Fatal(err)
	}
	staleSub := sub
	staleSub.At, staleSub.Ref = t0-1000, "90"
	stalePulse := pulse
	stalePulse.At = t0 - 1000
	staleSample := sample
	staleSample.ID, staleSample.At = "s0", t0-1000
	if err := b.Change(base+3000, "heartbeat", func(x *Tx) error { x.Put(staleSub); x.Put(stalePulse); x.Put(staleSample); return nil }); err != nil {
		t.Fatal(err)
	}
	queue := func(id string, at int64, pct int) Queue {
		return Queue{ID: id, At: at, Expected: "T", Chosen: "T", Quota: map[string]int{seat: pct}}
	}
	if err := b.Change(base+4000, "dispatch", func(x *Tx) error { x.Put(queue("q1", t0+1000, 70)); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(base+5000, "dispatch", func(x *Tx) error { x.Put(queue("q2", t0+1000, 70)); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(base+6000, "dispatch", func(x *Tx) error { x.Put(queue("q3", t0+500, 40)); return nil }); err != nil {
		t.Fatal(err)
	}
	newerSub := sub
	newerSub.At, newerSub.Ref = t0+2000, "42"
	newerPulse := pulse
	newerPulse.At = t0 + 2000
	newerSample := sample
	newerSample.At = t0 + 2000
	if err := b.Change(base+7000, "heartbeat", func(x *Tx) error { x.Put(newerSub); x.Put(newerPulse); x.Put(newerSample); return nil }); err != nil {
		t.Fatal(err)
	}
	b.Close()

	plan, err := Migrate(t.Context(), migrationTestOptions(path, false, nil))
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	want := map[string]int{"subscriptions": 2, "quota_snapshots": 3, "heartbeats": 2, "samples": 2}
	if !reflect.DeepEqual(plan.Eligible, want) {
		t.Fatalf("dry-run eligible: %v, want %v", plan.Eligible, want)
	}
	var opened *testTelemetryStore
	result, err := Migrate(t.Context(), migrationTestOptions(path, true, func(p, generation string, _ time.Time) (MigrationStore, error) {
		opened = newTestTelemetryStore(p, generation)
		return opened, nil
	}))
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if !reflect.DeepEqual(plan.Eligible, result.Eligible) || result.Eligible["subscriptions"] != 2 || result.Eligible["quota_snapshots"] != 3 || result.Eligible["heartbeats"] != 2 || result.Eligible["samples"] != 2 {
		t.Fatalf("eligible mismatch: dry=%v write=%v", plan.Eligible, result.Eligible)
	}
	if opened == nil || len(opened.subRows) != 1 || opened.subRows[seat] != (testTelemetryRow{t0 + 2000, 42, "unverified"}) {
		t.Fatalf("latest subscription: %+v", opened)
	}
	if len(opened.quotaRows) != 1 || opened.quotaRows[seat] != (testTelemetryRow{t0 + 2000, 42, "unverified"}) {
		t.Fatalf("latest quota snapshot: %+v", opened.quotaRows)
	}
	if len(opened.pulseRows) != 2 || opened.pulseRows[len(opened.pulseRows)-1] != (testCounterRow{project, t0 + 2000}) {
		t.Fatalf("heartbeats: %+v", opened.pulseRows)
	}
	if len(opened.samples) != 2 || opened.samples[len(opened.samples)-1].At != t0+2000 {
		t.Fatalf("samples: %+v", opened.samples)
	}
}

func TestMigrationDryRunWriteValidationParity(t *testing.T) {
	now := time.Now().UnixMilli()
	base := now - 10*60*1000
	t0 := base + 10_000
	for _, tc := range []struct {
		name string
		put  func(*Tx) error
	}{
		{"conflicting subscription same ms", func(x *Tx) error {
			x.Put(Signal{ID: "subscription:agy/gemini-4-neon", Kind: "subscription", At: t0, Ref: "75"})
			return nil
		}},
		{"invalid subscription seat", func(x *Tx) error {
			x.Put(Signal{ID: "subscription:bad/seat/extra", Kind: "subscription", At: t0, Ref: "50"})
			return nil
		}},
		{"invalid heartbeat project", func(x *Tx) error {
			x.Put(Signal{ID: "pulse:bad project", Kind: "pulse", At: t0})
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, path := openTestBook(t)
			if err := b.Change(base+1000, "subscription", func(x *Tx) error {
				if tc.name == "conflicting subscription same ms" {
					x.Put(Signal{ID: "subscription:agy/gemini-4-neon", Kind: "subscription", At: t0, Ref: "80"})
					return nil
				}
				return tc.put(x)
			}); err != nil {
				t.Fatal(err)
			}
			if tc.name == "conflicting subscription same ms" {
				if err := b.Change(base+2000, "subscription", func(x *Tx) error { return tc.put(x) }); err != nil {
					t.Fatal(err)
				}
			}
			b.Close()
			dry, dryErr := Migrate(t.Context(), migrationTestOptions(path, false, nil))
			if !errors.Is(dryErr, ErrBookReduce) || dry.OK {
				t.Fatalf("dry-run: ok=%v err=%v", dry.OK, dryErr)
			}
			var opened *testTelemetryStore
			write, writeErr := Migrate(t.Context(), migrationTestOptions(path, true, func(p, generation string, _ time.Time) (MigrationStore, error) {
				opened = newTestTelemetryStore(p, generation)
				return opened, nil
			}))
			if !errors.Is(writeErr, ErrBookReduce) || write.OK {
				t.Fatalf("write: ok=%v err=%v", write.OK, writeErr)
			}
			if dryErr.Error() != writeErr.Error() {
				t.Fatalf("error mismatch: dry=%q write=%q", dryErr, writeErr)
			}
			if _, err := Verify(path); err != nil {
				t.Fatalf("source damaged: %v", err)
			}
		})
	}
}

func TestMigrationRejectsNonAdjacentSameMillisecondConflicts(t *testing.T) {
	now := time.Now().UnixMilli()
	base := now - 10*60*1000
	t0 := base + 10_000
	const seat = "agy/gemini-4-neon"
	for _, tc := range []struct {
		name string
		put  func(at int64, value string) any
	}{
		{"subscriptions", func(at int64, value string) any {
			return Signal{ID: "subscription:" + seat, Kind: "subscription", At: at, Ref: value}
		}},
		{"quota_snapshots", func(at int64, value string) any {
			return Signal{ID: "quota:" + seat, Kind: "quota", At: at, Ref: value}
		}},
		{"samples", func(at int64, value string) any {
			free := map[string]int64{"80": 1024, "70": 768, "75": 512}[value]
			return Sample{ID: "s" + value, Machine: "lab", Role: "worker", Total: 2048, Free: free, At: at}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, path := openTestBook(t)
			// T -> T+1000 -> conflicting T must not hide behind the high-water
			// mark at T+1000.
			for i, step := range []struct {
				at    int64
				value string
			}{
				{t0, "80"},
				{t0 + 1000, "70"},
				{t0, "75"},
			} {
				v := tc.put(step.at, step.value)
				if err := b.Change(base+int64(i+1)*1000, "heartbeat", func(x *Tx) error {
					switch v := v.(type) {
					case Signal:
						x.Put(v)
					case Sample:
						x.Put(v)
					default:
						return ErrBookReduce
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			b.Close()
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			dry, dryErr := Migrate(t.Context(), migrationTestOptions(path, false, nil))
			if !errors.Is(dryErr, ErrBookReduce) || dry.OK {
				t.Fatalf("dry-run: ok=%v err=%v", dry.OK, dryErr)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(original, got) {
				t.Fatal("dry-run changed source Book")
			}
			var opened *testTelemetryStore
			write, writeErr := Migrate(t.Context(), migrationTestOptions(path, true, func(p, generation string, _ time.Time) (MigrationStore, error) {
				opened = newTestTelemetryStore(p, generation)
				return opened, nil
			}))
			if !errors.Is(writeErr, ErrBookReduce) || write.OK {
				t.Fatalf("write: ok=%v err=%v", write.OK, writeErr)
			}
			if dryErr.Error() != writeErr.Error() {
				t.Fatalf("error mismatch: dry=%q write=%q", dryErr, writeErr)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(original, got) {
				t.Fatal("write changed source Book")
			}
			if _, err := Verify(path); err != nil {
				t.Fatalf("source damaged: %v", err)
			}
		})
	}
}

func TestMigrateQuiescentOrphanRunOnTerminalTask(t *testing.T) {
	for _, status := range []string{"stopped", "done", "failed"} {
		t.Run("terminal/"+status, func(t *testing.T) {
			b, path := openTestBook(t)
			run := Run{ID: "R120", Task: "T120", Role: "check", Status: "timeout", End: 0}
			if err := b.Change(1, "seed", func(x *Tx) error {
				x.Put(Task{ID: "T120", Status: status})
				x.Put(run)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !quiescent(verifyTestState(t, b)) {
				t.Fatal("terminal task with historical End == 0 run is not quiescent")
			}
			b.Close()
			o := migrationTestOptions(path, true, func(p, generation string, _ time.Time) (MigrationStore, error) {
				return newTestTelemetryStore(p, generation), nil
			})
			o.CheckEquality = func(before, after State) error {
				if !reflect.DeepEqual(before.Runs, after.Runs) || after.Runs["R120"] != run ||
					!reflect.DeepEqual(before.Tasks, after.Tasks) {
					return ErrDenied
				}
				return nil
			}
			res, err := Migrate(t.Context(), o)
			if err != nil || !res.OK || !res.Quiescent {
				t.Fatalf("write migration: ok=%v quiescent=%v err=%v", res.OK, res.Quiescent, err)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		tasks []Task
		lease *Lease
	}{
		{"running task", []Task{{ID: "T120", Status: "running"}}, nil},
		{"waiting_owner task", []Task{{ID: "T120", Status: "waiting_owner"}}, nil},
		{"missing task", nil, nil},
		{"stopped task with active lease", []Task{{ID: "T120", Status: "stopped"}}, &Lease{ID: "T120", Token: rand.Text(), Until: 30001}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, path := openTestBook(t)
			if err := b.Change(1, "seed", func(x *Tx) error {
				for _, task := range tc.tasks {
					x.Put(task)
				}
				if tc.lease != nil {
					x.Put(*tc.lease)
				}
				x.Put(Run{ID: "R120", Task: "T120", Role: "check", Status: "timeout", End: 0})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if quiescent(verifyTestState(t, b)) {
				t.Fatal("non-quiescent state admitted")
			}
			b.Close()
			o := migrationTestOptions(path, true, func(p, generation string, _ time.Time) (MigrationStore, error) {
				return newTestTelemetryStore(p, generation), nil
			})
			res, err := Migrate(t.Context(), o)
			if !errors.Is(err, ErrBookBusy) || res.OK {
				t.Fatalf("write migration: ok=%v err=%v, want ErrBookBusy", res.OK, err)
			}
		})
	}
}
