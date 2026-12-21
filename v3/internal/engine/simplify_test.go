package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/runtime"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Reuse the real linked trees, scheduler, L1 commands, SQLite Book, and local
// merge queue. The three additional agent responses are the only new doubles.
type simplifyRig struct {
	*mergeRig
	finder, apply, check       runtime.Job
	onFinder, onApply, onCheck func(runtime.Job, *runtime.Result)
	emptyCommit                bool
}

func newSimplifyRig(t *testing.T) *simplifyRig {
	t.Helper()
	return newSimplifyRigForProfile(t, book.ProfileFeature)
}

func newSimplifyRigForProfile(t *testing.T, profile string) *simplifyRig {
	t.Helper()
	m := newMergeRig(t, false, profile)
	h := &simplifyRig{mergeRig: m}
	m.Adapter = h
	m.Seats = append(m.Seats, piFlashSeat, agyHeliumSeat)
	m.Limits.Quota[key(piFlashSeat)], m.Limits.Quota[key(agyHeliumSeat)] = 80, 70
	m.runners["T01"].editContent = "package app\n// redundant\n"
	m.changeTask("T01", func(task *book.Task) {
		task.Simplify, task.AllowedPaths = true, []string{"src/"}
	})
	return h
}

func (h *simplifyRig) commit(j runtime.Job, path, body string) string {
	h.t.Helper()
	h.must(os.WriteFile(filepath.Join(j.Tree, path), []byte(body), 0600))
	h.git(j.Tree, "add", path)
	h.git(j.Tree, "commit", "-m", "Simplify closing file")
	return h.git(j.Tree, "rev-parse", "HEAD")
}

func (h *simplifyRig) Call(ctx context.Context, j runtime.Job) (runtime.Result, error) {
	r := runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE"}
	if j.Role == "worker" && h.emptyCommit {
		h.git(j.Tree, "commit", "--allow-empty", "-m", "No delta")
		r.SHA = h.git(j.Tree, "rev-parse", "HEAD")
		return r, nil
	}
	if !strings.HasPrefix(j.Role, "simplify_") {
		return h.mergeRig.Call(ctx, j)
	}
	s := h.state()
	task, run := s.Tasks[j.Task], s.Runs[j.ID]
	if !pendingSimplification(task) || run.Role != j.Role || run.Status != "running" || run.AttemptID == "" || run.SHA != j.SHA ||
		j.ReadOnly == (j.Role == "simplify_apply") || j.ScopeMode != "strict" || len(j.Scope) == 0 {
		h.t.Fatalf("unbound Simplify launch: task=%+v run=%+v job=%+v", task, run, j)
	}
	switch j.Role {
	case "simplify_finder":
		if task.SimplifyApplyStarted || task.SimplifiedFromSHA != "" || j.Feedback != "" || h.finder.ID != "" {
			h.t.Fatalf("finder not isolated/one-shot: %+v", task)
		}
		h.finder = j
		r.Verdict, r.Finding = "REQUEST_CHANGES", "1. Remove redundant comment"
		if h.onFinder != nil {
			h.onFinder(j, &r)
		}
	case "simplify_apply":
		if !task.SimplifyApplyStarted || task.SimplifiedFromSHA != j.SHA || task.SimplifyFinderRunID != h.finder.ID ||
			task.SimplifyApplyRunID != j.ID || h.apply.ID != "" || j.Feedback != "1. Remove redundant comment" || !slices.Equal(j.Scope, h.finder.Scope) {
			h.t.Fatalf("apply not bound at start: task=%+v job=%+v", task, j)
		}
		h.apply = j
		if h.onApply != nil {
			h.onApply(j, &r)
		} else {
			r.SHA = h.commit(j, j.Scope[0], "package app\n")
		}
	case "simplify_check":
		if task.SHA != j.SHA || !task.SimplifyApplyStarted || task.SimplifiedFromSHA != h.finder.SHA || j.CompareBaseSHA != h.finder.SHA ||
			j.Seat.Family == h.apply.Seat.Family || j.Main != h.finder.Main || j.Feedback != "" || len(j.Checks) == 0 || h.check.ID != "" {
			h.t.Fatalf("hunk check not isolated: task=%+v job=%+v", task, j)
		}
		for _, c := range j.Checks {
			if c.SHA != j.SHA || s.Runs[c.Run].AttemptID != run.AttemptID {
				h.t.Fatalf("stale check supplied: %+v", c)
			}
		}
		h.check = j
		r.Verdict = "APPROVE"
		if h.onCheck != nil {
			h.onCheck(j, &r)
		}
	default:
		h.t.Fatalf("unexpected role %s", j.Role)
	}
	if !h.skipHeadCheck {
		_, err := j.CheckHead(r.SHA)
		return r, err
	}
	return r, nil
}

