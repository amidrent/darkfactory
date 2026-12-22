package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/runtime"
	"df3/internal/usage"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func accountingAttempt(t *testing.T, mode string, bound, capMicro int) *attempt {
	t.Helper()
	root, base, b := setupProfileEnv(t, false)
	a := leaseAttempt(t, b, filepath.Join(root, "repo"), base)
	a.main = base
	a.BillingModes = map[string]string{key(agentB): mode}
	a.CallCosts = map[string]int{key(agentB): bound}
	a.CapMicro = capMicro
	return a
}

func measuredResult(j runtime.Job) runtime.Result {
	return runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE",
		TokensKnown: true, TokensIn: 125, TokensOut: 37, CacheKnown: true, CachedTokens: 70,
		CostKnown: true, CostMicro: 9, UsageSource: "tariff", RateVersion: "v1", TariffDigest: strings.Repeat("a", 64),
		ChargeKnown: true}
}

func checkMeasurement(t *testing.T, r book.Run, want runtime.Result) {
	t.Helper()
	if r.End == 0 || !r.ValidUsage() || r.TokensIn != want.TokensIn || r.TokensOut != want.TokensOut ||
		r.TokensKnown != want.TokensKnown || r.CacheKnown != want.CacheKnown || r.CachedTokens != want.CachedTokens ||
		r.CostKnown != want.CostKnown || r.CostMicro != want.CostMicro || r.UsageSource != want.UsageSource ||
		r.RateVersion != want.RateVersion || r.TariffDigest != want.TariffDigest ||
		r.ChargeKnown != want.ChargeKnown || r.ChargeMicro != want.ChargeMicro {
		t.Fatalf("closed measurement mismatch: run=%+v want=%+v", r, want)
	}
}

type interactiveLeaseCall struct {
	leaseCall
}

func (c interactiveLeaseCall) TerminalName(j runtime.Job) string {
	if j.Role == "check" || !j.Seat.Interactive() {
		return ""
	}
	return j.ID
}

func TestAccountingPrepaidAllocationDoesNotConsumeCap(t *testing.T) {
	a := accountingAttempt(t, "subscription", 0, 0)
	a.Adapter = leaseCall(func(_ context.Context, j runtime.Job) (runtime.Result, error) {
		if j.MaxCostMicro != 0 || j.Seat != agentB {
			t.Fatal("unexpected launch", j.MaxCostMicro, j.Seat)
		}
		return measuredResult(j), nil
	})
	for range 2 {
		r, out, _, err := a.call("worker", nil)
		if err != nil || r.Status != "ok" || r.Reserved != 0 || a.CapMicro != 0 {
			t.Fatal("prepaid allocation treated as spend", r, err)
		}
		checkMeasurement(t, dispatchState(t, a.B).Runs[r.ID], out)
	}
}

func TestAccountingMeteredReservations(t *testing.T) {
	for _, mode := range []string{"metered", ""} {
		t.Run("mode="+mode, func(t *testing.T) {
			a := accountingAttempt(t, mode, 10, 17)
			calls := 0
			a.Adapter = leaseCall(func(_ context.Context, j runtime.Job) (runtime.Result, error) {
				calls++
				s := dispatchState(t, a.B)
				if r := s.Runs[j.ID]; j.MaxCostMicro != 10 || r.Reserved != 10 || r.End != 0 || a.reserve(&book.Tx{State: s}, a.t, j) == nil {
					t.Fatal("full bound not held at launch", r)
				}
				if mode == "" {
					return runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE", CostKnown: true, CostMicro: 7}, nil
				}
				out := measuredResult(j)
				out.ChargeMicro = 7 // measured allocation is 9; spend is 7
				return out, nil
			})
			for range 2 {
				r, out, _, err := a.call("worker", nil)
				if err != nil || r.Status != "ok" || r.Reserved != 10 {
					t.Fatal("within cap", r, err)
				}
				checkMeasurement(t, dispatchState(t, a.B).Runs[r.ID], out)
			}
			_, _, _, err := a.call("worker", nil)
			if err != errCostCap || calls != 2 || len(dispatchState(t, a.B).Runs) != 2 || a.CapMicro != 17 {
				t.Fatal("over-cap attempt reached transport", calls, err)
			}
		})
	}
}

