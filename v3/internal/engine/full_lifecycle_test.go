package engine

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/verify"
	"encoding/hex"
	"encoding/json"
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
		// This legacy embedded simulation restores only the installation;
		// never rewind Git. The native drill below publishes the checked R.
		out, err := localBareGit(b.repo, "ls-remote", "--exit-code", b.bareRemote, ref)
		if err != nil || out != b.deployedSHA+"\t"+ref {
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
//     simulated artifact restoration without rewriting Git -> automatic recovery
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
	p1 := s5.Proofs["P1"]
	if remoteHeadAfterRollback != p1.SHA || transport.deployedSHA != baseSHA {
		t.Fatal("embedded restore moved Git or failed to restore B")
	}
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

// Exercise the actual Pipeline (including publication's disposable Git dir),
// never a network endpoint. Only the HTTPS helper inside this networkless
// namespace is replaced: upload-pack and receive-pack use a private bare repo.
func isolatedPublisher(t *testing.T) bool {
	t.Helper()
	if os.Args[0] == "/engine.test" {
		if _, err := os.Stat("/pack"); err != nil {
			t.Fatal("missing isolated pack helper")
		}
		for _, role := range []string{"AUTHOR", "COMMITTER"} {
			t.Setenv("GIT_"+role+"_NAME", "Factory")
			t.Setenv("GIT_"+role+"_EMAIL", "factory@localhost")
		}
		return true
	}
	// Each subtest owns a different mount, PID and network namespace.
	t.Parallel()
	dir := t.TempDir()
	tool := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	helper := tool("remote", `
[ "$2" = https://github.com/example/agent-catalog.git ]
exec /usr/lib/git-core/git-remote-ext "$1" '/pack %S'
`)
	pack := tool("pack", `
case "$1" in
 git-upload-pack)
    if [ -f /tmp/withhold-push ]; then
        case "$PWD" in /tmp/df3-publish-*) ;; *) exit 1 ;; esac
        printf '%s' "$PWD" > /tmp/withhold-push
        mv "$PWD" /tmp/held-publish
    fi ;;
 git-receive-pack) echo push >> /tmp/sends ;;
 *) exit 1 ;;
esac
unset GIT_DIR GIT_OBJECT_DIRECTORY GIT_WORK_TREE GIT_ALTERNATE_OBJECT_DIRECTORIES
exec /usr/bin/"$1" /tmp/remote.git
`)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "/usr/bin/bwrap", "--die-with-parent", "--unshare-user", "--unshare-pid", "--unshare-net",
		"--clearenv", "--setenv", "PATH", "/usr/bin:/bin", "--setenv", "GOMAXPROCS", "2", "--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--chdir", "/tmp",
		"--ro-bind", helper, "/usr/lib/git-core/git-remote-http", "--ro-bind", pack, "/pack",
		"--ro-bind", exe, "/engine.test", "/engine.test", "-test.v", "-test.run=^"+strings.ReplaceAll(t.Name(), "/", "$/^")+"$", "-test.failfast")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated native publication: %v\n%s", err, out)
	}
	t.Logf("%s", out)
	return false
}

type stagedPublisher struct {
	*mergeRig
	plan           release.Target
	key            ed25519.PrivateKey
	binding        book.ReleaseBinding
	dir, cut, when string
	failSmoke      bool
	probes         int
}

func (f *stagedPublisher) write(name, body string, mode os.FileMode) {
	f.must(os.WriteFile(filepath.Join(f.dir, name), []byte(body), mode))
}

func (f *stagedPublisher) read(name string) string {
	raw, err := os.ReadFile(filepath.Join(f.dir, name))
	f.must(err)
	return string(raw)
}

