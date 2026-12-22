package book

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// The offline splitter has a closed registry. Release evidence is durable,
// never a telemetry member, even when the migration drops adjacent rows.
func init() { migrationTypes["ReleaseSteps"] = "book.ReleaseStep" }

const (
	ReleaseAccepted   = "accepted"
	ReleaseMerge      = "merge"
	ReleasePush       = "push"
	ReleaseCI         = "ci"
	ReleaseDeploy     = "deploy"
	ReleaseSmoke      = "smoke"
	ReleaseReset      = "reset"
	ReleaseCompensate = "compensate" // create and check R in isolation
	ReleaseRevertFF   = "revert_ff"
	ReleaseRevertPush = "revert_push"
	ReleaseRestore    = "restore"
	ReleaseProbe      = "probe"

	ReleaseIntent    = "intent"
	ReleaseOK        = "ok"
	ReleaseFailed    = "failed"
	ReleaseUncertain = "uncertain"
)

// ReleaseBinding pins both the reviewed candidate and the independent target
// manifest. Neither digest is part of the key: changing one cannot buy a retry.
type ReleaseBinding struct {
	Project, Task, AttemptID, SHA, Role   string
	CandidateSHA256, TargetManifestSHA256 string
}

// StageKey is also the stable idempotency key for an external action. A result
// has its own immutable slot, regardless of whether it succeeded or failed.
func (b ReleaseBinding) StageKey(stage string) string {
	key := fmt.Sprintf("%q:%q:%q:%q:%q", b.Project, b.Task, b.AttemptID, b.SHA, stage)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func (b ReleaseBinding) ResultKey(stage string) string { return b.StageKey(stage) + ":result" }

type ReleaseHeads struct{ Local, Remote, Deployed string }

// Evidence is digest-only; LogSHA256 addresses the private log, never its path.
type ReleaseEvidence struct {
	Outcome                                               string
	Observed                                              ReleaseHeads `json:",omitzero"`
	EvidenceSHA256, FailureCode, FailureDigest, LogSHA256 string       `json:",omitempty"`
	RollbackCommit                                        string       `json:",omitempty"`
	TreeEqual                                             bool         `json:",omitzero"`
}

// ReleaseStep is a value-only fact. Only accepted carries the complete input
// to Green. It has no final proof ID, timestamp or external success receipts.
type ReleaseStep struct {
	ID, Stage, Prior string
	At               int64
	ReleaseBinding
	Candidate Proof `json:",omitzero"`
	Expected  ReleaseHeads
	ReleaseEvidence
}

func NewReleaseCandidate(t Task, p Proof, targetManifestSHA256 string, at int64) ReleaseStep {
	// Proof contains only scalar fields; use the same stable, omitting wire
	// representation as the event writer, including all optional review links.
	raw, _ := json.Marshal(p)
	b := ReleaseBinding{Project: t.Project, Task: p.Task, AttemptID: p.AttemptID, SHA: p.SHA, Role: t.Role,
		CandidateSHA256: fmt.Sprintf("%x", sha256.Sum256(raw)), TargetManifestSHA256: targetManifestSHA256}
	return ReleaseStep{ID: b.StageKey(ReleaseAccepted), ReleaseBinding: b, Stage: ReleaseAccepted, At: at,
		Candidate: p, Expected: ReleaseHeads{p.Main, p.Main, p.Base}, ReleaseEvidence: ReleaseEvidence{Outcome: ReleaseAccepted}}
}

func (s State) LastReleaseStep(project string) ReleaseStep {
	var last ReleaseStep
	for _, v := range s.ReleaseSteps {
		if v.Project == project && v.At > last.At {
			last = v
		}
	}
	return last
}

// StateName distinguishes a durable intent from the observed state it seeks.
func (v ReleaseStep) StateName() string {
	switch v.Outcome {
	case ReleaseAccepted:
		return ReleaseAccepted
	case ReleaseIntent:
		switch v.Stage {
		case ReleaseMerge:
			return "merging"
		case ReleasePush:
			return "pushing"
		}
		return v.Stage
	case ReleaseOK:
		switch v.Stage {
		case ReleaseMerge:
			return "merged"
		case ReleasePush:
			return "pushed"
		case ReleaseSmoke:
			return "verified"
		case ReleaseProbe:
			return "restored"
		}
		return v.Stage
	default:
		return v.Outcome
	}
}

func (v ReleaseStep) Intent(stage string, at int64) ReleaseStep {
	heads := v.Observed
	if v.Stage == ReleaseAccepted {
		heads = v.Expected
	}
	return ReleaseStep{ID: v.StageKey(stage), ReleaseBinding: v.ReleaseBinding, Stage: stage, Prior: v.StateName(),
		At: at, Expected: heads, ReleaseEvidence: ReleaseEvidence{Outcome: ReleaseIntent}}
}

func (v ReleaseStep) Result(e ReleaseEvidence, at int64) ReleaseStep {
	return ReleaseStep{ID: v.ResultKey(v.Stage), ReleaseBinding: v.ReleaseBinding, Stage: v.Stage, Prior: v.StateName(),
		At: at, Expected: v.Expected, ReleaseEvidence: e}
}

// PutReleaseStep reports validation errors to a transaction callback. The
// caller must still wait for Change to commit before performing any action.
func (x *Tx) PutReleaseStep(v ReleaseStep) error {
	x.Put(v)
	if x.invalid {
		return ErrDenied
	}
	return nil
}

var releaseID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)

