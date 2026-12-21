package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"df3/internal/book"
	"df3/internal/notify"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func statusFixture(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "private", "book.db")
	b, err := book.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	put := func(kind string, facts ...any) {
		t.Helper()
		if err := b.Change(1, kind, func(x *book.Tx) error {
			for _, fact := range facts {
				x.Put(fact)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	sha := strings.Repeat("a", 40)
	for _, id := range []string{"alpha", "beta"} {
		put("seed", book.Project{ID: id, Push: true}, book.Request{ID: "R-" + id, Project: id},
			book.Task{ID: "T-" + id, Project: id, Role: "release", SHA: sha},
			book.Question{ID: "Q-" + id, Project: id, Task: "T-" + id, Status: "open"},
			book.Run{ID: "U-" + id, Task: "T-" + id}, book.Sample{ID: id})
	}
	// A real successful proof needs its worker, check, critic and project even
	// though those historical runs no longer appear in the recent runs list.
	put("proof", book.Run{ID: "W", Task: "T-alpha", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", SHA: sha, Verdict: "DONE", Start: 1, End: 2},
		book.Run{ID: "C", Task: "T-alpha", Role: "check", Status: "ok", SHA: sha, Verdict: "DONE", Start: 3, End: 4},
		book.Check{ID: "C", Run: "C", SHA: sha, Path: "test.go", Passed: 1},
		book.Run{ID: "L", Task: "T-alpha", Role: "critic", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", SHA: sha, Verdict: "APPROVE", Start: 5, End: 6},
		book.Proof{ID: "P-alpha", Task: "T-alpha", Worker: "W", L1: "C", L2: "L", Files: 1, At: 7, SHA: sha, Hygiene: sha, Base: sha, Main: sha, Merge: sha, Push: sha, CI: sha, Deploy: sha, Smoke: sha},
		book.Proof{ID: "P-beta", Task: "T-beta"})
	put("sample", book.Sample{ID: "s"}, book.Lease{ID: "lease"}, book.Word{ID: "word", Text: `},"Tasks":{"fake":{}}`})
	put("heartbeat", book.Signal{ID: "pulse:alpha", At: 11}, book.Signal{ID: "pulse:beta", At: 12})
	put("heartbeat", book.Signal{ID: "pulse:beta", At: 13})
	put("subscription", book.Signal{ID: "probe:one", Ref: "old"}, book.Signal{ID: "probe:two", Ref: "stay"})
	put("subscription", book.Signal{ID: "probe:two", Ref: "new"})
	put("dispatch", book.Queue{ID: "first", At: 20, Slots: 1})
	put("heartbeat", book.Signal{ID: "probe:one", Ref: "mixed"}, book.Task{ID: "T-beta", Project: "beta"}, book.Queue{ID: "mixed", At: 30, Slots: 2})
	put("dispatch", book.Queue{ID: "low", At: 21}, book.Queue{ID: "high", At: 40, Slots: 3})
	put("dispatch", book.Queue{ID: "winner", At: 50, Slots: 4, Free: 2048, Quota: map[string]int{"shared": 80}, Rows: []book.Candidate{{ID: "T-beta"}, {ID: "T-alpha"}, {ID: "orphan"}}})
	put("dispatch", book.Queue{ID: "tie", At: 50, Slots: 5})
	put("dispatch", book.Queue{ID: "backdated", At: 10, Slots: 6})
	return file
}

// Reference the pre-optimization fold: unmarshal every event in sequence,
// including all queues and all signal maps, without using statusFold.
func referenceStatus(t *testing.T, file string) []byte {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+file+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT seq,ts,sha256,payload_json FROM book_events ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var s book.State
	var head string
	var queue book.Queue
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&s.Seq, &s.Last, &head, &payload); err != nil {
			t.Fatal(err)
		}
		delta := struct {
			*book.State
			Samples struct{}
		}{State: &s}
		if err := json.Unmarshal(payload, &delta); err != nil {
			t.Fatal(err)
		}
		for _, q := range s.Queues {
			if q.At > queue.At {
				queue = q
			}
		}
		s.Queues = nil
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := writeStatus(&out, s, head, queue, ""); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestStatusParityAndProjectFilter(t *testing.T) {
	file := statusFixture(t)
	want := referenceStatus(t, file)
	var global map[string]json.RawMessage
	for _, project := range []string{"", "alpha", "missing"} {
		args := []string{"status", "--book", file, "--existing-only", "--json"}
		if project != "" {
			args = append(args, "--project", project)
		}
		var out bytes.Buffer
		if err := runWithOut(t.Context(), args, &out); err != nil {
			t.Fatal(err)
		}
		var data map[string]json.RawMessage
		if err := json.Unmarshal(out.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		if project == "" {
			if !bytes.Equal(out.Bytes(), want) || data["project_filter"] != nil || string(data["slots"]) != "4" {
				t.Fatal("unfiltered projection differs from full replay")
			}
			global = data
			continue
		}
		if string(data["project_filter"]) != fmt.Sprintf("%q", project) {
			t.Fatal("missing project filter")
		}
		for _, k := range []string{"seq", "at_ms", "head", "slots", "free_mib", "quota", "probes"} {
			if !bytes.Equal(data[k], global[k]) {
				t.Errorf("filter changed %s", k)
			}
		}
		for k, id := range map[string]string{"projects": "alpha", "tasks": "T-alpha", "requests": "R-alpha", "open_questions": "Q-alpha", "runs": "U-alpha", "proofs": "P-alpha", "queue": "T-alpha"} {
			if project == "missing" {
				if string(data[k]) != "[]" {
					t.Errorf("unknown project returned %s=%s", k, data[k])
				}
				continue
			}
			var rows []struct {
				ID                  string
				Heartbeat           int `json:"heartbeat_ms"`
				Accepted, Published bool
			}
			if json.Unmarshal(data[k], &rows) != nil || len(rows) != 1 || rows[0].ID != id ||
				k == "projects" && rows[0].Heartbeat != 11 || k == "proofs" && (!rows[0].Accepted || !rows[0].Published) {
				t.Errorf("bad filtered %s=%s", k, data[k])
			}
		}
	}
	for _, args := range [][]string{{"snapshot", "--project", "alpha"}, {"serve", "--project="}, {"status", "--book", file, "--json", "--project="}} {
		if err := run(t.Context(), args); err == nil || !(strings.Contains(err.Error(), "CLI_MODE") || strings.Contains(err.Error(), "STATUS_FLAGS")) {
			t.Fatalf("project guard %v: %v", args, err)
		}
	}
}

func TestLatestQueueDeterministicTieAndTrim(t *testing.T) {
	s := book.State{
		Queues: map[string]book.Queue{
			"a": {ID: "a", At: 50, Slots: 4},
			"b": {ID: "b", At: 50, Slots: 5},
			"c": {ID: "c", At: 40, Slots: 9},
		},
	}
	for i := 0; i < 20; i++ {
		if q := latestQueue(s); q.ID != "b" || q.Slots != 5 {
			t.Fatalf("latestQueue = %+v, want deterministic b at At=50", q)
		}
	}
	zero := book.State{Queues: map[string]book.Queue{"z": {ID: "z", At: 0, Slots: 7}}}
	if q := latestQueue(zero); q.ID != "" || q.Slots != 0 {
		t.Fatalf("zero-time queue should stay ignored: %+v", q)
	}
	if q := latestQueue(book.State{}); q.ID != "" || q.At != 0 {
		t.Fatalf("empty queues = %+v", q)
	}
}

func TestStatusFastPathStructureAndOrdering(t *testing.T) {
	var fold statusFold
	var s book.State
	for _, tc := range []struct {
		kind, body string
		fast       bool
	}{
		{"sample", `{"Samples":{"s":{"text":"\"Tasks\":{}","nested":[1,{"Queues":{}}]}},"Leases":{},"Words":{}}`, true},
		{"heartbeat", `{"Samples":{},"\u0054asks":{"t":{"Project":"a"}}}`, false},
		{"dispatch", `{"Queues":{"q" : {"Rows":[{"ID":"At"}],"\u0041t":40,"Slots":2}}}`, true},
		{"dispatch", `{"Queues":{"x":{"At":50,"Slots":4},"y":{"At":30,"Slots":3}}}`, false},
		{"dispatch", `{"Queues":{"x":{"At":51,"Slots":4}},"Queues":{"y":{"At":45,"Slots":3}}}`, false},
		{"dispatch", `{"Queues":{"z":{"At":45,"Slots":9}}}`, true},
		{"cursor", `{"Signals":{"probe:a":{"At":1}}}`, true},
		{"delivery", `{"Signals":{"probe:a":{"At":2}},"Tasks":{}}`, false},
		{"heartbeat", `{"Signals":{"decision_revoked:D1":{"Kind":"decision_revoked"}}}`, false},
		{"owner", `{"Signals":{"probe:b":{"At":3}}}`, false},
		{"heartbeat", `{"Signals":{"probe:b":{"At":4}}}`, true},
	} {
		p := []byte(tc.body)
		fast := fold.fast(tc.kind, p)
		if fast != tc.fast || !fast && !fold.full(&s, p) {
			t.Fatalf("incorrect fold for %s", tc.body)
		}
		clear(p) // emulate RawBytes reuse on the next row
	}
	if !fold.finish(&s) || fold.queue.At != 51 || fold.queue.Slots != 4 || s.Tasks["t"].Project != "a" || s.Signals["probe:a"].At != 2 || s.Signals["probe:b"].At != 4 || s.Signals[book.DecisionRevokedSignalID("D1")].Kind != book.SignalDecisionRevoked {
		t.Fatal("lost a mixed, reserved or out-of-order fact")
	}
}

func BenchmarkStatusTelemetry(b *testing.B) {
	payload := []byte(`{"Samples":{"sensor":{"At":123,"Runs":{"a":{"CPU":1}}}},"Words":{},"Leases":{}}`)
	var fold statusFold
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	for b.Loop() {
		if !fold.fast("sample", payload) {
			b.Fatal("unexpected fallback")
		}
	}
}

func TestStatusRejectsTamperedTelemetryInPrefix(t *testing.T) {
	file := statusFixture(t)
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET payload_json='{"Samples":{}}' WHERE event_kind='sample'`); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := projectStatus(t.Context(), file, "beta", &out); err == nil || !strings.Contains(err.Error(), "STATUS_CHAIN") || out.Len() != 0 {
		t.Fatalf("tampering survived project filter: %v", err)
	}
}

func TestStatusRejectsMalformedOptimizedRows(t *testing.T) {
	for _, p := range []string{`{"Samples":{"s":[1,]}}`, `{"Words":{}} {}`, `{"Leases":{"l":`, `{"Signals":{"pulse:a":{"At":1e}}}`, `{"Queues":{"q":{"At":2,"Rows":[{}]}}}x`} {
		file := filepath.Join(t.TempDir(), "private", "book.db")
		b, err := book.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		b.Close()
		db, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		// The hash is valid: JSON syntax must independently fail closed.
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(`1:1:"book.Signal":"x":"heartbeat"::`+p)))
		_, err = db.Exec(`INSERT INTO book_events VALUES(1,1,'book.Signal','x','heartbeat',?,'',?)`, []byte(p), hash)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := projectStatus(t.Context(), file, "missing", &out); err == nil || !strings.Contains(err.Error(), "STATUS_CHAIN") || out.Len() != 0 {
			t.Fatalf("malformed row accepted: %s, err=%v", p, err)
		}
	}
}

func TestStatusRejectsProjectionCorruptionAfterWarmRead(t *testing.T) {
	file := statusFixture(t)
	var out bytes.Buffer
	if err := projectStatus(t.Context(), file, "", &out); err != nil {
		t.Fatalf("warm status failed: %v", err)
	}
	out.Reset()
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	var proj []byte
	if err := db.QueryRow(`SELECT state_json FROM book_state WHERE singleton=1`).Scan(&proj); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE book_state SET state_json = ?`, append(proj, ' ')); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	if err := projectStatus(t.Context(), file, "beta", &out); err == nil || !strings.Contains(err.Error(), "STATUS_CHAIN") || out.Len() != 0 {
		t.Fatalf("projection tampering survived: %v, out=%q", err, out.String())
	}
}

// Hold both cold reads at a barrier to prove neither can delay the listener.
// Delegate to a real reopened Book and observe the completed projections.
type warmupProbe struct {
	*book.Book
	started, finished  chan string
	release            chan struct{}
	viewSeq            int
	eventsSeq          int64
	viewErr, eventsErr error
}

func (p *warmupProbe) View(at int64) (book.State, error) {
	p.started <- "view"
	<-p.release
	s, err := p.Book.View(at)
	p.viewSeq, p.viewErr = s.Seq, err
	if at != 0 {
		p.viewErr = fmt.Errorf("unexpected view time %d", at)
	}
	p.finished <- "view"
	return s, err
}

func (p *warmupProbe) EventsSinceContext(ctx context.Context, seq int64, idx, limit int) (notify.Response, error) {
	p.started <- "events"
	<-p.release
	r, err := p.Book.EventsSinceContext(ctx, seq, idx, limit)
	p.eventsSeq, p.eventsErr = r.HeadSeq, err
	if seq != 0 || idx != 0 || limit != 1 {
		p.eventsErr = fmt.Errorf("unexpected cursor or limit %d:%d:%d", seq, idx, limit)
	}
	p.finished <- "events"
	return r, err
}

func TestServeWarmupNonblockingAndCancellation(t *testing.T) {
	file := statusFixture(t)
	for _, abort := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel_during_replay=%t", abort), func(t *testing.T) {
			b, err := book.Open(file)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			n, err := b.Count()
			if err != nil || n == 0 {
				t.Fatal("missing events")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := &warmupProbe{Book: b, started: make(chan string, 2), finished: make(chan string, 2), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(p.release) })
			defer release()
			bound := make(chan string, 1)
			srv := &http.Server{Addr: "127.0.0.1:0", Handler: http.NotFoundHandler(), BaseContext: func(ln net.Listener) context.Context {
				bound <- ln.Addr().String()
				return ctx
			}}
			done := make(chan error, 1)
			go func() { done <- serveWithWarmup(ctx, srv, p) }()
			wait := func(ch <-chan string) string {
				t.Helper()
				select {
				case v := <-ch:
					return v
				case <-time.After(5 * time.Second):
					t.Fatal("listener or projection stalled")
					return ""
				}
			}
			if wait(p.started) == wait(p.started) {
				t.Fatal("missing projection")
			}
			client := http.Client{Timeout: 2 * time.Second}
			resp, err := client.Get("http://" + wait(bound) + "/")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if abort {
				cancel()
			}
			release()
			wait(p.finished)
			wait(p.finished)
			if p.viewErr != nil || p.viewSeq != n {
				t.Fatalf("view: seq=%d err=%v", p.viewSeq, p.viewErr)
			}
			if abort && !errors.Is(p.eventsErr, context.Canceled) || !abort && (p.eventsErr != nil || p.eventsSeq != int64(n)) {
				t.Fatalf("events: seq=%d err=%v", p.eventsSeq, p.eventsErr)
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, http.ErrServerClosed) {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("serve did not shut down")
			}
		})
	}
}