func newStagedPublisher(t *testing.T, rejectInverse bool) *stagedPublisher {
	t.Helper()
	m := newMergeRig(t, true, book.ProfileHardened)
	m.L1Cmd = "test -f README.md && (test -f src/a || test ! -d src)"
	if rejectInverse {
		m.L1Cmd = "test -f src/a" // S passes, isolated R must fail
	}
	m.run("T01")
	m.Policy = barePolicy(m.Policy)
	m.must(os.Mkdir(filepath.Join(m.Home, "spool"), 0700))
	m.must(os.Symlink(m.remote.bareRemote, "/tmp/remote.git"))
	t.Cleanup(func() { m.must(os.Remove("/tmp/remote.git")) })
	m.must(os.WriteFile("/tmp/sends", nil, 0600))
	f := &stagedPublisher{mergeRig: m, dir: t.TempDir()}
	m.must(os.Chmod(f.dir, 0700))
	f.write("installed", m.base, 0600)
	f.write("trace", "", 0600)
	for _, stage := range []string{"ci", "deploy", "smoke"} {
		f.write(stage, `#!/bin/sh
set -eu
echo "$1" >> trace
cat
`, 0700)
	}
	f.write("rollback", `#!/bin/sh
set -eu
[ "$1" = rollback ] && [ -f restore.json ] || exit 1
echo restore >> trace
printf '%s' "$2" > installed
printf '%s\n' "$2"
`, 0700)
	f.authorize("T01")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if got := releaseRemoteHead(ctx, f.Transport.(release.Pipeline)); got != f.base {
		t.Fatalf("unreachable disposable remote: got %q", got)
	}
	return f
}

func (f *stagedPublisher) authorize(task string) {
	sha := f.approve(task)
	s := f.state()
	t := s.Tasks[task]
	p, ok := reconstructGreenProofAt(s, t, t.PinnedMain, f.base, f.Branch, f.checks(), f.Stage3CutoverAt)
	if !ok || p.SHA != sha || s.Checks[p.L1].SHA != sha {
		f.t.Fatal("missing approved candidate L1 receipt")
	}
	pub, key, err := ed25519.GenerateKey(nil)
	f.must(err)
	f.key = key
	f.binding = book.ReleaseBinding{Project: f.Project, Task: task, AttemptID: p.AttemptID, SHA: sha}
	f.plan = release.Target{Project: f.Project, Repo: f.Repo, Branch: f.Branch, SHA: sha, Base: f.base,
		Remote: "https://github.com/example/agent-catalog.git", AskPass: filepath.Join(f.dir, "askpass"), SmokeAction: f.SmokeCmd, SmokeTimeout: time.Minute}
	entry, err := os.ReadFile(filepath.Join(t.Worktree, "src/a"))
	f.must(err)
	f.plan.ManifestSHA256 = f.writeSite(pub, s.Checks[p.L1], entry)
	f.bind()
}

// Pin the exact site.json bytes, including the independent binding and L1
// receipt. The catalog action has no additional probe pins.
func (f *stagedPublisher) writeSite(pub ed25519.PublicKey, check book.Check, entry []byte) string {
	revision, primary := filepath.Join(f.Home, "revision"), filepath.Join(f.Home, "team-lead-contract")
	artifacts := func(sha string, data []byte) map[string]string {
		return map[string]string{revision: sha256Hex([]byte(sha + "\n")), primary: sha256Hex(data)}
	}
	stub, err := os.ReadFile("/usr/bin/false")
	f.must(err)
	tools := map[string]string{}
	for _, name := range []string{"observe", "checks", f.SmokeCmd} {
		f.write(name, string(stub), 0700)
		tools[name] = sha256Hex(stub)
	}
	f.write("askpass", string(stub), 0700)
	hooks := map[string]string{}
	for _, name := range []string{"askpass", "ci", "deploy", "smoke", "rollback"} {
		hooks[name] = sha256Hex([]byte(f.read(name)))
	}
	binding, err := json.Marshal(map[string]any{
		"id": f.ReleaseBinding, "project": f.Project, "repo": f.Repo, "owner": "example", "remote": f.plan.Remote,
		"visibility": "public", "branch": f.Branch, "machine": f.Machine, "terminalmachine": "isolated",
		"lastverified": f.base, "artifacts": artifacts(f.base, []byte("baseline entry\n")), "sha256": hooks,
	})
	f.must(err)
	f.write("binding.json", string(binding), 0600)
	l1, err := json.Marshal(check)
	f.must(err)
	manifest, err := json.Marshal(map[string]any{
		"binding_sha256": sha256Hex(binding), "task": f.binding.Task, "attempt": f.binding.AttemptID,
		"candidate": f.plan.SHA, "l1_sha256": sha256Hex(l1), "artifacts": artifacts(f.plan.SHA, entry),
		"revision": revision, "primary": primary, "tools": tools, "probe": map[string]string{}, "activation_key": hex.EncodeToString(pub),
	})
	f.must(err)
	f.write("site.json", string(manifest), 0600)
	return sha256Hex(manifest)
}

