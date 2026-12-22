package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/telemetry"
	"golang.org/x/sys/unix"
)

func migrationBytes(t *testing.T, path string) []byte {
	t.Helper()
	p, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func migrationPaths(path string) (string, string, []string) {
	telem := filepath.Join(filepath.Dir(path), "telemetry.db")
	backups := filepath.Join(filepath.Dir(path), "backups")
	return telem, backups, []string{"book", "migrate", "--book", path, "--telemetry", telem, "--backup-dir", backups, "--json"}
}

func migrateCLI(t *testing.T, args []string, mode, wantCode string, private ...string) book.MigrationResult {
	t.Helper()
	m, err, raw := bookVerifyJSON(t, t.Context(), append(args, mode)...)
	if wantCode != "" {
		if err == nil || string(m["code"]) != `"`+wantCode+`"` {
			t.Fatalf("want %s; got %s (%v)", wantCode, raw, err)
		}
		return book.MigrationResult{}
	}
	var r book.MigrationResult
	for _, v := range private {
		if strings.Contains(raw, v) {
			t.Fatal("private binding in CLI output")
		}
	}
	if err != nil || json.Unmarshal([]byte(raw), &r) != nil || !r.OK || strings.Contains(raw, "l1_cmd") {
		t.Fatalf("%s: %s (%v)", mode, raw, err)
	}
	return r
}

func TestBookMigrateLegacyMixedCutover(t *testing.T) {
	path := bookVerifyPath(t)
	bookVerifyProofFixture(t, path, true)
	telem, backups, args := migrationPaths(path)
	b, err := book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UnixMilli() - 60_000
	put := func(n int, kind string, facts ...any) {
		t.Helper()
		if err := b.Change(at+int64(n), kind, func(x *book.Tx) error {
			for _, fact := range facts {
				x.Put(fact)
			}
			return nil
		}); err != nil {
			t.Fatalf("seq %d: %v", n, err)
		}
	}
	const project = "agent-catalog"
	const seat = "codex/gpt-6.3-astra"
	sample := book.Sample{ID: "old", Machine: "lab", Role: "worker", Total: 2048, Free: 1024, At: at - 15*86400000}
	put(2, "sample", sample)
	put(3, "heartbeat", book.Signal{ID: "miss:1", Kind: "miss", Ref: project, At: at + 3}, book.Signal{ID: "pulse:" + project, Kind: "pulse", At: at + 3})
	sample.ID, sample.At = "recent", at+4
	put(4, "sample", sample)
	grant := rand.Text()
	lease := book.Lease{ID: "T", Project: project, Branch: "topic", Token: grant, Until: at + 30005, Run: "R"}
	q := book.Queue{ID: "grant", At: at + 5, Expected: "T", Chosen: "T", Slots: 2, SlotMiB: 512}
	put(5, "dispatch", q, book.Task{ID: "T", Project: project, Status: "running"}, book.Run{ID: "R", Task: "T", Start: at + 5}, lease)
	lease.Until++
	put(6, "heartbeat", lease)
	lease.Until++
	put(7, "reconcile", book.Run{ID: "R", Task: "T", Start: at + 5, End: at + 7}, book.Question{ID: "Q", Task: "T", At: at + 7}, lease)
	lease.Runs = []string{"R", "other"}
	put(8, "heartbeat", lease)
	lease.Token, lease.Until = "", 0
	put(9, "finish", lease, book.Task{ID: "T", Project: project, Status: "done"})
	q = book.Queue{ID: "a", At: at + 10, Rows: []book.Candidate{{ID: "T2", Blocked: "slots"}}, Slots: 2, SlotMiB: 512, Quota: map[string]int{seat: 75}}
	put(10, "dispatch", q)
	q.ID, q.At, q.Free, q.Quota[seat] = "b", at+11, 999, 65
	q.Rows[0].Needs = []string{}
	put(11, "dispatch", q)
	q.ID, q.At, q.Rows[0].Blocked = "c", at+12, "quota"
	put(12, "dispatch", q)
	probe := book.Signal{ID: "probe:codex", Kind: "probe", At: at + 13, Ref: "observed"}
	sub := book.Signal{ID: "subscription:" + seat, Kind: "subscription", At: at + 13, Ref: "45"}
	put(13, "subscription", book.Signal{ID: "probe_change:codex", Kind: "probe_change", Ref: probe.Ref, At: probe.At}, probe, sub)
	probe.At, sub.At, sub.Ref = at+14, at+14, "42"
	put(14, "subscription", probe, sub)
	probe.At, probe.Ref = at+15, "QUOTA_UNAVAILABLE"
	put(15, "subscription", probe)
	put(16, "quota", book.Signal{ID: "quota:" + seat, Kind: "quota", Ref: "0", At: at + 16}, book.Signal{ID: "repeat:R", Kind: "repeat", Ref: "T", At: at + 16}, book.Signal{ID: "forum:1", Kind: "cursor", Ref: "1", At: at + 16})
	put(17, "heartbeat", book.Signal{ID: "pulse:" + project, Kind: "pulse", At: at + 17})
	before, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	bookVerifySQL(t, path, `DROP TABLE book_state; PRAGMA user_version=0`)
	legacy, err := book.VerifyLegacy(path)
	if err != nil || !reflect.DeepEqual(legacy.State, before) {
		t.Fatalf("legacy source: %v", err)
	}
	original := migrationBytes(t, path)
	plan := migrateCLI(t, args, "--dry-run", "", grant)
	if !plan.DryRun || plan.SourceSeq != 17 || plan.KeptRows != 11 || plan.DroppedTelemetryRows != 6 || plan.SplitMembers != 3 || plan.NewSeq != 12 || plan.ProjectedBytes <= 0 || len(plan.Equality) < 15 || plan.GreenProofs != 1 {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if !bytes.Equal(original, migrationBytes(t, path)) {
		t.Fatal("dry-run wrote source")
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
		t.Fatalf("dry-run created files: %v %v", entries, err)
	}
	result := migrateCLI(t, args, "--write", "", grant)
	plan.DryRun = false
	if !reflect.DeepEqual(plan, result) {
		t.Fatalf("plan differs: %+v vs %+v", plan, result)
	}
	v, err := book.Verify(path)
	if err != nil || v.Seq != 12 || v.HeadSHA256 != plan.HeadSHA256 || v.Proofs != 1 || !release.Green(v.State, v.State.Proofs["P1"]) {
		t.Fatalf("verify: %v seq=%d", err, v.Seq)
	}
	s := v.State
	r := s.MigrationReceipts[legacy.HeadSHA256]
	if len(s.MigrationReceipts) != 1 || r.AtMs != before.Last+1 || r.KeptRows+r.DroppedTelemetryRows != r.SourceSeq || r.SourceSeq != 17 || r.SplitMembers != 3 || r.BackupSHA256 != fmt.Sprintf("%x", sha256.Sum256(original)) {
		t.Fatalf("receipt: %+v", r)
	}
	if !reflect.DeepEqual(s.Changes, before.Changes) || !reflect.DeepEqual(s.Leases, before.Leases) || !reflect.DeepEqual(s.Runs, before.Runs) || s.Questions["Q"].Task != "T" || len(s.Samples) != 0 || len(s.Signals) != 6 {
		t.Fatal("durable state changed or churn survived")
	}
	for id, v := range s.Signals {
		if before.Signals[id] != v {
			t.Fatalf("signal %s changed", id)
		}
	}
	if s.Queues["c"].DecisionSHA256 == "" {
		t.Fatal("missing legacy comparison key")
	}
	current, head, err := book.ReadCurrent(t.Context(), path)
	if err != nil || head != v.HeadSHA256 || !reflect.DeepEqual(current, s) {
		t.Fatalf("current: %v", err)
	}
	b, err = book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, cut := range []int64{at + 3, at + 5, at + 7, at + 8, at + 11, at + 14, before.Last, r.AtMs, 0} {
		prefix, err := b.View(cut)
		if err != nil {
			t.Fatal(err)
		}
		switch cut {
		case at + 3:
			if prefix.History[len(prefix.History)-1].ID != "miss:1" {
				t.Fatal("moved last mark retained")
			}
		case at + 5:
			q := prefix.Queues["grant"]
			key, err := scheduler.DecisionSHA256(prefix, q)
			if err != nil || q.DecisionSHA256 != key {
				t.Fatal("digest did not include post-allocation lease")
			}
		case at + 7:
			if prefix.Leases["T"].Until != at+30005 || prefix.Runs["R"].End != at+7 || prefix.Questions["Q"].ID == "" {
				t.Fatal("mixed reconcile lost a durable member")
			}
		case at + 8:
			if len(prefix.Leases["T"].Runs) != 2 {
				t.Fatal("run-set transition was dropped")
			}
		case at + 11:
			if prefix.Queues["a"].ID == "" || prefix.Queues["b"].ID != "" {
				t.Fatal("queue noise not suppressed")
			}
		case at + 14:
			if prefix.Signals["probe:codex"].At != at+13 {
				t.Fatal("same-status probe not suppressed")
			}
		case before.Last:
			if len(prefix.MigrationReceipts) != 0 || prefix.Seq != 11 {
				t.Fatal("receipt visible too early")
			}
		default:
			if !reflect.DeepEqual(prefix, s) {
				t.Fatal("cold view differs")
			}
		}
	}
	b.Close()
	for _, name := range []string{"book.db", "manifest.json", "cursors.jsonl"} {
		paths, err := filepath.Glob(filepath.Join(backups, "migration-*", name))
		if err != nil || len(paths) != 1 {
			t.Fatalf("missing private %s", name)
		}
		if fi, err := os.Stat(paths[0]); err != nil || fi.Mode() != 0600 {
			t.Fatalf("unsafe %s", name)
		}
		p := migrationBytes(t, paths[0])
		if name == "book.db" && !bytes.Equal(p, original) || name == "cursors.jsonl" && (bytes.Count(p, []byte("\n")) != 17 || !bytes.Contains(p, []byte(`"old_seq":7,"new_seq":4,"retained":true`))) {
			t.Fatalf("invalid %s", name)
		}
	}
	bookAfter, storeAfter := migrationBytes(t, path), migrationBytes(t, telem)
	for _, mode := range []string{"--dry-run", "--write"} {
		migrateCLI(t, args, mode, "BOOK_ALREADY_MIGRATED")
	}
	if !bytes.Equal(bookAfter, migrationBytes(t, path)) || !bytes.Equal(storeAfter, migrationBytes(t, telem)) {
		t.Fatal("idempotency failure")
	}
	store, err := telemetry.OpenStore(telem, legacy.HeadSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Snapshot(t.Context(), func(sn *telemetry.Snapshot) error {
		counts, err := sn.Counts()
		if err != nil || len(counts) != 6 {
			t.Fatalf("series: %v %v", counts, err)
		}
		for series, n := range counts {
			if n == 0 {
				t.Fatalf("no %s", series)
			}
		}
		samples, err := sn.Samples()
		if err != nil || len(samples) != 1 || samples[0].AtMs != at+4 {
			t.Fatalf("retention: %v %v", samples, err)
		}
		subs, err := sn.Subscriptions()
		if err != nil || len(subs) != 1 || subs[0].Status != "unverified" || *subs[0].Remaining != 42 || !bytes.Equal(subs[0].MAC, make([]byte, 32)) {
			t.Fatalf("subscription: %v %v", subs, err)
		}
		leases, err := sn.LeaseHeartbeats()
		var n int64
		for _, l := range leases {
			n += l.N
			if len(l.LeaseRef) != 64 || strings.Contains(l.LeaseRef, grant) {
				t.Fatal("raw lease ref")
			}
		}
		if err != nil || n != 2 {
			t.Fatalf("lease heartbeats: %d %v", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	rand.Read(key)
	if err := os.WriteFile(filepath.Join(filepath.Dir(telem), "quota.key"), key, 0600); err != nil {
		t.Fatal(err)
	}
	seats := []runtime.Seat{{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}}
	trusted, err := telemetry.VerifiedSubscriptions(t.Context(), telem, legacy.HeadSHA256, seats, time.Now().UnixMilli(), 3600000)
	if err != nil || len(trusted) != 0 {
		t.Fatalf("unverified routing authority: %v %v", trusted, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err, raw := bookVerifyJSON(t, t.Context(), "book", "rollback", "--book", path, "--json"); err != nil {
		t.Fatalf("swap-back: %v %s", err, raw)
	}
	if time.Since(started) >= 60*time.Second || !bytes.Equal(original, migrationBytes(t, path)) {
		t.Fatal("rollback did not promptly restore original bytes")
	}
	if _, err := os.Lstat(telem); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("new telemetry still active")
	}
	if again, err := book.VerifyLegacy(path); err != nil || !reflect.DeepEqual(again.State, before) {
		t.Fatalf("restored legacy: %v", err)
	}
}

func TestBookMigrateFlagsAndProofGate(t *testing.T) {
	path := bookVerifyPath(t)
	bookVerifyProofFixture(t, path, false)
	_, _, args := migrationPaths(path)
	for _, extra := range [][]string{nil, {"--dry-run", "--write"}, {"--write", "--write"}, {"--write=false"}, {"--write", "--legacy"}, {"--dry-run", "--book", path}} {
		parsed, err, raw := bookVerifyJSON(t, t.Context(), append(args, extra...)...)
		if err == nil || string(parsed["code"]) != `"BOOK_FLAGS"` {
			t.Fatalf("accepted bad args: %v %s", extra, raw)
		}
	}
	original := migrationBytes(t, path)
	for _, mode := range []string{"--dry-run", "--write"} {
		migrateCLI(t, args, mode, "BOOK_MIGRATION_DIFF")
	}
	if !bytes.Equal(original, migrationBytes(t, path)) {
		t.Fatal("source changed on proof failure")
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatal("proof failure left staging artifacts")
	}
}

func migrationPair(t *testing.T) (string, string, []string) {
	t.Helper()
	path := bookVerifyPath(t)
	bookVerifySeed(t, path, 2)
	telem, _, args := migrationPaths(path)
	store, err := telemetry.OpenStore(telem, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddHeartbeat(t.Context(), "old", 123); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return path, telem, args
}

func TestBookMigrateGateFailureRestoresBothGenerations(t *testing.T) {
	for _, phase := range []string{"backed_up", "swapped"} {
		t.Run(phase, func(t *testing.T) {
			path, telem, args := migrationPair(t)
			oldBook, oldStore := migrationBytes(t, path), migrationBytes(t, telem)
			o, code := migrationArgs(append(args[1:], "--write"))
			if code != "" {
				t.Fatal(code)
			}
			injected := false
			o.CheckEquality = func(before, after book.State) error {
				if len(after.MigrationReceipts) == 0 {
					return migrationEquality(before, after)
				}
				var journal struct {
					Phase string `json:"phase"`
				}
				if err := json.Unmarshal(migrationBytes(t, path+".migration"), &journal); err != nil {
					t.Fatal(err)
				}
				if _, err := book.OpenExisting(path); !errors.Is(err, book.ErrMaintenance) {
					t.Fatalf("writer admitted during %s: %v", journal.Phase, err)
				}
				if journal.Phase == phase {
					injected = true
					return book.ErrMigrationDiff
				}
				return migrationEquality(before, after)
			}
			if _, err := book.Migrate(t.Context(), o); !injected || !errors.Is(err, book.ErrMigrationDiff) || errors.Is(err, book.ErrMigrationIncomplete) {
				t.Fatalf("gate not enforced: %v", err)
			}
			if !bytes.Equal(oldBook, migrationBytes(t, path)) || !bytes.Equal(oldStore, migrationBytes(t, telem)) {
				t.Fatal("failed cutover modified the original pair")
			}
			if r, err := book.Verify(path); err != nil || r.Seq != 2 {
				t.Fatalf("original unavailable: %v", err)
			}
		})
	}
}

func TestBookMigrateCrashBetweenRenames(t *testing.T) {
	path, telem, args := migrationPair(t)
	oldBook, oldStore := migrationBytes(t, path), migrationBytes(t, telem)
	result := migrateCLI(t, args, "--write", "")
	journal := path + ".migration"
	var record map[string]any
	if err := json.Unmarshal(migrationBytes(t, journal+".enabled"), &record); err != nil || record["phase"] != "enabled" {
		t.Fatal("missing enable evidence")
	}
	// Recreate a crash after the Book exchange but before publishing even
	// the first step. Recovery must inspect both pairs, not trust step=0.
	stage := filepath.Join(filepath.Dir(telem), ".dfc-migrate-"+record["run"].(string), "telemetry.db")
	if err := unix.Renameat2(unix.AT_FDCWD, telem, unix.AT_FDCWD, stage, unix.RENAME_EXCHANGE); err != nil {
		t.Fatal(err)
	}
	record["phase"], record["step"] = "staged", 0
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(journal+".enabled", journal); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := book.OpenExisting(path); !errors.Is(err, book.ErrMaintenance) {
		t.Fatalf("mixed generation visible: %v", err)
	}
	migrateCLI(t, args, "--write", "BOOK_MIGRATION_INCOMPLETE")
	if err := book.RollbackMigration(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(oldBook, migrationBytes(t, path)) || !bytes.Equal(oldStore, migrationBytes(t, telem)) {
		t.Fatal("crash recovery lost bytes")
	}
	if r, err := book.Verify(filepath.Join(filepath.Dir(stage), "book.db")); err != nil || r.HeadSHA256 != result.HeadSHA256 {
		t.Fatalf("new generation not retained: %v", err)
	}
	if retried := migrateCLI(t, args, "--write", ""); retried.HeadSHA256 != result.HeadSHA256 {
		t.Fatal("non-deterministic rechain")
	}
	reader, err := telemetry.OpenStoreReadOnly(telem, result.SourceHeadSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := book.RollbackMigration(t.Context(), path); err != nil {
		t.Fatalf("closed read-only client prevented rollback: %v", err)
	}
}

func TestBookMigrateRollbackRejectsNewFacts(t *testing.T) {
	path, telem, args := migrationPair(t)
	migrateCLI(t, args, "--write", "")
	b, err := book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "new", func(x *book.Tx) error { x.Put(book.Word{ID: "after", Text: "new fact"}); return nil }); err != nil {
		t.Fatal(err)
	}
	b.Close()
	current, store := migrationBytes(t, path), migrationBytes(t, telem)
	if err := book.RollbackMigration(t.Context(), path); !errors.Is(err, book.ErrMigrationDiff) {
		t.Fatalf("stale rollback admitted: %v", err)
	}
	if !bytes.Equal(current, migrationBytes(t, path)) || !bytes.Equal(store, migrationBytes(t, telem)) {
		t.Fatal("new data overwritten")
	}
	if v, err := book.Verify(path); err != nil || v.State.Words["after"].Text != "new fact" {
		t.Fatalf("new fact unavailable: %v", err)
	}
}

func TestBookMigrateQuiescenceAndTrackEquality(t *testing.T) {
	path := bookVerifyPath(t)
	_, _, args := migrationPaths(path)
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef0123456789abcdef"
	if err := b.Change(100, "start", func(x *book.Tx) error {
		x.Put(book.Project{ID: "p"})
		_, _, err := x.StartTrack(book.TrackRun{ID: id, Project: "p", Kind: book.TrackKindResearch, Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Start: 100}, strings.Repeat("a", 64))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	b.Close()
	original := migrationBytes(t, path)
	if plan := migrateCLI(t, args, "--dry-run", ""); plan.Quiescent {
		t.Fatal("active track not detected")
	}
	migrateCLI(t, args, "--write", "BOOK_BUSY")
	if !bytes.Equal(original, migrationBytes(t, path)) {
		t.Fatal("active Book modified")
	}
	b, err = book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(200, "heartbeat", func(x *book.Tx) error {
		_, _, err := x.FinishTrack(book.TrackRun{ID: id, Project: "p", End: 200, DurationMS: 100, Status: book.TrackStatusOK, SummaryCode: book.TrackSummaryCompleted, ArtifactSHA256: strings.Repeat("c", 64)}, strings.Repeat("b", 64))
		x.Put(book.Signal{ID: "pulse:p", Kind: "pulse", At: x.At})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	if r := migrateCLI(t, args, "--write", ""); r.SplitMembers != 1 || !r.Quiescent {
		t.Fatal("track not retained in mixed patch")
	}
	after, err := book.Verify(path)
	if err != nil || !reflect.DeepEqual(before.TrackRuns, after.State.TrackRuns) {
		t.Fatalf("track binding changed: %v", err)
	}
}

func TestBookMigrateUnknownSignalAbortsWrite(t *testing.T) {
	path := bookVerifyPath(t)
	telem, _, args := migrationPaths(path)
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(100, "heartbeat", func(x *book.Tx) error {
		x.Put(book.Project{ID: "P"})
		x.Put(book.Signal{ID: "pulse:P", Kind: "future", At: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Close()
	original := migrationBytes(t, path)
	migrateCLI(t, args, "--write", "BOOK_REDUCE")
	if !bytes.Equal(original, migrationBytes(t, path)) {
		t.Fatal("ambiguous source modified")
	}
	if _, err := os.Stat(telem); !os.IsNotExist(err) {
		t.Fatal("telemetry activated")
	}
	if _, err := book.Verify(path); err != nil {
		t.Fatal(err)
	}
}
