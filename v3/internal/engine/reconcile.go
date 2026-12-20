package engine

import (
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"time"
)

// Select the original immutable worker receipt deterministically even when
// more than one attempt submitted the same SHA.
func latestCompletedWorker(s book.State, t book.Task) book.Run {
	return latestCompletedWorkerForSHA(s, t, t.SHA)
}

func latestCompletedWorkerForSHA(s book.State, t book.Task, sha string) book.Run {
	var worker book.Run
	for _, r := range s.Runs {
		if r.Task != t.ID || r.SHA != sha || r.Role != "worker" || r.Status != "ok" || r.Verdict != "DONE" || r.End == 0 {
			continue
		}
		if r.End > worker.End || r.End == worker.End && r.ID > worker.ID {
			worker = r
		}
	}
	return worker
}

// A pending flag alone is never permission to discard files. Bind the writable
// run to this task's approved attempt, not an older run on the same task.
func startedSimplifyApply(s book.State, t book.Task) bool {
	if !t.SimplifyApplyStarted {
		return false
	}
	origin := s.Runs[t.SimplifyFinderRunID]
	if origin.ID == "" {
		origin = latestCompletedWorkerForSHA(s, t, t.SimplifiedFromSHA)
	} else if origin.Role != "simplify_finder" {
		return false
	}
	if origin.Task != t.ID || origin.SHA != t.SimplifiedFromSHA {
		return false
	}
	for _, r := range s.Runs {
		if r.Task == t.ID && r.Role == "simplify_apply" && r.AttemptID == origin.AttemptID &&
			r.ManifestSHA256 == origin.ManifestSHA256 && r.Start >= origin.End &&
			(t.SimplifyApplyRunID == "" || t.SimplifyApplyRunID == r.ID) {
			return true
		}
	}
	return false
}

// Both recovery paths release their lease in this same Book transaction. No
// scheduler can acquire the checkout between the check, reset and requeue.
func (e *Engine) recoverSimplification(x *book.Tx, t book.Task) error {
	if !pendingSimplification(t) || t.Project != e.Project {
		return book.ErrDenied
	}
	for _, l := range x.Leases {
		if l.Token != "" && (l.ID == t.ID || l.Project == t.Project && l.Branch == t.Branch ||
			t.Worktree != "" && x.Tasks[l.ID].Worktree == t.Worktree) {
			return book.ErrDenied
		}
	}
	reason := "crash_before_apply"
	if startedSimplifyApply(x.State, t) {
		if err := e.restoreApproved(t, t.SimplifiedFromSHA); err != nil {
			return err
		}
		t.SHA = t.SimplifiedFromSHA
		reason = "rollback: crash_recovery"
	}
	skipSimplification(&t, reason)
	t.Status, t.ResumeCheckSHA = "queued", ""
	x.Put(t)
	return nil
}

// A failed restore must leave this task pending without rolling back the
// lease release or the recovery of other tasks in the same transaction.
func (e *Engine) reconcileSimplification(x *book.Tx, t book.Task) error {
	err := e.recoverSimplification(x, t)
	if !errors.Is(err, errSimplifyRollback) {
		return err
	}
	for _, q := range x.Questions {
		if q.Task == t.ID && q.Status == "open" {
			t.Status = "waiting_owner"
			x.Put(t)
			return nil
		}
	}
	return x.Ask(t, "red_stop", fault.Text(err, "SIMPLIFY_ROLLBACK_FAILED · Failed to restore the approved candidate during recovery. Inspect the worktree before resuming."), false)
}

// The intent outlives its lease. Neither a failed ref read nor a ref that
// landed without the expected checkout proves that it is safe to proceed.
func (e *Engine) reconcileLocalMerge(x *book.Tx, t book.Task) error {
	l := x.Leases[t.ID]
	if _, active := e.active.Load(l.Token); l.Token != "" && active {
		return nil
	}
	ref, err := runtime.Git(e.Repo, "rev-parse", "refs/heads/"+t.PendingMergeBranch)
	if err != nil {
		return nil
	}
	if ref == t.SHA {
		if checkCheckout(e.Repo, t.PendingMergeBranch, t.SHA) != nil {
			return nil
		}
		landed := false
		for _, p := range x.Proofs {
			if p.Task == t.ID && p.SHA == t.SHA && p.Merge == t.SHA {
				landed = true
				break
			}
		}
		if !landed {
			p, ok := reconstructGreenProof(x.State, t, t.PendingMergeMain, e.LastVerified, t.PendingMergeBranch, e.checks())
			if !ok {
				return nil
			}
			p.Merge = t.SHA
			if err := recordAcceptance(x, p); err != nil {
				return err
			}
		}
		completeTask(x, t, shouldCloseLocalRequest(x, t, e.Publish))
	} else {
		main := t.PendingMergeMain
		t.PendingMergeMain, t.PendingMergeBranch = "", ""
		if ref == main {
			t.Status = "queued"
			x.Put(t)
		} else if err := x.Ask(t, "red_stop", "LOCAL_MERGE_REF · Base moved to an unexpected commit. Inspect the interrupted integration.", false); err != nil {
			return err
		}
	}
	if l.Token != "" {
		l.Token, l.Until = "", 0
		x.Put(l)
	}
	return nil
}

