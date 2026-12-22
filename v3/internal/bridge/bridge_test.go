package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"df3/internal/book"
	"df3/internal/notify"
	"df3/internal/scheduler"
	"df3/internal/telemetry"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testBearer = "bridge_test_token_0123456789abcdef_ABCDEF"

func openTestBook(t *testing.T) (*book.Book, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "bookdir")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "book.db")
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b, path
}

func seedProjects(t *testing.T, b *book.Book) {
	t.Helper()
	err := b.Change(1000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "autoresearcher", Name: "Autoresearcher", Channel: "ops/autoresearcher", Rank: 1, Slots: 2, Push: true})
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Channel: "ops/darkfactory", Rank: 2, Slots: 1, Push: true})
		x.Put(book.Project{ID: "mo-grader", Name: "MO-Grader", Channel: "ops/mo-grader", Rank: 3, Slots: 1, Push: false})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func doReq(s Server, method, target, token string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rdr)
	if s.Host != "" {
		req.Host = s.Host
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func makeOperatorBody(t *testing.T, action string, params any, key string) []byte {
	t.Helper()
	paramsRaw, err := marshalNoEscape(params)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := marshalNoEscape(struct {
		Action         string          `json:"action"`
		Params         json.RawMessage `json:"params"`
		OwnerConfirmed bool            `json:"owner_confirmed"`
		IdempotencyKey string          `json:"idempotency_key"`
	}{
		Action:         action,
		Params:         paramsRaw,
		OwnerConfirmed: true,
		IdempotencyKey: key,
	})
	if err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(canonical))
	wire, err := marshalNoEscape(struct {
		Action         string          `json:"action"`
		Params         json.RawMessage `json:"params"`
		OwnerConfirmed bool            `json:"owner_confirmed"`
		IdempotencyKey string          `json:"idempotency_key"`
		PayloadSHA256  string          `json:"payload_sha256"`
	}{
		Action:         action,
		Params:         paramsRaw,
		OwnerConfirmed: true,
		IdempotencyKey: key,
		PayloadSHA256:  hash,
	})
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func TestValidateAddr(t *testing.T) {
	for _, good := range []string{"127.0.0.1:18741", "127.0.0.1:1", "127.0.0.1:65535", "[::1]:18741"} {
		if err := ValidateAddr(good); err != nil {
			t.Errorf("expected %q valid, got %v", good, err)
		}
	}
	for _, bad := range []string{
		"",
		"0.0.0.0:18741",
		"[::]:18741",
		"localhost:18741",
		"192.168.1.5:18741",
		"127.0.0.1:0",
		"127.0.0.1:65536",
		"127.0.0.1:018741",
		"127.0.0.1",
		"::1:18741",
	} {
		if err := ValidateAddr(bad); err == nil {
			t.Errorf("expected %q invalid", bad)
		}
	}
}

func TestLoadToken(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "token")
	if err := os.WriteFile(good, []byte(testBearer+"\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadToken(good)
	if err != nil || got != testBearer {
		t.Fatalf("LoadToken good = (%q, %v)", got, err)
	}

	// Missing
	if _, err := LoadToken(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("accepted missing token file")
	}
	// World-readable / group-readable
	badPerm := filepath.Join(dir, "world")
	if err := os.WriteFile(badPerm, []byte(testBearer), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(badPerm); err == nil {
		t.Fatal("accepted 0644 token file")
	}
	if err := os.Chmod(badPerm, 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(badPerm); err == nil {
		t.Fatal("accepted 0640 token file")
	}
	// Symlink fails closed
	link := filepath.Join(dir, "symlink")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(link); err == nil {
		t.Fatal("accepted symlink token file")
	}
	// Directory fails closed
	if _, err := LoadToken(dir); err == nil {
		t.Fatal("accepted directory token file")
	}
	// Empty & invalid chars & oversized
	for name, content := range map[string]string{
		"empty":     "",
		"newline":   "\n",
		"spaces":    "bad token with spaces",
		"oversized": strings.Repeat("a", MaxTokenFileBytes+1),
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadToken(p); err == nil {
			t.Errorf("accepted invalid token %s", name)
		}
	}
}

func TestAuthAndHardening(t *testing.T) {
	b, path := openTestBook(t)
	seedProjects(t, b)
	s := Server{Book: b, Token: testBearer, Host: "127.0.0.1:18741", Write: true}

	// Unauthorized cases
	for _, tc := range []struct {
		name string
		hdrs map[string]string
		tok  string
	}{
		{"missing", nil, ""},
		{"wrong", nil, "wrong-token"},
		{"prefix_mismatch", map[string]string{"Authorization": "Basic " + testBearer}, ""},
	} {
		rec := doReq(s, http.MethodGet, "/api/factory-status", tc.tok, nil, tc.hdrs)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: got %d, want 401", tc.name, rec.Code)
		}
		if strings.Contains(rec.Body.String(), testBearer) {
			t.Fatalf("%s: response leaked bearer", tc.name)
		}
	}

	// Duplicate Authorization header
	req := httptest.NewRequest(http.MethodGet, "/api/factory-status", nil)
	req.Host = s.Host
	req.Header.Add("Authorization", "Bearer "+testBearer)
	req.Header.Add("Authorization", "Bearer "+testBearer)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("duplicate auth header: got %d, want 401", rec.Code)
	}

	// Wrong Host / Origin header
	req = httptest.NewRequest(http.MethodGet, "/api/factory-status", nil)
	req.Host = "evil.example:18741"
	req.Header.Set("Authorization", "Bearer "+testBearer)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong host: got %d, want 403", rec.Code)
	}
	rec = doReq(s, http.MethodGet, "/api/factory-status", testBearer, nil, map[string]string{"Origin": "https://evil.example"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("origin header: got %d, want 403", rec.Code)
	}

	// Wrong content-type, oversized body, duplicate keys, unknown fields
	rec = doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, []byte(`{}`), map[string]string{"Content-Type": "text/plain"})
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content-type: got %d, want 415", rec.Code)
	}
	oversized := bytes.Repeat([]byte("a"), MaxBodyBytes+10)
	rec = doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, oversized, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: got %d, want 413", rec.Code)
	}
	rec = doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, []byte(`{"title":"a","TITLE":"b"}`), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("case-colliding keys: got %d, want 400", rec.Code)
	}
	rec = doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, []byte(`{"extra":true}`), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown fields: got %d, want 400", rec.Code)
	}

	// Unknown route -> 404, wrong method -> 405
	if got := doReq(s, http.MethodGet, "/api/does-not-exist", testBearer, nil, nil).Code; got != http.StatusNotFound {
		t.Fatalf("unknown path: got %d, want 404", got)
	}
	if got := doReq(s, http.MethodPost, "/api/factory-status", testBearer, []byte(`{}`), nil).Code; got != http.StatusMethodNotAllowed {
		t.Fatalf("POST status: got %d, want 405", got)
	}
	if got := doReq(s, http.MethodGet, "/api/hilbert-handoff", testBearer, nil, nil).Code; got != http.StatusMethodNotAllowed {
		t.Fatalf("GET handoff: got %d, want 405", got)
	}

	// Read-only server allows GET status and blocks POST writes without mutating book.
	b.Close()
	ro := Server{ReadOnlyPath: path, Token: testBearer, Host: "127.0.0.1:18741", Write: false}
	rec = doReq(ro, http.MethodGet, "/api/factory-status", testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("read-only status: got %d body=%s", rec.Code, rec.Body.String())
	}
	if got := doReq(ro, http.MethodPost, "/api/hilbert-handoff", testBearer, []byte(`{}`), nil).Code; got != http.StatusForbidden {
		t.Fatalf("read-only handoff: got %d, want 403", got)
	}
	if got := doReq(ro, http.MethodPost, "/api/factory-operator-action", testBearer, []byte(`{}`), nil).Code; got != http.StatusForbidden {
		t.Fatalf("read-only operator: got %d, want 403", got)
	}
}