func releaseSHA(v string) bool {
	return len(v) == 40 && strings.Trim(v, "0123456789abcdef") == "" && strings.Trim(v, "0") != ""
}

func releaseDigest(v string) bool { return validBookHash(v) && strings.Trim(v, "0") != "" }

func validCandidate(v ReleaseStep) bool {
	p := v.Candidate
	if v != NewReleaseCandidate(Task{Project: v.Project, Role: v.Role}, p, v.TargetManifestSHA256, v.At) ||
		!releaseDigest(v.TargetManifestSHA256) || !releaseSHA(p.SHA) || !releaseSHA(p.Main) ||
		!releaseSHA(p.Base) || p.SHA == p.Main || p.SHA == p.Base || p.Branch != "main" && p.Branch != "master" ||
		p.ID != "" || p.At != 0 || p.Hygiene != p.SHA || p.Files < 1 || p.L2Skipped || p.Worker == "" || p.L1 == "" || p.L2 == "" ||
		p.Merge != "" || p.Push != "" || p.CI != "" || p.Deploy != "" || p.Smoke != "" || p.Failed != "" ||
		p.Rollback != "" || p.RollbackCommit != "" || p.FailureDigest != "" {
		return false
	}
	for _, id := range []string{v.Project, p.Task, p.AttemptID} {
		if !releaseID.MatchString(id) || Sensitive(id) {
			return false
		}
	}
	for _, sha := range []string{p.ReviewedSHA, p.RebasedFrom, p.RebasedReplayBase, p.SimplifiedFrom} {
		if sha != "" && !releaseSHA(sha) {
			return false
		}
	}
	for _, digest := range []string{p.ManifestSHA256, p.DiffSHA256, p.SimplifyDiffSHA256} {
		if digest != "" && !releaseDigest(digest) {
			return false
		}
	}
	return v.Role == "release" && p.Main == p.Base || v.Role == "recovery" && p.Main != p.Base
}

