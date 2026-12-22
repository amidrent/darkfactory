package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/specreview"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type dualHarness struct {
	mu              sync.Mutex
	jobs            []runtime.Job
	editFile        string
	editContent     string
	workerEvidence  string
	barrier         *twoWayBarrier
	block5AUntilCtx bool
	specBlocked     chan struct{}
	specBlockedOnce sync.Once
	criticVerdict   string
	criticFinding   string
	specVerdict     string
	specFinding     string
	arbiterVerdict  string
	specCanceled    bool
	tokensIn        int
	tokensOut       int
	costMicro       int
	tokensKnown     bool
	costKnown       bool
	onWorkerDone    func()
}

type twoWayBarrier struct {
	entered5A chan struct{}
	entered5B chan struct{}
	once5A    sync.Once
	once5B    sync.Once
	timeout   time.Duration
}

func newTwoWayBarrier(timeout time.Duration) *twoWayBarrier {
	return &twoWayBarrier{
		entered5A: make(chan struct{}),
		entered5B: make(chan struct{}),
		timeout:   timeout,
	}
}

func (b *twoWayBarrier) arrive(ctx context.Context, role string) error {
	switch role {
	case "spec_critic":
		b.once5A.Do(func() { close(b.entered5A) })
		select {
		case <-b.entered5B:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(b.timeout):
			return errors.New("two-way barrier timed out waiting for 5B (critic)")
		}
	case "critic":
		b.once5B.Do(func() { close(b.entered5B) })
		select {
		case <-b.entered5A:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(b.timeout):
			return errors.New("two-way barrier timed out waiting for 5A (spec_critic)")
		}
	default:
		return nil
	}
}

func (h *dualHarness) Call(ctx context.Context, j runtime.Job) (runtime.Result, error) {
	h.mu.Lock()
	h.jobs = append(h.jobs, j)
	editFile := h.editFile
	if editFile == "" {
		editFile = "src/app.go"
	}
	editContent := h.editContent
	workerEv := h.workerEvidence
	if workerEv == "" {
		workerEv = "implemented and tested cleanly"
	}
	barrier := h.barrier
	block5A := h.block5AUntilCtx
	specBlocked := h.specBlocked
	cVerdict := h.criticVerdict
	if cVerdict == "" {
		cVerdict = "APPROVE"
	}
	cFinding := h.criticFinding
	sVerdict := h.specVerdict
	if sVerdict == "" {
		sVerdict = "APPROVE"
	}
	sFinding := h.specFinding
	aVerdict := h.arbiterVerdict
	if aVerdict == "" {
		aVerdict = "APPROVE"
	}
	tokIn, tokOut, cost := h.tokensIn, h.tokensOut, h.costMicro
	tokKnown, costKnown := h.tokensKnown, h.costKnown
	onWorkerDone := h.onWorkerDone
	h.mu.Unlock()

	r := runtime.Result{
		ID:      j.ID,
		SHA:     j.SHA,
		Verdict: "DONE",
	}
	if j.Role != "check" {
		r.TokensIn = tokIn
		r.TokensOut = tokOut
		r.CostMicro = cost
		r.TokensKnown = tokKnown
		r.CostKnown = costKnown
	}

	switch j.Role {
	case "worker":
		target := filepath.Join(j.Tree, editFile)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return r, err
		}
		body := editContent
		if body == "" {
			body = "package app\n// " + j.ID + "\n"
		}
		if err := os.WriteFile(target, []byte(body), 0644); err != nil {
			return r, err
		}
		if _, err := runtime.Git(j.Tree, "add", editFile); err != nil {
			return r, err
		}
		if _, err := runtime.Git(j.Tree, "commit", "-m", "worker "+j.ID); err != nil {
			return r, err
		}
		sha, err := runtime.Git(j.Tree, "rev-parse", "HEAD")
		if err != nil {
			return r, err
		}
		r.SHA = sha
		r.Evidence = workerEv
		if onWorkerDone != nil {
			onWorkerDone()
		}

	case "check":
		cmd := exec.CommandContext(ctx, "/bin/bash", "-e", "-o", "pipefail", "-c", j.Args[1])
		cmd.Dir = j.Tree
		out, err := cmd.CombinedOutput()
		r.Output = string(out)
		r.Exit = cmd.ProcessState.ExitCode()
		if err != nil && r.Exit < 1 {
			return r, err
		}

	case "spec_critic":
		if !j.ReadOnly {
			return r, book.ErrDenied
		}
		if barrier != nil {
			if err := barrier.arrive(ctx, "spec_critic"); err != nil {
				return r, err
			}
		}
		if block5A {
			if specBlocked != nil {
				h.specBlockedOnce.Do(func() { close(specBlocked) })
			}
			<-ctx.Done()
			h.mu.Lock()
			h.specCanceled = true
			h.mu.Unlock()
			return r, ctx.Err()
		}
		r.Verdict = sVerdict
		r.Finding = sFinding

	case "critic":
		if !j.ReadOnly {
			return r, book.ErrDenied
		}
		if barrier != nil {
			if err := barrier.arrive(ctx, "critic"); err != nil {
				return r, err
			}
		}
		if specBlocked != nil {
			select {
			case <-specBlocked:
			case <-ctx.Done():
				return r, ctx.Err()
			case <-time.After(30 * time.Second):
				return r, errors.New("timed out waiting for 5A (spec_critic) to enter blocked state")
			}
		}
		r.Verdict = cVerdict
		r.Finding = cFinding

	case "arbiter":
		if !j.ReadOnly {
			return r, book.ErrDenied
		}
		r.Verdict = aVerdict

	default:
		return r, fmt.Errorf("unexpected role %q", j.Role)
	}
	return r, nil
}

func writeTestSpecReviewBundle(t *testing.T, storeDir, project, caseID string, round int, specBytes, planBytes, ticketsBytes, reportBytes []byte) (specreview.StoredArtifacts, string, string, string) {
	t.Helper()
	pkt := specreview.Packet{
		Project:      project,
		SpecPath:     "docs/spec.md",
		PlanPath:     "docs/plan.md",
		SpecBytes:    specBytes,
		PlanBytes:    planBytes,
		TicketsBytes: ticketsBytes,
	}
	if len(ticketsBytes) > 0 {
		pkt.TicketsPath = "docs/tickets.md"
	}
	stored, err := specreview.WriteArtifacts(storeDir, true, pkt, caseID, round, reportBytes)
	if err != nil {
		t.Fatalf("WriteArtifacts(%s): %v", storeDir, err)
	}
	ticketsSHA := ""
	if len(ticketsBytes) > 0 {
		ticketsSHA = sha256Hex(ticketsBytes)
	}
	return stored, sha256Hex(specBytes), sha256Hex(planBytes), ticketsSHA
}

