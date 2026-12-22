package book

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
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