func (h *simplifyRig) assertSimplified(id string) book.Proof {
	h.t.Helper()
	p := h.proof(id)
	s := h.state()
	task := s.Tasks[id]
	diff := h.git(h.Repo, "diff", "--no-ext-diff", "--no-textconv", h.finder.SHA, h.check.SHA)
	if task.Simplification != "done" || !task.SimplificationAttempted || task.SimplifyReason != "verified" || task.Status != "done" ||
		p.SHA != h.mainSHA() || p.Merge != p.SHA || p.Hygiene != p.SHA || p.SimplifiedFrom != h.finder.SHA || p.SimplifiedFrom != s.Runs[p.Worker].SHA ||
		p.SimplifyFinder != h.finder.ID || p.SimplifyApply != h.apply.ID || p.SimplifyCheck != h.check.ID || p.SimplifyL1 != h.check.Checks[0].Run ||
		h.check.Diff != diff || p.SimplifyDiffSHA256 != sha256Hex([]byte(diff)) || !strings.Contains(task.SimplifyHunkSummary, "@@ -") ||
		!strings.Contains(task.SimplifyHunkSummary, "--- a/") || !strings.Contains(task.SimplifyHunkSummary, "+++ b/") || strings.Contains(task.SimplifyHunkSummary, "redundant") {
		h.t.Fatalf("incomplete simplified evidence: task=%+v proof=%+v", task, p)
	}
	rebuilt, ok := reconstructGreenProof(s, task, p.Main, p.Base, p.Branch, h.checks())
	rebuilt.ID, rebuilt.At, rebuilt.Merge = p.ID, p.At, p.Merge
	if !ok || rebuilt != p {
		h.t.Fatalf("reconstruction changed proof: got=%+v want=%+v", rebuilt, p)
	}
	return p
}

func (h *simplifyRig) assertSkipped(reason string) {
	h.t.Helper()
	p := h.proof("T01")
	s := h.state()
	task := s.Tasks[p.Task]
	if task.Simplification != "skipped" || !task.SimplificationAttempted || !strings.HasPrefix(task.SimplifyReason, reason) ||
		task.SimplifyApplyStarted || task.SimplifiedFromSHA != "" || task.SimplifyDiffSHA256 != "" || task.SimplifyHunkSummary != "" ||
		p.SimplifiedFrom != "" || p.SHA != s.Runs[p.Worker].SHA || p.Merge != p.SHA || h.mainSHA() != p.SHA || !runtime.Clean(task.Worktree, p.SHA) || len(s.Questions) != 0 {
		h.t.Fatalf("want clean original acceptance (%s): task=%+v proof=%+v questions=%+v", reason, task, p, s.Questions)
	}
}