func (f *stagedPublisher) bind() {
	target := release.RemoteBinding{Remote: f.plan.Remote, Visibility: "public"}
	f.Adapter = runtime.Gateway{Dir: filepath.Join(f.Home, "spool"), Runner: "/usr/bin/true", Idle: time.Minute, Wall: time.Minute,
		Interactive: &runtime.Interactive{Machine: "isolated"}}
	f.Transport = release.Pipeline{Branch: f.Branch, Project: f.Project, Repo: f.Repo, Binding: target, Runner: f,
		Native:        release.Native{Remote: f.plan.Remote, AskPass: f.plan.AskPass},
		ObserveRemote: func(context.Context, string) (release.RemoteBinding, error) { return target, nil },
		RollbackL1: func(context.Context, string, string, string) ([]byte, error) {
			f.t.Fatal("the engine used a supplied rollback bypass")
			return nil, book.ErrDenied
		}}
	f.must(f.Validate())
}

func (f *stagedPublisher) Plan(sha string) (release.Target, error) {
	if f.cut != "" {
		v := f.state().LastReleaseStep(f.Project)
		if v.Stage == f.cut && (f.when == "before" && v.Outcome == book.ReleaseIntent || f.when == "recorded" && v.Outcome != book.ReleaseIntent ||
			f.when == "after" && v.Outcome == book.ReleaseIntent && f.didAct(v)) {
			panic(f) // stop between durable facts, never inside a Book callback
		}
	}
	target := f.plan
	if sha == target.Base {
		target.SHA, target.ManifestSHA256 = sha, strings.Repeat("b", 64)
	} else if sha != target.SHA {
		return release.Target{}, book.ErrDenied
	}
	return target, nil
}

func (f *stagedPublisher) Hygiene(_ context.Context, repo, base, sha string) error {
	if repo != f.Repo || base != f.base || sha != f.plan.SHA && !exactInverse(repo, base, f.plan.SHA, sha) {
		return book.ErrDenied
	}
	return nil
}

func (f *stagedPublisher) Installed(_ context.Context, stage string, target release.Target) (string, error) {
	if f.cut == book.ReleaseReset && stage == book.ReleasePush {
		// The preflight upload-pack already has its cwd. Move that private
		// directory out of reach so the following push fails at Cmd.Start,
		// then restore it for the pipeline's independent post-send read.
		const marker = "/tmp/withhold-push"
		dir, err := os.ReadFile(marker)
		if os.IsNotExist(err) {
			f.must(os.WriteFile(marker, nil, 0600))
		} else {
			f.must(err)
			f.must(os.Rename("/tmp/held-publish", string(dir)))
			f.must(os.Remove(marker))
		}
	}
	if stage == book.ReleaseSmoke && target.SHA == f.base {
		f.probes++
	}
	return f.read("installed"), nil
}

func (f *stagedPublisher) Activation(context.Context) ([]byte, error) {
	sha, stage := f.read("installed"), book.ReleaseDeploy
	if sha == f.base {
		stage = book.ReleaseRestore
	}
	return []byte(fmt.Sprintf(`{"active_sha":%q,"deployment_key":%q,"manifest_sha256":%q}`, sha, f.binding.StageKey(stage), f.plan.ManifestSHA256)), nil
}

func (f *stagedPublisher) sign(stage, sha, head string) {
	id := f.binding.StageKey(stage)
	line := fmt.Sprintf(`{"stage":%q,"key":%q,"manifest":%q,"sha":%q,"head":%q,"nonce":%q,"previous":0}`+"\n",
		stage, id, f.plan.ManifestSHA256, sha, head, sha256Hex([]byte(rand.Text())))
	sig := ed25519.Sign(f.key, []byte(line+"active\n0\n"))
	ack := fmt.Sprintf(`{"key":%q,"sha":%q,"state":"active","pid":0,"signature":%q}`, id, sha, hex.EncodeToString(sig))
	f.write("activation-"+id+".jsonl", line+ack, 0600)
}

