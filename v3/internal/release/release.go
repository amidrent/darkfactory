// Package release only accepts independently verifiable receipts, never prose.
package release

import (
	"cmp"
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/verify"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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
type publicationRule struct{ branch, visibility string }

func publicationPolicy(project string) publicationRule {
	switch project {
	case "darkfactory", "agent-catalog", "bsu-cabinet-skill", "lh-interview-coach", "hilbert-agent", "autoresearcher":
		return publicationRule{"main", "public"}
	case "music-restoration":
		return publicationRule{"master", "public"}
	case "armwrestling-world-model":
		return publicationRule{"main", "private"}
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

// The enrolled transport is responsible for CI completion and probe observations.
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
	pub, ok := tr.(publisher)
	if !ok || !authorized(s, t, p.Branch) || !SHA.MatchString(p.SHA) || !SHA.MatchString(p.Base) || !SHA.MatchString(p.Main) {
		return p, errReleaseTarget
	}
	checkRemote := pub.BindPublication(t.Project, repo, p.Branch)
	if checkRemote == nil {
		return p, errReleaseTarget
	}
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
	if _, e := runtime.Git(repo, "merge", "--ff-only", p.SHA); e != nil || !runtime.Clean(repo, p.SHA) {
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
			if (stage.name == "deploy" || stage.name == "smoke") && atHead(p.SHA) {
				got, e = pub.Step(ctx, "rollback", p.Base)
				if e == errReleaseTarget || e == errPrivateRelease {
					return p, e
				}
				if e == nil && got == p.Base {
					p.Rollback = got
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
func Record(x *book.Tx, p book.Proof) error {
	t := x.Tasks[p.Task]
	p.At = x.At
	p.ID = fmt.Sprintf("P%d", len(x.Proofs)+1)
	if !Green(x.State, p) {
		return fault.New("RELEASE_PROOF", "Verify the exact candidate and the order of worker, tests, critic and arbiter receipts")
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
	if t.Role == "recovery" || p.Base == "" || p.Rollback != p.Base || (p.Failed != "deploy" && p.Failed != "smoke") {
		return x.Ask(t, "red_stop", "RELEASE_"+strings.ToUpper(p.Failed)+" · Выпуск остановлен. Проверьте результат этапа и SHA перед продолжением.", false)
	}
	id := fmt.Sprintf("T%02d", len(x.Tasks)+1)
	x.Put(book.Task{
		ID:                id,
		Request:           t.Request,
		Project:           t.Project,
		Parent:            t.ID,
		Profile:           t.Profile,
		Role:              "recovery",
		Title:             "Восстановление · " + t.Title,
		Feedback:          p.Failed,
		Branch:            "df/" + id,
		Effort:            t.Effort,
		Max:               t.Max,
		Created:           x.At,
		Status:            "queued",
		Priority:          1,
		Release:           "unverified",
		SHA:               p.SHA,
		Stage3Required:    t.Stage3Required,
		RequireSpecReview: t.RequireSpecReview,
		SecurityAudit:     t.SecurityAudit,
		FastTrack:         t.FastTrack,
		UrgentIncident:    t.UrgentIncident,
		SpecPath:          t.SpecPath,
		SpecReviewID:      t.SpecReviewID,
		PlanPath:          t.PlanPath,
		AllowedPaths:      slices.Clone(t.AllowedPaths),
	})
	x.Put(book.Decision{ID: fmt.Sprintf("D%d", len(x.Decisions)+1), Task: id, Actor: "recovery", Failure: p.ID, Reason: p.Failed, SHA: p.SHA, At: x.At})
	return nil
}
