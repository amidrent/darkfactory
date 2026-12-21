package main

import (
	"bytes"
	"context"
	"database/sql"
	"df3/internal/book"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func bookVerifyPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "private", "book.db")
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
	if strings.TrimSpace(raw) == "" {
		return nil, err, raw
	}
	var parsed map[string]json.RawMessage
	if jsonErr := json.Unmarshal([]byte(strings.TrimSpace(raw)), &parsed); jsonErr != nil {
		return nil, err, raw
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
	if fi, err := os.Lstat(book.HeadReceiptPath(path)); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 {
		t.Fatalf("head receipt not protected: %v %v", fi, err)
	}
	var human bytes.Buffer
	if err := runWithOut(t.Context(), []string{"book", "verify", "--book", path}, &human); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human.String(), "ok=true format=1 seq=2") {
		t.Fatalf("human output: %s", human.String())
	}
	// Replay is idempotent for an already pinned head.
	if _, err, _ := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", path, "--json"); err != nil {
		t.Fatal(err)
	}

	var help bytes.Buffer
	if err := runWithOut(t.Context(), []string{"book", "--help"}, &help); err != nil || !strings.Contains(help.String(), "verify --book DB") {
		t.Fatalf("help: %q %v", help.String(), err)
	}
	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"book"}, "BOOK_COMMAND"},
		{[]string{"book", "migrate"}, "BOOK_COMMAND"},
		{[]string{"book", "verify", "--book", path, "--book", path, "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "--write", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--book", path, "extra", "--json"}, "BOOK_FLAGS"},
		{[]string{"book", "verify", "--json"}, "BOOK_REQUIRED"},
	} {
		parsed, err, raw := bookVerifyJSON(t, t.Context(), tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.code) {
			t.Fatalf("%v: expected %s, got %v raw=%s", tc.args, tc.code, err, raw)
		}
		if len(parsed) != 0 {
			var ok bool
			var code string
			var retryable bool
			if json.Unmarshal(parsed["ok"], &ok) != nil || ok ||
				json.Unmarshal(parsed["code"], &code) != nil || code != tc.code ||
				json.Unmarshal(parsed["retryable"], &retryable) != nil || retryable {
				t.Fatalf("%v: unexpected failure JSON: %s", tc.args, raw)
			}
		}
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
	if _, err := os.Lstat(book.HeadReceiptPath(legacy)); !errors.Is(err, os.ErrNotExist) {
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
	if _, err := os.Lstat(book.HeadReceiptPath(state)); !errors.Is(err, os.ErrNotExist) {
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
	if _, err := os.Lstat(book.HeadReceiptPath(failure)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("proof failure wrote receipt: %v", err)
	}
}

func TestBookVerifyHeadReceiptContinuity(t *testing.T) {
	path := bookVerifyPath(t)
	bookVerifySeed(t, path, 2)
	seq2Image, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err, raw := bookVerifyJSON(t, t.Context(), "book", "verify", "--book", path, "--json")
	if err != nil {
		t.Fatalf("initial verify: %v raw=%s", err, raw)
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
	parsed, err, raw = bookVerifyJSON(t, t.Context(), "book", "verify", "--book", path, "--json")
	if err != nil || json.Unmarshal(parsed["seq"], &seq) != nil || seq != 3 {
		t.Fatalf("descendant verify: %v raw=%s", err, raw)
	}
	receiptPath := book.HeadReceiptPath(path)
	pinned, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	// Restoring an internally valid older image must fail receipt continuity
	// and must not rewrite the receipt.
	if err := os.WriteFile(path, seq2Image, 0600); err != nil {
		t.Fatal(err)
	}
	parsed, err, raw = bookVerifyJSON(t, t.Context(), "book", "verify", "--book", path, "--json")
	if err == nil || !strings.Contains(err.Error(), "BOOK_CHAIN") {
		t.Fatalf("rollback behind receipt accepted: %v raw=%s", err, raw)
	}
	var ok bool
	var code string
	if json.Unmarshal(parsed["ok"], &ok) != nil || ok || json.Unmarshal(parsed["code"], &code) != nil || code != "BOOK_CHAIN" {
		t.Fatalf("rollback failure JSON: %s", raw)
	}
	stillPinned, err := os.ReadFile(receiptPath)
	if err != nil || !reflect.DeepEqual(stillPinned, pinned) {
		t.Fatalf("failed verify rewrote receipt: %v", err)
	}
}

func TestServeValidatesCurrentReaderBeforeWarmup(t *testing.T) {
	path := bookVerifyPath(t)
	bookVerifySeed(t, path, 3)
	bookVerifySQL(t, path,
		`DROP TRIGGER immutable`,
		`UPDATE book_events SET event_kind='changed' WHERE seq=1`,
		`CREATE TRIGGER immutable BEFORE UPDATE ON book_events BEGIN SELECT RAISE(ABORT,'immutable'); END`)
	live, err := book.Open(path)
	if err != nil {
		t.Fatalf("interior tamper unexpectedly failed cold open: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	srv := &http.Server{Addr: "127.0.0.1:0", Handler: http.NotFoundHandler()}
	if err := serveWithWarmup(ctx, srv, live); !errors.Is(err, book.ErrBookChain) {
		live.Close()
		t.Fatalf("serveWithWarmup accepted corrupt current state: %v", err)
	}
	live.Close()
	// The CLI must surface the Book phase code, never a bind/listen fallback.
	var out bytes.Buffer
	err = runWithOut(ctx, []string{"serve", "--book", path, "--addr", "127.0.0.1:0"}, &out)
	if err == nil || !strings.Contains(err.Error(), "BOOK_CHAIN") || strings.Contains(err.Error(), "SERVE_LISTEN") {
		t.Fatalf("serve CLI corrupt current state: %v", err)
	}
}
