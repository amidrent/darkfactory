package book

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPOSIXLockSurvivesIncompleteProcSnapshot(t *testing.T) {
	b, path := openTestBook(t)
	b.Close()
	owner, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	lock := unix.Flock_t{Type: unix.F_WRLCK, Start: 0x50000000, Len: 1}
	if err := unix.FcntlFlock(owner.Fd(), unix.F_SETLK, &lock); err != nil {
		t.Fatal(err)
	}
	// A moving system-wide /proc/locks listing omitted this process's entry.
	read := readProcLocks
	defer func() { readProcLocks = read }()
	readProcLocks = func() ([]byte, error) { return nil, nil }
	pin, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	retirePinnedBookFile(pin, b.fileID)
	if _, err := pin.Stat(); err != nil {
		t.Fatalf("closed the pin while a local record lock was held: %v", err)
	}
	if held, known := processHoldsPOSIXLock(b.fileID); !known || !held {
		t.Fatal("missed a lock visible in the owning descriptor's fdinfo")
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	bookFDState.mu.Lock()
	drainAndCloseDeferredBookFDsLocked(b.fileID)
	bookFDState.mu.Unlock()
	assertNoEventsBookFD(t, b.fileID)
}

func TestPrefix(t *testing.T) {
	b, err := Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Go(func() {
			if e := b.Change(100, "intake", func(x *Tx) error { x.Put(Request{ID: fmt.Sprint(i)}); return nil }); e != nil {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	if b.Change(0, "rollback", func(x *Tx) error { x.Put(Request{ID: "rollback"}); return errors.New("abort") }) == nil {
		t.Fatal("rollback")
	}
	for i := range 31 {
		s, e := b.View(int64(99 + i))
		if e != nil || len(s.Requests) != i || len(s.History) != i {
			t.Fatal(i, e)
		}
	}
	for _, op := range []string{"INSERT OR REPLACE INTO book_events SELECT * FROM book_events LIMIT 1", "UPDATE book_events SET ts=0", "DELETE FROM book_events"} {
		if _, e := b.db.Exec(op); e == nil {
			t.Fatal(op)
		}
	}
	if _, e := b.db.Exec("DROP TRIGGER immutable; UPDATE book_events SET ts=0 WHERE seq=1"); e != nil {
		t.Fatal(e)
	}
	if _, e := b.View(0); e == nil {
		t.Fatal("corruption")
	}
}
