package engine

import (
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/strict"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"syscall"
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
			p, ok := reconstructGreenProofAt(x.State, t, t.PendingMergeMain, e.LastVerified, t.PendingMergeBranch, e.checks(), e.Stage3CutoverAt)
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

type takeover struct {
	lease book.Lease
	spool string
	since time.Time
	last  time.Time
}

type runObservation struct {
	run     book.Run
	result  runtime.Result
	receipt bool
}

// Live treats a missing or undecodable ticket as not running. Do not turn
// unreadable metadata, a detached terminal binding or an ambiguous batch PID
// into proof of absence. A receipt is evidence, never a liveness override.
func observeRun(spool string, r book.Run) (runObservation, bool) {
	o := runObservation{run: r}
	if !filepath.IsLocal(r.ID) || filepath.Base(r.ID) != r.ID || r.ID == "." {
		return o, false
	}
	path := filepath.Join(spool, r.ID)
	present := map[string]bool{}
	for _, suffix := range []string{"", ".terminal", ".pending", ".pid", ".claimed", ".result"} {
		st, err := os.Lstat(path + suffix)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !st.Mode().IsRegular() {
			return o, false
		}
		present[suffix] = true
	}
	var ticket struct {
		Job                                        runtime.Job
		Runner, Space, Nonce, Tools, Socket, Image string
		Scope                                      []string
		ExternalIsolation                          bool
		Idle, Wall                                 time.Duration
		Terminal                                   *struct {
			Machine, Dir, Tab, Root, Mode string
			Argv                          []string
			Created                       int64
			ConfinedGit                   bool
		}
	}
	if present[""] {
		raw, err := os.ReadFile(path)
		if err != nil || strict.Decode(raw, &ticket) != nil || ticket.Nonce == "" || ticket.Job.ID != r.ID ||
			ticket.Job.Task != "" && ticket.Job.Task != r.Task || ticket.Job.Role != "" && ticket.Job.Role != r.Role ||
			r.Role != "check" && ticket.Job.Seat.Provider != "" && key(ticket.Job.Seat) != r.Provider+"/"+r.Model {
			return o, false
		}
	} else if len(present) != 0 {
		return o, false
	}
	if ticket.Terminal == nil && (r.Tab != "" || present[".terminal"] || present[".pending"]) {
		return o, false
	}
	// Receipt may return a decoded result alongside a nonce/binding error.
	// Never carry such counters into the closing Book transaction.
	if out, err := runtime.Receipt(path); err == nil && out.ID == r.ID {
		o.receipt = true
		if r.End == 0 {
			o.result = out
		}
	}
	if runtime.Live(spool, r.ID) {
		return o, false
	}
	if ticket.Terminal == nil && present[".pid"] {
		data, err := os.ReadFile(path + ".pid")
		pid, parseErr := strconv.Atoi(string(data))
		if err != nil || parseErr != nil || pid <= 1 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return o, false
		}
	}
	// A failed container lookup alone cannot distinguish a dead sandbox
	// from an unavailable container runtime.
	return o, ticket.Image == "" || o.receipt || present[".pid"]
}

