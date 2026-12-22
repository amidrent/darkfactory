package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/verify"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Use the real scheduler, immutable Book, review snapshots, linked Git trees
// and check commands. Only the agents and external deployment are simulated.
type mergeRig struct {
	*Engine
	t             *testing.T
	base          string
	runners       map[string]*dualHarness
	afterCheck    func(runtime.Job)
	skipHeadCheck bool
	stages        []string
	remote        *bareRemoteTransport
	failSmoke     bool
	rollback      string
}

func newMergeRig(t *testing.T, publish bool, profile string) *mergeRig {
	t.Helper()
	// Local merges require an enrolled project even when publication is off.
	root, base, b := setupProfileProject(t, enrolledProject, publish)
	m := bindMergeRig(t, root, base, b, publish)
	m.must(m.Validate())
	role, state := "worker", "not_required"
	if publish {
		role, state = "release", "unverified"
		m.remote = newBareRemote(t, m.Repo, m.Branch, base)
	}
	// Bind the review artifacts and all Book facts to the same project from the start.
	storeDir := filepath.Join(root, ".local", "state", "df3-live", "spec-reviews")
	stored, specSHA, planSHA, _ := writeTestSpecReviewBundle(t, storeDir, m.Project, "case-merge", 1,
		[]byte("# Spec Snapshot\n"), []byte("# Plan Snapshot\n"), nil,
		[]byte(`{"case_id":"case-merge","round":1,"status":"pass"}`))
	spec, ok := book.LookupProfile(profile)
	if !ok {
		t.Fatalf("unknown merge profile %q", profile)
	}
	m.must(b.Change(0, "seed_merge", func(x *book.Tx) error {
		x.Put(book.SpecReview{
			ID: "SR1", Project: m.Project, CaseID: "case-merge", Round: 1, Profile: profile,
			SpecPath: "docs/spec.md", PlanPath: "docs/plan.md", SpecSHA256: specSHA, PlanSHA256: planSHA,
			ManifestSHA256: strings.Repeat("a", 64), ReportRelPath: stored.ReportRelPath, ReportSHA256: stored.ReportSHA256,
			Status: "pass", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", AuthorFamilies: []string{"google"}, At: x.At,
		})
		x.Put(book.Request{ID: "R1", Project: m.Project, Title: "First sibling", Outcome: "Done", Raw: "First sibling",
			Profile: profile, Status: "active", Priority: 2, Created: x.At})
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: m.Project, Title: "First sibling", Profile: profile, Role: role, Release: state,
			Branch: "df3/T01", SHA: base, Status: "queued", Effort: "high", Priority: 2, Max: spec.MaxRework, Created: x.At,
			Stage3Required: true, SpecPath: "docs/spec.md", SpecReviewID: "SR1", ReviewMode: "dual", AllowedPaths: []string{"src/a"},
		})
		return nil
	}))
	m.runners["T01"] = &dualHarness{editFile: "src/a"}
	return m
}

func bindMergeRig(t *testing.T, root, base string, b *book.Book, publish bool) *mergeRig {
	t.Helper()
	m := &mergeRig{t: t, base: base, runners: map[string]*dualHarness{}}
	e := makeDualEngine(root, base, b, m, publish)
	e.Project = enrolledProject
	e.LocalMerge = !publish
	e.L1Cmd = "test -f README.md && (test -d src || test -f config/defaults.txt)"
	e.ScopeMode = "strict"
	e.Scope = []string{"src/", "config/"}
	e.Transport = m
	m.Engine = &e
	return m
}

func (m *mergeRig) Call(ctx context.Context, j runtime.Job) (runtime.Result, error) {
	h := m.runners[j.Task]
	if h == nil {
		return runtime.Result{}, book.ErrDenied
	}
	r, err := h.Call(ctx, j)
	if err == nil && j.Role == "check" && m.afterCheck != nil {
		m.afterCheck(j)
	}
	if err == nil && !m.skipHeadCheck {
		_, err = j.CheckHead(r.SHA)
	}
	return r, err
}

func (m *mergeRig) Step(_ context.Context, stage, sha string) (string, error) {
	m.stages = append(m.stages, stage)
	switch stage {
	case "push":
		return m.remote.push(sha)
	case "smoke":
		if m.failSmoke {
			return "", book.ErrDenied
		}
	case "rollback":
		m.rollback = sha
	}
	return sha, nil
}

func (m *mergeRig) must(err error) {
	m.t.Helper()
	if err != nil {
		m.t.Fatal(err)
	}
}

func (m *mergeRig) git(dir string, args ...string) string {
	m.t.Helper()
	out, err := runtime.Git(dir, args...)
	if err != nil {
		m.t.Fatal(args, err)
	}
	return out
}

func (m *mergeRig) mainSHA() string {
	m.t.Helper()
	return m.git(m.Repo, "rev-parse", "refs/heads/main")
}

func (m *mergeRig) state() book.State {
	m.t.Helper()
	s, err := m.B.View(0)
	m.must(err)
	return s
}

func (m *mergeRig) changeTask(id string, fn func(*book.Task)) {
	m.t.Helper()
	m.must(m.B.Change(0, "fixture_task", func(x *book.Tx) error {
		t := x.Tasks[id]
		fn(&t)
		x.Put(t)
		return nil
	}))
}

func (m *mergeRig) add(id, path string) *dualHarness {
	m.t.Helper()
	main := m.mainSHA()
	m.must(m.B.Change(0, "sibling", func(x *book.Tx) error {
		first := x.Tasks["T01"]
		task := book.Task{
			ID: id, Branch: "df/" + id, Project: m.Project, Request: first.Request, Title: "Sibling " + id,
			Role: first.Role, Profile: first.Profile, Release: "not_required", ReviewMode: "dual",
			SpecPath: first.SpecPath, SpecReviewID: first.SpecReviewID, Stage3Required: true,
			Created: x.At, Priority: 2, Max: 3, Status: "queued", SHA: main, AllowedPaths: []string{path},
		}
		if task.Role == "release" {
			task.Release, task.Request = "unverified", "R-"+id
			x.Put(book.Request{ID: task.Request, Project: m.Project, Status: "active", Created: x.At})
		}
		x.Put(task)
		return nil
	}))
	h := &dualHarness{editFile: path}
	m.runners[id] = h
	return h
}