func (f *stagedPublisher) Run(ctx context.Context, inv release.Invocation) ([]byte, error) {
	v := f.state().LastReleaseStep(f.Project)
	if v.ID != inv.Key || v.Outcome != book.ReleaseIntent || v.Stage != inv.Stage || inv.Key != f.binding.StageKey(inv.Stage) {
		return nil, book.ErrDenied
	}
	raw, err := inv.Execute(ctx, f.plan)
	var fields map[string]any
	if err != nil || json.Unmarshal(raw, &fields) != nil {
		return nil, book.ErrDenied
	}
	switch inv.Stage {
	case book.ReleaseCI:
		fields["l1"], fields["remote_checks"] = true, true
	case book.ReleaseDeploy:
		f.write("installed", inv.SHA, 0600)
		f.sign(inv.Stage, inv.SHA, inv.SHA)
		fields["activated"] = true
	case book.ReleaseSmoke:
		fields["healthy"] = !f.failSmoke
		if f.failSmoke {
			fields["log_sha256"] = strings.Repeat("c", 64)
		}
	}
	return json.Marshal(fields)
}

func (f *stagedPublisher) didAct(v book.ReleaseStep) bool {
	switch v.Stage {
	case book.ReleaseMerge, book.ReleaseReset, book.ReleaseRevertFF:
		return f.mainSHA() != v.Expected.Local
	case book.ReleasePush, book.ReleaseRevertPush:
		return f.git(f.remote.bareRemote, "rev-parse", "refs/heads/main") != v.Expected.Remote
	case book.ReleaseCI, book.ReleaseDeploy:
		return strings.Contains(f.read("trace"), v.Stage)
	case book.ReleaseSmoke:
		return strings.Contains(f.read("trace"), f.SmokeCmd)
	case book.ReleaseCompensate:
		results, err := filepath.Glob(filepath.Join(f.Home, "spool", "*.result"))
		f.must(err)
		return len(results) == 1
	case book.ReleaseRestore:
		return f.read("installed") == f.base
	case book.ReleaseProbe:
		return f.probes == 1
	}
	return false
}

func (f *stagedPublisher) interrupt(stage, when string) {
	f.t.Helper()
	f.cut, f.when = stage, when
	before := len(f.state().Proofs)
	defer func() {
		got := recover()
		if got != nil && got != f {
			panic(got)
		}
		f.cut = ""
		s := f.state()
		last := s.LastReleaseStep(f.Project)
		if got != f || last.Stage != stage || len(s.Proofs) != before || s.Tasks[f.binding.Task].Status != "releasing" {
			f.t.Fatalf("missed %s/%s: last=%s/%s, questions=%+v, trace=%s", stage, when, last.Stage, last.Outcome, s.Questions, f.read("trace"))
		}
	}()
	f.run(f.binding.Task)
}

func (f *stagedPublisher) counters() string {
	sends, err := os.ReadFile("/tmp/sends")
	f.must(err)
	return fmt.Sprintf("%s/%s/%d", sends, f.read("trace"), f.probes)
}

func (f *stagedPublisher) recoverTwice() book.State {
	f.t.Helper()
	before := f.counters()
	var s book.State
	for i := range 2 {
		f.restart()
		f.bind()
		f.reconcile()
		current := f.state()
		if current.Leases[f.binding.Task].Token != "" || f.counters() != before || i == 1 && current.Seq != s.Seq {
			f.t.Fatalf("restart %d repeated an effect or release disposition: %q -> %q", i, before, f.counters())
		}
		s = current
	}
	return s
}

func (f *stagedPublisher) assertFrozen(s book.State) {
	f.t.Helper()
	q := s.Questions["Q2"]
	if len(s.Questions) != 2 || q.Status != "open" || q.Kind != "red_stop" || !strings.HasPrefix(q.Text, "RELEASE_UNCERTAIN") ||
		s.Tasks["T01"].Status != "waiting_owner" || len(s.Proofs) != 0 || len(s.Tasks) != 1 || s.Requests["R1"].Closed != 0 ||
		releaseLaneOpen(s, book.Task{ID: "next", Project: f.Project, Role: "release"}) {
		f.t.Fatalf("unresolved release was not fenced: %+v", s.Questions)
	}
}

func testAcceptedRestart(t *testing.T) {
	f := newStagedPublisher(t, false)
	before := f.git(f.Repo, "reflog", "show", "refs/heads/main")
	f.interrupt(book.ReleaseAccepted, "recorded")
	cut := f.state()
	root := cut.LastReleaseStep(f.Project)
	if len(cut.ReleaseSteps) != 1 || root.ID != f.binding.StageKey(book.ReleaseAccepted) || root.Outcome != book.ReleaseAccepted ||
		root.Candidate.SHA != f.plan.SHA || root.TargetManifestSHA256 != f.plan.ManifestSHA256 || !release.Green(cut, root.Candidate) {
		t.Fatal("expected only the accepted candidate, before any merge intent")
	}
	s := f.recoverTwice()
	f.assertFrozen(s) // acceptance alone never grants a replacement writer a merge
	f.assertRuns(f.binding.Task, 1, 1)
	if len(s.ReleaseSteps) != 1 || s.LastReleaseStep(f.Project) != root || f.counters() != "//0" ||
		f.mainSHA() != f.base || f.git(f.Repo, "reflog", "show", "refs/heads/main") != before ||
		f.git(f.remote.bareRemote, "rev-parse", "refs/heads/main") != f.base || f.read("installed") != f.base {
		t.Fatal("acceptance restart created an intent or changed the baseline")
	}
}