func TestAccountingReserveLegacyAndUnknown(t *testing.T) {
	task := book.Task{ID: "T", Request: "R"}
	j := runtime.Job{Role: "worker", Seat: agentB, MaxCostMicro: 4}
	e := Engine{Policy: Policy{BillingModes: map[string]string{key(agentB): "metered"}, CallCosts: map[string]int{key(agentB): 4}, CapMicro: 10}}
	x := &book.Tx{State: book.State{Tasks: map[string]book.Task{"T": task, "other": {Request: "other"}}, Runs: map[string]book.Run{
		"legacy": {Task: "T", Status: "ok", End: 1, CostMicro: 2, Reserved: 8},
		"failed": {Task: "T", Status: "fail", End: 1, ChargeKnown: true, ChargeMicro: 1, Reserved: 4},
		"other":  {Task: "other", Reserved: math.MaxInt},
	}}}
	if err := e.reserve(x, task, j); err != nil {
		t.Fatal("legacy cost + full failed bound + new bound should fit exactly", err)
	}
	for _, r := range []book.Run{
		{Reserved: 1, Status: "running"},
		{Reserved: 1, Status: "ok", End: 1},
		{ChargeKnown: true, ChargeMicro: math.MaxInt, Status: "ok", End: 1},
	} {
		r.Task = task.ID
		x.Runs["more"] = r
		if e.reserve(x, task, j) != errCostCap {
			t.Fatal("unaccounted liability", r)
		}
	}
	delete(x.Runs, "more")
	for _, bound := range []int{-1, 0, 1} {
		j.MaxCostMicro = bound
		if e.reserve(x, task, j) != errCostCap {
			t.Fatal("job overrode enrolled bound", bound)
		}
	}
	e.CallCosts = nil
	j.MaxCostMicro = 0
	if e.reserve(x, task, j) != errCostCap {
		t.Fatal("missing metered ceiling permitted")
	}
	e.Adapter = runtime.Gateway{Dir: t.TempDir(), Interactive: &runtime.Interactive{}}
	j.ID, j.Seat = "job", piFlashSeat
	if e.reserve(x, task, j) != errCostCap {
		t.Fatal("paid native seat implicitly became free")
	}
	e.BillingModes[key(piFlashSeat)] = "subscription"
	if err := e.reserve(x, task, j); err != nil {
		t.Fatal("explicit prepaid interactive seat refused", err)
	}
}

func TestAccountingCostCapStopsTaskWithMeasurements(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		bound      int
		adjust     func(*runtime.Result)
	}{
		{"zero_cap_charge", "subscription", 0, func(r *runtime.Result) { r.ChargeMicro = 1 }},
		{"zero_cap_bill", "subscription", 0, func(r *runtime.Result) { r.UsageSource, r.RateVersion, r.TariffDigest = "provider", "", "" }},
		{"unverified_subscription_non_interactive", "subscription", 0, func(r *runtime.Result) { r.ChargeKnown = false }},
		{"metered_missing", "metered", 10, func(r *runtime.Result) { r.ChargeKnown = false }},
		{"metered_overrun", "metered", 10, func(r *runtime.Result) { r.ChargeMicro, r.Verdict = 11, "LIMIT" }},
		{"legacy_unknown", "", 10, func(r *runtime.Result) { r.ChargeKnown = false }},
		{"legacy_zero", "", 0, func(r *runtime.Result) { r.ChargeMicro = 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, base, b := setupProfileEnv(t, false)
			e := makeProfileEngine(root, base, b, &profileHarness{}, false)
			if tc.mode != "" {
				e.BillingModes = map[string]string{key(agentB): tc.mode}
			}
			e.CallCosts = map[string]int{key(agentB): tc.bound}
			e.CapMicro = tc.bound
			var want runtime.Result
			e.Adapter = leaseCall(func(_ context.Context, j runtime.Job) (runtime.Result, error) {
				want = measuredResult(j)
				tc.adjust(&want)
				return want, nil
			})
			if err := b.Change(0, "request", func(x *book.Tx) error {
				_, err := x.IntakeWithProfile(e.Project, "Accounting", "Done", "", book.ProfileQuick, 2)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			s := dispatchState(t, b)
			r, q := s.Runs[want.ID], s.Questions["Q1"]
			if len(s.Runs) != 1 || r.Status != "fail" || r.Exit == 0 || !strings.HasPrefix(r.Error, "COST_CAP") ||
				s.Tasks[r.Task].Status != "waiting_owner" || q.Kind != "red_stop" || !strings.HasPrefix(q.Text, "COST_CAP") ||
				s.Leases[r.Task].Token != "" || len(s.Proofs) != 0 || e.CapMicro != tc.bound {
				t.Fatalf("budget failure not stopped: runs=%+v question=%+v", s.Runs, q)
			}
			checkMeasurement(t, r, want)
		})
	}
}

func TestAccountingCostStopCannotBeDowngraded(t *testing.T) {
	t.Run("optional_simplify", func(t *testing.T) {
		h := newSimplifyRig(t)
		h.onFinder = func(j runtime.Job, r *runtime.Result) {
			r.ChargeKnown, r.ChargeMicro = true, j.MaxCostMicro+1
		}
		h.run("T01")
		s := h.state()
		if h.finder.ID == "" || h.apply.ID != "" || h.mainSHA() != h.base || len(s.Proofs) != 0 ||
			s.Tasks["T01"].Status != "waiting_owner" || !strings.HasPrefix(s.Questions["Q1"].Text, "COST_CAP") {
			t.Fatalf("optional skip bypassed budget stop: task=%+v questions=%+v", s.Tasks["T01"], s.Questions)
		}
	})
	t.Run("cancelled_sibling", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		seedPostCutoverDualTask(t, root, base, b, book.Task{Profile: book.ProfileFeature, Role: "worker",
			Release: "unverified", RequireSpecReview: true, Title: "Budget during review"})
		h := &dualHarness{block5AUntilCtx: true, specBlocked: make(chan struct{}),
			criticVerdict: "REQUEST_CHANGES", criticFinding: "P1 missing check"}
		var want runtime.Result
		e := makeDualEngine(root, base, b, leaseCall(func(ctx context.Context, j runtime.Job) (runtime.Result, error) {
			r, err := h.Call(ctx, j)
			if j.Role == "spec_critic" {
				want = measuredResult(j)
				want.ChargeMicro = j.MaxCostMicro + 1
				return want, err
			}
			return r, err
		}), false)
		if err := e.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		s := dispatchState(t, b)
		if !h.specCanceled || s.Tasks["T01"].Status != "waiting_owner" || !strings.HasPrefix(s.Questions["Q1"].Text, "COST_CAP") {
			t.Fatalf("rework bypassed sibling budget stop: task=%+v questions=%+v", s.Tasks["T01"], s.Questions)
		}
		checkMeasurement(t, s.Runs[want.ID], want)
	})
}

