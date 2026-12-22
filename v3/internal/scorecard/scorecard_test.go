package scorecard

import (
	"bytes"
	"context"
	"database/sql"
	"df3/internal/book"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func assertFloatPtr(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got nil, want %v", name, want)
	}
	if math.Abs(*got-want) > 1e-9 {
		t.Fatalf("%s: got %.12f, want %.12f", name, *got, want)
	}
}

func assertFloatNil(t *testing.T, name string, got *float64) {
	t.Helper()
	if got != nil {
		t.Fatalf("%s: got %v, want nil", name, *got)
	}
}

func assertInt64Ptr(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got nil, want %d", name, want)
	}
	if *got != want {
		t.Fatalf("%s: got %d, want %d", name, *got, want)
	}
}

func assertInt64Nil(t *testing.T, name string, got *int64) {
	t.Helper()
	if got != nil {
		t.Fatalf("%s: got %d, want nil", name, *got)
	}
}

func keysOf(t *testing.T, raw map[string]any) []string {
	t.Helper()
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func TestParseWindowAndStart(t *testing.T) {
	atMs := int64(1_790_000_000_000)
	cases := []struct {
		raw      string
		wantWin  Window
		wantFrom int64
	}{
		{"24h", Window24h, atMs - 86_400_000},
		{"7d", Window7d, atMs - 604_800_000},
		{"30d", Window30d, atMs - 2_592_000_000},
		{"all", WindowAll, 0},
	}
	for _, tc := range cases {
		w, err := ParseWindow(tc.raw)
		if err != nil {
			t.Fatalf("ParseWindow(%q) unexpected error: %v", tc.raw, err)
		}
		if w != tc.wantWin {
			t.Fatalf("ParseWindow(%q) = %q, want %q", tc.raw, w, tc.wantWin)
		}
		from, err := WindowStart(w, atMs)
		if err != nil {
			t.Fatalf("WindowStart(%q) unexpected error: %v", w, err)
		}
		if from != tc.wantFrom {
			t.Fatalf("WindowStart(%q) = %d, want %d", w, from, tc.wantFrom)
		}
	}

	for _, bad := range []string{"", "1h", "14d", "7D", "ALL", "24H", "30d ", " 7d", "invalid"} {
		if _, err := ParseWindow(bad); !errors.Is(err, ErrInvalidWindow) {
			t.Fatalf("ParseWindow(%q) err = %v, want ErrInvalidWindow", bad, err)
		}
		if _, err := Compute(book.State{}, Window(bad), atMs); !errors.Is(err, ErrInvalidWindow) {
			t.Fatalf("Compute(window=%q) err = %v, want ErrInvalidWindow", bad, err)
		}
	}
}

func TestExactJSONSchemaEmptyAndPopulated(t *testing.T) {
	atMs := int64(1_790_000_000_000)

	// 1. Empty window: models must be [] (never null), rates and telemetry strictly null.
	emptyRep, err := Compute(book.State{}, Window7d, atMs)
	if err != nil {
		t.Fatal(err)
	}
	rawEmpty, err := json.Marshal(emptyRep)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(rawEmpty, &top); err != nil {
		t.Fatal(err)
	}
	wantTopKeys := []string{"at_ms", "finops", "from_ms", "models", "summary", "summary_24h", "summary_7d", "window"}
	if got := keysOf(t, top); !reflect.DeepEqual(got, wantTopKeys) {
		t.Fatalf("top keys = %v, want %v", got, wantTopKeys)
	}
	modelsAny, ok := top["models"].([]any)
	if !ok || len(modelsAny) != 0 {
		t.Fatalf("empty models must serialize as [], got %#v (%s)", top["models"], string(rawEmpty))
	}

	fin := top["finops"].(map[string]any)
	if !slices.Equal(keysOf(t, fin), []string{"code", "combined", "series", "track"}) || !reflect.DeepEqual(fin["series"], []any{}) {
		t.Fatalf("empty finops schema: %#v", fin)
	}
	amounts := []string{"tokens_in", "tokens_out", "cached_tokens", "cost_micro", "charge_micro"}
	usageKeys := []string{"cached_tokens", "charge_micro", "cost_micro", "known_cache_runs", "known_charge_runs", "known_cost_runs", "known_token_runs", "tokens_in", "tokens_out", "total_runs"}
	withUsage := func(keys ...string) []string {
		all := slices.Concat(usageKeys, keys)
		slices.Sort(all)
		return all
	}
	for _, name := range []string{"code", "track", "combined"} {
		bucket := fin[name].(map[string]any)
		if !slices.Equal(keysOf(t, bucket), withUsage("groups", "unresolved_runs")) || !reflect.DeepEqual(bucket["groups"], []any{}) {
			t.Fatalf("empty %s schema: %#v", name, bucket)
		}
		for _, k := range amounts {
			if bucket[k] != nil {
				t.Errorf("%s.%s must be null", name, k)
			}
		}
	}
	wantSummaryKeys := withUsage(
		"accepted_in_book",
		"attributed_terminal",
		"done_first_pass",
		"failed_without_rework",
		"failed_without_rework_rate",
		"first_pass_rate",
		"intermediate_workers_done",
		"published",
		"rework_rate",
		"reworked",
		"stopped",
		"stopped_rate",
		"unattributed",
	)
	for _, field := range []string{"summary", "summary_24h", "summary_7d"} {
		obj := top[field].(map[string]any)
		if got := keysOf(t, obj); !reflect.DeepEqual(got, wantSummaryKeys) {
			t.Fatalf("%s keys = %v, want %v", field, got, wantSummaryKeys)
		}
		for _, nullable := range slices.Concat(amounts, []string{"first_pass_rate", "rework_rate", "failed_without_rework_rate", "stopped_rate"}) {
			if obj[nullable] != nil {
				t.Fatalf("%s.%s = %#v, want null", field, nullable, obj[nullable])
			}
		}
	}

	// 2. Populated model row and the exact additive measurement schema.
	st := book.State{
		Runs: map[string]book.Run{
			"r1": {
				ID: "r1", Task: "T1", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
				Status: "ok", Verdict: "DONE", Start: atMs - 2000, End: atMs - 1000,
			},
		},
	}
	rep, err := Compute(st, Window7d, atMs)
	if err != nil {
		t.Fatal(err)
	}
	rawPop, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var topPop map[string]any
	if err := json.Unmarshal(rawPop, &topPop); err != nil {
		t.Fatal(err)
	}
	row := topPop["models"].([]any)[0].(map[string]any)
	wantRowKeys := []string{"arbiter", "critic", "family", "model", "provider", "spec_critic", "worker"}
	if got := keysOf(t, row); !reflect.DeepEqual(got, wantRowKeys) {
		t.Fatalf("ModelRow keys = %v, want %v", got, wantRowKeys)
	}

	popFin := topPop["finops"].(map[string]any)
	point := popFin["series"].([]any)[0].(map[string]any)
	group := popFin["code"].(map[string]any)["groups"].([]any)[0].(map[string]any)
	if !slices.Equal(keysOf(t, point), withUsage("at_ms")) || !slices.Equal(keysOf(t, group), withUsage("project", "provider", "family", "model", "unresolved_runs")) {
		t.Fatalf("unexpected series/group schema: %#v %#v", point, group)
	}
	wantWorkerKeys := withUsage("attributed_terminal", "done_first_pass", "failed_without_rework", "failed_without_rework_rate",
		"first_pass_rate", "rework_rate", "reworked", "stopped", "stopped_rate")
	if got := keysOf(t, row["worker"].(map[string]any)); !reflect.DeepEqual(got, wantWorkerKeys) {
		t.Fatalf("WorkerBucket keys = %v, want %v", got, wantWorkerKeys)
	}

	wantReviewKeys := withUsage("approve_count", "approve_rate", "deadlock_count", "deadlock_rate", "error_rate",
		"error_runs", "ok_runs", "request_changes_count", "request_changes_rate")
	for _, bucket := range []string{"critic", "spec_critic", "arbiter"} {
		if got := keysOf(t, row[bucket].(map[string]any)); !reflect.DeepEqual(got, wantReviewKeys) {
			t.Fatalf("%s ReviewBucket keys = %v, want %v", bucket, got, wantReviewKeys)
		}
	}
}

func TestUnifiedFinOpsAndScopedCodeQuality(t *testing.T) {
	at := time.Date(2026, 5, 22, 21, 30, 0, 0, time.UTC).UnixMilli()
	s := book.State{
		Projects: map[string]book.Project{"alpha": {ID: "alpha"}, "beta": {ID: "beta"}, "empty": {ID: "empty"}},
		Tasks: map[string]book.Task{
			"a": {ID: "a", Project: "alpha", Role: "worker", Status: "done", Rework: 1},
			"b": {ID: "b", Project: "beta", Role: "worker", Status: "done"},
		},
		Changes: []book.Transition{{ID: "a", Status: "done", At: at}, {ID: "b", Status: "done", At: at}},
		Runs: map[string]book.Run{
			"a1": {ID: "a1", Task: "a", Provider: "pi", Family: "google", Model: "gemini-helium", Role: "worker", Status: "ok", Verdict: "DONE", End: at - 2,
				TokensKnown: true, TokensIn: 25, TokensOut: 4, CacheKnown: true, CachedTokens: 10, ChargeKnown: true},
			"a2": {ID: "a2", Task: "a", Provider: "pi", Family: "google", Model: "gemini-helium", Role: "critic", Status: "timeout", End: at,
				UsageSource: "provider", CostKnown: true, CostMicro: 1, ChargeKnown: true, ChargeMicro: 1},
			"legacy":    {ID: "legacy", Task: "a", Role: "check", End: at, TokensIn: 1234, CostMicro: 998},
			"b1":        {ID: "b1", Task: "b", Provider: "other", Model: "other", Role: "worker", Status: "ok", Verdict: "DONE", End: at, CostKnown: true, CostMicro: 200},
			"unbound":   {ID: "unbound", Role: "teamlead", End: at, TokensKnown: true, TokensIn: 500},
			"panel1":    {ID: "panel1", Role: "spec_review", End: at - duration24h - 1, CostKnown: true, CostMicro: 3},
			"panel2":    {ID: "panel2", Role: "spec_review", End: at - duration24h - 1, CostKnown: true, CostMicro: 4},
			"ambiguous": {ID: "ambiguous", Role: "spec_review", End: at, CostKnown: true, CostMicro: 5},
		},
		SpecReviews: map[string]book.SpecReview{
			"sr":  {Project: "alpha", RunID: "panel1", Members: []book.SpecReviewMember{{RunID: "panel1"}, {RunID: "panel2"}}},
			"sr2": {Project: "alpha", RunID: "ambiguous"}, "sr3": {Project: "beta", RunID: "ambiguous"},
		},
	}
	before, err := ComputeProject(s, Window24h, at, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	s.TrackRuns = map[string]book.TrackRun{
		"research": {Project: "alpha", Kind: "research", Provider: "pi", Family: "google", Model: "gemini-helium", Status: "failed", End: at - 1,
			TokensKnown: true, TokensIn: 0, TokensOut: 0, CostKnown: true, CostMicro: 9, UsageSource: "provider"},
		"unknown": {Project: "alpha", Kind: "research", Provider: "pi", Family: "google", Model: "gemini-helium", Status: "unknown", End: at,
			ChargeKnown: true, ChargeMicro: 0},
		"bench": {Project: "alpha", Kind: "benchmark", Provider: "pi", Family: "google", Model: "gemini-helium", Status: "cancelled", End: at},
		"other": {Project: "beta", Kind: "colab", Status: "ok", End: at, TokensKnown: true, TokensIn: 500},
		"open":  {Project: "alpha", Kind: "research", Status: "running", Start: at - 1},
	}
	r, err := ComputeProject(s, Window24h, at, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if r.Project != "alpha" || !reflect.DeepEqual(r.Models, before.Models) || !reflect.DeepEqual(r.Summary, before.Summary) ||
		!reflect.DeepEqual(r.Summary24h, before.Summary24h) || !reflect.DeepEqual(r.Summary7d, before.Summary7d) ||
		r.Summary.AttributedTerminal != 1 || r.Summary.Reworked != 1 || r.Summary.DoneFirstPass != 0 || r.Summary7d.TotalRuns != 5 {
		t.Fatalf("tracking affected code denominators or project scope: %+v", r)
	}
	assertFloatPtr(t, "rework rate", r.Summary.ReworkRate, 1)
	assertInt64Ptr(t, "panel + current cost", r.Summary7d.CostMicro, 8)
	if len(r.Models) != 1 || r.Models[0].Worker.KnownCacheRuns != 1 || r.Models[0].Critic.KnownChargeRuns != 1 || r.Models[0].Critic.KnownTokenRuns != 0 {
		t.Fatalf("role measurements: %+v", r.Models)
	}
	assertInt64Ptr(t, "worker charge", r.Models[0].Worker.ChargeMicro, 0)
	assertInt64Ptr(t, "critic charge", r.Models[0].Critic.ChargeMicro, 1)
	assertInt64Nil(t, "critic cache", r.Models[0].Critic.CachedTokens)
	f := r.FinOps
	want := Telemetry{TotalRuns: 6, KnownTokenRuns: 2, KnownCacheRuns: 1, KnownCostRuns: 2, KnownChargeRuns: 3,
		TokensIn: new(int64(25)), TokensOut: new(int64(4)), CachedTokens: new(int64(10)), CostMicro: new(int64(10)), ChargeMicro: new(int64(1))}
	if !reflect.DeepEqual(f.Code.Telemetry, r.Summary.Telemetry) || f.Code.TotalRuns != 3 || f.Track.TotalRuns != 3 ||
		!reflect.DeepEqual(f.Combined.Telemetry, want) || len(f.Series) != 1 || !reflect.DeepEqual(f.Series[0].Telemetry, want) {
		t.Fatalf("independent partial sums: %+v", f)
	}
	if len(f.Track.Groups) != 2 || f.Track.Groups[0].Kind != "benchmark" || f.Track.Groups[1].Kind != "research" ||
		f.Track.Groups[1].Project != "alpha" || f.Track.Groups[1].TotalRuns != 2 || f.Track.Groups[1].UnresolvedRuns != 1 ||
		f.Track.UnresolvedRuns != 1 || f.Combined.UnresolvedRuns != 1 || len(f.Combined.Groups) != 2 || f.Combined.Groups[1].TotalRuns != 5 {
		t.Fatalf("project, kind, model or unresolved group: %+v", f)
	}
	assertInt64Nil(t, "track cache", f.Track.CachedTokens)
	assertInt64Ptr(t, "track measured zero", f.Track.TokensIn, 0)
	assertInt64Ptr(t, "track measured zero charge", f.Track.ChargeMicro, 0)
	var text bytes.Buffer
	if err := FormatText(&text, r); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"Project: alpha", "FinOps track: total_runs=3", "FinOps combined: total_runs=6", "cached_tokens=10 (partial 1/6)",
		"cost=$0.000010 (partial 2/6)", "charge=$0.000001 (partial 3/6)", "unresolved_runs=1",
		"Track project=alpha kind=research provider=pi family=google model=gemini-helium: total_runs=2"} {
		if !strings.Contains(text.String(), label) {
			t.Errorf("missing %q in %s", label, text.String())
		}
	}
	all, err := Compute(s, WindowAll, at)
	if err != nil || all.Summary.TotalRuns != 8 || all.FinOps.Combined.TotalRuns != 12 || all.Summary.AttributedTerminal != 2 {
		t.Fatalf("portfolio: %+v %v", all, err)
	}
	empty, err := ComputeProject(s, WindowAll, at, "empty")
	if err != nil || empty.FinOps.Combined.TotalRuns != 0 || len(empty.Models) != 0 || empty.Summary7d.TotalRuns != 0 {
		t.Fatalf("empty enrolled project: %+v %v", empty, err)
	}
	if _, err := ComputeProject(s, Window7d, at, "ALPHA"); !errors.Is(err, ErrInvalidProject) {
		t.Fatalf("unenrolled filter: %v", err)
	}
}

func TestFinOpsUTCSeriesClosedBoundaries(t *testing.T) {
	// Cross midnight, a leap day and a month boundary. Both sources end
	// together at the inclusive upper cut, irrespective of their start time.
	at := time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC)
	end := at.UnixMilli()
	for _, tc := range []struct {
		window          Window
		first, previous time.Time
	}{
		{Window24h, at.Add(-24 * time.Hour), at.Add(-time.Hour)},
		{Window7d, at.AddDate(0, 0, -7), at.AddDate(0, 0, -1)},
		{Window30d, at.AddDate(0, 0, -30), at.AddDate(0, 0, -1)},
		{WindowAll, time.UnixMilli(0).UTC(), at.AddDate(0, -1, 0)},
	} {
		t.Run(string(tc.window), func(t *testing.T) {
			lower := tc.first.UnixMilli()
			s := book.State{
				Runs: map[string]book.Run{
					"low": {End: max(1, lower)}, "before": {End: lower - 1}, "future": {End: end + 1}, "open": {},
					"high": {End: end, TokensKnown: true, TokensIn: 5, CacheKnown: true},
				},
				TrackRuns: map[string]book.TrackRun{
					"low": {Status: "unknown", End: max(1, lower)}, "before": {Status: "failed", End: lower - 1},
					"future": {Status: "cancelled", End: end + 1}, "open": {Status: "running", Start: end - 1},
					"middle": {Status: "infra_failed", End: end - 1, ChargeKnown: true, ChargeMicro: 2},
					"high":   {Status: "ok", End: end, TokensKnown: true, TokensIn: 7, CostKnown: true, UsageSource: "provider"},
				},
			}
			r, err := Compute(s, tc.window, end)
			if err != nil {
				t.Fatal(err)
			}
			want := []SeriesPoint{
				{lower, Telemetry{TotalRuns: 2}},
				{tc.previous.UnixMilli(), Telemetry{TotalRuns: 1, KnownChargeRuns: 1, ChargeMicro: new(int64(2))}},
				{end, Telemetry{TotalRuns: 2, KnownTokenRuns: 2, KnownCacheRuns: 1, KnownCostRuns: 1, TokensIn: new(int64(12)),
					TokensOut: new(int64(0)), CachedTokens: new(int64(0)), CostMicro: new(int64(0))}},
			}
			if r.FromMs != lower || r.Summary.TotalRuns != 2 || r.FinOps.Track.TotalRuns != 3 || !reflect.DeepEqual(r.FinOps.Series, want) {
				t.Fatalf("wrong UTC intervals or incomplete run admitted: %+v", r.FinOps)
			}
		})
	}
}

func TestMalformedMeasurementsAndOverflow(t *testing.T) {
	u := RunUsage(book.Run{TokensKnown: true, TokensIn: 2, CacheKnown: true, CachedTokens: 3, CostKnown: true, CostMicro: -1, ChargeKnown: true})
	if u.KnownTokenRuns != 1 || u.CachedTokens != nil || u.KnownCacheRuns != 0 || u.CostMicro != nil || u.KnownChargeRuns != 1 {
		t.Fatalf("malformed amount contaminated independent dimensions: %+v", u)
	}
	if math.MaxInt == math.MaxInt64 {
		s := book.State{Runs: map[string]book.Run{"r": {End: 1, TokensKnown: true, TokensIn: math.MaxInt}},
			TrackRuns: map[string]book.TrackRun{"t": {End: 2, Status: "ok", TokensKnown: true, TokensIn: 1}}}
		if _, err := Compute(s, WindowAll, 2); !errors.Is(err, errOverflow) {
			t.Fatalf("combined overflow should fail instead of wrapping: %v", err)
		}
		s.Runs["extra"] = book.Run{End: 2, TokensKnown: true, TokensIn: 1}
		if _, err := Compute(s, WindowAll, 2); !errors.Is(err, errOverflow) {
			t.Fatalf("code overflow should fail instead of wrapping: %v", err)
		}
	}
}

func TestGoldenLimitRetryToModelBAndUnattributed(t *testing.T) {
	atMs := int64(1_790_000_000_000)
	st := book.State{
		Tasks: map[string]book.Task{
			"T01": {ID: "T01", Project: "p1", Role: "worker", Status: "done", Rework: 0},
			"T02": {ID: "T02", Project: "p1", Role: "worker", Status: "failed", Rework: 0},
			"T03": {ID: "T03", Project: "p1", Role: "worker", Status: "stopped", Rework: 1},
		},
		Runs: map[string]book.Run{
			// T01: codex hits LIMIT, then devin hits timeout, then agy succeeds with DONE.
			"r1": {
				ID: "r1", Task: "T01", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "rate_limited", Verdict: "LIMIT", Limit: true, Start: atMs - 9000, End: atMs - 8000,
			},
			"r2": {
				ID: "r2", Task: "T01", Role: "worker", Provider: "devin", Family: "devin", Model: "swe-2.1",
				Status: "timeout", Verdict: "TIMEOUT", Start: atMs - 7000, End: atMs - 6000,
			},
			"r3": {
				ID: "r3", Task: "T01", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
				Status: "ok", Verdict: "DONE", Start: atMs - 5000, End: atMs - 4000,
			},
			// T02: worker only errored, never reached DONE -> unattributed.
			"r4": {
				ID: "r4", Task: "T02", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "fail", Verdict: "ERROR", Start: atMs - 3500, End: atMs - 3000,
			},
			// T03: stopped with zero worker runs -> unattributed.
		},
		Changes: []book.Transition{
			{ID: "T01", Status: "done", At: atMs - 3900},
			{ID: "T02", Status: "failed", At: atMs - 2900},
			{ID: "T03", Status: "stopped", At: atMs - 2000},
		},
	}

	rep, err := Compute(st, Window24h, atMs)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary.AttributedTerminal != 1 || rep.Summary.Unattributed != 2 {
		t.Fatalf("summary attribution: got attributed=%d unattributed=%d, want 1, 2",
			rep.Summary.AttributedTerminal, rep.Summary.Unattributed)
	}
	if rep.Summary.DoneFirstPass != 1 || rep.Summary.Reworked != 0 || rep.Summary.FailedWithoutRework != 0 || rep.Summary.Stopped != 0 {
		t.Fatalf("unexpected summary outcomes: %+v", rep.Summary)
	}
	assertFloatPtr(t, "summary.first_pass_rate", rep.Summary.FirstPassRate, 1.0)
	assertFloatPtr(t, "summary.rework_rate", rep.Summary.ReworkRate, 0.0)
	assertFloatPtr(t, "summary.failed_without_rework_rate", rep.Summary.FailedWithoutReworkRate, 0.0)
	assertFloatPtr(t, "summary.stopped_rate", rep.Summary.StoppedRate, 0.0)
	if rep.Summary.TotalRuns != 4 {
		t.Fatalf("summary.total_runs = %d, want 4", rep.Summary.TotalRuns)
	}

	// Deterministic sort by (provider, model): agy, codex, devin.
	if len(rep.Models) != 3 {
		t.Fatalf("got %d models, want 3", len(rep.Models))
	}
	if rep.Models[0].Provider != "agy" || rep.Models[1].Provider != "codex" || rep.Models[2].Provider != "devin" {
		t.Fatalf("unexpected model order: %+v", rep.Models)
	}

	agy := rep.Models[0].Worker
	if agy.AttributedTerminal != 1 || agy.DoneFirstPass != 1 || agy.TotalRuns != 1 {
		t.Fatalf("agy worker bucket = %+v", agy)
	}
	assertFloatPtr(t, "agy.first_pass_rate", agy.FirstPassRate, 1.0)

	codex := rep.Models[1].Worker
	if codex.AttributedTerminal != 0 || codex.TotalRuns != 2 {
		t.Fatalf("codex worker bucket = %+v, want attributed=0 total_runs=2", codex)
	}
	assertFloatNil(t, "codex.first_pass_rate", codex.FirstPassRate)

	devin := rep.Models[2].Worker
	if devin.AttributedTerminal != 0 || devin.TotalRuns != 1 {
		t.Fatalf("devin worker bucket = %+v, want attributed=0 total_runs=1", devin)
	}
	assertFloatNil(t, "devin.first_pass_rate", devin.FirstPassRate)
}

func TestGoldenOutcomeMatrixAndAttempt1Authorship(t *testing.T) {
	atMs := int64(1_790_000_000_000)
	st := book.State{
		Tasks: map[string]book.Task{
			"T1": {ID: "T1", Role: "worker", Status: "done", Rework: 0},    // done_first_pass
			"T2": {ID: "T2", Role: "worker", Status: "done", Rework: 1},    // reworked (attributed to Attempt 1 model A, not Attempt 2 model B)
			"T3": {ID: "T3", Role: "worker", Status: "failed", Rework: 0},  // failed_without_rework
			"T4": {ID: "T4", Role: "worker", Status: "failed", Rework: 2},  // reworked ONLY (NOT failed_without_rework)
			"T5": {ID: "T5", Role: "worker", Status: "stopped", Rework: 0}, // stopped ONLY
			"T6": {ID: "T6", Role: "worker", Status: "stopped", Rework: 1}, // BOTH stopped AND reworked
		},
		Runs: map[string]book.Run{
			"r1":  {ID: "r1", Task: "T1", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", Start: atMs - 60000, End: atMs - 59000},
			"r2a": {ID: "r2a", Task: "T2", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", Start: atMs - 50000, End: atMs - 49000},
			"r2b": {ID: "r2b", Task: "T2", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "DONE", Start: atMs - 45000, End: atMs - 44000, Rework: true},
			"r3":  {ID: "r3", Task: "T3", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", Start: atMs - 40000, End: atMs - 39000},
			"r4":  {ID: "r4", Task: "T4", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", Start: atMs - 30000, End: atMs - 29000},
			"r5":  {ID: "r5", Task: "T5", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", Start: atMs - 20000, End: atMs - 19000},
			"r6":  {ID: "r6", Task: "T6", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", Start: atMs - 10000, End: atMs - 9000},
		},
		Changes: []book.Transition{
			{ID: "T1", Status: "done", At: atMs - 58000},
			{ID: "T2", Status: "done", At: atMs - 43000},
			{ID: "T3", Status: "failed", At: atMs - 38000},
			{ID: "T4", Status: "failed", At: atMs - 28000},
			{ID: "T5", Status: "stopped", At: atMs - 18000},
			{ID: "T6", Status: "stopped", At: atMs - 8000},
		},
	}

	rep, err := Compute(st, Window24h, atMs)
	if err != nil {
		t.Fatal(err)
	}
	s := rep.Summary
	if s.AttributedTerminal != 6 || s.Unattributed != 0 {
		t.Fatalf("summary attribution = (%d,%d), want (6,0)", s.AttributedTerminal, s.Unattributed)
	}
	// T1 -> done_first_pass (1)
	// T2, T4, T6 -> reworked (3)
	// T3 -> failed_without_rework (1)
	// T5, T6 -> stopped (2) -- overlaps reworked on T6!
	if s.DoneFirstPass != 1 || s.Reworked != 3 || s.FailedWithoutRework != 1 || s.Stopped != 2 {
		t.Fatalf("summary outcomes = (1st=%d rwk=%d fail=%d stop=%d), want (1,3,1,2)",
			s.DoneFirstPass, s.Reworked, s.FailedWithoutRework, s.Stopped)
	}
	assertFloatPtr(t, "summary.first_pass_rate", s.FirstPassRate, 1.0/6.0)
	assertFloatPtr(t, "summary.rework_rate", s.ReworkRate, 3.0/6.0)
	assertFloatPtr(t, "summary.failed_without_rework_rate", s.FailedWithoutReworkRate, 1.0/6.0)
	assertFloatPtr(t, "summary.stopped_rate", s.StoppedRate, 2.0/6.0)

	// agy has all 6 attributed tasks (including T2 reworked by codex) and 6 worker runs.
	// codex has 0 attributed tasks (only Attempt-2 run on T2) and 1 worker run.
	if len(rep.Models) != 2 {
		t.Fatalf("got %d models, want 2", len(rep.Models))
	}
	agy := rep.Models[0].Worker
	if agy.AttributedTerminal != 6 || agy.DoneFirstPass != 1 || agy.Reworked != 3 || agy.FailedWithoutRework != 1 || agy.Stopped != 2 || agy.TotalRuns != 6 {
		t.Fatalf("agy worker = %+v", agy)
	}
	codex := rep.Models[1].Worker
	if codex.AttributedTerminal != 0 || codex.TotalRuns != 1 {
		t.Fatalf("codex worker = %+v", codex)
	}
	assertFloatNil(t, "codex.first_pass_rate", codex.FirstPassRate)
}

func TestGoldenReenteredTerminalCrossWindowAndBoundaries(t *testing.T) {
	atMs := int64(1_790_000_000_000)
	from24h := atMs - duration24h

	st := book.State{
		Tasks: map[string]book.Task{
			// T_REENTER: failed 48h ago, reopened, then done 1h ago -> in 24h as done.
			"T_REENTER": {ID: "T_REENTER", Role: "worker", Status: "done", Rework: 1},
			// T_REOPENED: failed 10h ago, then reopened and currently running -> NOT terminal.
			"T_REOPENED": {ID: "T_REOPENED", Role: "worker", Status: "running", Rework: 1},
			// T_CROSS: worker finished 48h ago (before 24h), task transitioned done at exact from24h boundary.
			"T_CROSS": {ID: "T_CROSS", Role: "worker", Status: "done", Rework: 0},
			// T_OUT_LOW: terminal at from24h - 1 -> excluded from 24h, included in 7d.
			"T_OUT_LOW": {ID: "T_OUT_LOW", Role: "worker", Status: "done", Rework: 0},
			// T_AT_HIGH: terminal at exact atMs -> included in 24h.
			"T_AT_HIGH": {ID: "T_AT_HIGH", Role: "worker", Status: "done", Rework: 0},
			// T_FUTURE: terminal at atMs + 1 -> excluded from all windows at atMs.
			"T_FUTURE": {ID: "T_FUTURE", Role: "worker", Status: "done", Rework: 0},
			// T_ANCIENT: terminal 90 days ago -> only in "all" window.
			"T_ANCIENT": {ID: "T_ANCIENT", Role: "worker", Status: "done", Rework: 0},
		},
		Runs: map[string]book.Run{
			"r_reenter": {ID: "r_reenter", Task: "T_REENTER", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", Start: atMs - 49*3600*1000, End: atMs - 48*3600*1000},
			"r_reopen":  {ID: "r_reopen", Task: "T_REOPENED", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", Start: atMs - 11*3600*1000, End: atMs - 10*3600*1000},
			"r_cross":   {ID: "r_cross", Task: "T_CROSS", Role: "worker", Provider: "devin", Family: "devin", Model: "swe-2.1", Status: "ok", Verdict: "DONE", Start: atMs - 49*3600*1000, End: atMs - 48*3600*1000},
			"r_low":     {ID: "r_low", Task: "T_OUT_LOW", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "DONE", Start: from24h - 100, End: from24h - 1},
			"r_high":    {ID: "r_high", Task: "T_AT_HIGH", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "DONE", Start: atMs - 100, End: atMs},
			"r_future":  {ID: "r_future", Task: "T_FUTURE", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "DONE", Start: atMs, End: atMs + 1},
			"r_ancient": {ID: "r_ancient", Task: "T_ANCIENT", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", Start: atMs - 90*duration24h - 1000, End: atMs - 90*duration24h},
		},
		Changes: []book.Transition{
			{ID: "T_REENTER", Status: "failed", At: atMs - 48*3600*1000},
			{ID: "T_REENTER", Status: "queued", At: atMs - 10*3600*1000},
			{ID: "T_REENTER", Status: "done", At: atMs - 3600*1000},

			{ID: "T_REOPENED", Status: "failed", At: atMs - 10*3600*1000},
			{ID: "T_REOPENED", Status: "queued", At: atMs - 5*3600*1000},
			{ID: "T_REOPENED", Status: "running", At: atMs - 2*3600*1000},

			{ID: "T_CROSS", Status: "done", At: from24h},
			{ID: "T_OUT_LOW", Status: "done", At: from24h - 1},
			{ID: "T_AT_HIGH", Status: "done", At: atMs},
			{ID: "T_FUTURE", Status: "done", At: atMs + 1},
			{ID: "T_ANCIENT", Status: "done", At: atMs - 90*duration24h},
		},
	}

	// 24h window: T_REENTER (reworked, agy), T_CROSS (done_first_pass, devin, 0 runs in 24h!), T_AT_HIGH (done_first_pass, codex).
	// Runs in 24h: r_reopen (agy) and r_high (codex) -> total 2 runs.
	rep24, err := Compute(st, Window24h, atMs)
	if err != nil {
		t.Fatal(err)
	}
	if rep24.FromMs != from24h || rep24.Summary.AttributedTerminal != 3 || rep24.Summary.DoneFirstPass != 2 || rep24.Summary.Reworked != 1 || rep24.Summary.TotalRuns != 2 {
		t.Fatalf("24h summary = %+v", rep24.Summary)
	}
	// devin/swe-2.1 MUST appear in 24h models via cross-window attribution with 0 runs in 24h.
	var devinRow *ModelRow
	for i := range rep24.Models {
		if rep24.Models[i].Provider == "devin" {
			devinRow = &rep24.Models[i]
		}
	}
	if devinRow == nil {
		t.Fatalf("expected cross-window attributed devin/swe-2.1 in 24h models, got %+v", rep24.Models)
	}
	if devinRow.Worker.AttributedTerminal != 1 || devinRow.Worker.DoneFirstPass != 1 || devinRow.Worker.TotalRuns != 0 {
		t.Fatalf("cross-window devin bucket = %+v", devinRow.Worker)
	}
	assertFloatPtr(t, "devin.first_pass_rate", devinRow.Worker.FirstPassRate, 1.0)
	assertInt64Nil(t, "devin.tokens_in", devinRow.Worker.TokensIn)
	assertInt64Nil(t, "devin.cost_micro", devinRow.Worker.CostMicro)

	// "all" window: from_ms == 0, includes T_ANCIENT, excludes T_FUTURE and T_REOPENED;
	// summary_24h and summary_7d still reflect strictly 24h and 7d!
	repAll, err := Compute(st, WindowAll, atMs)
	if err != nil {
		t.Fatal(err)
	}
	if repAll.FromMs != 0 {
		t.Fatalf("all FromMs = %d, want 0", repAll.FromMs)
	}
	// Terminal tasks <= atMs: T_REENTER, T_CROSS, T_OUT_LOW, T_AT_HIGH, T_ANCIENT (5).
	// Runs <= atMs: r_reenter, r_reopen, r_cross, r_low, r_high, r_ancient (6).
	if repAll.Summary.AttributedTerminal != 5 || repAll.Summary.TotalRuns != 6 {
		t.Fatalf("all summary = %+v, want attributed=5 total_runs=6", repAll.Summary)
	}
	if !reflect.DeepEqual(repAll.Summary24h, rep24.Summary) {
		t.Fatalf("summary_24h mismatch:\ngot:  %+v\nwant: %+v", repAll.Summary24h, rep24.Summary)
	}
	// 7d includes T_REENTER, T_CROSS, T_OUT_LOW, T_AT_HIGH (4), runs = 5 (excludes r_ancient & r_future).
	if repAll.Summary7d.AttributedTerminal != 4 || repAll.Summary7d.TotalRuns != 5 {
		t.Fatalf("summary_7d = %+v, want attributed=4 total_runs=5", repAll.Summary7d)
	}
}

func TestGoldenProofAcceptanceIntermediateAndPublishedWindowing(t *testing.T) {
	atMs := int64(1_790_000_000_000)
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	sha4 := strings.Repeat("4", 40)
	base := strings.Repeat("a", 40)
	manifestSHA := strings.Repeat("c", 64)

	st := book.State{
		Projects: map[string]book.Project{
			"localproj":     {ID: "localproj", Name: "Local", Rank: 1, Slots: 2, Push: false},
			"agent-catalog": {ID: "agent-catalog", Name: "Pub", Rank: 2, Slots: 2, Push: true},
		},
		SpecReviews: map[string]book.SpecReview{
			"SR1": {ID: "SR1", CaseID: "c1", Project: "localproj", Round: 1, Status: "pass", ManifestSHA256: manifestSHA},
		},
		Tasks: map[string]book.Task{
			// 1. Accepted in book (publish: false -> release.Green == true, release.Verified == false).
			"T_ACC": {ID: "T_ACC", Project: "localproj", Role: "release", Status: "done", SHA: sha1},
			// 2. Intermediate worker done without Proof -> intermediate_workers_done++.
			"T_INT": {ID: "T_INT", Project: "localproj", Role: "worker", Status: "done", SHA: sha2},
			// 3. Post-cutover dual-reviewed intermediate worker WITH valid 5A+5B Proof -> accepted_in_book++, NOT intermediate_workers_done.
			"T_DUAL_W": {
				ID: "T_DUAL_W", Project: "localproj", Role: "worker", ReviewMode: "dual",
				Status: "done", SHA: sha3, Stage3Required: true, RequireSpecReview: true, SpecReviewID: "SR1",
			},
			// 4. Non-worker task (teamlead) done without Proof -> neither accepted_in_book nor intermediate_workers_done.
			"T_TL": {ID: "T_TL", Project: "localproj", Role: "teamlead", Status: "done"},
			// 5. Published in agent-catalog (release.Verified == true), Proof.At in 24h, task done in 24h.
			"T_PUB_IN": {ID: "T_PUB_IN", Project: "agent-catalog", Role: "release", Status: "done", SHA: sha4},
			// 6. Published in agent-catalog, Proof.At 48h ago (outside 24h, inside 7d), task done 48h ago.
			"T_PUB_OLD": {ID: "T_PUB_OLD", Project: "agent-catalog", Role: "release", Status: "done", SHA: sha4},
		},
		Runs: map[string]book.Run{
			// T_ACC runs (worker metered to verify WindowSummary vs ModelRow totals explicitly)
			"w_acc": {
				ID: "w_acc", Task: "T_ACC", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
				Status: "ok", Verdict: "DONE", SHA: sha1, Start: atMs - 9000, End: atMs - 8000,
				TokensKnown: true, TokensIn: 1000, TokensOut: 250, CostKnown: true, CostMicro: 4000,
			},
			"l_acc": {ID: "l_acc", Task: "T_ACC", Role: "check", Provider: "local", Model: "go", Status: "ok", Verdict: "DONE", SHA: sha1, Start: atMs - 7900, End: atMs - 7500},
			"c_acc": {ID: "c_acc", Task: "T_ACC", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "APPROVE", SHA: sha1, Start: atMs - 7400, End: atMs - 7000},
			// T_INT run
			"w_int": {ID: "w_int", Task: "T_INT", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", SHA: sha2, Start: atMs - 6500, End: atMs - 6000},
			// T_DUAL_W runs (5A + 5B)
			"w_dw": {ID: "w_dw", Task: "T_DUAL_W", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", SHA: sha3, AttemptID: "att1", ManifestSHA256: manifestSHA, Start: atMs - 5500, End: atMs - 5000},
			"l_dw": {ID: "l_dw", Task: "T_DUAL_W", Role: "check", Provider: "local", Model: "go", Status: "ok", Verdict: "DONE", SHA: sha3, AttemptID: "att1", ManifestSHA256: manifestSHA, Start: atMs - 4900, End: atMs - 4500},
			"c_dw": {ID: "c_dw", Task: "T_DUAL_W", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "APPROVE", SHA: sha3, AttemptID: "att1", ManifestSHA256: manifestSHA, Start: atMs - 4400, End: atMs - 4000},
			"sc_dw": {
				ID: "sc_dw", Task: "T_DUAL_W", Role: "spec_critic", Provider: "devin", Family: "devin", Model: "swe-2.1",
				Status: "ok", Verdict: "APPROVE", SHA: sha3, AttemptID: "att1", ManifestSHA256: manifestSHA, Start: atMs - 4400, End: atMs - 4100,
				TokensKnown: true, TokensIn: 400, TokensOut: 100, CostKnown: true, CostMicro: 0,
			},
			// T_PUB_IN runs
			"w_pi": {ID: "w_pi", Task: "T_PUB_IN", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", SHA: sha4, Start: atMs - 3500, End: atMs - 3000},
			"l_pi": {ID: "l_pi", Task: "T_PUB_IN", Role: "check", Provider: "local", Model: "go", Status: "ok", Verdict: "DONE", SHA: sha4, Start: atMs - 2900, End: atMs - 2500},
			"c_pi": {ID: "c_pi", Task: "T_PUB_IN", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "APPROVE", SHA: sha4, Start: atMs - 2400, End: atMs - 2000},
			// T_PUB_OLD runs (48h ago)
			"w_po": {ID: "w_po", Task: "T_PUB_OLD", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", SHA: sha4, Start: atMs - 48*3600*1000 - 3500, End: atMs - 48*3600*1000 - 3000},
			"l_po": {ID: "l_po", Task: "T_PUB_OLD", Role: "check", Provider: "local", Model: "go", Status: "ok", Verdict: "DONE", SHA: sha4, Start: atMs - 48*3600*1000 - 2900, End: atMs - 48*3600*1000 - 2500},
			"c_po": {ID: "c_po", Task: "T_PUB_OLD", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "APPROVE", SHA: sha4, Start: atMs - 48*3600*1000 - 2400, End: atMs - 48*3600*1000 - 2000},
			// Non-ModelRow completed runs (teamlead + spec_review) enter WindowSummary
			// runs/telemetry per §2.5 while remaining excluded from per-model ModelRow buckets.
			"tl_run": {
				ID: "tl_run", Task: "T_TL", Role: "teamlead", Provider: "agy", Family: "google", Model: "gemini-4-neon",
				Status: "ok", Verdict: "DONE", Start: atMs - 1500, End: atMs - 1200,
				TokensKnown: true, TokensIn: 700, TokensOut: 200, CostKnown: true, CostMicro: 3000,
			},
			"sr_run": {
				ID: "sr_run", Task: "", Role: "spec_review", Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5",
				Status: "ok", Verdict: "PASS", Start: atMs - 1100, End: atMs - 1000,
				TokensKnown: true, TokensIn: 900, TokensOut: 150, CostKnown: true, CostMicro: 6500,
			},
			// In-flight run (End == 0) must not enter window.
			"w_live": {ID: "w_live", Task: "T_INT", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "running", Start: atMs - 500, End: 0},
		},
		Checks: map[string]book.Check{
			"l_acc": {ID: "l_acc", Run: "l_acc", Path: "a_test.go", SHA: sha1, Passed: 3, Exit: 0},
			"l_dw":  {ID: "l_dw", Run: "l_dw", Path: "b_test.go", SHA: sha3, Passed: 2, Exit: 0},
			"l_pi":  {ID: "l_pi", Run: "l_pi", Path: "c_test.go", SHA: sha4, Passed: 4, Exit: 0},
			"l_po":  {ID: "l_po", Run: "l_po", Path: "d_test.go", SHA: sha4, Passed: 4, Exit: 0},
		},
		Proofs: map[string]book.Proof{
			"P1": {ID: "P1", Task: "T_ACC", SHA: sha1, Hygiene: sha1, Worker: "w_acc", L1: "l_acc", L2: "c_acc", Files: 1, At: atMs - 6900},
			"P2": {
				ID: "P2", Task: "T_DUAL_W", SHA: sha3, Hygiene: sha3, Worker: "w_dw", L1: "l_dw", L2: "c_dw", L2Spec: "sc_dw",
				Files: 1, AttemptID: "att1", ManifestSHA256: manifestSHA, At: atMs - 3900,
			},
			"P3": {
				ID: "P3", Task: "T_PUB_IN", SHA: sha4, Hygiene: sha4, Base: base, Main: base, Branch: "main",
				Worker: "w_pi", L1: "l_pi", L2: "c_pi", Files: 1,
				Merge: sha4, Push: sha4, CI: sha4, Deploy: sha4, Smoke: sha4, At: atMs - 1900,
			},
			"P4": {
				ID: "P4", Task: "T_PUB_OLD", SHA: sha4, Hygiene: sha4, Base: base, Main: base, Branch: "main",
				Worker: "w_po", L1: "l_po", L2: "c_po", Files: 1,
				Merge: sha4, Push: sha4, CI: sha4, Deploy: sha4, Smoke: sha4, At: atMs - 48*3600*1000 - 1900,
			},
		},
		Changes: []book.Transition{
			{ID: "T_ACC", Status: "done", At: atMs - 6900},
			{ID: "T_INT", Status: "done", At: atMs - 5900},
			{ID: "T_DUAL_W", Status: "done", At: atMs - 3900},
			{ID: "T_TL", Status: "done", At: atMs - 1150},
			{ID: "T_PUB_IN", Status: "done", At: atMs - 1900},
			// Note: T_PUB_OLD transitioned done inside 24h (e.g. re-entered) while Proof P4.At was 48h ago!
			// This explicitly proves accepted_in_book windows by task transition while published windows by Proof.At.
			{ID: "T_PUB_OLD", Status: "done", At: atMs - 1800},
		},
	}

	rep, err := Compute(st, Window24h, atMs)
	if err != nil {
		t.Fatal(err)
	}
	// 24h accepted_in_book: T_ACC, T_DUAL_W, T_PUB_IN, T_PUB_OLD = 4.
	// 24h intermediate_workers_done: T_INT = 1 (T_TL excluded because Role != worker; T_DUAL_W excluded because accepted_in_book).
	// 24h published: P3 ONLY = 1 (P4.At is 48h ago -> outside 24h, inside 7d!).
	if rep.Summary.AcceptedInBook != 4 {
		t.Fatalf("24h accepted_in_book = %d, want 4", rep.Summary.AcceptedInBook)
	}
	if rep.Summary.IntermediateWorkersDone != 1 {
		t.Fatalf("24h intermediate_workers_done = %d, want 1", rep.Summary.IntermediateWorkersDone)
	}
	if rep.Summary.Published != 1 {
		t.Fatalf("24h published = %d, want 1", rep.Summary.Published)
	}
	if rep.Summary7d.Published != 2 {
		t.Fatalf("7d published = %d, want 2 (P3 + P4)", rep.Summary7d.Published)
	}
	// 24h WindowSummary aggregates ALL completed runs in [from_ms, at_ms]:
	// 8 ModelRow runs (w_acc, c_acc, w_int, w_dw, c_dw, sc_dw, w_pi, c_pi)
	// + 3 check runs (l_acc, l_dw, l_pi) + 1 teamlead (tl_run) + 1 spec_review (sr_run) = 13.
	// In-flight w_live (End == 0) and 48h-old runs (w_po, l_po, c_po) are excluded from 24h.
	if rep.Summary.TotalRuns != 13 || rep.Summary.KnownTokenRuns != 4 || rep.Summary.KnownCostRuns != 4 {
		t.Fatalf("24h summary runs/known = (%d, %d, %d), want (13, 4, 4)",
			rep.Summary.TotalRuns, rep.Summary.KnownTokenRuns, rep.Summary.KnownCostRuns)
	}
	assertInt64Ptr(t, "24h summary.tokens_in", rep.Summary.TokensIn, 3000)
	assertInt64Ptr(t, "24h summary.tokens_out", rep.Summary.TokensOut, 700)
	assertInt64Ptr(t, "24h summary.cost_micro", rep.Summary.CostMicro, 13500)
	// 7d WindowSummary adds 48h-old w_po, l_po, c_po -> 16 total runs.
	if rep.Summary7d.TotalRuns != 16 || rep.Summary7d.KnownTokenRuns != 4 || rep.Summary7d.KnownCostRuns != 4 {
		t.Fatalf("7d summary runs/known = (%d, %d, %d), want (16, 4, 4)",
			rep.Summary7d.TotalRuns, rep.Summary7d.KnownTokenRuns, rep.Summary7d.KnownCostRuns)
	}
	assertInt64Ptr(t, "7d summary.tokens_in", rep.Summary7d.TokensIn, 3000)
	assertInt64Ptr(t, "7d summary.tokens_out", rep.Summary7d.TokensOut, 700)
	assertInt64Ptr(t, "7d summary.cost_micro", rep.Summary7d.CostMicro, 13500)

	// Per-model ModelRow buckets remain strictly filtered to the 4 roles
	// (worker, critic, spec_critic, arbiter): local/go (check) and devin/claude-opus-5.5
	// (spec_review-only) MUST NOT create ModelRows, and agy/gemini-4-neon MUST NOT
	// absorb tl_run runs/tokens/cost into its worker bucket.
	if len(rep.Models) != 3 {
		t.Fatalf("24h models count = %d, want 3 (got %+v)", len(rep.Models), rep.Models)
	}
	gotModelIDs := []string{
		rep.Models[0].Provider + "/" + rep.Models[0].Model,
		rep.Models[1].Provider + "/" + rep.Models[1].Model,
		rep.Models[2].Provider + "/" + rep.Models[2].Model,
	}
	wantModelIDs := []string{"agy/gemini-4-neon", "codex/gpt-6.3-astra", "devin/swe-2.1"}
	if !reflect.DeepEqual(gotModelIDs, wantModelIDs) {
		t.Fatalf("24h models = %v, want %v", gotModelIDs, wantModelIDs)
	}
	agy := rep.Models[0]
	if agy.Worker.TotalRuns != 4 || agy.Worker.KnownTokenRuns != 1 || agy.Worker.KnownCostRuns != 1 {
		t.Fatalf("agy worker runs/known = (%d, %d, %d), want (4, 1, 1) excluding tl_run",
			agy.Worker.TotalRuns, agy.Worker.KnownTokenRuns, agy.Worker.KnownCostRuns)
	}
	assertInt64Ptr(t, "agy.worker.tokens_in", agy.Worker.TokensIn, 1000)
	assertInt64Ptr(t, "agy.worker.tokens_out", agy.Worker.TokensOut, 250)
	assertInt64Ptr(t, "agy.worker.cost_micro", agy.Worker.CostMicro, 4000)

	var modelRuns, modelKnownTok, modelKnownCost int
	var modelTokIn, modelTokOut, modelCost int64
	for _, m := range rep.Models {
		modelRuns += m.Worker.TotalRuns + m.Critic.TotalRuns + m.SpecCritic.TotalRuns + m.Arbiter.TotalRuns
		modelKnownTok += m.Worker.KnownTokenRuns + m.Critic.KnownTokenRuns + m.SpecCritic.KnownTokenRuns + m.Arbiter.KnownTokenRuns
		modelKnownCost += m.Worker.KnownCostRuns + m.Critic.KnownCostRuns + m.SpecCritic.KnownCostRuns + m.Arbiter.KnownCostRuns
		for _, p := range []*int64{m.Worker.TokensIn, m.Critic.TokensIn, m.SpecCritic.TokensIn, m.Arbiter.TokensIn} {
			if p != nil {
				modelTokIn += *p
			}
		}
		for _, p := range []*int64{m.Worker.TokensOut, m.Critic.TokensOut, m.SpecCritic.TokensOut, m.Arbiter.TokensOut} {
			if p != nil {
				modelTokOut += *p
			}
		}
		for _, p := range []*int64{m.Worker.CostMicro, m.Critic.CostMicro, m.SpecCritic.CostMicro, m.Arbiter.CostMicro} {
			if p != nil {
				modelCost += *p
			}
		}
	}
	if modelRuns != 8 || modelKnownTok != 2 || modelKnownCost != 2 || modelTokIn != 1400 || modelTokOut != 350 || modelCost != 4000 {
		t.Fatalf("summed ModelRow totals = (runs=%d knownTok=%d knownCost=%d in=%d out=%d cost=%d), want (8, 2, 2, 1400, 350, 4000)",
			modelRuns, modelKnownTok, modelKnownCost, modelTokIn, modelTokOut, modelCost)
	}
	// 24h unattributed: T_TL = 1; attributed: T_ACC, T_INT, T_DUAL_W, T_PUB_IN, T_PUB_OLD = 5.
	if rep.Summary.Unattributed != 1 || rep.Summary.AttributedTerminal != 5 {
		t.Fatalf("24h attributed/unattributed = (%d,%d), want (5,1)",
			rep.Summary.AttributedTerminal, rep.Summary.Unattributed)
	}
}

func TestGoldenTelemetryNullZeroPartialAndReviewerArbiterRates(t *testing.T) {
	atMs := int64(1_790_000_000_000)
	st := book.State{
		Runs: map[string]book.Run{
			// Model 1: agy/gemini-4-neon -> pure subscription worker (TokensKnown=false, CostKnown=false, bogus raw ints ignored!)
			"m1_w1": {
				ID: "m1_w1", Task: "T1", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
				Status: "ok", Verdict: "DONE", Start: atMs - 9000, End: atMs - 8500,
				TokensKnown: false, TokensIn: 9999, TokensOut: 8888, CostKnown: false, CostMicro: 7777,
			},
			// Model 2: codex/gpt-6.3-astra -> critic with mixed telemetry (1 tokens-known/cost-unknown + 1 free metered + 1 error)
			"m2_c1": {
				ID: "m2_c1", Task: "T1", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "ok", Verdict: "APPROVE", Start: atMs - 8000, End: atMs - 7500,
				TokensKnown: true, TokensIn: 1200, TokensOut: 300, CostKnown: false, CostMicro: 500,
			},
			"m2_c2": {
				ID: "m2_c2", Task: "T2", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "ok", Verdict: "REQUEST_CHANGES", Start: atMs - 7000, End: atMs - 6500,
				TokensKnown: true, TokensIn: 0, TokensOut: 0, CostKnown: true, CostMicro: 0,
			},
			"m2_c3": {
				ID: "m2_c3", Task: "T3", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "ok", Verdict: "DEADLOCK", Start: atMs - 6000, End: atMs - 5500,
				TokensKnown: false, CostKnown: false,
			},
			"m2_c4": {
				ID: "m2_c4", Task: "T4", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "timeout", Verdict: "TIMEOUT", Start: atMs - 5000, End: atMs - 4500,
				TokensKnown: false, CostKnown: false,
			},
			// Model 2: spec_critic with ONLY error runs -> ok_runs=0 (approve/rc/deadlock rates nil), error_rate=1.0
			"m2_sc1": {
				ID: "m2_sc1", Task: "T5", Role: "spec_critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "rate_limited", Verdict: "LIMIT", Limit: true, Start: atMs - 4000, End: atMs - 3500,
			},
			// Model 3: devin/claude-opus-5.5 -> arbiter runs (metered cost + tokens) + free metered spec_critic
			"m3_a1": {
				ID: "m3_a1", Task: "T3", Role: "arbiter", Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5",
				Status: "ok", Verdict: "APPROVE", Start: atMs - 3000, End: atMs - 2500,
				TokensKnown: true, TokensIn: 4000, TokensOut: 1000, CostKnown: true, CostMicro: 36000,
				CacheKnown: true, CachedTokens: 143, ChargeKnown: true, ChargeMicro: 21, UsageSource: "provider",
			},
			"m3_a2": {
				ID: "m3_a2", Task: "T4", Role: "arbiter", Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5",
				Status: "ok", Verdict: "REQUEST_CHANGES", Start: atMs - 2400, End: atMs - 2000,
				TokensKnown: true, TokensIn: 2000, TokensOut: 500, CostKnown: true, CostMicro: 18000,
			},
			"m3_a3": {
				ID: "m3_a3", Task: "T5", Role: "arbiter", Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5",
				Status: "fail", Verdict: "ERROR", Start: atMs - 1900, End: atMs - 1500,
				TokensKnown: false, CostKnown: false,
			},
			// Model 4: devin/swe-2.1 -> free metered spec_critic (CostKnown=true, CostMicro=0 -> cost_micro=0, NOT null!)
			"m4_sc1": {
				ID: "m4_sc1", Task: "T1", Role: "spec_critic", Provider: "devin", Family: "devin", Model: "swe-2.1",
				Status: "ok", Verdict: "APPROVE", Start: atMs - 1400, End: atMs - 1000,
				TokensKnown: true, TokensIn: 0, TokensOut: 0, CostKnown: true, CostMicro: 0,
				CacheKnown: true, ChargeKnown: true, UsageSource: "provider",
			},
		},
	}

	rep, err := Compute(st, Window7d, atMs)
	if err != nil {
		t.Fatal(err)
	}

	// Summary rollups across all 10 runs:
	// KnownTokenRuns: m2_c1, m2_c2, m3_a1, m3_a2, m4_sc1 = 5; sum in=7200, out=1800
	// KnownCostRuns: m2_c2 (0), m3_a1 (36000), m3_a2 (18000), m4_sc1 (0) = 4; sum cost=54000
	if rep.Summary.TotalRuns != 10 || rep.Summary.KnownTokenRuns != 5 || rep.Summary.KnownCostRuns != 4 {
		t.Fatalf("summary runs/known = (%d, %d, %d), want (10, 5, 4)",
			rep.Summary.TotalRuns, rep.Summary.KnownTokenRuns, rep.Summary.KnownCostRuns)
	}
	assertInt64Ptr(t, "summary.tokens_in", rep.Summary.TokensIn, 7200)
	assertInt64Ptr(t, "summary.tokens_out", rep.Summary.TokensOut, 1800)
	assertInt64Ptr(t, "summary.cost_micro", rep.Summary.CostMicro, 54000)

	// Verify deterministic (provider, model) order:
	// 0: agy/gemini-4-neon
	// 1: codex/gpt-6.3-astra
	// 2: devin/claude-opus-5.5
	// 3: devin/swe-2.1
	if len(rep.Models) != 4 {
		t.Fatalf("got %d models, want 4", len(rep.Models))
	}
	gotNames := []string{
		rep.Models[0].Provider + "/" + rep.Models[0].Model,
		rep.Models[1].Provider + "/" + rep.Models[1].Model,
		rep.Models[2].Provider + "/" + rep.Models[2].Model,
		rep.Models[3].Provider + "/" + rep.Models[3].Model,
	}
	wantNames := []string{"agy/gemini-4-neon", "codex/gpt-6.3-astra", "devin/claude-opus-5.5", "devin/swe-2.1"}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("model order = %v, want %v", gotNames, wantNames)
	}

	// agy pure subscription: tokens & cost MUST be nil despite non-zero raw ints.
	agyW := rep.Models[0].Worker
	if agyW.TotalRuns != 1 || agyW.KnownTokenRuns != 0 || agyW.KnownCostRuns != 0 {
		t.Fatalf("agy worker telemetry = %+v", agyW)
	}
	assertInt64Nil(t, "agy.tokens_in", agyW.TokensIn)
	assertInt64Nil(t, "agy.tokens_out", agyW.TokensOut)
	assertInt64Nil(t, "agy.cost_micro", agyW.CostMicro)

	// codex critic: 4 runs (3 ok: 1 APPROVE, 1 REQUEST_CHANGES, 1 DEADLOCK; 1 timeout error)
	// partial tokens (2/4, sum 1200/300), partial cost (1/4, sum 0 — measured zero!).
	codexC := rep.Models[1].Critic
	if codexC.TotalRuns != 4 || codexC.OkRuns != 3 || codexC.ApproveCount != 1 || codexC.RequestChangesCount != 1 || codexC.DeadlockCount != 1 || codexC.ErrorRuns != 1 {
		t.Fatalf("codex critic counts = %+v", codexC)
	}
	assertFloatPtr(t, "codex.critic.approve_rate", codexC.ApproveRate, 1.0/3.0)
	assertFloatPtr(t, "codex.critic.request_changes_rate", codexC.RequestChangesRate, 1.0/3.0)
	assertFloatPtr(t, "codex.critic.deadlock_rate", codexC.DeadlockRate, 1.0/3.0)
	assertFloatPtr(t, "codex.critic.error_rate", codexC.ErrorRate, 1.0/4.0)
	if codexC.KnownTokenRuns != 2 || codexC.KnownCostRuns != 1 {
		t.Fatalf("codex critic known = (%d, %d), want (2, 1)", codexC.KnownTokenRuns, codexC.KnownCostRuns)
	}
	assertInt64Ptr(t, "codex.critic.tokens_in", codexC.TokensIn, 1200)
	assertInt64Ptr(t, "codex.critic.tokens_out", codexC.TokensOut, 300)
	assertInt64Ptr(t, "codex.critic.cost_micro", codexC.CostMicro, 0)

	// codex spec_critic: 1 error run, 0 ok runs -> approve/rc/deadlock rates nil, error_rate = 1.0.
	codexSC := rep.Models[1].SpecCritic
	if codexSC.TotalRuns != 1 || codexSC.OkRuns != 0 || codexSC.ErrorRuns != 1 {
		t.Fatalf("codex spec_critic = %+v", codexSC)
	}
	assertFloatNil(t, "codex.sc.approve_rate", codexSC.ApproveRate)
	assertFloatNil(t, "codex.sc.request_changes_rate", codexSC.RequestChangesRate)
	assertFloatNil(t, "codex.sc.deadlock_rate", codexSC.DeadlockRate)
	assertFloatPtr(t, "codex.sc.error_rate", codexSC.ErrorRate, 1.0)

	// devin/claude-opus-5.5 arbiter: 3 runs (2 ok: 1 APPROVE, 1 REQUEST_CHANGES, 0 DEADLOCK; 1 fail error)
	opusA := rep.Models[2].Arbiter
	if opusA.TotalRuns != 3 || opusA.OkRuns != 2 || opusA.ApproveCount != 1 || opusA.RequestChangesCount != 1 || opusA.DeadlockCount != 0 || opusA.ErrorRuns != 1 {
		t.Fatalf("opus arbiter = %+v", opusA)
	}
	assertFloatPtr(t, "opus.arbiter.approve_rate", opusA.ApproveRate, 0.5)
	assertFloatPtr(t, "opus.arbiter.request_changes_rate", opusA.RequestChangesRate, 0.5)
	assertFloatPtr(t, "opus.arbiter.deadlock_rate", opusA.DeadlockRate, 0.0)
	assertFloatPtr(t, "opus.arbiter.error_rate", opusA.ErrorRate, 1.0/3.0)
	if opusA.KnownTokenRuns != 2 || opusA.KnownCostRuns != 2 {
		t.Fatalf("opus arbiter known = (%d, %d), want (2, 2)", opusA.KnownTokenRuns, opusA.KnownCostRuns)
	}
	assertInt64Ptr(t, "opus.arbiter.tokens_in", opusA.TokensIn, 6000)
	assertInt64Ptr(t, "opus.arbiter.tokens_out", opusA.TokensOut, 1500)
	assertInt64Ptr(t, "opus.arbiter.cost_micro", opusA.CostMicro, 54000)

	// devin/swe-2.1 spec_critic: measured zero tokens and zero cost -> non-nil 0 (never null).
	sweSC := rep.Models[3].SpecCritic
	if sweSC.TotalRuns != 1 || sweSC.OkRuns != 1 || sweSC.ApproveCount != 1 || sweSC.KnownTokenRuns != 1 || sweSC.KnownCostRuns != 1 {
		t.Fatalf("swe spec_critic = %+v", sweSC)
	}
	assertInt64Ptr(t, "swe.sc.tokens_in", sweSC.TokensIn, 0)
	assertInt64Ptr(t, "swe.sc.tokens_out", sweSC.TokensOut, 0)
	assertInt64Ptr(t, "swe.sc.cost_micro", sweSC.CostMicro, 0)
	assertFloatPtr(t, "swe.sc.error_rate", sweSC.ErrorRate, 0.0)
	if rep.Summary.KnownCacheRuns != 2 || rep.Summary.KnownChargeRuns != 2 || opusA.KnownCacheRuns != 1 || sweSC.KnownChargeRuns != 1 {
		t.Fatalf("wrong independent review coverage: %+v", rep.Summary)
	}
	assertInt64Ptr(t, "arbiter.cached_tokens", opusA.CachedTokens, 143)
	assertInt64Ptr(t, "arbiter.charge_micro", opusA.ChargeMicro, 21)
	assertInt64Ptr(t, "spec.cached_tokens", sweSC.CachedTokens, 0)
	assertInt64Ptr(t, "spec.charge_micro", sweSC.ChargeMicro, 0)
}

func TestLoadReadOnlyParityAndSecurity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "priv")
	dbPath := filepath.Join(dir, "book.db")
	b, err := book.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	atMs := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC).UnixMilli()
	sha1 := strings.Repeat("d", 40)
	base := strings.Repeat("e", 40)

	if err := b.Change(atMs-50000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "df", Name: "Darkfactory", Rank: 1, Slots: 2, Push: false})
		x.Put(book.Task{ID: "T1", Project: "df", Role: "release", Status: "queued", SHA: sha1, Created: x.At})
		x.Put(book.Task{ID: "T2", Project: "df", Role: "worker", Status: "queued", Created: x.At})
		x.Put(book.Sample{ID: "s1", Machine: "m1", Role: "worker", At: x.At, Online: true, Total: 32000, Free: 16000})
		x.Put(book.Queue{ID: "q1", At: x.At, Slots: 2, Free: 16000})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// T1 transitions failed -> queued -> done (re-entered terminal) + Proof.
	if err := b.Change(atMs-40000, "fail", func(x *book.Tx) error {
		t1 := x.Tasks["T1"]
		t1.Status = "failed"
		x.Put(t1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(atMs-30000, "reopen", func(x *book.Tx) error {
		t1 := x.Tasks["T1"]
		t1.Status = "queued"
		t1.Rework = 1
		x.Put(t1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(atMs-10000, "done", func(x *book.Tx) error {
		x.Put(book.Run{
			ID: "w1", Task: "T1", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
			Status: "ok", Verdict: "DONE", SHA: sha1, Start: atMs - 25000, End: atMs - 20000,
			TokensKnown: true, TokensIn: 1000, TokensOut: 400, CostKnown: false,
		})
		x.Put(book.Run{
			ID: "l1", Task: "T1", Role: "check", Provider: "local", Model: "go",
			Status: "ok", Verdict: "DONE", SHA: sha1, Start: atMs - 19000, End: atMs - 15000,
		})
		x.Put(book.Check{ID: "l1", Run: "l1", Path: "pkg_test.go", SHA: sha1, Passed: 5, Exit: 0})
		x.Put(book.Run{
			ID: "c1", Task: "T1", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
			Status: "ok", Verdict: "APPROVE", SHA: sha1, Start: atMs - 14000, End: atMs - 11000,
			TokensKnown: true, TokensIn: 500, TokensOut: 100, CostKnown: true, CostMicro: 2500,
		})
		x.Put(book.Proof{
			ID: "P1", Task: "T1", SHA: sha1, Hygiene: sha1, Base: base, Main: base,
			Worker: "w1", L1: "l1", L2: "c1", Files: 1, At: x.At,
		})
		t1 := x.Tasks["T1"]
		t1.Status = "done"
		x.Put(t1)
		t2 := x.Tasks["T2"]
		t2.Status = "stopped"
		x.Put(t2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	viewState, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}

	// Live WAL snapshot read while book.Book is still open must match b.View(0).
	liveROState, err := LoadReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("LoadReadOnly on live open WAL book failed: %v", err)
	}
	b.Close()

	roState, err := LoadReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("LoadReadOnly after close failed: %v", err)
	}

	for _, win := range []Window{Window24h, Window7d, Window30d, WindowAll} {
		fromView, err := Compute(viewState, win, atMs)
		if err != nil {
			t.Fatal(err)
		}
		fromLiveRO, err := Compute(liveROState, win, atMs)
		if err != nil {
			t.Fatal(err)
		}
		fromRO, err := Compute(roState, win, atMs)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(fromView, fromLiveRO) {
			t.Fatalf("window %s live-WAL parity mismatch:\nview=%+v\nlive=%+v", win, fromView, fromLiveRO)
		}
		if !reflect.DeepEqual(fromView, fromRO) {
			t.Fatalf("window %s parity mismatch:\nview=%+v\nro=  %+v", win, fromView, fromRO)
		}
	}

	// Empty 0-row Book reads cleanly with zero errors.
	emptyDBPath := filepath.Join(dir, "empty.db")
	emptyB, err := book.Open(emptyDBPath)
	if err != nil {
		t.Fatal(err)
	}
	emptyB.Close()
	emptyState, err := LoadReadOnly(context.Background(), emptyDBPath)
	if err != nil {
		t.Fatalf("LoadReadOnly on empty book failed: %v", err)
	}
	emptyRep, err := Compute(emptyState, Window7d, atMs)
	if err != nil {
		t.Fatal(err)
	}
	if emptyRep.Summary.TotalRuns != 0 || len(emptyRep.Models) != 0 {
		t.Fatalf("expected empty scorecard from empty book, got %+v", emptyRep)
	}

	// Missing file must fail closed without creating the file.
	missingPath := filepath.Join(dir, "does-not-exist.db")
	if _, err := LoadReadOnly(context.Background(), missingPath); err == nil {
		t.Fatal("expected error for missing book")
	}
	if _, statErr := os.Lstat(missingPath); !os.IsNotExist(statErr) {
		t.Fatalf("LoadReadOnly created missing file: %v", statErr)
	}

	// Symlink must fail closed.
	symPath := filepath.Join(dir, "link.db")
	if err := os.Symlink(dbPath, symPath); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReadOnly(context.Background(), symPath); err == nil {
		t.Fatal("expected error for symlinked book")
	}

	// Wrong file permissions (0644) must fail closed.
	if err := os.Chmod(dbPath, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReadOnly(context.Background(), dbPath); err == nil {
		t.Fatal("expected error for 0644 book")
	}
	if err := os.Chmod(dbPath, 0600); err != nil {
		t.Fatal(err)
	}

	// Tampered hash chain must fail closed with SCORECARD_CHAIN.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`DROP TRIGGER immutable; UPDATE book_events SET sha256 = 'deadbeef' WHERE seq = 1;`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()
	if _, err := LoadReadOnly(context.Background(), dbPath); err == nil || !strings.Contains(err.Error(), "SCORECARD_CHAIN") {
		t.Fatalf("expected SCORECARD_CHAIN error on tampered book, got %v", err)
	}
}

func TestLoadReadOnlyRejectsProjectionCorruptionAfterWarmRead(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "priv", "book.db")
	b, err := book.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(1000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "agent-catalog", Name: "Catalog", Push: true})
		return nil
	}); err != nil {
		b.Close()
		t.Fatal(err)
	}
	b.Close()
	if _, err := LoadReadOnly(context.Background(), dbPath); err != nil {
		t.Fatalf("warm LoadReadOnly failed: %v", err)
	}
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var proj []byte
	if err := rawDB.QueryRow(`SELECT state_json FROM book_state WHERE singleton=1`).Scan(&proj); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`UPDATE book_state SET state_json = ?`, append(proj, ' ')); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()
	if _, err := LoadReadOnly(context.Background(), dbPath); err == nil || !strings.Contains(err.Error(), "SCORECARD_CHAIN") {
		t.Fatalf("expected SCORECARD_CHAIN on projection tamper, got %v", err)
	}
}

func TestFormatTextStates(t *testing.T) {
	atMs := int64(1_790_000_000_000)

	// Empty report
	emptyRep, err := Compute(book.State{}, WindowAll, atMs)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := FormatText(&buf, emptyRep); err != nil {
		t.Fatal(err)
	}
	txt := buf.String()
	for _, want := range []string{"window=all", "from=genesis", "cost=unknown charge=unknown", "Models: none"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("empty text missing %q:\n%s", want, txt)
		}
	}

	// Mixed partial + free metered report
	st := book.State{
		Runs: map[string]book.Run{
			"r1": {
				ID: "r1", Task: "T1", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
				Status: "ok", Verdict: "DONE", Start: atMs - 3000, End: atMs - 2000,
				TokensKnown: true, TokensIn: 100, TokensOut: 50, CostKnown: true, CostMicro: 0,
			},
			"r2": {
				ID: "r2", Task: "T2", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
				Status: "ok", Verdict: "DONE", Start: atMs - 1500, End: atMs - 1000,
				TokensKnown: false, CostKnown: false,
			},
		},
	}
	rep, err := Compute(st, Window7d, atMs)
	if err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := FormatText(&buf, rep); err != nil {
		t.Fatal(err)
	}
	txt = buf.String()
	for _, want := range []string{"agy/gemini-4-neon", "100/50 (partial 1/2)", "$0.0000 (partial 1/2)"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("partial text missing %q:\n%s", want, txt)
		}
	}
}

func TestGoldenJSONOutput(t *testing.T) {
	atMs := int64(1_790_000_000_000)
	st := book.State{
		Tasks: map[string]book.Task{
			"T1": {ID: "T1", Role: "worker", Status: "done", Rework: 0},
			"T2": {ID: "T2", Role: "worker", Status: "stopped", Rework: 1},
		},
		Runs: map[string]book.Run{
			"w1": {
				ID: "w1", Task: "T1", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
				Status: "ok", Verdict: "DONE", Start: atMs - 5000, End: atMs - 4000,
				TokensKnown: true, TokensIn: 0, TokensOut: 0, CostKnown: true, CostMicro: 0,
			},
			"w2": {
				ID: "w2", Task: "T2", Role: "worker", Provider: "devin", Family: "devin", Model: "swe-2.1",
				Status: "ok", Verdict: "DONE", Start: atMs - 3000, End: atMs - 2000,
				TokensKnown: false, CostKnown: false,
			},
		},
		Changes: []book.Transition{
			{ID: "T1", Status: "done", At: atMs - 3500},
			{ID: "T2", Status: "stopped", At: atMs - 1500},
		},
	}

	rep, err := Compute(st, Window24h, atMs)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	wantJSON := `{
  "window": "24h",
  "at_ms": 1790000000000,
  "from_ms": 1789913600000,
  "summary": {
    "accepted_in_book": 0,
    "intermediate_workers_done": 1,
    "published": 0,
    "attributed_terminal": 2,
    "unattributed": 0,
    "done_first_pass": 1,
    "reworked": 1,
    "failed_without_rework": 0,
    "stopped": 1,
    "first_pass_rate": 0.5,
    "rework_rate": 0.5,
    "failed_without_rework_rate": 0,
    "stopped_rate": 0.5,
    "total_runs": 2,
    "known_token_runs": 1,
    "known_cost_runs": 1,
    "tokens_in": 0,
    "tokens_out": 0,
    "cost_micro": 0
  },
  "summary_24h": {
    "accepted_in_book": 0,
    "intermediate_workers_done": 1,
    "published": 0,
    "attributed_terminal": 2,
    "unattributed": 0,
    "done_first_pass": 1,
    "reworked": 1,
    "failed_without_rework": 0,
    "stopped": 1,
    "first_pass_rate": 0.5,
    "rework_rate": 0.5,
    "failed_without_rework_rate": 0,
    "stopped_rate": 0.5,
    "total_runs": 2,
    "known_token_runs": 1,
    "known_cost_runs": 1,
    "tokens_in": 0,
    "tokens_out": 0,
    "cost_micro": 0
  },
  "summary_7d": {
    "accepted_in_book": 0,
    "intermediate_workers_done": 1,
    "published": 0,
    "attributed_terminal": 2,
    "unattributed": 0,
    "done_first_pass": 1,
    "reworked": 1,
    "failed_without_rework": 0,
    "stopped": 1,
    "first_pass_rate": 0.5,
    "rework_rate": 0.5,
    "failed_without_rework_rate": 0,
    "stopped_rate": 0.5,
    "total_runs": 2,
    "known_token_runs": 1,
    "known_cost_runs": 1,
    "tokens_in": 0,
    "tokens_out": 0,
    "cost_micro": 0
  },
  "models": [
    {
      "provider": "agy",
      "family": "google",
      "model": "gemini-4-neon",
      "worker": {
        "attributed_terminal": 1,
        "done_first_pass": 1,
        "reworked": 0,
        "failed_without_rework": 0,
        "stopped": 0,
        "first_pass_rate": 1,
        "rework_rate": 0,
        "failed_without_rework_rate": 0,
        "stopped_rate": 0,
        "total_runs": 1,
        "known_token_runs": 1,
        "known_cost_runs": 1,
        "tokens_in": 0,
        "tokens_out": 0,
        "cost_micro": 0
      },
      "critic": {
        "total_runs": 0,
        "ok_runs": 0,
        "approve_count": 0,
        "request_changes_count": 0,
        "deadlock_count": 0,
        "error_runs": 0,
        "approve_rate": null,
        "request_changes_rate": null,
        "deadlock_rate": null,
        "error_rate": null,
        "known_token_runs": 0,
        "known_cost_runs": 0,
        "tokens_in": null,
        "tokens_out": null,
        "cost_micro": null
      },
      "spec_critic": {
        "total_runs": 0,
        "ok_runs": 0,
        "approve_count": 0,
        "request_changes_count": 0,
        "deadlock_count": 0,
        "error_runs": 0,
        "approve_rate": null,
        "request_changes_rate": null,
        "deadlock_rate": null,
        "error_rate": null,
        "known_token_runs": 0,
        "known_cost_runs": 0,
        "tokens_in": null,
        "tokens_out": null,
        "cost_micro": null
      },
      "arbiter": {
        "total_runs": 0,
        "ok_runs": 0,
        "approve_count": 0,
        "request_changes_count": 0,
        "deadlock_count": 0,
        "error_runs": 0,
        "approve_rate": null,
        "request_changes_rate": null,
        "deadlock_rate": null,
        "error_rate": null,
        "known_token_runs": 0,
        "known_cost_runs": 0,
        "tokens_in": null,
        "tokens_out": null,
        "cost_micro": null
      }
    },
    {
      "provider": "devin",
      "family": "devin",
      "model": "swe-2.1",
      "worker": {
        "attributed_terminal": 1,
        "done_first_pass": 0,
        "reworked": 1,
        "failed_without_rework": 0,
        "stopped": 1,
        "first_pass_rate": 0,
        "rework_rate": 1,
        "failed_without_rework_rate": 0,
        "stopped_rate": 1,
        "total_runs": 1,
        "known_token_runs": 0,
        "known_cost_runs": 0,
        "tokens_in": null,
        "tokens_out": null,
        "cost_micro": null
      },
      "critic": {
        "total_runs": 0,
        "ok_runs": 0,
        "approve_count": 0,
        "request_changes_count": 0,
        "deadlock_count": 0,
        "error_runs": 0,
        "approve_rate": null,
        "request_changes_rate": null,
        "deadlock_rate": null,
        "error_rate": null,
        "known_token_runs": 0,
        "known_cost_runs": 0,
        "tokens_in": null,
        "tokens_out": null,
        "cost_micro": null
      },
      "spec_critic": {
        "total_runs": 0,
        "ok_runs": 0,
        "approve_count": 0,
        "request_changes_count": 0,
        "deadlock_count": 0,
        "error_runs": 0,
        "approve_rate": null,
        "request_changes_rate": null,
        "deadlock_rate": null,
        "error_rate": null,
        "known_token_runs": 0,
        "known_cost_runs": 0,
        "tokens_in": null,
        "tokens_out": null,
        "cost_micro": null
      },
      "arbiter": {
        "total_runs": 0,
        "ok_runs": 0,
        "approve_count": 0,
        "request_changes_count": 0,
        "deadlock_count": 0,
        "error_runs": 0,
        "approve_rate": null,
        "request_changes_rate": null,
        "deadlock_rate": null,
        "error_rate": null,
        "known_token_runs": 0,
        "known_cost_runs": 0,
        "tokens_in": null,
        "tokens_out": null,
        "cost_micro": null
      }
    }
  ]
}`
	// Preserve the legacy golden values. Missing cache/charge in this
	// fixture must still round-trip as unknown in the additive schema.
	var want Report
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatal(err)
	}
	code := FinOpsBucket{Telemetry: want.Summary.Telemetry}
	for _, row := range want.Models {
		code.Groups = append(code.Groups, UsageGroup{
			Dimensions: Dimensions{Provider: row.Provider, Family: row.Family, Model: row.Model},
			Telemetry:  row.Worker.Telemetry,
		})
	}
	want.FinOps = FinOps{Code: code, Track: FinOpsBucket{Groups: []UsageGroup{}}, Combined: code,
		Series: []SeriesPoint{{AtMs: 1789999200000, Telemetry: code.Telemetry}}}
	wantBytes, err := json.MarshalIndent(want, "", "  ")
	if err != nil || !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("golden JSON mismatch (%v):\n--- GOT ---\n%s\n--- WANT ---\n%s", err, gotBytes, wantBytes)
	}
}

func TestFirstPassAuthorshipRequiresVerdictDone(t *testing.T) {
	atMs := int64(1_790_000_000_000)
	st := book.State{
		Tasks: map[string]book.Task{
			// T_B_DONE: earlier Status="ok" runs with Verdict!="DONE" by model A must be ignored;
			// later Status="ok" + Verdict="DONE" run by model B receives authorship.
			"T_B_DONE": {ID: "T_B_DONE", Project: "p1", Role: "worker", Status: "done", Rework: 0},
			// T_UNATTR_FAIL: only Status="ok" + Verdict="ERROR" worker run -> unattributed.
			"T_UNATTR_FAIL": {ID: "T_UNATTR_FAIL", Project: "p1", Role: "worker", Status: "failed", Rework: 0},
			// T_UNATTR_DONE: only Status="ok" + Verdict="" worker run -> unattributed.
			"T_UNATTR_DONE": {ID: "T_UNATTR_DONE", Project: "p1", Role: "worker", Status: "done", Rework: 0},
		},
		Runs: map[string]book.Run{
			"r_a_err": {
				ID: "r_a_err", Task: "T_B_DONE", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "ok", Verdict: "ERROR", Start: atMs - 9000, End: atMs - 8000,
			},
			"r_a_empty": {
				ID: "r_a_empty", Task: "T_B_DONE", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "ok", Verdict: "", Start: atMs - 7500, End: atMs - 7000,
			},
			"r_b_done": {
				ID: "r_b_done", Task: "T_B_DONE", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
				Status: "ok", Verdict: "DONE", Start: atMs - 6000, End: atMs - 5000,
			},
			"r_only_ok_err": {
				ID: "r_only_ok_err", Task: "T_UNATTR_FAIL", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "ok", Verdict: "ERROR", Start: atMs - 4500, End: atMs - 4000,
			},
			"r_only_ok_empty": {
				ID: "r_only_ok_empty", Task: "T_UNATTR_DONE", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "ok", Verdict: "", Start: atMs - 3500, End: atMs - 3000,
			},
		},
		Changes: []book.Transition{
			{ID: "T_B_DONE", Status: "done", At: atMs - 4900},
			{ID: "T_UNATTR_FAIL", Status: "failed", At: atMs - 3900},
			{ID: "T_UNATTR_DONE", Status: "done", At: atMs - 2900},
		},
	}

	rep, err := Compute(st, Window24h, atMs)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary.AttributedTerminal != 1 || rep.Summary.Unattributed != 2 {
		t.Fatalf("summary attributed/unattributed = (%d, %d), want (1, 2)",
			rep.Summary.AttributedTerminal, rep.Summary.Unattributed)
	}
	if rep.Summary.DoneFirstPass != 1 || rep.Summary.FailedWithoutRework != 0 || rep.Summary.Reworked != 0 || rep.Summary.Stopped != 0 {
		t.Fatalf("summary outcomes = %+v, want only T_B_DONE done_first_pass=1", rep.Summary)
	}
	assertFloatPtr(t, "summary.first_pass_rate", rep.Summary.FirstPassRate, 1.0)
	if rep.Summary.TotalRuns != 5 {
		t.Fatalf("summary.total_runs = %d, want 5", rep.Summary.TotalRuns)
	}

	if len(rep.Models) != 2 {
		t.Fatalf("got %d models, want 2 (%+v)", len(rep.Models), rep.Models)
	}
	// Model B (agy/gemini-4-neon) gets authorship of T_B_DONE.
	modelB := rep.Models[0]
	if modelB.Provider != "agy" || modelB.Model != "gemini-4-neon" {
		t.Fatalf("unexpected model[0]: %+v", modelB)
	}
	if modelB.Worker.AttributedTerminal != 1 || modelB.Worker.DoneFirstPass != 1 || modelB.Worker.TotalRuns != 1 {
		t.Fatalf("model B worker = %+v, want attributed=1 done_first_pass=1 total_runs=1", modelB.Worker)
	}
	assertFloatPtr(t, "modelB.first_pass_rate", modelB.Worker.FirstPassRate, 1.0)

	// Model A (codex/gpt-6.3-astra) had only Status="ok" non-"DONE" runs -> 0 attributed terminal tasks.
	modelA := rep.Models[1]
	if modelA.Provider != "codex" || modelA.Model != "gpt-6.3-astra" {
		t.Fatalf("unexpected model[1]: %+v", modelA)
	}
	if modelA.Worker.AttributedTerminal != 0 || modelA.Worker.DoneFirstPass != 0 || modelA.Worker.FailedWithoutRework != 0 || modelA.Worker.TotalRuns != 4 {
		t.Fatalf("model A worker = %+v, want attributed=0 total_runs=4", modelA.Worker)
	}
	assertFloatNil(t, "modelA.first_pass_rate", modelA.Worker.FirstPassRate)
	assertFloatNil(t, "modelA.failed_without_rework_rate", modelA.Worker.FailedWithoutReworkRate)
}

func TestWindowFlagAndCLI(t *testing.T) {
	// 1. Direct flag.Value contract: defaults to 7d, accepts single valid value,
	// rejects invalid values and any repeated --window flag fail-closed.
	var defWF WindowFlag
	if defWF.String() != "7d" || defWF.Window() != Window7d || defWF.Err() != nil {
		t.Fatalf("default WindowFlag = (str=%q win=%q err=%v), want (7d, 7d, nil)", defWF.String(), defWF.Window(), defWF.Err())
	}

	for _, tc := range []struct {
		name    string
		args    []string
		wantWin Window
		wantErr error
	}{
		{"omitted_defaults_7d", nil, Window7d, nil},
		{"single_24h", []string{"--window", "24h"}, Window24h, nil},
		{"single_7d", []string{"--window", "7d"}, Window7d, nil},
		{"single_30d", []string{"--window", "30d"}, Window30d, nil},
		{"single_all", []string{"--window", "all"}, WindowAll, nil},
		{"invalid_bogus", []string{"--window", "bogus"}, "", ErrInvalidWindow},
		{"invalid_empty", []string{"--window="}, "", ErrInvalidWindow},
		{"duplicate_bogus_then_valid", []string{"--window", "bogus", "--window", "7d"}, "", ErrInvalidWindow},
		{"duplicate_valid_then_bogus", []string{"--window", "7d", "--window", "bogus"}, "", ErrInvalidWindow},
		{"duplicate_distinct_valid", []string{"--window", "24h", "--window", "7d"}, "", ErrInvalidWindow},
		{"duplicate_identical_valid", []string{"--window", "7d", "--window", "7d"}, "", ErrInvalidWindow},
		{"duplicate_equals_syntax", []string{"--window=24h", "--window=all"}, "", ErrInvalidWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("scorecard", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			var wf WindowFlag
			fs.Var(&wf, "window", "lookback window")
			parseErr := fs.Parse(tc.args)
			if tc.wantErr != nil {
				if parseErr == nil {
					t.Fatalf("args=%v: expected parse error, got nil (win=%q)", tc.args, wf.Window())
				}
				if !errors.Is(wf.Err(), tc.wantErr) {
					t.Fatalf("args=%v: wf.Err()=%v, want %v", tc.args, wf.Err(), tc.wantErr)
				}
				return
			}
			if parseErr != nil || wf.Err() != nil {
				t.Fatalf("args=%v: unexpected err parse=%v wf=%v", tc.args, parseErr, wf.Err())
			}
			if wf.Window() != tc.wantWin || wf.String() != string(tc.wantWin) {
				t.Fatalf("args=%v: got win=%q str=%q, want %q", tc.args, wf.Window(), wf.String(), tc.wantWin)
			}
		})
	}

	// Direct Set calls after a failed first Set must also fail closed and never take the second value.
	var directWF WindowFlag
	if err := directWF.Set("bogus"); !errors.Is(err, ErrInvalidWindow) {
		t.Fatalf("directWF.Set(bogus) = %v, want ErrInvalidWindow", err)
	}
	if err := directWF.Set("7d"); !errors.Is(err, ErrInvalidWindow) {
		t.Fatalf("directWF.Set(7d) after bogus = %v, want ErrInvalidWindow", err)
	}
	if !errors.Is(directWF.Err(), ErrInvalidWindow) {
		t.Fatalf("directWF.Err() = %v, want ErrInvalidWindow", directWF.Err())
	}

	// 2. End-to-end RunCLI verification against a real 0600 Book.
	dir := filepath.Join(t.TempDir(), "priv")
	dbPath := filepath.Join(dir, "book.db")
	b, err := book.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	nowMs := time.Now().UTC().Truncate(time.Second).UnixMilli()
	if err := b.Change(nowMs-5000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "df", Name: "Darkfactory", Rank: 1, Slots: 2})
		x.Put(book.Task{ID: "T1", Project: "df", Role: "worker", Status: "done", Created: nowMs - 6000})
		x.Put(book.Run{
			ID: "w1", Task: "T1", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
			Status: "ok", Verdict: "DONE", Start: nowMs - 5500, End: nowMs - 5100,
			TokensKnown: true, TokensIn: 200, TokensOut: 50, CostKnown: true, CostMicro: 0,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Close()

	// Repeated --window flags must fail closed with ErrInvalidWindow.
	for _, badArgs := range [][]string{
		{"--book", dbPath, "--window", "bogus", "--window", "7d"},
		{"--book", dbPath, "--window", "24h", "--window", "7d"},
		{"--book", dbPath, "--window", "7d", "--window", "7d"},
		{"--book", dbPath, "--window", "bogus"},
		{"--book", dbPath, "--window="},
	} {
		var buf bytes.Buffer
		err := RunCLI(context.Background(), badArgs, "", &buf)
		if !errors.Is(err, ErrInvalidWindow) {
			t.Fatalf("RunCLI(%v) err = %v, want ErrInvalidWindow", badArgs, err)
		}
		if buf.Len() != 0 {
			t.Fatalf("RunCLI(%v) wrote output on error: %q", badArgs, buf.String())
		}
	}

	// Unsupported flags (--write) and positional arguments fail closed with SCORECARD_FLAGS.
	for _, badFlags := range [][]string{
		{"--book", dbPath, "--write"},
		{"--book", dbPath, "--window", "7d", "extra"},
		{"--book", dbPath, "--window"},
	} {
		var buf bytes.Buffer
		err := RunCLI(context.Background(), badFlags, "", &buf)
		if err == nil || !strings.Contains(err.Error(), "SCORECARD_FLAGS") {
			t.Fatalf("RunCLI(%v) err = %v, want SCORECARD_FLAGS", badFlags, err)
		}
	}

	// Help banner succeeds cleanly.
	var helpBuf bytes.Buffer
	if err := RunCLI(context.Background(), []string{"--help"}, "", &helpBuf); err != nil {
		t.Fatalf("RunCLI(--help) err = %v", err)
	}
	if !strings.Contains(helpBuf.String(), CLIUsage) {
		t.Fatalf("help output %q missing usage %q", helpBuf.String(), CLIUsage)
	}

	// Omitted --window defaults to 7d and emits valid canonical JSON.
	var jsonBuf bytes.Buffer
	if err := RunCLI(context.Background(), []string{"--book", dbPath, "--json"}, "", &jsonBuf); err != nil {
		t.Fatalf("RunCLI(--json) err = %v", err)
	}
	var rep Report
	if err := json.Unmarshal(jsonBuf.Bytes(), &rep); err != nil {
		t.Fatalf("decode CLI JSON: %v", err)
	}
	if rep.Window != Window7d || rep.Summary.TotalRuns != 1 || rep.Summary.AttributedTerminal != 1 {
		t.Fatalf("unexpected CLI JSON report: %+v", rep)
	}

	// Text mode with explicit valid --window=24h succeeds cleanly.
	var textBuf bytes.Buffer
	if err := RunCLI(context.Background(), []string{"--book", dbPath, "--window", "24h"}, "", &textBuf); err != nil {
		t.Fatalf("RunCLI(text 24h) err = %v", err)
	}
	if !strings.Contains(textBuf.String(), "window=24h") || !strings.Contains(textBuf.String(), "agy/gemini-4-neon") {
		t.Fatalf("unexpected CLI text output:\n%s", textBuf.String())
	}
}