func TestStatusContractAnd4096ByteBound(t *testing.T) {
	b, _ := openTestBook(t)
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	err := b.Change(2000, "populate", func(x *book.Tx) error {
		x.Put(book.Project{ID: "autoresearcher", Name: "Autoresearcher", Rank: 1, Slots: 2, Push: true})
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 2, Slots: 1, Push: true})
		x.Put(book.Request{ID: "R1", Project: "autoresearcher", Title: "Add eval", Status: "active", Created: 2000})
		x.Put(book.Request{ID: "R2", Project: "darkfactory", Title: "Ship bridge", Status: "active", Created: 2000})
		x.Put(book.Task{ID: "T01", Project: "autoresearcher", Request: "R1", Title: "Build scorer", Role: "worker", Status: "queued", Priority: 2})
		x.Put(book.Task{ID: "T02", Project: "darkfactory", Request: "R2", Title: "Release bridge", Role: "release", Status: "done", SHA: sha2, Release: "verified_in_book", Verified: sha2})
		x.Put(book.Task{ID: "T03", Project: "darkfactory", Request: "R1", Title: "Sensitive owner@example.com task", Role: "worker", Status: "waiting_owner", SHA: sha1})
		x.Put(book.Run{ID: "run-active", Task: "T01", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "running", Start: 2000})
		x.Put(book.Run{ID: "run-w", Task: "T02", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "DONE", SHA: sha2, Start: 1000, End: 1100})
		x.Put(book.Run{ID: "run-l1", Task: "T02", Role: "check", Provider: "local", Model: "go", Status: "ok", Verdict: "DONE", SHA: sha2, Start: 1100, End: 1200})
		x.Put(book.Check{ID: "run-l1", Run: "run-l1", Path: "v3/go.mod", SHA: sha2, Passed: 1})
		x.Put(book.Run{ID: "run-c", Task: "T02", Role: "critic", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "APPROVE", SHA: sha2, Start: 1200, End: 1300})
		x.Put(book.Proof{ID: "P1", Task: "T02", Branch: "main", Main: sha1, Base: sha1, SHA: sha2, Worker: "run-w", L1: "run-l1", L2: "run-c", Hygiene: sha2, Merge: sha2, Push: sha2, CI: sha2, Deploy: sha2, Smoke: sha2, Files: 1, At: 1500})
		x.Put(book.Question{ID: "Q1", Project: "darkfactory", Task: "T03", Kind: "red_stop", Text: "Confirm scope", SHA: sha1, Status: "open", At: 2000})
		x.Put(book.Queue{ID: "Q-2000", At: 2000, Slots: 4, Free: 8192, Quota: map[string]int{"codex": 84, "agy": 62}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	s := newTestBridgeServer(b, "", "", true)
	rec := doReq(s, http.MethodGet, "/api/factory-status", testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() > MaxStatusBytes {
		t.Fatalf("status exceeded %d bytes: %d", MaxStatusBytes, rec.Body.Len())
	}
	if strings.Contains(rec.Body.String(), "owner@example.com") || strings.Contains(rec.Body.String(), testBearer) {
		t.Fatalf("status leaked sensitive content: %s", rec.Body.String())
	}
	var payload statusPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.OK || payload.Counts.Projects != 2 || payload.Counts.Queued != 1 || payload.Counts.OpenQuestions != 1 || payload.Counts.VerifiedReleases != 1 {
		t.Fatalf("unexpected counts: %+v", payload.Counts)
	}
	if len(payload.ActiveRuns) != 1 || payload.ActiveRuns[0].ID != "run-active" {
		t.Fatalf("unexpected active runs: %+v", payload.ActiveRuns)
	}
	if len(payload.RecentReleases) != 1 || payload.RecentReleases[0].SHA != "bbbbbbb" {
		t.Fatalf("unexpected releases: %+v", payload.RecentReleases)
	}
	if payload.Quota["codex"] != 84 || payload.Quota["agy"] != 62 {
		t.Fatalf("unexpected quota: %+v", payload.Quota)
	}

	// Filtered by project
	rec = doReq(s, http.MethodGet, "/api/factory-status?project=autoresearcher", testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered status got %d", rec.Code)
	}
	var filtered statusPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &filtered); err != nil {
		t.Fatal(err)
	}
	if filtered.ProjectFilter != "autoresearcher" || filtered.Counts.Projects != 1 || filtered.Counts.OpenQuestions != 0 || filtered.Counts.VerifiedReleases != 0 {
		t.Fatalf("filter leaked another project: %+v", filtered)
	}
	// Invalid query params rejected
	if got := doReq(s, http.MethodGet, "/api/factory-status?project=../etc", testBearer, nil, nil).Code; got != http.StatusBadRequest {
		t.Fatalf("invalid project filter: got %d, want 400", got)
	}
	if got := doReq(s, http.MethodGet, "/api/factory-status?other=1", testBearer, nil, nil).Code; got != http.StatusBadRequest {
		t.Fatalf("unknown query param: got %d, want 400", got)
	}

	// Stress test: huge Book must still encode <= 4096 bytes valid JSON!
	bHuge, _ := openTestBook(t)
	err = bHuge.Change(3000, "huge", func(x *book.Tx) error {
		for i := range 40 {
			pid := fmt.Sprintf("project-number-%02d", i)
			x.Put(book.Project{ID: pid, Name: pid, Rank: i + 1, Slots: 2})
			for j := range 4 {
				tid := fmt.Sprintf("T%03d", i*4+j+1)
				x.Put(book.Task{
					ID:       tid,
					Project:  pid,
					Title:    strings.Repeat("long-task-description-", 5) + tid,
					Role:     "worker",
					Status:   "queued",
					Priority: 3,
				})
			}
			x.Put(book.Question{
				ID:      fmt.Sprintf("Q%02d", i+1),
				Project: pid,
				Task:    fmt.Sprintf("T%03d", i*4+1),
				Kind:    "red_stop",
				Text:    strings.Repeat("Need owner decision on scope ", 6),
				Status:  "open",
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sHuge := Server{Book: bHuge, Token: testBearer, Write: false}
	rec = doReq(sHuge, http.MethodGet, "/api/factory-status", testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("huge status got %d", rec.Code)
	}
	if rec.Body.Len() > MaxStatusBytes {
		t.Fatalf("huge status exceeded 4096 bytes: got %d", rec.Body.Len())
	}
	var huge statusPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &huge); err != nil || !huge.Truncated || huge.Counts.Projects != 40 || huge.Counts.Queued != 160 {
		t.Fatalf("huge status malformed: err=%v truncated=%v counts=%+v", err, huge.Truncated, huge.Counts)
	}
}

func TestHandoffVerbatimIdempotentAndRouting(t *testing.T) {
	b, _ := openTestBook(t)
	seedProjects(t, b)
	s := newTestBridgeServer(b, "", "", true)

	key1 := "hf_0123456789abcdef0123456789abcdef"
	body := []byte(fmt.Sprintf(`{
		"target_topic": "#Autoresearcher",
		"kind": "spec_draft",
		"title": "Add benchmark harness",
		"summary": "Measure latency across 3 models",
		"body": "Run deterministic evaluation suite and record p95.",
		"source_refs": ["docs/eval.md"],
		"owner_confirmed": true,
		"idempotency_key": %q
	}`, key1))

	// First submission creates R + W
	rec := doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("handoff got %d: %s", rec.Code, rec.Body.String())
	}
	var resp1 struct {
		OK         bool   `json:"ok"`
		Idempotent bool   `json:"idempotent"`
		RequestID  string `json:"request_id"`
		ProjectID  string `json:"project_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp1); err != nil {
		t.Fatal(err)
	}
	if !resp1.OK || resp1.Idempotent || resp1.RequestID != "R1" || resp1.ProjectID != "autoresearcher" {
		t.Fatalf("unexpected handoff response: %+v", resp1)
	}
	st, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Requests) != 1 || len(st.Words) != 1 {
		t.Fatalf("expected 1 request and 1 word, got %d requests %d words", len(st.Requests), len(st.Words))
	}
	if !strings.Contains(st.Words["W1"].Text, "Run deterministic evaluation suite") || !strings.Contains(st.Words["W1"].Text, "docs/eval.md") {
		t.Fatalf("word did not preserve verbatim intent: %q", st.Words["W1"].Text)
	}
	seqAfterCreate := st.Seq

	// Exact replay is idempotent and writes zero new Book events
	rec = doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("replay got %d: %s", rec.Code, rec.Body.String())
	}
	var resp2 struct {
		OK         bool   `json:"ok"`
		Idempotent bool   `json:"idempotent"`
		RequestID  string `json:"request_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp2); err != nil || !resp2.Idempotent || resp2.RequestID != "R1" {
		t.Fatalf("unexpected replay response: %s", rec.Body.String())
	}
	st, _ = b.View(0)
	if st.Seq != seqAfterCreate || len(st.Requests) != 1 || len(st.Words) != 1 {
		t.Fatalf("replay mutated book: seq=%d (was %d) reqs=%d", st.Seq, seqAfterCreate, len(st.Requests))
	}

	// Same token + different body -> 409 Conflict
	tampered := bytes.ReplaceAll(body, []byte("Measure latency"), []byte("Altered summary"))
	if got := doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, tampered, nil).Code; got != http.StatusConflict {
		t.Fatalf("conflicting replay got %d, want 409", got)
	}

	// Unknown project -> 422 (NOT 404!)
	unknownProj := []byte(`{"target_topic":"nonexistent","kind":"idea","title":"T","summary":"S","body":"B","owner_confirmed":true,"idempotency_key":"hf_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`)
	if got := doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, unknownProj, nil).Code; got != http.StatusUnprocessableEntity {
		t.Fatalf("unknown project got %d, want 422", got)
	}

	// Sensitive content & unconfirmed rejected
	sensitive := []byte(`{"target_topic":"darkfactory","kind":"idea","title":"T","summary":"email owner@example.com","body":"B","owner_confirmed":true,"idempotency_key":"hf_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`)
	if got := doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, sensitive, nil).Code; got != http.StatusBadRequest {
		t.Fatalf("sensitive handoff got %d, want 400", got)
	}
	unconfirmed := []byte(`{"target_topic":"darkfactory","kind":"idea","title":"T","summary":"S","body":"B","owner_confirmed":false,"idempotency_key":"hf_cccccccccccccccccccccccccccccccc"}`)
	if got := doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, unconfirmed, nil).Code; got != http.StatusBadRequest {
		t.Fatalf("unconfirmed handoff got %d, want 400", got)
	}

	// Concurrent identical handoffs under -race create exactly one request
	keyRace := "hf_dddddddddddddddddddddddddddddddd"
	raceBody := []byte(fmt.Sprintf(`{"target_topic":"MO-Grader","kind":"cto_brief","title":"Concurrent","summary":"Race test","body":"Idempotent under concurrency","owner_confirmed":true,"idempotency_key":%q}`, keyRace))
	var wg sync.WaitGroup
	codes := make(chan int, 8)
	for range 8 {
		wg.Go(func() {
			codes <- doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, raceBody, nil).Code
		})
	}
	wg.Wait()
	close(codes)
	createdCount := 0
	for code := range codes {
		if code == http.StatusCreated {
			createdCount++
		} else if code != http.StatusOK {
			t.Fatalf("unexpected concurrent status: %d", code)
		}
	}
	if createdCount != 1 {
		t.Fatalf("expected exactly 1 Created among concurrent replays, got %d", createdCount)
	}
	st, _ = b.View(0)
	if len(st.Requests) != 2 {
		t.Fatalf("expected 2 total requests, got %d", len(st.Requests))
	}
}

func TestOperatorActionsFullLifecycle(t *testing.T) {
	b, _ := openTestBook(t)
	seedProjects(t, b)
	sha := strings.Repeat("c", 40)
	err := b.Change(2000, "tasks", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T01", Project: "autoresearcher", Title: "Queued work", Role: "worker", Status: "queued", Priority: 3, SHA: sha})
		x.Put(book.Task{ID: "T02", Project: "autoresearcher", Title: "Auth blocked", Role: "worker", Status: "queued", Priority: 3, SHA: sha})
		if err := x.Ask(x.Tasks["T02"], "auth", "QUOTA_EMPTY · Restore auth", false); err != nil {
			return err
		}
		x.Put(book.Task{ID: "T03", Project: "darkfactory", Title: "Red stop task", Role: "worker", Status: "queued", Priority: 3, SHA: sha})
		return x.Ask(x.Tasks["T03"], "red_stop", "Manual red stop", false)
	})
	if err != nil {
		t.Fatal(err)
	}

	s := newTestBridgeServer(b, "", "", true)

	// 1. enqueue_draft
	enqKey := "fa_11111111111111111111111111111111"
	enqBody := makeOperatorBody(t, "enqueue_draft", enqueueDraftParams{
		RepoID:   "autoresearcher",
		Channel:  "ops/autoresearcher",
		Title:    "Draft eval task",
		Summary:  "Add deterministic scorer",
		Brief:    "Wire scorer into suite.",
		Priority: "high",
		Needs:    []string{"T01"},
	}, enqKey)
	rec := doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, enqBody, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("enqueue_draft got %d: %s", rec.Code, rec.Body.String())
	}
	// Replay is idempotent
	rec = doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, enqBody, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("enqueue_draft replay got %d: %s", rec.Code, rec.Body.String())
	}
	st, _ := b.View(0)
	if len(st.Requests) != 1 || st.Requests["R1"].Priority != 2 {
		t.Fatalf("enqueue_draft request mismatch: %+v", st.Requests)
	}

	// 2. prioritize task
	prioKey := "fa_22222222222222222222222222222222"
	prioBody := makeOperatorBody(t, "prioritize", prioritizeParams{
		RepoID:   "autoresearcher",
		TaskID:   "T01",
		Priority: "high",
		Reason:   "Owner-marked urgent",
	}, prioKey)
	rec = doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, prioBody, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("prioritize got %d: %s", rec.Code, rec.Body.String())
	}
	st, _ = b.View(0)
	if st.Tasks["T01"].Priority != 2 || st.Signals["priority:T01"].Kind != "priority_override" {
		t.Fatalf("prioritize state mismatch: task=%+v sig=%+v", st.Tasks["T01"], st.Signals["priority:T01"])
	}

	// 3. pause_slot -> slots become 0, status reports paused=true
	pauseKey := "fa_33333333333333333333333333333333"
	pauseBody := makeOperatorBody(t, "pause_slot", pauseSlotParams{
		RepoID: "autoresearcher",
		Reason: "Owner review window",
	}, pauseKey)
	rec = doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, pauseBody, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("pause_slot got %d: %s", rec.Code, rec.Body.String())
	}
	st, _ = b.View(0)
	if st.Projects["autoresearcher"].Slots != 0 {
		t.Fatalf("expected paused slots=0, got %d", st.Projects["autoresearcher"].Slots)
	}
	statusRec := doReq(s, http.MethodGet, "/api/factory-status?project=autoresearcher", testBearer, nil, nil)
	var sp statusPayload
	_ = json.Unmarshal(statusRec.Body.Bytes(), &sp)
	if len(sp.Projects) != 1 || !sp.Projects[0].Paused {
		t.Fatalf("expected paused=true in status, got %+v", sp.Projects)
	}

	// 4. unblock_slot restores prev_slots=2 AND answers auth question on T02
	unblockKey := "fa_44444444444444444444444444444444"
	unblockBody := makeOperatorBody(t, "unblock_slot", unblockSlotParams{
		RepoID: "autoresearcher",
		TaskID: "T02",
		Reason: "Quota restored",
	}, unblockKey)
	rec = doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, unblockBody, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("unblock_slot got %d: %s", rec.Code, rec.Body.String())
	}
	st, _ = b.View(0)
	if st.Projects["autoresearcher"].Slots != 2 || st.Tasks["T02"].Status != "queued" || st.Questions["Q1"].Status != "answered" {
		t.Fatalf("unblock_slot state mismatch: slots=%d task=%+v q=%+v", st.Projects["autoresearcher"].Slots, st.Tasks["T02"], st.Questions["Q1"])
	}

	// 5. unblock_slot MUST NOT bypass open red_stop question on T03
	redKey := "fa_55555555555555555555555555555555"
	redBody := makeOperatorBody(t, "unblock_slot", unblockSlotParams{
		RepoID: "darkfactory",
		TaskID: "T03",
		Reason: "Try to bypass red stop",
	}, redKey)
	if got := doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, redBody, nil).Code; got != http.StatusConflict {
		t.Fatalf("red_stop unblock got %d, want 409", got)
	}

	// 6. Tampered payload_sha256 rejected
	tamperedHash := bytes.ReplaceAll(prioBody, []byte(`"payload_sha256":"`), []byte(`"payload_sha256":"0000`))
	tamperedHash = bytes.Replace(tamperedHash, []byte(`"}`), []byte(`"}`), 1)
	if got := doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, tamperedHash, nil).Code; got != http.StatusBadRequest {
		t.Fatalf("tampered hash got %d, want 400", got)
	}

	// 7. Forbidden red-stop text rejected even with valid hash
	forbidKey := "fa_66666666666666666666666666666666"
	forbidBody := makeOperatorBody(t, "pause_slot", pauseSlotParams{
		RepoID: "darkfactory",
		Reason: "Please run git push --force now",
	}, forbidKey)
	if got := doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, forbidBody, nil).Code; got != http.StatusForbidden {
		t.Fatalf("forbidden operator text got %d, want 403", got)
	}

	// 8. Unknown repo returns 422 (NOT 404, which Hilbert interprets as missing endpoint!)
	unkKey := "fa_77777777777777777777777777777777"
	unkBody := makeOperatorBody(t, "pause_slot", pauseSlotParams{
		RepoID: "unknown-repo",
		Reason: "Pause unknown",
	}, unkKey)
	if got := doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, unkBody, nil).Code; got != http.StatusUnprocessableEntity {
		t.Fatalf("unknown repo got %d, want 422", got)
	}
}