// Check the identity of the immutable input receipts against the persisted
// predecessor, not just the callback's mutable State. release.Green enforces
// the full ordered review, seat and transformation policy before each intent.
func boundReleaseCandidate(s State, v ReleaseStep) bool {
	p, t := v.Candidate, s.Tasks[v.Task]
	project := s.Projects[v.Project]
	if t.ID != v.Task || t.Project != v.Project || t.SHA != v.SHA || t.Role != v.Role || t.FastTrack != p.FastTrack || t.Status != "releasing" ||
		project.ID != v.Project || !project.Push || project.Base != "" && project.Base != p.Branch ||
		t.Request != "" && s.Requests[t.Request].Project != v.Project || ResolveReviewPolicy(t).RequireSpecCritic != (p.L2Spec != "") ||
		t.Stage3Required && !t.FastTrack && t.SpecReviewID == "" {
		return false
	}
	if sr := s.SpecReviews[t.SpecReviewID]; t.SpecReviewID != "" && (sr.Project != v.Project || p.ManifestSHA256 == "" || sr.ManifestSHA256 != p.ManifestSHA256) {
		return false
	}
	reviewed := cmp.Or(p.SimplifiedFrom, p.ReviewedSHA, p.SHA)
	bound := func(id, role, sha string) bool {
		r := s.Runs[id]
		return releaseID.MatchString(id) && !Sensitive(id) && r.ID == id && r.Task == p.Task && r.Role == role && r.SHA == sha &&
			r.AttemptID == p.AttemptID && r.ManifestSHA256 == p.ManifestSHA256 && r.Status == "ok" && r.Exit == 0 && r.Start > 0 && r.End >= r.Start && r.End <= v.At
	}
	if !bound(p.Worker, "worker", reviewed) || s.Runs[p.Worker].Verdict != "DONE" || !bound(p.L2, "critic", reviewed) {
		return false
	}
	for _, ref := range []struct{ id, role, sha string }{
		{p.L2Spec, "spec_critic", reviewed}, {p.Arbiter, "arbiter", reviewed}, {p.SpecArbiter, "arbiter", reviewed},
		{p.SimplifyFinder, "simplify_finder", reviewed}, {p.SimplifyApply, "simplify_apply", cmp.Or(p.ReviewedSHA, p.SHA)},
		{p.SimplifyCheck, "simplify_check", cmp.Or(p.ReviewedSHA, p.SHA)},
	} {
		if ref.id != "" && !bound(ref.id, ref.role, ref.sha) {
			return false
		}
	}
	for _, group := range []struct{ ids, sha string }{{p.L1, reviewed}, {p.SimplifyL1, cmp.Or(p.ReviewedSHA, p.SHA)}, {p.RebaseL1, p.SHA}} {
		if group.ids == "" {
			continue
		}
		if strings.Count(group.ids, ",")+1 != p.Files {
			return false
		}
		for id := range strings.SplitSeq(group.ids, ",") {
			check := s.Checks[id]
			if !bound(id, "check", group.sha) || s.Runs[id].Verdict != "DONE" || check.ID != id || check.Run != id || check.SHA != group.sha ||
				check.Passed <= 0 || check.Failed != 0 || check.Exit != 0 || check.Failure != "" {
				return false
			}
		}
	}
	return true
}

// Only an observed, *definite* failure can open a compensation branch.
// Unresolved sends, CI failures and second failures remain frozen.
func (v ReleaseStep) nextStage() string {
	if v.Outcome == ReleaseAccepted {
		return ReleaseMerge
	}
	if v.Outcome == ReleaseFailed && v.Role == "release" {
		if v.Stage == ReleasePush && v.FailureCode == "RELEASE_NOT_PUSHED" && v.Observed == v.Expected {
			return ReleaseReset
		}
		if (v.Stage == ReleaseDeploy || v.Stage == ReleaseSmoke) && v.FailureCode != "RELEASE_RED_STOP" &&
			v.Observed.Local == v.SHA && v.Observed.Remote == v.SHA && (v.Observed.Deployed == v.Expected.Deployed || v.Observed.Deployed == v.SHA) {
			return ReleaseCompensate
		}
	}
	if v.Outcome != ReleaseOK {
		return ""
	}
	switch v.Stage {
	case ReleaseMerge:
		return ReleasePush
	case ReleasePush:
		return ReleaseCI
	case ReleaseCI:
		return ReleaseDeploy
	case ReleaseDeploy:
		return ReleaseSmoke
	case ReleaseCompensate:
		return ReleaseRevertFF
	case ReleaseRevertFF:
		return ReleaseRevertPush
	case ReleaseRevertPush:
		return ReleaseRestore
	case ReleaseRestore:
		return ReleaseProbe
	}
	return ""
}

