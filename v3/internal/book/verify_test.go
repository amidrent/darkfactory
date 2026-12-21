package book

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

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
	t.Run("state head", func(t *testing.T) {
		b, path := openTestBook(t)
		seedProjection(t, b, 2)
		if _, err := b.db.Exec(`UPDATE book_state SET seq=1`); err != nil {
			t.Fatal(err)
		}
		b.Close()
		if _, err := Verify(path); !errors.Is(err, ErrBookStateMismatch) {
			t.Fatalf("expected ErrBookStateMismatch, got %v", err)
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
	if err := PinVerifiedHead(path, res); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyLegacy(path); err != nil {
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
	res2, err := Verify(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := PinVerifiedHead(path, res2); err != nil {
		t.Fatal(err)
	}
	receiptPath := HeadReceiptPath(path)
	if fi, err := os.Lstat(receiptPath); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 {
		t.Fatalf("receipt mode: %v %v", fi, err)
	}
	if _, err := Verify(path); err != nil {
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
	res4, err := Verify(path)
	if err != nil || res4.Seq != 4 {
		t.Fatalf("descendant verify: %+v %v", res4, err)
	}
	if err := PinVerifiedHead(path, res4); err != nil {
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
	if _, err := Verify(path); !errors.Is(err, ErrBookChain) {
		t.Fatalf("expected receipt rollback ErrBookChain, got %v", err)
	}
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
	if _, err := Verify(path); !errors.Is(err, ErrBookChain) {
		t.Fatalf("expected replaced head ErrBookChain, got %v", err)
	}
	// Pin refuses conflicting, older or regressive receipts.
	conflict := res2
	conflict.HeadSHA256 = strings.Repeat("c", 64)
	if err := PinVerifiedHead(path, conflict); !errors.Is(err, ErrBookChain) {
		t.Fatalf("conflicting pin: %v", err)
	}
	if err := PinVerifiedHead(path, VerifyResult{OK: true, Format: 1, Seq: 1, HeadSHA256: strings.Repeat("a", 64), StateSHA256: strings.Repeat("b", 64)}); !errors.Is(err, ErrBookChain) {
		t.Fatalf("regressive pin: %v", err)
	}
	// Receipt tampering fails closed and is not repaired.
	if err := os.WriteFile(receiptPath, []byte(`{"version":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	beforeTamper, _ := os.ReadFile(receiptPath)
	if _, err := Verify(path); !errors.Is(err, ErrBookChain) {
		t.Fatalf("tampered receipt accepted: %v", err)
	}
	if afterTamper, _ := os.ReadFile(receiptPath); string(afterTamper) != string(beforeTamper) {
		t.Fatal("tampered receipt was rewritten")
	}
	if err := os.Chmod(receiptPath, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(path); !errors.Is(err, ErrBookChain) {
		t.Fatalf("unsafe receipt mode accepted: %v", err)
	}
	if err := os.Remove(receiptPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, receiptPath); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(path); !errors.Is(err, ErrBookChain) {
		t.Fatalf("symlink receipt accepted: %v", err)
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
	if _, err := os.Lstat(HeadReceiptPath(path)); !errors.Is(err, os.ErrNotExist) {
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
