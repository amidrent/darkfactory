package release

import (
	"cmp"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/fault"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ArbitrationProof describes the original review, even when Simplify or a
// rebase subsequently changed the accepted SHA. The enclosing Book verification
// supplies the chain head; no task text, paths or raw receipts belong here.
type ArbitrationProof struct {
	ProofID            string           `json:"proof_id"`
	ProofAt            int64            `json:"proof_at_ms"`
	SHA                string           `json:"sha"`
	ReviewSHA          string           `json:"review_sha"`
	AttemptSHA256      string           `json:"attempt_sha256"`
	ManifestSHA256     string           `json:"manifest_sha256"`
	SharedCriticFamily bool             `json:"shared_critic_family"`
	Runs               []ArbitrationRun `json:"runs"`
}

// ArbitrationRun is an allowlisted matrix entry, never a serialized book.Run.
type ArbitrationRun struct {
	RunID              string `json:"run_id"`
	Role               string `json:"role"`
	Family             string `json:"family,omitempty"`
	Verdict            string `json:"verdict"`
	Start              int64  `json:"start_ms"`
	End                int64  `json:"end_ms"`
	TargetRunID        string `json:"target_run_id,omitempty"`
	DisagreementSHA256 string `json:"disagreement_sha256,omitempty"`
}

func arbitrationDigest(text string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
}

// Green checks joins, not the spelling of IDs. Preserve controller-generated
// IDs and keep other references joinable without echoing arbitrary Book data.
var arbitrationControllerID = regexp.MustCompile(`^(P[1-9][0-9]{0,18}|df-[a-z2-7]{26})$`)

func arbitrationID(id string) string {
	if arbitrationControllerID.MatchString(id) {
		return id
	}
	return "sha256:" + arbitrationDigest(id)
}

func arbitrationRun(r book.Run) ArbitrationRun {
	row := ArbitrationRun{RunID: arbitrationID(r.ID), Role: r.Role, Verdict: r.Verdict, Start: r.Start, End: r.End}
	if r.Role != "check" { // Only agent families are validated against the seat registry.
		row.Family = r.Family
	}
	if r.Role == "arbiter" {
		row.TargetRunID = arbitrationID(r.ArbiterTargetRunID)
	}
	if r.Verdict == "DEADLOCK" {
		// A finding is optional. Bind even a bare verdict to its critic and SHA.
		row.DisagreementSHA256 = arbitrationDigest(strings.Join([]string{
			r.SHA, row.RunID, r.Role, r.Verdict, fault.Summary(r.Error, 600),
		}, "\n"))
	}
	return row
}

// ArbitrationEvidence projects only recorded, independently approved dual
// reviews. Green validates L1, both branches (including distinct, targeted
// arbiters), lineage, seats and time order. A legacy or shared-family proof
// may be green but cannot demonstrate third-family arbitration for M1.
func ArbitrationEvidence(s book.State) []ArbitrationProof {
	rows := make([]ArbitrationProof, 0)
	for id, p := range s.Proofs {
		if p.L2Spec == "" || p.SharedCriticFamily || (p.Arbiter == "" && p.SpecArbiter == "") {
			continue
		}
		t := s.Tasks[p.Task]
		if id == "" || id != p.ID || p.At <= 0 || t.ID != p.Task || !t.Stage3Required || t.FastTrack || p.FastTrack ||
			strings.TrimSpace(p.AttemptID) == "" || !diffSHA256.MatchString(p.ManifestSHA256) ||
			strings.Trim(p.ManifestSHA256, "0") == "" || !Green(s, p) {
			continue
		}
		row := ArbitrationProof{
			ProofID: arbitrationID(id), ProofAt: p.At, SHA: p.SHA, ReviewSHA: s.Runs[p.Worker].SHA,
			AttemptSHA256: arbitrationDigest(p.AttemptID), ManifestSHA256: p.ManifestSHA256,
			SharedCriticFamily: p.SharedCriticFamily,
			Runs:               []ArbitrationRun{arbitrationRun(s.Runs[p.Worker])},
		}
		for checkID := range strings.SplitSeq(p.L1, ",") {
			row.Runs = append(row.Runs, arbitrationRun(s.Runs[checkID]))
		}
		for _, runID := range []string{p.L2Spec, p.SpecArbiter, p.L2, p.Arbiter} {
			if runID != "" {
				row.Runs = append(row.Runs, arbitrationRun(s.Runs[runID]))
			}
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b ArbitrationProof) int { return cmp.Compare(a.ProofID, b.ProofID) })
	return rows
}
