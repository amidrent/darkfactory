package book

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
)

// Only tamper fixtures may reinstall dropped objects. Neither production
// opener ever repairs a Book.
func ensureBookObjects(db *sql.DB) error {
	for _, ddl := range eventDDL[1:] {
		parts := strings.SplitN(ddl, " ", 3)
		if _, err := db.Exec("CREATE " + parts[1] + " IF NOT EXISTS " + parts[2]); err != nil {
			return err
		}
	}
	return nil
}

func assertProjection(t *testing.T, b *Book, seq int) State {
	t.Helper()
	tx, err := b.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	s, head, err := replayFrom(tx, State{}, "", 0)
	if err != nil || s.Seq != seq {
		t.Fatalf("genesis replay seq=%d, want %d: %v", s.Seq, seq, err)
	}
	var h projectionHead
	var version, count int
	var p []byte
	err = tx.QueryRow(`SELECT format,seq,head_sha256,state_json,state_sha256,updated_at_ms,(SELECT count(*) FROM book_state)
		FROM book_state WHERE singleton=1`).Scan(&version, &h.seq, &h.hash, &p, &h.checksum, &h.last, &count)
	if err != nil || count != 1 || version != 1 || h.seq != seq || h.last != s.Last || h.hash != head {
		t.Fatalf("split heads: row %v, events %d/%d/%s: %v", h, s.Seq, s.Last, head, err)
	}
	want, err := marshalProjection(s)
	if err != nil || !bytes.Equal(p, want) || projectionDigest(version, seq, head, s.Last, want) != h.checksum {
		t.Fatalf("projection bytes or checksum differ from genesis replay: %v", err)
	}
	got, err := decodeProjection(h, p)
	if err != nil || !reflect.DeepEqual(got, s) {
		t.Fatalf("lost a projected field: %v", err)
	}
	return got
}