func validReleaseResult(s State, v ReleaseStep) bool {
	if !releaseDigest(v.EvidenceSHA256) {
		return false
	}
	for _, head := range []string{v.Observed.Local, v.Observed.Remote, v.Observed.Deployed} {
		if !releaseSHA(head) && !(v.Outcome == ReleaseUncertain && head == "") {
			return false
		}
	}
	if v.Outcome != ReleaseOK {
		if v.TreeEqual || v.RollbackCommit != "" || v.LogSHA256 != "" && !releaseDigest(v.LogSHA256) {
			return false
		}
		if v.Outcome == ReleaseUncertain {
			return v.FailureCode == "RELEASE_UNCERTAIN" && v.FailureDigest == ""
		}
		if (v.Stage == ReleaseDeploy || v.Stage == ReleaseSmoke) && v.LogSHA256 == "" {
			return false
		}
		return v.Outcome == ReleaseFailed && releaseDigest(v.FailureDigest) &&
			(v.FailureCode == "RELEASE_"+strings.ToUpper(v.Stage) || v.FailureCode == "RELEASE_RED_STOP" ||
				v.Stage == ReleasePush && v.FailureCode == "RELEASE_NOT_PUSHED" && v.Observed == v.Expected)
	}
	if v.FailureCode != "" || v.FailureDigest != "" || v.LogSHA256 != "" ||
		v.Stage != ReleaseCompensate && (v.RollbackCommit != "" || v.TreeEqual) {
		return false
	}
	want := v.Expected
	base := s.ReleaseSteps[v.StageKey(ReleaseAccepted)].Candidate.Base
	switch v.Stage {
	case ReleaseMerge:
		want.Local = v.SHA
	case ReleasePush:
		want.Remote = v.SHA
	case ReleaseDeploy:
		want.Deployed = v.SHA
	case ReleaseReset:
		want.Local = want.Remote
	case ReleaseCompensate:
		if !releaseSHA(v.RollbackCommit) || v.RollbackCommit == base || v.RollbackCommit == v.SHA || !v.TreeEqual {
			return false
		}
	case ReleaseRevertFF:
		want.Local = s.ReleaseSteps[v.ResultKey(ReleaseCompensate)].RollbackCommit
	case ReleaseRevertPush:
		want.Remote = want.Local
	case ReleaseRestore:
		want.Deployed = base
	case ReleaseCI, ReleaseSmoke, ReleaseProbe:
		// Read-only checks must attest all three unchanged heads.
	default:
		return false
	}
	return v.Observed == want
}

func validReleaseTransition(s State, last, v ReleaseStep) bool {
	if v.At <= last.At || v.ID == "" || s.ReleaseSteps[v.ID].ID != "" {
		return false
	}
	if v.Stage == ReleaseAccepted {
		if !validCandidate(v) {
			return false
		}
		if v.Role == "recovery" {
			return last.Stage == ReleaseProbe && last.Outcome == ReleaseOK && v.Expected == last.Observed
		}
		return last.ID == "" || last.Stage == ReleaseSmoke && last.Outcome == ReleaseOK && v.Expected == last.Observed
	}
	if last.ID == "" || last.ReleaseBinding != v.ReleaseBinding {
		return false
	}
	if v.Outcome == ReleaseIntent {
		return v.Stage != "" && v.Stage == last.nextStage() && v == last.Intent(v.Stage, v.At)
	}
	return last.Outcome == ReleaseIntent && v == last.Result(v.ReleaseEvidence, v.At) && validReleaseResult(s, v)
}

func validReleaseStep(s State, v ReleaseStep) bool {
	last := s.LastReleaseStep(v.Project)
	if v.At <= s.Last || !validReleaseTransition(s, last, v) {
		return false
	}
	if v.Outcome != ReleaseAccepted && v.Outcome != ReleaseIntent {
		return true // keep observations even after authority is lost
	}
	candidate := v
	if v.Outcome == ReleaseIntent {
		candidate = s.ReleaseSteps[v.StageKey(ReleaseAccepted)]
	}
	if !boundReleaseCandidate(s, candidate) {
		return false
	}
	var previous Proof
	for _, p := range s.Proofs {
		if p.Task == v.Task {
			return false
		}
		if p.Task == last.Task && p.SHA == last.SHA && p.AttemptID == last.AttemptID {
			previous = p
		}
	}
	if v.Stage == ReleaseAccepted && last.ID != "" {
		if previous.ID == "" {
			return false // Record still owes the project its final immutable proof
		}
		if v.Role == "recovery" {
			return s.Tasks[v.Task].Parent == last.Task && previous.RollbackCommit == v.Expected.Local && previous.Rollback == v.Expected.Deployed
		}
	}
	return true
}

// Cold opens use the snapshot, not the entire event stream. Walk the retained
// semantic marks in order without applying today's enrollment to old receipts.
func validReleaseProjection(s State) bool {
	if len(s.ReleaseSteps) == 0 {
		return true
	}
	prefix := State{ReleaseSteps: make(map[string]ReleaseStep, len(s.ReleaseSteps))}
	last := make(map[string]ReleaseStep)
	for _, m := range s.History {
		if v, ok := s.ReleaseSteps[m.ID]; ok {
			if v.ID != m.ID || v.At != m.At || !validReleaseTransition(prefix, last[v.Project], v) {
				return false
			}
			prefix.ReleaseSteps[m.ID], last[v.Project] = v, v
		}
	}
	return len(prefix.ReleaseSteps) == len(s.ReleaseSteps)
}