func TestSimplifyEligibility(t *testing.T) {
	for _, tc := range []struct {
		task         book.Task
		skipL2, want bool
	}{
		{book.Task{}, false, false},
		{book.Task{Role: "teamlead", Simplify: true}, false, false},
		{book.Task{Simplify: true}, true, false},
		{book.Task{Simplify: true}, false, true},
		{book.Task{Simplify: true, Simplification: "pending"}, false, true},
		{book.Task{Simplify: true, Simplification: "pending", SimplificationAttempted: true}, false, false},
		{book.Task{Simplify: true, Simplification: "skipped"}, false, false},
		{book.Task{Simplify: true, Simplification: "done"}, false, false},
	} {
		if got := canSimplify(tc.task, book.Proof{L2Skipped: tc.skipL2}); got != tc.want {
			t.Errorf("canSimplify(%+v, skipped=%t) = %t", tc.task, tc.skipL2, got)
		}
	}
}

func TestSimplifyInteractiveRouting(t *testing.T) {
	for _, tc := range []struct {
		profile              string
		finder, apply, check runtime.Seat
	}{
		{book.ProfileFeature, piFlashSeat, piFlashSeat, codexAstra},
		{book.ProfileHardened, codexAstra, agyHeliumSeat, codexAstra},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			h := newSimplifyRigForProfile(t, tc.profile)
			// Use the real local launch policy with the rig's agent responses.
			h.Adapter = struct {
				runtime.Adapter
				runtime.Interactive
			}{h, runtime.Interactive{}}
			h.CallCosts = nil
			h.run("T01")
			h.assertSimplified("T01")
			if h.finder.Seat != tc.finder || h.apply.Seat != tc.apply || h.check.Seat != tc.check {
				t.Fatalf("unexpected local routing: finder=%v apply=%v check=%v", h.finder.Seat, h.apply.Seat, h.check.Seat)
			}
		})
	}
}

func TestSimplifyLocalMergeAndDependencySnapshot(t *testing.T) {
	h := newSimplifyRig(t)
	h.remote = newBareRemote(t, h.Repo, h.Branch, h.base)
	h.LocalMerge = false
	h.changeTask("T01", func(task *book.Task) { task.Simplify = false })
	path := "src/child/file name.go"
	h.add("T02", path).editContent = "package app\n// redundant\n"
	h.changeTask("T02", func(task *book.Task) {
		task.Deps, task.AllowedPaths, task.Simplify = []string{"T01"}, []string{"src/child/"}, true
	})
	h.run("T01")
	dep := h.proof("T01")
	h.LocalMerge = true
	h.run("T02")
	p := h.assertSimplified("T02")
	s := h.state()
	if h.Project != enrolledProject || s.Tasks[p.Task].Project != h.Project || s.Projects[h.Project].Push ||
		p.Push != "" || len(h.stages) != 0 || h.git(h.remote.bareRemote, "rev-parse", "refs/heads/main") != h.base {
		t.Fatalf("expected local-only Simplify merge: project=%q task=%+v stages=%v", h.Project, s.Tasks[p.Task], h.stages)
	}
	if p.ReviewedSHA != "" || p.SHA != h.check.SHA || h.finder.BaseAfterDeps != dep.SHA || h.finder.Main == dep.SHA ||
		!slices.Equal(h.finder.Scope, []string{path}) || !strings.Contains(h.finder.Diff, "src/a") || strings.Contains(h.check.Diff, "src/a") ||
		h.finder.Seat != piFlashSeat || h.apply.Seat != piFlashSeat || h.check.Seat != agyHeliumSeat {
		t.Fatalf("wrong DAG scope or routing: finder=%+v apply=%+v check=%+v", h.finder, h.apply, h.check)
	}
	h.assertRuns("T02", 1, 2)
	for _, tc := range []struct{ scope, want []string }{
		{nil, []string{"src/a", path}}, {[]string{"src/"}, []string{"src/a", path}},
		{[]string{"src/child"}, nil}, {[]string{"src/a", "src/ch/"}, []string{"src/a"}},
	} {
		got, err := closingFiles(h.Repo, h.base, p.SHA, tc.scope)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("closingFiles(%q)=%q %v, want %q", tc.scope, got, err, tc.want)
		}
	}
}

