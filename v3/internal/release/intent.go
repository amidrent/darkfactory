package release

import (
	"df3/internal/book"
	"df3/internal/fault"
)

var ErrUncertain = fault.New("RELEASE_UNCERTAIN", "Reconcile the pending action against independent receipts before continuing")

// These functions only journal facts inside the controller's fenced Change.
// No Git, hook or network operation belongs in the writer transaction.
func candidateAllowed(x *book.Tx, p book.Proof) bool {
	t := x.Tasks[p.Task]
	if t.Status != "releasing" || !authorized(x.State, t, p.Branch) || p.L2Skipped || p.AttemptID == "" || p.ID != "" || p.At != 0 {
		return false
	}
	p.At = x.At // even a valid receipt cannot come from after acceptance
	if !Green(x.State, p) {
		return false
	}
	if t.SpecReviewID != "" {
		sr := x.SpecReviews[t.SpecReviewID]
		if sr.ID != t.SpecReviewID || sr.Status != "pass" || sr.OpenFindings != 0 || sr.ManifestSHA256 == "" || sr.At > x.At {
			return false
		}
		for _, other := range x.SpecReviews {
			if other.CaseID == sr.CaseID && other.Round > sr.Round {
				return false
			}
		}
	}
	for _, q := range x.Questions {
		if q.Status == "open" && (q.Task == t.ID || q.Project == t.Project && q.Kind == "red_stop") {
			return false
		}
	}
	profile := t.Profile
	if profile == "" {
		profile = x.Projects[t.Project].DefaultProfile
	}
	spec, ok := book.LookupProfile(profile)
	if !ok || !spec.RequireOwnerConfirmBeforeRelease {
		return ok
	}
	for id, d := range x.Decisions {
		q := x.Questions[d.Question]
		revoked, expired, consumed := x.DecisionStatus(id, x.At)
		if d.ID == id && d.Actor == "owner" && d.Task == t.ID && d.SHA == p.SHA && d.Choice == 0 && d.At > 0 && d.At <= x.At &&
			q.ID != "" && q.ID == d.Question && q.Kind == "release_confirm" && q.Status == "answered" && q.Task == t.ID && q.SHA == p.SHA &&
			!revoked && !expired && consumed == "" {
			return true
		}
	}
	return false
}

// AcceptCandidate persists the complete Green input before the first intent.
// The trusted target manifest digest is distinct from the Stage 3 manifest.
func AcceptCandidate(x *book.Tx, p book.Proof, targetManifestSHA256 string) (book.ReleaseBinding, error) {
	t := x.Tasks[p.Task]
	last := x.LastReleaseStep(t.Project)
	if last.Outcome == book.ReleaseIntent || last.Outcome == book.ReleaseUncertain {
		return book.ReleaseBinding{}, ErrUncertain
	}
	if !candidateAllowed(x, p) {
		return book.ReleaseBinding{}, book.ErrDenied
	}
	v := book.NewReleaseCandidate(t, p, targetManifestSHA256, x.At)
	if err := x.PutReleaseStep(v); err != nil {
		return book.ReleaseBinding{}, err
	}
	return v.ReleaseBinding, nil
}

// BeginIntent consumes the action slot once. Do not act on the returned intent
// until Change succeeds. After a lost acknowledgement, inspect the durable
// slot and reconcile; even a byte-identical retry cannot authorize another send.
func BeginIntent(x *book.Tx, binding book.ReleaseBinding, stage string) (book.ReleaseStep, error) {
	last := x.LastReleaseStep(binding.Project)
	if last.Outcome == book.ReleaseIntent || last.Outcome == book.ReleaseUncertain {
		return book.ReleaseStep{}, ErrUncertain
	}
	root := x.ReleaseSteps[binding.StageKey(book.ReleaseAccepted)]
	if root.ReleaseBinding != binding || last.ReleaseBinding != binding || !candidateAllowed(x, root.Candidate) {
		return book.ReleaseStep{}, book.ErrDenied
	}
	v := last.Intent(stage, x.At)
	if err := x.PutReleaseStep(v); err != nil {
		return book.ReleaseStep{}, err
	}
	return v, nil
}

// RecordEvidence is also the restart path for an independently observed effect.
// An identical delivery is a no-op; neither a conflicting digest nor an older
// attempt may overwrite the result. Lost authority must not erase observations.
func RecordEvidence(x *book.Tx, intent book.ReleaseStep, e book.ReleaseEvidence) error {
	if intent.Outcome != book.ReleaseIntent || x.ReleaseSteps[intent.ID] != intent {
		return book.ErrDenied
	}
	if old, ok := x.ReleaseSteps[intent.ResultKey(intent.Stage)]; ok {
		if old == intent.Result(e, old.At) {
			return nil
		}
		return book.ErrDenied
	}
	return x.PutReleaseStep(intent.Result(e, x.At))
}