// ReleaseProof reconstructs only witnessed fields, never a provisional P….
// The final writer supplies ID and At once, in the same transaction as Record.
func (s State) ReleaseProof(b ReleaseBinding) (Proof, error) {
	root := s.ReleaseSteps[b.StageKey(ReleaseAccepted)]
	if root.ID == "" || root.ReleaseBinding != b {
		return Proof{}, ErrDenied
	}
	// A failed push or deployment can still owe a reset or compensation.
	// Finalizing early would consume the immutable proof slot before its probe.
	if last := s.LastReleaseStep(b.Project); last.ReleaseBinding == b &&
		(last.nextStage() != "" || last.Outcome == ReleaseIntent || last.Outcome == ReleaseUncertain) {
		return Proof{}, ErrDenied
	}
	p := root.Candidate
	for _, stage := range []struct {
		name  string
		field *string
	}{
		{ReleaseMerge, &p.Merge}, {ReleasePush, &p.Push}, {ReleaseCI, &p.CI}, {ReleaseDeploy, &p.Deploy}, {ReleaseSmoke, &p.Smoke},
	} {
		v := s.ReleaseSteps[b.ResultKey(stage.name)]
		if v.ReleaseBinding != b {
			return Proof{}, ErrDenied
		}
		switch v.Outcome {
		case ReleaseOK:
			*stage.field = p.SHA
		case ReleaseFailed:
			p.Failed, p.FailureDigest = stage.name, v.FailureDigest
			if probe := s.ReleaseSteps[b.ResultKey(ReleaseProbe)]; probe.Outcome == ReleaseOK {
				p.Rollback, p.RollbackCommit = probe.Observed.Deployed, probe.Observed.Remote
			}
			return p, nil
		default:
			return Proof{}, ErrDenied
		}
	}
	return p, nil
}

func validReleaseProofSnapshot(s State) bool {
	for id, p := range s.Proofs {
		if p.FailureDigest == "" && p.RollbackCommit == "" {
			continue
		}
		bound := false
		for _, v := range s.ReleaseSteps {
			if v.Stage != ReleaseAccepted || v.Task != p.Task {
				continue
			}
			bound = true
			var last ReleaseStep
			for _, step := range s.ReleaseSteps {
				if step.ReleaseBinding == v.ReleaseBinding && step.At > last.At {
					last = step
				}
			}
			if last.ID == "" || p.At <= last.At || p.ID != id || id == "" ||
				last.Outcome != ReleaseOK && last.Outcome != ReleaseFailed || last.nextStage() != "" ||
				p.RollbackCommit != "" && (last.Stage != ReleaseProbe || last.Outcome != ReleaseOK) {
				return false
			}
			want, err := s.ReleaseProof(v.ReleaseBinding)
			want.ID, want.At = id, p.At
			if err != nil || p != want {
				return false
			}
		}
		if !bound {
			return false
		}
	}
	return true
}

func validReleaseProofs(s State, proofs map[string]Proof, at int64) bool {
	for id, p := range proofs {
		if _, exists := s.Proofs[id]; exists && len(s.ReleaseSteps) > 0 {
			return false
		}
		// Keep historical and local-only proofs on the original read path.
		bound := false
		for _, v := range s.ReleaseSteps {
			if v.Stage != ReleaseAccepted || v.Task != p.Task {
				continue
			}
			bound = true
			last := s.LastReleaseStep(v.Project)
			if last.ReleaseBinding != v.ReleaseBinding || p.At <= last.At || at != 0 && p.At != at || p.ID != id || id == "" {
				return false
			}
			for _, old := range s.Proofs {
				if old.Task == p.Task {
					return false
				}
			}
			for k, other := range proofs {
				if k != id && other.Task == p.Task {
					return false
				}
			}
			want, err := s.ReleaseProof(v.ReleaseBinding)
			want.ID, want.At = id, p.At
			if err != nil || p != want {
				return false
			}
		}
		if !bound && (p.FailureDigest != "" || p.RollbackCommit != "") {
			return false
		}
	}
	return true
}
