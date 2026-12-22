package release

import (
	"df3/internal/book"
	"strings"
	"testing"
)

func TestArbitrationEvidenceBranches(t *testing.T) {
	for _, direct := range []string{"L2A", "L2B", "neither"} {
		t.Run("direct_approval_"+direct, func(t *testing.T) {
			s, p := seedArbitratedState(t)
			if direct != "neither" {
				c := s.Runs[direct]
				c.Verdict = "APPROVE"
				s.Runs[direct] = c
				// Leave the unlinked arbiter in Runs. Only proof edges count.
				if direct == p.L2Spec {
					p.SpecArbiter = ""
				} else {
					p.Arbiter = ""
				}
			}
			for _, id := range []string{p.SpecArbiter, p.Arbiter} {
				if id != "" {
					a := s.Runs[id]
					a.Start = s.Runs[a.ArbiterTargetRunID].End // equality is legal
					s.Runs[id] = a
				}
			}
			s.Proofs = map[string]book.Proof{p.ID: p}
			rows := ArbitrationEvidence(s)
			if len(rows) != 1 || rows[0].ProofID != p.ID || rows[0].ProofAt != p.At || rows[0].SharedCriticFamily ||
				rows[0].SHA != p.SHA || rows[0].ReviewSHA != p.SHA || rows[0].ManifestSHA256 != p.ManifestSHA256 ||
				rows[0].AttemptSHA256 != arbitrationDigest(p.AttemptID) {
				t.Fatalf("wrong proof binding: %+v", rows)
			}
			runs := rows[0].Runs
			i := 0
			for _, id := range []string{p.Worker, p.L1, p.L2Spec, p.SpecArbiter, p.L2, p.Arbiter} {
				if id == "" {
					continue
				}
				want := s.Runs[id]
				if i >= len(runs) || runs[i].RunID != arbitrationID(id) || runs[i].Role != want.Role || runs[i].Family != want.Family ||
					runs[i].Verdict != want.Verdict || runs[i].Start != want.Start || runs[i].End != want.End ||
					diffSHA256.MatchString(runs[i].DisagreementSHA256) != (want.Verdict == "DEADLOCK") {
					t.Fatalf("wrong matrix entry for %s: %+v", id, runs)
				}
				if want.Role == "arbiter" && (runs[i].TargetRunID != runs[i-1].RunID || runs[i-1].Verdict != "DEADLOCK") {
					t.Fatalf("unlinked target: %+v", runs)
				}
				i++
			}
			if len(runs) != i {
				t.Fatalf("included an unlinked run: %+v", runs)
			}
			if direct != "neither" {
				c := s.Runs[direct]
				c.Verdict = "REQUEST_CHANGES"
				s.Runs[direct] = c
				if Green(s, p) || len(ArbitrationEvidence(s)) != 0 {
					t.Fatal("arbiter approval masked a sibling rework request")
				}
			}
		})
	}
}

func TestArbitrationEvidenceRejectsInvalidReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		change   func(*book.Run)
	}{
		{"worker family", "ARB_A", func(r *book.Run) { r.Provider, r.Family, r.Model = "agy", "google", "gemini-4-neon" }},
		{"target family", "ARB_B", func(r *book.Run) { r.Provider, r.Family, r.Model = "codex", "openai", "gpt-6.3-astra" }},
		{"starts before target ends", "ARB_A", func(r *book.Run) { r.Start = 1309 }},
		{"after proof", "ARB_B", func(r *book.Run) { r.End = 1401 }},
		{"wrong target", "ARB_B", func(r *book.Run) { r.ArbiterTargetRunID = "L2A" }},
		{"missing target", "ARB_A", func(r *book.Run) { r.ArbiterTargetRunID = "" }},
		{"other SHA", "ARB_A", func(r *book.Run) { r.SHA = strings.Repeat("b", 40) }},
		{"other attempt", "ARB_B", func(r *book.Run) { r.AttemptID = "att-other" }},
		{"other manifest", "ARB_A", func(r *book.Run) { r.ManifestSHA256 = strings.Repeat("d", 64) }},
		{"unapproved arbiter", "ARB_B", func(r *book.Run) { r.Verdict = "REQUEST_CHANGES" }},
		{"ordinary rework", "L2A", func(r *book.Run) { r.Verdict = "REQUEST_CHANGES" }},
		{"ordinary approval", "L2B", func(r *book.Run) { r.Verdict = "APPROVE" }},
		{"failed L1", "C1", func(r *book.Run) { r.Exit = 1 }},
		{"review before L1", "L2A", func(r *book.Run) { r.Start = 1199 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p := seedArbitratedState(t)
			r := s.Runs[tc.id]
			tc.change(&r)
			s.Runs[tc.id] = r
			s.Proofs = map[string]book.Proof{p.ID: p}
			if Green(s, p) || len(ArbitrationEvidence(s)) != 0 {
				t.Fatal("invalid receipt produced an approval")
			}
		})
	}
	s, p := seedArbitratedState(t)
	for _, id := range []string{"", p.Arbiter} {
		p.SpecArbiter = id
		s.Proofs = map[string]book.Proof{p.ID: p}
		if len(ArbitrationEvidence(s)) != 0 {
			t.Fatal("dual deadlock accepted without two distinct arbiters")
		}
	}
}