func TestSimplifySkips(t *testing.T) {
	for _, reason := range []string{"empty_closing_snapshot", "finder_unavailable:", "no_findings", "no_edits_applied", "apply_unavailable"} {
		t.Run(reason, func(t *testing.T) {
			h := newSimplifyRig(t)
			switch reason {
			case "empty_closing_snapshot":
				h.emptyCommit, h.L1Cmd = true, "test -f README.md"
			case "finder_unavailable:":
				h.onFinder = func(_ runtime.Job, r *runtime.Result) { r.Verdict = "ERROR" }
			case "no_findings":
				h.onFinder = func(_ runtime.Job, r *runtime.Result) { r.Verdict, r.Finding = "APPROVE", "" }
			case "no_edits_applied":
				h.onApply = func(_ runtime.Job, r *runtime.Result) { r.NoChanges = true }
			case "apply_unavailable":
				h.onFinder = func(runtime.Job, *runtime.Result) { h.Limits.Quota = nil }
			}
			h.run("T01")
			h.assertSkipped(reason)
			task := h.state().Tasks["T01"]
			if h.check.ID != "" || (h.apply.ID != "") != (reason == "no_edits_applied") || task.SimplifyApplyRunID != h.apply.ID ||
				(reason == "empty_closing_snapshot") != (h.finder.ID == "") || task.SimplifyFinderRunID != h.finder.ID {
				t.Fatalf("wrong skip receipts: %+v", task)
			}
		})
	}
}

func TestSimplifyForeignDriftNeverCleaned(t *testing.T) {
	for _, tc := range []string{"findings", "no_findings", "finder_error", "no_edits", "moved_head"} {
		t.Run(tc, func(t *testing.T) {
			h := newSimplifyRig(t)
			h.skipHeadCheck = true // The engine must enforce this even with a permissive adapter.
			var head string
			drift := func(j runtime.Job, r *runtime.Result) {
				head = j.SHA
				switch tc {
				case "no_findings":
					r.Verdict, r.Finding = "APPROVE", ""
				case "finder_error":
					r.Verdict = "ERROR"
				case "moved_head":
					head = h.commit(j, "src/a", "foreign commit\n")
				}
				h.must(os.WriteFile(filepath.Join(j.Tree, "foreign"), []byte("preserve"), 0600))
			}
			if tc == "no_edits" {
				h.onApply = drift
			} else {
				h.onFinder = drift
			}
			h.run("T01")
			s := h.state()
			task := s.Tasks["T01"]
			data, err := os.ReadFile(filepath.Join(task.Worktree, "foreign"))
			if err != nil || string(data) != "preserve" || h.git(task.Worktree, "rev-parse", "HEAD") != head || h.mainSHA() != h.base || len(s.Proofs) != 0 ||
				task.Simplification != "skipped" || task.SimplifyReason != "pre_apply_drift" || task.SimplifyFinderRunID != h.finder.ID || task.SimplifyApplyStarted || task.Status != "waiting_owner" ||
				!strings.HasPrefix(s.Questions["Q1"].Text, "SIMPLIFY_PRE_APPLY_DRIFT") || (tc != "no_edits" && h.apply.ID != "") {
				t.Fatalf("drift not preserved: task=%+v questions=%+v file=%q %v", task, s.Questions, data, err)
			}
		})
	}
}