func TestReleaseCrashBoundaries(t *testing.T) {
	// Interrupt after the intent, after the real action but before the
	// observation, and after the result. Final results are tested separately.
	for _, stage := range []string{book.ReleaseAccepted, book.ReleaseMerge, book.ReleasePush, book.ReleaseCI, book.ReleaseDeploy,
		book.ReleaseSmoke, book.ReleaseCompensate, book.ReleaseRevertFF, book.ReleaseRevertPush, book.ReleaseRestore, book.ReleaseProbe} {
		t.Run(stage, func(t *testing.T) {
			if !isolatedPublisher(t) {
				return
			}
			if stage == book.ReleaseAccepted {
				t.Run("recorded", testAcceptedRestart)
				return
			}
			for _, when := range []string{"before", "after", "recorded"} {
				if stage == book.ReleaseProbe && when == "recorded" {
					continue
				}
				t.Run(when, func(t *testing.T) {
					f := newStagedPublisher(t, false)
					f.failSmoke = true
					f.interrupt(stage, when)
					if strings.Contains(f.read("trace"), "restore") {
						f.sign(book.ReleaseRestore, f.base, f.mainSHA())
					}
					prior := f.state().LastReleaseStep(f.Project)
					local, remote := f.mainSHA(), f.git(f.remote.bareRemote, "rev-parse", "refs/heads/main")
					s := f.recoverTwice()
					f.assertFrozen(s)
					v := s.LastReleaseStep(f.Project)
					if f.mainSHA() != local || f.git(f.remote.bareRemote, "rev-parse", "refs/heads/main") != remote {
						t.Fatal("takeover changed a ref")
					}
					if when == "recorded" {
						if v != prior {
							t.Fatal("overwrote a durable result")
						}
						return
					}
					want := book.ReleaseUncertain
					switch stage {
					case book.ReleaseMerge, book.ReleasePush, book.ReleaseDeploy, book.ReleaseRevertFF, book.ReleaseRevertPush, book.ReleaseRestore:
						if when == "after" {
							want = book.ReleaseOK
						}
					}
					if v.Outcome != want || v.ID != prior.ResultKey(stage) || v.Observed != (book.ReleaseHeads{Local: local, Remote: remote, Deployed: f.read("installed")}) {
						t.Fatalf("want %s: got %s (%s), observed %+v", want, v.Outcome, v.FailureCode, v.Observed)
					}
				})
			}
		})
	}
}

func TestReleaseUnsentResetRestart(t *testing.T) {
	if !isolatedPublisher(t) {
		return
	}
	for _, when := range []string{"before", "after", "recorded"} {
		t.Run(when, func(t *testing.T) {
			f := newStagedPublisher(t, false)
			f.interrupt(book.ReleaseReset, when)
			cut := f.state()
			push := cut.ReleaseSteps[f.binding.ResultKey(book.ReleasePush)]
			if push.Outcome != book.ReleaseFailed || push.FailureCode != "RELEASE_NOT_PUSHED" || push.Observed != push.Expected ||
				push.FailureDigest != sha256Hex([]byte("RELEASE_NOT_PUSHED")) || f.counters() != "//0" {
				t.Fatal("pipeline did not witness a definite push start failure")
			}
			local, resets, outcome := f.base, 1, book.ReleaseOK
			if when == "before" {
				local, resets, outcome = f.plan.SHA, 0, book.ReleaseUncertain
			}
			prior := cut.LastReleaseStep(f.Project)
			log := f.git(f.Repo, "reflog", "show", "--format=%gs", "refs/heads/main")
			if (prior.Outcome == book.ReleaseIntent) != (when != "recorded") || f.mainSHA() != local ||
				strings.Count(log, "reset: moving to "+f.base) != resets {
				t.Fatalf("missed reset boundary %s: %s, reflog %q", when, prior.Outcome, log)
			}
			s := f.recoverTwice()
			v := s.LastReleaseStep(f.Project)
			if v.ID != push.ResultKey(book.ReleaseReset) || v.Outcome != outcome || when == "recorded" && v != prior ||
				v.Observed != (book.ReleaseHeads{Local: local, Remote: f.base, Deployed: f.base}) || f.mainSHA() != local ||
				f.git(f.Repo, "reflog", "show", "--format=%gs", "refs/heads/main") != log ||
				f.git(f.remote.bareRemote, "rev-parse", "refs/heads/main") != f.base || f.read("installed") != f.base {
				t.Fatalf("reset was replayed or misclassified: %s/%s %+v", v.Stage, v.Outcome, v.Observed)
			}
			if when == "before" {
				f.assertFrozen(s)
			} else if p := s.Proofs["P1"]; len(s.Proofs) != 1 || p.Failed != book.ReleasePush || p.FailureDigest != push.FailureDigest ||
				p.Push != "" || p.Rollback != "" || p.RollbackCommit != "" || len(s.Tasks) != 1 || s.Questions["Q2"].Kind != "red_stop" {
				t.Fatal("unsent push became a release or scheduled repair")
			}
		})
	}
}

