package book_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"df3/internal/api"
	"df3/internal/book"
	"df3/internal/notify"
	"df3/internal/release"
	"df3/internal/scheduler"
	"df3/internal/telemetry"
)

// The operator runs a prebuilt, uninstrumented test binary only on a detached
// copy. No environment variable, default Book path or fleet lookup selects it.
var cutoverCopy = flag.Bool("cutover-copy", false, "measure the isolated cutover copy in the current directory")

const (
	retainedRows = 1624
	proofCount   = 64
	warmups      = 20
	measurements = 200
)

// Produce a legacy WAL image in one transaction rather than serializing the
// growing projection on every insert. Migrate must verify every original byte,
// classify the mixed history, build the projection and checkpoint both stores.
func latencyFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private", "book.db")
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DROP TABLE book_state; PRAGMA user_version=0`); err != nil {
		t.Fatal(err)
	}
	seq, head := 0, ""
	at := time.Now().Add(-time.Hour).UnixMilli()
	appendPatch := func(kind, typ, id string, patch book.State) {
		t.Helper()
		seq++
		at++
		payload, err := json.Marshal(patch)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		fmt.Fprintf(h, "%d:%d:%q:%q:%q:%s:", seq, at, typ, id, kind, head)
		h.Write(payload)
		next := fmt.Sprintf("%x", h.Sum(nil))
		if _, err := tx.Exec(`INSERT INTO book_events VALUES(?,?,?,?,?,?,?,?)`, seq, at, typ, id, kind, payload, head, next); err != nil {
			t.Fatal(err)
		}
		head = next
	}
	for i := range 10 {
		id := fmt.Sprintf("project%d", i)
		appendPatch("enroll", "book.Project", id, book.State{Projects: map[string]book.Project{id: {ID: id, Rank: i + 1, Slots: 2}}})
	}
	for i := range proofCount {
		id, project := fmt.Sprintf("T%d", i), fmt.Sprintf("project%d", i%10)
		task := book.Task{ID: id, Status: "queued", Project: project, Title: "Check durable allocation and integration", AllowedPaths: []string{"src/feature.go"}}
		appendPatch("enqueue", "book.Task", id, book.State{Tasks: map[string]book.Task{id: task}})
		pulse := "pulse:" + project
		appendPatch("heartbeat", "book.Signal", pulse, book.State{Signals: map[string]book.Signal{pulse: {ID: pulse, Kind: "pulse", At: at + 1}}})
	}
	// Retained, changing allocation decisions, not identical idle ticks.
	rows := make([]book.Candidate, 20)
	for i := range rows {
		rows[i] = book.Candidate{ID: fmt.Sprintf("T%d", i), Rank: i + 1, Priority: 2, Needs: []string{"worker"}}
	}
	for i := range retainedRows - 10 - 2*proofCount {
		id := fmt.Sprintf("Q%d", i)
		chosen := rows[i%len(rows)].ID
		q := book.Queue{ID: id, At: at + 1, Expected: chosen, Chosen: chosen, Slots: 8, SlotMiB: 1024, Rows: rows}
		appendPatch("dispatch", "book.Queue", id, book.State{Queues: map[string]book.Queue{id: q}})
	}
	for i := range proofCount {
		id, sha := fmt.Sprintf("T%d", i), fmt.Sprintf("%040x", i+1)
		w, c, l2 := "W"+id, "C"+id, "L"+id
		p := book.Proof{ID: "P" + id, Task: id, SHA: sha, Hygiene: sha, Worker: w, L1: c, L2: l2, Files: 1, At: at + 1}
		appendPatch("proof", "book.Proof", p.ID, book.State{
			Tasks: map[string]book.Task{id: {ID: id, Project: fmt.Sprintf("project%d", i%10), Status: "done", SHA: sha}},
			Runs: map[string]book.Run{
				w:  {ID: w, Task: id, SHA: sha, Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Start: at - 30, End: at - 20, Status: "ok", Verdict: "DONE"},
				c:  {ID: c, Task: id, SHA: sha, Role: "check", Start: at - 20, End: at - 10, Status: "ok", Verdict: "DONE"},
				l2: {ID: l2, Task: id, SHA: sha, Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Start: at - 10, End: at, Status: "ok", Verdict: "APPROVE"},
			},
			Checks: map[string]book.Check{c: {ID: c, Run: c, Path: "l1_cmd", SHA: sha, Passed: 1}},
			Proofs: map[string]book.Proof{p.ID: p},
		})
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := book.Migrate(t.Context(), book.MigrationOptions{
		Book: path, Telemetry: filepath.Join(filepath.Dir(path), "telemetry.db"), BackupDir: filepath.Join(t.TempDir(), "backups"), Write: true,
		DecisionSHA256: scheduler.DecisionSHA256,
		CheckEquality: func(a, b book.State) error {
			if !reflect.DeepEqual(a.Proofs, b.Proofs) {
				return book.ErrMigrationDiff
			}
			for _, p := range b.Proofs {
				if !release.Green(b, p) {
					return book.ErrBookProof
				}
			}
			return nil
		},
		OpenStore: func(path, generation string, at time.Time) (book.MigrationStore, error) {
			return telemetry.OpenStoreWithOptions(path, telemetry.StoreOptions{Generation: generation, Now: func() time.Time { return at }})
		},
	})
	if err != nil || !result.OK || result.SourceSeq != retainedRows+proofCount || result.KeptRows != retainedRows || result.DroppedTelemetryRows != proofCount || result.NewSeq != retainedRows+1 || result.GreenProofs != proofCount {
		t.Fatalf("unexpected migration: %+v, %v", result, err)
	}
	return path
}

type readLatency struct {
	P50 int64 `json:"p50_ns"`
	P95 int64 `json:"p95_ns"`
}

func timeReads(t *testing.T, name string, seq int, read func() (book.State, error)) readLatency {
	t.Helper()
	var samples [measurements]time.Duration
	for i := range warmups + measurements {
		start := time.Now()
		state, err := read()
		elapsed := time.Since(start)
		if err != nil || state.Seq != seq || len(state.MigrationReceipts) != 1 {
			t.Fatalf("%s inconsistent snapshot: seq=%d err=%v", name, state.Seq, err)
		}
		if i >= warmups {
			samples[i-warmups] = elapsed
		}
	}
	slices.Sort(samples[:])
	p50, p95 := samples[99], samples[189]
	t.Logf("%s warmups=%d n=%d p50=%s p95=%s", name, warmups, measurements, p50, p95)
	// Race instrumentation also instruments the pure-Go SQLite VM. Its CI
	// regression ceiling must never substitute for the release-build gate.
	median, tail := 5*time.Millisecond, 15*time.Millisecond
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "-race" && setting.Value == "true" {
				if *cutoverCopy {
					t.Fatal("cutover measurements require an uninstrumented build")
				}
				median, tail = 40*time.Millisecond, 80*time.Millisecond
			}
		}
	}
	if p50 <= 0 || p95 < p50 || p50 > median || p95 > tail {
		t.Errorf("%s hot reads outside gate: %s/%s (limits %s/%s)", name, p50, p95, median, tail)
	}
	return readLatency{p50.Nanoseconds(), p95.Nanoseconds()}
}

func TestCompactedBookLatency(t *testing.T) {
	var path string
	if *cutoverCopy {
		dir, err := os.Getwd()
		if err != nil || !strings.HasPrefix(filepath.Base(dir), ".book-probe-") {
			t.Fatal("isolated copy required")
		}
		path = filepath.Join(dir, "book.db")
	} else {
		path = latencyFixture(t)
	}
	v, err := book.Verify(path)
	if err != nil || len(v.State.MigrationReceipts) != 1 {
		t.Fatalf("full verification: %v", err)
	}
	for _, p := range v.State.Proofs {
		if !release.Green(v.State, p) {
			t.Fatal("non-green proof")
		}
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !*cutoverCopy && (v.Seq != retainedRows+1 || v.Proofs != proofCount || st.Size() < 3<<20 || st.Size() > 8<<20) {
		t.Fatalf("unexpected compact fixture: events=%d proofs=%d bytes=%d", v.Seq, v.Proofs, st.Size())
	}
	b, err := book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := t.Context()
	window, err := b.ReadEventWindow(ctx, "")
	if err != nil || window.Generation == "" || window.Head.Seq != int64(v.Seq) {
		t.Fatalf("cursor generation: %v", err)
	}
	receipt := v.State.MigrationReceipts[window.Generation]
	var consumers []string
	for id, sig := range v.State.Signals {
		if name, ok := strings.CutPrefix(id, "delivery:"); ok {
			if _, rebased, err := window.Delivery(sig); err != nil || !rebased {
				t.Fatalf("unsealed delivery: %v", err)
			}
			consumers = append(consumers, name)
		}
	}
	slices.Sort(consumers)
	if err := window.CheckAck(notify.Cursor{}, []string{window.Generation}); err != nil || window.CheckAck(notify.Cursor{}, nil) == nil {
		t.Fatal("cursor fence")
	}
	view := func() (book.State, error) { return b.View(0) }
	status := func() (book.State, error) {
		s, head, err := book.ReadCurrent(ctx, path)
		if err == nil && head != v.HeadSHA256 {
			return book.State{}, book.ErrBookChain
		}
		return s, err
	}
	// ServeHTTP acquires current state through Live.View(0); sample that
	// separately from projection, serialization and the HTTP handler below.
	store, err := telemetry.OpenForBook(filepath.Join(filepath.Dir(path), "telemetry.db"), v.State, false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	app := api.Server{Live: b, Telemetry: store, Host: "loopback", Secret: rand.Text() + rand.Text(),
		AuthProbe: func(time.Time) []telemetry.AuthWarning { return nil }}
	metrics := map[string]any{
		"seq": v.Seq, "head_sha256": v.HeadSHA256, "main_bytes": st.Size(), "proofs": v.Proofs,
		"generation": window.Generation, "backup_sha256": receipt.BackupSHA256, "source_seq": receipt.SourceSeq,
		"consumers_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(consumers, "\n")))),
		"warmups":          warmups, "measurements": measurements,
		"view": timeReads(t, "View(0)", v.Seq, view), "status": timeReads(t, "ReadCurrent", v.Seq, status),
		"serve": timeReads(t, "serve state", v.Seq, func() (book.State, error) { return app.Live.View(0) }),
	}
	start := time.Now()
	raw, err := json.Marshal(v.State)
	metrics["json_ns"], metrics["json_bytes"] = time.Since(start).Nanoseconds(), len(raw)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	prefix, err := b.View(v.State.Last - 1)
	metrics["history_ns"] = time.Since(start).Nanoseconds()
	if err != nil || prefix.Seq != v.Seq-1 {
		t.Fatalf("historical replay: %v", err)
	}
	metrics["http_ns"] = timeHTTP(t, ctx, app, "/api/state?mode=live", "")
	timeHTTP(t, ctx, app, "/api/factory-events?after=0:0", window.Generation)
	data, err := json.Marshal(metrics)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("BOOK_METRICS %s\n", data)
}

func timeHTTP(t *testing.T, ctx context.Context, app api.Server, route, generation string) int64 {
	t.Helper()
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, route, nil)
	r.Host = app.Host
	r.Header.Set("Authorization", "Bearer "+app.Secret)
	w := httptest.NewRecorder()
	start := time.Now()
	app.ServeHTTP(w, r)
	elapsed := time.Since(start)
	if w.Code != http.StatusOK || !json.Valid(w.Body.Bytes()) || w.Header().Get("X-Book-Generation") != generation {
		t.Fatalf("%s smoke: status=%d", route, w.Code)
	}
	return elapsed.Nanoseconds()
}
