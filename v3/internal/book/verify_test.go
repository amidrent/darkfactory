package book

import (
	"context"
	"database/sql"
	jsonv2 "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func receiptTestPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "verified.head")
}

func verifyTestState(t *testing.T, b *Book) State {
	t.Helper()
	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVerifyCurrentFullReplayWithoutCache(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 3)
	if err := b.Change(100, "facts", func(x *Tx) error {
		x.Put(Request{ID: "R1", Project: "p", Title: "title"})
		x.Put(Queue{ID: "Q1", At: 100, Rows: []Candidate{{ID: "T1", Needs: []string{}}}, Quota: map[string]int{"seat": 1}})
		x.Put(Sample{ID: "S1", Machine: "host", At: 100, Runs: map[string]Usage{}})
		x.Put(Proof{ID: "P2", Task: "T1"})
		x.Put(Proof{ID: "P1", Task: "T1"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := verifyTestState(t, b)
	wantHead := b.verified.hash
	wantStateSHA := b.verified.checksum
	res, err := Verify(path)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Format != projectionFormat || res.Seq != want.Seq || res.HeadSHA256 != wantHead ||
		res.StateSHA256 != wantStateSHA || res.Proofs != 2 || !reflect.DeepEqual(res.ProofIDs, []string{"P1", "P2"}) ||
		res.GreenProofs != 0 || !reflect.DeepEqual(res.State, want) {
		t.Fatalf("unexpected current verification: %+v", res)
	}
	// A repeated verification is independent of any Book cache and sees the
	// same snapshot even while the writer is open and WAL sidecars exist.
	res2, err := Verify(path)
	if err != nil || res2.HeadSHA256 != res.HeadSHA256 || res2.StateSHA256 != res.StateSHA256 {
		t.Fatalf("repeat verification: %+v %v", res2, err)
	}
	b.Close()
	res3, err := Verify(path)
	if err != nil || res3.HeadSHA256 != res.HeadSHA256 || !reflect.DeepEqual(res3.State, want) {
		t.Fatalf("closed verification: %+v %v", res3, err)
	}
	if _, _, err := ReadCurrent(t.Context(), path); err != nil {
		t.Fatalf("read current after verify: %v", err)
	}
}

func TestVerifyEmptyBook(t *testing.T) {
	b, path := openTestBook(t)
	b.Close()
	res, err := Verify(path)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Format != projectionFormat || res.Seq != 0 || res.HeadSHA256 != "" ||
		res.Proofs != 0 || len(res.ProofIDs) != 0 || !reflect.DeepEqual(res.State, State{}) ||
		!validBookHash(res.StateSHA256) {
		t.Fatalf("empty verification: %+v", res)
	}
}

func TestVerifyRejectsMilestoneSourceHeadMismatch(t *testing.T) {
	b, path := openTestBook(t)
	seedReplayMilestone(t, b, true)
	b.Close()
	if _, err := Verify(path); !errors.Is(err, ErrBookReduce) || !strings.Contains(err.Error(), "milestone source head mismatch at seq 3") {
		t.Fatalf("expected milestone source head reduction error, got %v", err)
	}
}

func TestVerifyDistinguishesPhases(t *testing.T) {
	t.Run("schema", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 2)
		if _, err := b.db.Exec(`CREATE VIEW unexpected AS SELECT 1`); err != nil {
			t.Fatal(err)
		}
		b.Close()
		if _, err := Verify(path); !errors.Is(err, ErrBookSchema) {
			t.Fatalf("expected ErrBookSchema, got %v", err)
		}
	})
	t.Run("version", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 1)
		if _, err := b.db.Exec(`PRAGMA user_version=0`); err != nil {
			t.Fatal(err)
		}
		b.Close()
		if _, err := Verify(path); !errors.Is(err, ErrBookSchema) {
			t.Fatalf("expected ErrBookSchema, got %v", err)
		}
	})
	t.Run("chain interior", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 4)
		if _, err := b.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET event_kind='changed' WHERE seq=2`); err != nil {
			t.Fatal(err)
		}
		if err := ensureBookObjects(b.db); err != nil {
			t.Fatal(err)
		}
		b.Close()
		if _, err := Verify(path); !errors.Is(err, ErrBookChain) {
			t.Fatalf("expected ErrBookChain, got %v", err)
		}
	})
	t.Run("chain gap", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 3)
		if _, err := b.db.Exec(`DROP TRIGGER permanent; DELETE FROM book_events WHERE seq=2`); err != nil {
			t.Fatal(err)
		}
		if err := ensureBookObjects(b.db); err != nil {
			t.Fatal(err)
		}
		b.Close()
		if _, err := Verify(path); !errors.Is(err, ErrBookChain) {
			t.Fatalf("expected ErrBookChain, got %v", err)
		}
	})
	t.Run("reduce", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 1)
		if err := appendRawEvent(t, b, "book.Task", "bad", "bad", []byte(`{}`)); err == nil {
			t.Fatal("accepted empty patch fixture")
		}
		b.Close()
		if _, err := Verify(path); !errors.Is(err, ErrBookReduce) {
			t.Fatalf("expected ErrBookReduce, got %v", err)
		}
	})
	t.Run("state digest", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 2)
		if _, err := b.db.Exec(`UPDATE book_state SET state_sha256=?`, strings.Repeat("f", 64)); err != nil {
			t.Fatal(err)
		}
		b.Close()
		if _, err := Verify(path); !errors.Is(err, ErrBookStateMismatch) {
			t.Fatalf("expected ErrBookStateMismatch, got %v", err)
		}
	})
	t.Run("state bytes", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 3)
		s := cloneState(b.live)
		delete(s.Tasks, "1")
		p, err := marshalProjection(s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.db.Exec(`UPDATE book_state SET state_json=?,state_sha256=?`,
			p, projectionDigest(1, s.Seq, b.verified.hash, s.Last, p)); err != nil {
			t.Fatal(err)
		}
		b.Close()
		if _, err := Verify(path); !errors.Is(err, ErrBookStateMismatch) {
			t.Fatalf("expected ErrBookStateMismatch, got %v", err)
		}
	})
	t.Run("valid stale projection", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 1)
		h := b.verified
		raw, err := marshalProjection(b.live)
		if err != nil || projectionDigest(projectionFormat, h.seq, h.hash, h.last, raw) != h.checksum {
			t.Fatalf("invalid prefix fixture: %v", err)
		}
		seedProjection(t, b, 1)
		// Restore the complete valid seq=1 envelope, not just a damaged
		// digest. Only comparison with the seq=2 replay should reject it.
		if _, err := b.db.Exec(`UPDATE book_state SET seq=?,head_sha256=?,updated_at_ms=?,state_json=?,state_sha256=?`,
			h.seq, h.hash, h.last, raw, h.checksum); err != nil {
			t.Fatal(err)
		}
		b.Close()
		if _, err := Verify(path); !errors.Is(err, ErrBookStateMismatch) || !strings.Contains(err.Error(), "differs from full replay") {
			t.Fatalf("expected replay mismatch, got %v", err)
		}
	})
	t.Run("busy maintenance", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 1)
		b.Close()
		guard, err := LockMaintenance(path)
		if err != nil {
			t.Fatal(err)
		}
		_, verifyErr := Verify(path)
		_ = guard.Close()
		if !errors.Is(verifyErr, ErrBookBusy) {
			t.Fatalf("expected ErrBookBusy, got %v", verifyErr)
		}
	})
	t.Run("missing path", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "private", "missing.db")
		if _, err := Verify(missing); !errors.Is(err, ErrBookSchema) {
			t.Fatalf("expected ErrBookSchema, got %v", err)
		}
		if _, err := os.Lstat(filepath.Dir(missing)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("verify created missing directory: %v", err)
		}
	})
}

func TestVerifyRejectsSymlinkAndHardlink(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 1)
	b.Close()
	link := path + ".link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(link); !errors.Is(err, ErrBookSchema) {
		t.Fatalf("symlink accepted: %v", err)
	}
	if err := os.Link(path, path+".other"); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(path); !errors.Is(err, ErrBookSchema) {
		t.Fatalf("hardlink accepted: %v", err)
	}
	if err := os.Remove(path + ".other"); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyLegacyExplicitMode(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 2)
	want := verifyTestState(t, b)
	wantHead := b.verified.hash
	b.Close()
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP TABLE book_state; PRAGMA user_version=0`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(path); !errors.Is(err, ErrBookSchema) {
		t.Fatalf("current mode accepted legacy Book: %v", err)
	}
	res, err := VerifyLegacy(path)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Format != 0 || res.Seq != want.Seq || res.HeadSHA256 != wantHead ||
		!validBookHash(res.StateSHA256) || res.Proofs != 0 || !reflect.DeepEqual(res.State, want) {
		t.Fatalf("legacy verification: %+v", res)
	}
	receipt := receiptTestPath(t)
	if err := PinVerifiedHead(t.Context(), path, receipt); !errors.Is(err, ErrBookSchema) {
		t.Fatalf("legacy pin accepted: %v", err)
	}
	if _, err := os.Stat(receipt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy pin created receipt: %v", err)
	}
	data, err := jsonv2.Marshal(HeadReceipt{headReceiptVersion, 0, res.Seq, res.HeadSHA256, res.StateSHA256})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(receipt, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWithReceipt(t.Context(), path, receipt, true); err != nil {
		t.Fatalf("legacy receipt continuity: %v", err)
	}
	// A broken interior event must fail legacy replay too.
	raw, err = sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP TRIGGER immutable; UPDATE book_events SET entity_id='changed' WHERE seq=1`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := ensureBookObjects(raw); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyLegacy(path); !errors.Is(err, ErrBookChain) {
		t.Fatalf("expected ErrBookChain for altered legacy event, got %v", err)
	}
}

func TestVerifyLegacyRejectsCurrentBook(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 1)
	b.Close()
	if _, err := VerifyLegacy(path); !errors.Is(err, ErrBookSchema) {
		t.Fatalf("expected ErrBookSchema, got %v", err)
	}
}

func TestHeadReceiptContinuityAndTamper(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 2)
	b.Close()
	seq2Image, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	receiptPath := receiptTestPath(t)
	verify := func() (VerifyResult, error) { return VerifyWithReceipt(t.Context(), path, receiptPath, false) }
	pin := func() error { return PinVerifiedHead(t.Context(), path, receiptPath) }
	if _, err := verify(); !errors.Is(err, ErrBookChain) {
		t.Fatalf("accepted missing receipt: %v", err)
	}
	if err := pin(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(receiptPath); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 {
		t.Fatalf("receipt mode: %v %v", fi, err)
	}
	if _, err := verify(); err != nil {
		t.Fatalf("unchanged receipt: %v", err)
	}
	// Advance the chain: the old receipt is still a verified prefix.
	b, err = OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []int64{10, 20} {
		if err := b.Change(at, "seed", func(x *Tx) error {
			x.Put(Task{ID: string(rune('A' + at)), Status: "queued"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	b.Close()
	res4, err := verify()
	if err != nil || res4.Seq != 4 {
		t.Fatalf("descendant verify: %+v %v", res4, err)
	}
	if err := pin(); err != nil {
		t.Fatal(err)
	}
	pinned, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	// A valid rollback behind the receipt must fail without rewriting it.
	if err := os.WriteFile(path, seq2Image, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := verify(); !errors.Is(err, ErrBookChain) {
		t.Fatalf("expected receipt rollback ErrBookChain, got %v", err)
	}
	if err := pin(); !errors.Is(err, ErrBookChain) {
		t.Fatalf("regressive pin: %v", err)
	}
	reopened, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.ValidateCurrentWithReceipt(t.Context(), receiptPath); !errors.Is(err, ErrBookChain) {
		t.Fatalf("rollback accepted on reopen: %v", err)
	}
	reopened.Close()
	after, err := os.ReadFile(receiptPath)
	if err != nil || string(after) != string(pinned) {
		t.Fatalf("failed verify rewrote receipt: %v", err)
	}
	// A same-length replacement with a different valid head also fails.
	other, otherPath := openTestBook(t)
	seedProjection(t, other, 4)
	other.Close()
	otherImage, err := os.ReadFile(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, otherImage, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := verify(); !errors.Is(err, ErrBookChain) {
		t.Fatalf("expected replaced head ErrBookChain, got %v", err)
	}
	if err := pin(); !errors.Is(err, ErrBookChain) {
		t.Fatalf("conflicting pin: %v", err)
	}
	// Receipt tampering fails closed and is not repaired.
	if err := os.WriteFile(receiptPath, []byte(`{"version":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	beforeTamper, _ := os.ReadFile(receiptPath)
	if _, err := verify(); !errors.Is(err, ErrBookChain) {
		t.Fatalf("tampered receipt accepted: %v", err)
	}
	if err := pin(); !errors.Is(err, ErrBookChain) {
		t.Fatalf("tampered receipt repaired: %v", err)
	}
	if afterTamper, _ := os.ReadFile(receiptPath); string(afterTamper) != string(beforeTamper) {
		t.Fatal("tampered receipt was rewritten")
	}
}

func TestPinVerifiedHeadSerializedAndFenced(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 2)
	b.Close()
	receipt := receiptTestPath(t)
	guard, err := LockMaintenance(path)
	if err != nil {
		t.Fatal(err)
	}
	err = PinVerifiedHead(t.Context(), path, receipt)
	_ = guard.Close()
	if !errors.Is(err, ErrBookBusy) {
		t.Fatalf("pin during maintenance: %v", err)
	}
	if _, err := os.Stat(receipt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published during maintenance: %v", err)
	}
	// No writer is open. At the post-commit proof gate, the verification
	// reader itself must still exclude maintenance and other publishers.
	_, err = VerifyAndPin(t.Context(), path, receipt, func(State) error {
		expectMaintenanceBusy(t, path)
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancel()
		if err := PinVerifiedHead(ctx, path, receipt); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("second publisher did not wait on receipt lock: %v", err)
		}
		return ErrBookProof
	})
	if !errors.Is(err, ErrBookProof) {
		t.Fatalf("proof gate: %v", err)
	}
	if _, err := os.Stat(receipt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published despite failed proof: %v", err)
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if err := PinVerifiedHead(t.Context(), path, receipt); err != nil {
				t.Errorf("concurrent pin: %v", err)
			}
		})
	}
	wg.Wait()
	if got, err := VerifyWithReceipt(t.Context(), path, receipt, false); err != nil || got.Seq != 2 {
		t.Fatalf("published receipt seq=%d: %v", got.Seq, err)
	}
	entries, err := os.ReadDir(filepath.Dir(receipt))
	if err != nil || len(entries) != 2 || entries[0].Name() != filepath.Base(receipt) || entries[1].Name() != filepath.Base(receipt)+".lock" {
		t.Fatalf("unexpected receipt files: %v %v", entries, err)
	}
}

