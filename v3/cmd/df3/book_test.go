package main

import (
	"bytes"
	"context"
	"database/sql"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/notify"
	"df3/internal/release"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func bookVerifyPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "private", "book.db")
}

func bookReceiptPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "head")
}

func bookVerifySeed(t *testing.T, path string, n int) {
	t.Helper()
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	for i := range n {
		if err := b.Change(int64(i+1), "seed", func(x *book.Tx) error {
			x.Put(book.Task{ID: string(rune('A' + i)), Status: "queued"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func bookVerifySQL(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func bookVerifyJSON(t *testing.T, ctx context.Context, args ...string) (map[string]json.RawMessage, error, string) {
	t.Helper()
	var out bytes.Buffer
	err := runWithOut(ctx, args, &out)
	raw := out.String()
	var parsed map[string]json.RawMessage
	if jsonErr := json.Unmarshal(out.Bytes(), &parsed); jsonErr != nil || parsed == nil {
		t.Fatalf("%v: missing or invalid JSON: %q (%v, command error %v)", args, raw, jsonErr, err)
	}
	if err != nil {
		var f *fault.Fault
		var code string
		if !errors.As(err, &f) || len(parsed) != 3 || string(parsed["ok"]) != "false" ||
			json.Unmarshal(parsed["code"], &code) != nil || code == "" || code != f.Code ||
			string(parsed["retryable"]) != fmt.Sprint(code == "BOOK_BUSY" || code == "TIMEOUT") {
			t.Fatalf("%v: invalid failure envelope: %s (%v)", args, raw, err)
		}
	}
	return parsed, err, raw
}

func TestBookVerifyCurrentJSONAndFlags(t *testing.T) {
	path := bookVerifyPath(t)
	bookVerifySeed(t, path, 2)
	parsed, err, raw := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", path, "--json")
	if err != nil {
		t.Fatalf("verify failed: %v raw=%s", err, raw)
	}
	wantKeys := []string{"ok", "format", "seq", "head_sha256", "state_sha256", "proofs", "green_proofs"}
	if len(parsed) != len(wantKeys) {
		t.Fatalf("unexpected JSON keys: %s", raw)
	}
	for _, key := range wantKeys {
		if _, ok := parsed[key]; !ok {
			t.Fatalf("missing JSON key %s: %s", key, raw)
		}
	}
	var ok bool
	var format, seq, proofs, green int
	if json.Unmarshal(parsed["ok"], &ok) != nil || !ok ||
		json.Unmarshal(parsed["format"], &format) != nil || format != 1 ||
		json.Unmarshal(parsed["seq"], &seq) != nil || seq != 2 ||
		json.Unmarshal(parsed["proofs"], &proofs) != nil || proofs != 0 ||
		json.Unmarshal(parsed["green_proofs"], &green) != nil || green != 0 {
		t.Fatalf("unexpected verification values: %s", raw)
	}
	var head, state string
	if json.Unmarshal(parsed["head_sha256"], &head) != nil || len(head) != 64 ||
		json.Unmarshal(parsed["state_sha256"], &state) != nil || len(state) != 64 {
		t.Fatalf("missing hashes: %s", raw)
	}
	if _, err := os.Lstat(path + ".head"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default verify created a receipt: %v", err)
	}
	var human bytes.Buffer
	if err := runWithOut(t.Context(), []string{"book", "verify", "--book", path}, &human); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human.String(), "ok=true format=1 seq=2") {
		t.Fatalf("human output: %s", human.String())
	}
	if _, err, _ := bookVerifyJSON(t, t.Context(), "book", "verify", "-book="+path, "-json"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"book", "--help"}, {"book", "verify", "--help"}, {"book", "verify", "-h"}} {
		var help bytes.Buffer
		if err := runWithOut(t.Context(), args, &help); err != nil || !strings.Contains(help.String(), "verify --book DB") || !strings.Contains(help.String(), "--pin-receipt") || !strings.Contains(help.String(), "--arbitration") {
			t.Fatalf("help: %q %v", help.String(), err)
		}
	}
	for _, args := range [][]string{{"book"}, {"book", "migrate"}} {
		var out bytes.Buffer
		if err := runWithOut(t.Context(), args, &out); err == nil || !strings.Contains(err.Error(), "BOOK_COMMAND") || out.Len() != 0 {
			t.Fatalf("%v: expected BOOK_COMMAND, got %v %q", args, err, out.String())
		}
	}
	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"book", "migrate", "--json"}, "BOOK_COMMAND"},
		{[]string{"book", "verify", "--book", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", "--legacy", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "---book", path, "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "--receipt", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "--pin-receipt", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "--pin-receipt=", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "--receipt=x", "--pin-receipt=y", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "--json=false", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "--arbitration=false", "--arbitration", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "--arbitration=invalid", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "--book", path, "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "--write", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "extra", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--json"}, "BOOK_REQUIRED"},
	} {
		parsed, err, raw := bookVerifyJSON(t, t.Context(), tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.code) {
			t.Fatalf("%v: expected %s, got %v raw=%s", tc.args, tc.code, err, raw)
		}
		if string(parsed["code"]) != `"`+tc.code+`"` {
			t.Fatalf("%v: unexpected failure JSON: %s", tc.args, raw)
		}
	}
}

func TestBookVerifyReadOnlyByDefault(t *testing.T) {
	for _, mode := range []os.FileMode{0700, 0500} {
		for _, kind := range []string{"current", "live WAL", "legacy"} {
			t.Run(fmt.Sprintf("%04o/%s", mode, kind), func(t *testing.T) {
				path := bookVerifyPath(t)
				bookVerifySeed(t, path, 3)
				args := []string{"book", "verify", "--book", path, "--json"}
				wantSeq := "3"
				switch kind {
				case "live WAL":
					wantSeq = "4"
					b, err := book.OpenExisting(path)
					if err != nil {
						t.Fatal(err)
					}
					defer b.Close()
					if err := b.Change(4, "seed", func(x *book.Tx) error { x.Put(book.Task{ID: "D"}); return nil }); err != nil {
						t.Fatal(err)
					}
				case "legacy":
					bookVerifySQL(t, path, `DROP TABLE book_state`, `PRAGMA user_version=0`)
					args = append(args, "--legacy")
				}
				dir := filepath.Dir(path)
				if err := os.Chmod(dir, mode); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(dir, 0700)
				before, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				// Also catch temporary sidecars created and unlinked within the call.
				fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
				if err != nil {
					t.Fatal(err)
				}
				defer unix.Close(fd)
				if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_CREATE|unix.IN_DELETE|unix.IN_MOVE|unix.IN_MODIFY); err != nil {
					t.Fatal(err)
				}
				if parsed, err, raw := bookVerifyJSON(t, t.Context(), args...); err != nil || string(parsed["seq"]) != wantSeq {
					t.Fatalf("read-only verify expected seq=%s: %v %s", wantSeq, err, raw)
				}
				if parsed, err, raw := bookVerifyJSON(t, t.Context(), append(args, "--arbitration")...); err != nil || string(parsed["arbitration"]) != "[]" || string(parsed["ok"]) != "true" {
					t.Fatalf("missing evidence must not fail verification: %v %s", err, raw)
				}
				after, err := os.ReadDir(dir)
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("Book directory changed: %v -> %v (%v)", before, after, err)
				}
				if n, err := unix.Read(fd, make([]byte, 4096)); !errors.Is(err, unix.EAGAIN) {
					t.Fatalf("verification changed the Book directory: %d bytes of events (%v)", n, err)
				}
			})
		}
	}
}

