package book

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"df3/internal/notify"
	"golang.org/x/sys/unix"
)

func rejectCurrent(t *testing.T, path string) {
	t.Helper()
	s, h, err := ReadCurrent(t.Context(), path)
	if err == nil || h != "" || !reflect.DeepEqual(s, State{}) {
		t.Fatalf("returned an unverified snapshot: seq=%d head=%q err=%v", s.Seq, h, err)
	}
}

func TestRejectProjectionHeadDrift(t *testing.T) {
	for _, drift := range []string{"sequence", "head", "time", "state bytes", "tail", "previous", "gap", "schema", "marker"} {
		t.Run(drift, func(t *testing.T) {
			b, path := openTestBook(t)
			seedProjection(t, b, 4)
			if _, _, err := ReadCurrent(t.Context(), path); err != nil {
				t.Fatal(err)
			}
			h := b.verified
			raw, err := marshalProjection(b.live)
			if err != nil {
				t.Fatal(err)
			}
			switch drift {
			case "sequence":
				h.seq++
			case "head":
				h.hash = strings.Repeat("a", 64)
			case "time":
				h.last++
			case "state bytes":
				raw = append(raw, ' ')
			case "tail", "previous", "gap":
				stmt := map[string]string{
					"tail":     `DROP TRIGGER immutable; UPDATE book_events SET entity_type='other' WHERE seq=4`,
					"previous": `DROP TRIGGER immutable; UPDATE book_events SET event_kind='other' WHERE seq=3`,
					"gap":      `DROP TRIGGER permanent; DELETE FROM book_events WHERE seq=3`,
				}[drift]
				if _, err := b.db.Exec(stmt); err != nil {
					t.Fatal(err)
				}
				if err := ensureBookObjects(b.db); err != nil {
					t.Fatal(err)
				}
			case "schema":
				if _, err := b.db.Exec(`DROP TRIGGER sequential; CREATE TRIGGER sequential BEFORE INSERT ON book_events BEGIN SELECT 1; END`); err != nil {
					t.Fatal(err)
				}
			case "marker":
				if _, err := b.db.Exec(`PRAGMA user_version=0`); err != nil {
					t.Fatal(err)
				}
			}
			// Even a fresh digest cannot make a split head or a noncanonical
			// envelope a valid snapshot.
			if _, err := b.db.Exec(`UPDATE book_state SET seq=?,head_sha256=?,updated_at_ms=?,state_json=?,state_sha256=?`,
				h.seq, h.hash, h.last, raw, projectionDigest(1, h.seq, h.hash, h.last, raw)); err != nil {
				t.Fatal(err)
			}
			rejectCurrent(t, path)
			rejectProjectionViews(t, b)
			rejectProjectionChange(t, b)
			rejectProjectionOpen(t, path)
			b.Close()
			assertNoEventsBookFD(t, b.fileID)
			assertCleanBookFDState(t, "rejected projection opens")
		})
	}
}