func TestAccountingRechecksAggregateAtClose(t *testing.T) {
	a := accountingAttempt(t, "metered", 10, 10)
	var want runtime.Result
	a.Adapter = leaseCall(func(_ context.Context, j runtime.Job) (runtime.Result, error) {
		// Another receipt incurs an unexpected liability after our reservation.
		leaseChange(t, a.B, func(x *book.Tx) {
			x.Put(book.Run{ID: "other", Task: j.Task, Status: "fail", End: x.At, ChargeKnown: true, ChargeMicro: 2})
		})
		want = measuredResult(j)
		want.ChargeMicro = 9
		return want, nil
	})
	r, _, _, err := a.call("worker", nil)
	if err != errCostCap || r.Status != "fail" || a.CapMicro != 10 {
		t.Fatal("concurrent overrun ignored", r, err)
	}
	checkMeasurement(t, dispatchState(t, a.B).Runs[r.ID], want)
}

func TestAccountingFailedAndCancelledWork(t *testing.T) {
	for _, tc := range []struct{ role, verdict, status string }{
		{"worker", "ERROR", "fail"}, {"worker", "TIMEOUT", "timeout"}, {"worker", "bad_sha", "fail"},
		{"critic", "ERROR", "fail"}, {"critic", "cancel", "fail"},
	} {
		t.Run(tc.role+"/"+tc.verdict, func(t *testing.T) {
			a := accountingAttempt(t, "subscription", 0, 0)
			ctx, cancel := context.WithCancel(a.ctx)
			defer cancel()
			var want runtime.Result
			a.Adapter = leaseCall(func(_ context.Context, j runtime.Job) (runtime.Result, error) {
				want = measuredResult(j)
				switch tc.verdict {
				case "cancel":
					cancel()
					return want, ctx.Err()
				case "bad_sha":
					want.SHA = "invalid"
				default:
					want.Verdict = tc.verdict
				}
				return want, nil
			})
			r, _, _, err := a.callWithOpts(ctx, callOpts{role: tc.role, diff: "change", hardExcept: []string{agentA.Family}})
			if err == nil || err == errCostCap || r.Status != tc.status || tc.verdict == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatal("wrong work outcome", r, err)
			}
			checkMeasurement(t, dispatchState(t, a.B).Runs[r.ID], want)
		})
	}
}

