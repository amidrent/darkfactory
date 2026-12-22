package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type profileHarness struct {
	sync.Mutex
	jobs            []runtime.Job
	editFile        string
	editContent     string
	editMode        os.FileMode
	timeoutFirstAgy bool
	timedOutOnce    bool
	criticRejects   int
	rejectRemaining int
	failFirstSmoke  bool
	failedSmokeOnce bool
	remote          *bareRemoteTransport
	trace           []string
}

// All M1-10 publishers use the same disposable, file-only bare remote. Bind
// the two fixture enrollments explicitly; a generic Step hook cannot publish.
func (b *bareRemoteTransport) BindPublication(project, repo, branch string) func(context.Context) bool {
	if b == nil || b.repo != repo || b.branch != branch || !filepath.IsAbs(b.bareRemote) {
		return nil
	}
	if !(project == enrolledProject && branch == "main" || project == "music-restoration" && branch == "master") {
		return nil
	}
	return func(ctx context.Context) bool {
		ref, err := localBareGit(b.bareRemote, "symbolic-ref", "HEAD")
		return ctx.Err() == nil && err == nil && ref == "refs/heads/"+branch
	}
}

func (h *profileHarness) BindPublication(project, repo, branch string) func(context.Context) bool {
	return h.remote.BindPublication(project, repo, branch)
}

func (l *lab) BindPublication(project, repo, branch string) func(context.Context) bool {
	return l.remote.BindPublication(project, repo, branch)
}

func (m *mergeRig) BindPublication(project, repo, branch string) func(context.Context) bool {
	return m.remote.BindPublication(project, repo, branch)
}

func (h *profileHarness) Step(_ context.Context, stage, sha string) (string, error) {
	h.Lock()
	defer h.Unlock()
	h.trace = append(h.trace, stage)
	if stage == "push" {
		return h.remote.push(sha)
	}
	if stage == "smoke" && h.failFirstSmoke && !h.failedSmokeOnce {
		h.failedSmokeOnce = true
		return "", fault.New("SMOKE_FAILED", "simulated post-deploy smoke failure")
	}
	return sha, nil
}

func (h *profileHarness) Call(ctx context.Context, j runtime.Job) (runtime.Result, error) {
	h.Lock()
	h.jobs = append(h.jobs, j)
	shouldTimeout := h.timeoutFirstAgy && !h.timedOutOnce && j.Role == "worker" && j.Seat.Provider == "agy" && j.AgyMode == runtime.AgyModeInteractivePersist
	if shouldTimeout {
		h.timedOutOnce = true
	}
	editFile := h.editFile
	editContent := h.editContent
	editMode := h.editMode
	if editMode == 0 {
		editMode = 0644
	}
	reject := false
	if j.Role == "critic" && h.rejectRemaining > 0 {
		h.rejectRemaining--
		h.criticRejects++
		reject = true
	}
	h.Unlock()

	r := runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE"}
	switch j.Role {
	case "teamlead":
		workerSeat := runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
		r.Steps = []runtime.Step{{Title: "Implement change", Priority: 2, Model: workerSeat, Field: "brownfield", Stack: "go"}}
	case "worker":
		if shouldTimeout {
			r.Verdict = "TIMEOUT"
			r.Reason = "CLI_TIMEOUT · simulated interactive context rot"
			return r, nil
		}
		target := filepath.Join(j.Tree, editFile)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return r, err
		}
		body := []byte("updated " + j.ID + "\n")
		if editContent != "" {
			body = []byte(editContent)
		}
		if err := os.WriteFile(target, body, editMode); err != nil {
			return r, err
		}
		if err := os.Chmod(target, editMode); err != nil {
			return r, err
		}
		if _, err := runtime.Git(j.Tree, "add", editFile); err != nil {
			return r, err
		}
		if _, err := runtime.Git(j.Tree, "commit", "-m", "change "+editFile); err != nil {
			return r, err
		}
		sha, err := runtime.Git(j.Tree, "rev-parse", "HEAD")
		if err != nil {
			return r, err
		}
		r.SHA = sha
	case "check":
		cmd := exec.CommandContext(ctx, "/bin/bash", "-e", "-o", "pipefail", "-c", j.Args[1])
		cmd.Dir = j.Tree
		out, err := cmd.CombinedOutput()
		r.Output = string(out)
		r.Exit = cmd.ProcessState.ExitCode()
		if err != nil && r.Exit < 1 {
			return r, err
		}
	case "critic", "spec_critic":
		if !j.ReadOnly {
			return r, book.ErrDenied
		}
		if reject {
			r.Verdict = "REQUEST_CHANGES"
			r.Finding = "P1 fix edge case"
		} else {
			r.Verdict = "APPROVE"
		}
	case "arbiter":
		r.Verdict = "APPROVE"
	}
	return r, nil
}

func profileProject(publish bool) string {
	if publish {
		return enrolledProject
	}
	return "demo"
}

func setupProfileEnv(t *testing.T, publish bool) (string, string, *book.Book) {
	t.Helper()
	return setupProfileProject(t, profileProject(publish), publish)
}