func TestSimplifyRollback(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"apply_error", "apply_failed"}, {"l1", "l1_failed: L1"}, {"outside_snapshot", "out_of_scope"},
		{"fast_track", "fast_track_exceeded"}, {"rejected", "hunk_check_rejected"}, {"no_independent_seat", "hunk_check_rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSimplifyRig(t)
			switch tc.name {
			case "apply_error":
				h.onApply = func(j runtime.Job, r *runtime.Result) {
					h.git(j.Tree, "checkout", "--detach", j.SHA)
					h.must(os.WriteFile(filepath.Join(j.Tree, "partial"), []byte("unfinished"), 0600))
					r.Verdict = "ERROR"
				}
			case "l1":
				h.L1Cmd = "grep -q redundant src/a"
			case "outside_snapshot":
				h.skipHeadCheck = true
				h.onApply = func(j runtime.Job, r *runtime.Result) { r.SHA = h.commit(j, "src/b", "also inside src/\n") }
			case "fast_track":
				h.skipHeadCheck = true
				h.changeTask("T01", func(task *book.Task) {
					task.FastTrack, task.SpecPath, task.SpecReviewID, task.ReviewMode = true, "", "", "code_only"
				})
				h.onApply = func(j runtime.Job, r *runtime.Result) { r.SHA = h.commit(j, "src/a", strings.Repeat("line\n", 21)) }
			case "rejected":
				h.onCheck = func(_ runtime.Job, r *runtime.Result) { r.Verdict, r.Finding = "REQUEST_CHANGES", "Changed behavior" }
			case "no_independent_seat":
				h.onApply = func(j runtime.Job, r *runtime.Result) {
					r.SHA = h.commit(j, "src/a", "package app\n")
					h.Limits.Quota = map[string]int{key(j.Seat): 100}
				}
			}
			h.run("T01")
			h.assertSkipped("rollback: " + tc.reason)
			if h.apply.ID == "" || h.git(h.apply.Tree, "branch", "--show-current") != h.apply.Branch || (h.check.ID != "") != (tc.name == "rejected") {
				t.Fatal("wrong rollback boundary")
			}
		})
	}
}

func TestSimplifyRollbackFailureAndFenceLoss(t *testing.T) {
	for _, tc := range []string{"index_locked", "lease_lost"} {
		t.Run(tc, func(t *testing.T) {
			h := newSimplifyRig(t)
			h.onApply = func(j runtime.Job, r *runtime.Result) {
				r.SHA = h.commit(j, "src/a", "partial\n")
				r.Verdict = "ERROR"
				if tc == "index_locked" {
					lock := filepath.Join(h.git(j.Tree, "rev-parse", "--absolute-git-dir"), "index.lock")
					h.must(os.WriteFile(lock, nil, 0600))
				} else {
					h.must(h.B.Change(0, "lost", func(x *book.Tx) error {
						l := x.Leases[j.Task]
						l.Until = x.At - 1
						x.Put(l)
						return nil
					}))
				}
			}
			err := h.work(t.Context(), h.claim("T01"))
			s := h.state()
			if tc == "lease_lost" && !errors.Is(err, book.ErrDenied) || tc == "index_locked" && (err != nil || !strings.HasPrefix(s.Questions["Q1"].Text, "SIMPLIFY_ROLLBACK_FAILED")) {
				t.Fatalf("wrong failure: %v questions=%+v", err, s.Questions)
			}
			if !pendingSimplification(s.Tasks["T01"]) || h.mainSHA() != h.base || len(s.Proofs) != 0 || h.git(h.apply.Tree, "rev-parse", "HEAD") == h.apply.SHA {
				t.Fatalf("lost fence or failed rollback integrated or reset: %+v", s.Tasks)
			}
		})
	}
}

// Stop synchronously inside the adapter after the real start transaction, so
// reopening SQLite exercises the same partial receipts as a dead controller.
func (h *simplifyRig) interrupt() {
	h.t.Helper()
	defer func() {
		if v := recover(); v != "controller interrupted" {
			h.t.Fatalf("did not interrupt at requested boundary: %v", v)
		}
	}()
	h.run("T01")
}

func TestSimplifyRecoveryEmptyWorktrees(t *testing.T) {
	h := newSimplifyRig(t)
	h.add("T02", "src/b")
	h.changeTask("T01", func(task *book.Task) {
		task.Status, task.Simplification, task.SimplificationAttempted = "reviewing", "pending", true
	})
	lease := h.claim("T02")
	h.reconcile()
	s := h.state()
	if task := s.Tasks["T01"]; task.Status != "queued" || task.SimplifyReason != "crash_before_apply" || s.Leases["T02"].Token != lease.Token {
		t.Fatalf("unrelated lease interfered with recovery: tasks=%+v leases=%+v", s.Tasks, s.Leases)
	}
}