func (m *mergeRig) claim(id string) book.Lease {
	m.t.Helper()
	var l book.Lease
	m.must(m.B.Change(0, "dispatch", func(x *book.Tx) error {
		var err error
		l, err = scheduler.Tick(x, m.Limits, id)
		return err
	}))
	return l
}

func (m *mergeRig) run(id string) {
	m.t.Helper()
	l := m.claim(id)
	m.active.Store(l.Token, true)
	defer m.active.Delete(l.Token)
	m.must(m.work(m.t.Context(), l))
}

func (m *mergeRig) restart() {
	m.t.Helper()
	m.B.Close()
	b, err := book.OpenExisting(filepath.Join(m.Home, "store", "book.db"))
	m.must(err)
	m.t.Cleanup(b.Close)
	m.Engine = &Engine{B: b, Policy: m.Policy, Adapter: m, Transport: m}
}

func (m *mergeRig) advance(path string) string {
	m.t.Helper()
	file := filepath.Join(m.Repo, path)
	m.must(os.MkdirAll(filepath.Dir(file), 0700))
	m.must(os.WriteFile(file, []byte("independent advance\n"), 0600))
	m.git(m.Repo, "add", path)
	m.git(m.Repo, "commit", "-m", "advance base")
	return m.mainSHA()
}

func (m *mergeRig) proof(id string) book.Proof {
	m.t.Helper()
	s := m.state()
	var found book.Proof
	for _, p := range s.Proofs {
		if p.Task != id {
			continue
		}
		if found.ID != "" || !release.Green(s, p) {
			m.t.Fatalf("duplicate or invalid proof for %s: %+v", id, p)
		}
		found = p
	}
	if found.ID == "" {
		m.t.Fatalf("missing proof for %+v, questions=%+v", s.Tasks[id], s.Questions)
	}
	return found
}

func (m *mergeRig) assertRuns(id string, attempts, checks int) {
	m.t.Helper()
	counts := map[string]int{}
	for _, run := range m.state().Runs {
		if run.Task == id {
			counts[run.Role]++
		}
	}
	if counts["worker"] != attempts || counts["critic"] != attempts || counts["spec_critic"] != attempts || counts["check"] != checks {
		m.t.Fatalf("%s: got runs %v, want %d worker/5A/5B sets and %d checks", id, counts, attempts, checks)
	}
}

func (m *mergeRig) assertLineage(p book.Proof, from, replayBase, main string) {
	m.t.Helper()
	s := m.state()
	task := s.Tasks[p.Task]
	if p.RebasedFrom != from || p.RebasedReplayBase != replayBase || p.Main != main || p.Merge != p.SHA || p.SHA != m.mainSHA() ||
		p.ReviewedSHA == p.SHA || p.AttemptID == "" || task.PinnedMain != main || task.BaseAfterDeps != main || task.SHA != p.SHA ||
		task.ReviewedSHA != p.ReviewedSHA || task.DiffSHA256 != p.DiffSHA256 || p.ManifestSHA256 != s.SpecReviews[task.SpecReviewID].ManifestSHA256 {
		m.t.Fatalf("bad rebase bindings: proof=%+v task=%+v", p, task)
	}
	for _, id := range []string{p.Worker, p.L1, p.L2, p.L2Spec, p.Arbiter, p.SpecArbiter} {
		if r := s.Runs[id]; id != "" && (r.SHA != p.ReviewedSHA || r.AttemptID != p.AttemptID) {
			m.t.Fatalf("wrong reviewed receipt: %+v", r)
		}
	}
	if r := s.Runs[p.RebaseL1]; r.SHA != p.SHA || r.AttemptID != p.AttemptID || r.ManifestSHA256 != p.ManifestSHA256 || r.Start < max(s.Runs[p.L2].End, s.Runs[p.L2Spec].End) {
		m.t.Fatalf("wrong post-rebase receipt: %+v", r)
	}
	ref := "refs/df-reviewed/" + p.Task + "/" + p.AttemptID
	if m.git(m.Repo, "rev-parse", ref) != p.ReviewedSHA || (from != replayBase && m.git(m.Repo, "rev-parse", ref+"-base") != replayBase) {
		m.t.Fatal("wrong reviewed anchors")
	}
	for _, endpoints := range [][2]string{{p.RebasedReplayBase, p.ReviewedSHA}, {p.Main, p.SHA}} {
		digest, err := runtime.DiffDigest(m.Repo, endpoints[0], endpoints[1])
		m.must(err)
		if digest != p.DiffSHA256 {
			m.t.Fatalf("non-reproducible diff %v: got %s want %s", endpoints, digest, p.DiffSHA256)
		}
	}
}

func TestMergeQueueDisjointSiblingsAndReachability(t *testing.T) {
	m := newMergeRig(t, false, book.ProfileFeature)
	b := m.add("T02", "src/b")
	b.onWorkerDone = func() {
		m.run("T01")          // B's worker is still running on M0.
		m.add("T03", "src/b") // Queued on M1, not a landed declaration.
	}
	m.run("T02")
	a, p := m.proof("T01"), m.proof("T02")
	s := m.state()
	if a.Merge != a.SHA || s.Tasks["T03"].SHA != a.Merge || s.Tasks["T03"].Status != "queued" ||
		s.Runs[p.Worker].Start >= s.Runs[a.Worker].End || s.Runs[a.Worker].Start >= s.Runs[p.Worker].End ||
		len(s.Questions) != 0 || len(m.stages) != 0 || s.Tasks["T02"].Rework != 0 || s.Tasks["T02"].Feedback != "" {
		t.Fatalf("unexpected queue state: %+v %+v", s.Tasks, s.Questions)
	}
	m.assertRuns("T01", 1, 1)
	m.assertRuns("T02", 1, 2)
	m.assertLineage(p, m.base, m.base, a.Merge)
	for _, id := range []string{"T01", "T02"} {
		m.git(m.Repo, "worktree", "remove", s.Tasks[id].Worktree)
	}
	m.git(m.Repo, "reflog", "expire", "--expire=now", "--all")
	m.git(m.Repo, "gc", "--prune=now")
	m.assertLineage(p, m.base, m.base, a.Merge)
}