func setupProfileProject(t *testing.T, project string, publish bool) (string, string, *book.Book) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		v, err := runtime.Git(repo, args...)
		if err != nil {
			t.Fatal(args, err)
		}
		return v
	}
	git("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "base")
	base := git("rev-parse", "HEAD")

	b, err := book.Open(filepath.Join(root, "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: project, Name: "Demo", Space: "sp-demo-01", Rank: 1, Slots: 2, Push: publish})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return root, base, b
}

func makeProfileEngine(root, base string, b *book.Book, h *profileHarness, publish bool) Engine {
	return Engine{
		B: b,
		Policy: Policy{
			Branch:             "main",
			Project:            profileProject(publish),
			Space:              "sp-demo-01",
			Repo:               filepath.Join(root, "repo"),
			Home:               root,
			Root:               root,
			Machine:            "cloud-worker",
			LastVerified:       base,
			TrustCodex:         true,
			Publish:            publish,
			AllowTempStoreTest: true,
			AgyMode:            runtime.AgyModeInteractivePersist,
			AgyFallback:        true,
			L1Cmd:              "true",
			Scope:              []string{"README.md", "docs/", "src/"},
			ScopeMode:          "warn",
			Seats: []runtime.Seat{
				{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
				{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
				{Provider: "devin", Family: "devin", Model: "swe-2.1"},
			},
			Limits: scheduler.Limits{
				Slots: 2, SlotMiB: 1, FreeMiB: 4,
				Quota: map[string]int{
					"agy/gemini-4-neon":   90,
					"codex/gpt-6.3-astra": 85,
					"devin/swe-2.1":       80,
				},
			},
		},
		Adapter:   h,
		Transport: h,
	}
}

func TestProfileQuickSkipsPlanAndOptionalL2ForDocs(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	if err := b.Change(0, "intake", func(x *book.Tx) error {
		_, err := x.IntakeWithProfile("demo", "Fix README typo", "README updated", "", book.ProfileQuick, 3)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h := &profileHarness{editFile: "README.md"}
	e := makeProfileEngine(root, base, b, h, false)
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, _ := b.View(0)
	if s.Requests["R1"].Status != "done" || len(s.Tasks) != 1 || s.Tasks["T01"].Role != "worker" || s.Tasks["T01"].Profile != book.ProfileQuick {
		t.Fatalf("quick docs should run single-pass worker without plan: req=%+v tasks=%+v", s.Requests["R1"], s.Tasks)
	}
	if !s.Proofs["P1"].L2Skipped || s.Proofs["P1"].L2 != "" || !release.Green(s, s.Proofs["P1"]) {
		t.Fatalf("expected quick docs proof with L2Skipped: %+v", s.Proofs["P1"])
	}
	for _, j := range h.jobs {
		if j.Role == "teamlead" || j.Role == "critic" {
			t.Fatalf("unexpected role %q for quick docs fix", j.Role)
		}
		if j.Role == "worker" && (j.Space != "sp-demo-01" || j.Seat.Provider != "agy" || j.Effort != "medium") {
			t.Fatalf("unexpected quick worker job: %+v", j)
		}
	}

	// Quick touching code MUST still run blind cross-family L2!
	root2, base2, b2 := setupProfileEnv(t, false)
	if err := b2.Change(0, "intake", func(x *book.Tx) error {
		_, err := x.IntakeWithProfile("demo", "Fix Go bug", "Tests pass", "", book.ProfileQuick, 3)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h2 := &profileHarness{editFile: "src/app.go"}
	e2 := makeProfileEngine(root2, base2, b2, h2, false)
	if err := e2.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s2, _ := b2.View(0)
	if s2.Requests["R1"].Status != "done" || s2.Proofs["P1"].L2Skipped || s2.Proofs["P1"].L2 == "" {
		t.Fatalf("quick code change must require blind L2: %+v", s2.Proofs["P1"])
	}

	// Executable README.md (100755) MUST NOT skip blind L2!
	root3, base3, b3 := setupProfileEnv(t, false)
	if err := b3.Change(0, "intake", func(x *book.Tx) error {
		_, err := x.IntakeWithProfile("demo", "Make README executable", "Reviewed", "", book.ProfileQuick, 3)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h3 := &profileHarness{editFile: "README.md", editMode: 0755}
	e3 := makeProfileEngine(root3, base3, b3, h3, false)
	if err := e3.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s3, _ := b3.View(0)
	if s3.Requests["R1"].Status != "done" || s3.Proofs["P1"].L2Skipped || s3.Proofs["P1"].L2 == "" {
		t.Fatalf("quick executable README.md (100755) must require blind L2: %+v", s3.Proofs["P1"])
	}

	// CI config .gitlab-ci.yml MUST NOT skip blind L2!
	root4, base4, b4 := setupProfileEnv(t, false)
	if err := b4.Change(0, "intake", func(x *book.Tx) error {
		_, err := x.IntakeWithProfile("demo", "Edit GitLab CI", "Reviewed", "", book.ProfileQuick, 3)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h4 := &profileHarness{editFile: ".gitlab-ci.yml"}
	e4 := makeProfileEngine(root4, base4, b4, h4, false)
	e4.Scope = append(e4.Scope, ".gitlab-ci.yml")
	if err := e4.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s4, _ := b4.View(0)
	if s4.Requests["R1"].Status != "done" || s4.Proofs["P1"].L2Skipped || s4.Proofs["P1"].L2 == "" {
		t.Fatalf("quick .gitlab-ci.yml must require blind L2: %+v", s4.Proofs["P1"])
	}

	// Agent instruction files (100644 AGENTS.md) and dependency inputs (100644 requirements/dev.txt) MUST NOT skip blind L2!
	for _, path := range []string{"AGENTS.md", "requirements/dev.txt"} {
		rDir, rBase, rBook := setupProfileEnv(t, false)
		if err := rBook.Change(0, "intake", func(x *book.Tx) error {
			_, err := x.IntakeWithProfile("demo", "Edit "+path, "Reviewed", "", book.ProfileQuick, 3)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		rh := &profileHarness{editFile: path, editMode: 0644}
		re := makeProfileEngine(rDir, rBase, rBook, rh, false)
		re.Scope = append(re.Scope, path)
		if err := re.Tick(t.Context()); err != nil {
			t.Fatal(path, err)
		}
		rs, _ := rBook.View(0)
		if rs.Requests["R1"].Status != "done" || rs.Proofs["P1"].L2Skipped || rs.Proofs["P1"].L2 == "" {
			t.Fatalf("quick 100644 %s must require blind L2 (never skipped): %+v", path, rs.Proofs["P1"])
		}
	}
}

func TestProfileFeatureAndHeadlessFallback(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	if err := b.Change(0, "intake", func(x *book.Tx) error {
		_, err := x.IntakeWithProfile("demo", "Build feature", "Feature works", "", book.ProfileFeature, 2)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h := &profileHarness{editFile: "src/feature.go", timeoutFirstAgy: true}
	e := makeProfileEngine(root, base, b, h, false)
	for range 3 {
		if err := e.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := b.View(0)
	if s.Requests["R1"].Status != "done" || s.Tasks["T02"].Max != 4 {
		t.Fatalf("feature request failed: req=%+v tasks=%+v", s.Requests["R1"], s.Tasks)
	}
	var workerModes []string
	var criticJob runtime.Job
	for _, j := range h.jobs {
		if j.Role == "worker" {
			workerModes = append(workerModes, j.AgyMode)
			if j.VerifyCmd != "true" || j.Space != "sp-demo-01" {
				t.Fatalf("missing verifyCmd/space on worker job: %+v", j)
			}
		}
		if j.Role == "critic" {
			criticJob = j
		}
	}
	if !slices.Equal(workerModes, []string{runtime.AgyModeInteractivePersist, runtime.AgyModeHeadlessPersist}) {
		t.Fatalf("expected interactive_persist -> headless_persist fallback, got %v", workerModes)
	}
	if criticJob.Seat.Provider != "codex" || criticJob.Seat.Model != "gpt-6.3-astra" || criticJob.Effort != "high" {
		t.Fatalf("expected blind cross-family codex/gpt-6.3-astra high critic, got %+v", criticJob)
	}
	if criticJob.Feedback != "" || len(criticJob.Pool) != 0 || criticJob.AgyMode != "" || criticJob.VerifyCmd != "" {
		t.Fatalf("engine leaked worker fields to critic job: %+v", criticJob)
	}
}

func TestCriticJobRedactedAfterReworkFeedback(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	if err := b.Change(0, "intake", func(x *book.Tx) error {
		_, err := x.IntakeWithProfile("demo", "Build with rework", "Passes review", "", book.ProfileFeature, 2)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h := &profileHarness{editFile: "src/rework.go", rejectRemaining: 1}
	e := makeProfileEngine(root, base, b, h, false)
	for range 4 {
		if err := e.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var workerWithFeedback bool
	var criticCount int
	for _, j := range h.jobs {
		if j.Role == "worker" && j.Feedback != "" {
			workerWithFeedback = true
		}
		if j.Role == "critic" {
			criticCount++
			if j.Feedback != "" || len(j.Pool) != 0 || j.AgyMode != "" || j.VerifyCmd != "" {
				t.Fatalf("critic attempt %d received leaked worker fields: %+v", criticCount, j)
			}
		}
	}
	if !workerWithFeedback || criticCount < 2 {
		t.Fatalf("expected rework feedback on worker (%v) and >=2 critic runs (%d)", workerWithFeedback, criticCount)
	}
}

func TestProfilePublicationAuthority(t *testing.T) {
	root, base, b := setupProfileEnv(t, true)
	h := &profileHarness{}
	e := makeProfileEngine(root, base, b, h, true)
	if err := e.Validate(); err != nil || e.Project != "agent-catalog" || !release.Allowed(e.Project) {
		t.Fatalf("publishing profile %q: %v", e.Project, err)
	}
	for _, project := range []string{"demo", "lab", "index", "personal-intel", "optimization", "moml-course", "unlisted"} {
		e.Project = project
		e.Publish, e.LocalMerge = true, false
		if err := e.Validate(); !strings.HasPrefix(fault.Text(err, ""), "PROJECT_PUBLISH · ") {
			t.Fatalf("publication policy for %q: %v", project, err)
		}
		e.Publish, e.LocalMerge = false, true
		if err := e.Validate(); !strings.HasPrefix(fault.Text(err, ""), "PROJECT_LOCAL_MERGE · ") {
			t.Fatalf("local merge policy for %q: %v", project, err)
		}
	}
	if len(h.trace) != 0 {
		t.Fatalf("validation invoked transport: %v", h.trace)
	}
}

func TestProfileHardenedMandatoryOwnerConfirmAndStrictScope(t *testing.T) {
	root, base, b := setupProfileEnv(t, true)
	h := &profileHarness{editFile: "src/secure.go"}
	e := makeProfileEngine(root, base, b, h, true)
	h.remote = newBareRemote(t, e.Repo, e.Branch, base)
	if err := b.Change(0, "intake", func(x *book.Tx) error {
		_, err := x.IntakeWithProfile(e.Project, "Hardened security fix", "Verified release", "", book.ProfileHardened, 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Tick 1: teamlead plan; Tick 2: worker (T02); Tick 3: release task (T03) stops at release_confirm!
	for range 3 {
		if err := e.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := b.View(0)
	if e.Project != enrolledProject || !s.Projects[e.Project].Push || s.Requests["R1"].Project != e.Project || s.Tasks["T03"].Project != e.Project {
		t.Fatalf("hardened release project mismatch: engine=%q request=%q task=%q", e.Project, s.Requests["R1"].Project, s.Tasks["T03"].Project)
	}
	if len(h.trace) != 0 {
		t.Fatalf("hardened release executed push/deploy BEFORE owner confirmation: trace=%v", h.trace)
	}
	if head, err := localBareGit(h.remote.bareRemote, "rev-parse", "refs/heads/main"); err != nil || head != base {
		t.Fatalf("remote moved before confirmation: head=%q want=%q err=%v", head, base, err)
	}
	q := s.Questions["Q1"]
	if q.Kind != "release_confirm" || q.Status != "open" || q.Auto != nil || q.Task != "T03" {
		t.Fatalf("expected open release_confirm question on T03, got %+v", s.Questions)
	}
	if s.Tasks["T02"].Max != 3 || s.Tasks["T02"].Effort != "persistent" {
		t.Fatalf("hardened task policy mismatch: %+v", s.Tasks["T02"])
	}
	for _, j := range h.jobs {
		if j.Role == "worker" && j.ScopeMode != "strict" {
			t.Fatalf("hardened profile must enforce strict scope mode, got %q", j.ScopeMode)
		}
		if j.Role == "critic" && j.Effort != "high" {
			t.Fatalf("hardened critic must use high effort, got %q", j.Effort)
		}
	}

	// Owner confirms push & deploy bound to exact SHA.
	if err := b.Change(0, "owner_confirm", func(x *book.Tx) error {
		return x.Answer(q.ID, q.SHA, 0, "Confirmed push and deploy", false)
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, _ = b.View(0)
	if !slices.Equal(h.trace, []string{"push", "ci", "deploy", "smoke"}) {
		t.Fatalf("expected full release after confirmation, got %v", h.trace)
	}
	proof := s.Proofs["P1"]
	if s.Requests["R1"].Status != "done" || proof.Task != q.Task || proof.SHA != q.SHA || !release.Verified(s, proof) {
		t.Fatalf("hardened release not verified in book: req=%+v proof=%+v", s.Requests["R1"], proof)
	}
	if head, err := localBareGit(h.remote.bareRemote, "rev-parse", "refs/heads/main"); err != nil || head != proof.SHA {
		t.Fatalf("remote after confirmation: head=%q want=%q err=%v", head, proof.SHA, err)
	}
}

func TestProfileResearchBudgetsAndAudit(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	if err := b.Change(0, "intake", func(x *book.Tx) error {
		_, err := x.IntakeWithProfile("demo", "Long-horizon benchmark study", "Reproducible report", "", book.ProfileResearch, 3)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h := &profileHarness{editFile: "docs/report.md"}
	e := makeProfileEngine(root, base, b, h, false)
	for range 2 {
		if err := e.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := b.View(0)
	if s.Requests["R1"].Status != "done" {
		t.Fatalf("research request did not finish: %+v", s.Requests["R1"])
	}
	var sawWorker, sawCritic bool
	for _, j := range h.jobs {
		if j.Role == "worker" {
			sawWorker = true
			if j.Profile != book.ProfileResearch || j.Effort != "persistent" || j.MaxWaves != 16 || j.WallBudgetSeconds != 28800 {
				t.Fatalf("unexpected research worker job: %+v", j)
			}
		}
		if j.Role == "critic" {
			sawCritic = true
			if j.Profile != book.ProfileResearch || j.Effort != "high" || j.Seat.Family == "google" {
				t.Fatalf("unexpected research critic job: %+v", j)
			}
		}
	}
	if !sawWorker || !sawCritic {
		t.Fatalf("missing worker (%v) or critic (%v)", sawWorker, sawCritic)
	}
}

func latestQueueRow(s book.State, taskID string) (book.Candidate, bool) {
	var recent book.Queue
	for _, q := range s.Queues {
		if q.At >= recent.At {
			recent = q
		}
	}
	for _, row := range recent.Rows {
		if row.ID == taskID {
			return row, true
		}
	}
	return book.Candidate{}, false
}

func TestStage3CutoverGatePortfolioDispatchSchedulerAndExecute(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	h := &profileHarness{editFile: "src/feature.go"}
	e := makeProfileEngine(root, base, b, h, false)
	e.Stage3CutoverAt = 1000 // Active cutover well before current wall clock.
	p := Portfolio{
		B:       b,
		Members: []Member{{Engine: &e, Spool: root}},
		Limits:  e.Limits,
	}

	// 1. Raw post-cutover quick and feature requests MUST transition to waiting_spec_review
	//    via Portfolio.dispatch() -> Engine.intake() with zero tasks and zero adapter calls.
	if err := b.Change(0, "intake_raw", func(x *book.Tx) error {
		if _, err := x.IntakeWithProfile("demo", "Raw quick bypass", "Outcome", "", book.ProfileQuick, 2); err != nil {
			return err
		}
		_, err := x.IntakeWithProfile("demo", "Raw feature bypass", "Outcome", "", book.ProfileFeature, 2)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	launched := 0
	if err := p.dispatch(4, func(*Engine, book.Lease) { launched++ }); err != nil {
		t.Fatal(err)
	}
	s, _ := b.View(0)
	if launched != 0 || len(h.jobs) != 0 || len(s.Tasks) != 0 {
		t.Fatalf("raw post-cutover requests must not launch or create tasks: launched=%d jobs=%d tasks=%+v", launched, len(h.jobs), s.Tasks)
	}
	if s.Requests["R1"].Status != "waiting_spec_review" || s.Requests["R2"].Status != "waiting_spec_review" {
		t.Fatalf("expected waiting_spec_review for R1/R2, got R1=%q R2=%q", s.Requests["R1"].Status, s.Requests["R2"].Status)
	}

	// 2. Directly injected post-cutover code task without SpecReview or FastTrack MUST be blocked
	//    with Blocked=="spec_review" in scheduler.Rank/Tick via BOTH Portfolio.dispatch and Engine.dispatch.
	now := time.Now().UnixMilli()
	if err := b.Change(0, "inject_task", func(x *book.Tx) error {
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: "demo", Profile: book.ProfileQuick,
			Title: "Bypassed worker", Role: "worker", Status: "queued",
			Branch: "df3/T01", Effort: "medium", Priority: 2, Max: 1,
			Created: now, SHA: base, Release: "unverified",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.dispatch(4, func(*Engine, book.Lease) { launched++ }); err != nil {
		t.Fatal(err)
	}
	s, _ = b.View(0)
	if launched != 0 || s.Tasks["T01"].Status != "queued" {
		t.Fatalf("Portfolio.dispatch must block unauthorized post-cutover task: launched=%d status=%q", launched, s.Tasks["T01"].Status)
	}
	if row, ok := latestQueueRow(s, "T01"); !ok || row.Blocked != "spec_review" {
		t.Fatalf("expected T01 blocked=spec_review in queue, got ok=%v row=%+v", ok, row)
	}
	if err := e.dispatch(4, func(book.Lease) { launched++ }); err != nil {
		t.Fatal(err)
	}
	s, _ = b.View(0)
	if launched != 0 || s.Tasks["T01"].Status != "queued" {
		t.Fatalf("Engine.dispatch must block unauthorized post-cutover task: launched=%d status=%q", launched, s.Tasks["T01"].Status)
	}

	// 3. Defense-in-depth: direct attempt.execute() MUST reject unauthorized post-cutover task
	//    with STAGE3_REQUIRED before preparing worktree or calling adapter.
	directAttempt := attempt{Engine: &e, ctx: t.Context(), t: s.Tasks["T01"], request: s.Requests["R1"], base: base}
	if err := directAttempt.execute(s); err == nil || !strings.HasPrefix(fault.Text(err, ""), "STAGE3_REQUIRED · ") {
		t.Fatalf("expected STAGE3_REQUIRED from direct execute(), got %v", err)
	}
	if len(h.jobs) != 0 {
		t.Fatalf("direct execute() called adapter despite STAGE3_REQUIRED: %+v", h.jobs)
	}

	// 4. Direct attempt.plan() post-cutover MUST NOT create worker/release tasks and MUST
	//    transition the request cleanly to waiting_spec_review.
	var planLease book.Lease
	if err := b.Change(0, "seed_teamlead", func(x *book.Tx) error {
		x.Put(book.Request{ID: "R3", Project: "demo", Title: "Old planning req", Outcome: "Done", Raw: "Old", Profile: book.ProfileFeature, Status: "planning", Priority: 2, Created: 500})
		x.Put(book.Task{ID: "T02", Request: "R3", Project: "demo", Profile: book.ProfileFeature, Title: "Old teamlead", Role: "teamlead", Status: "running", Branch: "df3/T02", Effort: "high", Priority: 2, Max: 2, Created: 500, SHA: base, Release: "not_required"})
		tok := "plan"
		planLease = book.Lease{ID: "T02", Token: tok, Branch: "df3/T02", Project: "demo", Until: x.At + 30000}
		x.Put(planLease)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s, _ = b.View(0)
	planAttempt := attempt{Engine: &e, ctx: t.Context(), l: planLease, t: s.Tasks["T02"], request: s.Requests["R3"], main: base, base: base}
	workerSeat := runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
	if err := planAttempt.plan([]runtime.Step{{Title: "Should not spawn", Priority: 2, Model: workerSeat, Field: "brownfield", Stack: "go"}}); err != nil {
		t.Fatalf("attempt.plan post-cutover returned error: %v", err)
	}
	s, _ = b.View(0)
	if s.Requests["R3"].Status != "waiting_spec_review" {
		t.Fatalf("expected R3 waiting_spec_review after post-cutover plan(), got %q", s.Requests["R3"].Status)
	}
	if s.Tasks["T02"].Status != "stopped" {
		t.Fatalf("expected T02 stopped after post-cutover plan(), got %q", s.Tasks["T02"].Status)
	}
	if len(s.Tasks) != 2 {
		t.Fatalf("post-cutover plan() must not create child code tasks, got tasks=%+v", s.Tasks)
	}

	// 5. Post-cutover task WITH a valid passing Stage 3 SpecReview executes cleanly end-to-end
	//    through Portfolio.dispatch -> scheduler.Rank/Tick -> engine.work/execute.
	t.Setenv("HOME", root)
	storeDir := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
	storedSR1, specSHA1, planSHA1, _ := writeTestSpecReviewBundle(
		t,
		storeDir,
		"demo",
		"case-demo-1",
		1,
		[]byte("# Approved Spec\n"),
		[]byte(`{"plan_id":"demo-approved-1"}`),
		nil,
		[]byte(`{"case_id":"case-demo-1","round":1,"status":"pass"}`),
	)
	if err := b.Change(0, "seed_passed_stage3", func(x *book.Tx) error {
		x.Put(book.SpecReview{
			ID: "SR1", Project: "demo", CaseID: "case-demo-1", Round: 1,
			SpecPath: "docs/spec.md", PlanPath: "docs/plan.md", Profile: book.ProfileFeature,
			SpecSHA256: specSHA1, PlanSHA256: planSHA1,
			Status: "pass", OpenFindings: 0, ManifestSHA256: strings.Repeat("a", 64),
			ReportRelPath: storedSR1.ReportRelPath, ReportSHA256: storedSR1.ReportSHA256,
			Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
			AuthorFamilies: []string{"google"}, At: x.At,
		})
		x.Put(book.Request{ID: "R4", Project: "demo", Title: "Approved feature", Outcome: "Done", Raw: "Approved", Profile: book.ProfileFeature, Status: "active", Priority: 2, Created: x.At})
		x.Put(book.Task{
			ID: "T03", Request: "R4", Project: "demo", Profile: book.ProfileFeature,
			Title: "Approved worker", Role: "worker", Status: "queued",
			Branch: "df3/T03", Effort: "high", Priority: 2, Max: 2,
			Created: x.At, SHA: base, Release: "unverified",
			Stage3Required: true, SpecPath: "docs/spec.md", SpecReviewID: "SR1",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var ranTasks []string
	if err := p.dispatch(4, func(eng *Engine, l book.Lease) {
		ranTasks = append(ranTasks, l.ID)
		if err := eng.work(t.Context(), l); err != nil {
			t.Errorf("work(%s) failed: %v", l.ID, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ranTasks, []string{"T03"}) {
		t.Fatalf("expected only Stage 3 approved T03 to dispatch, got %v", ranTasks)
	}
	s, _ = b.View(0)
	if s.Tasks["T03"].Status != "done" || s.Requests["R4"].Status != "done" || s.Tasks["T01"].Status != "queued" {
		t.Fatalf("unexpected post-dispatch state: T03=%q R4=%q T01=%q", s.Tasks["T03"].Status, s.Requests["R4"].Status, s.Tasks["T01"].Status)
	}
}

func TestPostCutoverDisablesL2OptionalForTrivial(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	h := &profileHarness{editFile: "README.md"}
	e := makeProfileEngine(root, base, b, h, false)
	e.Stage3CutoverAt = 1000

	// Seed a post-cutover FastTrack quick task editing trivial README.md on a !Publish project.
	if err := b.Change(0, "seed_fast_track", func(x *book.Tx) error {
		x.Put(book.Request{ID: "R1", Project: "demo", Title: "Fix README", Outcome: "Fixed", Raw: "Fix README", Profile: book.ProfileQuick, Status: "active", Priority: 3, Created: x.At})
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: "demo", Profile: book.ProfileQuick,
			Title: "Fix README", Role: "worker", Status: "queued",
			Branch: "df3/T01", Effort: "medium", Priority: 3, Max: 1,
			Created: x.At, SHA: base, Release: "unverified",
			Stage3Required: true, FastTrack: true,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	s, _ := b.View(0)
	// With only google/agy quota available (no independent critic family), routeWorkerForTask
	// MUST fail closed with errQuota (L2OptionalForTrivial disabled post-cutover in quota.go).
	qOnlyAgy := map[string]int{"agy/gemini-4-neon": 90}
	if _, err := e.routeWorkerForTask(s.Tasks["T01"], qOnlyAgy, nil); err != errQuota {
		t.Fatalf("expected errQuota when only worker family has quota post-cutover, got %v", err)
	}

	// With independent critic quota present, executing trivial README.md edit MUST still run
	// blind cross-family L2 (L2OptionalForTrivial disabled post-cutover in engine.go).
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, _ = b.View(0)
	if s.Requests["R1"].Status != "done" {
		t.Fatalf("expected post-cutover fast-track task to complete, got %+v", s.Requests["R1"])
	}
	if s.Proofs["P1"].L2Skipped || s.Proofs["P1"].L2 == "" || !release.Green(s, s.Proofs["P1"]) {
		t.Fatalf("post-cutover quick fast-track README edit must NOT skip blind L2: %+v", s.Proofs["P1"])
	}
	sawCritic := false
	for _, j := range h.jobs {
		if j.Role == "critic" {
			sawCritic = true
		}
	}
	if !sawCritic {
		t.Fatalf("expected mandatory blind critic run for post-cutover quick README edit, jobs=%+v", h.jobs)
	}
}

func TestPostCutoverRecoveryTaskNotDeadlocked(t *testing.T) {
	root, base, b := setupProfileEnv(t, true)
	h := &profileHarness{editFile: "src/release.go", failFirstSmoke: true}
	e := makeProfileEngine(root, base, b, h, true)
	h.remote = newBareRemote(t, e.Repo, e.Branch, base)
	e.Stage3CutoverAt = 1000
	p := Portfolio{
		B:       b,
		Members: []Member{{Engine: &e, Spool: root}},
		Limits:  e.Limits,
	}

	// Seed a post-cutover release task with a valid passing Stage 3 SpecReview.
	t.Setenv("HOME", root)
	recStoreDir := filepath.Join(root, ".local", "state", "df-live", "spec-reviews")
	recStored, recSpecSHA, recPlanSHA, _ := writeTestSpecReviewBundle(
		t,
		recStoreDir,
		e.Project,
		"case-demo-rec",
		1,
		[]byte("# Recovery Release Spec\n"),
		[]byte(`{"plan_id":"demo-rec-1"}`),
		nil,
		[]byte(`{"case_id":"case-demo-rec","round":1,"status":"pass"}`),
	)
	if err := b.Change(0, "seed_post_cutover_release", func(x *book.Tx) error {
		x.Put(book.SpecReview{
			ID: "SR1", Project: e.Project, CaseID: "case-demo-rec", Round: 1,
			SpecPath: "docs/spec.md", PlanPath: "docs/plan.md", Profile: book.ProfileFeature,
			SpecSHA256: recSpecSHA, PlanSHA256: recPlanSHA,
			Status: "pass", OpenFindings: 0, ManifestSHA256: strings.Repeat("b", 64),
			ReportRelPath: recStored.ReportRelPath, ReportSHA256: recStored.ReportSHA256,
			Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
			AuthorFamilies: []string{"google"}, At: x.At,
		})
		x.Put(book.Request{
			ID: "R1", Project: e.Project, Title: "Post-cutover release", Outcome: "Verified",
			Raw: "Release", Profile: book.ProfileFeature, Status: "active", Priority: 1, Created: x.At,
		})
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: e.Project, Profile: book.ProfileFeature,
			Title: "Approved release", Role: "release", Status: "queued",
			Branch: "df3/T01", Effort: "high", Priority: 1, Max: 2,
			Created: x.At, SHA: base, Release: "unverified",
			Stage3Required: true, SpecPath: "docs/spec.md", SpecReviewID: "SR1",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Tick 1 via Portfolio.dispatch -> eng.work: T01 fails smoke, rolls back, and release.Record
	// creates recovery task T02 with the parent's project and Stage 3 binding.
	type launched struct {
		eng   *Engine
		lease book.Lease
	}
	var firstBatch []launched
	if err := p.dispatch(4, func(eng *Engine, l book.Lease) {
		firstBatch = append(firstBatch, launched{eng: eng, lease: l})
	}); err != nil {
		t.Fatal(err)
	}
	if len(firstBatch) != 1 || firstBatch[0].lease.ID != "T01" {
		t.Fatalf("expected only T01 to dispatch first, got %+v", firstBatch)
	}
	if err := firstBatch[0].eng.work(t.Context(), firstBatch[0].lease); err != nil {
		t.Fatalf("work(T01) failed: %v", err)
	}
	s, _ := b.View(0)
	if e.Project != enrolledProject || !s.Projects[e.Project].Push || s.SpecReviews["SR1"].Project != e.Project || s.Requests["R1"].Project != e.Project || s.Tasks["T01"].Project != e.Project {
		t.Fatal("recovery parent lost its enrolled project binding")
	}
	t02 := s.Tasks["T02"]
	if t02.ID != "T02" || t02.Project != enrolledProject || t02.Role != "recovery" || t02.Parent != "T01" || t02.Status != "queued" {
		t.Fatalf("expected queued recovery task T02 for failed T01, got %+v", t02)
	}
	if t02.SpecReviewID != "SR1" || t02.SpecPath != "docs/spec.md" || t02.FastTrack || !t02.Stage3Required || t02.Profile != book.ProfileFeature {
		t.Fatalf("expected release.Record recovery task to inherit Stage 3 fields from T01, got %+v", t02)
	}
	if !scheduler.Proven(s, t02) {
		t.Fatalf("expected scheduler.Proven(s, T02) == true")
	}
	if !CanExecuteCodeTask(s, t02, e.Stage3CutoverAt) {
		t.Fatalf("expected CanExecuteCodeTask to allow proof-validated recovery T02 inheriting parent T01 Stage 3 binding")
	}

	// Unproven recovery task MUST still be rejected by CanExecuteCodeTask and execute().
	forged := book.Task{
		ID: "T99", Request: "R1", Project: e.Project, Parent: "T01",
		Profile: book.ProfileFeature, Role: "recovery", Status: "queued",
		Branch: "df3/T99", Effort: "high", Priority: 1, Max: 1,
		Created: t02.Created, SHA: base, Release: "unverified",
	}
	if CanExecuteCodeTask(s, forged, e.Stage3CutoverAt) {
		t.Fatalf("unproven recovery task must not pass CanExecuteCodeTask")
	}
	forgedAttempt := attempt{Engine: &e, ctx: t.Context(), t: forged, request: s.Requests["R1"], base: base}
	if err := forgedAttempt.execute(s); err == nil || !strings.HasPrefix(fault.Text(err, ""), "STAGE3_REQUIRED · ") {
		t.Fatalf("expected STAGE3_REQUIRED for unproven recovery task, got %v", err)
	}

	// Proof-validated recovery whose post-cutover parent lacks Stage 3 binding MUST also be rejected.
	sNoParentStage3 := s
	sNoParentStage3.Tasks = make(map[string]book.Task, len(s.Tasks))
	for k, v := range s.Tasks {
		sNoParentStage3.Tasks[k] = v
	}
	pNoStage3 := sNoParentStage3.Tasks["T01"]
	pNoStage3.SpecReviewID = ""
	pNoStage3.Stage3Required = false
	sNoParentStage3.Tasks["T01"] = pNoStage3
	if CanExecuteCodeTask(sNoParentStage3, t02, e.Stage3CutoverAt) {
		t.Fatalf("recovery task with unapproved post-cutover parent must not pass CanExecuteCodeTask")
	}

	// Tick 2 via Portfolio.dispatch -> eng.work: T02 must NOT deadlock on spec_review/STAGE3_REQUIRED
	// and must complete recovery release to verified_in_book.
	var secondRun []string
	if err := p.dispatch(4, func(eng *Engine, l book.Lease) {
		secondRun = append(secondRun, l.ID)
		if err := eng.work(t.Context(), l); err != nil {
			t.Errorf("work(%s) failed: %v", l.ID, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(secondRun, []string{"T02"}) {
		t.Fatalf("expected recovery task T02 to dispatch, got %v", secondRun)
	}
	s, _ = b.View(0)
	if s.Tasks["T02"].Status != "done" || s.Tasks["T02"].Release != "verified_in_book" || s.Requests["R1"].Status != "done" {
		t.Fatalf("expected recovery task T02 and R1 to complete verified_in_book, got T02=%+v R1=%+v", s.Tasks["T02"], s.Requests["R1"])
	}
	if !release.Verified(s, s.Proofs["P2"]) {
		t.Fatalf("expected verified recovery proof P2, got %+v", s.Proofs["P2"])
	}
	if !slices.Equal(h.trace, []string{"push", "ci", "deploy", "smoke", "rollback", "push", "ci", "deploy", "smoke"}) {
		t.Fatalf("unexpected release+recovery trace: %v", h.trace)
	}
}

// Drive the existing worker and independent reviewers up to hardened consent.
// The disposable remote then advances B -> S -> R, never backwards. Only the
// installation observations are simulated; the journal uses the real writer.
func compensateRelease(t *testing.T, m *mergeRig) {
	t.Helper()
	m.changeTask("T01", func(task *book.Task) { task.DoD, task.SecurityAudit = "Keep src/a reviewed", true })
	m.run("T01")
	m.approve("T01")
	m.changeTask("T01", func(task *book.Task) { task.Status = "releasing" })
	s := m.state()
	p, ok := reconstructGreenProof(s, s.Tasks["T01"], m.base, m.base, m.Branch, m.checks())
	if !ok {
		t.Fatal("missing reviewed release")
	}
	var binding book.ReleaseBinding
	m.must(m.B.Change(0, "release_step", func(x *book.Tx) (err error) {
		binding, err = release.AcceptCandidate(x, p, strings.Repeat("e", 64))
		return err
	}))
	var r string
	for _, stage := range []string{book.ReleaseMerge, book.ReleasePush, book.ReleaseCI, book.ReleaseDeploy, book.ReleaseSmoke,
		book.ReleaseCompensate, book.ReleaseRevertFF, book.ReleaseRevertPush, book.ReleaseRestore, book.ReleaseProbe} {
		var intent book.ReleaseStep
		m.must(m.B.Change(0, "release_step", func(x *book.Tx) (err error) {
			intent, err = release.BeginIntent(x, binding, stage)
			return err
		}))
		e := book.ReleaseEvidence{Outcome: book.ReleaseOK, EvidenceSHA256: strings.Repeat("f", 64), Observed: intent.Expected}
		switch stage {
		case book.ReleaseMerge, book.ReleaseRevertFF:
			next := p.SHA
			if stage == book.ReleaseRevertFF {
				next = r
			}
			m.git(m.Repo, "merge", "--ff-only", "--no-overwrite-ignore", next)
		case book.ReleasePush, book.ReleaseRevertPush:
			_, err := m.remote.push(m.mainSHA())
			m.must(err)
		case book.ReleaseDeploy:
			e.Observed.Deployed = p.SHA
		case book.ReleaseSmoke:
			e.Outcome, e.FailureCode = book.ReleaseFailed, "RELEASE_SMOKE"
			e.FailureDigest, e.LogSHA256 = strings.Repeat("b", 64), strings.Repeat("c", 64)
		case book.ReleaseCompensate:
			dir := t.TempDir()
			m.git(m.Repo, "worktree", "add", "--detach", dir, p.SHA)
			m.git(dir, "revert", "--no-edit", p.SHA)
			r = m.git(dir, "rev-parse", "HEAD")
			e.RollbackCommit, e.TreeEqual = r, m.git(dir, "rev-parse", "HEAD^{tree}") == m.git(dir, "rev-parse", m.base+"^{tree}")
		case book.ReleaseRestore:
			e.Observed.Deployed = m.base
		}
		e.Observed.Local, e.Observed.Remote = m.mainSHA(), m.git(m.remote.bareRemote, "rev-parse", "refs/heads/main")
		m.must(m.B.Change(0, "release_step", func(x *book.Tx) error { return release.RecordEvidence(x, intent, e) }))
	}
	failed, err := m.state().ReleaseProof(binding)
	m.must(err)
	m.must(m.B.Change(0, "release", func(x *book.Tx) error { return release.Record(x, failed) }))
	m.restart()
}

func TestRecoveryReconstructionRespectsParentCutover(t *testing.T) {
	m := newMergeRig(t, true, book.ProfileHardened)
	// Collect valid rollback and repair receipts before enabling the project cutover.
	m.Stage3CutoverAt = 0
	m.changeTask("T01", func(task *book.Task) {
		task.Created, task.Stage3Required, task.FastTrack = 1000, false, false
		task.SpecReviewID, task.SpecPath = "", ""
	})
	compensateRelease(t, m)
	m.runners["T02"] = &dualHarness{editFile: "src/a"}
	m.run("T02")
	m.approve("T02")
	s := m.state()
	parent, child := s.Tasks["T01"], s.Tasks["T02"]
	main, base := m.mainSHA(), m.verifiedBase(s)
	if _, ok := reconstructGreenProof(s, child, main, base, m.Branch, m.checks()); !ok || !release.RecoveryCheckout(s, child, m.Repo, m.Branch) {
		t.Fatal("expected valid recovery checkout and worker/L1/L2 receipts without cutover")
	}

	m.Stage3CutoverAt = 1000
	if CanExecuteCodeTask(s, parent, m.Stage3CutoverAt) || CanExecuteCodeTask(s, child, m.Stage3CutoverAt) {
		t.Fatal("unreviewed parent at cutover must not authorize recovery")
	}
	a := attempt{Engine: m.Engine, t: child, ctx: t.Context()}
	assertFaultCode(t, a.prepare(s), "RECOVERY_BASE")
	if _, ok := reconstructGreenProofAt(s, child, main, base, m.Branch, m.checks(), m.Stage3CutoverAt); ok {
		t.Fatal("reconstructed recovery proof despite the parent cutover gate")
	}
}

func TestRecoveryPrepareReconstructAndStage3(t *testing.T) {
	m := newMergeRig(t, true, book.ProfileHardened)
	compensateRelease(t, m)
	s := m.state()
	failed, child := s.Proofs["P1"], s.Tasks["T02"]
	r := failed.RollbackCommit
	if r == "" || m.verifiedBase(s) != failed.Base || r != m.mainSHA() || child.SHA != r || !scheduler.Proven(s, child) ||
		!CanExecuteCodeTask(s, child, m.Stage3CutoverAt) {
		t.Fatal("restarted engine lost B or R")
	}
	for _, drift := range []string{"checkout S", "checkout B", "scope", "feedback", "decision", "review", "newer round", "legacy", "deployed R"} {
		bad := m.state()
		c := child
		switch drift {
		case "checkout S":
			c.SHA = failed.SHA
		case "checkout B":
			c.PinnedMain = failed.Base
		case "scope":
			c.AllowedPaths = []string{"src/"}
		case "feedback":
			c.Feedback = "other failure"
		case "decision":
			d := bad.Decisions["D2"]
			d.SHA = r
			bad.Decisions[d.ID] = d
		case "review":
			sr := bad.SpecReviews[c.SpecReviewID]
			sr.Findings = []book.SpecFinding{{ID: "F1", Status: "still_open"}}
			bad.SpecReviews[sr.ID] = sr
		case "newer round":
			sr := bad.SpecReviews[c.SpecReviewID]
			sr.ID, sr.Round = "SR2", sr.Round+1
			bad.SpecReviews[sr.ID] = sr
		case "legacy":
			bad.ReleaseSteps = nil
			p, d := failed, bad.Decisions["D2"]
			p.RollbackCommit, p.FailureDigest, d.Kind, d.Ref = "", "", "", ""
			bad.Proofs[p.ID], bad.Decisions[d.ID] = p, d
			c.SHA, c.Feedback, c.PinnedMain, c.BaseAfterDeps = p.SHA, p.Failed, "", ""
		case "deployed R":
			m.LastVerified = r
		}
		bad.Tasks[c.ID] = c
		if drift != "deployed R" && CanExecuteCodeTask(bad, c, m.Stage3CutoverAt) {
			t.Fatal("Stage 3 granted", drift)
		}
		a := attempt{Engine: m.Engine, t: c, ctx: t.Context()}
		assertFaultCode(t, a.prepare(bad), "RECOVERY_BASE")
		m.LastVerified = failed.Base
	}
	m.runners[child.ID] = &dualHarness{editFile: "src/a"}
	m.run(child.ID)
	approved := m.approve(child.ID)
	m.restart()
	s = m.state()
	c := s.Tasks[child.ID]
	if c.SHA != approved || c.PinnedMain != r || c.BaseAfterDeps != r || m.git(c.Worktree, "rev-parse", "HEAD^") != r || c.Feedback != child.Feedback {
		t.Fatal("worker did not start on R with the original feedback")
	}
	m.assertRuns(child.ID, 1, 1)
	p, ok := reconstructGreenProofAt(s, c, r, failed.Base, m.Branch, m.checks(), m.Stage3CutoverAt)
	if !ok || p.AttemptID == failed.AttemptID || p.L2 == failed.L2 || p.L2Spec == failed.L2Spec || p.L1 == failed.L1 {
		t.Fatal("repair lacked a fresh independent proof")
	}
	for _, pair := range [][2]string{{failed.SHA, failed.Base}, {failed.Base, failed.Base}, {r, r}, {r, failed.SHA}} {
		if _, ok := reconstructGreenProof(s, c, pair[0], pair[1], m.Branch, m.checks()); ok {
			t.Fatal("reconstructed against incorrect checkout or installation", pair)
		}
	}
	legacy := m.state()
	legacy.ReleaseSteps = nil
	prior, d := failed, legacy.Decisions["D2"]
	prior.RollbackCommit, prior.FailureDigest, d.Kind, d.Ref = "", "", "", ""
	legacy.Proofs[prior.ID], legacy.Decisions[d.ID] = prior, d
	if _, ok := reconstructGreenProof(legacy, c, r, failed.Base, m.Branch, m.checks()); ok {
		t.Fatal("reconstructed live proof from pre-journal rollback")
	}
	if _, err := release.Execute(t.Context(), legacy, m.Repo, p, m, func() error { t.Fatal("legacy receipt reached publication fence"); return nil }); err == nil || len(m.stages) != 0 {
		t.Fatal("legacy receipt granted a new push")
	}
	l := m.claim(c.ID)
	s = m.state()
	a := attempt{Engine: m.Engine, t: s.Tasks[c.ID], l: l, ctx: t.Context()}
	m.must(a.own(s))
	defer a.keepAlive()()
	m.must(a.prepare(s))
	if a.main != r || a.base != failed.Base || a.t.SHA != approved {
		t.Fatal("confirmation resume lost the authorized repair")
	}
	m.must(a.retry("P1 failed repair"))
	if s := m.state(); s.Tasks[c.ID].Status != "waiting_owner" || s.Tasks[c.ID].Rework != 0 || s.Questions["Q3"].Kind != "red_stop" ||
		s.Tasks[c.ID].Feedback != child.Feedback || len(s.Tasks) != 2 {
		t.Fatal("failed repair scheduled rework instead of freezing")
	}
}

func TestBaseAfterDepsPersistedAcrossReworkAndStrictTicketScope(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	repo := filepath.Join(root, "repo")

	// Create an upstream dependency commit on branch df3/T01 touching docs/dep.md
	// (inside project Scope ["README.md", "docs/", "src/"], outside T02's AllowedPaths ["src/t2.go"]).
	depTree := filepath.Join(root, "T01")
	if _, err := runtime.Git(repo, "worktree", "add", "-b", "df3/T01", depTree, base); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(depTree, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(depTree, "docs", "dep.md"), []byte("# Upstream dep\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Git(depTree, "add", "docs/dep.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Git(depTree, "commit", "-m", "upstream dep"); err != nil {
		t.Fatal(err)
	}
	depSHA, err := runtime.Git(depTree, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	if err := b.Change(0, "seed_dep_and_scoped_task", func(x *book.Tx) error {
		x.Put(book.Request{ID: "R1", Project: "demo", Title: "Scoped task", Outcome: "Done", Raw: "Scoped", Profile: book.ProfileFeature, Status: "active", Priority: 2, Created: x.At})
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: "demo", Profile: book.ProfileFeature,
			Title: "Upstream dep", Role: "worker", Status: "done",
			Worktree: depTree, Branch: "df3/T01", Effort: "medium", Priority: 2, Max: 1,
			Created: x.At, SHA: depSHA, Release: "not_required",
		})
		x.Put(book.Task{
			ID: "T02", Request: "R1", Project: "demo", Profile: book.ProfileFeature,
			Title: "Scoped child", Role: "worker", Status: "queued",
			Deps: []string{"T01"}, Branch: "df3/T02", Effort: "medium", Priority: 2, Max: 2,
			Created: x.At, SHA: base, Release: "unverified",
			AllowedPaths: []string{"src/t2.go"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Project ScopeMode is "warn", but T02 has AllowedPaths -> MUST enforce strict scope on BaseAfterDeps..sha.
	h := &profileHarness{editFile: "src/t2.go", rejectRemaining: 1}
	e := makeProfileEngine(root, base, b, h, false)
	e.ScopeMode = "warn"

	// Tick 1: prepare merges T01, persists BaseAfterDeps, worker commits sha1, critic rejects -> rework.
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, _ := b.View(0)
	t02After1 := s.Tasks["T02"]
	if t02After1.Status != "rework" || t02After1.Rework != 1 {
		t.Fatalf("expected T02 in rework after attempt 1, got %+v", t02After1)
	}
	if t02After1.BaseAfterDeps == "" || t02After1.BaseAfterDeps == base || t02After1.BaseAfterDeps == t02After1.SHA {
		t.Fatalf("expected immutable BaseAfterDeps distinct from main (%s) and worker SHA (%s), got %q", base, t02After1.SHA, t02After1.BaseAfterDeps)
	}
	firstBaseAfterDeps := t02After1.BaseAfterDeps
	firstWorkerSHA := t02After1.SHA

	// Tick 2: rework runs on existing worktree; BaseAfterDeps MUST remain immutable!
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, _ = b.View(0)
	t02After2 := s.Tasks["T02"]
	if t02After2.Status != "done" || s.Requests["R1"].Status != "done" {
		t.Fatalf("expected T02 and R1 done after rework, got T02=%+v R1=%+v", t02After2, s.Requests["R1"])
	}
	if t02After2.BaseAfterDeps != firstBaseAfterDeps {
		t.Fatalf("BaseAfterDeps mutated across rework: want %s, got %s", firstBaseAfterDeps, t02After2.BaseAfterDeps)
	}
	if t02After2.SHA == firstWorkerSHA {
		t.Fatalf("expected rework to produce a new commit SHA")
	}

	var workerJobs []runtime.Job
	for _, j := range h.jobs {
		if j.Role == "worker" {
			workerJobs = append(workerJobs, j)
		}
	}
	if len(workerJobs) != 2 {
		t.Fatalf("expected 2 worker jobs across rework, got %d", len(workerJobs))
	}
	for i, wj := range workerJobs {
		if wj.ScopeMode != "strict" {
			t.Fatalf("worker attempt %d: AllowedPaths must override project scope_mode=warn to strict, got %q", i+1, wj.ScopeMode)
		}
		if !slices.Equal(wj.Scope, []string{"src/t2.go"}) {
			t.Fatalf("worker attempt %d: unexpected effective scope %v", i+1, wj.Scope)
		}
		if wj.BaseAfterDeps != firstBaseAfterDeps {
			t.Fatalf("worker attempt %d: BaseAfterDeps=%q want=%q", i+1, wj.BaseAfterDeps, firstBaseAfterDeps)
		}
	}
	if workerJobs[1].SHA != firstWorkerSHA {
		t.Fatalf("worker attempt 2 should start from attempt 1 SHA %s, got %s", firstWorkerSHA, workerJobs[1].SHA)
	}

	// Out-of-scope edit on a project with scope_mode=warn MUST be rejected when Task.AllowedPaths is non-empty.
	root2, base2, b2 := setupProfileEnv(t, false)
	if err := b2.Change(0, "seed_oob", func(x *book.Tx) error {
		x.Put(book.Request{ID: "R1", Project: "demo", Title: "OOB", Outcome: "Done", Raw: "OOB", Profile: book.ProfileFeature, Status: "active", Priority: 2, Created: x.At})
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: "demo", Profile: book.ProfileFeature,
			Title: "Strict ticket scope", Role: "worker", Status: "queued",
			Branch: "df3/T01", Effort: "medium", Priority: 2, Max: 1,
			Created: x.At, SHA: base2, Release: "unverified",
			AllowedPaths: []string{"src/only.go"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h2 := &profileHarness{editFile: "docs/outside.md"}
	e2 := makeProfileEngine(root2, base2, b2, h2, false)
	e2.ScopeMode = "warn" // docs/outside.md is in project Scope, but NOT in T01.AllowedPaths!
	if err := e2.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s2, _ := b2.View(0)
	if s2.Tasks["T01"].Status != "waiting_owner" {
		t.Fatalf("out-of-scope edit with AllowedPaths must stop task in waiting_owner even when project scope_mode=warn, got %+v", s2.Tasks["T01"])
	}
	if q := s2.Questions["Q1"]; !strings.Contains(q.Text, "SCOPE_STRICT") {
		t.Fatalf("expected SCOPE_STRICT red_stop question, got %+v", q)
	}

	// Empty intersection between Task.AllowedPaths and project Scope MUST fail closed before calling adapter.
	root3, base3, b3 := setupProfileEnv(t, false)
	if err := b3.Change(0, "seed_empty_intersect", func(x *book.Tx) error {
		x.Put(book.Request{ID: "R1", Project: "demo", Title: "Disjoint", Outcome: "Done", Raw: "Disjoint", Profile: book.ProfileFeature, Status: "active", Priority: 2, Created: x.At})
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: "demo", Profile: book.ProfileFeature,
			Title: "Disjoint scope", Role: "worker", Status: "queued",
			Branch: "df3/T01", Effort: "medium", Priority: 2, Max: 1,
			Created: x.At, SHA: base3, Release: "unverified",
			AllowedPaths: []string{"outside/file.go"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h3 := &profileHarness{editFile: "outside/file.go"}
	e3 := makeProfileEngine(root3, base3, b3, h3, false)
	if err := e3.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s3, _ := b3.View(0)
	if len(h3.jobs) != 0 {
		t.Fatalf("empty scope intersection must fail closed before adapter call, got jobs=%+v", h3.jobs)
	}
	if q := s3.Questions["Q1"]; !strings.Contains(q.Text, "SCOPE_EMPTY") {
		t.Fatalf("expected SCOPE_EMPTY red_stop question, got %+v", q)
	}
}

func TestEngineFastTrackBoundaryEnforcement(t *testing.T) {
	var big strings.Builder
	for range 25 {
		big.WriteString("line\n")
	}

	// 1. Normal FastTrack task exceeding 20 lines -> rejected with FAST_TRACK_EXCEEDED.
	root1, base1, b1 := setupProfileEnv(t, false)
	if err := b1.Change(0, "seed_ft_normal", func(x *book.Tx) error {
		x.Put(book.Request{ID: "R1", Project: "demo", Title: "FT 25 lines", Outcome: "Done", Raw: "FT", Profile: book.ProfileQuick, Status: "active", Priority: 2, Created: x.At})
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: "demo", Profile: book.ProfileQuick,
			Title: "FT normal", Role: "worker", Status: "queued",
			Branch: "df3/T01", Effort: "medium", Priority: 2, Max: 1,
			Created: x.At, SHA: base1, Release: "unverified",
			Stage3Required: true, FastTrack: true, UrgentIncident: false,
			AllowedPaths: []string{"src/ft.go"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h1 := &profileHarness{editFile: "src/ft.go", editContent: big.String()}
	e1 := makeProfileEngine(root1, base1, b1, h1, false)
	e1.Stage3CutoverAt = 1000
	if err := e1.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s1, _ := b1.View(0)
	if s1.Tasks["T01"].Status != "waiting_owner" || !strings.Contains(s1.Questions["Q1"].Text, "FAST_TRACK_EXCEEDED") {
		t.Fatalf("expected FAST_TRACK_EXCEEDED waiting_owner stop for 25-line normal fast-track, got task=%+v q=%+v", s1.Tasks["T01"], s1.Questions["Q1"])
	}

	// 2. UrgentIncident FastTrack task exceeding 20 lines (1 file) -> accepted with mandatory blind critic.
	root2, base2, b2 := setupProfileEnv(t, false)
	if err := b2.Change(0, "seed_ft_urgent", func(x *book.Tx) error {
		x.Put(book.Request{ID: "R1", Project: "demo", Title: "FT urgent 25 lines", Outcome: "Done", Raw: "FT urgent", Profile: book.ProfileQuick, Status: "active", Priority: 2, Created: x.At})
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: "demo", Profile: book.ProfileQuick,
			Title: "FT urgent", Role: "worker", Status: "queued",
			Branch: "df3/T01", Effort: "medium", Priority: 2, Max: 1,
			Created: x.At, SHA: base2, Release: "unverified",
			Stage3Required: true, FastTrack: true, UrgentIncident: true,
			AllowedPaths: []string{"src/ft.go"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h2 := &profileHarness{editFile: "src/ft.go", editContent: big.String()}
	e2 := makeProfileEngine(root2, base2, b2, h2, false)
	e2.Stage3CutoverAt = 1000
	if err := e2.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	s2, _ := b2.View(0)
	if s2.Tasks["T01"].Status != "done" || s2.Requests["R1"].Status != "done" || s2.Proofs["P1"].L2 == "" || s2.Proofs["P1"].L2Skipped {
		t.Fatalf("expected urgent 25-line fast-track to complete with mandatory blind L2, got task=%+v proof=%+v", s2.Tasks["T01"], s2.Proofs["P1"])
	}
}