func TestSimplifyColdRecovery(t *testing.T) {
	for _, tc := range []string{"finder", "foreign", "missing_apply", "wrong_attempt", "applying", "checking", "resume_entry", "restore_failed", "restore_failed_unleased"} {
		t.Run(tc, func(t *testing.T) {
			h := newSimplifyRig(t)
			restoreFailed := strings.HasPrefix(tc, "restore_failed")
			before := tc == "finder" || tc == "foreign" || tc == "missing_apply" || tc == "wrong_attempt"
			crash := func(j runtime.Job, _ *runtime.Result) {
				if !before && j.Role == "simplify_apply" {
					h.commit(j, "src/a", "partial\n")
				}
				if tc != "finder" {
					h.must(os.WriteFile(filepath.Join(j.Tree, "scratch"), []byte("untouched"), 0600))
				}
				panic("controller interrupted")
			}
			switch {
			case before:
				h.onFinder = crash
			case tc == "checking" || tc == "resume_entry":
				h.onCheck = crash
			default:
				h.onApply = crash
			}
			h.interrupt()
			h.restart()
			h.reconcile()
			s := h.state()
			if !pendingSimplification(s.Tasks["T01"]) || s.Leases["T01"].Token == "" || s.Tasks["T01"].SimplifyApplyStarted == before {
				t.Fatalf("live writer lost its fence: %+v", s.Tasks)
			}
			if restoreFailed {
				h.add("T02", "src/b")
				h.claim("T02")
				lock := filepath.Join(h.git(h.apply.Tree, "rev-parse", "--absolute-git-dir"), "index.lock")
				h.must(os.WriteFile(lock, nil, 0600))
			}
			h.must(h.B.Change(0, "expire", func(x *book.Tx) error {
				l, task := x.Leases["T01"], x.Tasks["T01"]
				l.Until = 1
				if tc == "missing_apply" || tc == "wrong_attempt" {
					task.SimplifyApplyStarted, task.SimplifiedFromSHA = true, h.finder.SHA
					task.SimplifyFinderRunID = h.finder.ID
					if tc == "wrong_attempt" {
						x.Put(book.Run{ID: "other", Task: task.ID, Role: "simplify_apply", Start: x.At, AttemptID: "other", ManifestSHA256: x.Runs[h.finder.ID].ManifestSHA256})
					}
				}
				if tc == "resume_entry" || tc == "restore_failed_unleased" {
					l.Token, l.Until, task.Status = "", 0, "queued"
				}
				if restoreFailed {
					// A second expired lease sorts after the broken checkout.
					sibling, lease := x.Tasks["T02"], x.Leases["T02"]
					sibling.Simplify, sibling.Simplification, sibling.SimplificationAttempted = true, "pending", true
					lease.Until = 1
					x.Put(sibling)
					x.Put(lease)
				}
				x.Put(l)
				x.Put(task)
				return nil
			}))
			if restoreFailed {
				h.reconcile()
				s = h.state()
				task, lease, q := s.Tasks["T01"], s.Leases["T01"], s.Questions["Q1"]
				if !pendingSimplification(task) || task.Status != "waiting_owner" || !task.SimplifyApplyStarted || task.SimplifiedFromSHA != h.finder.SHA ||
					lease.Token != "" || lease.Until != 0 || len(s.Questions) != 1 || q.Task != task.ID || q.Status != "open" || q.Kind != "red_stop" ||
					!strings.HasPrefix(q.Text, "SIMPLIFY_ROLLBACK_FAILED · ") || h.mainSHA() != h.base || len(s.Proofs) != 0 {
					t.Fatalf("failed restore not parked: task=%+v lease=%+v questions=%+v", task, lease, s.Questions)
				}
				if sibling := s.Tasks["T02"]; sibling.Status != "queued" || sibling.SimplifyReason != "crash_before_apply" || s.Leases[sibling.ID].Token != "" {
					t.Fatalf("sibling recovery lost: %+v", sibling)
				}
				// A stale status must not cause a duplicate question or abort reconciliation.
				h.changeTask(task.ID, func(task *book.Task) { task.Status = "queued" })
				h.reconcile()
				s = h.state()
				if task := s.Tasks["T01"]; task.Status != "waiting_owner" || !pendingSimplification(task) || len(s.Questions) != 1 || s.Questions[q.ID].Status != "open" {
					t.Fatalf("existing red stop lost: task=%+v questions=%+v", task, s.Questions)
				}
				return
			}
			if tc == "resume_entry" {
				h.run("T01")
			} else {
				h.reconcile()
			}
			s = h.state()
			task := s.Tasks["T01"]
			want := "rollback: crash_recovery"
			if before {
				want = "crash_before_apply"
			}
			if task.Simplification != "skipped" || task.SimplifyReason != want || !task.SimplificationAttempted || task.SimplifyApplyStarted || task.SimplifiedFromSHA != "" ||
				task.Status != "queued" || task.SHA != h.finder.SHA || s.Leases[task.ID].Token != "" || len(s.Questions) != 0 {
				t.Fatalf("recovery lost approved state: %+v questions=%+v", task, s.Questions)
			}
			h.run("T01")
			if before && tc != "finder" {
				data, err := os.ReadFile(filepath.Join(task.Worktree, "scratch"))
				if err != nil || string(data) != "untouched" || h.mainSHA() != h.base || !strings.HasPrefix(h.state().Questions["Q1"].Text, "PREPARE_TREE") {
					t.Fatalf("foreign files not protected: %q %v, %+v", data, err, h.state().Questions)
				}
				return
			}
			h.assertSkipped(want)
			if len(h.state().Runs) != len(s.Runs) {
				t.Fatal("replayed worker, checks, or Simplify after crash")
			}
		})
	}
}