func TestMergeQueueDependencyReplayBase(t *testing.T) {
	m := newMergeRig(t, false, book.ProfileFeature)
	m.LocalMerge = false
	b := m.add("T02", "src/b")
	m.changeTask("T02", func(task *book.Task) { task.Deps = []string{"T01"} })
	m.run("T01")
	dep := m.proof("T01")
	if dep.Merge != "" || m.mainSHA() != m.base {
		t.Fatal("non-integrating acceptance advanced the checkout")
	}
	m.LocalMerge = true
	var m1 string
	b.onWorkerDone = func() {
		m.git(m.Repo, "merge", "--ff-only", dep.SHA)
		m1 = m.advance("src/c")
	}
	m.run("T02")
	m.assertLineage(m.proof("T02"), m.base, dep.SHA, m1)
}

func TestMergeQueueRequiresDeclaredAndActualDisjointness(t *testing.T) {
	for _, tc := range []string{"broad_landed", "unscoped_landed", "unscoped_candidate", "overlapping_delta"} {
		t.Run(tc, func(t *testing.T) {
			m := newMergeRig(t, false, book.ProfileFeature)
			m.Scope = []string{"src/"}
			b := m.add("T02", "src/b")
			b.onWorkerDone = func() { m.run("T01") }
			switch tc {
			case "broad_landed":
				m.changeTask("T01", func(task *book.Task) { task.AllowedPaths = []string{"src/"} })
			case "unscoped_landed":
				m.changeTask("T01", func(task *book.Task) { task.AllowedPaths = nil })
			case "unscoped_candidate":
				m.changeTask("T02", func(task *book.Task) { task.AllowedPaths = nil })
				m.skipHeadCheck = true // Exercise the independent queue gate even with a permissive adapter.
			case "overlapping_delta":
				b.onWorkerDone = func() { m.advance("src/b") }
				m.skipHeadCheck = true
			}
			m.run("T02")
			s := m.state()
			task := s.Tasks["T02"]
			w := latestCompletedWorker(s, task)
			if task.Status != "rework" || !strings.HasPrefix(task.Feedback, "BASE_MOVED") || task.PinnedMain != m.base ||
				w.ID == "" || task.SHA != w.SHA || !runtime.Clean(task.Worktree, w.SHA) || m.git(m.Repo, "for-each-ref", "refs/df-reviewed/T02") != "" {
				t.Fatalf("queue changed an ineligible candidate: %+v, questions=%+v", task, s.Questions)
			}
			if tc != "overlapping_delta" && m.proof("T01").Merge != m.mainSHA() {
				t.Fatal("missing landed sibling")
			}
			if tc == "broad_landed" || tc == "unscoped_landed" {
				b.onWorkerDone = nil
				m.run("T02")
				next := m.state()
				got, q := next.Tasks[task.ID], next.Questions["Q1"]
				if got.Status != "waiting_owner" || got.Rework != task.Rework || got.SHA != task.SHA ||
					q.Task != task.ID || q.Kind != "red_stop" || !strings.HasPrefix(q.Text, "BASE_MOVED") {
					t.Fatalf("rework did not stop at prepare: task=%+v question=%+v", got, q)
				}
				for _, mark := range next.History {
					if mark.At > s.Last && mark.Kind == "prepared" && mark.ID == task.ID {
						t.Fatal("rework passed prepare despite a conflicting landed declaration")
					}
				}
				m.assertRuns(task.ID, 1, 1)
			}
			for _, j := range b.jobs {
				if j.DisjointRebaseEligible != (tc != "unscoped_candidate") || len(j.Scope) == 0 {
					t.Fatalf("wrong receipt eligibility: %+v", j)
				}
				if tc == "unscoped_candidate" && j.Role == "worker" {
					_, err := j.CheckHead(w.SHA)
					assertFaultCode(t, err, "BASE_MOVED")
				}
			}
		})
	}
}

func TestMergeQueuePinnedMainAcrossThreeSiblingRework(t *testing.T) {
	m := newMergeRig(t, false, book.ProfileFeature)
	b := m.add("T02", "src/b")
	m.add("T03", "src/c")
	b.onWorkerDone = func() { m.run("T01") }
	// B passes on its own but fails the real L1 command when paired with A.
	m.L1Cmd = "test ! -f src/a || test ! -f src/b || grep -qx fixed src/b"
	m.run("T02")
	first := m.state().Tasks["T02"]
	m1 := m.mainSHA()
	if first.Status != "rework" || !strings.HasPrefix(first.Feedback, "POST_REBASE_L1") || first.PinnedMain != m1 || first.BaseAfterDeps != m1 ||
		first.ReviewedSHA != "" || first.RebasedFrom != "" || first.RebasedReplayBase != "" || first.DiffSHA256 != "" || first.PendingMergeBranch != "" || first.PendingMergeMain != "" {
		t.Fatalf("bad retry bindings %+v", first)
	}
	b.onWorkerDone, b.editContent = nil, "fixed\n"
	m.run("T03")
	m2 := m.mainSHA()
	m.run("T02")
	m.assertRuns("T02", 2, 4)
	m.assertLineage(m.proof("T02"), m1, m1, m2)
	for _, j := range b.jobs {
		if j.Role == "worker" && j.SHA == first.SHA {
			if j.Main != m1 || j.BaseAfterDeps != m1 || !slices.Equal(j.Scope, []string{"src/b"}) {
				t.Fatalf("rework absorbed C's commit: %+v", j)
			}
			return
		}
	}
	t.Fatal("missing rework on the pinned checkout")
}