func TestBridgeProfileSelectionAndFailClosed(t *testing.T) {
	b, _ := openTestBook(t)
	seedProjects(t, b)
	s := newTestBridgeServer(b, "", "", true)

	// Status exposes all 4 profiles.
	rec := doReq(s, http.MethodGet, "/api/factory-status", testBearer, nil, nil)
	if rec.Code != http.StatusOK || rec.Body.Len() > MaxStatusBytes {
		t.Fatalf("status got %d len=%d", rec.Code, rec.Body.Len())
	}
	var stPayload statusPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &stPayload); err != nil {
		t.Fatal(err)
	}
	if strings.Join(stPayload.Profiles, ",") != "quick,feature,hardened,research" {
		t.Fatalf("unexpected bridge profiles: %v", stPayload.Profiles)
	}

	// Handoff with explicit profile succeeds and stores profile in Book.
	for i, prof := range []string{"quick", "feature", "hardened", "research"} {
		key := fmt.Sprintf("hf_%032d", i+1)
		body := []byte(fmt.Sprintf(`{
			"target_topic": "darkfactory",
			"kind": "spec_draft",
			"title": "Profile %s",
			"summary": "Verify profile %s",
			"body": "Run under %s profile.",
			"profile": %q,
			"owner_confirmed": true,
			"idempotency_key": %q
		}`, prof, prof, prof, prof, key))
		r := doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, body, nil)
		if r.Code != http.StatusCreated {
			t.Fatalf("profile %s handoff got %d: %s", prof, r.Code, r.Body.String())
		}
		var resp struct {
			OK        bool   `json:"ok"`
			RequestID string `json:"request_id"`
			Profile   string `json:"profile"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &resp); err != nil || !resp.OK || resp.Profile != prof {
			t.Fatalf("unexpected response for %s: %s", prof, r.Body.String())
		}
		st, _ := b.View(0)
		if st.Requests[resp.RequestID].Profile != prof {
			t.Fatalf("persisted profile=%q want %q", st.Requests[resp.RequestID].Profile, prof)
		}
	}

	// Invalid profile fails closed (400 invalid_profile) on both handoff and enqueue_draft.
	badHandoff := []byte(`{"target_topic":"darkfactory","kind":"idea","title":"Bad","summary":"Bad","body":"Bad","profile":"turbo","owner_confirmed":true,"idempotency_key":"hf_99999999999999999999999999999999"}`)
	if got := doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, badHandoff, nil); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "invalid_profile") {
		t.Fatalf("invalid handoff profile: code=%d body=%s", got.Code, got.Body.String())
	}

	enqKey := "fa_88888888888888888888888888888888"
	enqBody := makeOperatorBody(t, "enqueue_draft", enqueueDraftParams{
		RepoID:  "autoresearcher",
		Channel: "ops/autoresearcher",
		Title:   "Research sweep",
		Summary: "Long-horizon exploration",
		Brief:   "Run reproducible study.",
		Profile: "research",
	}, enqKey)
	rec = doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, enqBody, nil)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"profile":"research"`) {
		t.Fatalf("enqueue_draft research got %d body=%s", rec.Code, rec.Body.String())
	}

	badEnq := makeOperatorBody(t, "enqueue_draft", enqueueDraftParams{
		RepoID:  "autoresearcher",
		Channel: "ops/autoresearcher",
		Title:   "Bad",
		Summary: "Bad",
		Brief:   "Bad",
		Profile: "invalid",
	}, "fa_99999999999999999999999999999999")
	if got := doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, badEnq, nil); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "invalid_profile") {
		t.Fatalf("invalid enqueue_draft profile: code=%d body=%s", got.Code, got.Body.String())
	}
}