func TestReadCurrentVerifiesPrefixAndProjection(t *testing.T) {
	for _, warm := range []bool{false, true} {
		for _, defect := range []string{"prefix", "projection", "extra schema object"} {
			t.Run(fmt.Sprintf("warm=%t/%s", warm, defect), func(t *testing.T) {
				b, path := openTestBook(t)
				seedProjection(t, b, 6)
				if warm {
					if _, _, err := ReadCurrent(t.Context(), path); err != nil {
						t.Fatal(err)
					}
				}
				switch defect {
				case "prefix":
					if _, err := b.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET entity_id='wrong' WHERE seq=2`); err != nil {
						t.Fatal(err)
					}
					if err := ensureBookObjects(b.db); err != nil {
						t.Fatal(err)
					}
				case "projection":
					s := cloneState(b.live)
					delete(s.Tasks, "2")
					p, err := marshalProjection(s)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := b.db.Exec(`UPDATE book_state SET state_json=?,state_sha256=?`, p, projectionDigest(1, s.Seq, b.verified.hash, s.Last, p)); err != nil {
						t.Fatal(err)
					}
				case "extra schema object":
					if _, err := b.db.Exec(`CREATE VIEW unexpected AS SELECT 1`); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := b.db.Exec(fmt.Sprintf(`PRAGMA schema_version=%d`, b.schema)); err != nil {
					t.Fatal(err)
				}
				rejectCurrent(t, path)
				rejectCurrent(t, path)
				if defect == "extra schema object" {
					if _, err := b.View(0); err == nil {
						t.Fatal("warm view trusted a restored schema cookie")
					}
					rejectProjectionChange(t, b)
				}
			})
		}
	}
}

func TestCurrentRejectsRollbackAfterInvalidation(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 2)
	earlier := b.projectionCache
	seedProjection(t, b, 1)
	if _, _, err := ReadCurrent(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec(`DROP TRIGGER permanent; DELETE FROM book_events WHERE seq=3`); err != nil {
		t.Fatal(err)
	}
	rejectCurrent(t, path)
	if err := ensureBookObjects(b.db); err != nil {
		t.Fatal(err)
	}
	p, err := marshalProjection(earlier.live)
	if err != nil {
		t.Fatal(err)
	}
	h := earlier.verified
	if _, err := b.db.Exec(`UPDATE book_state SET seq=?,head_sha256=?,updated_at_ms=?,state_json=?,state_sha256=?`, h.seq, h.hash, h.last, p, h.checksum); err != nil {
		t.Fatal(err)
	}
	assertProjection(t, b, 2) // now self-consistent, but behind the verified head
	for range 2 {
		if _, _, err := ReadCurrent(t.Context(), path); !errors.Is(err, notify.ErrBookCorrupt) {
			t.Fatalf("lost continuity pin on invalidation: %v", err)
		}
	}
}

func TestCurrentCorruptCopyDoesNotAffectHistory(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 5)
	want, err := b.View(3)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	image, err := os.ReadFile(path) // checkpointed and closed, no open WAL copy
	if err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(filepath.Dir(path), "copy.db")
	if err := os.WriteFile(copyPath, image, 0600); err != nil {
		t.Fatal(err)
	}
	bad, err := OpenExisting(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	if _, err := bad.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET event_kind='wrong' WHERE seq=1`); err != nil {
		t.Fatal(err)
	}
	if err := ensureBookObjects(bad.db); err != nil {
		t.Fatal(err)
	}
	bad.Close()
	if _, _, err := ReadCurrent(t.Context(), copyPath); !errors.Is(err, notify.ErrBookCorrupt) {
		t.Fatalf("corrupt closed copy not diagnosed: %v", err)
	}
	original, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	if got, err := original.View(3); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("historical prefix changed: %v", err)
	}
}

func TestReadCurrentDetachedAndHistorical(t *testing.T) {
	b, path := openTestBook(t)
	if s, h, err := ReadCurrent(t.Context(), path); err != nil || h != "" || !reflect.DeepEqual(s, State{}) {
		t.Fatalf("empty state seq=%d err=%v", s.Seq, err)
	}
	payload, err := marshalPatch(allFacts())
	if err != nil {
		t.Fatal(err)
	}
	if err := appendRawEvent(t, b, "book.Task", "T2", "seed", payload); err != nil {
		t.Fatal(err)
	}
	prefix := assertProjection(t, b, 1)
	if err := b.Change(10, "sample", func(x *Tx) error { x.Put(Sample{ID: "second", At: 10}); return nil }); err != nil {
		t.Fatal(err)
	}
	want := assertProjection(t, b, 2)
	for range 3 {
		got, hash, err := ReadCurrent(t.Context(), path)
		if err != nil || hash != b.verified.hash || !reflect.DeepEqual(got, want) {
			t.Fatalf("incomplete read-only state: %v", err)
		}
		got.History[0].ID, got.Changes[0].ID = "mutated", "mutated"
		mutateFacts(got)
		if got, err := b.View(prefix.Last); err != nil || !reflect.DeepEqual(got, prefix) {
			t.Fatalf("historical replay: %v", err)
		}
		if got, err := b.View(0); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("warm projection: %v", err)
		}
	}
}

func TestReadCurrentReadOnlyAndPrivate(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 2)
	missing := filepath.Join(filepath.Dir(path), "missing", "book.db")
	rejectCurrent(t, missing)
	if _, err := os.Lstat(filepath.Dir(missing)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created missing directory: %v", err)
	}
	link := path + ".link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	rejectCurrent(t, link)
	if err := os.Link(path, path+".another"); err != nil {
		t.Fatal(err)
	}
	rejectCurrent(t, path)
	if err := os.Remove(path + ".another"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := ReadCurrent(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read: %v", err)
	}
	// Check both the OS access mode and SQLite's connection-local fence.
	db, err := openEventsDB(path, b.fileID)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Raw(func(raw any) error {
		_, _, err := verifyEventsConn(raw.(driver.Conn), b.fileID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var ro int
	if err := conn.QueryRowContext(t.Context(), `PRAGMA query_only`).Scan(&ro); err != nil || ro != 1 {
		t.Fatalf("query_only=%d: %v", ro, err)
	}
	if _, err := conn.ExecContext(t.Context(), `DELETE FROM book_state`); err == nil {
		t.Fatal("read-only reader mutated a Book")
	}
}

func TestReadCurrentPrivateReadOnlyDir(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 3)
	want, head := cloneState(b.live), b.verified.hash
	dir := filepath.Dir(path)
	chmod := func(mode os.FileMode) {
		t.Helper()
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	defer chmod(0700)
	if sealed, err := closedBook(path); err != nil || sealed {
		t.Fatalf("fixture must have a materialized WAL pair: sealed=%t err=%v", sealed, err)
	}
	check := func() {
		t.Helper()
		got, hash, err := ReadCurrent(t.Context(), path)
		if err != nil || hash != head || !reflect.DeepEqual(got, want) {
			t.Fatalf("private read-only directory: seq=%d hash=%q err=%v", got.Seq, hash, err)
		}
	}
	chmod(0500)
	check()
	check() // cached snapshot still validates the directory and journal
	rejectProjectionOpen(t, path)
	rejectProjectionChange(t, b)
	for _, mode := range []os.FileMode{0755, 0555, 0750, 0777} {
		chmod(mode)
		rejectCurrent(t, path)
		if _, err := Verify(path); !errors.Is(err, ErrBookSchema) {
			t.Fatalf("verify allowed %o: %v", mode, err)
		}
	}
	chmod(0700)
	if err := os.WriteFile(path+migrationJournalSuffix, nil, 0600); err != nil {
		t.Fatal(err)
	}
	chmod(0500)
	if _, _, err := ReadCurrent(t.Context(), path); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("read through migration: %v", err)
	}
	if _, err := Verify(path); !errors.Is(err, ErrBookBusy) {
		t.Fatalf("verified through migration: %v", err)
	}
	chmod(0700)
	if err := os.Remove(path + migrationJournalSuffix); err != nil {
		t.Fatal(err)
	}
	b.Close()
	chmod(0500)
	check() // checkpointed immutable read
	if guard, err := LockMaintenance(path); err == nil {
		_ = guard.Close()
		t.Fatal("maintenance allowed on 0500 directory")
	}
}

func TestReadCurrentClosedBookDoesNotCreateSidecars(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 3)
	want := assertProjection(t, b, 3)
	b.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, h, err := ReadCurrent(t.Context(), path)
		if err != nil || !reflect.DeepEqual(got, want) || h != b.verified.hash {
			t.Fatalf("closed Book: %v", err)
		}
	}
	page, err := EventsSinceFile(t.Context(), path, 0, 0, 1)
	if err != nil || page.HeadSeq != 3 {
		t.Fatalf("independent closed Book replay: %v", err)
	}
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(files) != 1 || files[0].Name() != filepath.Base(path) {
		t.Fatalf("read created sidecars: %v %v", files, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !slices.Equal(before, after) {
		t.Fatalf("read modified main: %v", err)
	}
	assertNoEventsBookFD(t, b.fileID)
}

func TestCurrentRejectsPartialOrNonWALImage(t *testing.T) {
	for _, defect := range []string{"missing object", "legacy", "not WAL", "orphan", "link"} {
		t.Run(defect, func(t *testing.T) {
			b, path := openTestBook(t)
			seedProjection(t, b, 1)
			switch defect {
			case "missing object":
				if _, err := b.db.Exec(`DROP VIEW runs`); err != nil {
					t.Fatal(err)
				}
			case "legacy":
				if _, err := b.db.Exec(`DROP TABLE book_state; PRAGMA user_version=0`); err != nil {
					t.Fatal(err)
				}
			case "not WAL":
				if _, err := b.db.Exec(`PRAGMA journal_mode=DELETE`); err != nil {
					t.Fatal(err)
				}
			}
			b.Close()
			if defect == "orphan" {
				if err := os.WriteFile(path+"-wal", nil, 0600); err != nil {
					t.Fatal(err)
				}
			} else if defect == "link" {
				if err := os.Symlink(path, path+"-shm"); err != nil {
					t.Fatal(err)
				}
			}
			rejectCurrent(t, path)
			if defect == "orphan" || defect == "link" {
				if err := os.Rename(path, path+".saved"); err != nil {
					t.Fatal(err)
				}
				if opened, err := Open(path); err == nil {
					opened.Close()
					t.Fatal("created main file beside abandoned sidecars")
				}
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("rejected creation left a file")
				}
			}
		})
	}
}

func TestPinnedDirAndReplacedInode(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 1)
	if dir, err := b.PinnedDir(); err != nil || dir != filepath.Dir(path) || !filepath.IsAbs(dir) {
		t.Fatalf("wrong directory: %q %v", dir, err)
	}
	if _, err := b.EventsSince(0, 0, 1); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if got, err := b.PinnedDir(); err == nil || got != "" {
		t.Fatal("exposed a replacement directory")
	}
	rejectProjectionViews(t, b)
	rejectProjectionChange(t, b)
	if _, err := b.EventsSince(0, 0, 1); err == nil {
		t.Fatal("read events from moved Book")
	}
	if _, _, err := b.InspectCursor(0, 0); err == nil {
		t.Fatal("inspected moved Book")
	}
	for _, read := range []func() (int, error){b.Count, b.Watermark} {
		if _, err := read(); err == nil {
			t.Fatal("read wake hint from moved Book")
		}
	}
	other.Close()
	if _, err := other.PinnedDir(); err == nil {
		t.Fatal("directory outlived handle")
	}
}

func expectMaintenanceBusy(t *testing.T, path string) {
	t.Helper()
	guard, err := LockMaintenance(path)
	if err == nil {
		_ = guard.Close()
		t.Fatal("maintenance admitted while generation in use")
	}
	if !errors.Is(err, ErrMaintenance) {
		t.Fatal(err)
	}
}

func assertFenced(t *testing.T, path string) {
	t.Helper()
	for _, open := range []func(string) (*Book, error){Open, OpenExisting} {
		b, err := open(path)
		if b != nil {
			b.Close()
		}
		if !errors.Is(err, ErrMaintenance) {
			t.Fatalf("writer not fenced: %v", err)
		}
	}
	if _, _, err := ReadCurrent(t.Context(), path); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("current reader not fenced: %v", err)
	}
	if _, _, err := ReadLegacy(path); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("legacy reader not fenced: %v", err)
	}
	if _, err := EventsSinceFile(t.Context(), path, 0, 0, 1); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("event reader not fenced: %v", err)
	}
}