func TestMergeQueuePublishingDAG(t *testing.T) {
	m := newMergeRig(t, true, book.ProfileFeature)
	m.LocalMerge = true // Publication still wins, only for the release role.
	m.add("T02", "src/b")
	m.changeTask("T01", func(task *book.Task) { task.Role, task.Release = "worker", "not_required" })
	m.changeTask("T02", func(task *book.Task) { task.Request, task.Deps = "R1", []string{"T01"} })
	m.run("T01")
	if p := m.proof("T01"); p.Merge != "" || len(m.stages) != 0 || m.mainSHA() != m.base || m.state().Tasks["T01"].Status != "done" || m.state().Requests["R1"].Status != "active" {
		t.Fatalf("intermediate task attempted publication: %+v %v", p, m.stages)
	}
	m.run("T02")
	p := m.proof("T02")
	if !release.Verified(m.state(), p) || !slices.Equal(m.stages, []string{"push", "ci", "deploy", "smoke"}) ||
		m.git(m.remote.bareRemote, "rev-parse", "refs/heads/main") != p.SHA || m.state().Requests["R1"].Status != "done" {
		t.Fatalf("missing publication: %+v %v", p, m.stages)
	}
}

func TestMergeQueuePublishingBaseRefreshAndRecoveryFence(t *testing.T) {
	m := newMergeRig(t, true, book.ProfileFeature)
	b := m.add("T02", "src/b")
	b.onWorkerDone = func() {
		m.run("T01")
		m.failSmoke = true
	}
	m.run("T02")
	m1, failed := m.proof("T01"), m.proof("T02")
	if !release.Verified(m.state(), m1) || failed.Base != m1.SHA || failed.Rollback != m1.SHA || m.rollback != m1.SHA || failed.Failed != "smoke" {
		t.Fatalf("rollback targeted a stale base: %+v, stages=%v", failed, m.stages)
	}
	m.assertLineage(failed, m.base, m.base, m1.SHA)
	before := len(m.stages)
	m.runners["T03"] = &dualHarness{editFile: "src/b", onWorkerDone: func() { m.advance("src/external") }}
	m.run("T03")
	if s := m.state(); !strings.HasPrefix(s.Questions["Q1"].Text, "RECOVERY_BASE") || len(m.stages) != before || len(s.Proofs) != 2 {
		t.Fatalf("recovery accepted an advance: %+v %v", s.Questions, m.stages)
	}
}

func TestMergeQueueRejectsUnverifiedReleaseAdvance(t *testing.T) {
	m := newMergeRig(t, true, book.ProfileFeature)
	m.runners["T01"].onWorkerDone = func() { m.advance("src/external") }
	m.run("T01")
	s := m.state()
	if !strings.HasPrefix(s.Questions["Q1"].Text, "RELEASE_BASE") || len(m.stages) != 0 || len(s.Proofs) != 0 || s.Tasks["T01"].ReviewedSHA != "" ||
		m.git(m.remote.bareRemote, "rev-parse", "refs/heads/main") != m.base {
		t.Fatalf("release accepted unverified base: %+v %v", s.Questions, m.stages)
	}
}

func (m *mergeRig) approve(id string) string {
	m.t.Helper()
	s := m.state()
	for _, q := range s.Questions {
		if q.Task == id && q.Kind == "release_confirm" && q.Status == "open" && q.SHA == s.Tasks[id].SHA {
			m.must(m.B.Change(0, "confirm", func(x *book.Tx) error { return x.Answer(q.ID, q.SHA, 0, "Confirm this exact revision", false) }))
			return q.SHA
		}
	}
	m.t.Fatalf("no confirmation pending for %s: %+v", id, s.Questions)
	return ""
}

func TestMergeQueueHardenedRecoveryConfirmationResume(t *testing.T) {
	m := newMergeRig(t, true, book.ProfileHardened)
	m.failSmoke = true
	m.run("T01")
	m.approve("T01")
	m.run("T01")
	failed := m.proof("T01")
	m.failSmoke = false
	m.runners["T02"] = &dualHarness{editFile: "src/a"}
	m.run("T02")
	approved := m.approve("T02")
	m.restart()
	m.run("T02")
	p := m.proof("T02")
	if !release.Verified(m.state(), p) || p.Main != failed.SHA || p.SHA != approved || p.Base != m.base {
		t.Fatalf("recovery lost its base or confirmation: %+v", p)
	}
	m.assertRuns("T02", 1, 1)
}

func TestMergeQueueHardenedConfirmRestartBindsOnlyFinalSHA(t *testing.T) {
	m := newMergeRig(t, true, book.ProfileHardened)
	b := m.add("T02", "src/b")
	b.criticVerdict, b.specVerdict = "DEADLOCK", "DEADLOCK"
	m.add("T03", "src/c")
	m.run("T02")
	s0 := m.approve("T02")
	var previous string
	for i, sibling := range []string{"T01", "T03"} {
		m.run(sibling)
		m.approve(sibling)
		m.run(sibling)
		m.restart()
		m.run("T02")
		s := m.state()
		b := s.Tasks["T02"]
		if b.Status != "waiting_owner" || b.ReviewedSHA != s0 || b.SHA == previous || !hasReleaseConfirm(s, b.ID, s0) ||
			(previous != "" && !hasReleaseConfirm(s, b.ID, previous)) || hasReleaseConfirm(s, b.ID, b.SHA) || len(m.stages) != (i+1)*4 {
			t.Fatalf("stale confirmation accepted: %+v, questions=%+v stages=%v", b, s.Questions, m.stages)
		}
		previous = m.approve("T02")
	}
	m2 := m.mainSHA()
	m.restart()
	m.run("T02")
	p := m.proof("T02")
	if !release.Verified(m.state(), p) || p.SHA != previous || p.ReviewedSHA != s0 || p.Arbiter == "" || p.SpecArbiter == "" || len(m.stages) != 12 {
		t.Fatalf("bad final approval: %+v stages=%v", p, m.stages)
	}
	m.assertLineage(p, m.base, m.base, m2)
	m.assertRuns("T02", 1, 3)
}

