package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"df3/internal/api"
	"df3/internal/book"
	"df3/internal/notify"
	"df3/internal/scorecard"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
	for _, id := range []string{"darkfactory", "beta"} {
		put("seed", book.Project{ID: id, Push: true}, book.Request{ID: "R-" + id, Project: id},
			book.Task{ID: "T-" + id, Project: id, Role: "release", SHA: sha},
			book.Question{ID: "Q-" + id, Project: id, Task: "T-" + id, Status: "open"},
			book.Run{ID: "U-" + id, Task: "T-" + id}, book.Sample{ID: id})
	}
	// A real successful proof needs its worker, check, critic and project even
	// though those historical runs no longer appear in the recent runs list.
	put("proof", book.Run{ID: "W", Task: "T-darkfactory", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", SHA: sha, Verdict: "DONE", Start: 1, End: 2},
		book.Run{ID: "C", Task: "T-darkfactory", Role: "check", Status: "ok", SHA: sha, Verdict: "DONE", Start: 3, End: 4},
		book.Check{ID: "C", Run: "C", SHA: sha, Path: "test.go", Passed: 1},
		book.Run{ID: "L", Task: "T-darkfactory", Role: "critic", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", SHA: sha, Verdict: "APPROVE", Start: 5, End: 6},
		book.Proof{ID: "P-darkfactory", Task: "T-darkfactory", Worker: "W", L1: "C", L2: "L", Files: 1, At: 7, SHA: sha, Hygiene: sha, Base: sha, Main: sha, Merge: sha, Push: sha, CI: sha, Deploy: sha, Smoke: sha},
		book.Proof{ID: "P-beta", Task: "T-beta"})
	put("sample", book.Sample{ID: "s"}, book.Lease{ID: "lease"}, book.Word{ID: "word", Text: `},"Tasks":{"fake":{}}`})
	put("heartbeat", book.Signal{ID: "pulse:darkfactory", At: 11}, book.Signal{ID: "pulse:beta", At: 12})
	put("heartbeat", book.Signal{ID: "pulse:beta", At: 13})
	put("subscription", book.Signal{ID: "probe:one", Ref: "old"}, book.Signal{ID: "probe:two", Ref: "stay"})
	put("subscription", book.Signal{ID: "probe:two", Ref: "new"})
	put("dispatch", book.Queue{ID: "first", At: 20, Slots: 1})
	put("heartbeat", book.Signal{ID: "probe:one", Ref: "mixed"}, book.Task{ID: "T-beta", Project: "beta"}, book.Queue{ID: "mixed", At: 30, Slots: 2})
	put("dispatch", book.Queue{ID: "low", At: 21}, book.Queue{ID: "high", At: 40, Slots: 3})
	put("dispatch", book.Queue{ID: "winner", At: 50, Slots: 4, Free: 2048, Quota: map[string]int{"shared": 80}, Rows: []book.Candidate{{ID: "T-beta"}, {ID: "T-darkfactory"}, {ID: "orphan"}}})
	put("dispatch", book.Queue{ID: "ztie", At: 50, Slots: 5})
	put("dispatch", book.Queue{ID: "backdated", At: 10, Slots: 6})
	return file
}

// Reference the pre-optimization fold: unmarshal every event in sequence,
// including all queues and all signal maps.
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
		for _, id := range slices.Sorted(maps.Keys(s.Queues)) {
			q := s.Queues[id]
			if q.At <= 0 {
				continue
			}
			if q.At > queue.At || (q.At == queue.At && q.ID < queue.ID) {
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
	for _, project := range []string{"", "darkfactory", "missing"} {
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
				var ref map[string]json.RawMessage
				_ = json.Unmarshal(want, &ref)
				for k := range data {
					if !bytes.Equal(data[k], ref[k]) {
						t.Errorf("key %s: got=%s want=%s", k, data[k], ref[k])
					}
				}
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
		for k, id := range map[string]string{"projects": "darkfactory", "tasks": "T-darkfactory", "requests": "R-darkfactory", "open_questions": "Q-darkfactory", "runs": "U-darkfactory", "proofs": "P-darkfactory", "queue": "T-darkfactory"} {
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
	for _, args := range [][]string{{"snapshot", "--project", "darkfactory"}, {"serve", "--project="}, {"status", "--book", file, "--json", "--project="}} {
		if err := run(t.Context(), args); err == nil || !(strings.Contains(err.Error(), "CLI_MODE") || strings.Contains(err.Error(), "STATUS_FLAGS")) {
			t.Fatalf("project guard %v: %v", args, err)
		}
	}
}

func TestTrackingStatusAndScorecardBookAPIParity(t *testing.T) {
	file := filepath.Join(t.TempDir(), "private", "book.db")
	b, err := book.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	now := time.Now().UTC().Add(-time.Hour).UnixMilli()
	const day = int64(86_400_000)
	if err := b.Change(now-36*day, "enroll", func(x *book.Tx) error {
		for _, p := range []string{"alpha", "beta"} {
			x.Put(book.Project{ID: p})
			x.Put(book.Task{ID: p, Project: p, Role: "worker", Status: "running"})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A real Book, including retries of one finish, two tariff versions,
	// every tracking outcome and an active invocation. Only five are closed.
	const startDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const finishDigest = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tracks := []book.TrackRun{
		{Project: "beta", End: now - 35*day, Status: "infra_failed", SummaryCode: "launch_failed"},
		{Project: "alpha", End: now - 10*day, Status: "failed", SummaryCode: "nonzero", Exit: new(2),
			TokensKnown: true, TokensIn: 3, TokensOut: 1, CacheKnown: true, CostKnown: true, CostMicro: 11,
			UsageSource: "tariff", RateVersion: "price-v1", TariffDigest: strings.Repeat("c", 64), ChargeKnown: true, ChargeMicro: 9},
		{Project: "beta", End: now - 2*day, Status: "cancelled", SummaryCode: "abandoned", ChargeKnown: true},
		{Project: "alpha", End: now - 5000, Status: "ok", SummaryCode: "completed", Exit: new(0),
			TokensKnown: true, TokensIn: 3, TokensOut: 1, CacheKnown: true, CostKnown: true, CostMicro: 15,
			UsageSource: "tariff", RateVersion: "price-v2", TariffDigest: strings.Repeat("d", 64), ChargeKnown: true},
		{Project: "beta", End: now - 3000, Status: "unknown", SummaryCode: "turn_unconfirmed"},
		{Project: "alpha", Status: "running"},
	}
	for i, tr := range tracks {
		tr.ID = fmt.Sprintf("%032x", i+1)
		start := tr.End - 1000
		if tr.End == 0 {
			start = now - 1000
		}
		if err := b.Change(start, "start", func(x *book.Tx) error {
			_, _, err := x.StartTrack(book.TrackRun{ID: tr.ID, Project: tr.Project, Start: start, Kind: "research",
				Provider: "pi", Family: "google", Model: "gemini-helium"}, startDigest)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if tr.End == 0 {
			continue
		}
		tr.DurationMS = 1000
		if tr.Status == "ok" {
			bad := tr
			bad.CachedTokens = bad.TokensIn + 1
			if err := b.Change(tr.End, "invalid", func(x *book.Tx) error {
				_, _, err := x.FinishTrack(bad, finishDigest)
				return err
			}); !errors.Is(err, book.ErrTrackInvalid) {
				t.Fatalf("malformed receipt reached Book: %v", err)
			}
		}
		if err := b.Change(tr.End, "finish", func(x *book.Tx) error {
			_, _, err := x.FinishTrack(tr, finishDigest)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if tr.Status == "ok" {
			if err := b.Change(tr.End+1, "retry", func(x *book.Tx) error {
				_, duplicate, err := x.FinishTrack(tr, finishDigest)
				if err != nil || !duplicate {
					t.Fatalf("identical retry: duplicate=%t err=%v", duplicate, err)
				}
				tr.CostMicro++
				_, _, err = x.FinishTrack(tr, finishDigest)
				if !errors.Is(err, book.ErrTrackConflict) {
					t.Fatalf("spoofed retry not rejected: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := b.Change(now, "code", func(x *book.Tx) error {
		x.Put(book.Run{ID: "legacy", Task: "alpha", Role: "worker", End: now, TokensIn: 123, CostMicro: 456})
		x.Put(book.Run{ID: "measured", Task: "alpha", Role: "worker", End: now, TokensKnown: true, TokensIn: 10, TokensOut: 2,
			CacheKnown: true, CachedTokens: 4, CostKnown: true, CostMicro: 12, UsageSource: "provider", ChargeKnown: true})
		x.Put(book.Run{ID: "partial", Task: "beta", Role: "worker", End: now, TokensKnown: true, TokensIn: 4, ChargeKnown: true, ChargeMicro: 7})
		x.Put(book.Run{ID: "cost-only", Task: "alpha", Role: "worker", End: now - 2*day, CostKnown: true, CostMicro: 5})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	state, err := b.View(0)
	if err != nil || len(state.TrackRuns) != 6 || len(state.Runs) != 4 {
		t.Fatalf("unexpected snapshot: %v", err)
	}
	for _, project := range []string{"", "alpha", "beta", "missing"} {
		args := []string{"status", "--book", file, "--json"}
		if project != "" {
			args = append(args, "--project", project)
		}
		var out bytes.Buffer
		if err := runWithOut(t.Context(), args, &out); err != nil {
			t.Fatal(err)
		}
		var status struct {
			Counts map[string]int `json:"track_counts"`
			Runs   []map[string]any
			Proofs []any
		}
		if err := json.Unmarshal(out.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		want := map[string]int{"total": 0, "running": 0, "ok": 0, "failed": 0, "cancelled": 0, "infra_failed": 0, "unknown": 0}
		for _, tr := range state.TrackRuns {
			if project == "" || tr.Project == project {
				want["total"]++
				want[tr.Status]++
			}
			if strings.Contains(out.String(), tr.ID) || strings.Contains(out.String(), finishDigest) {
				t.Fatal("status exposed private tracking detail")
			}
		}
		if !maps.Equal(status.Counts, want) || len(status.Proofs) != 0 || len(status.Runs) != map[string]int{"": 3, "alpha": 2, "beta": 1}[project] {
			t.Fatalf("project %q status: %+v", project, status)
		}
		for _, r := range status.Runs {
			id := r["id"].(string)
			if _, ok := state.Runs[id]; !ok {
				t.Fatalf("non-code run in status: %s", id)
			}
			if id == "legacy" {
				for _, k := range []string{"tokens_in", "tokens_out", "cached_tokens", "cost_micro", "charge_micro"} {
					if value, ok := r[k]; !ok || value != nil {
						t.Fatalf("legacy value %s not explicitly null: %+v", k, r)
					}
				}
			}
			if id == "measured" && (r["charge_known"] != true || r["charge_micro"] != 0. || r["cost_micro"] != 12. || r["cached_tokens"] != 4.) ||
				id == "partial" && (r["tokens_known"] != true || r["cache_known"] != false || r["cost_known"] != false || r["cost_micro"] != nil || r["charge_micro"] != 7.) {
				t.Fatalf("wrong presence bits: %+v", r)
			}
		}
	}

	app := api.Server{Host: "127.0.0.1:7315", Live: b, Secret: rand.Text() + rand.Text()}
	get := func(path string, dest any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = app.Host
		req.Header.Set("Authorization", "Bearer "+app.Secret)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), dest) != nil {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	var snapshot api.Snapshot
	get("/api/state?mode=live&at="+time.UnixMilli(now).UTC().Format(time.RFC3339Nano), &snapshot)
	if len(snapshot.TrackRuns) != len(state.TrackRuns) || snapshot.State.TrackRuns != nil {
		t.Fatal("wrong owner tracking projection")
	}
	for id, tr := range state.TrackRuns {
		row := snapshot.TrackRuns[id]
		if row.Project != tr.Project || row.Status != tr.Status || !reflect.DeepEqual(row.Exit, tr.Exit) ||
			row.TokensKnown != tr.TokensKnown || row.CacheKnown != tr.CacheKnown || row.CostKnown != tr.CostKnown || row.ChargeKnown != tr.ChargeKnown ||
			(row.CostMicro != nil) != tr.CostKnown || (row.ChargeMicro != nil) != tr.ChargeKnown ||
			tr.CostKnown && *row.CostMicro != int64(tr.CostMicro) || tr.ChargeKnown && *row.ChargeMicro != int64(tr.ChargeMicro) {
			t.Fatalf("state disagrees with Book: %+v", row)
		}
	}
	for _, tc := range []struct {
		window                             string
		code, track, tokens, cost, charges int
		in, micro, charged                 int64
	}{
		{"24h", 3, 2, 3, 2, 3, 17, 27, 7},
		{"7d", 4, 3, 3, 3, 4, 17, 32, 7},
		{"30d", 4, 4, 4, 4, 5, 20, 43, 16},
		{"all", 4, 5, 4, 4, 5, 20, 43, 16},
	} {
		var out bytes.Buffer
		if err := runWithOut(t.Context(), []string{"scorecard", "--book", file, "--window", tc.window, "--json"}, &out); err != nil {
			t.Fatal(err)
		}
		var cli scorecard.Report
		if err := json.Unmarshal(out.Bytes(), &cli); err != nil {
			t.Fatal(err)
		}
		cut := time.UnixMilli(cli.AtMs).UTC().Format(time.RFC3339Nano)
		path := "/api/scorecard?mode=live&window=" + tc.window + "&at=" + cut
		var httpReport scorecard.Report
		get(path, &httpReport)
		if !reflect.DeepEqual(cli, httpReport) {
			t.Fatalf("%s: API and CLI differ at %s: %+v", tc.window, cut, httpReport)
		}
		var alpha, beta scorecard.Report
		get(path+"&project=alpha", &alpha)
		get(path+"&project=beta", &beta)
		a, b := alpha.FinOps.Combined, beta.FinOps.Combined
		if a.TotalRuns+b.TotalRuns != tc.code+tc.track || a.KnownCostRuns != tc.cost || a.CostMicro == nil || *a.CostMicro != tc.micro ||
			b.CostMicro != nil || b.KnownCacheRuns != 0 || b.KnownTokenRuns != 1 || b.ChargeMicro == nil || *b.ChargeMicro != 7 ||
			a.ChargeMicro == nil || *a.ChargeMicro != tc.charged-7 || a.UnresolvedRuns != 0 || b.UnresolvedRuns != 1 {
			t.Fatalf("%s: project split disagrees with Book: %+v %+v", tc.window, a, b)
		}
		f := cli.FinOps
		u := f.Combined
		if cli.Summary.TotalRuns != tc.code || f.Track.TotalRuns != tc.track || u.TotalRuns != tc.code+tc.track ||
			u.KnownTokenRuns != tc.tokens || u.KnownCacheRuns != tc.tokens-1 || u.KnownCostRuns != tc.cost || u.KnownChargeRuns != tc.charges ||
			u.TokensIn == nil || *u.TokensIn != tc.in || u.CachedTokens == nil || *u.CachedTokens != 4 || u.CostMicro == nil || *u.CostMicro != tc.micro ||
			u.ChargeMicro == nil || *u.ChargeMicro != tc.charged || f.Track.UnresolvedRuns != 1 {
			t.Fatalf("%s: wrong Book coverage: %+v", tc.window, f)
		}
	}
}

func TestStatusRecentWindowUsesOneInclusiveCut(t *testing.T) {
	cut := time.Now().Add(2 * 24 * time.Hour).UnixMilli()
	from := cut - (24 * time.Hour).Milliseconds()
	s := book.State{Last: cut, Runs: map[string]book.Run{
		"a": {ID: "a", End: from - 1}, "b": {ID: "b", End: from}, "c": {ID: "c", End: cut},
		"d": {ID: "d", End: cut + 1}, "e": {ID: "e"},
	}}
	var out bytes.Buffer
	if err := writeStatus(&out, s, "", book.Queue{}, ""); err != nil {
		t.Fatal(err)
	}
	var got struct{ Runs []struct{ ID string } }
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got.Runs) != 3 || got.Runs[0].ID != "b" || got.Runs[1].ID != "c" || got.Runs[2].ID != "e" {
		t.Fatalf("inclusive 24h plus active: %+v %v", got, err)
	}
}

func TestLatestQueueDeterministicTieBreak(t *testing.T) {
	base := map[string]book.Queue{
		"a": {ID: "a", At: 50, Slots: 4},
		"z": {ID: "z", At: 50, Slots: 5},
		"c": {ID: "c", At: 40, Slots: 9},
	}
	for i := 0; i < 50; i++ {
		if q := latestQueue(book.State{Queues: base}); q.ID != "a" || q.Slots != 4 {
			t.Fatalf("latestQueue = %+v, want lexicographically smallest a at At=50", q)
		}
	}
	for _, name := range []string{"a-then-z", "z-then-a"} {
		t.Run(name, func(t *testing.T) {
			queues := map[string]book.Queue{}
			if name == "a-then-z" {
				for _, id := range []string{"a", "z"} {
					queues[id] = base[id]
				}
			} else {
				for _, id := range []string{"z", "a"} {
					queues[id] = base[id]
				}
			}
			if q := latestQueue(book.State{Queues: queues}); q.ID != "a" || q.Slots != 4 {
				t.Fatalf("latestQueue = %+v, want lexicographically smallest a at At=50", q)
			}
		})
	}
	increasing := book.State{Queues: map[string]book.Queue{
		"a": {ID: "a", At: 50, Slots: 4},
		"z": {ID: "z", At: 60, Slots: 5},
	}}
	if q := latestQueue(increasing); q.ID != "z" || q.Slots != 5 {
		t.Fatalf("latestQueue = %+v, want higher At z regardless of ID order", q)
	}
	zero := book.State{Queues: map[string]book.Queue{"z": {ID: "z", At: 0, Slots: 7}}}
	if q := latestQueue(zero); q.ID != "" || q.Slots != 0 {
		t.Fatalf("zero-time queue should stay ignored: %+v", q)
	}
	if q := latestQueue(book.State{}); q.ID != "" || q.At != 0 {
		t.Fatalf("empty queues = %+v", q)
	}
}

func TestStatusQueueTieParityWithReference(t *testing.T) {
	write := func(t *testing.T, transactions ...[]book.Queue) string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "private", "book.db")
		b, err := book.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, queues := range transactions {
			if err := b.Change(1, "dispatch", func(x *book.Tx) error {
				for _, q := range queues {
					x.Put(q)
				}
				return nil
			}); err != nil {
				b.Close()
				t.Fatal(err)
			}
		}
		b.Close()
		return file
	}
	for _, tc := range []struct {
		name string
		tx   [][]book.Queue
		want int
	}{
		{"separate-tx-a-then-z-tie", [][]book.Queue{{{ID: "a", At: 50, Slots: 4}}, {{ID: "z", At: 50, Slots: 5}}}, 4},
		{"separate-tx-z-then-a-tie", [][]book.Queue{{{ID: "z", At: 50, Slots: 5}}, {{ID: "a", At: 50, Slots: 4}}}, 4},
		{"separate-tx-increasing-at-z-wins", [][]book.Queue{{{ID: "a", At: 50, Slots: 4}}, {{ID: "z", At: 60, Slots: 5}}}, 5},
		{"separate-tx-increasing-at-a-wins", [][]book.Queue{{{ID: "z", At: 50, Slots: 5}}, {{ID: "a", At: 60, Slots: 4}}}, 4},
		{"single-tx-z-then-a", [][]book.Queue{{{ID: "z", At: 50, Slots: 5}, {ID: "a", At: 50, Slots: 4}}}, 4},
		{"single-tx-a-then-z", [][]book.Queue{{{ID: "a", At: 50, Slots: 4}, {ID: "z", At: 50, Slots: 5}}}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := write(t, tc.tx...)
			var out bytes.Buffer
			if err := projectStatus(t.Context(), file, "", &out); err != nil {
				t.Fatal(err)
			}
			want := referenceStatus(t, file)
			if !bytes.Equal(out.Bytes(), want) {
				t.Fatalf("tie projection differs from reference: got=%s want=%s", out.String(), want)
			}
			var data struct {
				Slots int
			}
			if err := json.Unmarshal(out.Bytes(), &data); err != nil || data.Slots != tc.want {
				t.Fatalf("unexpected tie winner slots: %s (%v)", out.String(), err)
			}
		})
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

func TestStatusRejectsMalformedEventRows(t *testing.T) {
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

func openStatusBook(t *testing.T) (*book.Book, string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "private", "book.db")
	b, err := book.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Dir(file), 0700)
		b.Close()
	})
	return b, file
}

func seedStatusBook(t *testing.T, b *book.Book, file string) {
	t.Helper()
	if err := b.Change(1, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "demo", Push: true})
		x.Put(book.Task{ID: "T-demo", Project: "demo", Role: "release"})
		x.Put(book.Queue{ID: "q", At: 50, Slots: 4, Rows: []book.Candidate{{ID: "T-demo"}}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(file + "-wal"); err != nil {
		t.Fatalf("expected materialized WAL sidecar: %v", err)
	}
}

type statusFileSnap struct {
	mode os.FileMode
	size int64
	mod  time.Time
	hash string
}

func snapshotStatusDir(t *testing.T, dir string) map[string]statusFileSnap {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]statusFileSnap, len(entries))
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out[entry.Name()] = statusFileSnap{fi.Mode(), fi.Size(), fi.ModTime(), fmt.Sprintf("%x", sha256.Sum256(raw))}
	}
	return out
}

func equalStatusSnapshots(a, b map[string]statusFileSnap) bool {
	if len(a) != len(b) {
		return false
	}
	for name, snap := range a {
		if other, ok := b[name]; !ok || snap != other {
			return false
		}
	}
	return true
}

func TestStatusReadOnlyPrivateDirParityAndNoFiles(t *testing.T) {
	b, file := openStatusBook(t)
	seedStatusBook(t, b, file)
	dir := filepath.Dir(file)
	var want, wantFiltered bytes.Buffer
	if err := projectStatus(t.Context(), file, "", &want); err != nil {
		t.Fatal(err)
	}
	if err := projectStatus(t.Context(), file, "demo", &wantFiltered); err != nil {
		t.Fatal(err)
	}
	before := snapshotStatusDir(t, dir)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	for i := 0; i < 2; i++ {
		var got, gotFiltered bytes.Buffer
		if err := projectStatus(t.Context(), file, "", &got); err != nil {
			t.Fatalf("status on 0500 private dir: %v", err)
		}
		if !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatalf("0500 output differs from 0700:\ngot  %s\nwant %s", got.String(), want.String())
		}
		if err := projectStatus(t.Context(), file, "demo", &gotFiltered); err != nil {
			t.Fatalf("filtered status on 0500 private dir: %v", err)
		}
		if !bytes.Equal(gotFiltered.Bytes(), wantFiltered.Bytes()) {
			t.Fatalf("0500 filtered output differs from 0700:\ngot  %s\nwant %s", gotFiltered.String(), wantFiltered.String())
		}
	}
	after := snapshotStatusDir(t, dir)
	if !equalStatusSnapshots(before, after) {
		t.Fatalf("status created or modified files: before=%v after=%v", before, after)
	}
}

func TestStatusReadOnlyPrivateDirCorruptProjectionFailsClosed(t *testing.T) {
	b, file := openStatusBook(t)
	seedStatusBook(t, b, file)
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
	dir := filepath.Dir(file)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	var out bytes.Buffer
	if err := projectStatus(t.Context(), file, "", &out); err == nil || !strings.Contains(err.Error(), "STATUS_CHAIN") || out.Len() != 0 {
		t.Fatalf("corrupt projection on 0500 dir not rejected: err=%v out=%q", err, out.String())
	}
}

func TestStatusReadOnlyPrivateDirMaintenanceJournalFailsClosed(t *testing.T) {
	b, file := openStatusBook(t)
	seedStatusBook(t, b, file)
	dir := filepath.Dir(file)
	if err := os.WriteFile(file+".migration", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	var out bytes.Buffer
	if err := projectStatus(t.Context(), file, "", &out); err == nil || out.Len() != 0 || !strings.Contains(err.Error(), "STATUS_READ") {
		t.Fatalf("active migration journal not rejected: err=%v out=%q", err, out.String())
	}
}

func TestStatusRejectsNonPrivateDirectories(t *testing.T) {
	for _, mode := range []os.FileMode{0755, 0555} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			b, file := openStatusBook(t)
			seedStatusBook(t, b, file)
			// Corrupt the chain too: only an early directory rejection avoids STATUS_CHAIN.
			db, err := sql.Open("sqlite", file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET sha256='bad' WHERE seq=1`); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()
			dir := filepath.Dir(file)
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(dir, 0700)
			var out bytes.Buffer
			if err := projectStatus(t.Context(), file, "", &out); err == nil || !strings.Contains(err.Error(), "STATUS_BOOK") || strings.Contains(err.Error(), "STATUS_CHAIN") || out.Len() != 0 {
				t.Fatalf("non-private directory accepted or scanned: err=%v out=%q", err, out.String())
			}
		})
	}
}

func TestStatusCanceledContextIsReadError(t *testing.T) {
	file := statusFixture(t)
	for _, tc := range []struct {
		name    string
		timeout bool
	}{
		{"canceled", false},
		{"deadline", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var cancel context.CancelFunc
			if tc.timeout {
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
			} else {
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			defer cancel()
			var out bytes.Buffer
			err := projectStatus(ctx, file, "", &out)
			if err == nil || out.Len() != 0 || strings.Contains(err.Error(), "STATUS_CHAIN") || !strings.Contains(err.Error(), "STATUS_READ") {
				t.Fatalf("expected read/cancellation error without STATUS_CHAIN: err=%v out=%q", err, out.String())
			}
		})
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