func seedPostCutoverDualTask(t *testing.T, root, base string, b *book.Book, task book.Task) string {
	t.Helper()
	t.Setenv("HOME", root)
	manifest := strings.Repeat("a", 64)
	storeDir := filepath.Join(root, ".local", "state", "df3-live", "spec-reviews")
	stored, specSHA, planSHA, _ := writeTestSpecReviewBundle(
		t,
		storeDir,
		"demo",
		"case-dual-1",
		1,
		[]byte("# Spec Snapshot\n"),
		[]byte("# Plan Snapshot\n"),
		nil,
		[]byte(`{"case_id":"case-dual-1","round":1,"status":"pass"}`),
	)
	if err := b.Change(0, "seed_dual", func(x *book.Tx) error {
		x.Put(book.SpecReview{
			ID:             "SR1",
			Project:        "demo",
			CaseID:         "case-dual-1",
			Round:          1,
			SpecPath:       "docs/spec.md",
			PlanPath:       "docs/plan.md",
			Profile:        book.EffectiveProfile(task.Profile),
			SpecSHA256:     specSHA,
			PlanSHA256:     planSHA,
			ManifestSHA256: manifest,
			ReportRelPath:  stored.ReportRelPath,
			ReportSHA256:   stored.ReportSHA256,
			Status:         "pass",
			OpenFindings:   0,
			Provider:       "codex",
			Family:         "openai",
			Model:          "gpt-6.3-astra",
			AuthorFamilies: []string{"google"},
			At:             x.At,
		})
		x.Put(book.Request{
			ID: "R1", Project: "demo", Title: task.Title, Outcome: "Done", Raw: task.Title,
			Profile: book.EffectiveProfile(task.Profile), Status: "active", Priority: 2, Created: x.At,
		})
		if task.ID == "" {
			task.ID = "T01"
		}
		if task.Request == "" {
			task.Request = "R1"
		}
		if task.Project == "" {
			task.Project = "demo"
		}
		if task.Branch == "" {
			task.Branch = "df3/" + task.ID
		}
		if task.SHA == "" {
			task.SHA = base
		}
		if task.Status == "" {
			task.Status = "queued"
		}
		if task.Effort == "" {
			task.Effort = "high"
		}
		if task.Max == 0 {
			spec, _ := book.LookupProfile(task.Profile)
			task.Max = spec.MaxRework
		}
		if task.Priority == 0 {
			task.Priority = 2
		}
		task.Created = x.At
		task.Stage3Required = true
		if task.SpecPath == "" {
			task.SpecPath = "docs/spec.md"
		}
		if task.SpecReviewID == "" {
			task.SpecReviewID = "SR1"
		}
		x.Put(task)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return manifest
}

func makeDualEngine(root, base string, b *book.Book, h runtime.Adapter, publish bool) Engine {
	return Engine{
		B: b,
		Policy: Policy{
			Branch:             "main",
			Project:            "demo",
			Space:              "sp-demo-01",
			Repo:               filepath.Join(root, "repo"),
			Home:               root,
			Root:               root,
			Machine:            "cloud-worker",
			LastVerified:       base,
			TrustCodex:         true,
			Publish:            publish,
			AllowTempStoreTest: true,
			Stage3CutoverAt:    1000,
			L1Cmd:              "true",
			Scope:              []string{"README.md", "docs/", "src/", "v3/"},
			ScopeMode:          "warn",
			CallCosts: map[string]int{
				"agy/gemini-4-neon":     1000,
				"codex/gpt-6.3-astra":   1000,
				"devin/swe-2.1":         1000,
				"devin/claude-opus-5.5": 1000,
			},
			CapMicro: 100000,
			Seats: []runtime.Seat{
				{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
				{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
				{Provider: "devin", Family: "devin", Model: "swe-2.1"},
				{Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5"},
			},
			Limits: scheduler.Limits{
				Slots: 2, SlotMiB: 1, FreeMiB: 4,
				Quota: map[string]int{
					"agy/gemini-4-neon":     90,
					"codex/gpt-6.3-astra":   85,
					"devin/swe-2.1":         80,
					"devin/claude-opus-5.5": 75,
				},
			},
		},
		Adapter: h,
	}
}

func assertNoArbitration(t *testing.T, s book.State, h *dualHarness) {
	t.Helper()
	for _, j := range h.jobs {
		if j.Role == "arbiter" {
			t.Fatal("unexpected arbiter launch")
		}
	}
	if len(release.ArbitrationEvidence(s)) != 0 {
		t.Fatal("unexpected arbitration evidence")
	}
}

func TestDualReviewTwoWayBarrierAndSequentialNegatives(t *testing.T) {
	// 1. Sequential negative tests (both orders): prove two-way barrier MUST fail sequentially.
	for _, order := range [][]string{{"spec_critic", "critic"}, {"critic", "spec_critic"}} {
		b := newTwoWayBarrier(60 * time.Millisecond)
		if err := b.arrive(t.Context(), order[0]); err == nil {
			t.Fatalf("sequential order %v unexpectedly passed two-way barrier", order)
		}
	}

	// 2. Concurrent 5A + 5B execution passes the deterministic two-way barrier.
	root, base, b := setupProfileEnv(t, false)
	manifest := seedPostCutoverDualTask(t, root, base, b, book.Task{
		Profile:           book.ProfileFeature,
		Title:             "Dual review feature",
		Role:              "worker",
		Release:           "unverified",
		RequireSpecReview: true,
		DoD:               "All pre-release spec requirements satisfied",
	})
	h := &dualHarness{
		editFile:       "src/dual.go",
		workerEvidence: "unit tests passed for dual.go",
		barrier:        newTwoWayBarrier(30 * time.Second),
		tokensIn:       120,
		tokensOut:      45,
		costMicro:      250,
		tokensKnown:    true,
		costKnown:      true,
	}
	e := makeDualEngine(root, base, b, h, false)
	if err := e.Tick(t.Context()); err != nil {
		t.Fatalf("dual review Tick failed: %v", err)
	}

	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if s.Tasks["T01"].Status != "done" || s.Requests["R1"].Status != "done" {
		t.Fatalf("expected T01 & R1 done, got task=%+v req=%+v", s.Tasks["T01"], s.Requests["R1"])
	}
	p := s.Proofs["P1"]
	if !release.Green(s, p) || p.L2 == "" || p.L2Spec == "" || p.SharedCriticFamily || p.AttemptID == "" || p.ManifestSHA256 != manifest {
		t.Fatalf("unexpected dual proof P1: %+v", p)
	}
	assertNoArbitration(t, s, h)
	wRun := s.Runs[p.Worker]
	c5B := s.Runs[p.L2]
	c5A := s.Runs[p.L2Spec]
	if wRun.Family == c5B.Family || wRun.Family == c5A.Family || c5A.Family == c5B.Family {
		t.Fatalf("expected 3-family separation, got worker=%s 5B=%s 5A=%s", wRun.Family, c5B.Family, c5A.Family)
	}
	if !c5A.TokensKnown || !c5A.CostKnown || c5A.TokensIn != 120 || c5A.TokensOut != 45 || c5A.CostMicro != 250 {
		t.Fatalf("expected TokensKnown/CostKnown copied to book.Run, got %+v", c5A)
	}
	if len(s.Leases["T01"].Runs) < 4 {
		t.Fatalf("expected Lease.Runs to register worker+check+5A+5B, got %v", s.Leases["T01"].Runs)
	}
	var job5A, job5B runtime.Job
	for _, j := range h.jobs {
		if (j.Role == "spec_critic" || j.Role == "critic") && j.Effort != "high" {
			t.Fatalf("feature %s effort=%q, want high", j.Role, j.Effort)
		}
		if j.Role == "spec_critic" {
			job5A = j
		}
		if j.Role == "critic" {
			job5B = j
		}
	}
	if job5A.SpecSnapshotPath == "" || job5A.PlanSnapshotPath == "" || job5A.TaskDoD == "" || job5A.WorkerEvidence == "" {
		t.Fatalf("expected 5A job to receive snapshot paths, TaskDoD, and WorkerEvidence, got %+v", job5A)
	}
	if job5B.SpecSnapshotPath != "" || job5B.PlanSnapshotPath != "" || job5B.TaskDoD != "" || job5B.WorkerEvidence != "" {
		t.Fatalf("5B critic must NOT receive 5A-only fields, got %+v", job5B)
	}
}

func TestDualReviewSiblingCancelAndIndependentArbitration(t *testing.T) {
	// 1. Sibling cancel & drain: 5B returns REQUEST_CHANGES while 5A blocks on ctx.Done().
	root, base, b := setupProfileEnv(t, false)
	seedPostCutoverDualTask(t, root, base, b, book.Task{
		Profile:           book.ProfileFeature,
		Title:             "Sibling cancel test",
		Role:              "worker",
		Release:           "unverified",
		RequireSpecReview: true,
	})
	h := &dualHarness{
		editFile:        "src/cancel.go",
		block5AUntilCtx: true,
		specBlocked:     make(chan struct{}),
		criticVerdict:   "REQUEST_CHANGES",
		criticFinding:   "P1 missing nil guard",
	}
	e := makeDualEngine(root, base, b, h, false)
	if err := e.Tick(t.Context()); err != nil {
		t.Fatalf("sibling cancel Tick failed: %v", err)
	}
	s, _ := b.View(0)
	if !h.specCanceled {
		t.Fatalf("expected blocked 5A sibling to be cancelled and drained")
	}
	assertNoArbitration(t, s, h)
	if len(s.Proofs) != 0 || s.Tasks["T01"].Status != "rework" || !strings.Contains(s.Tasks["T01"].Feedback, "P1 missing nil guard") {
		t.Fatalf("expected T01 in rework with 5B finding, got %+v", s.Tasks["T01"])
	}
	for _, r := range s.Runs {
		if r.End == 0 {
			t.Fatalf("expected all drained runs to have End > 0, found open run %+v", r)
		}
	}

	// 2. Independent branch arbitration (both 5A and 5B DEADLOCK -> branch-specific ArbiterTargetRunID + reconstructGreenProof).
	root2, base2, b2 := setupProfileEnv(t, false)
	seedPostCutoverDualTask(t, root2, base2, b2, book.Task{
		Profile:           book.ProfileFeature,
		Title:             "Dual deadlock arbitration",
		Role:              "worker",
		Release:           "unverified",
		RequireSpecReview: true,
	})
	h2 := &dualHarness{
		editFile:       "src/arb.go",
		barrier:        newTwoWayBarrier(30 * time.Second),
		criticVerdict:  "DEADLOCK",
		specVerdict:    "DEADLOCK",
		arbiterVerdict: "APPROVE",
	}
	e2 := makeDualEngine(root2, base2, b2, h2, false)
	if err := e2.Tick(t.Context()); err != nil {
		t.Fatalf("dual arbitration Tick failed: %v", err)
	}
	s2, _ := b2.View(0)
	p := s2.Proofs["P1"]
	if !release.Green(s2, p) || p.Arbiter == "" || p.SpecArbiter == "" || p.Arbiter == p.SpecArbiter {
		t.Fatalf("expected distinct branch arbiters in proof, got %+v", p)
	}
	if s2.Runs[p.Arbiter].ArbiterTargetRunID != p.L2 {
		t.Fatalf("5B arbiter target mismatch: got %q want %q", s2.Runs[p.Arbiter].ArbiterTargetRunID, p.L2)
	}
	if s2.Runs[p.SpecArbiter].ArbiterTargetRunID != p.L2Spec {
		t.Fatalf("5A spec arbiter target mismatch: got %q want %q", s2.Runs[p.SpecArbiter].ArbiterTargetRunID, p.L2Spec)
	}
	rows := release.ArbitrationEvidence(s2)
	if len(rows) != 1 || rows[0].ProofID != p.ID || len(rows[0].Runs) != 6 ||
		rows[0].Runs[3].RunID != p.SpecArbiter || rows[0].Runs[3].TargetRunID != p.L2Spec ||
		rows[0].Runs[5].RunID != p.Arbiter || rows[0].Runs[5].TargetRunID != p.L2 {
		t.Fatalf("dual deadlock lost a branch: %+v", rows)
	}
	recon, ok := reconstructGreenProof(s2, s2.Tasks["T01"], base2, base2, "main", e2.checks())
	if !ok || recon.L2 != p.L2 || recon.L2Spec != p.L2Spec || recon.Arbiter != p.Arbiter || recon.SpecArbiter != p.SpecArbiter {
		t.Fatalf("reconstructGreenProof failed for dual arbitrated proof: ok=%v recon=%+v want=%+v", ok, recon, p)
	}
}

func TestDualReviewConditionalArbitration(t *testing.T) {
	for _, scenario := range []string{"5A", "5B", "ordinary rework", "no third family"} {
		t.Run(scenario, func(t *testing.T) {
			root, base, b := setupProfileEnv(t, false)
			manifest := seedPostCutoverDualTask(t, root, base, b, book.Task{
				Profile: book.ProfileFeature, Role: "worker", Release: "unverified", RequireSpecReview: true, Title: "Conditional arbitration",
			})
			h := &dualHarness{barrier: newTwoWayBarrier(30 * time.Second)}
			switch scenario {
			case "ordinary rework":
				h.specVerdict, h.specFinding = "REQUEST_CHANGES", "P0 missing required check"
				h.criticVerdict = "APPROVE"
			case "5A":
				h.specVerdict = "DEADLOCK"
			default:
				h.criticVerdict = "DEADLOCK"
			}
			e := makeDualEngine(root, base, b, h, false)
			if scenario == "no third family" {
				e.Limits.Quota = map[string]int{"agy/gemini-4-neon": 90, "codex/gpt-6.3-astra": 85}
			}
			if err := e.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			s, err := b.View(0)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "ordinary rework":
				assertNoArbitration(t, s, h)
				if len(s.Proofs) != 0 || s.Tasks["T01"].Status != "rework" || !strings.Contains(s.Tasks["T01"].Feedback, h.specFinding) {
					t.Fatal("a P0 finding must request rework, not arbitration")
				}
				return
			case "no third family":
				assertNoArbitration(t, s, h)
				deadlocked := false
				for _, r := range s.Runs {
					if r.Role == "critic" && r.Verdict == "DEADLOCK" {
						deadlocked = true
					}
				}
				if !deadlocked || len(s.Proofs) != 0 || s.Tasks["T01"].Status != "waiting_owner" || !strings.Contains(s.Questions["Q1"].Text, "QUOTA_EMPTY") {
					t.Fatal("unavailable independent arbiter must leave the deadlock unresolved")
				}
				return
			}
			p := s.Proofs["P1"]
			target, arb, sibling, extra := p.L2, p.Arbiter, p.L2Spec, p.SpecArbiter
			if scenario == "5A" {
				target, arb, sibling, extra = sibling, extra, target, arb
			}
			c, a := s.Runs[target], s.Runs[arb]
			if !release.Green(s, p) || extra != "" || s.Runs[sibling].Verdict != "APPROVE" || c.Verdict != "DEADLOCK" ||
				a.ArbiterTargetRunID != c.ID || a.Family == c.Family || a.Family == s.Runs[p.Worker].Family || a.Start < c.End ||
				a.SHA != p.SHA || a.AttemptID != p.AttemptID || a.ManifestSHA256 != manifest || a.Verdict != "APPROVE" {
				t.Fatal("missing independent targeted approval or sibling approval")
			}
			if rows := release.ArbitrationEvidence(s); len(rows) != 1 || len(rows[0].Runs) != 5 || rows[0].SharedCriticFamily {
				t.Fatalf("single-branch arbitration: %+v", rows)
			}
		})
	}
}

func TestDualReviewSharedCriticFamilyAndIntermediateDualProof(t *testing.T) {
	// 1. SharedCriticFamily fallback: only 1 non-worker family (devin) has quota.
	root, base, b := setupProfileEnv(t, false)
	seedPostCutoverDualTask(t, root, base, b, book.Task{
		Profile:           book.ProfileFeature,
		Title:             "Shared critic family fallback",
		Role:              "worker",
		Release:           "unverified",
		RequireSpecReview: true,
	})
	h := &dualHarness{
		editFile: "src/shared.go",
		barrier:  newTwoWayBarrier(30 * time.Second),
	}
	e := makeDualEngine(root, base, b, h, false)
	e.Limits.Quota = map[string]int{
		"agy/gemini-4-neon": 90,
		"devin/swe-2.1":     80,
	}
	if err := e.Tick(t.Context()); err != nil {
		t.Fatalf("SharedCriticFamily Tick failed: %v", err)
	}
	s, _ := b.View(0)
	p := s.Proofs["P1"]
	if !release.Green(s, p) || !p.SharedCriticFamily || p.L2 == "" || p.L2Spec == "" || p.L2 == p.L2Spec {
		t.Fatalf("expected valid SharedCriticFamily proof with 2 distinct run IDs, got %+v", p)
	}
	if s.Runs[p.L2].Family != "devin" || s.Runs[p.L2Spec].Family != "devin" {
		t.Fatalf("expected both 5A and 5B on devin family, got 5B=%s 5A=%s", s.Runs[p.L2].Family, s.Runs[p.L2Spec].Family)
	}

	// 2. e.pool("spec_critic") fallback to "critic".
	e.RoleProviders = map[string][]string{"critic": {"devin"}}
	scPool := e.pool("spec_critic")
	if len(scPool) == 0 {
		t.Fatalf("expected e.pool('spec_critic') to fall back to critic providers")
	}
	for _, seat := range scPool {
		if seat.Provider != "devin" {
			t.Fatalf("unexpected seat in spec_critic fallback pool: %+v", seat)
		}
	}

	// 3. Intermediate explicit-dual Proof (Row 4): records Proof without closing Request!
	root2, base2, b2 := setupProfileEnv(t, false)
	seedPostCutoverDualTask(t, root2, base2, b2, book.Task{
		Profile:           book.ProfileFeature,
		Title:             "Intermediate explicit dual worker",
		Role:              "worker",
		Release:           "not_required",
		ReviewMode:        "dual",
		RequireSpecReview: true,
	})
	h2 := &dualHarness{editFile: "src/inter.go", barrier: newTwoWayBarrier(30 * time.Second)}
	e2 := makeDualEngine(root2, base2, b2, h2, false)
	if err := e2.Tick(t.Context()); err != nil {
		t.Fatalf("intermediate dual Tick failed: %v", err)
	}
	s2, _ := b2.View(0)
	if s2.Tasks["T01"].Status != "done" {
		t.Fatalf("expected intermediate T01 done, got %+v", s2.Tasks["T01"])
	}
	if s2.Requests["R1"].Status != "active" {
		t.Fatalf("intermediate explicit-dual worker must NOT close Request R1, got %q", s2.Requests["R1"].Status)
	}
	if p2 := s2.Proofs["P1"]; !release.Green(s2, p2) || p2.L2 == "" || p2.L2Spec == "" {
		t.Fatalf("expected intermediate explicit-dual Proof P1 recorded and green, got %+v", p2)
	}
}

func TestDualReviewCrossAttemptCheckAndManifestRejection(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	seedPostCutoverDualTask(t, root, base, b, book.Task{
		Profile:           book.ProfileFeature,
		Title:             "Cross attempt check isolation",
		Role:              "worker",
		Release:           "unverified",
		RequireSpecReview: true,
	})
	h := &dualHarness{editFile: "src/iso.go", barrier: newTwoWayBarrier(30 * time.Second)}
	e := makeDualEngine(root, base, b, h, false)
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, _ := b.View(0)
	realSHA := s.Tasks["T01"].SHA

	// Now seed a stale check from an older AttemptID with the EXACT SAME Task & SHA,
	// and verify job.Checks filtering in a fresh attempt excludes it!
	root2, base2, b2 := setupProfileEnv(t, false)
	manifest2 := seedPostCutoverDualTask(t, root2, base2, b2, book.Task{
		Profile:           book.ProfileFeature,
		Title:             "Cross attempt filter check",
		Role:              "worker",
		Release:           "unverified",
		RequireSpecReview: true,
	})
	if err := b2.Change(0, "seed_stale_check", func(x *book.Tx) error {
		x.Put(book.Run{
			ID: "STALE_CHK", Task: "T01", Role: "check", Provider: "local", Model: "command",
			Status: "ok", Verdict: "DONE", SHA: realSHA, Start: 100, End: 110,
			AttemptID: "att-stale-prior", ManifestSHA256: manifest2,
		})
		x.Put(book.Check{ID: "STALE_CHK", Run: "STALE_CHK", Path: "stale.test", SHA: realSHA, Passed: 1, Exit: 0})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h2 := &dualHarness{editFile: "src/iso2.go", barrier: newTwoWayBarrier(30 * time.Second)}
	e2 := makeDualEngine(root2, base2, b2, h2, false)
	if err := e2.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, j := range h2.jobs {
		if j.Role == "critic" || j.Role == "spec_critic" {
			for _, chk := range j.Checks {
				if chk.ID == "STALE_CHK" {
					t.Fatalf("stale cross-attempt check leaked into %s job.Checks: %+v", j.Role, j.Checks)
				}
			}
		}
	}
	s2, _ := b2.View(0)
	p2 := s2.Proofs["P1"]
	pBadCheck := p2
	pBadCheck.L1 = "STALE_CHK"
	if release.Green(s2, pBadCheck) {
		t.Fatalf("release.Green must reject cross-attempt L1 check")
	}
	pBadManifest := p2
	pBadManifest.ManifestSHA256 = strings.Repeat("f", 64)
	if release.Green(s2, pBadManifest) {
		t.Fatalf("release.Green must reject mismatched ManifestSHA256")
	}
}

func TestDualReviewD88EndToEndDiffTriggers(t *testing.T) {
	providers := map[string][]string{
		"worker":  {"codex", "agy"},
		"critic":  {"codex", "agy"},
		"arbiter": {"devin", "codex", "agy"},
	}
	// 1. A harness discovered only from a changed path excludes OpenAI on all branches.
	t.Run("harness_path_diff_excludes_openai_across_5A_5B_arbiter", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		seedPostCutoverDualTask(t, root, base, b, book.Task{
			Profile:           book.ProfileFeature,
			Title:             "Refactor helper formatting",
			Role:              "worker",
			Release:           "unverified",
			RequireSpecReview: true,
			SecurityAudit:     false,
		})
		h := &dualHarness{
			editFile:       "redteam/helper.go",
			editContent:    "package runtime\n// clean formatting tweak\n",
			barrier:        newTwoWayBarrier(30 * time.Second),
			criticVerdict:  "DEADLOCK",
			specVerdict:    "APPROVE",
			arbiterVerdict: "APPROVE",
		}
		e := makeDualEngine(root, base, b, h, false)
		e.RoleProviders = providers
		e.Scope = append(e.Scope, "redteam/")
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("D-137 harness diff Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "done" || !release.Green(s, s.Proofs["P1"]) {
			t.Fatalf("expected task done with green proof, got task=%+v proof=%+v", s.Tasks["T01"], s.Proofs["P1"])
		}
		for _, j := range h.jobs {
			if (j.Role == "critic" || j.Role == "spec_critic" || j.Role == "arbiter") && j.Seat.Family == "openai" {
				t.Fatalf("D-137 violation: %s routed to openai on harness diff: %+v", j.Role, j.Seat)
			}
		}
	})

	// 2. A soft preference for critic diversity must not consume the reserve
	// for defensive changes, even with hardened and D-137 keywords in the diff.
	t.Run("defensive_diff_shares_fast_primary_critic", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		seedPostCutoverDualTask(t, root, base, b, book.Task{
			Profile:           book.ProfileHardened,
			Title:             "Update HTTP client helper",
			Role:              "worker",
			Release:           "unverified",
			RequireSpecReview: true,
			SecurityAudit:     false,
		})
		h := &dualHarness{
			editFile:    "v3/internal/runtime/sandbox.go",
			editContent: "package runtime\n// D-137: red-team, SSRF, CVE-exploit and prompt-injection\n",
			barrier:     newTwoWayBarrier(30 * time.Second),
		}
		e := makeDualEngine(root, base, b, h, false)
		e.RoleProviders = providers
		if err := e.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		s, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		p := s.Proofs["P1"]
		if !release.Green(s, p) || !p.SharedCriticFamily || s.Runs[p.L2].Provider != "codex" || s.Runs[p.L2Spec].Provider != "codex" {
			t.Fatalf("expected two independent primary reviews without reserve: proof=%+v runs=%+v", p, s.Runs)
		}
	})

	// 3. Clean-titled task whose candidate diff touches a harness when ONLY google + openai have quota
	//    MUST fail closed with QUOTA_EMPTY (never routing 5A/5B to openai)!
	t.Run("diff_trigger_fails_closed_QUOTA_EMPTY_when_only_openai_has_quota", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		seedPostCutoverDualTask(t, root, base, b, book.Task{
			Profile:           book.ProfileFeature,
			Title:             "Small cleanup",
			Role:              "worker",
			Release:           "unverified",
			RequireSpecReview: true,
			SecurityAudit:     false,
		})
		h := &dualHarness{
			editFile:    "security/offensive/helper.go",
			editContent: "package helper\n",
		}
		e := makeDualEngine(root, base, b, h, false)
		e.RoleProviders = providers
		e.Scope = append(e.Scope, "security/offensive/")
		e.Limits.Quota = map[string]int{
			"agy/gemini-4-neon":   90,
			"codex/gpt-6.3-astra": 85,
		}
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick returned unexpected error: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "waiting_owner" {
			t.Fatalf("expected T01 stopped in waiting_owner with QUOTA_EMPTY, got %+v", s.Tasks["T01"])
		}
		q := s.Questions["Q1"]
		if q.Kind != "auth" || !strings.Contains(q.Text, "QUOTA_EMPTY") {
			t.Fatalf("expected QUOTA_EMPTY auth question, got %+v", q)
		}
		for _, j := range h.jobs {
			if j.Role == "critic" || j.Role == "spec_critic" || j.Role == "arbiter" {
				t.Fatalf("D-88 VIOLATION: review role %s ran despite only openai having quota: %+v", j.Role, j.Seat)
			}
		}
	})
}

func TestReworkLimitGrantsExactlyTwoWorkerAttempts(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	seedPostCutoverDualTask(t, root, base, b, book.Task{
		Profile: book.ProfileFeature, Title: "Rework budget", Role: "worker", Release: "unverified", RequireSpecReview: true,
	})
	h := &dualHarness{}
	e := makeDualEngine(root, base, b, h, false)
	e.Limits.Slots = 1
	view := func() book.State {
		t.Helper()
		s, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	workers := func(s book.State) int {
		count := 0
		for _, r := range s.Runs {
			if r.Task == "T01" && r.Role == "worker" {
				count++
			}
		}
		return count
	}
	failAttempt := func(rework int) book.State {
		t.Helper()
		before := view().Tasks["T01"]
		if before.Rework != rework || rework > 0 && before.Status != "rework" {
			t.Fatalf("expected rework=%d before worker, got %+v", rework, before)
		}
		failure := fmt.Sprintf("failure-%d", rework)
		e.L1Cmd = "echo " + failure + "; exit 1"
		start := len(h.jobs)
		if err := e.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		s := view()
		jobs := h.jobs[start:]
		if len(jobs) != 2 || jobs[0].Role != "worker" || jobs[0].Feedback != before.Feedback || jobs[1].Role != "check" || workers(s) != rework+1 {
			t.Fatalf("attempt %d did not run exactly one worker with saved feedback then L1: %+v", rework, jobs)
		}
		if task := s.Tasks["T01"]; !strings.Contains(task.Feedback, failure) || task.ResumeCheckSHA != "" {
			t.Fatalf("latest failure not retained: %+v", task)
		}
		return s
	}
	const oldMax = 4
	for i := 0; i <= oldMax; i++ {
		failAttempt(i)
	}
	s := view()
	initialWorkers := workers(s)
	for round := range 2 {
		q := s.Questions[fmt.Sprintf("Q%d", round+1)]
		task := s.Tasks["T01"]
		if task.Status != "waiting_owner" || task.Max != oldMax+2*round || task.Rework != task.Max || q.Kind != "decision" || q.Status != "open" || !strings.HasPrefix(q.Text, "REWORK_LIMIT · ") || !strings.Contains(q.Text, task.Feedback) {
			t.Fatalf("limit %d: task=%+v question=%+v", round, task, q)
		}
		if err := b.Change(0, "answer", func(x *book.Tx) error {
			return x.Answer(q.ID, task.SHA, round, "Owner choice", false)
		}); err != nil {
			t.Fatal(err)
		}
		if round == 0 {
			if got := view().Tasks[task.ID]; got.Max != oldMax+2 || got.Rework != oldMax+1 || got.Feedback != task.Feedback || got.Status != "rework" {
				t.Fatalf("invalid owner grant: %+v", got)
			}
			failAttempt(oldMax + 1)
			s = failAttempt(oldMax + 2)
			if workers(s)-initialWorkers != 2 || len(s.Questions) != 2 {
				t.Fatalf("expected exactly two additional attempts before second limit: %+v", s.Tasks[task.ID])
			}
		}
	}
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := view(); s.Tasks["T01"].Status != "stopped" || workers(s) != initialWorkers+2 {
		t.Fatalf("stop choice ran another worker: %+v", s.Tasks["T01"])
	}
}

func writeTestReceipt(t *testing.T, spool, runID, sha string) {
	t.Helper()
	nonce := "nonce-" + runID
	ticketPayload, _ := json.Marshal(map[string]any{
		"Job":   map[string]any{"ID": runID},
		"Nonce": nonce,
	})
	resultPayload, _ := json.Marshal(runtime.Result{
		ID:      runID,
		SHA:     sha,
		Verdict: "DONE",
		Nonce:   nonce,
	})
	if err := os.WriteFile(filepath.Join(spool, runID), ticketPayload, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, runID+".result"), resultPayload, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileInterruptedChecksResumeThroughDualProof(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	manifest := seedPostCutoverDualTask(t, root, base, b, book.Task{
		Profile: book.ProfileFeature, Role: "worker", Release: "unverified", RequireSpecReview: true, Title: "Resume L1",
	})
	h := &dualHarness{workerEvidence: "original worker evidence", barrier: newTwoWayBarrier(30 * time.Second)}
	e := makeDualEngine(root, base, b, h, false)
	var lease book.Lease
	if err := e.dispatch(e.Limits.FreeMiB, func(l book.Lease) { lease = l }); err != nil {
		t.Fatal(err)
	}
	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	a := attempt{Engine: &e, ctx: t.Context(), l: lease, t: s.Tasks[lease.ID], request: s.Requests["R1"], base: base}
	if err := a.prepare(s); err != nil {
		t.Fatal(err)
	}
	if err := a.loadSpecReviewContext(s); err != nil {
		t.Fatal(err)
	}
	worker, err := a.workerRun(s)
	if err != nil {
		t.Fatal(err)
	}
	// The real worker committed. Simulate a restart while two checks are open.
	if err := b.Change(0, "interrupt_checks", func(x *book.Tx) error {
		task := x.Tasks[lease.ID]
		task.Status = "checking"
		x.Put(task)
		older := worker
		older.ID, older.AttemptID, older.End = "older", "att-older", worker.End-1
		x.Put(older)
		l := x.Leases[lease.ID]
		for _, id := range []string{"check-a", "check-b"} {
			x.Put(book.Run{ID: id, Task: task.ID, Role: "check", Status: "running", SHA: task.SHA, AttemptID: worker.AttemptID, Start: x.At})
			l.Runs = append(l.Runs, id)
			l.Run = id
		}
		l.Until = x.At - 60000
		x.Put(l)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	spool := t.TempDir()
	if err := e.Reconcile(spool); err != nil {
		t.Fatal(err)
	}
	s, err = b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	task := s.Tasks[lease.ID]
	if task.Status != "queued" || task.ResumeCheckSHA != worker.SHA || s.Leases[lease.ID].Token != "" || len(s.Questions) != 0 {
		t.Fatalf("expected automatic L1 resume: task=%+v lease=%+v questions=%v", task, s.Leases[lease.ID], s.Questions)
	}
	for _, id := range []string{"check-a", "check-b"} {
		if r := s.Runs[id]; r.Status != "stopped" || r.End == 0 {
			t.Fatalf("interrupted check still open: %+v", r)
		}
	}
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, err = b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	p := s.Proofs["P1"]
	if task := s.Tasks[lease.ID]; task.Status != "done" || task.ResumeCheckSHA != "" || len(s.Questions) != 0 || !release.Green(s, p) || p.Worker != worker.ID || p.AttemptID != worker.AttemptID || p.ManifestSHA256 != manifest {
		t.Fatalf("resume lost worker/manifest binding: task=%+v proof=%+v questions=%+v", task, p, s.Questions)
	}
	if len(h.jobs) != 4 || h.jobs[0].Role != "worker" || h.jobs[1].Role != "check" || p.L1 != h.jobs[1].ID {
		t.Fatalf("expected worker once, fresh L1, 5A and 5B: %+v", h.jobs)
	}
	for _, j := range h.jobs[2:] {
		if j.Role == "spec_critic" && j.WorkerEvidence != h.workerEvidence {
			t.Fatalf("5A lost worker evidence: %q", j.WorkerEvidence)
		}
	}
}

func TestReconcileInterruptedChecksFailClosed(t *testing.T) {
	for _, scenario := range []string{"no_worker", "wrong_sha", "wrong_task", "failed_worker", "not_done", "dirty", "mixed_roles", "no_open_check"} {
		t.Run(scenario, func(t *testing.T) {
			root, base, b := setupProfileEnv(t, false)
			repo := filepath.Join(root, "repo")
			if scenario == "dirty" {
				if err := os.WriteFile(filepath.Join(repo, "untracked"), []byte("dirty"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.Change(0, "interrupt", func(x *book.Tx) error {
				x.Put(book.Task{ID: "T01", Project: "demo", Role: "worker", Status: "checking", SHA: base, Worktree: repo})
				worker := book.Run{ID: "w", Task: "T01", Role: "worker", SHA: base, Start: x.At - 10, End: x.At - 5, Status: "ok", Verdict: "DONE"}
				l := book.Lease{ID: "T01", Project: "demo", Token: "l1", Until: x.At - 60000}
				switch scenario {
				case "wrong_sha":
					worker.SHA = strings.Repeat("a", 40)
				case "wrong_task":
					worker.Task = "T02"
				case "failed_worker":
					worker.Status = "fail"
				case "not_done":
					worker.Verdict = "ERROR"
				case "mixed_roles":
					x.Put(book.Run{ID: "critic", Role: "critic", Task: "T01", Status: "running", Start: x.At})
					l.Runs = []string{"critic"}
				}
				if scenario != "no_worker" {
					x.Put(worker)
				}
				if scenario != "no_open_check" {
					x.Put(book.Run{ID: "check", Role: "check", Task: "T01", SHA: base, Status: "running", Start: x.At})
					l.Run = "check"
				}
				x.Put(l)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			e := Engine{B: b, Policy: Policy{Project: "demo"}}
			if err := e.Reconcile(t.TempDir()); err != nil {
				t.Fatal(err)
			}
			s, err := b.View(0)
			if err != nil {
				t.Fatal(err)
			}
			if task := s.Tasks["T01"]; task.Status != "waiting_owner" || task.ResumeCheckSHA != "" || s.Questions["Q1"].Kind != "red_stop" {
				t.Fatalf("unsafe auto-resume: task=%+v questions=%+v", task, s.Questions)
			}
		})
	}
}

func TestReconcileFourPointRestartAndRotation(t *testing.T) {
	now := time.Now().UnixMilli()

	// Point 1: Worker running — expired lease + valid receipt retains SHA & stops run.
	t.Run("point1_worker_receipt_retained", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		spool := filepath.Join(root, "spool")
		if err := os.MkdirAll(spool, 0700); err != nil {
			t.Fatal(err)
		}
		repo := filepath.Join(root, "repo")
		writeTestReceipt(t, spool, "RUN_W1", base)

		if err := b.Change(0, "seed", func(x *book.Tx) error {
			x.Put(book.Task{ID: "T01", Project: "demo", Role: "worker", Status: "running", Worktree: repo, SHA: base})
			x.Put(book.Run{ID: "RUN_W1", Task: "T01", Role: "worker", Status: "running", Start: now - 5000})
			x.Put(book.Lease{ID: "T01", Project: "demo", Token: "tok-1", Run: "RUN_W1", Runs: []string{"RUN_W1"}, Until: now + 60000})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e := Engine{B: b, Policy: Policy{Project: "demo"}}
		if err := e.Reconcile(spool); err != nil {
			t.Fatal(err)
		}
		s, _ := b.View(0)
		if s.Runs["RUN_W1"].Status != "stopped" || s.Runs["RUN_W1"].End == 0 || s.Runs["RUN_W1"].Error != "receipt retained" {
			t.Fatalf("unexpected reconciled worker run: %+v", s.Runs["RUN_W1"])
		}
		if s.Leases["T01"].Token != "" || len(s.Questions) != 1 || s.Questions["Q1"].Kind != "red_stop" {
			t.Fatalf("expected lease cleared and red_stop asked, lease=%+v questions=%+v", s.Leases["T01"], s.Questions)
		}
	})

	// Point 2: Headless rotation — worker run 1 already ended, worker run 2 open in Lease.Runs.
	t.Run("point2_headless_rotation_preserves_closed_run", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		spool := filepath.Join(root, "spool")
		if err := os.MkdirAll(spool, 0700); err != nil {
			t.Fatal(err)
		}
		repo := filepath.Join(root, "repo")
		if err := b.Change(0, "seed", func(x *book.Tx) error {
			x.Put(book.Task{ID: "T01", Project: "demo", Role: "worker", Status: "running", Worktree: repo, SHA: base})
			x.Put(book.Run{ID: "RUN_W1", Task: "T01", Role: "worker", Status: "timeout", Start: now - 10000, End: now - 8000, Error: "timeout"})
			x.Put(book.Run{ID: "RUN_W2", Task: "T01", Role: "worker", Status: "running", Start: now - 7000})
			x.Put(book.Lease{ID: "T01", Project: "demo", Token: "tok-2", Run: "RUN_W2", Runs: []string{"RUN_W1", "RUN_W2"}, Until: now - 1000})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e := Engine{B: b, Policy: Policy{Project: "demo"}}
		if err := e.Reconcile(spool); err != nil {
			t.Fatal(err)
		}
		s, _ := b.View(0)
		if s.Runs["RUN_W1"].Status != "timeout" || s.Runs["RUN_W1"].End != now-8000 {
			t.Fatalf("closed run RUN_W1 was mutated: %+v", s.Runs["RUN_W1"])
		}
		if s.Runs["RUN_W2"].Status != "stopped" || s.Runs["RUN_W2"].End == 0 {
			t.Fatalf("open rotated run RUN_W2 not stopped: %+v", s.Runs["RUN_W2"])
		}
		if s.Leases["T01"].Token != "" {
			t.Fatalf("lease token not cleared: %+v", s.Leases["T01"])
		}
	})

	// Point 3: Parallel 5A + 5B both open in Lease.Runs — active lease with pending sibling stays open; expired stops BOTH.
	t.Run("point3_parallel_5A_5B_multi_run_reconcile", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		spool := filepath.Join(root, "spool")
		if err := os.MkdirAll(spool, 0700); err != nil {
			t.Fatal(err)
		}
		repo := filepath.Join(root, "repo")
		writeTestReceipt(t, spool, "RUN_5B", base)

		if err := b.Change(0, "seed", func(x *book.Tx) error {
			x.Put(book.Task{ID: "T01", Project: "demo", Role: "worker", Status: "reviewing", Worktree: repo, SHA: base})
			x.Put(book.Run{ID: "RUN_5A", Task: "T01", Role: "spec_critic", Status: "running", Start: now - 5000})
			x.Put(book.Run{ID: "RUN_5B", Task: "T01", Role: "critic", Status: "running", Start: now - 5000})
			x.Put(book.Lease{ID: "T01", Project: "demo", Token: "tok-3", Run: "RUN_5B", Runs: []string{"RUN_5A", "RUN_5B"}, Until: now + 60000})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e := Engine{B: b, Policy: Policy{Project: "demo"}}
		// While RUN_5A has no receipt yet and lease is unexpired, Reconcile must keep lease & both runs open.
		if err := e.Reconcile(spool); err != nil {
			t.Fatal(err)
		}
		s, _ := b.View(0)
		if s.Leases["T01"].Token == "" || s.Runs["RUN_5A"].End != 0 || s.Runs["RUN_5B"].End != 0 {
			t.Fatalf("unexpired lease with pending 5A sibling should remain active: lease=%+v 5A=%+v 5B=%+v", s.Leases["T01"], s.Runs["RUN_5A"], s.Runs["RUN_5B"])
		}

		// Once lease expires -> Reconcile must stop BOTH 5A and 5B and retain 5B receipt.
		if err := b.Change(0, "expire", func(x *book.Tx) error {
			l := x.Leases["T01"]
			l.Until = now - 1000
			x.Put(l)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.Reconcile(spool); err != nil {
			t.Fatal(err)
		}
		s, _ = b.View(0)
		if s.Runs["RUN_5A"].Status != "stopped" || s.Runs["RUN_5A"].End == 0 {
			t.Fatalf("expected RUN_5A stopped, got %+v", s.Runs["RUN_5A"])
		}
		if s.Runs["RUN_5B"].Status != "stopped" || s.Runs["RUN_5B"].End == 0 || s.Runs["RUN_5B"].Error != "receipt retained" {
			t.Fatalf("expected RUN_5B stopped with receipt retained, got %+v", s.Runs["RUN_5B"])
		}
		if s.Leases["T01"].Token != "" || len(s.Questions) != 1 || s.Questions["Q1"].Kind != "red_stop" {
			t.Fatalf("expected lease cleared and red_stop asked: lease=%+v q=%+v", s.Leases["T01"], s.Questions)
		}
	})

	// Point 4: Parallel 5A + 5B + Arbiter rotation — 5A/5B finished, arbiter open in Lease.Runs.
	t.Run("point4_arbiter_rotation_reconcile", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		spool := filepath.Join(root, "spool")
		if err := os.MkdirAll(spool, 0700); err != nil {
			t.Fatal(err)
		}
		repo := filepath.Join(root, "repo")
		if err := b.Change(0, "seed", func(x *book.Tx) error {
			x.Put(book.Task{ID: "T01", Project: "demo", Role: "worker", Status: "arbitrating", Worktree: repo, SHA: base})
			x.Put(book.Run{ID: "RUN_5A", Task: "T01", Role: "spec_critic", Status: "ok", Verdict: "APPROVE", Start: now - 9000, End: now - 7000})
			x.Put(book.Run{ID: "RUN_5B", Task: "T01", Role: "critic", Status: "ok", Verdict: "DEADLOCK", Start: now - 9000, End: now - 6000})
			x.Put(book.Run{ID: "RUN_ARB", Task: "T01", Role: "arbiter", Status: "running", Start: now - 5000, ArbiterTargetRunID: "RUN_5B"})
			x.Put(book.Lease{ID: "T01", Project: "demo", Token: "tok-4", Run: "RUN_ARB", Runs: []string{"RUN_5A", "RUN_5B", "RUN_ARB"}, Until: now - 1000})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e := Engine{B: b, Policy: Policy{Project: "demo"}}
		if err := e.Reconcile(spool); err != nil {
			t.Fatal(err)
		}
		s, _ := b.View(0)
		if s.Runs["RUN_5A"].Status != "ok" || s.Runs["RUN_5B"].Status != "ok" {
			t.Fatalf("finished 5A/5B runs were mutated: 5A=%+v 5B=%+v", s.Runs["RUN_5A"], s.Runs["RUN_5B"])
		}
		if s.Runs["RUN_ARB"].Status != "stopped" || s.Runs["RUN_ARB"].End == 0 {
			t.Fatalf("open arbiter run not stopped: %+v", s.Runs["RUN_ARB"])
		}
		if s.Leases["T01"].Token != "" || !slices.Equal(s.Leases["T01"].Runs, []string{"RUN_5A", "RUN_5B", "RUN_ARB"}) || s.Questions["Q1"].Kind != "red_stop" {
			t.Fatalf("unexpected arbiter reconcile: lease=%+v questions=%+v", s.Leases["T01"], s.Questions)
		}
	})
}

func TestDualReviewBundleContinuityAndFailClosed(t *testing.T) {
	seedDualTaskWithReview := func(t *testing.T, root, base string, b *book.Book, sr book.SpecReview) {
		t.Helper()
		if err := b.Change(0, "seed_bundle_case", func(x *book.Tx) error {
			sr.At = x.At
			x.Put(sr)
			x.Put(book.Request{
				ID: "R1", Project: "demo", Title: "Bundle continuity", Outcome: "Done", Raw: "Bundle continuity",
				Profile: book.ProfileFeature, Status: "active", Priority: 2, Created: x.At,
			})
			x.Put(book.Task{
				ID: "T01", Request: "R1", Project: "demo", Profile: book.ProfileFeature,
				Title: "Bundle continuity task", DoD: "Satisfy spec", Role: "worker", Status: "queued",
				Branch: "df/T01", Effort: "high", Priority: 2, Max: 2, Created: x.At, SHA: base,
				Release: "unverified", Stage3Required: true, RequireSpecReview: true,
				SpecPath: "docs/spec.md", PlanPath: "docs/plan.md", SpecReviewID: sr.ID,
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	makeSpecReviewRecord := func(stored specreview.StoredArtifacts, specSHA, planSHA string) book.SpecReview {
		return book.SpecReview{
			ID:             "SR1",
			Project:        "demo",
			CaseID:         "case-bundle-1",
			Round:          1,
			SpecPath:       "docs/spec.md",
			PlanPath:       "docs/plan.md",
			Profile:        book.ProfileFeature,
			SpecSHA256:     specSHA,
			PlanSHA256:     planSHA,
			ManifestSHA256: strings.Repeat("c", 64),
			ReportRelPath:  stored.ReportRelPath,
			ReportSHA256:   stored.ReportSHA256,
			Status:         "pass",
			OpenFindings:   0,
			Provider:       "codex",
			Family:         "openai",
			Model:          "gpt-6.3-astra",
			AuthorFamilies: []string{"google"},
		}
	}

	specBytes := []byte("# Bundle Spec\n")
	planBytes := []byte(`{"plan_id":"bundle-test"}`)
	reportBytes := []byte(`{"case_id":"case-bundle-1","round":1,"status":"pass"}`)

	t.Run("legacy_only_df3_live_succeeds_when_both_roots_exist", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		t.Setenv("HOME", root)
		dfStore := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
		df3Store := filepath.Join(root, ".local", "state", "df3-live", "spec-reviews")
		if err := os.MkdirAll(filepath.Join(dfStore, "demo", "other-case", "round-1"), 0700); err != nil {
			t.Fatal(err)
		}
		stored, specSHA, planSHA, _ := writeTestSpecReviewBundle(t, df3Store, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		seedDualTaskWithReview(t, root, base, b, makeSpecReviewRecord(stored, specSHA, planSHA))

		h := &dualHarness{editFile: "src/legacy.go", workerEvidence: "ok", barrier: newTwoWayBarrier(30 * time.Second)}
		e := makeDualEngine(root, base, b, h, false)
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "done" || !release.Green(s, s.Proofs["P1"]) {
			t.Fatalf("expected green dual proof from legacy df3-live bundle, task=%+v proof=%+v", s.Tasks["T01"], s.Proofs["P1"])
		}
		var saw5A bool
		for _, j := range h.jobs {
			if j.Role == "spec_critic" {
				saw5A = true
				if !strings.Contains(filepath.ToSlash(j.SpecSnapshotPath), "/df3-live/spec-reviews/") ||
					!strings.Contains(filepath.ToSlash(j.PlanSnapshotPath), "/df3-live/spec-reviews/") {
					t.Fatalf("expected 5A snapshots resolved from df3-live, got spec=%q plan=%q", j.SpecSnapshotPath, j.PlanSnapshotPath)
				}
			}
		}
		if !saw5A {
			t.Fatalf("expected 5A spec_critic run, jobs=%+v", h.jobs)
		}
	})

	t.Run("production_cli_home_resolves_user_home_df3_live_and_df_live", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		t.Setenv("HOME", root)
		cliHome := filepath.Join(root, ".local", "state", "df3-live", "cli", "demo")
		if err := os.MkdirAll(cliHome, 0700); err != nil {
			t.Fatal(err)
		}
		dfStore := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
		df3Store := filepath.Join(root, ".local", "state", "df3-live", "spec-reviews")
		if err := os.MkdirAll(dfStore, 0700); err != nil {
			t.Fatal(err)
		}
		stored, specSHA, planSHA, _ := writeTestSpecReviewBundle(t, df3Store, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		seedDualTaskWithReview(t, root, base, b, makeSpecReviewRecord(stored, specSHA, planSHA))

		h := &dualHarness{editFile: "src/clihome.go", workerEvidence: "ok", barrier: newTwoWayBarrier(30 * time.Second)}
		e := makeDualEngine(root, base, b, h, false)
		e.Home = cliHome
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "done" || !release.Green(s, s.Proofs["P1"]) {
			t.Fatalf("expected green dual proof via os.UserHomeDir fallback, task=%+v proof=%+v", s.Tasks["T01"], s.Proofs["P1"])
		}
	})

	t.Run("identical_both_roots_prefers_df_live", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		t.Setenv("HOME", root)
		dfStore := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
		df3Store := filepath.Join(root, ".local", "state", "df3-live", "spec-reviews")
		storedDF, specSHA, planSHA, _ := writeTestSpecReviewBundle(t, dfStore, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		_, _, _, _ = writeTestSpecReviewBundle(t, df3Store, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		seedDualTaskWithReview(t, root, base, b, makeSpecReviewRecord(storedDF, specSHA, planSHA))

		h := &dualHarness{editFile: "src/both.go", workerEvidence: "ok", barrier: newTwoWayBarrier(30 * time.Second)}
		e := makeDualEngine(root, base, b, h, false)
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "done" || !release.Green(s, s.Proofs["P1"]) {
			t.Fatalf("expected green dual proof when both roots have identical bundle, task=%+v proof=%+v", s.Tasks["T01"], s.Proofs["P1"])
		}
		for _, j := range h.jobs {
			if j.Role == "spec_critic" {
				if !strings.Contains(filepath.ToSlash(j.SpecSnapshotPath), "/df-live/spec-reviews/") {
					t.Fatalf("expected df-live preferred when both roots match, got %q", j.SpecSnapshotPath)
				}
			}
		}
	})

	t.Run("partial_copy_in_df_live_fails_closed_even_when_df3_live_complete", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		t.Setenv("HOME", root)
		dfStore := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
		df3Store := filepath.Join(root, ".local", "state", "df3-live", "spec-reviews")
		dfArt, _, _, _ := writeTestSpecReviewBundle(t, dfStore, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		stored3, specSHA, planSHA, _ := writeTestSpecReviewBundle(t, df3Store, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		if err := os.Remove(dfArt.ReportAbsPath); err != nil {
			t.Fatal(err)
		}
		seedDualTaskWithReview(t, root, base, b, makeSpecReviewRecord(stored3, specSHA, planSHA))

		h := &dualHarness{editFile: "src/partial.go", workerEvidence: "ok"}
		e := makeDualEngine(root, base, b, h, false)
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "waiting_owner" || s.Questions["Q1"].Kind != "red_stop" || !strings.Contains(s.Questions["Q1"].Text, "SPEC_REVIEW_STALE") {
			t.Fatalf("expected fail-closed SPEC_REVIEW_STALE red_stop on partial df-live copy, task=%+v q=%+v", s.Tasks["T01"], s.Questions["Q1"])
		}
		if len(h.jobs) != 0 {
			t.Fatalf("expected zero jobs executed on fail-closed bundle error, got %+v", h.jobs)
		}
	})

	t.Run("conflicting_copy_across_df_live_and_df3_live_fails_closed", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		t.Setenv("HOME", root)
		dfStore := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
		df3Store := filepath.Join(root, ".local", "state", "df3-live", "spec-reviews")
		dfArt, _, _, _ := writeTestSpecReviewBundle(t, dfStore, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		stored3, specSHA, planSHA, _ := writeTestSpecReviewBundle(t, df3Store, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		if err := os.WriteFile(dfArt.SpecSnapPath, []byte("# Conflicting Spec\n"), 0600); err != nil {
			t.Fatal(err)
		}
		seedDualTaskWithReview(t, root, base, b, makeSpecReviewRecord(stored3, specSHA, planSHA))

		h := &dualHarness{editFile: "src/conflict.go", workerEvidence: "ok"}
		e := makeDualEngine(root, base, b, h, false)
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "waiting_owner" || s.Questions["Q1"].Kind != "red_stop" || !strings.Contains(s.Questions["Q1"].Text, "SPEC_REVIEW_STALE") {
			t.Fatalf("expected fail-closed SPEC_REVIEW_STALE red_stop on conflicting copy, task=%+v q=%+v", s.Tasks["T01"], s.Questions["Q1"])
		}
		if len(h.jobs) != 0 {
			t.Fatalf("expected zero jobs executed on conflicting bundle error, got %+v", h.jobs)
		}
	})

	t.Run("missing_bundle_fails_closed", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		t.Setenv("HOME", root)
		sr := book.SpecReview{
			ID:             "SR1",
			Project:        "demo",
			CaseID:         "case-missing-1",
			Round:          1,
			SpecPath:       "docs/spec.md",
			PlanPath:       "docs/plan.md",
			Profile:        book.ProfileFeature,
			SpecSHA256:     strings.Repeat("1", 64),
			PlanSHA256:     strings.Repeat("2", 64),
			ManifestSHA256: strings.Repeat("3", 64),
			ReportRelPath:  "demo/case-missing-1/round-1/report.json",
			ReportSHA256:   strings.Repeat("4", 64),
			Status:         "pass",
			OpenFindings:   0,
			Provider:       "codex",
			Family:         "openai",
			Model:          "gpt-6.3-astra",
			AuthorFamilies: []string{"google"},
		}
		seedDualTaskWithReview(t, root, base, b, sr)

		h := &dualHarness{editFile: "src/missing.go", workerEvidence: "ok"}
		e := makeDualEngine(root, base, b, h, false)
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "waiting_owner" || s.Questions["Q1"].Kind != "red_stop" || !strings.Contains(s.Questions["Q1"].Text, "SPEC_REVIEW_STALE") {
			t.Fatalf("expected fail-closed SPEC_REVIEW_STALE red_stop on missing bundle, task=%+v q=%+v", s.Tasks["T01"], s.Questions["Q1"])
		}
		if len(h.jobs) != 0 {
			t.Fatalf("expected zero jobs executed on missing bundle error, got %+v", h.jobs)
		}
	})

	t.Run("production_disallows_tmp_store_by_default", func(t *testing.T) {
		tmpHome, err := os.MkdirTemp("/tmp", "df-tmp-store-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmpHome) })

		root, base, b := setupProfileEnv(t, false)
		t.Setenv("HOME", tmpHome)
		dfStore := filepath.Join(tmpHome, ".local", "state", "df-live", "spec-reviews")
		stored, specSHA, planSHA, _ := writeTestSpecReviewBundle(t, dfStore, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		seedDualTaskWithReview(t, root, base, b, makeSpecReviewRecord(stored, specSHA, planSHA))

		h := &dualHarness{editFile: "src/notmp.go", workerEvidence: "ok"}
		e := makeDualEngine(root, base, b, h, false)
		e.Home = tmpHome
		e.AllowTempStoreTest = false
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "waiting_owner" || s.Questions["Q1"].Kind != "red_stop" || !strings.Contains(s.Questions["Q1"].Text, "STORE_DIR_TMP") {
			t.Fatalf("expected STORE_DIR_TMP red_stop when AllowTempStoreTest is false under /tmp, task=%+v q=%+v", s.Tasks["T01"], s.Questions["Q1"])
		}
		if len(h.jobs) != 0 {
			t.Fatalf("expected zero jobs executed on STORE_DIR_TMP error, got %+v", h.jobs)
		}
	})

	t.Run("conflicting_df3_live_fails_closed_even_when_df_live_complete", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		t.Setenv("HOME", root)
		dfStore := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
		df3Store := filepath.Join(root, ".local", "state", "df3-live", "spec-reviews")
		storedDF, specSHA, planSHA, _ := writeTestSpecReviewBundle(t, dfStore, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		df3Art, _, _, _ := writeTestSpecReviewBundle(t, df3Store, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		if err := os.WriteFile(df3Art.PlanSnapPath, []byte(`{"plan_id":"corrupt-legacy"}`), 0600); err != nil {
			t.Fatal(err)
		}
		seedDualTaskWithReview(t, root, base, b, makeSpecReviewRecord(storedDF, specSHA, planSHA))

		h := &dualHarness{editFile: "src/df3conflict.go", workerEvidence: "ok"}
		e := makeDualEngine(root, base, b, h, false)
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "waiting_owner" || s.Questions["Q1"].Kind != "red_stop" || !strings.Contains(s.Questions["Q1"].Text, "SPEC_REVIEW_STALE") {
			t.Fatalf("expected fail-closed SPEC_REVIEW_STALE red_stop on conflicting df3-live copy, task=%+v q=%+v", s.Tasks["T01"], s.Questions["Q1"])
		}
		if len(h.jobs) != 0 {
			t.Fatalf("expected zero jobs executed on conflicting df3-live bundle error, got %+v", h.jobs)
		}
	})

	t.Run("tickets_snapshot_verified_and_tampering_fails_closed", func(t *testing.T) {
		ticketsBytes := []byte("# Tickets Snapshot\n")

		// Complete bundle with tickets.snapshot in legacy df3-live succeeds when df-live also exists.
		root, base, b := setupProfileEnv(t, false)
		t.Setenv("HOME", root)
		dfStore := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
		df3Store := filepath.Join(root, ".local", "state", "df3-live", "spec-reviews")
		if err := os.MkdirAll(dfStore, 0700); err != nil {
			t.Fatal(err)
		}
		stored, specSHA, planSHA, ticketsSHA := writeTestSpecReviewBundle(t, df3Store, "demo", "case-bundle-1", 1, specBytes, planBytes, ticketsBytes, reportBytes)
		sr := makeSpecReviewRecord(stored, specSHA, planSHA)
		sr.TicketsPath = "docs/tickets.md"
		sr.TicketsSHA256 = ticketsSHA
		seedDualTaskWithReview(t, root, base, b, sr)

		h := &dualHarness{editFile: "src/tickets_ok.go", workerEvidence: "ok", barrier: newTwoWayBarrier(30 * time.Second)}
		e := makeDualEngine(root, base, b, h, false)
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "done" || !release.Green(s, s.Proofs["P1"]) {
			t.Fatalf("expected green dual proof with valid tickets.snapshot, task=%+v proof=%+v", s.Tasks["T01"], s.Proofs["P1"])
		}

		// Tampered tickets.snapshot fails closed with SPEC_REVIEW_STALE.
		root2, base2, b2 := setupProfileEnv(t, false)
		t.Setenv("HOME", root2)
		df3Store2 := filepath.Join(root2, ".local", "state", "df3-live", "spec-reviews")
		stored2, specSHA2, planSHA2, ticketsSHA2 := writeTestSpecReviewBundle(t, df3Store2, "demo", "case-bundle-1", 1, specBytes, planBytes, ticketsBytes, reportBytes)
		if err := os.WriteFile(stored2.TicketSnapPath, []byte("# Tampered Tickets\n"), 0600); err != nil {
			t.Fatal(err)
		}
		sr2 := makeSpecReviewRecord(stored2, specSHA2, planSHA2)
		sr2.TicketsPath = "docs/tickets.md"
		sr2.TicketsSHA256 = ticketsSHA2
		seedDualTaskWithReview(t, root2, base2, b2, sr2)

		h2 := &dualHarness{editFile: "src/tickets_bad.go", workerEvidence: "ok"}
		e2 := makeDualEngine(root2, base2, b2, h2, false)
		if err := e2.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s2, _ := b2.View(0)
		if s2.Tasks["T01"].Status != "waiting_owner" || s2.Questions["Q1"].Kind != "red_stop" || !strings.Contains(s2.Questions["Q1"].Text, "SPEC_REVIEW_STALE") {
			t.Fatalf("expected SPEC_REVIEW_STALE red_stop on tampered tickets.snapshot, task=%+v q=%+v", s2.Tasks["T01"], s2.Questions["Q1"])
		}
		if len(h2.jobs) != 0 {
			t.Fatalf("expected zero jobs executed on tampered tickets.snapshot, got %+v", h2.jobs)
		}
	})

	t.Run("mid_attempt_tampering_before_stage5a_fails_closed", func(t *testing.T) {
		root, base, b := setupProfileEnv(t, false)
		t.Setenv("HOME", root)
		dfStore := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
		stored, specSHA, planSHA, _ := writeTestSpecReviewBundle(t, dfStore, "demo", "case-bundle-1", 1, specBytes, planBytes, nil, reportBytes)
		seedDualTaskWithReview(t, root, base, b, makeSpecReviewRecord(stored, specSHA, planSHA))

		h := &dualHarness{
			editFile:       "src/mid_tamper.go",
			workerEvidence: "ok",
			onWorkerDone: func() {
				_ = os.WriteFile(stored.SpecSnapPath, []byte("# Tampered Before 5A\n"), 0600)
			},
		}
		e := makeDualEngine(root, base, b, h, false)
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed: %v", err)
		}
		s, _ := b.View(0)
		if s.Tasks["T01"].Status != "waiting_owner" || s.Questions["Q1"].Kind != "red_stop" || !strings.Contains(s.Questions["Q1"].Text, "SPEC_REVIEW_STALE") {
			t.Fatalf("expected SPEC_REVIEW_STALE red_stop when bundle is tampered before Stage 5A, task=%+v q=%+v", s.Tasks["T01"], s.Questions["Q1"])
		}
		for _, j := range h.jobs {
			if j.Role == "spec_critic" || j.Role == "critic" {
				t.Fatalf("expected Stage 5A/5B critics not to run after pre-5A bundle tamper, jobs=%+v", h.jobs)
			}
		}
	})
}