func TestHeadReceiptProtection(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 1)
	receipt := receiptTestPath(t)
	if err := PinVerifiedHead(t.Context(), path, receipt); err != nil {
		t.Fatal(err)
	}
	reject := func(name string) {
		t.Helper()
		if _, err := VerifyWithReceipt(t.Context(), path, name, false); !errors.Is(err, ErrBookChain) {
			t.Fatalf("unsafe receipt accepted: %v", err)
		}
		if err := PinVerifiedHead(t.Context(), path, name); !errors.Is(err, ErrBookChain) {
			t.Fatalf("unsafe receipt pinned: %v", err)
		}
	}
	// A protected copy does not need a writable directory or a lock file.
	copyPath := receiptTestPath(t)
	raw, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(copyPath)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	if _, err := VerifyWithReceipt(t.Context(), path, copyPath, false); err != nil {
		t.Fatalf("read-only receipt: %v", err)
	}
	if err := PinVerifiedHead(t.Context(), path, copyPath); !errors.Is(err, ErrBookChain) {
		t.Fatalf("pin allowed in read-only receipt directory: %v", err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatalf("created receipt directory sidecars: %v %v", files, err)
	}
	if err := os.Link(receipt, receipt+".alias"); err != nil {
		t.Fatal(err)
	}
	reject(receipt)
	if err := os.Remove(receipt + ".alias"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(receipt, 0644); err != nil {
		t.Fatal(err)
	}
	reject(receipt)
	if err := os.Chmod(receipt, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(receipt, receipt+".link"); err != nil {
		t.Fatal(err)
	}
	reject(receipt + ".link")
	if err := unix.Mkfifo(receipt+".fifo", 0600); err != nil {
		t.Fatal(err)
	}
	reject(receipt + ".fifo")
	if err := os.Link(receipt+".lock", receipt+".other-lock"); err != nil {
		t.Fatal(err)
	}
	if err := PinVerifiedHead(t.Context(), path, receipt); !errors.Is(err, ErrBookChain) {
		t.Fatalf("hardlinked lock file: %v", err)
	}
}

func TestPinPropagatesDirectorySyncFailure(t *testing.T) {
	b, path := openTestBook(t)
	b.Close()
	result, err := Verify(path)
	if err != nil {
		t.Fatal(err)
	}
	// O_PATH permits relative staging and rename but not fsync on the FD.
	fd, err := unix.Open(t.TempDir(), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	r := receiptFile{dir: os.NewFile(uintptr(fd), "dir"), name: "head"}
	defer r.close()
	if err := r.publish(t.Context(), nil, result); !errors.Is(err, ErrBookBusy) || !errors.Is(err, unix.EBADF) {
		t.Fatalf("directory sync failure ignored: %v", err)
	}
}

func TestVerifyNoWritesOnCorruption(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 3)
	if _, err := b.db.Exec(`UPDATE book_state SET state_sha256=?`, strings.Repeat("e", 64)); err != nil {
		t.Fatal(err)
	}
	b.Close()
	dir := filepath.Dir(path)
	snapshot := func() ([]string, map[string]string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(entries))
		files := make(map[string]string, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
			raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			files[entry.Name()] = string(raw)
		}
		return names, files
	}
	namesBefore, filesBefore := snapshot()
	if _, err := Verify(path); !errors.Is(err, ErrBookStateMismatch) {
		t.Fatalf("expected ErrBookStateMismatch, got %v", err)
	}
	namesAfter, filesAfter := snapshot()
	if !reflect.DeepEqual(namesBefore, namesAfter) || !reflect.DeepEqual(filesBefore, filesAfter) {
		t.Fatalf("corrupt verification wrote files: before=%v after=%v", namesBefore, namesAfter)
	}
	if _, err := os.Lstat(path + ".head"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt verification created receipt: %v", err)
	}
}

func TestValidateCurrentRejectsInteriorTamper(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 3)
	if err := b.ValidateCurrent(t.Context()); err != nil {
		t.Fatalf("valid current: %v", err)
	}
	if _, err := b.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET event_kind='changed' WHERE seq=2`); err != nil {
		t.Fatal(err)
	}
	if err := ensureBookObjects(b.db); err != nil {
		t.Fatal(err)
	}
	if err := b.ValidateCurrent(t.Context()); !errors.Is(err, ErrBookChain) {
		t.Fatalf("expected ErrBookChain, got %v", err)
	}
	b.Close()
	if _, err := Verify(path); !errors.Is(err, ErrBookChain) {
		t.Fatalf("expected ErrBookChain, got %v", err)
	}
}

func TestValidateCurrentRejectsReplacedGeneration(t *testing.T) {
	for _, moveDir := range []bool{false, true} {
		b, path := openTestBook(t)
		seedProjection(t, b, 1)
		if moveDir {
			dir := filepath.Dir(path)
			if err := os.Rename(dir, dir+".old"); err != nil {
				t.Fatal(err)
			}
		} else {
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if err := os.Rename(path+suffix, path+suffix+".old"); err != nil {
					t.Fatal(err)
				}
			}
		}
		other, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		seedProjection(t, other, 1)
		if _, err := Verify(path); err != nil {
			t.Fatalf("invalid replacement fixture: %v", err)
		}
		if err := b.ValidateCurrent(t.Context()); !errors.Is(err, ErrBookSchema) {
			t.Fatalf("accepted replacement (dir=%t): %v", moveDir, err)
		}
		other.Close()
		b.Close()
	}
}

// Cancel on a per-row context check, not after a timing-dependent sleep.
type cancelDuringReplay struct {
	context.Context
	cancel context.CancelFunc
	checks atomic.Int32
}

func (c *cancelDuringReplay) Err() error {
	if c.checks.Add(1) == 64 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestVerifyContextCancelledMidScan(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 96)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result, err := VerifyContext(&cancelDuringReplay{Context: ctx, cancel: cancel}, path)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrBookChain) || result.OK {
		t.Fatalf("cancelled scan reported success or corruption: %v", err)
	}
	if _, err := Verify(path); err != nil {
		t.Fatalf("reader not reusable after cancellation: %v", err)
	}
}

func TestVerifyContextCancellation(t *testing.T) {
	b, path := openTestBook(t)
	seedProjection(t, b, 1)
	b.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := VerifyContext(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