func TestSimplifyColdMergeRecovery(t *testing.T) {
	for _, tc := range []string{"plain", "rebased", "pre_merge_rebased"} {
		t.Run(tc, func(t *testing.T) {
			h := newSimplifyRig(t)
			main := h.base
			if tc != "plain" {
				h.runners["T01"].onWorkerDone = func() { main = h.advance("config/other") }
			}
			var unlock func()
			if tc == "pre_merge_rebased" {
				h.onCheck = func(runtime.Job, *runtime.Result) { unlock = h.lockIndex() }
			} else {
				h.failAcceptance(filepath.Join(h.Home, "store", "book.db"))
			}
			h.run("T01")
			pending := h.assertPending("T01", main)
			if pending.Simplification != "done" || pending.SimplifiedFromSHA != h.finder.SHA {
				t.Fatalf("lost Simplify before merge: %+v", pending)
			}
			if unlock != nil {
				unlock()
			}
			h.restart()
			h.reconcile()
			if tc == "pre_merge_rebased" {
				h.run("T01")
			}
			h.reconcile()
			p := h.assertSimplified("T01")
			if !release.Green(h.state(), p) || p.SHA != pending.SHA || len(h.state().Proofs) != 1 {
				t.Fatalf("wrong recovered acceptance: %+v", p)
			}
			if tc == "plain" {
				h.assertRuns("T01", 1, 2)
			} else {
				h.assertRuns("T01", 1, 3)
				if p.ReviewedSHA != h.check.SHA || p.ReviewedSHA == p.SHA || p.SimplifiedFrom == p.ReviewedSHA || h.state().Runs[p.RebaseL1].SHA != p.SHA {
					t.Fatalf("lost simplified rebase target: %+v", p)
				}
			}
		})
	}
}