func TestBookVerifyReceiptMustBeOffDB(t *testing.T) {
	path := bookVerifyPath(t)
	bookVerifySeed(t, path, 1)
	for _, suffix := range []string{"", "-wal", "-shm", ".migration", ".head", ".other"} {
		for _, flag := range []string{"--receipt", "--pin-receipt"} {
			parsed, err, raw := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", path, flag, path+suffix, "--json")
			if err == nil || string(parsed["code"]) != `"BOOK_CHAIN"` {
				t.Fatalf("%s %s: %v %s", flag, suffix, err, raw)
			}
		}
	}
	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 1 || files[0].Name() != filepath.Base(path) {
		t.Fatalf("rejected paths created files: %v %v", files, err)
	}
}

func TestBookVerifyModesAndPhaseErrors(t *testing.T) {
	// Current-format Book in explicit legacy mode must fail schema validation.
	current := bookVerifyPath(t)
	bookVerifySeed(t, current, 1)
	if parsed, err, raw := bookVerifyJSON(t, t.Context(), "book", "verify", "--legacy", "--book", current, "--json"); err == nil || !strings.Contains(err.Error(), "BOOK_SCHEMA") {
		t.Fatalf("legacy mode accepted current Book: %v raw=%s parsed=%v", err, raw, parsed)
	}

	// A complete pre-projection Book is accepted only with --legacy.
	legacy := bookVerifyPath(t)
	bookVerifySeed(t, legacy, 2)
	bookVerifySQL(t, legacy, `DROP TABLE book_state`, `PRAGMA user_version=0`)
	parsed, err, raw := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", legacy, "--json")
	if err == nil || !strings.Contains(err.Error(), "BOOK_SCHEMA") {
		t.Fatalf("default mode accepted legacy Book: %v raw=%s", err, raw)
	}
	var ok bool
	var code string
	if json.Unmarshal(parsed["ok"], &ok) != nil || ok || json.Unmarshal(parsed["code"], &code) != nil || code != "BOOK_SCHEMA" {
		t.Fatalf("legacy rejection JSON: %s", raw)
	}
	if _, err := os.Lstat(legacy + ".head"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed verify created receipt: %v", err)
	}
	parsed, err, raw = bookVerifyJSON(t, t.Context(), "book", "verify", "--legacy", "--book", legacy, "--json")
	if err != nil {
		t.Fatalf("legacy verify failed: %v raw=%s", err, raw)
	}
	var format, seq int
	if json.Unmarshal(parsed["format"], &format) != nil || format != 0 ||
		json.Unmarshal(parsed["seq"], &seq) != nil || seq != 2 {
		t.Fatalf("legacy result: %s", raw)
	}

	receipt := bookReceiptPath(t)
	if parsed, err, raw := bookVerifyJSON(t, t.Context(), "book", "verify", "--legacy", "--book", legacy, "--pin-receipt", receipt, "--json"); err == nil || string(parsed["code"]) != `"BOOK_FLAGS"` {
		t.Fatalf("legacy pin accepted: %v %s", err, raw)
	}
	if entries, err := os.ReadDir(filepath.Dir(receipt)); err != nil || len(entries) != 0 {
		t.Fatalf("legacy pin touched receipt directory: %v %v", entries, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if parsed, err, raw := bookVerifyJSON(t, ctx, "book", "verify", "--book", current, "--json"); err == nil || string(parsed["code"]) != `"CANCELLED"` {
		t.Fatalf("cancellation: %v %s", err, raw)
	}

	schema := bookVerifyPath(t)
	bookVerifySeed(t, schema, 1)
	bookVerifySQL(t, schema, `CREATE VIEW unexpected AS SELECT 1`)
	if _, err, _ := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", schema, "--json"); err == nil || !strings.Contains(err.Error(), "BOOK_SCHEMA") {
		t.Fatalf("schema defect: %v", err)
	}

	chain := bookVerifyPath(t)
	bookVerifySeed(t, chain, 3)
	bookVerifySQL(t, chain,
		`DROP TRIGGER immutable`,
		`UPDATE book_events SET event_kind='changed' WHERE seq=2`,
		`CREATE TRIGGER immutable BEFORE UPDATE ON book_events BEGIN SELECT RAISE(ABORT,'immutable'); END`)
	parsed, err, raw = bookVerifyJSON(t, t.Context(), "book", "verify", "--book", chain, "--json")
	if err == nil || !strings.Contains(err.Error(), "BOOK_CHAIN") {
		t.Fatalf("interior event: %v raw=%s", err, raw)
	}
	if json.Unmarshal(parsed["code"], &code) != nil || code != "BOOK_CHAIN" {
		t.Fatalf("chain failure JSON: %s", raw)
	}

	state := bookVerifyPath(t)
	bookVerifySeed(t, state, 2)
	bookVerifySQL(t, state, `UPDATE book_state SET state_sha256='`+strings.Repeat("f", 64)+`'`)
	stateDir := filepath.Dir(state)
	beforeEntries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	beforeDB, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err, raw = bookVerifyJSON(t, t.Context(), "book", "verify", "--book", state, "--json")
	if err == nil || !strings.Contains(err.Error(), "BOOK_STATE_MISMATCH") {
		t.Fatalf("projection mismatch: %v raw=%s", err, raw)
	}
	if json.Unmarshal(parsed["code"], &code) != nil || code != "BOOK_STATE_MISMATCH" {
		t.Fatalf("state failure JSON: %s", raw)
	}
	afterEntries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	afterDB, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(beforeEntries) != len(afterEntries) || !bytes.Equal(beforeDB, afterDB) {
		t.Fatalf("corrupt verify changed files: %v -> %v", beforeEntries, afterEntries)
	}
	if _, err := os.Lstat(state + ".head"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt verify wrote receipt: %v", err)
	}

	busy := bookVerifyPath(t)
	bookVerifySeed(t, busy, 1)
	guard, err := book.LockMaintenance(busy)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err, raw = bookVerifyJSON(t, t.Context(), "book", "verify", "--book", busy, "--json")
	_ = guard.Close()
	if err == nil || !strings.Contains(err.Error(), "BOOK_BUSY") {
		t.Fatalf("busy book: %v raw=%s", err, raw)
	}
	var retryable bool
	if json.Unmarshal(parsed["code"], &code) != nil || code != "BOOK_BUSY" ||
		json.Unmarshal(parsed["retryable"], &retryable) != nil || !retryable {
		t.Fatalf("busy failure JSON: %s", raw)
	}
}

func TestBookVerifyReplayMismatch(t *testing.T) {
	// Both rows and their digests are genuine; only the projection lags.
	path, earlier := bookVerifyPath(t), bookVerifyPath(t)
	bookVerifySeed(t, path, 2)
	bookVerifySeed(t, earlier, 1)
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`ATTACH DATABASE ? AS earlier;
		DELETE FROM main.book_state;
		INSERT INTO main.book_state SELECT * FROM earlier.book_state`, earlier)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("stale projection fixture: %v %v", err, closeErr)
	}
	parsed, err, raw := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", path, "--json")
	if err == nil || string(parsed["code"]) != `"BOOK_STATE_MISMATCH"` {
		t.Fatalf("stale projection accepted: %v %s", err, raw)
	}
}