func TestAccountingMalformedOrUnbound(t *testing.T) {
	e := Engine{Policy: Policy{BillingModes: map[string]string{key(agentB): "subscription"}}}
	for name, corrupt := range map[string]func(*runtime.Result){
		"negative":        func(r *runtime.Result) { r.TokensOut = -1 },
		"cache":           func(r *runtime.Result) { r.CachedTokens = r.TokensIn + 1 },
		"cache_presence":  func(r *runtime.Result) { r.CacheKnown = false },
		"token_presence":  func(r *runtime.Result) { r.TokensKnown = false },
		"cost_presence":   func(r *runtime.Result) { r.CostKnown = false },
		"digest":          func(r *runtime.Result) { r.TariffDigest = "invalid" },
		"charge":          func(r *runtime.Result) { r.ChargeMicro = -1 },
		"charge_presence": func(r *runtime.Result) { r.ChargeKnown, r.ChargeMicro = false, 1 },
		"wrong_id":        func(r *runtime.Result) { r.ID = "different" },
	} {
		t.Run(name, func(t *testing.T) {
			r := book.Run{ID: "test", Provider: agentB.Provider, Model: agentB.Model}
			before := r
			out := measuredResult(runtime.Job{ID: r.ID})
			corrupt(&out)
			if err := e.account(&r, out); err != errCostCap || !r.ValidUsage() || name == "wrong_id" && r != before {
				t.Fatalf("malformed receipt granted spend or corrupted Book: %+v err=%v", r, err)
			}
			if strings.HasPrefix(name, "charge") && (!r.CostKnown || !r.CacheKnown || r.ChargeKnown || r.ChargeMicro != 0) {
				t.Fatal("malformed charge erased measurements", r)
			}
		})
	}
}