func TestMaintenanceFence(t *testing.T) {
	const child = "DF_BOOK_MAINTENANCE_TEST"
	if path := os.Getenv(child); path != "" {
		expectMaintenanceBusy(t, path)
		assertFenced(t, path)
		return
	}
	b, path := openTestBook(t)
	seedProjection(t, b, 1)
	expectMaintenanceBusy(t, path)
	other, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	expectMaintenanceBusy(t, path)
	other.Close()
	guard, err := LockMaintenance(path)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	assertFenced(t, path)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMaintenanceFence$")
	cmd.Env = append(os.Environ(), child+"="+path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cross-process maintenance: %v\n%s", err, out)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if opened, err := Open(path); !errors.Is(err, ErrMaintenance) {
		opened.Close()
		t.Fatalf("creation during swap: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created a Book in the swap window")
	}
	if err := os.Rename(path+".old", path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+migrationJournalSuffix, []byte("swapped"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := guard.Close(); err != nil {
		t.Fatal(err)
	}
	assertFenced(t, path) // interrupted maintenance: no lock, but active journal
	recovery, err := LockMaintenance(path)
	if err != nil {
		t.Fatal(err)
	}
	defer recovery.Close()
	if err := os.Rename(path+migrationJournalSuffix, path+".archived"); err != nil {
		t.Fatal(err)
	}
	if err := recovery.Close(); err != nil {
		t.Fatal(err)
	}
	if s, _, err := ReadCurrent(t.Context(), path); err != nil || s.Seq != 1 {
		t.Fatalf("failed to reopen after release: seq=%d %v", s.Seq, err)
	}
}

func TestMaintenanceWaitsForWriterAndReaderClose(t *testing.T) {
	b, path := openTestBook(t)
	started, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	done := make(chan error, 1)
	go func() {
		done <- b.Change(1, "test", func(x *Tx) error {
			close(started)
			<-resume
			x.Put(Task{ID: "first"})
			return nil
		})
	}()
	awaitEventsTest(t, started)
	closed := make(chan struct{})
	go func() { b.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned with a checked-out writer")
	case <-time.After(30 * time.Millisecond):
	}
	expectMaintenanceBusy(t, path)
	release()
	if err := awaitEventsTest(t, done); err != nil {
		t.Fatal(err)
	}
	awaitEventsTest(t, closed)
	db, err := openEventsDB(path, b.fileID)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	expectMaintenanceBusy(t, path)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	expectMaintenanceBusy(t, path) // physical reader still idle in the pool
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	guard, err := LockMaintenance(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = guard.Close()
}

func TestCurrentConcurrentWriterAndReaders(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 1)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 12 {
				s, h, err := ReadCurrent(t.Context(), path)
				if err != nil || len(h) != 64 || s.Seq != len(s.Tasks) || int64(s.Seq) != s.Last || len(s.History) != s.Seq {
					t.Errorf("split snapshot: seq=%d tasks=%d last=%d err=%v", s.Seq, len(s.Tasks), s.Last, err)
					return
				}
				clear(s.Tasks)
				s.History[0].Kind = "changed"
			}
		})
	}
	seedProjection(t, b, 10)
	wg.Wait()
	if s, h, err := ReadCurrent(t.Context(), path); err != nil || h != b.verified.hash || !reflect.DeepEqual(s, b.live) {
		t.Fatalf("latest snapshot after concurrent calls: %v", err)
	}
	b.Close()
	assertNoEventsBookFD(t, b.fileID)
}

