package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/verify"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type bareRemoteTransport struct {
	mu           sync.Mutex
	repo         string
	bareRemote   string
	branch       string
	trace        []string
	smokeCalls   int
	deployedSHA  string
	rollbackBase string
}

func localBareGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("/usr/bin/git", append([]string{
		"--no-replace-objects",
		"-c", "core.hooksPath=/dev/null",
		"-c", "protocol.allow=never",
		"-c", "protocol.file.allow=always",
		"-c", "credential.helper=",
	}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"PATH=/usr/bin:/bin",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %v: %v (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// Every publishing fixture gets a disposable file-only remote seeded at its verified base.
func newBareRemote(t *testing.T, repo, branch, base string) *bareRemoteTransport {
	t.Helper()
	b := &bareRemoteTransport{repo: repo, bareRemote: filepath.Join(t.TempDir(), "remote.git"), branch: branch}
	if _, err := localBareGit(repo, "init", "--bare", "-b", branch, b.bareRemote); err != nil {
		t.Fatal(err)
	}
	if _, err := b.push(base); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *bareRemoteTransport) push(sha string) (string, error) {
	if b == nil {
		return "", book.ErrDenied
	}
	ref := "refs/heads/" + b.branch
	if _, err := localBareGit(b.repo, "push", b.bareRemote, sha+":"+ref); err != nil {
		return "", err
	}
	out, err := localBareGit(b.repo, "ls-remote", "--exit-code", b.bareRemote, ref)
	if err != nil || out != sha+"\t"+ref {
		return "", book.ErrDenied
	}
	return sha, nil
}

func (b *bareRemoteTransport) Step(_ context.Context, stage, sha string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trace = append(b.trace, stage)
	ref := "refs/heads/" + b.branch
	switch stage {
	case "push":
		return b.push(sha)
	case "ci":
		return sha, nil
	case "deploy":
		b.deployedSHA = sha
		return sha, nil
	case "smoke":
		b.smokeCalls++
		if b.smokeCalls == 1 {
			// Simulate live staging smoke failure on initial release T04 -> triggers automatic rollback + recovery task!
			return "", book.ErrDenied
		}
		return sha, nil
	case "rollback":
		if _, err := localBareGit(b.repo, "push", "--force", b.bareRemote, sha+":"+ref); err != nil {
			return "", err
		}
		out, err := localBareGit(b.repo, "ls-remote", "--exit-code", b.bareRemote, ref)
		if err != nil || !strings.HasPrefix(strings.TrimSpace(out), sha+"\t"+ref) {
			return "", book.ErrDenied
		}
		b.deployedSHA = sha
		b.rollbackBase = sha
		return sha, nil
	default:
		return "", book.ErrDenied
	}
}

type dagLifecycleAdapter struct {
	mu            sync.Mutex
	parallelReady chan struct{}
	arrived       int
	activeWorkers int
	peakWorkers   int
	t02Attempts   int
	workerFamily  map[string]string
	criticFamily  map[string]string
	t02CriticSeen int
}

func (d *dagLifecycleAdapter) Call(ctx context.Context, j runtime.Job) (runtime.Result, error) {
	r := runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE"}
	id := filepath.Base(j.Tree)

	switch j.Role {
	case "worker":
		d.mu.Lock()
		d.activeWorkers++
		d.peakWorkers = max(d.peakWorkers, d.activeWorkers)
		d.workerFamily[id] = j.Seat.Family
		if id == "T02" {
			d.t02Attempts++
		}
		attempt := d.t02Attempts
		isParallelPair := (id == "T02" && attempt == 1) || id == "T03"
		if isParallelPair {
			d.arrived++
			if d.arrived == 2 {
				close(d.parallelReady)
			}
		}
		d.mu.Unlock()

		defer func() {
			d.mu.Lock()
			d.activeWorkers--
			d.mu.Unlock()
		}()

		if isParallelPair {
			select {
			case <-d.parallelReady:
			case <-ctx.Done():
				return r, ctx.Err()
			case <-time.After(30 * time.Second):
				return r, fmt.Errorf("parallel DAG rendezvous timed out for %s", id)
			}
		}

		payload := "ok_" + id
		if id == "T02" {
			switch attempt {
			case 1:
				payload = "l1_fail_payload"
			case 2:
				payload = "l2_needs_fix_payload"
			default:
				payload = "v3_approved_payload"
			}
		}
		file := filepath.Join(j.Tree, id+".txt")
		if err := os.WriteFile(file, []byte(payload+"\n"), 0600); err != nil {
			return r, err
		}
		if _, err := runtime.Git(j.Tree, "add", id+".txt"); err != nil {
			return r, err
		}
		if _, err := runtime.Git(j.Tree, "commit", "-m", fmt.Sprintf("%s attempt %d", id, attempt)); err != nil {
			return r, err
		}
		sha, err := runtime.Git(j.Tree, "rev-parse", "HEAD")
		if err != nil {
			return r, err
		}
		r.SHA = sha
		r.Evidence = fmt.Sprintf("Committed %s (%s)", id, payload)

	case "check":
		cmd := exec.CommandContext(ctx, j.Args[0], j.Args[1:]...)
		cmd.Dir = j.Tree
		out, err := cmd.Output()
		r.Exit = cmd.ProcessState.ExitCode()
		r.Output = string(out)
		if err != nil && r.Exit < 1 {
			return r, err
		}

	case "critic", "spec_critic":
		if !j.ReadOnly || strings.TrimSpace(j.Diff) == "" {
			return r, book.ErrDenied
		}
		d.mu.Lock()
		wFam := d.workerFamily[id]
		if j.Role == "critic" {
			d.criticFamily[id] = j.Seat.Family
		}
		if id == "T02" && j.Role == "critic" {
			d.t02CriticSeen++
		}
		seen := d.t02CriticSeen
		d.mu.Unlock()

		// Blind L2 MUST be independent cross-family from worker.
		if wFam == "" || j.Seat.Family == wFam {
			return r, fmt.Errorf("L2 family %q collided with worker family %q on %s", j.Seat.Family, wFam, id)
		}
		if id == "T02" && j.Role == "critic" && seen == 1 {
			r.Verdict = "REQUEST_CHANGES"
			r.Finding = "P1 · Missing boundary guard in T02.txt"
			return r, nil
		}
		r.Verdict = "APPROVE"
		r.Evidence = "Cross-family blind L2 approved " + id

	default:
		return r, fmt.Errorf("unexpected role %q", j.Role)
	}
	return r, nil
}

// TestFullFactoryDAGReworkAndReleaseRollback proves the complete Darkfactory v3
// lifecycle end-to-end under -race against a disposable local bare Git remote:
//  1. Multi-task DAG: T01 -> (T02 || T03 parallel) -> T04 fan-in release.
//  2. L1 check failure -> automatic rework -> L1 pass -> independent cross-family
//     Blind L2 (REQUEST_CHANGES -> rework -> APPROVE) -> Book Proof.
//  3. Full release staging pipeline: push -> ci -> deploy -> smoke FAIL ->
//     verified rollback on disposable local bare remote -> automatic recovery
//     task T05 scheduled -> T05 passes push -> ci -> deploy -> smoke ->
//     verified_in_book Proof P2!
func TestFullFactoryDAGReworkAndReleaseRollback(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)

	repo := filepath.Join(root, "repo")
	treesRoot := filepath.Join(root, "trees")
	for _, dir := range []string{repo, treesRoot} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}

	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := runtime.Git(dir, args...)
		if err != nil {
			t.Fatalf("git %v in %s: %v", args, dir, err)
		}
		return out
	}

	git(repo, "init", "-b", "main")
	l1Script := `
const test = require('node:test');
const fs = require('node:fs');
test('l1_gate', () => {
  if (fs.existsSync('T02.txt') && fs.readFileSync('T02.txt', 'utf8').trim() === 'l1_fail_payload') {
    throw new Error('L1_REJECTED_BAD_PAYLOAD');
  }
});
`
	if err := os.WriteFile(filepath.Join(repo, "gate.cjs"), []byte(l1Script), 0600); err != nil {
		t.Fatal(err)
	}
	git(repo, "add", ".")
	git(repo, "commit", "-m", "initial base")
	baseSHA := git(repo, "rev-parse", "HEAD")
	transport := newBareRemote(t, repo, "main", baseSHA)
	bareRemote := transport.bareRemote

	b, err := book.Open(filepath.Join(root, "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	// Seed multi-task DAG: T01 -> (T02 || T03) -> T04 (release fan-in).
	err = b.Change(0, "intake", func(x *book.Tx) error {
		x.Put(book.Project{ID: enrolledProject, Name: "Lab", Rank: 1, Slots: 3, Push: true, Base: "main", DefaultProfile: book.ProfileFeature})
		req, e := x.IntakeWithProfile(enrolledProject, "Full DAG + Rework + Release Rollback Proof", "Verified in Book with rollback recovery", "", book.ProfileFeature, 1)
		if e != nil {
			return e
		}
		req.Status = "active"
		x.Put(req)

		x.Put(book.Task{ID: "T01", Request: req.ID, Project: req.Project, Profile: book.ProfileFeature, Title: "Foundation module", Role: "worker", Priority: 1, Status: "queued", Branch: "df3/T01", Effort: "high", Max: 3, Created: x.At, SHA: baseSHA, Release: "not_required"})
		x.Put(book.Task{ID: "T02", Request: req.ID, Project: req.Project, Profile: book.ProfileFeature, Title: "Parallel branch A (L1+L2 rework)", Role: "worker", Priority: 2, Deps: []string{"T01"}, Status: "waiting_deps", Branch: "df3/T02", Effort: "high", Max: 3, Created: x.At, SHA: baseSHA, Release: "not_required"})
		x.Put(book.Task{ID: "T03", Request: req.ID, Project: req.Project, Profile: book.ProfileFeature, Title: "Parallel branch B", Role: "worker", Priority: 2, Deps: []string{"T01"}, Status: "waiting_deps", Branch: "df3/T03", Effort: "high", Max: 3, Created: x.At, SHA: baseSHA, Release: "not_required"})
		x.Put(book.Task{ID: "T04", Request: req.ID, Project: req.Project, Profile: book.ProfileFeature, Title: "Fan-in integration release", Role: "release", Priority: 1, Deps: []string{"T02", "T03"}, Status: "waiting_deps", Branch: "df3/T04", Effort: "high", Max: 3, Created: x.At, SHA: baseSHA, Release: "unverified"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	adapter := &dagLifecycleAdapter{
		parallelReady: make(chan struct{}),
		workerFamily:  map[string]string{},
		criticFamily:  map[string]string{},
	}

	eng := Engine{
		B: b,
		Policy: Policy{
			Branch:       "main",
			Project:      enrolledProject,
			Repo:         repo,
			Home:         root,
			Root:         treesRoot,
			Machine:      "cloud-worker",
			LastVerified: baseSHA,
			TrustCodex:   true,
			Publish:      true,
			Seats: []runtime.Seat{
				{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
				{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
				{Provider: "devin", Family: "devin", Model: "swe-2.1"},
			},
			RoleProviders: map[string][]string{
				"worker": {"agy"},
				"critic": {"codex"},
			},
			Files: []verify.File{{Kind: "node", Path: "gate.cjs"}},
			Limits: scheduler.Limits{
				Slots:   3,
				SlotMiB: 1,
				FreeMiB: 16,
				Quota: map[string]int{
					"agy/gemini-4-neon":   80,
					"codex/gpt-6.3-astra": 70,
					"devin/swe-2.1":       60,
				},
			},
		},
		Adapter:   adapter,
		Transport: transport,
	}

	// Tick 1: T01 runs and finishes (T02 and T03 are blocked on T01).
	if err := eng.Tick(t.Context()); err != nil {
		t.Fatalf("tick 1 (T01): %v", err)
	}
	s1, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Tasks["T01"].Status != "done" || s1.Tasks["T02"].Status != "waiting_deps" || s1.Tasks["T03"].Status != "waiting_deps" {
		t.Fatalf("after T01 unexpected statuses: T01=%s T02=%s T03=%s", s1.Tasks["T01"].Status, s1.Tasks["T02"].Status, s1.Tasks["T03"].Status)
	}

	// Tick 2: T02 and T03 execute in parallel! T03 completes, T02 fails L1 -> rework #1.
	if err := eng.Tick(t.Context()); err != nil {
		t.Fatalf("tick 2 (T02||T03): %v", err)
	}
	s2, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if adapter.peakWorkers < 2 {
		t.Fatalf("expected parallel execution peak >= 2, got %d", adapter.peakWorkers)
	}
	if s2.Tasks["T03"].Status != "done" || s2.Tasks["T02"].Status != "rework" || s2.Tasks["T02"].Rework != 1 {
		t.Fatalf("after tick 2 unexpected states: T02=%+v T03=%+v", s2.Tasks["T02"], s2.Tasks["T03"])
	}

	// Tick 3: T02 rework #1 passes L1 -> Blind L2 returns REQUEST_CHANGES -> rework #2.
	if err := eng.Tick(t.Context()); err != nil {
		t.Fatalf("tick 3 (T02 L2 REQUEST_CHANGES): %v", err)
	}
	s3, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if s3.Tasks["T02"].Status != "rework" || s3.Tasks["T02"].Rework != 2 || !strings.Contains(s3.Tasks["T02"].Feedback, "P1") {
		t.Fatalf("expected T02 L2 REQUEST_CHANGES rework=2, got %+v", s3.Tasks["T02"])
	}

	// Tick 4: T02 rework #2 passes L1 + Blind L2 APPROVE -> done!
	if err := eng.Tick(t.Context()); err != nil {
		t.Fatalf("tick 4 (T02 APPROVE): %v", err)
	}
	s4, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if s4.Tasks["T02"].Status != "done" || s4.Tasks["T04"].Status != "waiting_deps" {
		t.Fatalf("after tick 4 unexpected states: T02=%s T04=%s", s4.Tasks["T02"].Status, s4.Tasks["T04"].Status)
	}

	// Tick 5: T04 fan-in release integrates T02+T03 -> push -> ci -> deploy -> smoke FAIL -> rollback -> schedules recovery T05!
	if err := eng.Tick(t.Context()); err != nil {
		t.Fatalf("tick 5 (T04 release smoke fail + rollback): %v", err)
	}
	s5, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(transport.trace, ","); got != "push,ci,deploy,smoke,rollback" {
		t.Fatalf("unexpected release rollback trace: got %q", got)
	}
	if transport.rollbackBase != baseSHA {
		t.Fatalf("expected rollback to base %s, got %s", baseSHA, transport.rollbackBase)
	}
	remoteOut, err := localBareGit(repo, "ls-remote", bareRemote, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	remoteHeadAfterRollback := strings.Fields(remoteOut)[0]
	if remoteHeadAfterRollback != baseSHA {
		t.Fatalf("bare remote was not rolled back to base %s, got %s", baseSHA, remoteHeadAfterRollback)
	}
	p1 := s5.Proofs["P1"]
	if p1.Task != "T04" || p1.Failed != "smoke" || p1.Rollback != baseSHA || release.Verified(s5, p1) {
		t.Fatalf("unexpected failed release proof P1: %+v", p1)
	}
	t05 := s5.Tasks["T05"]
	if t05.ID != "T05" || t05.Role != "recovery" || t05.Parent != "T04" || t05.Status != "queued" || t05.Priority != 1 || t05.Feedback != "smoke" {
		t.Fatalf("expected recovery task T05 scheduled, got %+v", t05)
	}
	if d1 := s5.Decisions["D1"]; d1.Actor != "recovery" || d1.Failure != "P1" || d1.Task != "T05" {
		t.Fatalf("expected recovery decision D1, got %+v", d1)
	}

	// Tick 6: Recovery task T05 executes -> L1 -> Blind L2 APPROVE -> push -> ci -> deploy -> smoke PASS -> verified_in_book Proof P2!
	if err := eng.Tick(t.Context()); err != nil {
		t.Fatalf("tick 6 (T05 recovery release): %v", err)
	}
	finalState, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(transport.trace, ","); got != "push,ci,deploy,smoke,rollback,push,ci,deploy,smoke" {
		t.Fatalf("unexpected full release+recovery trace: %q", got)
	}
	p2 := finalState.Proofs["P2"]
	if !release.Verified(finalState, p2) || p2.Task != "T05" || p2.Push != p2.SHA || p2.CI != p2.SHA || p2.Deploy != p2.SHA || p2.Smoke != p2.SHA || p2.Rollback != "" || p2.Failed != "" {
		t.Fatalf("expected verified Book Proof P2, got %+v", p2)
	}
	if finalState.Tasks["T05"].Status != "done" || finalState.Tasks["T05"].Release != "verified_in_book" || finalState.Tasks["T05"].Verified != p2.SHA {
		t.Fatalf("expected T05 verified_in_book, got %+v", finalState.Tasks["T05"])
	}
	if finalState.Requests["R1"].Status != "done" {
		t.Fatalf("expected R1 status done, got %+v", finalState.Requests["R1"])
	}

	// Verify disposable bare remote received final verified SHA with all DAG fan-in files intact.
	finalOut, err := localBareGit(repo, "ls-remote", bareRemote, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	remoteHeadFinal := strings.Fields(finalOut)[0]
	if remoteHeadFinal != p2.SHA {
		t.Fatalf("bare remote final HEAD %s != verified proof SHA %s", remoteHeadFinal, p2.SHA)
	}
	for _, wantFile := range []string{"T01.txt", "T02.txt", "T03.txt", "T04.txt", "T05.txt"} {
		content := git(repo, "show", p2.SHA+":"+wantFile)
		if strings.TrimSpace(content) == "" {
			t.Fatalf("missing DAG artifact %s in final verified commit %s", wantFile, p2.SHA)
		}
		if wantFile == "T02.txt" && strings.TrimSpace(content) != "v3_approved_payload" {
			t.Fatalf("T02.txt did not carry final post-rework content: %q", content)
		}
	}

	// Verify strict cross-family Blind L2 across every task.
	for _, taskID := range []string{"T01", "T02", "T03", "T04", "T05"} {
		if adapter.workerFamily[taskID] != "google" || adapter.criticFamily[taskID] != "openai" {
			t.Fatalf("cross-family mismatch on %s: worker=%q critic=%q", taskID, adapter.workerFamily[taskID], adapter.criticFamily[taskID])
		}
	}
}

func TestFullLifecyclePostCutoverDualReviewAndRecovery(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)

	repo := filepath.Join(root, "repo")
	treesRoot := filepath.Join(root, "trees")
	for _, dir := range []string{repo, treesRoot} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := runtime.Git(dir, args...)
		if err != nil {
			t.Fatalf("git %v in %s: %v", args, dir, err)
		}
		return out
	}
	git(repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Dual Lifecycle\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(repo, "add", ".")
	git(repo, "commit", "-m", "initial base")
	baseSHA := git(repo, "rev-parse", "HEAD")
	tr := newBareRemote(t, repo, "main", baseSHA)

	b, err := book.Open(filepath.Join(root, "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	t.Setenv("HOME", root)
	manifest := strings.Repeat("d", 64)
	storeDir := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
	stored, specSHA, planSHA, _ := writeTestSpecReviewBundle(
		t,
		storeDir,
		enrolledProject,
		"case-lab-1",
		1,
		[]byte("# Lab Dual Release Spec\n"),
		[]byte(`{"plan_id":"lab-dual-1"}`),
		nil,
		[]byte(`{"case_id":"case-lab-1","round":1,"status":"pass"}`),
	)
	if err := b.Change(0, "seed_dual_lifecycle", func(x *book.Tx) error {
		x.Put(book.Project{ID: enrolledProject, Name: "Lab", Rank: 1, Slots: 2, Push: true, Base: "main", DefaultProfile: book.ProfileFeature})
		x.Put(book.SpecReview{
			ID: "SR1", Project: enrolledProject, CaseID: "case-lab-1", Round: 1,
			SpecPath: "docs/spec.md", PlanPath: "docs/plan.md", Profile: book.ProfileFeature,
			SpecSHA256: specSHA, PlanSHA256: planSHA,
			ManifestSHA256: manifest, ReportRelPath: stored.ReportRelPath, ReportSHA256: stored.ReportSHA256,
			Status: "pass", OpenFindings: 0,
			Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
			AuthorFamilies: []string{"google"}, At: x.At,
		})
		x.Put(book.Request{
			ID: "R1", Project: enrolledProject, Title: "Post-cutover dual release", Outcome: "Verified",
			Raw: "Dual release", Profile: book.ProfileFeature, Status: "active", Priority: 1, Created: x.At,
		})
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: enrolledProject, Profile: book.ProfileFeature,
			Title: "Dual release", Role: "release", Status: "queued",
			Branch: "df3/T01", Effort: "high", Priority: 1, Max: 2,
			Created: x.At, SHA: baseSHA, Release: "unverified",
			Stage3Required: true, RequireSpecReview: true,
			SpecPath: "docs/spec.md", PlanPath: "docs/plan.md", SpecReviewID: "SR1",
			AllowedPaths: []string{"src/"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	h := &dualHarness{editFile: "src/release.go", barrier: newTwoWayBarrier(30 * time.Second)}
	eng := Engine{
		B: b,
		Policy: Policy{
			Branch: "main", Project: enrolledProject, Repo: repo, Home: root, Root: treesRoot,
			Machine: "cloud-worker", LastVerified: baseSHA, TrustCodex: true, Publish: true,
			AllowTempStoreTest: true,
			Stage3CutoverAt:    1000, L1Cmd: "true", Scope: []string{"src/"},
			Seats: []runtime.Seat{
				{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
				{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
				{Provider: "devin", Family: "devin", Model: "swe-2.1"},
			},
			Limits: scheduler.Limits{
				Slots: 2, SlotMiB: 1, FreeMiB: 8,
				Quota: map[string]int{
					"agy/gemini-4-neon":   90,
					"codex/gpt-6.3-astra": 85,
					"devin/swe-2.1":       80,
				},
			},
		},
		Adapter:   h,
		Transport: tr,
	}

	// Tick 1: T01 passes parallel 5A+5B -> fails first smoke -> rolls back -> schedules recovery T02 inheriting all 10 fields.
	if err := eng.Tick(t.Context()); err != nil {
		t.Fatalf("tick 1 failed: %v", err)
	}
	s1, _ := b.View(0)
	if p1 := s1.Proofs["P1"]; p1.L2 == "" || p1.L2Spec == "" || p1.ManifestSHA256 != manifest || p1.AttemptID == "" {
		t.Fatalf("expected dual proof P1 on T01, got %+v", p1)
	}
	t02 := s1.Tasks["T02"]
	if t02.Role != "recovery" || !t02.Stage3Required || !t02.RequireSpecReview || t02.SpecReviewID != "SR1" || t02.PlanPath != "docs/plan.md" || len(t02.AllowedPaths) != 1 || t02.AllowedPaths[0] != "src/" {
		t.Fatalf("recovery T02 missing inherited fields: %+v", t02)
	}

	// Tick 2: Recovery T02 passes fresh parallel 5A+5B barrier -> smoke passes -> verified_in_book Proof P2!
	h.mu.Lock()
	h.barrier = newTwoWayBarrier(30 * time.Second)
	h.mu.Unlock()
	if err := eng.Tick(t.Context()); err != nil {
		t.Fatalf("tick 2 (recovery T02) failed: %v", err)
	}
	s2, _ := b.View(0)
	p2 := s2.Proofs["P2"]
	if !release.Verified(s2, p2) || p2.L2Spec == "" || p2.ManifestSHA256 != manifest || p2.AttemptID == "" {
		t.Fatalf("expected verified dual recovery proof P2, got %+v", p2)
	}
	if s2.Requests["R1"].Status != "done" || s2.Tasks["T02"].Release != "verified_in_book" {
		t.Fatalf("expected R1 done and T02 verified_in_book, got R1=%+v T02=%+v", s2.Requests["R1"], s2.Tasks["T02"])
	}
}