func TestBridgeOmittedProfileResolvesProjectDefault(t *testing.T) {
	b, _ := openTestBook(t)
	if err := b.Change(1, "seed_defaults", func(x *book.Tx) error {
		x.Put(book.Project{ID: "hilbert-agent", Name: "Hilbert", Channel: "ops/hilbert", DefaultProfile: book.ProfileHardened, Rank: 1, Slots: 2})
		x.Put(book.Project{ID: "personal-intel", Name: "Personal Intel", Channel: "ops/personal-intel", DefaultProfile: book.ProfileHardened, Rank: 2, Slots: 1})
		x.Put(book.Project{ID: "legacy-project", Name: "Legacy", Channel: "ops/legacy", Rank: 3, Slots: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := newTestBridgeServer(b, "", "", true)

	// 1. POST /api/hilbert-handoff with omitted profile resolves to hardened for hilbert-agent & personal-intel, feature for legacy.
	for i, tc := range []struct{ topic, want string }{
		{"hilbert-agent", book.ProfileHardened},
		{"personal-intel", book.ProfileHardened},
		{"legacy-project", book.ProfileFeature},
	} {
		key := fmt.Sprintf("hf_%032x", 0xdef000+i+1)
		body := []byte(fmt.Sprintf(`{
			"target_topic": %q,
			"kind": "spec_draft",
			"title": "Default profile handoff %s",
			"summary": "Verify default profile",
			"body": "Omitted profile must inherit project DefaultProfile.",
			"owner_confirmed": true,
			"idempotency_key": %q
		}`, tc.topic, tc.topic, key))
		rec := doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, body, nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("handoff %s got %d: %s", tc.topic, rec.Code, rec.Body.String())
		}
		var resp struct {
			OK        bool   `json:"ok"`
			RequestID string `json:"request_id"`
			Profile   string `json:"profile"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.OK || resp.Profile != tc.want {
			t.Fatalf("handoff %s resp=%s want profile=%q", tc.topic, rec.Body.String(), tc.want)
		}
		st, _ := b.View(0)
		if st.Requests[resp.RequestID].Profile != tc.want {
			t.Fatalf("handoff %s persisted profile=%q want %q", tc.topic, st.Requests[resp.RequestID].Profile, tc.want)
		}
		// Idempotent replay must also return resolved profile.
		replay := doReq(s, http.MethodPost, "/api/hilbert-handoff", testBearer, body, nil)
		if replay.Code != http.StatusOK || !strings.Contains(replay.Body.String(), fmt.Sprintf(`"profile":%q`, tc.want)) {
			t.Fatalf("handoff %s replay code=%d body=%s", tc.topic, replay.Code, replay.Body.String())
		}
	}

	// 2. POST /api/factory-operator-action enqueue_draft with omitted profile resolves to hardened for hilbert-agent & personal-intel.
	for i, tc := range []struct{ repo, ch, want string }{
		{"hilbert-agent", "ops/hilbert", book.ProfileHardened},
		{"personal-intel", "ops/personal-intel", book.ProfileHardened},
		{"legacy-project", "ops/legacy", book.ProfileFeature},
	} {
		key := fmt.Sprintf("fa_%032x", 0xdef000+i+1)
		body := makeOperatorBody(t, "enqueue_draft", enqueueDraftParams{
			RepoID:  tc.repo,
			Channel: tc.ch,
			Title:   "Default enqueue " + tc.repo,
			Summary: "Check default profile",
			Brief:   "Omitted profile inherits project default.",
		}, key)
		rec := doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, body, nil)
		if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), fmt.Sprintf(`"profile":%q`, tc.want)) {
			t.Fatalf("enqueue_draft %s code=%d body=%s want profile=%q", tc.repo, rec.Code, rec.Body.String(), tc.want)
		}
		var resp struct {
			RequestID string `json:"request_id"`
			Profile   string `json:"profile"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		st, _ := b.View(0)
		if st.Requests[resp.RequestID].Profile != tc.want {
			t.Fatalf("enqueue_draft %s persisted profile=%q want %q", tc.repo, st.Requests[resp.RequestID].Profile, tc.want)
		}
		// Idempotent replay preserves resolved profile.
		replay := doReq(s, http.MethodPost, "/api/factory-operator-action", testBearer, body, nil)
		if replay.Code != http.StatusOK || !strings.Contains(replay.Body.String(), fmt.Sprintf(`"profile":%q`, tc.want)) {
			t.Fatalf("enqueue_draft %s replay code=%d body=%s", tc.repo, replay.Code, replay.Body.String())
		}
	}
}

func TestBridgeForwardsAuthWarningsAndMemGuardsWithinBudget(t *testing.T) {
	b, _ := openTestBook(t)
	seedProjects(t, b)
	fixedNow := time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC)
	if err := b.Change(fixedNow.UnixMilli()-1000, "sample", func(x *book.Tx) error {
		x.Put(book.Sample{
			ID: "cloud-worker:1", Machine: "cloud-worker", Role: "worker",
			At: fixedNow.UnixMilli() - 1000, Heartbeat: fixedNow.UnixMilli() - 1000,
			Online: true, Free: 1100, Total: 32000, CPU: 60, Disk: 35, Runs: map[string]book.Usage{},
		})
		x.Put(book.Queue{ID: "q1", At: fixedNow.UnixMilli() - 1000, Slots: 4, Free: 1100, SlotMiB: 1536})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	s := Server{
		Book:  b,
		Token: testBearer,
		Host:  "127.0.0.1:18741",
		Write: true,
		Now:   func() time.Time { return fixedNow },
		AuthProbe: func(now time.Time) []telemetry.AuthWarning {
			return []telemetry.AuthWarning{
				{
					Provider:   "codex",
					Severity:   "crit",
					Code:       "AUTH_EXPIRING_SOON",
					ExpiresAt:  now.Add(3 * time.Hour).UnixMilli(),
					RemainingS: 3 * 3600,
					HasRefresh: true,
					CheckedAt:  now.UnixMilli(),
					Message:    "Доступ Codex истекает через 3 ч",
				},
			}
		},
	}

	rec := doReq(s, http.MethodGet, "/api/factory-status", testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/factory-status got %d: %s", rec.Code, rec.Body.String())
	}
	if len(rec.Body.Bytes()) > MaxStatusBytes {
		t.Fatalf("factory-status exceeded %d bytes: %d", MaxStatusBytes, len(rec.Body.Bytes()))
	}
	if strings.Contains(rec.Body.String(), testBearer) {
		t.Fatal("factory-status leaked bearer token")
	}
	var payload struct {
		OK           bool                    `json:"ok"`
		AuthWarnings []telemetry.AuthWarning `json:"auth_warnings"`
		MemGuards    []telemetry.MemGuard    `json:"mem_guards"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode bridge status: %v", err)
	}
	if !payload.OK || len(payload.AuthWarnings) != 1 || payload.AuthWarnings[0].Provider != "codex" || payload.AuthWarnings[0].Severity != "crit" {
		t.Fatalf("bridge missing auth_warnings: %+v", payload)
	}
	if len(payload.MemGuards) != 1 || payload.MemGuards[0].Machine != "cloud-worker" || payload.MemGuards[0].Severity != "crit" {
		t.Fatalf("bridge missing mem_guards: %+v", payload)
	}
}

// ── W1-05b Factory Events, Strict ACK & Loopback Webhook Tests ──────────────

func readDeliverySignal(t *testing.T, b *book.Book, consumer string) (DeliveryState, bool) {
	t.Helper()
	st, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	sig := st.Signals[deliverySignalID(consumer)]
	if sig.ID == "" {
		return DeliveryState{}, false
	}
	if sig.Kind != "delivery" {
		t.Fatalf("signal %s kind=%q want delivery", sig.ID, sig.Kind)
	}
	if !book.Clean(sig.Ref) {
		t.Fatalf("signal %s ref failed book.Clean: %q", sig.ID, sig.Ref)
	}
	ds, err := decodeDeliveryState(sig.Ref)
	if err != nil {
		t.Fatalf("decode signal %s ref=%q: %v", sig.ID, sig.Ref, err)
	}
	return ds, true
}

func seedThreeEventTx(t *testing.T, b *book.Book) (prevEmptySeq int64, threeEventSeq int64) {
	t.Helper()
	seedProjects(t, b)
	st, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	prevEmptySeq = int64(st.Seq)

	// One transaction producing 3 distinct projected events:
	// idx 0: spec_review_completed (autoresearcher)
	// idx 1: fast_track_submitted (darkfactory)
	// idx 2: task_done (mo-grader)
	err = b.Change(2000, "multi_event", func(x *book.Tx) error {
		x.Put(book.SpecReview{
			ID:             "SR1",
			CaseID:         "case01",
			Project:        "autoresearcher",
			Round:          1,
			SpecPath:       "docs/spec.md",
			PlanPath:       "docs/plan.json",
			Profile:        "feature",
			SpecSHA256:     strings.Repeat("1", 64),
			PlanSHA256:     strings.Repeat("2", 64),
			ManifestSHA256: strings.Repeat("3", 64),
			SessionID:      "sess-1",
			LogSource:      "/private/transcript_full.jsonl",
			LogSHA256:      strings.Repeat("4", 64),
			AuthorFamilies: []string{"google"},
			Provider:       "devin",
			Family:         "devin",
			Model:          "swe-2.1",
			ReportRelPath:  "autoresearcher/SR1.md",
			ReportSHA256:   strings.Repeat("5", 64),
			Status:         "pass",
			Summary:        "Spec approved",
			At:             2000,
		})
		x.Put(book.Task{
			ID:        "T10",
			Project:   "darkfactory",
			Title:     "Urgent fast track fix",
			Role:      "worker",
			Status:    "queued",
			FastTrack: true,
			Priority:  2,
			Created:   2000,
		})
		x.Put(book.Task{
			ID:       "T11",
			Project:  "mo-grader",
			Title:    "Completed grading task",
			Role:     "worker",
			Status:   "done",
			SHA:      strings.Repeat("a", 40),
			Priority: 3,
			Created:  2000,
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err = b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	threeEventSeq = int64(st.Seq)
	return prevEmptySeq, threeEventSeq
}

func newTestBridgeServer(b *book.Book, roPath, host string, write bool) Server {
	tVal := testBearer
	return Server{Book: b, ReadOnlyPath: roPath, Token: tVal, Host: host, Write: write}
}

// eventExchange exercises the real router including authentication, strict
// ACK decoding and duplicate HTTP fields. A conflict must be entirely inert.
func eventExchange(t *testing.T, s Server, target, body string, headers []string, status int, gen string) notify.Response {
	t.Helper()
	const header = "X-Book-Generation"
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	req := httptest.NewRequestWithContext(t.Context(), method, "/api/factory-events"+target, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testBearer)
	req.Header.Set("Content-Type", "application/json")
	for _, value := range headers {
		req.Header.Add(header, value)
	}
	var before book.State
	if s.Book != nil && status != 200 {
		var err error
		before, err = s.Book.View(0)
		if err != nil {
			t.Fatal(err)
		}
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	if rr.Code != status {
		t.Fatalf("%s %s %q header=%q: %d %s, want %d", method, target, body, headers, rr.Code, rr.Body, status)
	}
	if got := rr.Header().Values(header); gen == "" && len(got) != 0 || gen != "" && !slices.Equal(got, []string{gen}) {
		t.Fatalf("response generation: %q want %q", got, gen)
	}
	var page notify.Response
	if status != 200 {
		if status == 409 && strings.TrimSpace(rr.Body.String()) != `{"error":"CURSOR_GENERATION","ok":false}` {
			t.Fatalf("unexpected conflict: %s", rr.Body)
		}
		if s.Book != nil {
			after, err := s.Book.View(0)
			if err != nil || before.Seq != after.Seq || !reflect.DeepEqual(before.Signals, after.Signals) {
				t.Fatalf("%s %s changed served/ACK checkpoint: %d -> %d (%v)", method, target, before.Seq, after.Seq, err)
			}
		}
		return page
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	if body != "" {
		var in factoryEventAckRequest
		if json.Unmarshal([]byte(body), &in) != nil || len(fields) != 3 || string(fields["ok"]) != "true" || string(fields["consumer"]) != fmt.Sprintf("%q", in.Consumer) || string(fields["acked_cursor"]) != fmt.Sprintf("%q", in.Cursor) {
			t.Fatalf("ACK schema changed: %s", rr.Body)
		}
	} else if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil || len(fields) != 6 || page.NextCursor == "" || page.Events == nil || page.RecentEvents == nil {
		t.Fatalf("page schema changed: %s %v", rr.Body, err)
	}
	return page
}

func TestFactoryEventsGenerationProtocol(t *testing.T) {
	for _, migrated := range []bool{false, true} {
		t.Run(fmt.Sprintf("migrated=%t", migrated), func(t *testing.T) {
			b, path := openTestBook(t)
			seedThreeEventTx(t, b)
			gen, wrong := "", strings.Repeat("d", 64)
			if migrated {
				gen = strings.Repeat("a", 64)
				if err := b.Change(3000, "migration_receipt", func(x *book.Tx) error {
					x.Put(book.MigrationReceipt{ID: gen, SourceHeadSHA256: gen, KeptRows: x.Seq, SourceSeq: x.Seq + 5, DroppedTelemetryRows: 5, BackupSHA256: wrong, AtMs: x.At, PolicyVersion: "split-v1"})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			good := []string{gen}
			bad := [][]string{{wrong}, {gen, gen}, {gen, wrong}, {"", ""}, {gen + "," + gen}}
			badRequired := slices.Clone(bad)
			if migrated {
				bad = append(bad, []string{""})
				badRequired = append(bad, nil)
			}
			ro := newTestBridgeServer(b, "", "", false)
			file := newTestBridgeServer(nil, path, "", false)
			s := newTestBridgeServer(b, "", "", true)
			for _, srv := range []Server{ro, file, s} {
				for _, query := range []string{"", "?after=0:0"} {
					for _, h := range bad {
						eventExchange(t, srv, query, "", h, 409, "")
					}
					for _, h := range [][]string{nil, good} {
						p := eventExchange(t, srv, query, "", h, 200, gen)
						if p.Cursor != "0:0" || len(p.Events) != 0 || len(p.RecentEvents) != 3 {
							t.Fatalf("bootstrap %+v", p)
						}
					}
				}
				for _, h := range badRequired {
					eventExchange(t, srv, "?consumer=retry&after=1:0", "", h, 409, "")
					eventExchange(t, srv, "?after=555:0", "", h, 409, "")
				}
				if !migrated {
					eventExchange(t, srv, "?after=1:0", "", nil, 200, gen)
				}
				if p := eventExchange(t, srv, "?after=1:0", "", good, 200, gen); len(p.Events) != 3 || p.NextCursor != "2:2" {
					t.Fatalf("correct retry: %+v", p)
				}
			}
			if _, ok := readDeliverySignal(t, b, "retry"); ok {
				t.Fatal("failed GET created a checkpoint")
			}
			// With no checkpoint only the current bootstrap cursor can be ACKed.
			boot := eventExchange(t, file, "", "", nil, 200, gen)
			fresh := fmt.Sprintf(`{"consumer":"fresh","cursor":%q}`, boot.NextCursor)
			for _, srv := range []Server{ro, file, s} {
				for _, h := range badRequired {
					eventExchange(t, srv, "/ack", fresh, h, 409, "")
					eventExchange(t, srv, "/ack", `{}`, h, 409, "")
				}
				if !srv.Write {
					eventExchange(t, srv, "/ack", fresh, good, 403, "")
				}
			}
			eventExchange(t, s, "/ack", fresh, good, 200, gen)
			zero := `{"consumer":"retry","cursor":"0:0"}`
			first := `{"consumer":"retry","cursor":"2:0"}`
			last := `{"consumer":"retry","cursor":"2:2"}`
			for _, body := range []string{zero, first, last} {
				for _, h := range badRequired {
					eventExchange(t, s, "/ack", body, h, 409, "")
				}
			}
			p := eventExchange(t, s, "?consumer=retry&after=1:0&limit=1", "", good, 200, gen)
			if p.NextCursor != "2:0" || !p.HasMore {
				t.Fatalf("first page: %+v", p)
			}
			eventExchange(t, s, "/ack", `{"consumer":"retry","cursor":"2:0","generation":"extra"}`, good, 400, "")
			eventExchange(t, s, "/ack", zero, good, 200, gen)
			eventExchange(t, s, "/ack", last, good, 400, "")
			for _, h := range badRequired {
				eventExchange(t, s, "/ack", zero, h, 409, "")
				eventExchange(t, s, "/ack", first, h, 409, "")
				eventExchange(t, s, "?consumer=retry&after=2:0", "", h, 409, "")
			}
			if !migrated {
				eventExchange(t, s, "/ack", first, nil, 200, gen)
			}
			eventExchange(t, s, "/ack", first, good, 200, gen)
			for _, h := range badRequired {
				eventExchange(t, s, "/ack", first, h, 409, "")
			}
			eventExchange(t, s, "?consumer=retry&after=2:0", "", good, 200, gen)
			for _, h := range badRequired {
				eventExchange(t, s, "/ack", last, h, 409, "")
			}
			eventExchange(t, s, "/ack", last, good, 200, gen)
			ds, ok := readDeliverySignal(t, b, "retry")
			if !ok || ds.AckedCursor != "2:2" || ds.MaxServedCursor != "2:2" || ds.Generation != gen {
				t.Fatalf("state: %+v", ds)
			}
			// Only silent Book rows have moved the head. Bootstrap+ACK polling
			// must now be a fixed point, even with other consumers present.
			before, err := b.Count()
			if err != nil {
				t.Fatal(err)
			}
			// The delivery signal itself is in range but was never served.
			eventExchange(t, s, "/ack", fmt.Sprintf(`{"consumer":"retry","cursor":"%d:0"}`, before), good, 400, "")
			for range 4 {
				p := eventExchange(t, s, "?consumer=retry", "", nil, 200, gen)
				eventExchange(t, s, "/ack", fmt.Sprintf(`{"consumer":"retry","cursor":%q}`, p.NextCursor), good, 200, gen)
				eventExchange(t, s, "/ack", last, good, 200, gen)
			}
			if n, err := b.Count(); err != nil || n != before {
				t.Fatalf("self-wake: %d -> %d %v", before, n, err)
			}
			b.Close()
			eventExchange(t, file, "", "", nil, 200, gen)
			for _, h := range badRequired {
				eventExchange(t, file, "?after=1:0", "", h, 409, "")
			}
			eventExchange(t, file, "?after=1:0", "", good, 200, gen)
		})
	}
}

func TestDeliveryCompetingGenerationWrites(t *testing.T) {
	b, path := openTestBook(t)
	seedThreeEventTx(t, b)
	reader, err := book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	stale, err := reader.ReadEventWindow(t.Context(), "client")
	if err != nil {
		t.Fatal(err)
	}
	gen := strings.Repeat("a", 64)
	if err := b.Change(3000, "migration_receipt", func(x *book.Tx) error {
		x.Put(book.MigrationReceipt{ID: gen, SourceHeadSHA256: gen, KeptRows: x.Seq, SourceSeq: x.Seq, BackupSHA256: strings.Repeat("b", 64), AtMs: x.At, PolicyVersion: "split-v1"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ds := DeliveryState{AckedCursor: "0:0", MaxServedCursor: "2:2"}
	if err := saveDelivery(reader, &stale, "client", ds, false); !errors.Is(err, notify.ErrCursorGeneration) {
		t.Fatalf("accepted stale snapshot: %v", err)
	}
	current, err := reader.ReadEventWindow(t.Context(), "client")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveDelivery(reader, &current, "client", ds, false); !errors.Is(err, notify.ErrCursorGeneration) {
		t.Fatalf("accepted stale checkpoint: %v", err)
	}
	// Concurrent valid retries must converge to one served write and one ACK;
	// wrong-generation requests cannot borrow either success.
	servers := []Server{newTestBridgeServer(b, "", "", true), newTestBridgeServer(reader, "", "", true)}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		target := "/api/factory-events?consumer=client&after=1:0"
		var body []byte
		if method == http.MethodPost {
			target = "/api/factory-events/ack"
			body = []byte(`{"consumer":"client","cursor":"2:2"}`)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				<-start
				value, want := gen, 200
				if i%3 == 0 {
					value, want = "", 409
				}
				w := doReq(servers[i%2], method, target, testBearer, body, map[string]string{notify.GenerationHeader: value})
				if w.Code != want {
					t.Errorf("%s retry: %d %s", method, w.Code, w.Body)
				}
			})
		}
		close(start)
		wg.Wait()
	}
	if n, err := b.Count(); err != nil || n != 5 {
		t.Fatalf("extra delivery writes: %d %v", n, err)
	}
	if ds, ok := readDeliverySignal(t, b, "client"); !ok || ds.Generation != gen || ds.AckedCursor != "2:2" || ds.MaxServedCursor != "2:2" {
		t.Fatalf("wrong checkpoint: %+v", ds)
	}
}

func TestFactoryEventsGetValidationAndZeroMutation(t *testing.T) {
	b, path := openTestBook(t)
	emptySeq, multiSeq := seedThreeEventTx(t, b)
	s := newTestBridgeServer(b, "", "127.0.0.1:18741", true)

	stBefore, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	seqBefore := stBefore.Seq

	// Wrong method -> 405, missing auth -> 401
	if got := doReq(s, http.MethodPost, "/api/factory-events", testBearer, []byte(`{}`), nil).Code; got != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/factory-events got %d, want 405", got)
	}
	if got := doReq(s, http.MethodGet, "/api/factory-events", "", nil, nil).Code; got != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/factory-events got %d, want 401", got)
	}

	// All invalid query params must return exact 400 error codes with ZERO mutation.
	badCases := []struct {
		query    string
		wantCode string
	}{
		{"?consumer=", "INVALID_CONSUMER"},
		{"?consumer=webhook", "INVALID_CONSUMER"},
		{"?consumer=UpperCase", "INVALID_CONSUMER"},
		{"?consumer=../escape", "INVALID_CONSUMER"},
		{"?consumer=a&consumer=b", "INVALID_CONSUMER"},
		{"?limit=", "INVALID_LIMIT"},
		{"?limit=0", "INVALID_LIMIT"},
		{"?limit=-5", "INVALID_LIMIT"},
		{"?limit=abc", "INVALID_LIMIT"},
		{"?limit=1&limit=2", "INVALID_LIMIT"},
		{"?after=", "INVALID_CURSOR"},
		{"?after=0:1", "INVALID_CURSOR"},
		{"?after=-1:0", "INVALID_CURSOR"},
		{"?after=01:0", "INVALID_CURSOR"},
		{"?after=abc", "INVALID_CURSOR"},
		{"?after=9999:0", "INVALID_CURSOR"},
		{fmt.Sprintf("?after=%d:1", emptySeq), "INVALID_CURSOR"},
		{fmt.Sprintf("?after=%d:3", multiSeq), "INVALID_CURSOR"},
		{fmt.Sprintf("?after=%d:9", multiSeq), "INVALID_CURSOR"},
		{"?unknown=1", "invalid_query"},
	}
	for _, tc := range badCases {
		rec := doReq(s, http.MethodGet, "/api/factory-events"+tc.query, testBearer, nil, nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s: got %d body=%s, want 400", tc.query, rec.Code, rec.Body.String())
			continue
		}
		var errResp struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil || errResp.Error != tc.wantCode {
			t.Errorf("GET %s: got error=%q (raw=%s), want %q", tc.query, errResp.Error, rec.Body.String(), tc.wantCode)
		}
	}

	stAfter, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.Seq != seqBefore {
		t.Fatalf("error GET requests mutated Book: seq %d -> %d", seqBefore, stAfter.Seq)
	}
	for id := range stAfter.Signals {
		if strings.HasPrefix(id, "delivery:") {
			t.Fatalf("unexpected delivery signal created on error: %s", id)
		}
	}

	// Tampered SHA-256 chain -> 500 BOOK_CORRUPT with zero mutation.
	b.Close()
	rawDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`DROP TRIGGER immutable; UPDATE book_events SET sha256 = 'deadbeef' WHERE seq = 1`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	roCorrupt := newTestBridgeServer(nil, path, "127.0.0.1:18741", false)
	rec := doReq(roCorrupt, http.MethodGet, "/api/factory-events", testBearer, nil, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("corrupt book GET got %d body=%s, want 500", rec.Code, rec.Body.String())
	}
	var corruptErr struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &corruptErr); err != nil || corruptErr.Error != "BOOK_CORRUPT" {
		t.Fatalf("corrupt book error=%q want BOOK_CORRUPT", corruptErr.Error)
	}
}

func TestFactoryEventsGetDeliveryStateAndReadOnly(t *testing.T) {
	b, path := openTestBook(t)
	emptySeq, multiSeq := seedThreeEventTx(t, b)

	// 1. Read-only via Book (Write: false) serves events without mutating Book.
	stInit, _ := b.View(0)
	roMem := newTestBridgeServer(b, "", "", false)
	rec := doReq(roMem, http.MethodGet, fmt.Sprintf("/api/factory-events?after=%d:0&limit=500&consumer=ro-reader", emptySeq), testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("ro GET got %d: %s", rec.Code, rec.Body.String())
	}
	var roResp notify.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &roResp); err != nil {
		t.Fatal(err)
	}
	if len(roResp.Events) != 3 || roResp.NextCursor != fmt.Sprintf("%d:2", multiSeq) || roResp.HasMore {
		t.Fatalf("unexpected ro response: %+v", roResp)
	}
	stCheck, _ := b.View(0)
	if stCheck.Seq != stInit.Seq {
		t.Fatalf("read-only GET mutated Book: seq %d -> %d", stInit.Seq, stCheck.Seq)
	}

	// 2. First GET (bootstrap) on --write initializes acked_cursor="0:0" and max_served_cursor=next_cursor.
	s := newTestBridgeServer(b, "", "", true)
	rec = doReq(s, http.MethodGet, "/api/factory-events?consumer=hilbert", testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap GET got %d: %s", rec.Code, rec.Body.String())
	}
	var bootResp notify.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &bootResp); err != nil {
		t.Fatal(err)
	}
	wantBootCur := fmt.Sprintf("%d:2", multiSeq)
	if bootResp.Cursor != "0:0" || bootResp.NextCursor != wantBootCur || len(bootResp.Events) != 0 || len(bootResp.RecentEvents) != 3 || bootResp.HasMore {
		t.Fatalf("unexpected bootstrap resp: %+v", bootResp)
	}
	ds, ok := readDeliverySignal(t, b, "hilbert")
	if !ok || ds.AckedCursor != "0:0" || ds.MaxServedCursor != wantBootCur || ds.UpdatedAt <= 0 || ds.LastError != "" || ds.LastErrorCursor != "" {
		t.Fatalf("bootstrap delivery:hilbert mismatch: ok=%v ds=%+v", ok, ds)
	}

	// 3. First GET (non-bootstrap) on --write ALSO initializes acked_cursor="0:0" and max_served_cursor=next_cursor.
	rec = doReq(s, http.MethodGet, fmt.Sprintf("/api/factory-events?after=%d:0&limit=1&consumer=watcher", emptySeq), testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("first non-bootstrap GET got %d: %s", rec.Code, rec.Body.String())
	}
	var page1 notify.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &page1); err != nil {
		t.Fatal(err)
	}
	wantCur0 := fmt.Sprintf("%d:0", multiSeq)
	if len(page1.Events) != 1 || page1.NextCursor != wantCur0 || !page1.HasMore {
		t.Fatalf("unexpected page1: %+v", page1)
	}
	dsW, ok := readDeliverySignal(t, b, "watcher")
	if !ok || dsW.AckedCursor != "0:0" || dsW.MaxServedCursor != wantCur0 {
		t.Fatalf("first non-bootstrap delivery:watcher mismatch: ok=%v ds=%+v", ok, dsW)
	}

	// 4. ACK watcher at multiSeq:0, then subsequent GET advances max_served_cursor while preserving acked_cursor.
	ackBody := []byte(fmt.Sprintf(`{"consumer":"watcher","cursor":%q}`, wantCur0))
	if got := doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, ackBody, nil); got.Code != http.StatusOK {
		t.Fatalf("ack watcher got %d: %s", got.Code, got.Body.String())
	}
	rec = doReq(s, http.MethodGet, fmt.Sprintf("/api/factory-events?after=%s&limit=2&consumer=watcher", wantCur0), testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("page2 GET got %d: %s", rec.Code, rec.Body.String())
	}
	dsW, _ = readDeliverySignal(t, b, "watcher")
	if dsW.AckedCursor != wantCur0 || dsW.MaxServedCursor != wantBootCur {
		t.Fatalf("subsequent GET altered acked_cursor or failed to advance max_served: %+v", dsW)
	}

	// 5. Re-fetching an older page never regresses max_served_cursor and writes zero extra Book rows.
	stBeforeReplay, _ := b.View(0)
	rec = doReq(s, http.MethodGet, fmt.Sprintf("/api/factory-events?after=%d:0&limit=1&consumer=watcher", emptySeq), testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("older page GET got %d", rec.Code)
	}
	stAfterReplay, _ := b.View(0)
	if stAfterReplay.Seq != stBeforeReplay.Seq {
		t.Fatalf("non-advancing GET wrote extra Book tx: %d -> %d", stBeforeReplay.Seq, stAfterReplay.Seq)
	}
	dsW, _ = readDeliverySignal(t, b, "watcher")
	if dsW.MaxServedCursor != wantBootCur || dsW.AckedCursor != wantCur0 {
		t.Fatalf("older page GET regressed delivery state: %+v", dsW)
	}

	// 6. Omitted consumer defaults to "default".
	if got := doReq(s, http.MethodGet, "/api/factory-events", testBearer, nil, nil); got.Code != http.StatusOK {
		t.Fatalf("default consumer GET got %d: %s", got.Code, got.Body.String())
	}
	if dsDef, ok := readDeliverySignal(t, b, "default"); !ok || dsDef.AckedCursor != "0:0" {
		t.Fatalf("expected delivery:default signal, got ok=%v ds=%+v", ok, dsDef)
	}

	// 7. ReadOnlyPath server serves events without opening writable or mutating book.db.
	b.Close()
	roFile := newTestBridgeServer(nil, path, "", false)
	rec = doReq(roFile, http.MethodGet, fmt.Sprintf("/api/factory-events?after=%d:0&consumer=file-ro", emptySeq), testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("ReadOnlyPath GET got %d: %s", rec.Code, rec.Body.String())
	}
	var fileResp notify.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &fileResp); err != nil || len(fileResp.Events) != 3 {
		t.Fatalf("ReadOnlyPath resp err=%v events=%d", err, len(fileResp.Events))
	}
	stRo, _, err := ReadOnlyState(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := stRo.Signals[deliverySignalID("file-ro")]; exists {
		t.Fatal("ReadOnlyPath GET mutated book.db with delivery:file-ro")
	}
}

func TestReadOnlyStateVerifiedSnapshotLifecycle(t *testing.T) {
	b, path := openTestBook(t)
	seedProjects(t, b)
	if err := b.Change(1500, "extra", func(x *book.Tx) error {
		x.Put(book.Signal{ID: "probe:p1", At: 1500, Ref: "ok"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	live, head, err := ReadOnlyState(t.Context(), path)
	if err != nil {
		t.Fatalf("live ReadOnlyState: %v", err)
	}
	if len(head) != 64 || live.Seq != view.Seq || live.Last != view.Last ||
		!reflect.DeepEqual(live.Projects, view.Projects) || !reflect.DeepEqual(live.Signals, view.Signals) {
		t.Fatalf("live snapshot mismatch: head=%q seq=%d/%d", head, live.Seq, view.Seq)
	}
	b.Close()
	closed, closedHead, err := ReadOnlyState(t.Context(), path)
	if err != nil || closedHead != head || !reflect.DeepEqual(closed, live) {
		t.Fatalf("closed snapshot mismatch: err=%v head=%q/%q", err, closedHead, head)
	}
}

func TestReadOnlyStatusDeterministicEqualTimestampQueues(t *testing.T) {
	fixedNow := time.UnixMilli(2000)
	for _, tc := range []struct {
		name   string
		queues []book.Queue
	}{
		{"a-then-z", []book.Queue{
			{ID: "a", At: 1000, Slots: 4, Free: 512, SlotMiB: 1536, Quota: map[string]int{"codex": 11}},
			{ID: "z", At: 1000, Slots: 4, Free: 8192, SlotMiB: 1536, Quota: map[string]int{"codex": 99}},
		}},
		{"z-then-a", []book.Queue{
			{ID: "z", At: 1000, Slots: 4, Free: 8192, SlotMiB: 1536, Quota: map[string]int{"codex": 99}},
			{ID: "a", At: 1000, Slots: 4, Free: 512, SlotMiB: 1536, Quota: map[string]int{"codex": 11}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, path := openTestBook(t)
			if err := b.Change(1000, "dispatch", func(x *book.Tx) error {
				for _, q := range tc.queues {
					x.Put(q)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			b.Close()
			s := newTestBridgeServer(nil, path, "127.0.0.1:18741", false)
			s.Now = func() time.Time { return fixedNow }
			var first []byte
			for i := 0; i < 50; i++ {
				rec := doReq(s, http.MethodGet, "/api/factory-status", testBearer, nil, nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("request %d got %d: %s", i, rec.Code, rec.Body.String())
				}
				if i == 0 {
					first = append([]byte(nil), rec.Body.Bytes()...)
					var payload struct {
						Quota     map[string]int       `json:"quota"`
						MemGuards []telemetry.MemGuard `json:"mem_guards"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
						t.Fatal(err)
					}
					if payload.Quota["codex"] != 11 {
						t.Fatalf("quota=%v, want deterministic lexicographically smallest queue a quota 11", payload.Quota)
					}
					if len(payload.MemGuards) != 1 || payload.MemGuards[0].Severity != "crit" || payload.MemGuards[0].Machine != "scheduler" {
						t.Fatalf("mem_guards=%+v, want critical guard from queue a free memory", payload.MemGuards)
					}
					continue
				}
				if !bytes.Equal(first, rec.Body.Bytes()) {
					t.Fatalf("request %d output diverged from first: got=%s want=%s", i, rec.Body.String(), first)
				}
			}
		})
	}
}