func TestArbitrationEvidenceGreenIsNecessaryNotSufficient(t *testing.T) {
	for _, scenario := range []string{"ordinary approval", "shared family", "legacy target exception", "unrecorded time", "malformed manifest"} {
		t.Run(scenario, func(t *testing.T) {
			s, p := seedArbitratedState(t)
			switch scenario {
			case "ordinary approval":
				s, p = seedDualState(t)
			case "shared family":
				c, other := s.Runs[p.L2Spec], s.Runs[p.L2]
				c.Provider, c.Family, c.Model = other.Provider, other.Family, other.Model
				s.Runs[c.ID], p.SharedCriticFamily = c, true
			case "legacy target exception":
				task := s.Tasks[p.Task]
				task.Stage3Required, p.AttemptID = false, ""
				s.Tasks[p.Task] = task
				for id, r := range s.Runs {
					r.AttemptID = ""
					if id == p.Arbiter {
						r.ArbiterTargetRunID = ""
					}
					s.Runs[id] = r
				}
			case "unrecorded time":
				p.At = 0
			case "malformed manifest":
				sr := s.SpecReviews["SR1"]
				p.ManifestSHA256 = "not-a-digest"
				sr.ManifestSHA256 = p.ManifestSHA256
				s.SpecReviews[sr.ID] = sr
				for id, r := range s.Runs {
					r.ManifestSHA256 = p.ManifestSHA256
					s.Runs[id] = r
				}
			}
			s.Proofs = map[string]book.Proof{p.ID: p}
			if !Green(s, p) || len(ArbitrationEvidence(s)) != 0 {
				t.Fatal("Book validity and milestone evidence must remain distinct")
			}
		})
	}
}

func TestArbitrationEvidenceOriginalReviewAndDigest(t *testing.T) {
	s, p := seedSimplifiedState(t, true)
	if len(ArbitrationEvidence(s)) != 0 {
		t.Fatal("runs alone are not a proof")
	}
	other := p
	other.ID = "P2"
	s.Proofs = map[string]book.Proof{other.ID: other, p.ID: p}
	rows := ArbitrationEvidence(s)
	if len(rows) != 2 || rows[0].ProofID != p.ID || rows[1].ProofID != other.ID || rows[0].ReviewSHA != p.SimplifiedFrom ||
		rows[0].SHA != p.SHA || len(rows[0].Runs) != 7 || rows[0].Runs[2].Role != "check" {
		t.Fatalf("lost original L1/review lineage or proof order: %+v", rows)
	}
	c := s.Runs[p.L2Spec]
	c.Error = "scope of the disputed requirement"
	s.Runs[c.ID] = c
	updated := ArbitrationEvidence(s)[0]
	if rows[0].Runs[3].DisagreementSHA256 == updated.Runs[3].DisagreementSHA256 || rows[0].Runs[5] != updated.Runs[5] {
		t.Fatal("disagreement digest was not bound to the specific critic evidence")
	}
}