// Contend for Git's index only in the base checkout. Reads still work, but
// the ff-only operation cannot start. No production failpoint is needed.
func (m *mergeRig) lockIndex() func() {
	m.t.Helper()
	lock := filepath.Join(m.Repo, ".git", "index.lock")
	m.must(os.WriteFile(lock, nil, 0600))
	return func() { m.must(os.Remove(lock)) }
}

func (m *mergeRig) reconcile() {
	m.t.Helper()
	m.must(m.Reconcile(filepath.Join(m.Home, "spool")))
}

func (m *mergeRig) assertPending(id, main string) book.Task {
	m.t.Helper()
	s := m.state()
	task := s.Tasks[id]
	if task.Status != "merging" || task.PendingMergeMain != main || task.PendingMergeBranch != "main" || s.Requests[task.Request].Closed != 0 {
		m.t.Fatalf("lost merge intent: %+v questions=%+v", task, s.Questions)
	}
	for _, p := range s.Proofs {
		if p.Task == id {
			m.t.Fatalf("premature proof %+v", p)
		}
	}
	for _, q := range s.Questions {
		if q.Task == id {
			m.t.Fatalf("unexpected question %+v", q)
		}
	}
	return task
}

func TestMergeQueuePreMergeCrashSecondAdvance(t *testing.T) {
	m := newMergeRig(t, false, book.ProfileFeature)
	b := m.add("T02", "src/b")
	m.add("T03", "src/c")
	var unlock func()
	b.onWorkerDone = func() {
		m.run("T01")
		unlock = m.lockIndex()
	}
	m.run("T02")
	m1 := m.proof("T01").Merge
	s1 := m.assertPending("T02", m1)
	if m.mainSHA() != m1 || s1.ReviewedSHA == "" || s1.RebasedFrom != m.base || s1.RebasedReplayBase != m.base || m.state().Leases[s1.ID].Token != "" {
		t.Fatalf("wrong pre-merge state: %+v", s1)
	}
	first, ok := reconstructGreenProof(m.state(), s1, m1, m.base, "main", m.checks())
	if !ok {
		t.Fatal("S1 proof is not reconstructible")
	}
	unlock()
	m.restart()
	m.reconcile()
	if task := m.state().Tasks["T02"]; task.Status != "queued" || task.PendingMergeMain != "" || task.PendingMergeBranch != "" || task.SHA != s1.SHA {
		t.Fatalf("not requeued on S1: %+v", task)
	}
	m.run("T03")
	m2 := m.proof("T03").Merge
	b.onWorkerDone = func() { t.Fatal("resumed with a second worker") }
	m.run("T02")
	final := m.proof("T02")
	if final.SHA == s1.SHA || final.AttemptID != first.AttemptID || final.Worker != first.Worker || final.L1 != first.L1 || final.L2 != first.L2 ||
		final.L2Spec != first.L2Spec || final.ReviewedSHA != first.ReviewedSHA || final.DiffSHA256 != first.DiffSHA256 || final.RebaseL1 == first.RebaseL1 {
		t.Fatalf("lost S0 lineage: first=%+v final=%+v", first, final)
	}
	m.assertLineage(final, m.base, m.base, m2)
	m.assertRuns("T02", 1, 3)
}

func TestMergeQueueRejectsDiffDriftOnResume(t *testing.T) {
	m := newMergeRig(t, false, book.ProfileFeature)
	b := m.add("T02", "src/b")
	var unlock func()
	b.onWorkerDone = func() {
		m.run("T01")
		unlock = m.lockIndex()
	}
	m.run("T02")
	s1 := m.assertPending("T02", m.mainSHA())
	unlock()
	m.reconcile()
	m2 := m.advance("src/c")
	// Git will replay the same content, but no longer emit the exact patch
	// bytes pinned at S0. The queue must restore S1, not re-bless the diff.
	m.git(m.Repo, "config", "diff.noprefix", "true")
	m.run("T02")
	s := m.state()
	task := s.Tasks["T02"]
	if task.Status != "rework" || !strings.HasPrefix(task.Feedback, "REBASE_DRIFT") || task.SHA != s1.SHA ||
		!runtime.Clean(task.Worktree, s1.SHA) || task.ReviewedSHA != "" || len(s.Proofs) != 1 || m.mainSHA() != m2 {
		t.Fatalf("drifted patch accepted or not restored: %+v", task)
	}
	m.assertRuns(task.ID, 1, 2)
}

func TestMergeQueueSameSHABranchChangeDuringPostRebaseCheck(t *testing.T) {
	for _, mode := range []string{"switch", "detach"} {
		t.Run(mode, func(t *testing.T) {
			m := newMergeRig(t, false, book.ProfileFeature)
			b := m.add("T02", "src/b")
			b.onWorkerDone = func() { m.run("T01") }
			m.afterCheck = func(j runtime.Job) {
				if j.Task == "T02" && j.Main != m.base {
					if mode == "switch" {
						m.git(m.Repo, "switch", "-c", "other")
					} else {
						m.git(m.Repo, "switch", "--detach")
					}
				}
			}
			m.run("T02")
			s := m.state()
			if !strings.HasPrefix(s.Questions["Q1"].Text, "LOCAL_MERGE_BRANCH") || len(s.Proofs) != 1 || m.mainSHA() != m.proof("T01").SHA ||
				s.Tasks["T02"].PendingMergeBranch != "" || !runtime.Clean(m.Repo, m.mainSHA()) {
				t.Fatalf("merged on wrong checkout: %+v %+v", s.Tasks, s.Questions)
			}
		})
	}
}

func (m *mergeRig) ignoredFile(path string, nested bool) {
	m.t.Helper()
	file := filepath.Join(m.Repo, path)
	m.must(os.MkdirAll(filepath.Dir(file), 0700))
	if nested {
		m.git(filepath.Dir(file), "init", "-b", "inner")
	}
	m.must(os.WriteFile(file, []byte("local bytes\n"), 0600))
}