func TestReleaseSignedActivationRequiresCanonicalSite(t *testing.T) {
	if !isolatedPublisher(t) {
		return
	}
	f := newStagedPublisher(t, false)
	f.interrupt(book.ReleaseSmoke, "recorded")
	v := f.state().LastReleaseStep(f.Project)
	pl := f.Transport.(release.Pipeline)
	if signedActivation(pl, v, book.ReleaseDeploy, v.SHA, v.SHA) == "" {
		t.Fatal("canonical deployment receipt rejected")
	}
	site := f.read("site.json")
	for name, manifest := range map[string]string{
		"four-fields": fmt.Sprintf(`{"task":%q,"attempt":%q,"candidate":%q,"activation_key":%q}`,
			v.Task, v.AttemptID, v.SHA, hex.EncodeToString(f.key.Public().(ed25519.PublicKey))),
		"extra":   strings.TrimSuffix(site, "}") + `,"extra":true}`,
		"renamed": strings.Replace(site, `"probe":`, `"probes":`, 1),
		"null":    strings.Replace(site, `"probe":{}`, `"probe":null`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			// Re-pin and re-sign so only the schema, not a stale digest or
			// invalid signature, can account for the rejection.
			f.write("site.json", manifest, 0600)
			f.plan.ManifestSHA256 = sha256Hex([]byte(manifest))
			v.TargetManifestSHA256 = f.plan.ManifestSHA256
			f.sign(book.ReleaseDeploy, v.SHA, v.SHA)
			if signedActivation(pl, v, book.ReleaseDeploy, v.SHA, v.SHA) != "" {
				t.Fatal("accepted signed receipt for noncanonical site.json")
			}
		})
	}
}

func TestReleaseRejectsUnprovenRestart(t *testing.T) {
	for _, drift := range []string{"signature", "activation-key", "remote", "manifest", "scope", "dirty", "consent", "disabled"} {
		t.Run(drift, func(t *testing.T) {
			if !isolatedPublisher(t) {
				return
			}
			f := newStagedPublisher(t, false)
			f.interrupt(book.ReleaseSmoke, "recorded")
			switch drift {
			case "signature":
				name := "activation-" + f.binding.StageKey(book.ReleaseDeploy) + ".jsonl"
				f.write(name, strings.Replace(f.read(name), `"signature":"`, `"signature":"ff`, 1), 0600)
			case "activation-key":
				f.binding.AttemptID = "another-attempt"
			case "remote":
				advance := f.git(f.Repo, "commit-tree", f.plan.SHA+"^{tree}", "-p", f.plan.SHA, "-m", "external advance")
				_, err := f.remote.push(advance)
				f.must(err)
			case "manifest":
				f.plan.ManifestSHA256 = strings.Repeat("d", 64)
			case "scope":
				f.changeTask("T01", func(task *book.Task) { task.AllowedPaths = []string{"src/"} })
			case "dirty":
				f.must(os.WriteFile(filepath.Join(f.Repo, "foreign"), []byte("preserve"), 0600))
			case "consent":
				f.must(f.B.Change(0, "drift", func(x *book.Tx) error {
					q := x.Questions["Q1"]
					q.SHA = f.base
					x.Put(q)
					return nil
				}))
			case "disabled":
				f.must(f.B.Change(0, "disable", func(x *book.Tx) error {
					project := x.Projects[f.Project]
					project.Push = false
					x.Put(project)
					return nil
				}))
			}
			f.assertFrozen(f.recoverTwice())
		})
	}
}

