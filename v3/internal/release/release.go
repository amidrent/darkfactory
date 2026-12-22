// Package release only accepts independently verifiable receipts, never prose.
package release

import (
	"cmp"
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/verify"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

type digestFormat struct{}

var SHA digestFormat

func (digestFormat) MatchString(v string) bool {
	return len(v) == 40 && strings.Trim(v, "0123456789abcdef") == "" && strings.Trim(v, "0") != ""
}

var diffSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validRebase(t book.Task, p book.Proof) bool {
	if p.ReviewedSHA == "" {
		return p.RebasedFrom == "" && p.RebasedReplayBase == "" && p.RebaseL1 == "" && p.DiffSHA256 == ""
	}
	// Without a dependency merge the replay base is exactly the original main.
	return len(t.AllowedPaths) > 0 && !p.L2Skipped && p.RebaseL1 != "" && diffSHA256.MatchString(p.DiffSHA256) &&
		SHA.MatchString(p.ReviewedSHA) && p.ReviewedSHA != p.SHA && SHA.MatchString(p.RebasedReplayBase) &&
		SHA.MatchString(p.RebasedFrom) && SHA.MatchString(p.Main) && p.RebasedFrom != p.Main
}

func validSimplify(t book.Task, p book.Proof, target string) bool {
	if p.SimplifiedFrom == "" {
		return t.Simplification != "done" && p.SimplifyFinder == "" && p.SimplifyApply == "" &&
			p.SimplifyL1 == "" && p.SimplifyCheck == "" && p.SimplifyDiffSHA256 == ""
	}
	return !p.L2Skipped && t.Simplification == "done" && t.SimplificationAttempted &&
		SHA.MatchString(p.SimplifiedFrom) && p.SimplifiedFrom != target && t.SimplifiedFromSHA == p.SimplifiedFrom &&
		diffSHA256.MatchString(p.SimplifyDiffSHA256) && p.SimplifyDiffSHA256 == t.SimplifyDiffSHA256 &&
		p.SimplifyFinder != "" && p.SimplifyFinder == t.SimplifyFinderRunID &&
		p.SimplifyApply != "" && p.SimplifyApply == t.SimplifyApplyRunID &&
		p.SimplifyCheck != "" && p.SimplifyCheck == t.SimplifyCheckRunID && p.SimplifyL1 != ""
}

// Green binds the original reviews to the worker commit, then verifies each
// optional transformation in order: simplification followed by rebase.
func Green(s book.State, p book.Proof) bool {
	t := s.Tasks[p.Task]
	if !SHA.MatchString(t.SHA) || p.SHA != t.SHA || p.Hygiene != t.SHA || !validRebase(t, p) {
		return false
	}
	if t.Role == "recovery" && !recoveryCandidate(s, t, p) {
		return false
	}
	v := proofValidator{s, t, p}
	target := cmp.Or(p.ReviewedSHA, p.SHA)
	if !v.validSpecBinding() || !validSimplify(t, p, target) {
		return false
	}
	reviewed := cmp.Or(p.SimplifiedFrom, target)
	w, ok := v.run(p.Worker, "worker", reviewed)
	if !ok || w.Verdict != "DONE" {
		return false
	}
	paths, end := v.checks(p.L1, reviewed, w.End)
	if paths == nil {
		return false
	}
	end, ok = v.reviews(w, end)
	if ok && p.SimplifiedFrom != "" {
		end, ok = v.simplification(target, paths, end)
	}
	if !ok || p.ReviewedSHA == "" {
		return ok
	}
	rebased, _ := v.checks(p.RebaseL1, p.SHA, end)
	return maps.Equal(paths, rebased)
}

type proofValidator struct {
	s book.State
	t book.Task
	p book.Proof
}

func (v *proofValidator) validSpecBinding() bool {
	if v.t.Stage3Required && v.p.AttemptID == "" {
		return false
	}
	if id := v.t.SpecReviewID; id != "" {
		if manifest := v.s.SpecReviews[id].ManifestSHA256; manifest != "" {
			return v.p.ManifestSHA256 == manifest
		}
	}
	return !v.t.Stage3Required || v.t.FastTrack
}

func (v *proofValidator) run(id, role, sha string) (book.Run, bool) {
	r := v.s.Runs[id]
	if id == "" || r.ID != id || r.Task != v.t.ID || r.Role != role || r.SHA != sha || r.AttemptID != v.p.AttemptID {
		return r, false
	}
	if (v.p.ManifestSHA256 != "" || v.p.SimplifiedFrom != "") && r.ManifestSHA256 != v.p.ManifestSHA256 {
		return r, false
	}
	if r.Status != "ok" || r.Exit != 0 || r.Start <= 0 || r.End < r.Start || v.p.At != 0 && r.End > v.p.At {
		return r, false
	}
	seat := runtime.Seat{Provider: r.Provider, Family: r.Family, Model: r.Model}
	return r, role == "check" || seat.Eligible(role)
}

func (v *proofValidator) simplification(target string, paths map[string]string, after int64) (int64, bool) {
	p := v.p
	finder, ok := v.run(p.SimplifyFinder, "simplify_finder", p.SimplifiedFrom)
	if !ok || finder.Verdict != "REQUEST_CHANGES" || finder.Start < after {
		return 0, false
	}
	apply, ok := v.run(p.SimplifyApply, "simplify_apply", target)
	if !ok || apply.Verdict != "DONE" || apply.Start < finder.End {
		return 0, false
	}
	simplified, end := v.checks(p.SimplifyL1, target, apply.End)
	if !maps.Equal(paths, simplified) {
		return 0, false
	}
	check, ok := v.run(p.SimplifyCheck, "simplify_check", target)
	return check.End, ok && check.Family != apply.Family && check.Verdict == "APPROVE" && check.Start >= end
}

// Each L1 pass must be sequential with distinct check paths. Key by clean
// path to reject aliases within a pass; retain the exact spelling for parity.
func (v *proofValidator) checks(ids, sha string, after int64) (map[string]string, int64) {
	paths := make(map[string]string)
	for id := range strings.SplitSeq(ids, ",") {
		r, ok := v.run(id, "check", sha)
		if !ok || r.Verdict != "DONE" || r.Start < after {
			return nil, 0
		}
		f := v.s.Checks[id]
		if f.ID != id || f.Run != id || f.SHA != sha || !verify.Passed(f) || f.Skipped < 0 || f.Failure != "" {
			return nil, 0
		}
		path := filepath.Clean(f.Path)
		if !filepath.IsLocal(f.Path) || paths[path] != "" {
			return nil, 0
		}
		paths[path] = f.Path
		after = r.End
	}
	if len(paths) != v.p.Files {
		return nil, 0
	}
	return paths, after
}

func (v *proofValidator) reviews(w book.Run, after int64) (int64, bool) {
	p := v.p
	rp := book.ResolveReviewPolicy(v.t)
	if p.L2Skipped {
		return after, rp.AllowL2Skipped && !v.s.Projects[v.t.Project].Push && p.L2 == "" && p.Arbiter == "" &&
			p.L2Spec == "" && p.SpecArbiter == "" && !p.SharedCriticFamily
	}
	c, ok := v.run(p.L2, "critic", w.SHA)
	if !ok || c.Start < after || c.Family == w.Family {
		return 0, false
	}
	end, ok := v.approval(w, c, p.Arbiter)
	if !ok || !rp.RequireSpecCritic {
		return end, ok && p.L2Spec == "" && p.SpecArbiter == "" && !p.SharedCriticFamily
	}
	sc, ok := v.run(p.L2Spec, "spec_critic", w.SHA)
	if !ok || sc.Start < after || sc.Family == w.Family || p.SharedCriticFamily != (sc.Family == c.Family) {
		return 0, false
	}
	if p.SpecArbiter != "" && p.SpecArbiter == p.Arbiter {
		return 0, false
	}
	specEnd, ok := v.approval(w, sc, p.SpecArbiter)
	return max(end, specEnd), ok
}

func (v *proofValidator) approval(w, critic book.Run, arbiter string) (int64, bool) {
	if arbiter == "" {
		return critic.End, critic.Verdict == "APPROVE"
	}
	a, ok := v.run(arbiter, "arbiter", w.SHA)
	if !ok || critic.Verdict != "DEADLOCK" || a.Verdict != "APPROVE" || a.Start < critic.End || a.Family == w.Family || a.Family == critic.Family {
		return 0, false
	}
	legacy := critic.Role == "critic" && a.ArbiterTargetRunID == "" && !v.t.Stage3Required && v.p.AttemptID == ""
	return a.End, a.ArbiterTargetRunID == critic.ID || legacy
}

// Publication authority is independent of both fleet flags and Git spelling.
// An empty rule is never a grant, even for an empty branch.
type publicationRule struct{ branch, visibility, smoke string }

func publicationPolicy(project string) publicationRule {
	switch project {
	case "darkfactory":
		return publicationRule{"main", "public", "factory-live"}
	case "agent-catalog":
		return publicationRule{"main", "public", "catalog-read"}
	case "bsu-cabinet-skill":
		return publicationRule{"main", "public", "cabinet-read"}
	case "lh-interview-coach":
		return publicationRule{"main", "public", "coach-read"}
	case "hilbert-agent":
		return publicationRule{"main", "public", "hilbert-read"}
	case "autoresearcher":
		return publicationRule{"main", "public", "research-read"}
	case "music-restoration":
		return publicationRule{"master", "public", "audio-read"}
	case "armwrestling-world-model":
		return publicationRule{"main", "private", "model-read"}
	default:
		return publicationRule{}
	}
}

func Allowed(project string) bool {
	return publicationPolicy(project).branch != ""
}

func authorized(s book.State, t book.Task, branch string) bool {
	project := s.Projects[t.Project]
	return (t.Role == "release" || t.Role == "recovery") && project.ID == t.Project && project.Push &&
		(t.Request == "" || s.Requests[t.Request].Project == t.Project) &&
		(t.SpecReviewID == "" || s.SpecReviews[t.SpecReviewID].Project == t.Project) &&
		branch != "" && publicationPolicy(t.Project).branch == branch
}

func Verified(s book.State, p book.Proof) bool {
	if p.RollbackCommit != "" || p.FailureDigest != "" {
		return false
	}
	// Historical proofs have no journal. A journaled proof cannot bypass
	// missing or conflicting observations by filling in five SHA strings.
	key := book.ReleaseBinding{Project: s.Tasks[p.Task].Project, Task: p.Task, AttemptID: p.AttemptID, SHA: p.SHA}
	if root, ok := s.ReleaseSteps[key.StageKey(book.ReleaseAccepted)]; ok {
		observed, err := s.ReleaseProof(root.ReleaseBinding)
		observed.ID, observed.At = p.ID, p.At
		if err != nil || observed != p || s.Proofs[p.ID] != p {
			return false
		}
	}
	// Historical main-branch receipts predate the explicit branch field.
	return authorized(s, s.Tasks[p.Task], cmp.Or(p.Branch, "main")) &&
		!p.L2Skipped && p.L2 != "" && p.At > 0 && p.Rollback == "" && SHA.MatchString(p.Main) && SHA.MatchString(p.Base) &&
		Green(s, p) && p.Failed == "" && p.Merge == p.SHA && p.Push == p.SHA && p.CI == p.SHA && p.Deploy == p.SHA && p.Smoke == p.SHA
}

var (
	errPrivateRelease = fault.New("PRIVATE_RELEASE", "Publication is permanently disabled for this project")
	errReleaseTarget  = fault.New("RELEASE_RED_STOP", "Check the pinned repository, visibility, branch and publication action before continuing")
)

type Transport interface {
	Step(context.Context, string, string) (string, error)
}

// A stage hook alone is not a publisher. Binding is pure; it returns a live
// check only for the exact enrolled project, checkout and branch.
type publisher interface {
	Transport
	BindPublication(project, repo, branch string) func(context.Context) bool
}

// Execute only publishes through a native, journal-backed pipeline. The
// integration lock and lease are owned by the caller throughout the sequence.
func Execute(ctx context.Context, s book.State, repo string, p book.Proof, tr Transport, fence func() error) (book.Proof, error) {
	t := s.Tasks[p.Task]
	if !Allowed(t.Project) {
		return p, errPrivateRelease
	}
	// Freeze pointer and value transports alike. An otherwise valid pipeline
	// for a different enrolled project must fail before even inspecting Git.
	if ptr, ok := tr.(*Pipeline); ok {
		if ptr == nil {
			return p, errReleaseTarget
		}
		tr = *ptr
	}
	if !authorized(s, t, p.Branch) || !SHA.MatchString(p.SHA) || !SHA.MatchString(p.Base) || !SHA.MatchString(p.Main) {
		return p, errReleaseTarget
	}
	native, isNative := tr.(Pipeline)
	if t.Role == "recovery" {
		failed, ok := PendingRecovery(s, t)
		if !ok || p.ID != "" || p.At != 0 || isNative != (failed.RollbackCommit != "") {
			return p, errReleaseTarget
		}
	}
	if isNative {
		if native.BindPublication(t.Project, repo, p.Branch) == nil || native.Journal == nil || native.Runner == nil || native.Fallback != nil || native.effect != nil ||
			native.Native != (Native{Remote: native.Binding.Remote, AskPass: native.AskPass}) || !filepath.IsAbs(native.AskPass) ||
			!Green(s, p) || p.L2Skipped || fence == nil || ctx.Err() != nil || fence() != nil {
			return p, errReleaseTarget
		}
		dir, err := os.MkdirTemp("", "df3-publish-*")
		if err != nil {
			return p, errReleaseTarget
		}
		defer os.RemoveAll(dir)
		git, err := native.publication(ctx, dir)
		if err != nil {
			return p, errReleaseTarget
		}
		return native.execute(ctx, s, p, fence, git)
	}
	// The engine's embedded lifecycle fixtures own disposable file-only
	// repositories. A live controller can never dispatch a duck-typed hook.
	pub, ok := tr.(publisher)
	if !testing.Testing() || !ok || s.Leases[p.Task].Token == "" {
		return p, errReleaseTarget
	}
	checkRemote := pub.BindPublication(t.Project, repo, p.Branch)
	if checkRemote == nil {
		return p, errReleaseTarget
	}
	return executeEmbedded(ctx, s, repo, p, pub, checkRemote, fence)
}

// Porcelain v2 reports the branch, exact object and dirty entries in one
// snapshot. Only optional headers (upstream, ahead/behind) may follow.
func cleanBranch(repo, branch, sha string) bool {
	ref, err := runtime.Git(repo, "rev-parse", "--show-toplevel", "--symbolic-full-name", "HEAD")
	if err != nil || ref != repo+"\nrefs/heads/"+branch {
		return false
	}
	status, err := runtime.Git(repo, "status", "--porcelain=v2", "--branch", "--no-ahead-behind", "--untracked-files=all", "--ignore-submodules=none")
	lines := strings.Split(status, "\n")
	return err == nil && len(lines) >= 2 && lines[0] == "# branch.oid "+sha && lines[1] == "# branch.head "+branch &&
		!slices.ContainsFunc(lines[2:], func(line string) bool { return !strings.HasPrefix(line, "# ") })
}

// Git can otherwise replace an ignored file or a directory containing one.
// Check aliases in either direction, including the old side of a rename.
func noIgnoredCollision(repo, from, to string) bool {
	ignored, err := runtime.Git(repo, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil || ignored == "" {
		return err == nil
	}
	delta, err := runtime.Git(repo, "diff", "--no-renames", "--name-only", "-z", from, to)
	if err != nil {
		return false
	}
	for file := range strings.SplitSeq(ignored, "\x00") {
		file = strings.TrimSuffix(file, "/")
		for path := range strings.SplitSeq(delta, "\x00") {
			if file != "" && (file == path || strings.HasPrefix(path, file+"/") || strings.HasPrefix(file, path+"/")) {
				return false
			}
		}
	}
	return true
}

func (pl Pipeline) inspect(ctx context.Context, s book.State, p book.Proof) bool {
	t := s.Tasks[p.Task]
	if !cleanBranch(pl.Repo, p.Branch, p.Main) || p.SHA == p.Main || p.SHA == p.Base || t.PinnedMain != p.Main ||
		t.Role == "release" && p.Main != p.Base || t.Role == "recovery" && p.Main == p.Base ||
		t.Branch == "" || !cleanBranch(t.Worktree, t.Branch, p.SHA) || !noIgnoredCollision(pl.Repo, p.Main, p.SHA) {
		return false
	}
	if _, err := runtime.Git(pl.Repo, "merge-base", "--is-ancestor", p.Main, p.SHA); err != nil {
		return false
	}
	if t.Role == "recovery" {
		failed, ok := PendingRecovery(s, t)
		if !ok || failed.RollbackCommit != p.Main || !exactRevert(pl.Repo, p.Base, failed.SHA, p.Main) {
			return false
		}
	}
	base := cmp.Or(t.BaseAfterDeps, p.Main)
	if !SHA.MatchString(base) || base != p.Main && len(t.Deps) == 0 || !runtime.WithinScope(t.Worktree, base, p.SHA, t.AllowedPaths) ||
		runtime.Inspect(t.Worktree, p.Base, p.SHA) != nil {
		return false
	}
	if _, err := runtime.Git(pl.Repo, "merge-base", "--is-ancestor", base, p.SHA); err != nil {
		return false
	}
	return ctx.Err() == nil && pl.Runner.Hygiene(ctx, pl.Repo, p.Base, p.SHA) == nil && ctx.Err() == nil
}

// The caller's snapshot predates the transition to releasing. Re-read all
// authority from the same Book used to commit the intents, pinning the actor
// across heartbeat renewals. A fence may itself read the Book: never call it
// from inside Change, and never perform Git or runner I/O under the writer.
func (pl Pipeline) execute(ctx context.Context, s book.State, p book.Proof, fence func() error, git remoteGit) (book.Proof, error) {
	t := s.Tasks[p.Task]
	t.Status = "releasing"
	lease, project := s.Leases[p.Task], s.Projects[pl.Project]
	actor := func(x *book.Tx) bool {
		l, current := x.Leases[p.Task], x.Projects[pl.Project]
		return ctx.Err() == nil && current.Space == project.Space && current.DefaultProfile == project.DefaultProfile &&
			(current.Base == "" || current.Base == p.Branch) && l.ID == t.ID && l.Project == pl.Project && l.Branch == t.Branch && l.Token != "" &&
			l.ID == lease.ID && l.Project == lease.Project && l.Branch == lease.Branch && l.Token == lease.Token &&
			l.Run == lease.Run && slices.Equal(l.Runs, lease.Runs) && l.Until > x.At &&
			reflect.DeepEqual(t, x.Tasks[p.Task]) && candidateAllowed(x, p)
	}
	live, err := pl.Journal.View(0)
	if err != nil {
		return p, errReleaseTarget
	}
	last := live.LastReleaseStep(pl.Project)
	if last.Outcome == book.ReleaseIntent || last.Outcome == book.ReleaseUncertain {
		return p, ErrUncertain
	}
	if p.Merge != "" || p.Push != "" || p.CI != "" || p.Deploy != "" || p.Smoke != "" || p.Failed != "" ||
		p.FailureDigest != "" || p.Rollback != "" || p.RollbackCommit != "" ||
		!actor(&book.Tx{State: live, At: max(live.Last, time.Now().UnixMilli())}) || fence() != nil {
		return p, errReleaseTarget
	}
	plan, err := pl.Runner.Plan(p.SHA)
	if err != nil || !plan.matches(pl, p.SHA) || plan.Base != p.Base || !pl.inspect(ctx, live, p) {
		return p, fault.New("RELEASE_GATE", "Verify the enrolled target, base, scope, hygiene and clean checkout")
	}
	var baseline Target
	guard := func(call context.Context, local string) bool {
		if call.Err() != nil || fence() != nil {
			return false
		}
		current, err := pl.Runner.Plan(p.SHA)
		if err != nil || current != plan || call.Err() != nil {
			return false
		}
		if baseline.SHA != "" {
			pinned, err := pl.Runner.Plan(p.Base)
			if err != nil || pinned != baseline {
				return false
			}
		}
		if !cleanBranch(pl.Repo, p.Branch, local) {
			return false
		}
		state, err := pl.Journal.View(0)
		return err == nil && state.LastReleaseStep(pl.Project) == last && actor(&book.Tx{State: state, At: max(state.Last, time.Now().UnixMilli())}) && call.Err() == nil
	}
	// Reject initial drift without consuming the project action slot.
	pl.effect = &operation{target: plan, git: git, guard: guard}
	heads, err := pl.heads(ctx, p.Main)
	if err != nil || heads != (book.ReleaseHeads{Local: p.Main, Remote: p.Main, Deployed: p.Base}) {
		return p, errReleaseTarget
	}
	var binding book.ReleaseBinding
	err = pl.Journal.Change(0, "release_step", func(x *book.Tx) error {
		if !actor(x) || x.LastReleaseStep(pl.Project) != last {
			return errReleaseTarget
		}
		var e error
		binding, e = AcceptCandidate(x, p, plan.ManifestSHA256)
		last = x.LastReleaseStep(pl.Project)
		return e
	})
	if err != nil {
		return p, err
	}
	// The normal and compensation branches share the same one-shot writer.
	// A replayed intent, including one after a crash, grants no new effect.
	run := func(stage string, rollback *compensation) error {
		local := last.Observed.Local
		if last.Stage == book.ReleaseAccepted {
			local = last.Expected.Local
		}
		if !guard(ctx, local) {
			return errReleaseTarget
		}
		var intent book.ReleaseStep
		err := pl.Journal.Change(0, "release_step", func(x *book.Tx) error {
			if !actor(x) || x.LastReleaseStep(pl.Project) != last {
				return errReleaseTarget
			}
			var e error
			intent, e = BeginIntent(x, binding, stage)
			return e
		})
		if err != nil {
			return err
		}
		last = intent
		pl.effect = &operation{intent: intent, target: plan, git: git, guard: guard}
		if rollback != nil {
			pl.rollbackStep(ctx, *rollback)
		} else {
			got, stepErr := pl.Step(ctx, stage, p.SHA)
			if (stepErr != nil || got != p.SHA) && pl.effect.result.Outcome == book.ReleaseOK {
				return ErrUncertain
			}
		}
		result := pl.effect.result
		// Evidence must survive loss of authority. Never infer no effect from
		// a timeout, a failed write or a missing acknowledgement.
		if result.Outcome == "" || pl.Journal.Change(0, "release_step", func(x *book.Tx) error {
			if err := RecordEvidence(x, intent, result); err != nil {
				return err
			}
			last = x.LastReleaseStep(pl.Project)
			return nil
		}) != nil || result.Outcome == book.ReleaseUncertain {
			return ErrUncertain
		}
		return nil
	}
	for _, stage := range []string{book.ReleaseMerge, book.ReleasePush, book.ReleaseCI, book.ReleaseDeploy, book.ReleaseSmoke} {
		if err := run(stage, nil); err != nil {
			return p, err
		}
		if last.Outcome == book.ReleaseFailed {
			break
		}
	}
	if last.Outcome == book.ReleaseFailed && binding.Role == "release" {
		switch last.Stage {
		case book.ReleasePush:
			if last.FailureCode == "RELEASE_NOT_PUSHED" {
				if err := run(book.ReleaseReset, &compensation{}); err != nil {
					return p, err
				}
			}
		case book.ReleaseDeploy, book.ReleaseSmoke:
			if last.FailureCode == "RELEASE_RED_STOP" || !guard(ctx, p.SHA) {
				return p, errReleaseTarget
			}
			// Plan(B) must pin the service enrollment, not just repeat the
			// candidate manifest with a substituted revision.
			baseline, err = pl.Runner.Plan(p.Base)
			if err != nil || !baseline.matches(pl, p.Base) || baseline.Base != p.Base ||
				baseline.ManifestSHA256 == plan.ManifestSHA256 || baseline.SmokeTimeout != plan.SmokeTimeout {
				return p, errReleaseTarget
			}
			rb := compensation{base: baseline, scope: t.AllowedPaths}
			for _, stage := range []string{book.ReleaseCompensate, book.ReleaseRevertFF, book.ReleaseRevertPush, book.ReleaseRestore, book.ReleaseProbe} {
				if err := run(stage, &rb); err != nil {
					return p, err
				}
				if last.Outcome != book.ReleaseOK {
					break
				}
				if stage == book.ReleaseCompensate {
					rb.commit = last.RollbackCommit
				}
			}
		}
	}
	if !guard(ctx, last.Observed.Local) {
		return p, errReleaseTarget
	}
	state, err := pl.Journal.View(0)
	if err != nil {
		return p, ErrUncertain
	}
	observed, err := state.ReleaseProof(binding)
	if err != nil { // a failed deployment may still owe compensation
		return p, errReleaseTarget
	}
	return observed, nil
}

func executeEmbedded(ctx context.Context, s book.State, repo string, p book.Proof, pub publisher, checkRemote func(context.Context) bool, fence func() error) (book.Proof, error) {
	t := s.Tasks[p.Task]
	atHead := func(sha string) bool {
		current, err := runtime.Git(repo, "branch", "--show-current")
		return err == nil && current == p.Branch && ctx.Err() == nil && fence() == nil && runtime.Clean(repo, sha)
	}
	if !Green(s, p) || fence == nil || ctx.Err() != nil || !runtime.Hygiene(t.Worktree, p.Main, p.SHA) || !atHead(p.Main) {
		return p, fault.New("RELEASE_GATE", "Verify project publication authority, SHA-bound L1 and L2, hygiene, clean base and transport")
	}
	// Observe before mutating the checkout. A remote read can outlive the
	// lease or a local branch change, so fence the actual merge again.
	if !checkRemote(ctx) {
		return p, errReleaseTarget
	}
	if !atHead(p.Main) {
		return p, fault.New("RELEASE_BRANCH", "Check main or master, lease, stop file and active controller")
	}
	if _, e := runtime.Git(repo, "merge", "--ff-only", "--no-overwrite-ignore", p.SHA); e != nil || !runtime.Clean(repo, p.SHA) {
		return p, fault.New("RELEASE_MERGE", "Fast-forward failed or checkout differs from the accepted SHA")
	}
	p.Merge = p.SHA
	for _, stage := range []struct {
		name string
		dest *string
	}{{"push", &p.Push}, {"ci", &p.CI}, {"deploy", &p.Deploy}, {"smoke", &p.Smoke}} {
		if !atHead(p.SHA) {
			return p, fault.New("RELEASE_"+strings.ToUpper(stage.name), "Check branch, lease, stop file and exact accepted SHA before continuing")
		}
		got, e := pub.Step(ctx, stage.name, p.SHA)
		if e == errReleaseTarget || e == errPrivateRelease {
			return p, e
		}
		if e != nil || got != p.SHA {
			p.Failed = stage.name
			if t.Role == "release" && (stage.name == "deploy" || stage.name == "smoke") && atHead(p.SHA) {
				got, e = pub.Step(ctx, "rollback", p.Base)
				if e == errReleaseTarget || e == errPrivateRelease {
					return p, e
				}
				if e == nil && got == p.Base {
					// Distinguish a fresh, file-only simulation from an old Book
					// receipt. Record never persists this transient proof ID.
					p.ID, p.Rollback = embeddedRollback, got
				}
			}
			return p, nil
		}
		*stage.dest = got
	}
	if !atHead(p.SHA) {
		return p, fault.New("RELEASE_FINAL", "The final checkout or lease does not match the proof")
	}
	return p, nil
}

const embeddedRollback = "embedded-rollback"

func releaseRoot(s book.State, t book.Task, p book.Proof) book.ReleaseStep {
	key := book.ReleaseBinding{Project: t.Project, Task: p.Task, AttemptID: p.AttemptID, SHA: p.SHA}
	return s.ReleaseSteps[key.StageKey(book.ReleaseAccepted)]
}

// ReleaseProof reconstructs the final receipt from the journal. Additionally
// require that the witnessed inverse, not just an equal tree or a claimed
// rollback SHA, made it to both refs and that the installation is back on B.
func restored(s book.State, t book.Task, p book.Proof) bool {
	r := p.RollbackCommit
	if !SHA.MatchString(r) || r == p.SHA || r == p.Base || !validDigest(p.FailureDigest) ||
		p.Main != p.Base || p.Rollback != p.Base || !SHA.MatchString(p.Base) || p.SHA == p.Base ||
		p.Merge != p.SHA || p.Push != p.SHA || p.CI != p.SHA || p.Smoke != "" ||
		!(p.Failed == book.ReleaseDeploy && p.Deploy == "" || p.Failed == book.ReleaseSmoke && p.Deploy == p.SHA) {
		return false
	}
	root := releaseRoot(s, t, p)
	observed, err := s.ReleaseProof(root.ReleaseBinding)
	observed.ID, observed.At = p.ID, p.At
	if err != nil || observed != p || root.Role != "release" || root.Project != t.Project || root.Task != t.ID || root.SHA != t.SHA ||
		root != book.NewReleaseCandidate(t, root.Candidate, root.TargetManifestSHA256, root.At) {
		return false
	}
	failure := s.ReleaseSteps[root.ResultKey(p.Failed)]
	if failure.FailureCode != "RELEASE_"+strings.ToUpper(p.Failed) || failure.FailureDigest != p.FailureDigest ||
		failure.Observed.Local != p.SHA || failure.Observed.Remote != p.SHA || !validDigest(failure.LogSHA256) ||
		failure.Observed.Deployed != p.SHA && failure.Observed.Deployed != p.Base {
		return false
	}
	prior := failure
	for _, stage := range []string{book.ReleaseCompensate, book.ReleaseRevertFF, book.ReleaseRevertPush, book.ReleaseRestore, book.ReleaseProbe} {
		intent, result := s.ReleaseSteps[root.StageKey(stage)], s.ReleaseSteps[root.ResultKey(stage)]
		if intent != prior.Intent(stage, intent.At) || result != intent.Result(result.ReleaseEvidence, result.At) ||
			intent.At <= prior.At || result.At <= intent.At || result.Outcome != book.ReleaseOK || !validDigest(result.EvidenceSHA256) {
			return false
		}
		want := intent.Expected
		switch stage {
		case book.ReleaseCompensate:
			if !result.TreeEqual || result.RollbackCommit != r {
				return false
			}
		case book.ReleaseRevertFF:
			want.Local = r
		case book.ReleaseRevertPush:
			want.Remote = r
		case book.ReleaseRestore:
			want.Deployed = p.Base
		}
		if result.Observed != want {
			return false
		}
		prior = result
	}
	return prior.Observed == (book.ReleaseHeads{Local: r, Remote: r, Deployed: p.Base}) && prior.At < p.At
}

// Project only the reviewed contract. In particular, never inherit a checkout,
// dependency merge, approval, rework counter or a Simplify run from S.
func recoveryTerms(t book.Task) book.Task {
	return book.Task{
		Project: t.Project, Request: t.Request, Profile: t.Profile, Preferred: t.Preferred, Effort: t.Effort, Max: t.Max,
		Stage3Required: t.Stage3Required, RequireSpecReview: t.RequireSpecReview, SecurityAudit: t.SecurityAudit,
		FastTrack: t.FastTrack, UrgentIncident: t.UrgentIncident, UrgentDecisionID: t.UrgentDecisionID,
		SpecPath: t.SpecPath, PlanPath: t.PlanPath, SpecReviewID: t.SpecReviewID, ReviewMode: t.ReviewMode,
		DoD: t.DoD, Simplify: t.Simplify, AllowedPaths: slices.Clone(t.AllowedPaths),
	}
}

// Only a fixed stage and public commit IDs belong in worker feedback. Bind
// that text AND the private failure digest via the immutable decision, so
// editing both mutable task rows cannot silently expand a reviewed scope.
func recoveryRef(terms book.Task, p book.Proof, feedback string) string {
	data, _ := json.Marshal([]any{"d-fix/v1", terms, p.ID, p.Task, p.SHA, p.Base, p.RollbackCommit, p.Failed, p.FailureDigest, feedback})
	return digest(data)
}

// RecoveryProof joins the one child and decision to their failed green root.
// A simulator grant is test-only and can never enter the native publisher.
func RecoveryProof(s book.State, t book.Task) (book.Proof, bool) {
	parent, current := s.Tasks[t.Parent], s.Tasks[t.ID]
	terms := recoveryTerms(t)
	if t.Role != "recovery" || t.ID == "" || t.Parent == "" || parent.ID != t.Parent || parent.Role != "release" || parent.Status != "failed" ||
		t.Request == "" || s.Requests[t.Request].Project != t.Project || t.Branch != "df/"+t.ID || len(t.Deps) != 0 || t.Source != "" ||
		current.ID != t.ID || current.Parent != t.Parent || current.Role != t.Role || current.SHA != t.SHA || current.Feedback != t.Feedback ||
		current.PinnedMain != t.PinnedMain || current.BaseAfterDeps != t.BaseAfterDeps || current.Branch != t.Branch || len(current.Deps) != 0 ||
		!reflect.DeepEqual(recoveryTerms(parent), terms) || !reflect.DeepEqual(recoveryTerms(current), terms) {
		return book.Proof{}, false
	}
	var d book.Decision
	for id, v := range s.Decisions {
		if v.Actor == "recovery" && (v.Task == t.ID || s.Proofs[v.Failure].Task == parent.ID) {
			if d.ID != "" || id == "" || v.ID != id || v.Task != t.ID {
				return book.Proof{}, false
			}
			d = v
		}
	}
	for id, child := range s.Tasks {
		if child.Role == "recovery" && child.Parent == parent.ID && id != t.ID {
			return book.Proof{}, false
		}
	}
	p := s.Proofs[d.Failure]
	if p.ID == "" || p.ID != d.Failure || p.Task != parent.ID || p.At <= 0 || p.At != d.At || d.At != t.Created ||
		p.SHA != parent.SHA || d.SHA != p.SHA || d.Reason != p.Failed || d.Ref != recoveryRef(terms, p, t.Feedback) || !Green(s, p) {
		return book.Proof{}, false
	}
	main := p.RollbackCommit
	if testing.Testing() && d.Kind == embeddedRollback && main == "" && p.FailureDigest == "" && releaseRoot(s, parent, p).ID == "" {
		// Only the old file-only transport can issue this distinct simulation.
		if p.Rollback != p.Base || p.Push != p.SHA || p.CI != p.SHA || p.Merge != p.SHA {
			return book.Proof{}, false
		}
		main = p.SHA
	} else if d.Kind != "d-fix" || t.SHA == p.SHA || !restored(s, parent, p) {
		return book.Proof{}, false
	}
	return p, t.PinnedMain == main && t.BaseAfterDeps == main && SHA.MatchString(t.SHA) &&
		(t.Worktree != "" || t.SHA == main) && t.SHA != p.Base
}

// PendingRecovery is stricter than historical proof validation. A final proof
// or even the first accepted recovery intent exhausts dispatch authority.
func PendingRecovery(s book.State, t book.Task) (book.Proof, bool) {
	p, ok := RecoveryProof(s, t)
	if !ok || t.Release != "unverified" || t.Rework != 0 || !authorized(s, t, p.Branch) ||
		slices.Contains([]string{"failed", "done", "stopped", "waiting_owner", "rework"}, t.Status) {
		return book.Proof{}, false
	}
	for _, other := range s.Proofs {
		if other.Task == t.ID {
			return book.Proof{}, false
		}
	}
	for _, q := range s.Questions {
		if q.Status == "open" && (q.Task == t.ID || q.Project == t.Project && q.Kind == "red_stop") {
			return book.Proof{}, false
		}
	}
	if p.RollbackCommit != "" {
		root := releaseRoot(s, s.Tasks[t.Parent], p)
		if s.LastReleaseStep(t.Project).ID != root.ResultKey(book.ReleaseProbe) {
			return book.Proof{}, false
		}
	}
	return p, true
}

// RecoveryCheckout checks Git outside the Book writer. At preparation the
// probe attests remote R and deployed B; execute independently reads both
// again under the integration fence before fast-forwarding the checkout.
func RecoveryCheckout(s book.State, t book.Task, repo, branch string) bool {
	failed, ok := PendingRecovery(s, t)
	if !ok || branch != failed.Branch || !cleanBranch(repo, branch, t.PinnedMain) ||
		failed.RollbackCommit != "" && !exactRevert(repo, failed.Base, failed.SHA, t.PinnedMain) {
		return false
	}
	if t.Worktree == "" {
		return true
	}
	_, err := runtime.Git(repo, "merge-base", "--is-ancestor", t.PinnedMain, t.SHA)
	return err == nil && cleanBranch(t.Worktree, t.Branch, t.SHA) && runtime.WithinScope(t.Worktree, t.PinnedMain, t.SHA, t.AllowedPaths)
}

func recoveryCandidate(s book.State, t book.Task, p book.Proof) bool {
	// Only an already stored pre-journal receipt can take the historical
	// path. A journaled recovery cannot shed its journal and become legacy.
	if p.ID != "" && s.Proofs[p.ID] == p && releaseRoot(s, t, p).ID == "" {
		for _, d := range s.Decisions {
			if d.Task == t.ID && d.Actor == "recovery" && d.Kind == "d-fix" {
				return false
			}
		}
		return true
	}
	failed, ok := RecoveryProof(s, t)
	if !ok || p.ID != "" && failed.RollbackCommit != "" && releaseRoot(s, t, p).ID == "" {
		return false
	}
	return !p.L2Skipped && p.AttemptID != "" && p.AttemptID != failed.AttemptID && p.Main == t.PinnedMain &&
		p.Base == failed.Base && p.Branch == failed.Branch && p.SHA != p.Main && p.ReviewedSHA == "" && p.FastTrack == t.FastTrack
}

// Record is one Book transaction, including the failure disposition. An exact
// redelivery after a lost commit acknowledgement never allocates a new ID.
func Record(x *book.Tx, p book.Proof) error {
	t := x.Tasks[p.Task]
	root := releaseRoot(x.State, t, p)
	embedded := testing.Testing() && p.ID == embeddedRollback && root.ID == "" && p.RollbackCommit == "" && p.FailureDigest == ""
	if embedded {
		p.ID = ""
	}
	for _, old := range x.Proofs {
		if old.Task != p.Task {
			continue
		}
		if p.ID == "" && p.At == 0 {
			p.ID, p.At = old.ID, old.At
		}
		if p == old {
			return nil
		}
		return book.ErrDenied
	}
	if p.ID != "" || p.At != 0 || t.ID != p.Task || p.Task == "" {
		return book.ErrDenied
	}
	if root.ID != "" {
		observed, err := x.ReleaseProof(root.ReleaseBinding)
		if err != nil || observed != p || root.Role != t.Role || p.Failed == "" && !candidateAllowed(x, root.Candidate) {
			return errReleaseTarget
		}
	} else if p.RollbackCommit != "" || p.FailureDigest != "" {
		return errReleaseTarget
	}
	p.At = x.At
	p.ID = fmt.Sprintf("P%d", len(x.Proofs)+1)
	if !Green(x.State, p) {
		return fault.New("RELEASE_PROOF", "Verify the exact candidate and the order of worker, tests, critic and arbiter receipts")
	}
	if p.RollbackCommit != "" && !restored(x.State, t, p) {
		return errReleaseTarget
	}
	x.Put(p)
	if Verified(x.State, p) {
		t.Status = "done"
		t.Release = "verified_in_book"
		t.Verified = t.SHA
		x.Put(t)
		r := x.Requests[t.Request]
		r.Closed = x.At
		r.Status = "done"
		x.Put(r)
		return nil
	}
	t.Status = "failed"
	t.Release = "unverified"
	x.Put(t)
	if t.Role == "recovery" {
		return x.Ask(t, "red_stop", "RECOVERY_FAILED · Повторный выпуск остановлен. Нужна проверка владельца. Повторного отката не будет.", false)
	}
	if t.Role != "release" || p.RollbackCommit == "" && !embedded || p.Rollback != p.Base || (p.Failed != book.ReleaseDeploy && p.Failed != book.ReleaseSmoke) {
		return x.Ask(t, "red_stop", "RELEASE_FAILED · Выпуск остановлен. Проверьте результат этапа и SHA перед продолжением.", false)
	}
	child := recoveryTerms(t)
	child.ID = fmt.Sprintf("T%02d", len(x.Tasks)+1)
	if _, exists := x.Tasks[child.ID]; exists {
		return book.ErrDenied
	}
	child.Parent, child.Role, child.Branch = t.ID, "recovery", "df/"+child.ID
	child.Title, child.Created, child.Priority = "Восстановление · "+t.Title, x.At, 1
	child.Status, child.Release = "queued", "unverified"
	child.SHA = p.RollbackCommit
	child.Feedback = fmt.Sprintf("RELEASE_%s · Failed %s; repair from %s with baseline %s.", strings.ToUpper(p.Failed), p.SHA, p.RollbackCommit, p.Base)
	kind := "d-fix"
	if embedded {
		kind, child.SHA, child.Feedback = embeddedRollback, p.SHA, p.Failed
	}
	child.PinnedMain, child.BaseAfterDeps = child.SHA, child.SHA
	x.Put(child)
	x.Put(book.Decision{ID: fmt.Sprintf("D%d", len(x.Decisions)+1), Task: child.ID, Actor: "recovery", Failure: p.ID, Reason: p.Failed,
		Kind: kind, SHA: p.SHA, At: x.At, Ref: recoveryRef(recoveryTerms(t), p, child.Feedback)})
	if _, ok := RecoveryProof(x.State, child); !ok {
		return book.ErrDenied
	}
	return nil
}