func bookVerifyProofFixture(t *testing.T, path string, green bool) {
	t.Helper()
	sha := strings.Repeat("a", 40)
	main := strings.Repeat("b", 40)
	verdict := "APPROVE"
	if !green {
		verdict = "REQUEST_CHANGES"
	}
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	err = b.Change(1000, "proof", func(x *book.Tx) error {
		x.Put(book.Project{ID: "agent-catalog", Name: "Catalog", Slots: 2})
		x.Put(book.Task{ID: "T01", Project: "agent-catalog", Profile: book.ProfileFeature, Role: "release", Status: "releasing", SHA: sha, Release: "unverified"})
		x.Put(book.Run{ID: "W1", Task: "T01", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", SHA: sha, Start: 100, End: 110})
		x.Put(book.Run{ID: "C1", Task: "T01", Role: "check", Provider: "local", Family: "local", Model: "go", Status: "ok", Verdict: "DONE", SHA: sha, Start: 110, End: 120})
		x.Put(book.Run{ID: "L2B", Task: "T01", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: verdict, SHA: sha, Start: 120, End: 130})
		x.Put(book.Check{ID: "C1", Run: "C1", Path: "l1_cmd", SHA: sha, Passed: 1, Exit: 0})
		x.Put(book.Proof{ID: "P1", Task: "T01", Branch: "main", Main: main, Base: main, SHA: sha, Worker: "W1", L1: "C1", L2: "L2B", Hygiene: sha, Files: 1, At: 1400})
		return nil
	})
	if err != nil {
		b.Close()
		t.Fatal(err)
	}
	b.Close()
}

func TestBookVerifyProofGreenAndFailure(t *testing.T) {
	green := bookVerifyPath(t)
	bookVerifyProofFixture(t, green, true)
	parsed, err, raw := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", green, "--json")
	if err != nil {
		t.Fatalf("green proof verify: %v raw=%s", err, raw)
	}
	var proofs, greenProofs int
	if json.Unmarshal(parsed["proofs"], &proofs) != nil || proofs != 1 ||
		json.Unmarshal(parsed["green_proofs"], &greenProofs) != nil || greenProofs != 1 {
		t.Fatalf("green proof counts: %s", raw)
	}
	if strings.Contains(raw, "T01") || strings.Contains(raw, "l1_cmd") {
		t.Fatalf("verification output leaked payload: %s", raw)
	}

	failure := bookVerifyPath(t)
	bookVerifyProofFixture(t, failure, false)
	if _, err := book.Verify(failure); err != nil {
		t.Fatalf("library verify must leave Green to upper layer: %v", err)
	}
	parsed, err, raw = bookVerifyJSON(t, t.Context(), "book", "verify", "--book", failure, "--json")
	if err == nil || !strings.Contains(err.Error(), "BOOK_PROOF") {
		t.Fatalf("nongreen proof accepted: %v raw=%s", err, raw)
	}
	var ok bool
	var code string
	if json.Unmarshal(parsed["ok"], &ok) != nil || ok || json.Unmarshal(parsed["code"], &code) != nil || code != "BOOK_PROOF" {
		t.Fatalf("proof failure JSON: %s", raw)
	}
	receipt := bookReceiptPath(t)
	if parsed, err, raw := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", failure, "--pin-receipt", receipt, "--json"); err == nil || string(parsed["code"]) != `"BOOK_PROOF"` {
		t.Fatalf("pinned non-green proof: %v %s", err, raw)
	}
	if _, err := os.Lstat(receipt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("proof failure wrote receipt: %v", err)
	}
}

func bookArbitrationFixture(t *testing.T, path, siblingVerdict string) {
	t.Helper()
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	sha, manifest := strings.Repeat("b", 40), strings.Repeat("c", 64)
	const attempt = "internal-only-attempt"
	if err := b.Change(1, "spec", func(x *book.Tx) error {
		x.Put(book.Project{ID: "demo"})
		x.Put(book.SpecReview{ID: "SR1", Project: "demo", CaseID: "case", Round: 1, Status: "pass", At: x.At,
			SpecPath: "internal-only-spec.md", ManifestSHA256: manifest})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(1000, "proof", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T01", Project: "demo", Profile: book.ProfileFeature, Role: "release", Status: "done", SHA: sha,
			Title: "internal-only-title", Stage3Required: true, SpecReviewID: "SR1", RequireSpecReview: true})
		p := book.Proof{ID: "P1", Task: "T01", SHA: sha, Hygiene: sha, Worker: "internal-only-worker", L1: "C1", Files: 1,
			L2Spec: "internal-only-sibling", L2: "df-" + strings.Repeat("b", 26), Arbiter: "df-" + strings.Repeat("c", 26),
			AttemptID: attempt, ManifestSHA256: manifest, At: x.At}
		put := func(id, role, provider, family, model, verdict string, start int64) {
			r := book.Run{ID: id, Role: role, Task: p.Task, SHA: sha, AttemptID: attempt, ManifestSHA256: manifest,
				Status: "ok", Provider: provider, Family: family, Model: model, Verdict: verdict, Start: start, End: start + 10,
				Error: "internal-only-finding", Tab: "internal-only-tab", Machine: "internal-only-machine"}
			if role == "arbiter" {
				r.ArbiterTargetRunID = p.L2
			}
			x.Put(r)
		}
		put(p.Worker, "worker", "agy", "google", "gemini-4-neon", "DONE", 10)
		put(p.L1, "check", "local", "internal-only-family", "command", "DONE", 20)
		x.Put(book.Check{ID: p.L1, Run: p.L1, Path: "internal-only-check", SHA: sha, Passed: 1})
		put(p.L2Spec, "spec_critic", "pi", "deepseek", "deepseek-v4.1-flash", siblingVerdict, 30)
		put(p.L2, "critic", "codex", "openai", "gpt-6.3-astra", "DEADLOCK", 30)
		put(p.Arbiter, "arbiter", "agy", "anthropic", "claude-opus-5.5", "APPROVE", 40)
		x.Put(p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBookVerifyArbitration(t *testing.T) {
	path := bookVerifyPath(t)
	bookArbitrationFixture(t, path, "APPROVE")
	args := []string{"book", "verify", "--book", path, "--json"}
	base, err, plain := bookVerifyJSON(t, t.Context(), args...)
	if err != nil || len(base) != 7 || base["arbitration"] != nil {
		t.Fatalf("default output changed: %v %s", err, plain)
	}
	if _, err, raw := bookVerifyJSON(t, t.Context(), append(args, "--arbitration=false")...); err != nil || raw != plain {
		t.Fatalf("disabled evidence changed output: %v %s", err, raw)
	}
	args = append(args, "--arbitration")
	parsed, err, raw := bookVerifyJSON(t, t.Context(), args...)
	if err != nil || len(parsed) != len(base)+1 || strings.Contains(raw, "internal-only") || strings.Contains(raw, "T01") || strings.Contains(raw, "gemini-4-neon") {
		t.Fatalf("expected only redacted arbitration data: %v %s", err, raw)
	}
	for k, v := range base {
		if !bytes.Equal(parsed[k], v) {
			t.Fatalf("verification field %q changed", k)
		}
	}
	var rows []release.ArbitrationProof
	if err := json.Unmarshal(parsed["arbitration"], &rows); err != nil || len(rows) != 1 || rows[0].ProofID != "P1" || len(rows[0].Runs) != 5 {
		t.Fatalf("missing proof matrix: %v %s", err, raw)
	}
	c, arb := rows[0].Runs[3], rows[0].Runs[4]
	if c.Verdict != "DEADLOCK" || len(c.DisagreementSHA256) != 64 || c.RunID != "df-"+strings.Repeat("b", 26) ||
		arb.TargetRunID != c.RunID || arb.Family != "anthropic" || arb.Verdict != "APPROVE" || arb.Start != c.End {
		t.Fatalf("wrong arbitration evidence: %s", raw)
	}
	var human bytes.Buffer
	if err := runWithOut(t.Context(), []string{"book", "verify", "--book", path, "--arbitration"}, &human); err != nil ||
		!strings.HasSuffix(human.String(), "\narbitration="+string(parsed["arbitration"])+"\n") {
		t.Fatalf("human matrix: %v %s", err, human.String())
	}
	receipt := bookReceiptPath(t)
	for _, flag := range []string{"--pin-receipt", "--receipt"} {
		if _, err, got := bookVerifyJSON(t, t.Context(), append(args, flag, receipt)...); err != nil || got != raw {
			t.Fatalf("%s changed verified snapshot: %v %s", flag, err, got)
		}
	}
}

func TestBookVerifyArbitrationRequiresGreenSibling(t *testing.T) {
	path, receipt := bookVerifyPath(t), bookReceiptPath(t)
	bookArbitrationFixture(t, path, "REQUEST_CHANGES")
	parsed, err, raw := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", path, "--json", "--arbitration", "--pin-receipt", receipt)
	if err == nil || string(parsed["code"]) != `"BOOK_PROOF"` || parsed["arbitration"] != nil {
		t.Fatalf("expected only a proof failure: %v %s", err, raw)
	}
	if _, err := os.Lstat(receipt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed arbitration pinned a receipt: %v", err)
	}
}

func TestBookVerifyHeadReceiptContinuity(t *testing.T) {
	path := bookVerifyPath(t)
	bookVerifySeed(t, path, 2)
	seq2Image, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	receiptPath := bookReceiptPath(t)
	verify := func(flag string) (map[string]json.RawMessage, error, string) {
		return bookVerifyJSON(t, t.Context(), "book", "verify", "--book", path, flag, receiptPath, "--json")
	}
	if parsed, err, raw := verify("--receipt"); err == nil || string(parsed["code"]) != `"BOOK_CHAIN"` {
		t.Fatalf("missing receipt accepted: %v %s", err, raw)
	}
	parsed, err, raw := verify("--pin-receipt")
	if err != nil {
		t.Fatalf("initial pin: %v raw=%s", err, raw)
	}
	before, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	var seq int
	if json.Unmarshal(parsed["seq"], &seq) != nil || seq != 2 {
		t.Fatalf("initial seq: %s", raw)
	}
	// Advance the Book; the pinned receipt remains a valid prefix and is updated.
	b, err := book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(50, "seed", func(x *book.Tx) error {
		x.Put(book.Task{ID: "Z", Status: "queued"})
		return nil
	}); err != nil {
		b.Close()
		t.Fatal(err)
	}
	b.Close()
	parsed, err, raw = verify("--receipt")
	if err != nil || json.Unmarshal(parsed["seq"], &seq) != nil || seq != 3 {
		t.Fatalf("descendant verify: %v raw=%s", err, raw)
	}
	if after, err := os.ReadFile(receiptPath); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("read-only check advanced the receipt: %v", err)
	}
	if _, err, _ := verify("--pin-receipt"); err != nil {
		t.Fatal(err)
	}
	pinned, err := os.ReadFile(receiptPath)
	if err != nil || bytes.Equal(before, pinned) {
		t.Fatalf("explicit pin did not advance receipt: %v", err)
	}
	// Restoring an internally valid older image must fail receipt continuity
	// and must not rewrite the receipt.
	if err := os.WriteFile(path, seq2Image, 0600); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--receipt", "--pin-receipt"} {
		if parsed, err, raw = verify(flag); err == nil || string(parsed["code"]) != `"BOOK_CHAIN"` {
			t.Fatalf("%s accepted rollback: %v raw=%s", flag, err, raw)
		}
	}
	clearServeEnv(t)
	for _, fromEnv := range []bool{false, true} {
		args := []string{"serve", "--book", path, "--addr", "127.0.0.1:0"}
		t.Setenv("DF_BOOK_HEAD_RECEIPT", "")
		if fromEnv {
			t.Setenv("DF_BOOK_HEAD_RECEIPT", receiptPath)
		} else {
			args = append(args, "--head-receipt", receiptPath)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		var out bytes.Buffer
		err := runWithOut(ctx, args, &out)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "BOOK_CHAIN") {
			t.Fatalf("serve accepted rollback (env=%v): %v", fromEnv, err)
		}
	}
	stillPinned, err := os.ReadFile(receiptPath)
	if err != nil || !reflect.DeepEqual(stillPinned, pinned) {
		t.Fatalf("failed verify rewrote receipt: %v", err)
	}
}

type admissionProbe struct {
	*book.Book
	views, events, listens int
	viewErr                error
}

func (p *admissionProbe) View(at int64) (book.State, error) {
	p.views++
	if p.viewErr != nil {
		return book.State{}, p.viewErr
	}
	return p.Book.View(at)
}

func (p *admissionProbe) EventsSinceContext(context.Context, int64, int, int) (notify.Response, error) {
	p.events++
	return notify.Response{}, nil
}

func (p *admissionProbe) ListenAndServe() error { p.listens++; return nil }
func (p *admissionProbe) Close() error          { return nil }

func TestServeAdmitsGreenBookWithReceipt(t *testing.T) {
	path, receipt := bookVerifyPath(t), bookReceiptPath(t)
	bookVerifyProofFixture(t, path, true)
	if _, err, _ := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", path, "--pin-receipt", receipt, "--json"); err != nil {
		t.Fatal(err)
	}
	live, err := book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	probe := &admissionProbe{Book: live}
	if err := serveVerified(t.Context(), probe, probe, receipt); err != nil || probe.views != 1 || probe.events != 1 || probe.listens != 1 {
		t.Fatalf("admission: err=%v views=%d events=%d listens=%d", err, probe.views, probe.events, probe.listens)
	}
}

func TestServeValidatesCurrentReaderBeforeWarmup(t *testing.T) {
	clearServeEnv(t)
	t.Setenv("DF_BOOK_HEAD_RECEIPT", "")
	for _, tc := range []struct {
		name  string
		want  error
		views int
	}{
		{"interior tamper", book.ErrBookChain, 0},
		{"non-green proof", book.ErrBookProof, 1},
		{"view failure", book.ErrBookStateMismatch, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := bookVerifyPath(t)
			var viewErr error
			switch tc.want {
			case book.ErrBookChain:
				bookVerifySeed(t, path, 3)
				bookVerifySQL(t, path, `DROP TRIGGER immutable`,
					`UPDATE book_events SET event_kind='changed' WHERE seq=1`,
					`CREATE TRIGGER immutable BEFORE UPDATE ON book_events BEGIN SELECT RAISE(ABORT,'immutable'); END`)
			case book.ErrBookProof:
				bookVerifyProofFixture(t, path, false)
			default:
				bookVerifySeed(t, path, 1)
				viewErr = errors.New("live projection unavailable")
			}
			live, err := book.Open(path)
			if err != nil {
				t.Fatalf("fixture unexpectedly failed cold open: %v", err)
			}
			probe := &admissionProbe{Book: live, viewErr: viewErr}
			err = serveVerified(t.Context(), probe, probe, "")
			live.Close()
			if !errors.Is(err, tc.want) || viewErr != nil && !errors.Is(err, viewErr) || probe.views != tc.views || probe.events != 0 || probe.listens != 0 {
				t.Fatalf("admission: err=%v views=%d events=%d listens=%d", err, probe.views, probe.events, probe.listens)
			}
			if viewErr == nil {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				var out bytes.Buffer
				err = runWithOut(ctx, []string{"serve", "--book", path, "--addr", "127.0.0.1:0"}, &out)
				if err == nil || !strings.Contains(err.Error(), tc.want.Error()) || strings.Contains(err.Error(), "SERVE_LISTEN") {
					t.Fatalf("serve CLI expected %v: %v", tc.want, err)
				}
			}
		})
	}
}
