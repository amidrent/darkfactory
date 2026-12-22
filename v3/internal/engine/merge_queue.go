package engine

import (
	"cmp"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/verify"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

var (
	errPendingMerge     = errors.New("local merge awaits reconciliation")
	errPendingRelease   = errors.New("release awaits reconciliation")
	errIgnoredCollision = fault.New("LOCAL_MERGE_IGNORED_COLLISION", "Move conflicting ignored files out of the base checkout before integrating")
)

func (e *Engine) verifiedBase(s book.State) string {
	base := e.LastVerified
	var latest int64
	for _, p := range s.Proofs {
		if s.Tasks[p.Task].Project == e.Project && p.At > latest && release.Verified(s, p) {
			latest, base = p.At, p.SHA
		}
	}
	return base
}

func (a *attempt) rebaseEligible(scope []string) bool {
	return len(a.t.AllowedPaths) > 0 && len(scope) > 0
}

// Only integrations own the repository lock. In particular a publishing DAG's
// intermediate workers supply dependency commits, never release authority.
func (a *attempt) integrateAccepted(s book.State, p book.Proof, effectiveScope []string) error {
	publish := a.Publish && (a.t.Role == "release" || a.t.Role == "recovery")
	local := !a.Publish && a.LocalMerge && a.t.Role != "teamlead"
	if !publish && !local {
		return a.change("accepted", true, func(x *book.Tx) error {
			closeRequest := !a.Publish && (a.t.Role == "release" || a.t.Release == "unverified")
			if closeRequest || (a.t.Role == "worker" && book.ResolveReviewPolicy(a.t).Row == book.ReviewRowIntermediateDual) {
				if err := recordAcceptance(x, p); err != nil {
					return err
				}
			}
			completeTask(x, a.t, closeRequest)
			return nil
		})
	}

	a.integration.Lock()
	defer a.integration.Unlock()
	if err := a.fence(); err != nil {
		return err
	}
	s, err := a.B.View(0)
	if err != nil {
		return err
	}
	if !releaseLaneOpen(s, a.t) {
		return release.ErrUncertain
	}
	for _, other := range s.Tasks {
		if other.Project == a.Project && other.ID != a.t.ID && other.Status == "merging" && other.PendingMergeBranch != "" {
			return fault.New("LOCAL_MERGE_PENDING", "Reconcile the pending local merge before integrating another task")
		}
	}
	curMain, err := runtime.Git(a.Repo, "rev-parse", "refs/heads/"+a.baseBranch())
	if err != nil {
		return err
	}
	branch, err := runtime.Git(a.Repo, "branch", "--show-current")
	if err != nil || branch != a.baseBranch() || !runtime.Clean(a.Repo, curMain) {
		return fault.New("LOCAL_MERGE_DIRTY", "Check out the clean configured base branch before integration")
	}
	if publish {
		a.base = a.verifiedBase(s)
		p.Base = a.base
		if a.t.Role == "release" && curMain != a.base {
			return fault.New("RELEASE_BASE", "Base branch differs from the last verified release. Reconcile before publishing")
		}
		if a.t.Role == "recovery" && curMain != a.main {
			return fault.New("RECOVERY_BASE", "Base moved after rollback. Inspect the failed release SHA")
		}
	}
	if !CanExecuteCodeTask(s, s.Tasks[a.t.ID], a.Stage3CutoverAt) || !release.Green(s, p) || p.Main != a.main || p.SHA != a.t.SHA {
		return fault.New("PROOF_INVALID", "Candidate or review receipts changed before integration")
	}
	if curMain != a.main {
		ok, err := a.rebase(s, &p, curMain, effectiveScope)
		if err != nil || !ok {
			return err
		}
		s, err = a.B.View(0)
		if err != nil {
			return err
		}
		if !release.Green(s, p) {
			return fault.New("PROOF_INVALID", "Rebased candidate lacks matching original review and post-rebase checks")
		}
	}
	if local {
		return a.mergeLocal(p)
	}
	return a.publishAccepted(s, p)
}

// Only a fully recorded release opens the lane again. A restored root
// reserves it exclusively for its proof-bound child, even across restarts
// and a change to local-only enrollment.
func releaseLaneOpen(s book.State, t book.Task) bool {
	for _, other := range s.Tasks {
		if other.Project == t.Project && other.Status == "releasing" {
			return false
		}
	}
	last := s.LastReleaseStep(t.Project)
	if last.ID == "" {
		return true
	}
	if last.Stage == book.ReleaseProbe && last.Outcome == book.ReleaseOK {
		_, ok := release.PendingRecovery(s, t)
		return ok && t.Parent == last.Task
	}
	if last.Stage != book.ReleaseSmoke || last.Outcome != book.ReleaseOK {
		return false
	}
	for _, p := range s.Proofs {
		if p.Task == last.Task && p.AttemptID == last.AttemptID && p.SHA == last.SHA {
			// Disabling publication also disables Verified. For a local-only
			// integration check completion, not current push authority.
			observed, err := s.ReleaseProof(last.ReleaseBinding)
			observed.ID, observed.At = p.ID, p.At
			return err == nil && observed == p && release.Green(s, p)
		}
	}
	return false
}

func (a *attempt) publishAccepted(s book.State, p book.Proof) error {
	// A check/review updates Status independently of the worker snapshot.
	// Do not overwrite any other changes to the task while crossing the fence.
	t := s.Tasks[a.t.ID]
	want := a.t
	want.Status = t.Status
	rebuilt, ok := reconstructGreenProofAt(s, t, a.main, a.base, a.baseBranch(), a.checks(), a.Stage3CutoverAt)
	if !ok || rebuilt != p || p.L2Skipped || p.AttemptID == "" || !reflect.DeepEqual(want, t) || !a.releaseDiff(s, p) {
		return fault.New("RELEASE_GATE", "Check the complete reviewed candidate, transformations, scope and trusted checks")
	}
	spec, ok := book.LookupProfile(cmp.Or(t.Profile, s.Projects[t.Project].DefaultProfile))
	if !ok {
		return errPublication
	}
	if spec.RequireOwnerConfirmBeforeRelease && !hasReleaseConfirm(s, t.ID, p.SHA) {
		return a.stop("release_confirm", fmt.Sprintf("HARDENED_RELEASE · L1+L2 и аудит безопасности пройдены для %s. Подтвердить push и deploy?", p.SHA[:7]))
	}
	tr := a.Transport
	if pipeline, native := tr.(release.Pipeline); native {
		if !a.boundPipeline(pipeline) || len(t.AllowedPaths) == 0 {
			return errPublication
		}
		// Never mutate the shared enrollment, or accept a supplied L1 bypass.
		pipeline.Journal, pipeline.RollbackL1 = a.B, a.rollbackL1
		tr = pipeline
	} else if _, embedded := tr.(interface{ publicationPolicy(Policy) Policy }); !embedded {
		return errPublication
	}
	if err := a.change("releasing", false, func(x *book.Tx) error {
		if !reflect.DeepEqual(x.Tasks[t.ID], t) || !releaseLaneOpen(x.State, t) || !a.releaseAuthority(x.State, p, x.At) {
			return book.ErrDenied
		}
		a.t.Status = "releasing"
		x.Put(a.t)
		return nil
	}); err != nil {
		return err
	}
	got, err := release.Execute(a.ctx, s, a.Repo, p, tr, func() error { return a.releaseFence(p) })
	if err == nil {
		err = a.change("release", true, func(x *book.Tx) error {
			if !reflect.DeepEqual(x.Tasks[p.Task], a.t) || !a.releaseAuthority(x.State, p, x.At) {
				return book.ErrDenied
			}
			return release.Record(x, got)
		})
	}
	if err != nil {
		// The last result or even the final P… may already have committed.
		// Never replace an outstanding action with a generic worker retry.
		live, readErr := a.B.View(0)
		last := live.LastReleaseStep(a.Project)
		if readErr != nil || last.Task == p.Task && last.AttemptID == p.AttemptID && last.Outcome != book.ReleaseUncertain {
			return errors.Join(errPendingRelease, err)
		}
	}
	return err
}

// Recompute both sides of each mechanical transformation; Green checks
// receipt identity and ordering, not the contents of the Git objects.
func (a *attempt) releaseDiff(s book.State, p book.Proof) bool {
	tree := a.t.Worktree
	scope, err := runtime.IntersectScope(a.t.AllowedPaths, a.Scope)
	base := cmp.Or(a.t.BaseAfterDeps, p.Main)
	if err != nil || p.Main != a.t.PinnedMain || !release.SHA.MatchString(base) || checkCheckout(tree, a.t.Branch, p.SHA) != nil ||
		!runtime.WithinScope(tree, base, p.SHA, scope) || runtime.Inspect(tree, p.Base, p.SHA) != nil ||
		a.t.FastTrack && runtime.CheckFastTrack(tree, base, p.SHA, a.t.UrgentIncident) != nil {
		return false
	}
	if a.t.Role == "recovery" {
		failed, ok := release.RecoveryProof(s, a.t)
		if !ok || failed.RollbackCommit != "" && !exactInverse(tree, p.Base, failed.SHA, p.Main) {
			return false
		}
	}
	if p.ReviewedSHA != "" {
		if !a.disjointAdvance(s, p.RebasedFrom, p.RebasedReplayBase, p.Main, scope) {
			return false
		}
		for _, span := range [][2]string{{p.RebasedReplayBase, p.ReviewedSHA}, {p.Main, p.SHA}} {
			digest, err := runtime.DiffDigest(tree, span[0], span[1])
			if err != nil || digest != p.DiffSHA256 {
				return false
			}
		}
	}
	if p.SimplifiedFrom != "" {
		target := cmp.Or(p.ReviewedSHA, p.SHA)
		files, err := closingFiles(tree, cmp.Or(p.RebasedReplayBase, base), p.SimplifiedFrom, scope)
		if err != nil || len(files) == 0 || !runtime.WithinScope(tree, p.SimplifiedFrom, target, files) {
			return false
		}
		diff, err := runtime.Git(tree, "diff", "--no-ext-diff", "--no-textconv", p.SimplifiedFrom, target)
		if err != nil || sha256Hex([]byte(diff)) != p.SimplifyDiffSHA256 {
			return false
		}
	}
	return true
}

// A task's initial SHA is not evidence it landed. Attribute declarations only
// to actual Merge receipts within the exact interval being replayed over.
func (a *attempt) disjointAdvance(s book.State, pinned, replayBase, curMain string, scope []string) bool {
	tree := a.t.Worktree
	if !a.rebaseEligible(scope) || !runtime.DisjointBaseAdvance("", tree, replayBase, curMain, scope) {
		return false
	}
	if replayBase != pinned {
		if _, err := runtime.Git(tree, "merge-base", "--is-ancestor", pinned, curMain); err != nil {
			return false
		}
	}
	commits, err := runtime.Git(tree, "rev-list", replayBase+".."+curMain)
	if err != nil {
		return false
	}
	landed := make(map[string]bool)
	for id := range strings.FieldsSeq(commits) {
		landed[id] = true
	}
	for _, pr := range s.Proofs {
		if pr.Merge == "" || !landed[pr.Merge] || pr.Task == a.t.ID {
			continue
		}
		sibling := s.Tasks[pr.Task]
		if sibling.Project == a.Project && !runtime.ScopesDisjoint(sibling.AllowedPaths, a.t.AllowedPaths) {
			return false
		}
	}
	return true
}

// A successful retry transaction returns nil but ends this lease. Only true
// authorizes continuing integration on the newly checked candidate.
func (a *attempt) rebase(s book.State, p *book.Proof, curMain string, scope []string) (bool, error) {
	tree := a.t.Worktree
	stepBase := cmp.Or(a.t.BaseAfterDeps, a.main)
	if !a.disjointAdvance(s, a.main, stepBase, curMain, scope) {
		return false, a.retry("BASE_MOVED · Base branch advanced on overlapping or unscoped paths")
	}
	prevHead := p.SHA
	// Rebase the simplified target, never its original L2 input. Preserve
	// the entire Simplify chain on p across this and subsequent rebases.
	reviewed := cmp.Or(p.ReviewedSHA, prevHead)
	if p.SimplifiedFrom != "" && s.Runs[p.SimplifyApply].SHA != reviewed {
		return false, fault.New("PROOF_INVALID", "Rebase must preserve the verified simplification target")
	}
	from := cmp.Or(p.RebasedFrom, a.main)
	replayBase := cmp.Or(p.RebasedReplayBase, stepBase)
	digest := p.DiffSHA256
	if digest == "" {
		var err error
		digest, err = runtime.DiffDigest(tree, stepBase, prevHead)
		if err != nil {
			return false, err
		}
	}
	if err := a.fence(); err != nil {
		return false, err
	}
	branch, err := runtime.Git(tree, "branch", "--show-current")
	if err != nil || branch == "" || branch != a.t.Branch || p.AttemptID == "" || !runtime.Clean(tree, prevHead) {
		return false, fault.New("PROOF_INVALID", "Rebase requires the clean reviewed branch and a durable attempt ID")
	}
	a.attemptID = p.AttemptID
	// Reflogs and the task branch can both lose S0 after a rebase. Preserve
	// the original diff endpoints, never the previous intermediate head.
	ref := "refs/df-reviewed/" + a.t.ID + "/" + a.attemptID
	if _, err := runtime.Git(a.Repo, "update-ref", ref, reviewed); err != nil {
		return false, err
	}
	if replayBase != from {
		if _, err := runtime.Git(a.Repo, "update-ref", ref+"-base", replayBase); err != nil {
			return false, err
		}
	}
	if _, err := runtime.Git(tree, "rebase", "--onto", curMain, stepBase); err != nil {
		_, _ = runtime.Git(tree, "rebase", "--abort")
		return false, a.retry("REBASE_CONFLICT · Mechanical rebase onto " + curMain[:7] + " conflicted")
	}
	sha, headErr := runtime.Git(tree, "rev-parse", "HEAD")
	postDigest, digestErr := runtime.DiffDigest(tree, curMain, sha)
	_, ancestryErr := runtime.Git(tree, "merge-base", "--is-ancestor", curMain, sha)
	if headErr != nil || sha == prevHead || sha == reviewed || ancestryErr != nil || digestErr != nil || postDigest != digest ||
		!runtime.Clean(tree, sha) || runtime.Inspect(tree, curMain, sha) != nil || !runtime.WithinScope(tree, curMain, sha, scope) {
		_, _ = runtime.Git(tree, "reset", "--hard", prevHead)
		return false, a.retry("REBASE_DRIFT · Rebased diff differed from reviewed diff")
	}
	a.main, a.t.PinnedMain, a.t.BaseAfterDeps, a.t.SHA = curMain, curMain, curMain, sha
	a.t.ReviewedSHA, a.t.RebasedFrom, a.t.RebasedReplayBase, a.t.DiffSHA256 = reviewed, from, replayBase, digest
	if err := a.change("rebased", false, func(x *book.Tx) error { x.Put(a.t); return nil }); err != nil {
		return false, err
	}
	var checks []string
	for _, file := range a.checks() {
		r, _, f, err := a.call("check", &file)
		if err != nil {
			return false, err
		}
		if r.Verdict != "DONE" || !verify.Passed(f) {
			return false, a.retry("POST_REBASE_L1 " + file.Path + ": " + f.Failure)
		}
		checks = append(checks, f.ID)
	}
	p.ReviewedSHA, p.RebasedFrom, p.RebasedReplayBase, p.DiffSHA256 = reviewed, from, replayBase, digest
	p.SHA, p.Main, p.Hygiene, p.RebaseL1 = sha, curMain, sha, strings.Join(checks, ",")
	return true, nil
}

func checkCheckout(repo, branch, sha string) error {
	current, err := runtime.Git(repo, "branch", "--show-current")
	if err != nil || current != branch {
		return fault.New("LOCAL_MERGE_BRANCH", "Restore the configured branch before integrating")
	}
	ref, err := runtime.Git(repo, "rev-parse", "refs/heads/"+branch)
	if err != nil || ref != sha || !runtime.Clean(repo, sha) {
		return fault.New("LOCAL_MERGE_DIRTY", "Restore the exact clean base checkout before integrating")
	}
	return nil
}

func (a *attempt) checkIgnored(p book.Proof) error {
	ignored, err := runtime.Git(a.Repo, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	delta, err := runtime.Git(a.t.Worktree, "diff", "--name-only", "-z", p.Main, p.SHA)
	if err != nil {
		return err
	}
	paths := strings.Split(strings.TrimSuffix(delta, "\x00"), "\x00")
	for ig := range strings.SplitSeq(ignored, "\x00") {
		// Git collapses some ignored directories (including nested repos).
		ig = strings.TrimSuffix(ig, "/")
		if ig == "" {
			continue
		}
		for _, path := range paths {
			if ig == path || strings.HasPrefix(path, ig+"/") || strings.HasPrefix(ig, path+"/") {
				return errIgnoredCollision
			}
		}
	}
	return nil
}

func (a *attempt) checkLocalMerge(p book.Proof) error {
	if err := a.fence(); err != nil {
		return err
	}
	if err := runtime.Inspect(a.t.Worktree, p.Main, p.SHA); err != nil {
		return err
	}
	if err := checkCheckout(a.Repo, a.baseBranch(), p.Main); err != nil {
		return err
	}
	return a.checkIgnored(p)
}

func (a *attempt) mergeLocal(p book.Proof) error {
	if err := a.checkLocalMerge(p); err != nil {
		return err
	}
	if err := a.change("local_merge_intent", false, func(x *book.Tx) error {
		if !release.Green(x.State, p) {
			return fault.New("PROOF_INVALID", "Review receipts changed before local merge")
		}
		a.t.Status = "merging"
		a.t.PendingMergeMain, a.t.PendingMergeBranch = p.Main, a.baseBranch()
		x.Put(a.t)
		return nil
	}); err != nil {
		return err
	}
	if err := a.finishLocalMerge(p); err != nil {
		return errors.Join(errPendingMerge, err)
	}
	return nil
}

// After intent, uncertainty about Git or Book state must leave the fence in
// place. A proven collision on the unchanged ref is a stop, not a retry.
func (a *attempt) finishLocalMerge(p book.Proof) error {
	err := a.checkLocalMerge(p)
	if err == nil {
		_, err = runtime.Git(a.Repo, "merge", "--ff-only", "--no-overwrite-ignore", p.SHA)
		if err != nil && errors.Is(a.checkIgnored(p), errIgnoredCollision) {
			err = errIgnoredCollision
		}
	}
	if errors.Is(err, errIgnoredCollision) {
		ref, readErr := runtime.Git(a.Repo, "rev-parse", "refs/heads/"+a.t.PendingMergeBranch)
		if readErr == nil && ref == p.Main {
			return a.change("question", true, func(x *book.Tx) error {
				t := x.Tasks[a.t.ID]
				t.PendingMergeMain, t.PendingMergeBranch = "", ""
				return x.Ask(t, "red_stop", errIgnoredCollision.Error(), false)
			})
		}
	}
	if err != nil {
		return err
	}
	if err := checkCheckout(a.Repo, a.t.PendingMergeBranch, p.SHA); err != nil {
		return err
	}
	return a.change("accepted", true, func(x *book.Tx) error {
		p.Merge = p.SHA
		if err := recordAcceptance(x, p); err != nil {
			return err
		}
		completeTask(x, a.t, shouldCloseLocalRequest(x, a.t, a.Publish))
		return nil
	})
}

func recordAcceptance(x *book.Tx, p book.Proof) error {
	p.At = x.At
	p.ID = fmt.Sprintf("P%d", len(x.Proofs)+1)
	if !release.Green(x.State, p) {
		return fault.New("L2_PROOF", "Acceptance proof changed before recording")
	}
	x.Put(p)
	return nil
}

func shouldCloseLocalRequest(x *book.Tx, t book.Task, publish bool) bool {
	if publish {
		return false
	}
	if t.Role == "release" || t.Release == "unverified" {
		return true
	}
	if t.Request == "" {
		return false
	}
	for _, other := range x.Tasks {
		if other.Request == t.Request && other.ID != t.ID && other.Status != "done" {
			return false
		}
	}
	return true
}

func completeTask(x *book.Tx, t book.Task, closeRequest bool) {
	t.Status = "done"
	t.PendingMergeMain, t.PendingMergeBranch = "", ""
	x.Put(t)
	if r, ok := x.Requests[t.Request]; ok && closeRequest {
		r.Status = "done"
		if r.Closed == 0 {
			r.Closed = x.At
		}
		x.Put(r)
	}
}