func TestProjectionGenesisAndDurableEnvelope(t *testing.T) {
	b, path := openTestBook(t)
	assertProjection(t, b, 0)
	var version, syncMode, timeout int
	for key, dst := range map[string]*int{"user_version": &version, "synchronous": &syncMode, "busy_timeout": &timeout} {
		if err := b.db.QueryRow("PRAGMA " + key).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	if version != 1 || syncMode != 2 || timeout != 10000 {
		t.Fatalf("version=%d synchronous=%d timeout=%d", version, syncMode, timeout)
	}
	for _, stmt := range []string{
		`INSERT INTO book_state SELECT 2,format,seq,head_sha256,state_json,state_sha256,updated_at_ms FROM book_state`,
		`UPDATE book_state SET format=2`, `UPDATE book_state SET seq=-1`, `UPDATE book_state SET head_sha256='bad'`,
		`UPDATE book_state SET state_json='text'`, `UPDATE book_state SET state_sha256='bad'`, `UPDATE book_state SET updated_at_ms=-1`,
	} {
		if _, err := b.db.Exec(stmt); err == nil {
			t.Fatalf("accepted forbidden singleton update: %s", stmt)
		}
	}
	if err := b.Change(2, "grant", func(x *Tx) error {
		x.Put(Task{ID: "z", Status: "running", Deps: []string{}})
		x.Put(Task{ID: "a", Status: "queued"})
		x.Put(Lease{ID: "z", Until: math.MaxInt64, Runs: []string{"a", "b"}})
		x.Put(Queue{ID: "k", DecisionSHA256: strings.Repeat("af", 32), Rows: []Candidate{{ID: "z", Needs: []string{}}}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(3, "sample", func(x *Tx) error { x.Put(Sample{ID: "s", CPU: 0.125}); return nil }); err != nil {
		t.Fatal(err)
	}
	want := assertProjection(t, b, 2)
	if !want.transient || want.Leases["z"].Until != math.MaxInt64 || len(want.Changes) != 2 || want.Changes[0].ID != "a" || len(want.History) != 2 {
		t.Fatal("missing durable metadata")
	}
	b.Close()
	cold, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	if err := cold.Change(1, "finish", func(x *Tx) error {
		if !reflect.DeepEqual(x.State, want) || x.At != 4 {
			t.Fatal("callback did not receive the verified predecessor")
		}
		x.At, x.Seq, x.Last, x.transient = 999, 999, 999, false
		x.Changes[0].ID, x.History[0].Kind, x.Leases["z"].Runs[0] = "ghost", "ghost", "ghost"
		clear(x.Tasks)
		x.Put(Task{ID: "z", Status: "done", Deps: []string{"a"}})
		x.Tasks["z"].Deps[0] = "ghost"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := assertProjection(t, cold, 3)
	if s.Last != 4 || s.transient || len(s.History) != 2 || s.History[0].Kind != "grant" || s.History[1].At != 4 ||
		s.Leases["z"].Runs[0] != "a" || s.Tasks["z"].Deps[0] != "a" || len(s.Tasks) != 2 || len(s.Changes) != 3 || s.Changes[0].ID != "a" {
		t.Fatal("projected callback mutations or lost a transient boundary")
	}
}

func TestProjectionEmptyPatchAndRollback(t *testing.T) {
	b, _ := openTestBook(t)
	if err := b.Change(1, "seed", func(x *Tx) error { x.Put(Task{ID: "t"}); return nil }); err != nil {
		t.Fatal(err)
	}
	want := assertProjection(t, b, 1)
	before := b.verified
	var published int
	b.afterCommit = func() { published++ }
	var writes int64
	if err := b.db.QueryRow(`SELECT total_changes()`).Scan(&writes); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(100, "noop", func(x *Tx) error { clear(x.Tasks); return nil }); err != nil {
		t.Fatal(err)
	}
	var after int64
	if err := b.db.QueryRow(`SELECT total_changes()`).Scan(&after); err != nil || writes != after || b.verified != before || published != 0 {
		t.Fatalf("empty patch advanced persistent state or woke observers: %v", err)
	}
	abort := errors.New("abort")
	if _, err := b.db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		t.Fatal(err)
	}
	for _, fault := range []string{"callback", "insert", "cas", "marshal", "invalid-mark", "commit"} {
		t.Run(fault, func(t *testing.T) {
			calls, inserted := 0, false
			b.afterEventInsert = func(tx *sql.Tx) error {
				inserted = true
				switch fault {
				case "insert":
					return abort
				case "cas":
					_, err := tx.Exec(`UPDATE book_state SET head_sha256=?`, strings.Repeat("0", 64))
					return err
				case "commit":
					// Both writes succeed; the deferred constraint fails only at COMMIT.
					_, err := tx.Exec(`CREATE TEMP TABLE parent(id INTEGER PRIMARY KEY);
						CREATE TEMP TABLE child(id INTEGER REFERENCES parent DEFERRABLE INITIALLY DEFERRED);
						INSERT INTO child VALUES(1)`)
					if err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			defer func() { b.afterEventInsert = nil }()
			kind := fault
			if fault == "invalid-mark" {
				kind = "\xff" // an invalid mark cannot be encoded after insert
			}
			err := b.Change(2, kind, func(x *Tx) error {
				calls++
				x.Put(Task{ID: "ghost", Status: "done"})
				if fault == "callback" {
					return abort
				}
				if fault == "marshal" {
					x.Put(Sample{ID: "bad", Load: math.NaN()})
				}
				return nil
			})
			if err == nil || calls != 1 || inserted != (fault != "callback" && fault != "marshal") || published != 0 || b.verified != before || b.schema != 0 {
				t.Fatalf("rollback err=%v calls=%d inserted=%v published=%d", err, calls, inserted, published)
			}
			if fault == "commit" && !strings.Contains(err.Error(), "FOREIGN KEY") {
				t.Fatalf("expected deferred commit failure, got %v", err)
			}
			if got := assertProjection(t, b, 1); !reflect.DeepEqual(got, want) {
				t.Fatal("failed transaction changed the predecessor")
			}
		})
	}
	if err := b.Change(2, "ok", func(x *Tx) error { x.Put(Task{ID: "real"}); return nil }); err != nil || published != 1 {
		t.Fatalf("no clean retry after rollback: %v", err)
	}
	assertProjection(t, b, 2)
}

func TestProjectionConcurrentConnections(t *testing.T) {
	b, path := openTestBook(t)
	other, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var wg sync.WaitGroup
	var calls atomic.Int32
	const n = 20
	for _, db := range []*Book{b, other} {
		for range n {
			wg.Go(func() {
				err := db.Change(1, "append", func(x *Tx) error {
					calls.Add(1)
					if x.At != int64(x.Seq+1) || len(x.Requests) != x.Seq {
						return errors.New("stale callback predecessor")
					}
					x.Put(Request{ID: fmt.Sprint(x.Seq + 1)})
					return nil
				})
				if err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	if calls.Load() != 2*n || len(assertProjection(t, b, 2*n).Requests) != 2*n {
		t.Fatal("lost write or replayed callback")
	}
}

func TestProjectionProcessDeath(t *testing.T) {
	const child = "DF_BOOK_PROJECTION_CRASH"
	if stage := os.Getenv(child); stage != "" {
		b, err := OpenExisting(os.Getenv(child + "_PATH"))
		if err != nil {
			t.Fatal(err)
		}
		if stage == "insert" {
			b.afterEventInsert = func(*sql.Tx) error { os.Exit(72); return nil }
		} else {
			b.afterCommit = func() { os.Exit(73) }
		}
		err = b.Change(2, "child", func(x *Tx) error { x.Put(Request{ID: "child"}); return nil })
		t.Fatalf("child did not exit at fault: %v", err)
	}
	for _, stage := range []string{"insert", "commit"} {
		t.Run(stage, func(t *testing.T) {
			b, path := openTestBook(t)
			if err := b.Change(1, "seed", func(x *Tx) error { x.Put(Request{ID: "parent"}); return nil }); err != nil {
				t.Fatal(err)
			}
			b.Close()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProjectionProcessDeath$")
			cmd.Env = append(os.Environ(), child+"="+stage, child+"_PATH="+path)
			out, err := cmd.CombinedOutput()
			want := 1
			if stage == "commit" {
				want = 2
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 71+want {
				t.Fatalf("child fault: %v %s", err, out)
			}
			cold, err := OpenExisting(path)
			if err != nil {
				t.Fatal(err)
			}
			defer cold.Close()
			s := assertProjection(t, cold, want)
			if len(s.Requests) != want || (s.Requests["child"].ID != "") != (stage == "commit") {
				t.Fatal("did not recover old/old or new/new")
			}
		})
	}
}

func TestProjectionStrictLegacyReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "book.db")
	if _, _, err := ReadLegacy(path); err == nil {
		t.Fatal("accepted missing Book")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("legacy read created a missing Book")
	}
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, _, err := ReadLegacy(path); err == nil {
		t.Fatal("accepted current Book in legacy mode")
	}
	if err := b.Change(5, "legacy", func(x *Tx) error { x.Put(Task{ID: "t", Status: "queued"}); return nil }); err != nil {
		t.Fatal(err)
	}
	want := assertProjection(t, b, 1)
	if _, err := b.db.Exec(`DROP TABLE book_state; PRAGMA user_version=0`); err != nil {
		t.Fatal(err)
	}
	for _, open := range []func(string) (*Book, error){Open, OpenExisting} {
		if bad, err := open(path); err == nil {
			bad.Close()
			t.Fatal("silently upgraded legacy Book")
		}
	}
	got, head, err := ReadLegacy(path)
	if err != nil || !reflect.DeepEqual(got, want) || head != b.verified.hash {
		t.Fatalf("legacy replay: %v", err)
	}
	if _, err := b.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET sha256='bad'`); err != nil {
		t.Fatal(err)
	}
	if err := ensureBookObjects(b.db); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadLegacy(path); err == nil {
		t.Fatal("accepted broken legacy chain")
	}
}

func TestProjectionHistoricalImportAndContinuation(t *testing.T) {
	b, path := openTestBook(t)
	if err := appendRawEvent(t, b, "book.SpecReview", "SR1", "legacy", []byte(`{"Projects":{"df":{"ID":"df"}},"SpecReviews":{"SR1":{"ID":"SR1","Project":"df","CaseID":"legacy","Round":1,"SpecPath":"old.md","Status":"pass","RunID":"historical","At":1}}}`)); err != nil {
		t.Fatal(err)
	}
	before := assertProjection(t, b, 1)
	if err := appendRawEvent(t, b, "book.Task", "T1", "task", []byte(`{"tasks":{"T1":{"ID":"T1","Status":"queued"}}}`)); err != nil {
		t.Fatal(err)
	}
	current := assertProjection(t, b, 2)
	if got, err := b.View(1); err != nil || !reflect.DeepEqual(got, before) || !reflect.DeepEqual(b.live, current) || b.verified.seq != 2 {
		t.Fatalf("historical view must return the prefix but cache the current head: %v", err)
	}
	if got, err := b.View(0); err != nil || got.SpecReviews["SR1"].RunID != "historical" || len(got.Changes) != 1 || got.Changes[0] != (Transition{"T1", "queued", 2}) {
		t.Fatalf("historical import not visible: %v", err)
	}
	b.Close()
	cold, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	if err := cold.Change(3, "start", func(x *Tx) error { x.Put(Task{ID: "T1", Status: "running"}); return nil }); err != nil {
		t.Fatal(err)
	}
	assertProjection(t, cold, 3)
}

func TestProjectionCanonicalBytes(t *testing.T) {
	p, err := marshalProjection(State{})
	if err != nil || string(p) != `{"changes":null,"state":{},"transient":false}` {
		t.Fatalf("genesis envelope: %s %v", p, err)
	}
	const golden = "0c70ede2d01dcecb81e01f6b646bb896091db89041321af2ec81dd8f20c7f682"
	if projectionDigest(1, 0, "", 0, p) != golden {
		t.Fatal("format-1 digest changed")
	}
	for _, sum := range []string{projectionDigest(2, 0, "", 0, p), projectionDigest(1, 1, "", 0, p),
		projectionDigest(1, 0, "h", 0, p), projectionDigest(1, 0, "", 1, p), projectionDigest(1, 0, "", 0, append(p, ' '))} {
		if sum == golden {
			t.Fatal("unbound digest field")
		}
	}
	s := allFacts()
	s.Seq, s.Last = 1, 2
	s.History = []Mark{{At: 2, Kind: "seed"}}
	s.Changes = []Transition{{"T10", "running", 2}, {"T2", "queued", 2}}
	s.Tasks["empty"] = Task{ID: "empty", Deps: []string{}, AllowedPaths: []string{}}
	s.Leases["released"] = Lease{ID: "released", Runs: []string{}}
	s.SpecReviews["empty"] = SpecReview{ID: "empty", AuthorFamilies: []string{}, Members: []SpecReviewMember{}, Findings: []SpecFinding{{FoundBy: []string{}, RunIDs: []string{}}}}
	s.Samples["empty"] = Sample{ID: "empty", Runs: map[string]Usage{}}
	s.Queues["empty"] = Queue{ID: "empty", Rows: []Candidate{{Needs: []string{}}}, Quota: map[string]int{}}
	p, err = marshalProjection(s)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		q, err := marshalProjection(cloneState(s))
		if err != nil || !bytes.Equal(q, p) {
			t.Fatal("unstable canonical encoding")
		}
	}
	got, err := decodeProjection(projectionHead{seq: 1, last: 2}, p)
	if err != nil || !reflect.DeepEqual(got, s) {
		t.Fatalf("lost durable maps or empty collections: %v", err)
	}
}

func rejectProjectionViews(t *testing.T, b *Book) {
	t.Helper()
	pinned := b.verified
	for _, at := range []int64{1, 0} {
		if got, err := b.View(at); err == nil || !reflect.DeepEqual(got, State{}) {
			t.Fatalf("View(%d) exposed a damaged Book: seq=%d err=%v", at, got.Seq, err)
		}
		if b.schema != 0 || !reflect.DeepEqual(b.live, State{}) || b.verified != pinned {
			t.Fatalf("View(%d) retained suspect state or lost the continuity pin", at)
		}
	}
}

func rejectProjectionChange(t *testing.T, b *Book) {
	t.Helper()
	calls := 0
	for range 2 { // invalidating the cache must not forget a verified head
		if err := b.Change(0, "must-fail", func(x *Tx) error {
			calls++
			x.Put(Task{ID: "ghost"})
			return nil
		}); err == nil || calls != 0 {
			t.Fatalf("exposed corrupt prefix: calls=%d err=%v", calls, err)
		}
	}
}

func rejectProjectionOpen(t *testing.T, path string) {
	t.Helper()
	for _, open := range []func(string) (*Book, error){Open, OpenExisting} {
		if got, err := open(path); err == nil {
			got.Close()
			t.Fatal("opened or repaired damaged Book")
		}
	}
}

func TestProjectionRejectsSchemaDamage(t *testing.T) {
	for name, stmt := range map[string]string{
		"unsupported":       `PRAGMA user_version=2`,
		"partial":           `PRAGMA user_version=0`,
		"missing table":     `DROP TABLE book_state`,
		"missing singleton": `DELETE FROM book_state`,
		"extra singleton":   `PRAGMA ignore_check_constraints=ON; INSERT INTO book_state SELECT 2,format,seq,head_sha256,state_json,state_sha256,updated_at_ms FROM book_state`,
		"wrong format":      `PRAGMA ignore_check_constraints=ON; UPDATE book_state SET format=2`,
		"missing index":     `DROP INDEX wake`,
		"missing view":      `DROP VIEW queue_deviations`,
		"extra object":      `CREATE VIEW extra AS SELECT 1`,
		"missing trigger":   `DROP TRIGGER immutable`,
		"replaced trigger":  `DROP TRIGGER permanent; CREATE TRIGGER permanent BEFORE DELETE ON book_events BEGIN SELECT 1; END`,
		"extra trigger":     `CREATE TRIGGER skip BEFORE UPDATE ON book_state BEGIN SELECT RAISE(IGNORE); END`,
	} {
		t.Run(name, func(t *testing.T) {
			b, path := openTestBook(t)
			seedProjection(t, b, 2)
			if _, err := b.db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
			rejectProjectionViews(t, b)
			rejectProjectionOpen(t, path)
			rejectProjectionChange(t, b)
			if _, _, err := ReadLegacy(path); err == nil {
				t.Fatal("partial upgrade accepted as legacy")
			}
		})
	}
}

func TestProjectionRejectsInvalidEnvelope(t *testing.T) {
	for name, invalid := range map[string]string{
		"trailing":          `{"changes":null,"state":{},"transient":false} {}`,
		"noncanonical":      `{"changes":null, "state":{},"transient":false}`,
		"key order":         `{"state":{},"changes":null,"transient":false}`,
		"alias":             `{"Changes":null,"state":{},"transient":false}`,
		"escaped duplicate": `{"changes":null,"state":{},"st\u0061te":{},"transient":false}`,
		"missing member":    `{"state":{},"transient":false}`,
		"unknown":           `{"changes":null,"state":{"Last":5},"transient":false}`,
		"invalid genesis":   `{"changes":null,"state":{},"transient":true}`,
		"checksum":          `{"changes":null,"state":{},"transient":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			b, path := openTestBook(t)
			p := []byte(invalid)
			sum := projectionDigest(1, 0, "", 0, p)
			if name == "checksum" {
				sum = strings.Repeat("0", 64)
			}
			if _, err := b.db.Exec(`UPDATE book_state SET state_json=?,state_sha256=?`, p, sum); err != nil {
				t.Fatal(err)
			}
			rejectProjectionOpen(t, path)
			rejectProjectionChange(t, b)
		})
	}
}

func seedProjection(t *testing.T, b *Book, n int) {
	t.Helper()
	for range n {
		if err := b.Change(1, "seed", func(x *Tx) error {
			x.Put(Task{ID: fmt.Sprint(x.At), Status: "queued"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProjectionRequiresRealTail(t *testing.T) {
	for name, stmt := range map[string]string{
		"head":        `DROP TRIGGER immutable; UPDATE book_events SET entity_id='other' WHERE seq=3`,
		"predecessor": `DROP TRIGGER immutable; UPDATE book_events SET payload_json=x'7b7d' WHERE seq=2`,
		"gap":         `DROP TRIGGER permanent; DELETE FROM book_events WHERE seq=2`,
		"truncated":   `DROP TRIGGER permanent; DELETE FROM book_events`,
		"snapshot":    `UPDATE book_state SET state_json=x'7b7d'`,
		"stale":       "",
	} {
		t.Run(name, func(t *testing.T) {
			b, path := openTestBook(t)
			seedProjection(t, b, 3)
			if stmt == "" {
				// A replayable event without its matching singleton is still a split head.
				tx, err := b.db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				insertRawEvent(t, tx, "book.Task", "unpaired", "seed", []byte(`{"Tasks":{"unpaired":{"ID":"unpaired"}}}`))
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := b.db.Exec(stmt); err != nil {
					t.Fatal(err)
				}
				if err := ensureBookObjects(b.db); err != nil {
					t.Fatal(err)
				}
			}
			rejectProjectionViews(t, b)
			rejectProjectionOpen(t, path)
			rejectProjectionChange(t, b)
		})
	}
}

func TestProjectionRejectsRollbackAndSubstitution(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprint("replace=", replace), func(t *testing.T) {
			b, path := openTestBook(t)
			seedProjection(t, b, 2)
			old := b.projectionCache
			seedProjection(t, b, 1)
			if _, err := b.db.Exec(`DROP TRIGGER permanent; DELETE FROM book_events WHERE seq=3`); err != nil {
				t.Fatal(err)
			}
			if err := ensureBookObjects(b.db); err != nil {
				t.Fatal(err)
			}
			p, err := marshalProjection(old.live)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.db.Exec(`UPDATE book_state SET seq=2,updated_at_ms=2,head_sha256=?,state_json=?,state_sha256=?`, old.verified.hash, p, old.verified.checksum); err != nil {
				t.Fatal(err)
			}
			if replace {
				other, err := OpenExisting(path)
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				if err := other.Change(3, "other", func(x *Tx) error { x.Put(Task{ID: "substitute"}); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			rejectProjectionChange(t, b)
		})
	}
}

func TestProjectionChecksAllUnseenEvents(t *testing.T) {
	for _, seq := range []int{1, 3} { // previously pinned event and unseen interior event
		t.Run(fmt.Sprint(seq), func(t *testing.T) {
			b, path := openTestBook(t)
			seedProjection(t, b, 1)
			writer, err := OpenExisting(path)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			seedProjection(t, writer, 5)
			// The tail and predecessor are intact. Even the schema cookie is restored.
			if _, err := writer.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET entity_id='other' WHERE seq=?`, seq); err != nil {
				t.Fatal(err)
			}
			if err := ensureBookObjects(writer.db); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.db.Exec(fmt.Sprintf(`PRAGMA schema_version=%d`, b.schema)); err != nil {
				t.Fatal(err)
			}
			rejectProjectionChange(t, b)
		})
	}
}

func TestProjectionViewsRecheckFile(t *testing.T) {
	t.Run("path", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 2)
		if err := os.Link(path, path+".alias"); err != nil {
			t.Fatal(err)
		}
		if err := b.checkProjectionPath(); !errors.Is(err, ErrDenied) {
			t.Fatalf("multiply-linked path accepted: %v", err)
		}
		rejectProjectionViews(t, b)
	})
	t.Run("pooled FD", func(t *testing.T) {
		b, _ := openTestBook(t)
		seedProjection(t, b, 2)
		// Simulate a link appearing only during inspection of the SQLite FD.
		stat := fstatBookFD
		defer func() { fstatBookFD = stat }()
		fstatBookFD = func(fd int, st *unix.Stat_t) error {
			err := stat(fd, st)
			st.Nlink = 2
			return err
		}
		rejectProjectionViews(t, b)
	})
}

func TestProjectionNoSplitOnPathChange(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 1)
	if err := b.Change(2, "move", func(x *Tx) error {
		x.Put(Task{ID: "lost"})
		if err := os.Rename(path, path+".moved"); err != nil {
			t.Fatal(err)
		}
		return nil
	}); err == nil {
		t.Fatal("committed after the pinned file moved")
	}
	if err := os.Rename(path+".moved", path); err != nil {
		t.Fatal(err)
	}
	assertProjection(t, b, 1)
}

func TestProjectionTimestampBounds(t *testing.T) {
	b, _ := openTestBook(t)
	if err := b.Change(-1, "negative", func(*Tx) error { t.Fatal("negative time"); return nil }); err == nil {
		t.Fatal("accepted negative time")
	}
	if err := b.Change(math.MaxInt64, "end", func(x *Tx) error { x.Put(Request{ID: "r"}); return nil }); err != nil {
		t.Fatal(err)
	}
	rejectProjectionChange(t, b)
	assertProjection(t, b, 1)
}