func (m *mergeRig) assertIgnoredBytes(path string) {
	m.t.Helper()
	got, err := os.ReadFile(filepath.Join(m.Repo, path))
	m.must(err)
	if string(got) != "local bytes\n" {
		m.t.Fatalf("ignored file overwritten: %q", got)
	}
}

func TestMergeQueueIgnoredCollisionBeforeAndAfterIntent(t *testing.T) {
	for _, kind := range []string{"file", "nested_repo"} {
		for _, phase := range []string{"before", "after"} {
			t.Run(kind+"_"+phase, func(t *testing.T) {
				m := newMergeRig(t, false, book.ProfileFeature)
				const path = "config/defaults.txt"
				m.changeTask("T01", func(task *book.Task) { task.AllowedPaths = []string{path} })
				h := m.runners["T01"]
				h.editFile = path
				h.onWorkerDone = func() {
					m.must(os.WriteFile(filepath.Join(m.Repo, ".git/info/exclude"), []byte("config/\n"), 0600))
					if phase == "before" {
						m.ignoredFile(path, kind == "nested_repo")
					}
				}
				if phase == "before" {
					m.run("T01")
				} else {
					// Stop exactly on the durable boundary, then enter phase 2 with
					// an ignored entry that was absent during the initial guard.
					l := m.claim("T01")
					s := m.state()
					a := attempt{Engine: m.Engine, ctx: t.Context(), l: l, t: s.Tasks[l.ID], request: s.Requests["R1"]}
					unlock := m.lockIndex()
					if err := a.execute(s); !errors.Is(err, errPendingMerge) {
						t.Fatalf("expected interrupted merge, got %v", err)
					}
					unlock()
					task := m.assertPending("T01", m.base)
					p, ok := reconstructGreenProof(m.state(), task, m.base, m.base, "main", m.checks())
					if !ok {
						t.Fatal("missing pre-merge receipts")
					}
					m.ignoredFile(path, kind == "nested_repo")
					m.must(a.finishLocalMerge(p))
				}
				m.reconcile()
				s := m.state()
				task := s.Tasks["T01"]
				intent := slices.ContainsFunc(s.History, func(mark book.Mark) bool { return mark.Kind == "local_merge_intent" })
				if intent != (phase == "after") || !strings.HasPrefix(s.Questions["Q1"].Text, "LOCAL_MERGE_IGNORED_COLLISION") ||
					task.Status != "waiting_owner" || task.Rework != 0 || task.PendingMergeMain != "" || task.PendingMergeBranch != "" ||
					len(s.Proofs) != 0 || s.Leases[task.ID].Token != "" || m.mainSHA() != m.base || !runtime.Clean(m.Repo, m.base) {
					t.Fatalf("bad collision outcome: intent=%v task=%+v questions=%+v", intent, task, s.Questions)
				}
				m.assertIgnoredBytes(path)
				if kind == "nested_repo" {
					if got := m.git(m.Repo, "ls-files", "--others", "--ignored", "--exclude-standard", "-z"); got != "config/\x00" {
						t.Fatalf("expected collapsed nested repository, got %q", got)
					}
					if m.git(filepath.Join(m.Repo, "config"), "branch", "--show-current") != "inner" {
						t.Fatal("lost nested repository")
					}
				}
				m.assertRuns("T01", 1, 1)
			})
		}
	}
	t.Run("unrelated", func(t *testing.T) {
		m := newMergeRig(t, false, book.ProfileFeature)
		m.must(os.WriteFile(filepath.Join(m.Repo, ".git/info/exclude"), []byte("src/ab\n"), 0600))
		m.ignoredFile("src/ab", false)
		m.run("T01")
		if p := m.proof("T01"); p.Merge != m.mainSHA() || p.Merge == m.base {
			t.Fatal("unrelated ignored file blocked integration")
		}
		m.assertIgnoredBytes("src/ab")
	})
}

// Roll back the next staged acceptance after Git has landed, leaving the
// durable merge intent and Book schema intact for reconciliation.
func (m *mergeRig) failAcceptance(_ string) {
	m.t.Helper()
	e := m.Engine
	e.onAcceptWrite = func() error {
		e.onAcceptWrite = nil
		return errors.New("interrupted acceptance")
	}
	m.t.Cleanup(func() {
		if e.onAcceptWrite != nil {
			m.t.Error("did not reach the acceptance write")
		}
	})
}

func (m *mergeRig) interruptedAcceptance() book.Task {
	m.t.Helper()
	m.changeTask("T01", func(task *book.Task) { task.Release = "unverified" })
	m.failAcceptance(filepath.Join(m.Home, "store", "book.db"))
	m.run("T01")
	task := m.assertPending("T01", m.base)
	if task.SHA != m.mainSHA() || task.SHA == m.base || m.state().Leases[task.ID].Token != "" {
		m.t.Fatalf("failed to interrupt after Git and before Book: %+v", task)
	}
	return task
}

func (m *mergeRig) assertRecovered(id string, proofCount int) {
	m.t.Helper()
	m.reconcile()
	s := m.state()
	m.reconcile()
	task := s.Tasks[id]
	r := s.Requests[task.Request]
	if task.Status != "done" || task.PendingMergeBranch != "" || task.PendingMergeMain != "" || s.Leases[id].Token != "" ||
		r.Status != "done" || r.Closed == 0 || len(s.Proofs) != proofCount || m.state().Seq != s.Seq || m.proof(id).Merge != task.SHA {
		m.t.Fatalf("non-idempotent recovery: task=%+v request=%+v proofs=%+v", task, r, s.Proofs)
	}
	m.assertRuns(id, 1, 1)
}