// A live tab retains its writer fence even after the controller disappears.
// An interrupted pipeline never infers release authority from a tab's exit code.
func (e *Engine) Reconcile(spool string) error {
	return e.B.Change(0, "reconcile", func(x *book.Tx) error {
		for _, id := range slices.Sorted(maps.Keys(x.Tasks)) {
			t := x.Tasks[id]
			if t.Project == e.Project && pendingSimplification(t) && x.Leases[id].Token == "" &&
				slices.Contains([]string{"running", "reviewing", "checking", "queued"}, t.Status) && !runtime.Live(spool, t.SimplifyApplyRunID) {
				if err := e.reconcileSimplification(x, t); err != nil {
					return err
				}
			}
			if t.Project == e.Project && t.Status == "merging" && t.PendingMergeBranch != "" {
				if err := e.reconcileLocalMerge(x, t); err != nil {
					return err
				}
			}
		}
		for _, id := range slices.Sorted(maps.Keys(x.Leases)) {
			l := x.Leases[id]
			_, active := e.active.Load(l.Token)
			if active || l.Token == "" || l.Project != e.Project {
				continue
			}
			t := x.Tasks[id]
			if t.Status == "merging" && t.PendingMergeBranch != "" {
				continue
			}
			runIDs := slices.Clone(l.Runs)
			if l.Run != "" && !slices.Contains(runIDs, l.Run) {
				runIDs = append(runIDs, l.Run)
			}
			type openRun struct {
				run book.Run
				out runtime.Result
				err error
			}
			var open []openRun
			anyLive := false
			anyMissingReceipt := false
			for _, rid := range runIDs {
				r := x.Runs[rid]
				if r.ID == "" || r.End != 0 {
					continue
				}
				out, err := runtime.Receipt(filepath.Join(spool, r.ID))
				if (err != nil || pendingSimplification(t)) && runtime.Live(spool, r.ID) {
					anyLive = true
				}
				if err != nil {
					anyMissingReceipt = true
				}
				open = append(open, openRun{run: r, out: out, err: err})
			}
			if anyLive {
				l.Until = x.At + 30000
				x.Put(l)
				continue
			}
			if (pendingSimplification(t) || len(open) == 0 || anyMissingReceipt) && l.Until > time.Now().UnixMilli() {
				continue
			}
			checksOnly := t.Status == "checking" && len(open) > 0 && t.SHA != ""
			for _, item := range open {
				r := item.run
				checksOnly = checksOnly && r.Role == "check" && r.Task == t.ID
				r.End = x.At
				r.Status = "stopped"
				r.Exit = 1
				if item.err == nil && item.out.ID == r.ID && runtime.Clean(t.Worktree, item.out.SHA) {
					r.SHA = item.out.SHA
					r.Error = "receipt retained"
					if r.Role == "worker" {
						t.SHA = item.out.SHA
						x.Put(t)
					}
				}
				x.Put(r)
			}
			l.Token, l.Until = "", 0
			x.Put(l)
			if pendingSimplification(t) {
				if err := e.reconcileSimplification(x, t); err != nil {
					return err
				}
				continue
			}
			if checksOnly && latestCompletedWorker(x.State, t).ID != "" && runtime.Clean(t.Worktree, t.SHA) {
				t.ResumeCheckSHA = t.SHA
				t.Status = "queued"
				x.Put(t)
				continue
			}
			if err := x.Ask(t, "red_stop", "Сеанс прерван. Сверить квитанцию перед продолжением?", false); err != nil {
				return err
			}
		}
		return nil
	})
}