func TestCurrentRefusesUnverifiedPhysicalReader(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 1)
	if _, _, err := ReadCurrent(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	probe := fstatBookFD
	defer func() { fstatBookFD = probe }()
	fstatBookFD = func(fd int, st *unix.Stat_t) error {
		err := probe(fd, st)
		st.Nlink++
		return err
	}
	rejectCurrent(t, path)
}

func TestCurrentReadPlan(t *testing.T) {
	t.Parallel()
	b, path := openTestBook(t)
	seedProjection(t, b, 12)
	for name, stmt := range map[string]string{
		"singleton": `SELECT format,seq,head_sha256,state_json,state_sha256,updated_at_ms,(SELECT count(*) FROM main.book_state) FROM main.book_state WHERE singleton=1`,
		"tail":      `SELECT seq,ts,entity_type,entity_id,event_kind,payload_json,sha256_prev,sha256 FROM main.book_events ORDER BY seq DESC LIMIT 2`,
	} {
		rows, err := b.db.Query(`EXPLAIN ` + stmt)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ops []string
		for rows.Next() {
			var op string
			var other [7]sql.RawBytes
			if err := rows.Scan(&other[0], &op, &other[1], &other[2], &other[3], &other[4], &other[5], &other[6]); err != nil {
				t.Fatal(err)
			}
			ops = append(ops, op)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		t.Log(name, ops)
		if name == "singleton" && !slices.Contains(ops, "SeekRowid") || name == "tail" &&
			(!slices.Contains(ops, "Last") || !slices.Contains(ops, "DecrJumpZero") || slices.Contains(ops, "Rewind")) {
			t.Fatal("unexpected projection plan")
		}
	}
	for name, load := range map[string]func() (State, error){
		"View":        func() (State, error) { return b.View(0) },
		"ReadCurrent": func() (State, error) { s, _, err := ReadCurrent(t.Context(), path); return s, err },
	} {
		var times []time.Duration
		var cached *Mark
		for i := range 220 {
			start := time.Now()
			s, err := load()
			elapsed := time.Since(start)
			if err != nil || s.Seq != 12 {
				t.Fatalf("%s: seq=%d err=%v", name, s.Seq, err)
			}
			live := b.live
			if name == "ReadCurrent" {
				live = lastCurrent.Load().live
			}
			if i == 0 {
				cached = &live.History[0]
			}
			if cached != &live.History[0] || cached == &s.History[0] {
				t.Fatalf("%s replayed an unchanged prefix or returned shared history", name)
			}
			if i >= 20 {
				times = append(times, elapsed)
			}
		}
		slices.Sort(times)
		p, err := marshalProjection(b.live)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("fixture %s: n=%d bytes=%d p50=%v p95=%v", name, len(times), len(p), times[99], times[189])
	}
}