func TestReleaseRollbackRunsEnrolledL1(t *testing.T) {
	if !isolatedPublisher(t) {
		return
	}
	f := newStagedPublisher(t, true)
	f.failSmoke = true
	f.run("T01")
	s := f.recoverTwice()
	last := s.LastReleaseStep(f.Project)
	if last.Stage != book.ReleaseCompensate || last.Outcome != book.ReleaseFailed || s.Proofs["P1"].RollbackCommit != "" ||
		len(s.Tasks) != 1 || s.Questions["Q2"].Kind != "red_stop" || f.mainSHA() != f.plan.SHA || f.counters() != "push\n/ci\ndeploy\ncatalog-read\n/0" {
		t.Fatalf("failed inverse L1 escaped the gate: %s/%s %s", last.Stage, last.Outcome, f.counters())
	}
	results, err := filepath.Glob(filepath.Join(f.Home, "spool", "*.result"))
	f.must(err)
	if len(results) != 1 {
		t.Fatalf("rollback L1 ran %d times", len(results))
	}
	r, err := runtime.Receipt(strings.TrimSuffix(results[0], ".result"))
	if err != nil || r.Exit == 0 || !exactInverse(f.Repo, f.base, f.plan.SHA, r.SHA) {
		t.Fatal("the failed check was not bound to R", err)
	}
}

func TestReleaseNativeStagedRestart(t *testing.T) {
	if !isolatedPublisher(t) {
		return
	}
	for _, stage := range []string{book.ReleaseSmoke, book.ReleaseProbe} {
		t.Run(stage, func(t *testing.T) {
			f := newStagedPublisher(t, false)
			f.failSmoke = stage == book.ReleaseProbe
			f.interrupt(stage, "recorded")
			if f.failSmoke {
				f.sign(book.ReleaseRestore, f.base, f.mainSHA())
			}
			s := f.recoverTwice()
			p := s.Proofs["P1"]
			if len(s.Proofs) != 1 || !release.Green(s, p) || f.mainSHA() != f.git(f.remote.bareRemote, "rev-parse", "refs/heads/main") {
				t.Fatalf("missing terminal proof: %+v", s.Questions)
			}
			if !f.failSmoke {
				if !release.Verified(s, p) || f.counters() != "push\n/ci\ndeploy\ncatalog-read\n/0" || f.mainSHA() != p.SHA {
					t.Fatal("unverified or repeated release", f.counters())
				}
			} else if len(s.Tasks) != 2 || len(s.Decisions) != 2 || !scheduler.Proven(s, s.Tasks["T02"]) || !exactInverse(f.Repo, f.base, p.SHA, p.RollbackCommit) ||
				p.Rollback != f.base || p.RollbackCommit != f.mainSHA() || f.counters() != "push\npush\n/ci\ndeploy\ncatalog-read\nrestore\n/1" {
				t.Fatal("missing or repeated compensation or d-fix", f.counters(), s.Questions)
			} else {
				// Repair starts at the real R while B is still installed. The
				// accepted repair no longer has PendingRecovery dispatch authority.
				f.Adapter = f.mergeRig
				f.runners["T02"] = &dualHarness{editFile: "src/a"}
				f.run("T02")
				f.authorize("T02")
				f.failSmoke = false
				f.interrupt(book.ReleaseSmoke, "recorded")
				s = f.recoverTwice()
				fixed := s.Proofs["P2"]
				if len(s.Tasks) != 2 || len(s.Proofs) != 2 || len(s.Decisions) != 3 || s.Proofs["P1"] != p || !release.Green(s, p) ||
					!release.Verified(s, fixed) || fixed.Main != p.RollbackCommit || fixed.Base != p.Base || fixed.AttemptID == p.AttemptID ||
					f.counters() != "push\npush\npush\n/ci\ndeploy\ncatalog-read\nrestore\nci\ndeploy\ncatalog-read\n/1" {
					t.Fatal("repair restart lost the parent or duplicated a stage", f.counters(), s.Questions)
				}
			}
		})
	}
}