func TestMergeQueueReconcileLandedRebase(t *testing.T) {
	m := newMergeRig(t, false, book.ProfileFeature)
	b := m.add("T02", "src/b")
	b.onWorkerDone = func() {
		m.run("T01")
		m.failAcceptance(filepath.Join(m.Home, "store", "book.db"))
	}
	m.run("T02")
	m1 := m.proof("T01").Merge
	pending := m.assertPending("T02", m1)
	if pending.SHA != m.mainSHA() || pending.ReviewedSHA == "" {
		t.Fatalf("missing landed rebase: %+v", pending)
	}
	m.reconcile()
	m.reconcile()
	p := m.proof("T02")
	s := m.state()
	if len(s.Proofs) != 2 || s.Tasks[p.Task].Status != "done" || s.Requests[pending.Request].Closed != p.At {
		t.Fatalf("recovered rebase not committed exactly once: %+v", s.Proofs)
	}
	m.assertLineage(p, m.base, m.base, m1)
	m.assertRuns("T02", 1, 2)
}

func TestMergeQueueFailedAcceptanceFencesOtherIntegrations(t *testing.T) {
	m := newMergeRig(t, false, book.ProfileFeature)
	landed := m.interruptedAcceptance()
	m.add("T02", "src/b")
	m.run("T02")
	if s := m.state(); !strings.HasPrefix(s.Questions["Q1"].Text, "LOCAL_MERGE_PENDING") || m.mainSHA() != landed.SHA {
		t.Fatalf("pending merge failed to fence next task: %+v", s.Questions)
	}
	m.assertPending("T01", m.base)
	m.assertRecovered("T01", 1)
}

func TestMergeQueueReconcilePreservesUncertainCheckout(t *testing.T) {
	for _, mode := range []string{"ref_read_error", "dirty", "detached", "switched", "live_token"} {
		t.Run(mode, func(t *testing.T) {
			m := newMergeRig(t, false, book.ProfileFeature)
			landed := m.interruptedAcceptance()
			m.add("T02", "src/b")
			l := m.claim("T02")
			var restore func()
			switch mode {
			case "ref_read_error":
				ref := filepath.Join(m.Repo, ".git/refs/heads/main")
				hidden := filepath.Join(m.Home, "unavailable-main")
				m.must(os.Rename(ref, hidden))
				if _, err := runtime.Git(m.Repo, "rev-parse", "refs/heads/main"); err == nil {
					t.Fatal("fixture still resolves main")
				}
				restore = func() { m.must(os.Rename(hidden, ref)) }
			case "dirty":
				file := filepath.Join(m.Repo, "scratch")
				m.must(os.WriteFile(file, []byte("preserve"), 0600))
				restore = func() { m.must(os.Remove(file)) }
			case "detached":
				m.git(m.Repo, "switch", "--detach")
				restore = func() { m.git(m.Repo, "switch", "main") }
			case "switched":
				m.git(m.Repo, "switch", "-c", "other")
				restore = func() { m.git(m.Repo, "switch", "main") }
			case "live_token":
				m.active.Store("live", true)
				m.must(m.B.Change(0, "live", func(x *book.Tx) error {
					x.Put(book.Lease{ID: landed.ID, Token: "live", Project: m.Project, Until: x.At + 30000})
					return nil
				}))
				restore = func() { m.active.Delete("live") }
			}
			m.reconcile()
			m.assertPending("T01", m.base)
			s := m.state()
			a := attempt{Engine: m.Engine, ctx: t.Context(), l: l, t: s.Tasks[l.ID]}
			assertFaultCode(t, a.integrateAccepted(s, book.Proof{}, nil), "LOCAL_MERGE_PENDING")
			restore()
			m.assertRecovered("T01", 1)
		})
	}
}

func TestMergeQueueReconcileUnexpectedRefStops(t *testing.T) {
	m := newMergeRig(t, false, book.ProfileFeature)
	m.interruptedAcceptance()
	m.advance("src/external")
	m.reconcile()
	s := m.state()
	task := s.Tasks["T01"]
	if task.Status != "waiting_owner" || task.PendingMergeBranch != "" || task.PendingMergeMain != "" || s.Questions["Q1"].Kind != "red_stop" || len(s.Proofs) != 0 {
		t.Fatalf("unexpected ref treated as a clean merge: %+v %+v", task, s.Questions)
	}
}

func TestMergeQueueNativeDiamondRequestClosure(t *testing.T) {
	for _, mode := range []string{"normal", "recovered"} {
		t.Run(mode, func(t *testing.T) {
			env := newEnqueueTestEnv(t)
			t.Setenv("HOME", env.dir)
			env.storeDir = filepath.Join(env.dir, ".local/state/df-live/spec-reviews")
			m := bindMergeRig(t, env.dir, "", env.book, false)
			env.project = m.Project
			m.must(env.book.Change(env.now, "enroll_merge", func(x *book.Tx) error {
				x.Put(book.Project{ID: env.project, Name: "Catalog", Space: m.Space, Slots: 2, Rank: 1})
				return nil
			}))
			plan := validNormalPlan()
			plan.Project = env.project
			plan.Tickets = nil
			for _, step := range []struct {
				name string
				deps []string
			}{{"contract", nil}, {"a", []string{"contract"}}, {"b", []string{"contract"}}, {"join", []string{"a", "b"}}} {
				plan.Tickets = append(plan.Tickets, EnqueueTicket{IDRef: step.name, Title: step.name, DoD: "Checks pass", Stack: "go", Field: "brownfield", Priority: 2,
					AllowedPaths: []string{"src/" + step.name}, Deps: step.deps, ReviewMode: "dual"})
			}
			env.writeRepoFile("docs/spec.md", []byte("# Diamond\n"))
			env.writeRepoFile("docs/tickets.md", []byte("# Tickets\n"))
			env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))
			m.git(m.Repo, "add", "docs")
			m.git(m.Repo, "commit", "-m", "diamond plan")
			m.LastVerified = m.mainSHA()
			sr, _ := env.recordSpecReview(env.project, "docs/spec.md", "docs/plan.json", "docs/tickets.md", book.ProfileFeature, "pass", 0, "", "", 1)
			result, err := Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr.ID})
			m.must(err)
			for _, task := range m.state().Tasks {
				if task.Project != m.Project || task.Role != "worker" || task.Release != "not_required" {
					t.Fatalf("not a native worker diamond: %+v", task)
				}
				m.runners[task.ID] = &dualHarness{editFile: task.AllowedPaths[0]}
			}
			barrier := newTwoWayBarrier(10 * time.Second)
			for id, side := range map[string]string{"T02": "critic", "T03": "spec_critic"} {
				m.runners[id].onWorkerDone = func() {
					if err := barrier.arrive(t.Context(), side); err != nil {
						t.Error(err)
					}
				}
			}
			for _, want := range []int{1, 3} {
				m.must(m.Tick(t.Context()))
				s := m.state()
				if r := s.Requests[result.RequestID]; r.Status != "active" || r.Closed != 0 || len(s.Proofs) != want {
					t.Fatalf("intermediate closure or missing merge: %+v tasks=%+v questions=%+v", r, s.Tasks, s.Questions)
				}
			}
			if (m.proof("T02").ReviewedSHA == "") == (m.proof("T03").ReviewedSHA == "") {
				t.Fatal("exactly one parallel sibling must have rebased")
			}
			if mode == "recovered" {
				m.failAcceptance(filepath.Join(env.dir, "book/book.db"))
			}
			main := m.mainSHA()
			m.must(m.Tick(t.Context()))
			if mode == "recovered" {
				m.assertPending("T04", main)
			} else if r := m.state().Requests[result.RequestID]; r.Status != "done" || r.Closed == 0 {
				t.Fatalf("join did not close the request: %+v", r)
			}
			m.assertRecovered("T04", 4)
			if m.state().Requests[result.RequestID].Closed != m.proof("T04").At {
				t.Fatal("request closure not bound to Join acceptance")
			}
		})
	}
}