func TestReadOnlyStatusIgnoresStaleSamplesForMemProbe(t *testing.T) {
	fixedNow := time.UnixMilli(100000)
	b, path := openTestBook(t)
	if err := b.Change(1000, "sample", func(x *book.Tx) error {
		x.Put(book.Sample{
			ID: "stale:1", Machine: "stale", Role: "worker",
			At: fixedNow.UnixMilli() - 60000, Heartbeat: fixedNow.UnixMilli() - 60000,
			Online: true, Total: 32000, Free: 9000,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Close()
	st, _, err := ReadOnlyState(t.Context(), path)
	if err != nil {
		t.Fatalf("ReadOnlyState: %v", err)
	}
	if st.Samples != nil {
		t.Fatalf("ReadOnlyState exposed Samples=%v, want nil telemetry contract", st.Samples)
	}
	s := newTestBridgeServer(nil, path, "127.0.0.1:18741", false)
	s.Now = func() time.Time { return fixedNow }
	s.MemProbe = func() (int64, int64) {
		return 32000, 512
	}
	rec := doReq(s, http.MethodGet, "/api/factory-status", testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status got %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		MemGuards []telemetry.MemGuard `json:"mem_guards"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.MemGuards) != 1 || payload.MemGuards[0].Machine != "local" || payload.MemGuards[0].Severity != "crit" || payload.MemGuards[0].Code != "MEM_GUARD_CRIT" {
		t.Fatalf("mem_guards=%+v, want critical local MemProbe warning preserved", payload.MemGuards)
	}
}

func TestReadOnlyStateRejectsUnsafeAndCorruptFiles(t *testing.T) {
	_, path := openTestBook(t)
	if _, _, err := ReadOnlyState(t.Context(), filepath.Join(t.TempDir(), "missing.db")); err == nil || !strings.Contains(err.Error(), "BRIDGE_BOOK") {
		t.Fatalf("missing book err=%v, want BRIDGE_BOOK", err)
	}
	sym := filepath.Join(filepath.Dir(path), "link.db")
	if err := os.Symlink(path, sym); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadOnlyState(t.Context(), sym); err == nil || !strings.Contains(err.Error(), "BRIDGE_BOOK") {
		t.Fatalf("symlink book err=%v, want BRIDGE_BOOK", err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadOnlyState(t.Context(), path); err == nil || !strings.Contains(err.Error(), "BRIDGE_BOOK") {
		t.Fatalf("0644 book err=%v, want BRIDGE_BOOK", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}

	for _, defect := range []string{"chain", "projection"} {
		t.Run(defect, func(t *testing.T) {
			b, dbPath := openTestBook(t)
			seedProjects(t, b)
			if _, _, err := ReadOnlyState(t.Context(), dbPath); err != nil {
				t.Fatalf("warm ReadOnlyState: %v", err)
			}
			b.Close()
			rawDB, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			var execErr error
			if defect == "chain" {
				_, execErr = rawDB.Exec(`DROP TRIGGER immutable; UPDATE book_events SET sha256 = 'deadbeef' WHERE seq = 1`)
			} else {
				var proj []byte
				if err = rawDB.QueryRow(`SELECT state_json FROM book_state WHERE singleton=1`).Scan(&proj); err == nil {
					_, execErr = rawDB.Exec(`UPDATE book_state SET state_json = ?`, append(proj, ' '))
				}
			}
			rawDB.Close()
			if execErr != nil {
				t.Fatal(execErr)
			}
			if _, _, err := ReadOnlyState(t.Context(), dbPath); err == nil || !strings.Contains(err.Error(), "BRIDGE_CHAIN") {
				t.Fatalf("%s corruption err=%v, want BRIDGE_CHAIN", defect, err)
			}
		})
	}
}

func TestFactoryEventsAckStrictValidationAndRestartPersistence(t *testing.T) {
	b, path := openTestBook(t)
	emptySeq, multiSeq := seedThreeEventTx(t, b)
	s := newTestBridgeServer(b, "", "127.0.0.1:18741", true)

	// Wrong method -> 405
	if got := doReq(s, http.MethodGet, "/api/factory-events/ack", testBearer, nil, nil).Code; got != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/factory-events/ack got %d, want 405", got)
	}

	// Read-only server -> 403 {"error":"READ_ONLY"}
	roServer := newTestBridgeServer(b, "", "127.0.0.1:18741", false)
	roRec := doReq(roServer, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(`{"consumer":"hilbert","cursor":"0:0"}`), nil)
	if roRec.Code != http.StatusForbidden {
		t.Fatalf("RO ack got %d body=%s, want 403", roRec.Code, roRec.Body.String())
	}
	var roErr struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(roRec.Body.Bytes(), &roErr); err != nil || roErr.Error != "READ_ONLY" {
		t.Fatalf("RO ack error=%q want READ_ONLY", roErr.Error)
	}

	// Strict JSON validation: unknown fields, bad content-type, reserved/bad consumer, bad cursor syntax.
	if got := doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(`{"consumer":"hilbert","cursor":"0:0","extra":1}`), nil).Code; got != http.StatusBadRequest {
		t.Fatalf("unknown field ack got %d, want 400", got)
	}
	if got := doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(`{"consumer":"hilbert","cursor":"0:0"}`), map[string]string{"Content-Type": "text/plain"}).Code; got != http.StatusUnsupportedMediaType {
		t.Fatalf("bad content-type ack got %d, want 415", got)
	}
	for _, body := range []string{
		`{"consumer":"webhook","cursor":"0:0"}`,
		`{"consumer":"","cursor":"0:0"}`,
		`{"consumer":"Bad_Consumer","cursor":"0:0"}`,
		`{"cursor":"0:0"}`,
	} {
		rec := doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(body), nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"INVALID_CONSUMER"`) {
			t.Fatalf("body=%s got code=%d resp=%s, want 400 INVALID_CONSUMER", body, rec.Code, rec.Body.String())
		}
	}
	for _, body := range []string{
		`{"consumer":"hilbert","cursor":"0:1"}`,
		`{"consumer":"hilbert","cursor":"bad"}`,
		`{"consumer":"hilbert","cursor":"-1:0"}`,
		`{"consumer":"hilbert","cursor":""}`,
		`{"consumer":"hilbert"}`,
	} {
		rec := doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(body), nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"INVALID_CURSOR"`) {
			t.Fatalf("body=%s got code=%d resp=%s, want 400 INVALID_CURSOR", body, rec.Code, rec.Body.String())
		}
	}

	// No-prior-signal bootstrap-only ACK:
	// Current head is multiSeq with 3 events (0..2), so bootstrap cursor is multiSeq:2.
	bootCur := fmt.Sprintf("%d:2", multiSeq)
	nonBootCur := fmt.Sprintf("%d:0", multiSeq)
	rec := doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"fresh","cursor":%q}`, nonBootCur)), nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"INVALID_CURSOR"`) {
		t.Fatalf("no-prior-signal non-bootstrap ack got %d %s, want 400 INVALID_CURSOR", rec.Code, rec.Body.String())
	}
	if _, exists := readDeliverySignal(t, b, "fresh"); exists {
		t.Fatal("failed bootstrap-only ack should not create delivery:fresh")
	}
	rec = doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"fresh","cursor":%q}`, bootCur)), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("no-prior-signal bootstrap ack got %d %s, want 200", rec.Code, rec.Body.String())
	}
	var ackResp struct {
		OK          bool   `json:"ok"`
		Consumer    string `json:"consumer"`
		AckedCursor string `json:"acked_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ackResp); err != nil || !ackResp.OK || ackResp.Consumer != "fresh" || ackResp.AckedCursor != bootCur {
		t.Fatalf("unexpected ack response: %s", rec.Body.String())
	}
	dsFresh, ok := readDeliverySignal(t, b, "fresh")
	if !ok || dsFresh.AckedCursor != bootCur || dsFresh.MaxServedCursor != bootCur {
		t.Fatalf("delivery:fresh mismatch: ok=%v ds=%+v", ok, dsFresh)
	}

	// Serve ONLY multiSeq:0 to consumer "hilbert" (limit=1) so max_served_cursor == multiSeq:0.
	rec = doReq(s, http.MethodGet, fmt.Sprintf("/api/factory-events?after=%d:0&limit=1&consumer=hilbert", emptySeq), testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("hilbert GET limit=1 got %d: %s", rec.Code, rec.Body.String())
	}

	// Separate negative test 1: out-of-range idx (multiSeq:9 when tx has multiSeq:0..2) -> 400 INVALID_CURSOR.
	rec = doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"hilbert","cursor":"%d:9"}`, multiSeq)), nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"INVALID_CURSOR"`) {
		t.Fatalf("out-of-range idx ack got %d %s, want 400 INVALID_CURSOR", rec.Code, rec.Body.String())
	}

	// Separate negative test 2 (A4C-R1-02): syntactically valid, in-range-but-unserved cursor
	// (multiSeq:2 exists in tx multiSeq, while max_served_cursor == multiSeq:0) -> 400 INVALID_CURSOR.
	rec = doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"hilbert","cursor":"%d:2"}`, multiSeq)), nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"INVALID_CURSOR"`) {
		t.Fatalf("valid-in-range-but-unserved ack got %d %s, want 400 INVALID_CURSOR", rec.Code, rec.Body.String())
	}

	// Valid ACK at served cursor multiSeq:0 succeeds.
	rec = doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"hilbert","cursor":"%d:0"}`, multiSeq)), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("ack multiSeq:0 got %d %s", rec.Code, rec.Body.String())
	}

	// Serve remaining events multiSeq:1 and multiSeq:2, then ACK multiSeq:2.
	rec = doReq(s, http.MethodGet, fmt.Sprintf("/api/factory-events?after=%d:0&limit=5&consumer=hilbert", multiSeq), testBearer, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("hilbert GET remaining got %d", rec.Code)
	}
	rec = doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"hilbert","cursor":"%d:2"}`, multiSeq)), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("ack multiSeq:2 got %d %s", rec.Code, rec.Body.String())
	}

	// Regression (< acked_cursor) rejected with 400 INVALID_CURSOR.
	rec = doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"hilbert","cursor":"%d:1"}`, multiSeq)), nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"INVALID_CURSOR"`) {
		t.Fatalf("regression ack got %d %s, want 400 INVALID_CURSOR", rec.Code, rec.Body.String())
	}

	// Idempotent repeat (== acked_cursor) returns 200 without creating a new Book transaction.
	stPreRepeat, _ := b.View(0)
	rec = doReq(s, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"hilbert","cursor":"%d:2"}`, multiSeq)), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent repeat ack got %d %s, want 200", rec.Code, rec.Body.String())
	}
	stPostRepeat, _ := b.View(0)
	if stPostRepeat.Seq != stPreRepeat.Seq {
		t.Fatalf("idempotent ack mutated Book: seq %d -> %d", stPreRepeat.Seq, stPostRepeat.Seq)
	}

	// Close and reopen Book to verify durable restart persistence of delivery:hilbert.
	b.Close()
	b2, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()

	s2 := newTestBridgeServer(b2, "", "127.0.0.1:18741", true)
	dsReopened, ok := readDeliverySignal(t, b2, "hilbert")
	if !ok || dsReopened.AckedCursor != bootCur || dsReopened.MaxServedCursor != bootCur {
		t.Fatalf("reopened delivery:hilbert mismatch: ok=%v ds=%+v", ok, dsReopened)
	}
	// Regression still rejected after restart; idempotent repeat still 200.
	if got := doReq(s2, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"hilbert","cursor":"%d:0"}`, multiSeq)), nil); got.Code != http.StatusBadRequest {
		t.Fatalf("post-restart regression got %d, want 400", got.Code)
	}
	if got := doReq(s2, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"hilbert","cursor":"%d:2"}`, multiSeq)), nil); got.Code != http.StatusOK {
		t.Fatalf("post-restart repeat got %d, want 200", got.Code)
	}

	// New event added after restart cannot be ACKed until served by GET.
	if err := b2.Change(0, "post_restart_event", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T99", Project: "darkfactory", Title: "Post restart done", Role: "worker", Status: "done", SHA: strings.Repeat("d", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stNew, _ := b2.View(0)
	newCur := fmt.Sprintf("%d:0", stNew.Seq)
	if got := doReq(s2, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"hilbert","cursor":%q}`, newCur)), nil); got.Code != http.StatusBadRequest {
		t.Fatalf("unserved post-restart ack got %d, want 400", got.Code)
	}
	if got := doReq(s2, http.MethodGet, fmt.Sprintf("/api/factory-events?after=%s&consumer=hilbert", bootCur), testBearer, nil, nil); got.Code != http.StatusOK {
		t.Fatalf("post-restart GET got %d: %s", got.Code, got.Body.String())
	}
	if got := doReq(s2, http.MethodPost, "/api/factory-events/ack", testBearer, []byte(fmt.Sprintf(`{"consumer":"hilbert","cursor":%q}`, newCur)), nil); got.Code != http.StatusOK {
		t.Fatalf("served post-restart ack got %d: %s", got.Code, got.Body.String())
	}
}

func TestValidateWebhookURLAndOptions(t *testing.T) {
	for _, good := range []string{
		"http://127.0.0.1:18749/hook",
		"https://127.0.0.1:8443/events",
		"http://127.0.0.1/hook",
		"http://[::1]:18749/hook",
		"https://[::1]/events",
	} {
		if _, err := ValidateWebhookURL(good); err != nil {
			t.Errorf("expected %q valid, got %v", good, err)
		}
	}
	for _, bad := range []string{
		"",
		" http://127.0.0.1:18749/hook",
		"http://localhost:18749/hook",
		"http://127.0.0.2:18749/hook",
		"http://0.0.0.0:18749/hook",
		"http://[::]:18749/hook",
		"http://169.254.169.254/latest/meta-data/",
		"https://example.com/hook",
		"http://user:pass@127.0.0.1:18749/hook",
		"http://@127.0.0.1:18749/hook",
		"ftp://127.0.0.1:18749/hook",
		"http:///hook",
		"http://127.0.0.1:/hook",
		"http://127.0.0.1:0/hook",
		"http://127.0.0.1:65536/hook",
		"http://127.0.0.1:018749/hook",
		"http://[::1%25lo]:18749/hook",
		"http://[0:0:0:0:0:0:0:1]:18749/hook",
	} {
		if _, err := ValidateWebhookURL(bad); err == nil {
			t.Errorf("expected %q invalid", bad)
		}
	}

	dir := t.TempDir()
	goodTok := filepath.Join(dir, "wh.token")
	if err := os.WriteFile(goodTok, []byte("webhook_bearer_secret_012345\n"), 0600); err != nil {
		t.Fatal(err)
	}
	badPermTok := filepath.Join(dir, "wh-world.token")
	if err := os.WriteFile(badPermTok, []byte("webhook_bearer_secret_012345\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// --notify-webhook without --write MUST fail closed.
	if _, err := ValidateWebhookOptions(false, "http://127.0.0.1:18749/hook", ""); err == nil {
		t.Fatal("accepted --notify-webhook without --write")
	}
	// --notify-webhook-token-file without --notify-webhook MUST fail closed.
	if _, err := ValidateWebhookOptions(true, "", goodTok); err == nil {
		t.Fatal("accepted --notify-webhook-token-file without --notify-webhook")
	}
	// Bad URL with --write MUST fail closed.
	if _, err := ValidateWebhookOptions(true, "http://localhost:18749/hook", ""); err == nil {
		t.Fatal("accepted localhost webhook URL")
	}
	// Bad token file perms MUST fail closed.
	if _, err := ValidateWebhookOptions(true, "http://127.0.0.1:18749/hook", badPermTok); err == nil {
		t.Fatal("accepted 0644 webhook token file")
	}
	// Valid combo succeeds and returns trimmed token.
	gotTok, err := ValidateWebhookOptions(true, "http://127.0.0.1:18749/hook", goodTok)
	if err != nil || gotTok != "webhook_bearer_secret_012345" {
		t.Fatalf("valid ValidateWebhookOptions = (%q, %v)", gotTok, err)
	}
}

func TestDeliveryGenerationHandoverAndRestart(t *testing.T) {
	b, path := openTestBook(t)
	seedProjects(t, b)
	type post struct{ task, cursor, gen, key string }
	var mu sync.Mutex
	var calls []post
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e notify.Event
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil || e.Cursor != r.Header.Get("X-Darkfactory-Cursor") {
			t.Errorf("webhook: %+v %v", e, err)
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		calls = append(calls, post{e.Task, e.Cursor, r.Header.Get("X-Book-Generation"), r.Header.Get("Idempotency-Key")})
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer receiver.Close()
	pumpFor := func(db *book.Book) *WebhookPump {
		t.Helper()
		p, err := NewWebhookPump(WebhookConfig{Book: db, URL: receiver.URL, Log: func(string, ...any) {}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	pump := pumpFor(b)
	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Omit exactly seven pulse rows: the first post-cutover event will
	// reuse an old numeric cursor, with a different stable identity.
	for i := 1; i <= 7; i++ {
		if err := b.Change(0, "heartbeat", func(x *book.Tx) error {
			x.Put(book.Signal{ID: "pulse:darkfactory", Kind: "pulse", At: int64(i)})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Change(0, "tasks", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T1", Project: "darkfactory", Status: "done"})
		x.Put(book.Task{ID: "T2", Project: "darkfactory", Status: "failed"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := newTestBridgeServer(b, "", "", true)
	old := eventExchange(t, s, "?consumer=reader&after=1:0", "", nil, 200, "")
	if old.NextCursor != "10:1" || len(old.Events) != 2 {
		t.Fatalf("old page: %+v", old)
	}
	supported := []string{"reader", notify.ReservedWebhookConsumer}
	if err := b.FreezeDeliveries(t.Context(), supported); !errors.Is(err, book.ErrBookBusy) {
		t.Fatalf("undrained consumer: %v", err)
	}
	ack := `{"consumer":"reader","cursor":"10:1"}`
	eventExchange(t, s, "/ack", ack, nil, 200, "")
	if err := b.FreezeDeliveries(t.Context(), []string{"reader"}); !errors.Is(err, notify.ErrInvalidConsumer) {
		t.Fatalf("unregistered webhook: %v", err)
	}
	if err := b.FreezeDeliveries(t.Context(), supported); err != nil {
		t.Fatal(err)
	}
	eventExchange(t, s, "/ack", ack, nil, 503, "")
	eventExchange(t, s, "?consumer=reader", "", nil, 503, "")
	if err := pump.Step(t.Context()); !errors.Is(err, book.ErrMaintenance) {
		t.Fatalf("frozen pump: %v", err)
	}
	frozen, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	// Exercise the actual M1-19 splitter, private cursor map, typed receipt,
	// telemetry generation, checkpoint and file swap (not an in-memory mock).
	options := book.MigrationOptions{
		Book: path, Telemetry: filepath.Join(filepath.Dir(path), "telemetry.db"),
		BackupDir: filepath.Join(t.TempDir(), "backups"), Write: true,
		DecisionSHA256: scheduler.DecisionSHA256,
		CheckEquality: func(before, after book.State) error {
			if !reflect.DeepEqual(before.Tasks, after.Tasks) {
				return book.ErrMigrationDiff
			}
			for _, id := range supported {
				if before.Signals[deliverySignalID(id)] != after.Signals[deliverySignalID(id)] {
					return book.ErrMigrationDiff
				}
			}
			return nil
		},
		OpenStore: func(path, generation string, asOf time.Time) (book.MigrationStore, error) {
			return telemetry.OpenStoreWithOptions(path, telemetry.StoreOptions{Generation: generation, Now: func() time.Time { return asOf }})
		},
	}
	result, err := book.Migrate(t.Context(), options)
	if err != nil || !result.OK || result.DroppedTelemetryRows != 7 || result.NewSeq != 9 {
		t.Fatalf("migrate: %+v %v", result, err)
	}
	gen := result.SourceHeadSHA256
	if gen == "" || gen == result.HeadSHA256 {
		t.Fatalf("invalid generation: %+v", result)
	}
	mapped, err := filepath.Glob(filepath.Join(options.BackupDir, "migration-*", "cursors.jsonl"))
	if err != nil || len(mapped) != 1 {
		t.Fatalf("missing private map: %v", err)
	}
	data, err := os.ReadFile(mapped[0])
	if err != nil {
		t.Fatal(err)
	}
	var row struct {
		Old    int            `json:"old_seq"`
		New    int            `json:"new_seq"`
		Events []notify.Event `json:"events"`
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != result.SourceSeq || json.Unmarshal(lines[9], &row) != nil || row.Old != 10 || row.New != 3 || !reflect.DeepEqual(row.Events, old.Events) {
		t.Fatalf("private mapping: %+v", row)
	}
	reopen := func() *book.Book {
		t.Helper()
		db, err := book.OpenExisting(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		return db
	}
	b = reopen()
	if err := b.ResumeDeliveries(t.Context()); err == nil {
		t.Fatal("resumed old consumers on a migrated Book")
	}
	if err := b.Change(0, "task", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T3", Project: "darkfactory", Status: "done"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s = newTestBridgeServer(b, "", "", true)
	good := []string{gen}
	file := newTestBridgeServer(nil, path, "", false)
	if page := eventExchange(t, file, "?after=3:1", "", good, 200, gen); len(page.Events) != 1 || page.Events[0].Task != "T3" {
		t.Fatalf("read-only compact page: %+v", page)
	}
	for _, headers := range [][]string{nil, {""}, {gen, gen}, {result.HeadSHA256}, good} {
		// The old 10:0 is valid in both generations. Even knowing the new
		// hash does not authorize an old durable consumer before bootstrap.
		eventExchange(t, s, "?consumer=reader&after=10:0", "", headers, 409, "")
		eventExchange(t, s, "/ack", `{"consumer":"reader","cursor":"10:0"}`, headers, 409, "")
	}
	for range 2 {
		boot := eventExchange(t, s, "?consumer=reader&after=0:0", "", nil, 200, gen)
		if boot.NextCursor != "3:1" || len(boot.Events) != 0 || len(boot.RecentEvents) != 3 || boot.RecentEvents[1].Identity() != old.Events[1].Identity() {
			t.Fatalf("mapped boundary: %+v", boot)
		}
	}
	if ds, ok := readDeliverySignal(t, b, "reader"); !ok || ds.AckedCursor != "3:1" || ds.MaxServedCursor != "3:1" || ds.Generation != gen {
		t.Fatalf("rebased reader: %+v", ds)
	}
	fresh := eventExchange(t, s, "?consumer=reader&after=3:1", "", good, 200, gen)
	if len(fresh.Events) != 1 || fresh.Events[0].Task != "T3" || fresh.NextCursor != "10:0" {
		t.Fatalf("new events: %+v", fresh)
	}
	newAck := `{"consumer":"reader","cursor":"10:0"}`
	eventExchange(t, s, "/ack", newAck, nil, 409, "")
	eventExchange(t, s, "/ack", newAck, good, 200, gen)
	// Two concurrent independent handles must not both POST the first event.
	other := reopen()
	p1, p2 := pumpFor(b), pumpFor(other)
	var wg sync.WaitGroup
	for _, p := range []*WebhookPump{p1, p2} {
		wg.Go(func() {
			if err := p.Step(t.Context()); err != nil {
				t.Errorf("handover: %v", err)
			}
		})
	}
	wg.Wait()
	other.Close()
	if ds, ok := readDeliverySignal(t, b, notify.ReservedWebhookConsumer); !ok || ds.AckedCursor != "10:0" || ds.MaxServedCursor != "10:0" || ds.Generation != gen {
		t.Fatalf("webhook checkpoint: %+v", ds)
	}
	historical, err := b.View(frozen.Last)
	if err != nil || historical.Signals["delivery:reader"] != frozen.Signals["delivery:reader"] || historical.Signals["delivery:webhook"] != frozen.Signals["delivery:webhook"] {
		t.Fatalf("prior ACK facts lost: %v", err)
	}
	before, err := b.Count()
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	b = reopen()
	s = newTestBridgeServer(b, "", "", true)
	eventExchange(t, s, "/ack", newAck, good, 200, gen)
	for range 2 {
		if err := pumpFor(b).Step(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := b.Count(); err != nil || got != before {
		t.Fatalf("restart wrote a duplicate checkpoint: %d -> %d, %v", before, got, err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []post{{"T1", "10:0", "", "10:0"}, {"T2", "10:1", "", "10:1"}, {"T3", "10:0", gen, gen + ":10:0"}}
	if !slices.Equal(calls, want) {
		t.Fatalf("deliveries: %+v want %+v", calls, want)
	}
}

func TestDeliveryFreezeWaitsForWebhook(t *testing.T) {
	b, path := openTestBook(t)
	other, err := book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
		}
		<-release
		w.WriteHeader(200)
	}))
	defer ts.Close()
	defer unblock()
	p, err := NewWebhookPump(WebhookConfig{Book: b, URL: ts.URL, Log: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "task", func(x *book.Tx) error { x.Put(book.Task{ID: "T1", Status: "done"}); return nil }); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.Step(t.Context()) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no webhook POST")
	}
	// Network I/O holds only the delivery lock. A second handle can still
	// read/write the Book, but may not freeze a half-confirmed delivery.
	if err := other.Change(0, "cursor", func(x *book.Tx) error {
		x.Put(book.Signal{ID: "cursor:telegram", Kind: "cursor", At: 77, Ref: "confirmed"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := other.FreezeDeliveries(ctx, []string{"webhook"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("in-flight freeze: %v", err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := other.FreezeDeliveries(t.Context(), []string{"webhook"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Step(t.Context()); !errors.Is(err, book.ErrMaintenance) {
		t.Fatalf("frozen: %v", err)
	}
	if err := other.ResumeDeliveries(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := p.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	st, err := b.View(0)
	if err != nil || hits.Load() != 1 || st.Signals["cursor:telegram"].At != 77 || st.Signals["cursor:telegram"].Ref != "confirmed" {
		t.Fatalf("duplicate or unrelated cursor change: %d %v", hits.Load(), err)
	}
}

func TestWebhookPumpLifecycleOrderingAuthAndRestartDedup(t *testing.T) {
	b, path := openTestBook(t)
	_, histSeq := seedThreeEventTx(t, b)
	wantBootstrap := fmt.Sprintf("%d:2", histSeq)

	const whAuthVal = "wh_rfc6750_auth_val_987654321"
	type receivedCall struct {
		Auth        string
		ContentType string
		CursorHdr   string
		IdempHdr    string
		Event       notify.Event
	}
	var mu sync.Mutex
	var received []receivedCall
	deliveredCh := make(chan string, 16)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var ev notify.Event
		if err := json.Unmarshal(body, &ev); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, receivedCall{
			Auth:        r.Header.Get("Authorization"),
			ContentType: r.Header.Get("Content-Type"),
			CursorHdr:   r.Header.Get("X-Darkfactory-Cursor"),
			IdempHdr:    r.Header.Get("Idempotency-Key"),
			Event:       ev,
		})
		mu.Unlock()
		deliveredCh <- ev.Cursor
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	pump, err := NewWebhookPump(WebhookConfig{
		Book:         b,
		URL:          ts.URL + "/hook",
		AuthValue:    whAuthVal,
		PollInterval: 15 * time.Millisecond,
		Sleep:        func(context.Context, time.Duration) error { return nil },
		Log:          func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		pump.Run(ctx)
	}()

	// Wait for t=0 bootstrap to persist delivery:webhook without replaying history.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ds, ok := readDeliverySignal(t, b, notify.ReservedWebhookConsumer); ok && ds.AckedCursor == wantBootstrap {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	dsInit, ok := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)
	if !ok || dsInit.AckedCursor != wantBootstrap || dsInit.MaxServedCursor != wantBootstrap {
		cancel()
		<-done
		t.Fatalf("webhook bootstrap state mismatch: ok=%v ds=%+v want=%s", ok, dsInit, wantBootstrap)
	}
	mu.Lock()
	initialCount := len(received)
	mu.Unlock()
	if initialCount != 0 {
		cancel()
		<-done
		t.Fatalf("webhook replayed %d historical events on first startup", initialCount)
	}

	// External polling consumer remains completely isolated from delivery:webhook.
	srv := newTestBridgeServer(b, "", "", true)
	if rec := doReq(srv, http.MethodGet, "/api/factory-events?consumer=hilbert", testBearer, nil, nil); rec.Code != http.StatusOK {
		cancel()
		<-done
		t.Fatalf("hilbert poll got %d", rec.Code)
	}

	// Write 3 new events in one tx + 1 event in another tx (4 total).
	var batchSeq, singleSeq int
	if err := b.Change(0, "batch_new", func(x *book.Tx) error {
		batchSeq = x.Seq + 1
		x.Put(book.Task{ID: "T20", Project: "autoresearcher", Title: "Done 1", Role: "worker", Status: "done", SHA: strings.Repeat("1", 40)})
		x.Put(book.Task{ID: "T21", Project: "darkfactory", Title: "Failed 2", Role: "worker", Status: "failed", Feedback: "L1 failed"})
		x.Put(book.Task{ID: "T22", Project: "mo-grader", Title: "FT 3", Role: "worker", Status: "queued", FastTrack: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "single_new", func(x *book.Tx) error {
		singleSeq = x.Seq + 1
		x.Put(book.Task{ID: "T23", Project: "darkfactory", Title: "Done 4", Role: "worker", Status: "done", SHA: strings.Repeat("2", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	wantOrder := []string{
		fmt.Sprintf("%d:0", batchSeq),
		fmt.Sprintf("%d:1", batchSeq),
		fmt.Sprintf("%d:2", batchSeq),
		fmt.Sprintf("%d:0", singleSeq),
	}
	var gotOrder []string
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for len(gotOrder) < len(wantOrder) {
		select {
		case c := <-deliveredCh:
			gotOrder = append(gotOrder, c)
		case <-timer.C:
			cancel()
			<-done
			t.Fatalf("timed out waiting for webhook deliveries: got %v want %v", gotOrder, wantOrder)
		}
	}

	// Wait for durable delivery:webhook persistence of the final cursor before stopping pump.
	ackDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(ackDeadline) {
		if ds, ok := readDeliverySignal(t, b, notify.ReservedWebhookConsumer); ok && ds.AckedCursor == wantOrder[3] {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Stop pump cleanly and verify delivery headers, ordering, auth, and isolation.
	cancel()
	<-done

	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("webhook delivery order=%v want=%v", gotOrder, wantOrder)
	}
	mu.Lock()
	calls := slices.Clone(received)
	mu.Unlock()
	if len(calls) != 4 {
		t.Fatalf("expected 4 webhook POSTs, got %d", len(calls))
	}
	for i, c := range calls {
		if c.Auth != "Bearer"+" "+whAuthVal {
			t.Errorf("call %d auth=%q want RFC6750 Bearer", i, c.Auth)
		}
		if c.ContentType != "application/json" {
			t.Errorf("call %d content-type=%q", i, c.ContentType)
		}
		if c.CursorHdr != wantOrder[i] || c.IdempHdr != wantOrder[i] || c.Event.Cursor != wantOrder[i] {
			t.Errorf("call %d cursor mismatch: hdr=%q idemp=%q body=%q want=%q", i, c.CursorHdr, c.IdempHdr, c.Event.Cursor, wantOrder[i])
		}
	}
	dsDone, ok := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)
	if !ok || dsDone.AckedCursor != wantOrder[3] || dsDone.MaxServedCursor != wantOrder[3] {
		t.Fatalf("delivery:webhook final mismatch: ok=%v ds=%+v", ok, dsDone)
	}
	dsHilbert, ok := readDeliverySignal(t, b, "hilbert")
	if !ok || dsHilbert.AckedCursor != "0:0" {
		t.Fatalf("webhook pump unexpectedly mutated delivery:hilbert: %+v", dsHilbert)
	}

	// Restart dedup: close and reopen Book, run a fresh pump, assert zero duplicate deliveries.
	b.Close()
	b2, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()

	pump2, err := NewWebhookPump(WebhookConfig{
		Book:      b2,
		URL:       ts.URL + "/hook",
		AuthValue: whAuthVal,
		Sleep:     func(context.Context, time.Duration) error { return nil },
		Log:       func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pump2.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	afterRestartCount := len(received)
	mu.Unlock()
	if afterRestartCount != 4 {
		t.Fatalf("restart replayed events: total=%d want 4", afterRestartCount)
	}

	// Adding 1 new event after restart delivers strictly that 1 event.
	if err := b2.Change(0, "after_restart", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T24", Project: "darkfactory", Title: "Post restart 5", Role: "worker", Status: "done", SHA: strings.Repeat("3", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := pump2.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	finalCount := len(received)
	mu.Unlock()
	if finalCount != 5 {
		t.Fatalf("expected 5 total deliveries after post-restart event, got %d", finalCount)
	}
}

func TestWebhookPumpRetriableBackoffAndExhaustion(t *testing.T) {
	b, _ := openTestBook(t)
	seedProjects(t, b)

	var attempts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 5 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	var sleeps []time.Duration
	pump, err := NewWebhookPump(WebhookConfig{
		Book: b,
		URL:  ts.URL + "/hook",
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
		Log: func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Bootstrap at t=0.
	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	dsInit, _ := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)

	// Emit 1 event.
	if err := b.Change(0, "ev_retry", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T30", Project: "darkfactory", Title: "Retry test", Role: "worker", Status: "done", SHA: strings.Repeat("e", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stEv, _ := b.View(0)
	evCur := fmt.Sprintf("%d:0", stEv.Seq)

	// Cycle 1: 503 for all 5 attempts -> sleeps 1s, 2s, 4s, 8s, acked_cursor UNCHANGED.
	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 5 {
		t.Fatalf("cycle 1 attempts=%d want 5", got)
	}
	wantSleeps := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	if !slices.Equal(sleeps, wantSleeps) {
		t.Fatalf("cycle 1 backoff sleeps=%v want=%v", sleeps, wantSleeps)
	}
	dsAfterFail, _ := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)
	if dsAfterFail.AckedCursor != dsInit.AckedCursor {
		t.Fatalf("exhaustion advanced acked_cursor: %q -> %q", dsInit.AckedCursor, dsAfterFail.AckedCursor)
	}

	// Cycle 2: resumes at same event, succeeds on attempt 6 (1st attempt of cycle 2), advances cursor.
	sleeps = nil
	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 6 || len(sleeps) != 0 {
		t.Fatalf("cycle 2 attempts=%d sleeps=%v, want 6 attempts and 0 sleeps", got, sleeps)
	}
	dsAfterOK, _ := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)
	if dsAfterOK.AckedCursor != evCur || dsAfterOK.MaxServedCursor != evCur {
		t.Fatalf("cycle 2 failed to advance delivery:webhook: %+v want %s", dsAfterOK, evCur)
	}

	// Verify 429 Too Many Requests and per-request timeout are retriable.
	var retry429 atomic.Int32
	ts429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := retry429.Add(1)
		switch n {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			time.Sleep(120 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer ts429.Close()

	sleeps = nil
	pump429, err := NewWebhookPump(WebhookConfig{
		Book:    b,
		URL:     ts429.URL + "/hook",
		Timeout: 40 * time.Millisecond,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
		Log: func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "ev_429", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T31", Project: "darkfactory", Title: "429 and timeout retry", Role: "worker", Status: "done", SHA: strings.Repeat("f", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st429, _ := b.View(0)
	cur429 := fmt.Sprintf("%d:0", st429.Seq)
	if err := pump429.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if retry429.Load() != 3 {
		t.Fatalf("429+timeout attempts=%d want 3", retry429.Load())
	}
	if !slices.Equal(sleeps, []time.Duration{1 * time.Second, 2 * time.Second}) {
		t.Fatalf("429+timeout sleeps=%v want [1s 2s]", sleeps)
	}
	ds429, _ := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)
	if ds429.AckedCursor != cur429 {
		t.Fatalf("429+timeout acked_cursor=%q want %q", ds429.AckedCursor, cur429)
	}

	// Verify network error (connection refused on closed loopback port) is retriable:
	// executes 5 total attempts with 1s/2s/4s/8s sleeps and leaves acked_cursor unchanged.
	closedTS := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedTS.URL + "/hook"
	closedTS.Close()

	sleeps = nil
	pumpNetErr, err := NewWebhookPump(WebhookConfig{
		Book: b,
		URL:  closedURL,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
		Log: func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "ev_net_err", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T32", Project: "darkfactory", Title: "Network error retry", Role: "worker", Status: "done", SHA: strings.Repeat("9", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := pumpNetErr.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sleeps, wantSleeps) {
		t.Fatalf("network error sleeps=%v want=%v", sleeps, wantSleeps)
	}
	dsNetErr, _ := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)
	if dsNetErr.AckedCursor != cur429 {
		t.Fatalf("network error exhaustion advanced acked_cursor: %q (want %q)", dsNetErr.AckedCursor, cur429)
	}

	// Verify backoff cap at 30s.
	pumpCap, err := NewWebhookPump(WebhookConfig{
		Book:        b,
		URL:         ts.URL + "/hook",
		BaseBackoff: 10 * time.Second,
		MaxBackoff:  30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := pumpCap.backoffForAttempt(4); got != 30*time.Second {
		t.Fatalf("backoff cap=%v want 30s", got)
	}
}

func TestWebhookPumpPermanentErrorsAndRedirectSSRFRefusal(t *testing.T) {
	b, _ := openTestBook(t)
	seedProjects(t, b)

	const whNoLogVal = "wh_never_log_this_val_999"
	var redirectTargetHit atomic.Int32
	var receivedCursors []string
	var mu sync.Mutex

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-target" {
			redirectTargetHit.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		cur := r.Header.Get("X-Darkfactory-Cursor")
		mu.Lock()
		receivedCursors = append(receivedCursors, cur)
		idx := len(receivedCursors)
		mu.Unlock()
		switch idx {
		case 1:
			// 3xx redirect to external metadata IP (SSRF vector) -> MUST be denied by CheckRedirect with 0 retries.
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case 2:
			// Following event succeeds (proves no head-of-line blocking).
			w.WriteHeader(http.StatusOK)
		case 3:
			// 3xx redirect even to loopback target -> MUST also be denied by CheckRedirect with 0 retries.
			http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
		case 4:
			// Permanent 4xx -> MUST NOT retry, records HTTP_400 and advances cursor.
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer ts.Close()

	var logs []string
	var sleepCalls int
	pump, err := NewWebhookPump(WebhookConfig{
		Book:      b,
		URL:       ts.URL + "/hook",
		AuthValue: whNoLogVal,
		Sleep: func(context.Context, time.Duration) error {
			sleepCalls++
			return nil
		},
		Log: func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Bootstrap at t=0.
	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Event 1 (redirect) + Event 2 (200 OK).
	if err := b.Change(0, "ev_redirect", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T40", Project: "autoresearcher", Title: "Trigger 302", Role: "worker", Status: "done", SHA: strings.Repeat("1", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st1, _ := b.View(0)
	cur1 := fmt.Sprintf("%d:0", st1.Seq)

	if err := b.Change(0, "ev_ok_after_redirect", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T41", Project: "darkfactory", Title: "OK after 302", Role: "worker", Status: "done", SHA: strings.Repeat("2", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st2, _ := b.View(0)
	cur2 := fmt.Sprintf("%d:0", st2.Seq)

	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if redirectTargetHit.Load() != 0 {
		t.Fatal("webhook followed 3xx redirect!")
	}
	if sleepCalls != 0 {
		t.Fatalf("permanent 3xx triggered %d retry sleeps, want 0", sleepCalls)
	}
	dsAfterRedirect, _ := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)
	if dsAfterRedirect.AckedCursor != cur2 || dsAfterRedirect.MaxServedCursor != cur2 {
		t.Fatalf("expected advance past 302 to %s, got %+v", cur2, dsAfterRedirect)
	}
	if dsAfterRedirect.LastErrorCursor != cur1 || dsAfterRedirect.LastError != "REDIRECT_DENIED" {
		t.Fatalf("expected REDIRECT_DENIED at %s, got %+v", cur1, dsAfterRedirect)
	}

	// Re-running Step MUST NOT re-retry event 1.
	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	afterStep2 := len(receivedCursors)
	mu.Unlock()
	if afterStep2 != 2 {
		t.Fatalf("3xx event was re-retried on subsequent poll: count=%d", afterStep2)
	}

	// Event 3 (loopback 307 redirect) + Event 4 (400 Bad Request) + Event 5 (204 No Content).
	if err := b.Change(0, "ev_307", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T42a", Project: "autoresearcher", Title: "Trigger 307", Role: "worker", Status: "done", SHA: strings.Repeat("6", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st307, _ := b.View(0)
	cur307 := fmt.Sprintf("%d:0", st307.Seq)

	if err := b.Change(0, "ev_400", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T42", Project: "darkfactory", Title: "Trigger 400", Role: "worker", Status: "done", SHA: strings.Repeat("3", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st3, _ := b.View(0)
	cur3 := fmt.Sprintf("%d:0", st3.Seq)

	if err := b.Change(0, "ev_ok_after_400", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T43", Project: "mo-grader", Title: "OK after 400", Role: "worker", Status: "done", SHA: strings.Repeat("4", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st4, _ := b.View(0)
	cur4 := fmt.Sprintf("%d:0", st4.Seq)

	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if redirectTargetHit.Load() != 0 {
		t.Fatal("webhook followed loopback 307 redirect!")
	}
	if sleepCalls != 0 {
		t.Fatalf("permanent 307/400 triggered %d retry sleeps, want 0", sleepCalls)
	}
	dsAfter400, _ := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)
	if dsAfter400.AckedCursor != cur4 || dsAfter400.MaxServedCursor != cur4 {
		t.Fatalf("expected advance past 400 to %s, got %+v", cur4, dsAfter400)
	}
	if dsAfter400.LastErrorCursor != cur3 || dsAfter400.LastError != "HTTP_400" {
		t.Fatalf("expected HTTP_400 at %s, got %+v", cur3, dsAfter400)
	}

	// Re-running Step MUST NOT re-retry event 3 or 4.
	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	finalReceived := slices.Clone(receivedCursors)
	mu.Unlock()
	if !slices.Equal(finalReceived, []string{cur1, cur2, cur307, cur3, cur4}) {
		t.Fatalf("unexpected received cursors=%v want=[%s %s %s %s %s]", finalReceived, cur1, cur2, cur307, cur3, cur4)
	}

	// Verify logs are sanitized and never leak the auth credential.
	for _, line := range logs {
		if strings.Contains(line, whNoLogVal) || book.Sensitive(line) {
			t.Fatalf("webhook log leaked sensitive data: %q", line)
		}
	}
}

func TestWebhookPumpEmptyBookInitDeliversSubsequentEvents(t *testing.T) {
	b, _ := openTestBook(t)

	var delivered []string
	var mu sync.Mutex
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		delivered = append(delivered, r.Header.Get("X-Darkfactory-Cursor"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	pump, err := NewWebhookPump(WebhookConfig{
		Book:  b,
		URL:   ts.URL + "/hook",
		Sleep: func(context.Context, time.Duration) error { return nil },
		Log:   func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	// First startup on completely empty Book (head_seq == 0) initializes acked_cursor="0:0".
	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	ds, ok := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)
	if !ok || ds.AckedCursor != "0:0" || ds.MaxServedCursor != "0:0" {
		t.Fatalf("empty book webhook init mismatch: ok=%v ds=%+v", ok, ds)
	}

	// Subsequent event at seq >= 2 MUST be delivered cleanly (not stuck in bootstrap mode).
	if err := b.Change(0, "first_event", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 1})
		x.Put(book.Task{ID: "T50", Project: "darkfactory", Title: "After empty init", Role: "worker", Status: "done", SHA: strings.Repeat("5", 40)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, _ := b.View(0)
	wantCur := fmt.Sprintf("%d:0", st.Seq)

	if err := pump.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := slices.Clone(delivered)
	mu.Unlock()
	if !slices.Equal(got, []string{wantCur}) {
		t.Fatalf("empty book subsequent delivery=%v want=[%s]", got, wantCur)
	}
	dsAfter, _ := readDeliverySignal(t, b, notify.ReservedWebhookConsumer)
	if dsAfter.AckedCursor != wantCur || dsAfter.MaxServedCursor != wantCur {
		t.Fatalf("delivery:webhook after empty init delivery=%+v want %s", dsAfter, wantCur)
	}
}