func TestAccountingInteractiveSubscriptionReceipts(t *testing.T) {
	t.Run("tariff_receipt_completes_without_spend", func(t *testing.T) {
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = measuredResult(j)
			want.ChargeKnown, want.ChargeMicro = false, 0
			want.CostKnown, want.CostMicro, want.UsageSource = true, 1500, "tariff"
			want.RateVersion, want.TariffDigest = "v1", strings.Repeat("a", 64)
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != nil || r.Status != "ok" || r.Reserved != 0 || a.CapMicro != 0 {
			t.Fatalf("interactive subscription receipt rejected: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		want.ChargeKnown, want.ChargeMicro = true, 0
		checkMeasurement(t, closed, want)
	})
	t.Run("unknown_gap_completes_without_spend", func(t *testing.T) {
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE", UsageSource: "unknown"}
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != nil || r.Status != "ok" || a.CapMicro != 0 {
			t.Fatalf("interactive subscription usage gap rejected: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		want.ChargeKnown, want.ChargeMicro = true, 0
		checkMeasurement(t, closed, want)
	})
	t.Run("provider_billed_receipt_stops_cost_cap", func(t *testing.T) {
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = measuredResult(j)
			want.ChargeKnown, want.ChargeMicro = false, 0
			want.CostKnown, want.CostMicro, want.UsageSource = true, 50, "provider"
			want.RateVersion, want.TariffDigest = "", ""
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != errCostCap {
			t.Fatalf("provider-billed interactive subscription not stopped: run=%+v err=%v", r, err)
		}
		s := dispatchState(t, a.B)
		closed := s.Runs[r.ID]
		if closed.Status != "fail" || !strings.HasPrefix(closed.Error, "COST_CAP") || a.CapMicro != 0 {
			t.Fatalf("provider-billed receipt bypassed COST_CAP: run=%+v", closed)
		}
		checkMeasurement(t, closed, want)
	})
	t.Run("unclassified_positive_cost_stops_with_measurement", func(t *testing.T) {
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = measuredResult(j)
			want.ChargeKnown, want.ChargeMicro = false, 0
			want.CostKnown, want.CostMicro = true, 7
			want.UsageSource, want.RateVersion, want.TariffDigest = "", "", ""
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != errCostCap {
			t.Fatalf("unclassified positive cost not stopped: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		if closed.Status != "fail" || !strings.HasPrefix(closed.Error, "COST_CAP") || a.CapMicro != 0 {
			t.Fatalf("unclassified positive cost bypassed COST_CAP: run=%+v", closed)
		}
		// Tokens and cache were measured and remain on the closed run; the
		// unclassified known cost itself is not valid Book usage provenance.
		want.CostKnown, want.CostMicro = false, 0
		checkMeasurement(t, closed, want)
	})
	t.Run("submicro_provider_bill_stops_cost_cap", func(t *testing.T) {
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = measuredResult(j)
			want.ChargeKnown, want.ChargeMicro = false, 0
			want.CostKnown, want.CostMicro = true, 0
			want.UsageSource, want.RateVersion, want.TariffDigest = "provider", "", ""
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != errCostCap {
			t.Fatalf("sub-micro provider bill not stopped: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		if closed.Status != "fail" || !strings.HasPrefix(closed.Error, "COST_CAP") || a.CapMicro != 0 {
			t.Fatalf("sub-micro provider bill bypassed COST_CAP: run=%+v", closed)
		}
		checkMeasurement(t, closed, want)
	})
	t.Run("provider_billed_zero_rounded_stops_cost_cap", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			chargeKnown bool
		}{
			{"absent_charge", false},
			{"known_zero_charge", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a := accountingAttempt(t, "subscription", 0, 0)
				var want runtime.Result
				a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
					want = measuredResult(j)
					want.ChargeKnown, want.ChargeMicro = tc.chargeKnown, 0
					want.CostKnown, want.CostMicro, want.UsageSource = true, 0, "provider"
					want.RateVersion, want.TariffDigest = "", ""
					return want, nil
				}}
				r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
				if err != errCostCap {
					t.Fatalf("zero-rounded provider bill not stopped: run=%+v err=%v", r, err)
				}
				closed := dispatchState(t, a.B).Runs[r.ID]
				if closed.Status != "fail" || !strings.HasPrefix(closed.Error, "COST_CAP") || a.CapMicro != 0 {
					t.Fatalf("zero-rounded provider bill bypassed COST_CAP: run=%+v", closed)
				}
				checkMeasurement(t, closed, want)
			})
		}
	})
	t.Run("untrusted_downgraded_receipt_stops_cost_cap", func(t *testing.T) {
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE", Warning: usage.ErrUntrusted.Error()}
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != errCostCap {
			t.Fatalf("untrusted downgraded receipt not stopped: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		if closed.Status != "fail" || !strings.HasPrefix(closed.Error, "COST_CAP") || a.CapMicro != 0 {
			t.Fatalf("untrusted downgraded receipt bypassed COST_CAP: run=%+v", closed)
		}
		checkMeasurement(t, closed, want)
	})
	t.Run("untrusted_warning_with_tariff_stops_cost_cap", func(t *testing.T) {
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = measuredResult(j)
			want.ChargeKnown, want.ChargeMicro = false, 0
			want.Warning = usage.ErrUntrusted.Error()
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != errCostCap {
			t.Fatalf("untrusted warning not stopped: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		if closed.Status != "fail" || !strings.HasPrefix(closed.Error, "COST_CAP") || a.CapMicro != 0 {
			t.Fatalf("untrusted warning bypassed COST_CAP: run=%+v", closed)
		}
		checkMeasurement(t, closed, want)
	})
	t.Run("bare_unknown_usage_source_stops_cost_cap", func(t *testing.T) {
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = measuredResult(j)
			want.ChargeKnown, want.ChargeMicro = false, 0
			want.CostKnown, want.CostMicro = false, 0
			want.UsageSource, want.RateVersion, want.TariffDigest = "", "", ""
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != errCostCap {
			t.Fatalf("bare usage source not stopped: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		if closed.Status != "fail" || !strings.HasPrefix(closed.Error, "COST_CAP") || a.CapMicro != 0 {
			t.Fatalf("bare usage source bypassed COST_CAP: run=%+v", closed)
		}
		checkMeasurement(t, closed, want)
	})
	t.Run("pty1_nonce_tariff_receipt_completes_without_spend", func(t *testing.T) {
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = measuredResult(j)
			want.Nonce = "pty1:nonce-job:" + strings.Repeat("b", 64)
			want.ChargeKnown, want.ChargeMicro = false, 0
			want.CostKnown, want.CostMicro, want.UsageSource = true, 1500, "tariff"
			want.RateVersion, want.TariffDigest = "v1", strings.Repeat("a", 64)
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != nil || r.Status != "ok" || r.Reserved != 0 || a.CapMicro != 0 {
			t.Fatalf("pty1 interactive subscription receipt rejected: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		want.ChargeKnown, want.ChargeMicro = true, 0
		checkMeasurement(t, closed, want)
	})
	t.Run("pty1_uncollected_collector_disabled_completes_without_spend", func(t *testing.T) {
		t.Setenv("DF_USAGE_DIR", "")
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = runtime.Result{
				ID:      j.ID,
				SHA:     j.SHA,
				Verdict: "DONE",
				Nonce:   "pty1:nonce-job:" + strings.Repeat("c", 64),
			}
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != nil || r.Status != "ok" || r.Reserved != 0 || a.CapMicro != 0 {
			t.Fatalf("uncollected pty1 subscription receipt rejected with DF_USAGE_DIR empty: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		want.ChargeKnown, want.ChargeMicro = true, 0
		checkMeasurement(t, closed, want)
	})
	t.Run("pty1_uncollected_collector_enabled_stops_cost_cap", func(t *testing.T) {
		t.Setenv("DF_USAGE_DIR", t.TempDir())
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = runtime.Result{
				ID:      j.ID,
				SHA:     j.SHA,
				Verdict: "DONE",
				Nonce:   "pty1:nonce-job:" + strings.Repeat("d", 64),
			}
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != errCostCap {
			t.Fatalf("uncollected pty1 receipt not stopped when DF_USAGE_DIR set: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		if closed.Status != "fail" || !strings.HasPrefix(closed.Error, "COST_CAP") || a.CapMicro != 0 {
			t.Fatalf("uncollected pty1 receipt bypassed COST_CAP when DF_USAGE_DIR set: run=%+v", closed)
		}
		checkMeasurement(t, closed, want)
	})
	t.Run("non_pty1_empty_usage_stops_cost_cap", func(t *testing.T) {
		t.Setenv("DF_USAGE_DIR", "")
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			want = runtime.Result{
				ID:      j.ID,
				SHA:     j.SHA,
				Verdict: "DONE",
				Nonce:   "nonce-legacy",
			}
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != errCostCap {
			t.Fatalf("non-pty1 empty receipt not stopped: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		if closed.Status != "fail" || !strings.HasPrefix(closed.Error, "COST_CAP") || a.CapMicro != 0 {
			t.Fatalf("non-pty1 empty receipt bypassed COST_CAP: run=%+v", closed)
		}
		checkMeasurement(t, closed, want)
	})
	t.Run("pty1_unsealed_json_roundtrip_stops_cost_cap", func(t *testing.T) {
		a := accountingAttempt(t, "subscription", 0, 0)
		var want runtime.Result
		a.Adapter = interactiveLeaseCall{leaseCall: func(_ context.Context, j runtime.Job) (runtime.Result, error) {
			raw := measuredResult(j)
			raw.Nonce = "pty1:nonce-job:" + strings.Repeat("b", 64)
			raw.ChargeKnown, raw.ChargeMicro = false, 0
			raw.CostKnown, raw.CostMicro, raw.UsageSource = true, 1500, "tariff"
			raw.RateVersion, raw.TariffDigest = "v1", strings.Repeat("a", 64)
			data, err := json.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &want); err != nil {
				t.Fatal(err)
			}
			return want, nil
		}}
		r, _, _, err := a.callWithOpts(t.Context(), callOpts{role: "worker", diff: "change"})
		if err != errCostCap {
			t.Fatalf("unsealed pty1 receipt not stopped: run=%+v err=%v", r, err)
		}
		closed := dispatchState(t, a.B).Runs[r.ID]
		if closed.Status != "fail" || !strings.HasPrefix(closed.Error, "COST_CAP") || a.CapMicro != 0 {
			t.Fatalf("unsealed pty1 receipt bypassed COST_CAP: run=%+v", closed)
		}
		checkMeasurement(t, closed, want)
	})
	t.Run("non_interactive_subscription_still_stops", func(t *testing.T) {
		apiSeat := runtime.Seat{Provider: "api", Family: "openai", Model: "gpt-6.3-astra"}
		e := Engine{
			Policy: Policy{
				Seats:        []runtime.Seat{apiSeat},
				BillingModes: map[string]string{key(apiSeat): "subscription"},
			},
			Adapter: interactiveLeaseCall{leaseCall: func(context.Context, runtime.Job) (runtime.Result, error) {
				return runtime.Result{}, nil
			}},
		}
		r := book.Run{ID: "job", Provider: apiSeat.Provider, Model: apiSeat.Model, Role: "worker"}
		out := measuredResult(runtime.Job{ID: r.ID})
		out.ChargeKnown, out.ChargeMicro = false, 0
		if err := e.account(&r, out); err != errCostCap {
			t.Fatalf("non-interactive subscription accepted unflagged charge: err=%v run=%+v", err, r)
		}
		if !r.ValidUsage() || !r.CostKnown || r.CostMicro != out.CostMicro || r.ChargeKnown || r.ChargeMicro != 0 {
			t.Fatalf("non-interactive COST_CAP lost measured allocation: %+v", r)
		}
	})
}

func missingHCHome(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "hc"), []byte("#!/bin/sh\nprintf '{\"error\":{\"kind\":\"not_found\"}}\\n'\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
}

func writeReconcileTicket(t *testing.T, spool, runID, nonce string, terminal bool) {
	t.Helper()
	ticket := map[string]any{"Job": map[string]any{"ID": runID}, "Nonce": nonce}
	if terminal {
		ticket["Terminal"] = map[string]any{"Machine": "cloud-worker", "Dir": spool, "Tab": "tab-" + runID,
			"Root": spool, "Mode": "interactive", "Argv": []string{"true"}, "Created": time.Now().UnixMilli()}
	}
	data, err := json.Marshal(ticket)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Atomic(filepath.Join(spool, runID), data); err != nil {
		t.Fatal(err)
	}
}

func writeReconcileResult(t *testing.T, spool, runID string, out runtime.Result) {
	t.Helper()
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Atomic(filepath.Join(spool, runID+".result"), data); err != nil {
		t.Fatal(err)
	}
}

func TestAccountingReconcileInteractiveSubscriptionReceipt(t *testing.T) {
	missingHCHome(t)
	d := t.TempDir()
	b := leaseBook(t, d)
	now := time.Now()
	e := Engine{B: b, Adapter: runtime.Gateway{Dir: d, Interactive: &runtime.Interactive{}}, leaseClock: func() time.Time { return now },
		Policy: Policy{Project: "demo", Seats: []runtime.Seat{agentB, agentA},
			BillingModes: map[string]string{key(agentB): "subscription"}}}
	sha := strings.Repeat("a", 40)
	leaseChange(t, b, func(x *book.Tx) {
		x.Put(book.Task{ID: "T", Request: "R", Project: e.Project, Status: "running", SHA: sha, Worktree: d})
		x.Put(book.Run{ID: "job", Task: "T", Role: "worker", Start: x.At, Status: "running", Provider: agentB.Provider, Model: agentB.Model, Family: agentB.Family, Tab: "tab-job"})
		x.Put(book.Lease{ID: "T", Project: e.Project, Token: "grant", Run: "job", Runs: []string{"job"}, Until: 1})
	})
	out := measuredResult(runtime.Job{ID: "job", SHA: sha})
	out.Nonce = "nonce-job"
	out.ChargeKnown, out.ChargeMicro = false, 0
	out.CostKnown, out.CostMicro, out.UsageSource = true, 1500, "tariff"
	out.RateVersion, out.TariffDigest = "v1", strings.Repeat("a", 64)
	writeReconcileTicket(t, d, "job", out.Nonce, true)
	writeReconcileResult(t, d, "job", out)
	for range 2 {
		if err := e.Reconcile(d); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	s := dispatchState(t, b)
	r := s.Runs["job"]
	if r.End == 0 || r.Status != "stopped" || s.Leases["T"].Token != "" ||
		strings.HasPrefix(r.Error, "COST_CAP") || strings.HasPrefix(s.Questions["Q1"].Text, "COST_CAP") {
		t.Fatalf("interactive subscription receipt failed during reconcile: run=%+v question=%+v", r, s.Questions["Q1"])
	}
	want := out
	want.ChargeKnown, want.ChargeMicro = true, 0
	checkMeasurement(t, r, want)
}

func TestAccountingReconcileSubscriptionTabEvidence(t *testing.T) {
	sha := strings.Repeat("a", 40)
	setup := func(t *testing.T, tab string) (string, *book.Book, *Engine, time.Time) {
		t.Helper()
		missingHCHome(t)
		d := t.TempDir()
		b := leaseBook(t, d)
		now := time.Now()
		e := &Engine{B: b, Adapter: runtime.Gateway{Dir: d, Interactive: &runtime.Interactive{}}, leaseClock: func() time.Time { return now },
			Policy: Policy{Project: "demo", Seats: []runtime.Seat{agentB, agentA},
				BillingModes: map[string]string{key(agentB): "subscription"}}}
		leaseChange(t, b, func(x *book.Tx) {
			x.Put(book.Task{ID: "T", Request: "R", Project: e.Project, Status: "running", SHA: sha, Worktree: d})
			x.Put(book.Run{ID: "job", Task: "T", Role: "worker", Start: x.At, Status: "running", Provider: agentB.Provider, Model: agentB.Model, Family: agentB.Family, Tab: tab})
			x.Put(book.Lease{ID: "T", Project: e.Project, Token: "grant", Run: "job", Runs: []string{"job"}, Until: 1})
		})
		return d, b, e, now
	}
	t.Run("batch_run_with_interactive_adapter_stops", func(t *testing.T) {
		d, b, e, now := setup(t, "")
		out := measuredResult(runtime.Job{ID: "job", SHA: sha})
		out.Nonce = "nonce-job"
		out.ChargeKnown, out.ChargeMicro = false, 0
		out.CostKnown, out.CostMicro, out.UsageSource = true, 1500, "tariff"
		out.RateVersion, out.TariffDigest = "v1", strings.Repeat("a", 64)
		writeReconcileTicket(t, d, "job", out.Nonce, false)
		writeReconcileResult(t, d, "job", out)
		for range 2 {
			if err := e.Reconcile(d); err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Minute)
			e.leaseClock = func() time.Time { return now }
		}
		s := dispatchState(t, b)
		r := s.Runs["job"]
		if r.End == 0 || r.Status != "stopped" || !strings.HasPrefix(r.Error, "COST_CAP") ||
			!strings.HasPrefix(s.Questions["Q1"].Text, "COST_CAP") {
			t.Fatalf("batch run recovered with interactive adapter bypassed COST_CAP: run=%+v question=%+v", r, s.Questions["Q1"])
		}
		checkMeasurement(t, r, out)
	})
	t.Run("untrusted_receipt_roundtrip_stops", func(t *testing.T) {
		d, b, e, now := setup(t, "tab-job")
		out := runtime.Result{ID: "job", SHA: sha, Verdict: "DONE", Nonce: "nonce-job", Warning: usage.ErrUntrusted.Error()}
		writeReconcileTicket(t, d, "job", out.Nonce, true)
		writeReconcileResult(t, d, "job", out)
		for range 2 {
			if err := e.Reconcile(d); err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Minute)
			e.leaseClock = func() time.Time { return now }
		}
		s := dispatchState(t, b)
		r := s.Runs["job"]
		if r.End == 0 || r.Status != "stopped" || !strings.HasPrefix(r.Error, "COST_CAP") ||
			!strings.HasPrefix(s.Questions["Q1"].Text, "COST_CAP") {
			t.Fatalf("untrusted reconcile receipt bypassed COST_CAP: run=%+v question=%+v", r, s.Questions["Q1"])
		}
		checkMeasurement(t, r, runtime.Result{})
	})
}

func TestValidateCallCostsBounds(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	e := makeProfileEngine(root, base, b, &profileHarness{}, false)
	e.CapMicro = 20
	e.CallCosts = map[string]int{key(agentA): 10}
	if err := e.Validate(); err != nil {
		t.Fatalf("baseline policy rejected: %v", err)
	}
	for _, tc := range []struct {
		name  string
		modes map[string]string
		costs map[string]int
	}{
		{"negative", nil, map[string]int{key(agentA): -1}},
		{"over_cap", nil, map[string]int{key(agentA): 21}},
		{"metered_negative", map[string]string{key(agentB): "metered"}, map[string]int{key(agentB): -1}},
		{"metered_over_cap", map[string]string{key(agentB): "metered"}, map[string]int{key(agentB): 21}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.BillingModes, e.CallCosts = tc.modes, tc.costs
			if err := e.Validate(); err != errCostCap {
				t.Fatalf("invalid CallCosts accepted: err=%v costs=%v", err, tc.costs)
			}
		})
	}
}

func TestAccountingReconcileReceiptsOnce(t *testing.T) {
	for _, tc := range []string{"dirty_candidate", "charge", "unknown", "nonce_mismatch"} {
		t.Run(tc, func(t *testing.T) {
			d := t.TempDir()
			b := leaseBook(t, d)
			now := time.Now()
			e := Engine{B: b, Adapter: runtime.Gateway{Dir: d}, leaseClock: func() time.Time { return now },
				Policy: Policy{Project: "demo", BillingModes: map[string]string{key(agentB): "subscription"}}}
			old := book.Run{ID: "old", Task: "T", Role: "worker", Start: 1, End: 2, Status: "ok", ChargeKnown: true}
			leaseChange(t, b, func(x *book.Tx) {
				x.Put(book.Task{ID: "T", Request: "R", Project: e.Project, Status: "running", SHA: strings.Repeat("a", 40), Worktree: d})
				x.Put(old)
				x.Put(book.Run{ID: "job", Task: "T", Role: "worker", Start: x.At, Status: "running", Provider: agentB.Provider, Model: agentB.Model, Family: agentB.Family})
				x.Put(book.Lease{ID: "T", Project: e.Project, Token: "grant", Run: "job", Runs: []string{"old", "job"}, Until: 1})
			})
			writeTestReceipt(t, d, "old", "")
			writeTestReceipt(t, d, "job", "")
			out := measuredResult(runtime.Job{ID: "job", SHA: strings.Repeat("b", 40)})
			out.Nonce = "nonce-job"
			switch tc {
			case "charge":
				out.ChargeMicro = 1
			case "unknown":
				out.ChargeKnown = false
			case "nonce_mismatch":
				out.Nonce = "different"
			}
			data, err := json.Marshal(out)
			if err != nil {
				t.Fatal(err)
			}
			if err := runtime.Atomic(filepath.Join(d, "job.result"), data); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := e.Reconcile(d); err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Minute)
			}
			s := dispatchState(t, b)
			r := s.Runs["job"]
			capStop := tc != "dirty_candidate"
			if r.Status != "stopped" || s.Leases["T"].Token != "" || s.Runs["old"] != old || s.Tasks["T"].Status != "waiting_owner" ||
				strings.HasPrefix(r.Error, "COST_CAP") != capStop || strings.HasPrefix(s.Questions["Q1"].Text, "COST_CAP") != capStop {
				t.Fatalf("incorrect reconciliation: runs=%+v questions=%+v", s.Runs, s.Questions)
			}
			if tc == "nonce_mismatch" {
				out = runtime.Result{}
			}
			checkMeasurement(t, r, out)
			writeTestReceipt(t, d, "job", "")
			if err := e.Reconcile(d); err != nil || dispatchState(t, b).Seq != s.Seq || e.account(&r, runtime.Result{ID: r.ID}) == nil || r != s.Runs["job"] {
				t.Fatal("closed usage changed on replay", err)
			}
		})
	}
}