func TestMergeQueueLandedBeforeStage3Cutover(t *testing.T) {
	m := newMergeRig(t, false, book.ProfileFeature)
	m.Stage3CutoverAt = 0
	m.changeTask("T01", func(task *book.Task) {
		task.Stage3Required, task.SpecReviewID, task.SpecPath, task.ReviewMode = false, "", "", ""
	})
	landed := m.interruptedAcceptance()
	m.restart()
	m.Stage3CutoverAt = landed.Created
	m.reconcile()
	m.assertPending(landed.ID, m.base)
	if m.mainSHA() != landed.SHA || len(m.state().Proofs) != 0 {
		t.Fatal("crash reconciliation bypassed the Stage 3 cutover")
	}
}

func TestReleaseEnrollmentProofParity(t *testing.T) {
	for _, quick := range []bool{false, true} {
		profile := book.ProfileFeature
		if quick {
			profile = book.ProfileQuick
		}
		t.Run(profile, func(t *testing.T) {
			m := newMergeRig(t, false, profile)
			if quick {
				m.LocalMerge, m.Stage3CutoverAt, m.L1Cmd = false, 0, "true"
				m.runners["T01"].editFile = "src/readme.md"
				m.changeTask("T01", func(task *book.Task) {
					task.Stage3Required, task.SpecReviewID, task.SpecPath, task.ReviewMode = false, "", "", ""
					task.AllowedPaths, task.Release = []string{"src/readme.md"}, "unverified"
				})
			}
			m.run("T01")
			old := m.proof("T01")
			if old.L2Skipped != quick {
				t.Fatalf("wrong historical review mode: %+v", old)
			}
			m.Publish, m.LocalMerge = true, false
			if quick {
				assertFaultCode(t, m.Validate(), "RELEASE_PROOF_DRIFT")
			} else {
				m.must(m.Validate())
				m.must(m.B.Change(0, "enroll", func(x *book.Tx) error {
					project := x.Projects[m.Project]
					project.Push, project.DefaultProfile = true, book.ProfileHardened
					x.Put(project)
					return nil
				}))
			}
			m.restart()
			s := m.state()
			if s.Projects[m.Project].Push == quick || s.Proofs[old.ID] != old || !release.Green(s, old) || release.Verified(s, old) {
				t.Fatal("enrollment rewrote, invalidated or shipped a local receipt")
			}
		})
	}
}

func TestReleaseConfirmRequiresCurrentOwnerDecision(t *testing.T) {
	m := newMergeRig(t, true, book.ProfileHardened)
	m.run("T01")
	sha := m.approve("T01")
	for _, drift := range []string{"revoked", "expired", "consumed", "other-project", "wrong-owner", "wrong-id"} {
		s := m.state()
		d, q := s.Decisions["D1"], s.Questions["Q1"]
		if !hasReleaseConfirm(s, "T01", sha) {
			t.Fatal("missing original consent")
		}
		switch drift {
		case "revoked", "consumed":
			id := book.DecisionRevokedSignalID(d.ID)
			if drift == "consumed" {
				id = book.DecisionConsumedSignalID(d.ID)
			}
			s.Signals = map[string]book.Signal{id: {ID: id, Ref: "other"}}
		case "expired":
			d.ExpiresAt = s.Last
		case "other-project":
			q.Project = "other"
		case "wrong-owner":
			d.Actor = "recovery"
		case "wrong-id":
			d.ID = "D2"
		}
		s.Decisions["D1"], s.Questions["Q1"] = d, q
		if hasReleaseConfirm(s, "T01", sha) {
			t.Fatal("stale consent accepted:", drift)
		}
	}
	m.L1Cmd = ""
	m.Files = []verify.File{{Kind: "go", Path: "different_test.go"}}
	m.run("T01")
	m.assertRuns("T01", 1, 1)
	if s := m.state(); len(m.stages) != 0 || len(s.Proofs) != 0 || m.mainSHA() != m.base || s.Questions["Q2"].Kind != "red_stop" {
		t.Fatal("old confirmation bypassed a changed L1 contract")
	}
}

func TestMergeQueuePrivatePolicy(t *testing.T) {
	m := newMergeRig(t, false, book.ProfileFeature)
	for _, project := range []string{"personal-intel", "moml-course"} {
		m.Project = project
		assertFaultCode(t, m.Validate(), "PROJECT_LOCAL_MERGE")
	}
}