func observeLease(spool string, s book.State, t book.Task, l book.Lease) (runs []runObservation, absent, missing bool) {
	ids := slices.Clone(l.Runs)
	if l.Run != "" && !slices.Contains(ids, l.Run) {
		ids = append(ids, l.Run)
	}
	if pendingSimplification(t) && t.SimplifyApplyRunID != "" && !slices.Contains(ids, t.SimplifyApplyRunID) {
		ids = append(ids, t.SimplifyApplyRunID)
	}
	if pendingSimplification(t) {
		// A new grant has an empty run set. Never reset a previous apply
		// solely because the task was requeued before its tab was closed.
		for id, r := range s.Runs {
			if r.Task == t.ID && r.End == 0 && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	absent = true
	for _, id := range ids {
		r := s.Runs[id]
		if id == "" || r.ID != id || r.Task != t.ID {
			absent = false
			continue
		}
		o, gone := observeRun(spool, r)
		absent = absent && gone
		missing = missing || !o.receipt && (l.Token != "" || r.End == 0)
		runs = append(runs, o)
	}
	return runs, absent, missing
}

func (e *Engine) gatewaySpool() string {
	switch g := e.Adapter.(type) {
	case runtime.Gateway:
		return g.Dir
	case *runtime.Gateway:
		return g.Dir
	}
	return ""
}

// Only the exclusive spool owner may reconcile. Probe outside Change: Herdr
// can take seconds, during which unrelated attempts must be able to renew.
func (e *Engine) Reconcile(spool string) error {
	e.sweep.Lock()
	defer e.sweep.Unlock()
	wait, err := e.reconcilePass(spool)
	if err != nil || wait <= 0 {
		return err
	}
	// Standalone synchronous adapters have no controller pulse to come back
	// for already-due orphans. Drain once, outside the Book, then re-probe.
	time.Sleep(wait)
	_, err = e.reconcilePass(spool)
	return err
}

func (e *Engine) reconcilePass(spool string) (time.Duration, error) {
	s, err := e.B.View(0)
	if err != nil {
		return 0, err
	}
	_, supervised := e.Adapter.(interface{ TerminalName(runtime.Job) string })
	if supervised {
		if expected := e.gatewaySpool(); expected != "" && expected != spool {
			return 0, book.ErrDenied
		}
		if dir, err := filepath.EvalSymlinks(spool); err != nil || dir != spool || !filepath.IsAbs(dir) {
			return 0, book.ErrDenied
		}
	}
	var wait time.Duration
	observed := make(map[string]takeover)
	ready := make(map[string][]runObservation)
	last := s.LastReleaseStep(e.Project)
	for id, t := range s.Tasks {
		l := s.Leases[id]
		merge := t.Status == "merging" && t.PendingMergeBranch != ""
		releasing := t.Status == "releasing" || last.Task == id && outstandingRelease(s, last)
		simplify := pendingSimplification(t) && slices.Contains([]string{"running", "reviewing", "checking", "queued"}, t.Status)
		if t.Project != e.Project || l.Token == "" && !merge && !simplify && !releasing {
			continue
		}
		if _, active := e.active.Load(l.Token); active || l.Token != "" && (l.ID != id || l.Project != e.Project) {
			continue
		}
		if dir, err := e.B.PinnedDir(); err != nil {
			continue
		} else if _, err := e.writerPin(dir, id, false); err != nil {
			continue // Includes a paused controller using another Book handle.
		}
		scheduler.FenceGrant(l)
		now := e.now()
		if now == now.Round(0) {
			continue // discard the old grace window if the clock was lost
		}
		o := e.orphaned[id]
		if o.spool != spool || o.lease.Token != l.Token || !sameBinding(o.lease, l) ||
			o.since.IsZero() || now.Before(o.last) {
			o = takeover{lease: l, spool: spool, since: now}
		}
		o.last = now
		observed[id] = o
		runs, absent, missing := observeLease(spool, s, t, l)
		if !absent {
			continue
		}
		// A confirmation-only release has no agent launch. A missing
		// receipt for a bound run still requires the full takeover grace.
		if missing || l.Token != "" && !merge && !releasing && (len(runs) == 0 || simplify) {
			remaining := scheduler.LeaseDuration - now.Sub(o.since)
			if remaining > 0 {
				if !supervised && l.Until <= now.UnixMilli() && !slices.ContainsFunc(runs, func(r runObservation) bool { return r.run.Tab != "" }) {
					wait = max(wait, remaining)
				}
				continue
			}
		}
		// Releasing starts only after the last run has closed. Observe Git
		// and the installation outside the generic expiry transaction.
		if releasing && !slices.ContainsFunc(runs, func(o runObservation) bool { return o.run.End == 0 }) {
			if err := e.reconcileRelease(s, t, l); err != nil {
				return 0, err
			}
			continue
		}
		ready[id] = runs
	}
	e.orphaned = observed
	if len(ready) == 0 {
		return wait, nil
	}
	return wait, e.B.Change(0, "reconcile", func(x *book.Tx) error {
		for _, id := range slices.Sorted(maps.Keys(ready)) {
			l, t := x.Leases[id], x.Tasks[id]
			_, active := e.active.Load(l.Token)
			if active || l.Token != s.Leases[id].Token || !sameBinding(l, s.Leases[id]) || !reflect.DeepEqual(t, s.Tasks[id]) ||
				slices.ContainsFunc(ready[id], func(o runObservation) bool { return x.Runs[o.run.ID] != o.run }) {
				continue // the observation no longer describes this writer
			}
			dir, dirErr := e.B.PinnedDir()
			if dirErr != nil {
				continue
			}
			if _, err := e.writerPin(dir, id, false); err != nil {
				continue
			}
			if err := e.expire(x, t, l, ready[id]); err != nil {
				return err
			}
		}
		return nil
	})
}

func (e *Engine) expire(x *book.Tx, t book.Task, l book.Lease, runs []runObservation) error {
	checksOnly, open := t.Status == "checking" && t.SHA != "", false
	costStop := false
	for _, o := range runs {
		r := x.Runs[o.run.ID]
		if r.ID != l.Run && !slices.Contains(l.Runs, r.ID) {
			continue // extra Simplify probes are not authority over another run
		}
		if r.End != 0 {
			// A crash can separate the receipt transaction from the owner stop.
			costStop = costStop || r.Status == "fail" && r.Error == errCostCap.Error()
			continue
		}
		open = true
		checksOnly = checksOnly && r.Role == "check" && r.SHA == t.SHA
		if e.account(&r, o.result) == errCostCap || !e.withinCap(x, t, 0) {
			costStop, r.Error = true, errCostCap.Error()
		} else if o.receipt && runtime.Clean(t.Worktree, o.result.SHA) {
			r.SHA, r.Error = o.result.SHA, "receipt retained"
			if r.Role == "worker" {
				t.SHA = r.SHA
				x.Put(t)
			}
		}
		r.End, r.Status, r.Exit = x.At, "stopped", 1
		x.Put(r)
	}
	if !costStop && t.Status == "merging" && t.PendingMergeBranch != "" {
		return e.reconcileLocalMerge(x, t)
	}
	if l.Token != "" {
		l.Token, l.Until = "", 0
		x.Put(l)
	}
	if costStop {
		return x.Ask(t, "red_stop", errCostCap.Error(), false)
	}
	if pendingSimplification(t) {
		return e.reconcileSimplification(x, t)
	}
	if checksOnly && open && latestCompletedWorker(x.State, t).ID != "" && runtime.Clean(t.Worktree, t.SHA) {
		t.ResumeCheckSHA, t.Status = t.SHA, "queued"
		x.Put(t)
		return nil
	}
	return x.Ask(t, "red_stop", "Сеанс прерван. Сверить квитанцию перед продолжением?", false)
}
