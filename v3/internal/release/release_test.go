package release

import (
	"df3/internal/book"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const publishingProject = "agent-catalog"

func seedDualState(t *testing.T) (book.State, book.Proof) {
	t.Helper()
	sha := strings.Repeat("a", 40)
	mainSHA := strings.Repeat("b", 40)
	manifest := strings.Repeat("c", 64)
	att := "att-01"

	s := book.State{
		Projects: map[string]book.Project{
			publishingProject: {ID: publishingProject, Name: "Catalog", Push: true, Slots: 2},
		},
		SpecReviews: map[string]book.SpecReview{
			"SR1": {
				ID:             "SR1",
				Project:        publishingProject,
				CaseID:         "case-1",
				Round:          1,
				SpecPath:       "docs/spec.md",
				Profile:        book.ProfileFeature,
				ManifestSHA256: manifest,
				Status:         "pass",
				OpenFindings:   0,
				At:             100,
			},
		},
		Tasks: map[string]book.Task{
			"T01": {
				ID:                "T01",
				Request:           "R1",
				Project:           publishingProject,
				Profile:           book.ProfileFeature,
				Role:              "release",
				Status:            "releasing",
				SHA:               sha,
				Release:           "unverified",
				Stage3Required:    true,
				RequireSpecReview: true,
				SpecPath:          "docs/spec.md",
				SpecReviewID:      "SR1",
			},
		},
		Runs: map[string]book.Run{
			"W1": {
				ID: "W1", Task: "T01", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
				Status: "ok", Verdict: "DONE", SHA: sha, Start: 1000, End: 1100,
				AttemptID: att, ManifestSHA256: manifest,
			},
			"C1": {
				ID: "C1", Task: "T01", Role: "check", Provider: "local", Model: "go",
				Status: "ok", Verdict: "DONE", SHA: sha, Start: 1100, End: 1200,
				AttemptID: att, ManifestSHA256: manifest,
			},
			"L2B": {
				ID: "L2B", Task: "T01", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Status: "ok", Verdict: "APPROVE", SHA: sha, Start: 1200, End: 1300,
				AttemptID: att, ManifestSHA256: manifest,
			},
			"L2A": {
				ID: "L2A", Task: "T01", Role: "spec_critic", Provider: "devin", Family: "devin", Model: "swe-2.1",
				Status: "ok", Verdict: "APPROVE", SHA: sha, Start: 1205, End: 1310,
				AttemptID: att, ManifestSHA256: manifest,
			},
		},
		Checks: map[string]book.Check{
			"C1": {ID: "C1", Run: "C1", Path: "l1_cmd", SHA: sha, Passed: 1, Failed: 0, Exit: 0},
		},
	}
	p := book.Proof{
		ID:             "P1",
		Task:           "T01",
		Branch:         "main",
		Main:           mainSHA,
		Base:           mainSHA,
		SHA:            sha,
		Worker:         "W1",
		L1:             "C1",
		L2:             "L2B",
		L2Spec:         "L2A",
		Hygiene:        sha,
		Files:          1,
		At:             1400,
		AttemptID:      att,
		ManifestSHA256: manifest,
	}
	return s, p
}

func TestGreenDualReviewBindingAndRejections(t *testing.T) {
	s, p := seedDualState(t)
	if !Green(s, p) {
		t.Fatalf("expected valid dual-review proof to be green")
	}

	// Missing AttemptID on post-cutover task MUST fail.
	pNoAtt := p
	pNoAtt.AttemptID = ""
	if Green(s, pNoAtt) {
		t.Fatalf("expected missing AttemptID on post-cutover proof to be rejected")
	}

	// Cross-attempt L1 check (same SHA, different AttemptID) MUST fail.
	sBadCheck := s
	sBadCheck.Runs = make(map[string]book.Run, len(s.Runs))
	for k, v := range s.Runs {
		sBadCheck.Runs[k] = v
	}
	c1 := sBadCheck.Runs["C1"]
	c1.AttemptID = "att-old"
	sBadCheck.Runs["C1"] = c1
	if Green(sBadCheck, p) {
		t.Fatalf("expected cross-attempt L1 check to be rejected")
	}

	// Cross-attempt L2Spec MUST fail.
	sBadSpecAtt := s
	sBadSpecAtt.Runs = make(map[string]book.Run, len(s.Runs))
	for k, v := range s.Runs {
		sBadSpecAtt.Runs[k] = v
	}
	l2a := sBadSpecAtt.Runs["L2A"]
	l2a.AttemptID = "att-old"
	sBadSpecAtt.Runs["L2A"] = l2a
	if Green(sBadSpecAtt, p) {
		t.Fatalf("expected cross-attempt L2Spec to be rejected")
	}

	// ManifestSHA256 mismatch on proof or spec_critic MUST fail.
	pBadManifest := p
	pBadManifest.ManifestSHA256 = strings.Repeat("d", 64)
	if Green(s, pBadManifest) {
		t.Fatalf("expected mismatched Proof.ManifestSHA256 to be rejected")
	}
	sBadManifest := s
	sBadManifest.Runs = make(map[string]book.Run, len(s.Runs))
	for k, v := range s.Runs {
		sBadManifest.Runs[k] = v
	}
	l2a = sBadManifest.Runs["L2A"]
	l2a.ManifestSHA256 = strings.Repeat("e", 64)
	sBadManifest.Runs["L2A"] = l2a
	if Green(sBadManifest, p) {
		t.Fatalf("expected mismatched L2Spec.ManifestSHA256 to be rejected")
	}

	// Missing L2Spec when RequireSpecCritic is true MUST fail.
	pNoSpec := p
	pNoSpec.L2Spec = ""
	if Green(s, pNoSpec) {
		t.Fatalf("expected missing L2Spec on dual-review task to be rejected")
	}

	// Self-review on L2Spec (same family as worker) MUST fail.
	sSelfSpec := s
	sSelfSpec.Runs = make(map[string]book.Run, len(s.Runs))
	for k, v := range s.Runs {
		sSelfSpec.Runs[k] = v
	}
	l2a = sSelfSpec.Runs["L2A"]
	l2a.Provider, l2a.Family, l2a.Model = "agy", "google", "gemini-4-neon"
	sSelfSpec.Runs["L2A"] = l2a
	if Green(sSelfSpec, p) {
		t.Fatalf("expected self-review L2Spec (worker family) to be rejected")
	}

	// SharedCriticFamily must match (L2Spec.Family == L2.Family) exactly.
	pFalseShared := p
	pFalseShared.SharedCriticFamily = true
	if Green(s, pFalseShared) {
		t.Fatalf("expected SharedCriticFamily=true with distinct families to be rejected")
	}
	sSameFam := s
	sSameFam.Runs = make(map[string]book.Run, len(s.Runs))
	for k, v := range s.Runs {
		sSameFam.Runs[k] = v
	}
	l2a = sSameFam.Runs["L2A"]
	l2a.Provider, l2a.Family, l2a.Model = "codex", "openai", "gpt-6.3-astra"
	sSameFam.Runs["L2A"] = l2a
	if Green(sSameFam, p) {
		t.Fatalf("expected SharedCriticFamily=false when L2 and L2Spec share a family to be rejected")
	}
	pShared := p
	pShared.SharedCriticFamily = true
	if !Green(sSameFam, pShared) {
		t.Fatalf("expected SharedCriticFamily=true when L2 and L2Spec share one non-worker family to pass")
	}

	// Post-cutover L2Skipped MUST fail even on quick non-publish project.
	sSkip := s
	sSkip.Projects = map[string]book.Project{"demo": {ID: "demo", Push: false}}
	sSkip.Tasks = map[string]book.Task{"T01": {
		ID: "T01", Project: "demo", Profile: book.ProfileQuick, Role: "worker", SHA: p.SHA,
		Stage3Required: true, FastTrack: true,
	}}
	pSkip := p
	pSkip.L2Skipped = true
	pSkip.L2 = ""
	pSkip.L2Spec = ""
	pSkip.ManifestSHA256 = ""
	if Green(sSkip, pSkip) {
		t.Fatalf("expected post-cutover L2Skipped to be rejected")
	}
}

func seedArbitratedState(t *testing.T) (book.State, book.Proof) {
	t.Helper()
	s, p := seedDualState(t)
	sha := p.SHA
	att := p.AttemptID
	manifest := p.ManifestSHA256

	// Both 5B and 5A DEADLOCK -> each branch gets its own arbiter bound via ArbiterTargetRunID.
	c5b := s.Runs["L2B"]
	c5b.Verdict = "DEADLOCK"
	s.Runs["L2B"] = c5b
	c5a := s.Runs["L2A"]
	c5a.Verdict = "DEADLOCK"
	s.Runs["L2A"] = c5a

	s.Runs["ARB_B"] = book.Run{
		ID: "ARB_B", Task: "T01", Role: "arbiter", Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5",
		Status: "ok", Verdict: "APPROVE", SHA: sha, Start: 1320, End: 1350,
		AttemptID: att, ManifestSHA256: manifest, ArbiterTargetRunID: "L2B",
	}
	s.Runs["ARB_A"] = book.Run{
		ID: "ARB_A", Task: "T01", Role: "arbiter", Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5",
		Status: "ok", Verdict: "APPROVE", SHA: sha, Start: 1325, End: 1360,
		AttemptID: att, ManifestSHA256: manifest, ArbiterTargetRunID: "L2A",
	}
	p.Arbiter = "ARB_B"
	p.SpecArbiter = "ARB_A"
	return s, p
}

func TestGreenBranchSpecificArbiterTargetRunID(t *testing.T) {
	s, p := seedArbitratedState(t)
	if !Green(s, p) {
		t.Fatalf("expected valid dual-branch arbitration proof to be green")
	}

	// Reusing 5B's arbiter for 5A MUST fail.
	pReuse := p
	pReuse.SpecArbiter = "ARB_B"
	if Green(s, pReuse) {
		t.Fatalf("expected reusing 5B arbiter for 5A to be rejected")
	}

	// Swapping ArbiterTargetRunID across branches MUST fail.
	sSwap := s
	sSwap.Runs = make(map[string]book.Run, len(s.Runs))
	for k, v := range s.Runs {
		sSwap.Runs[k] = v
	}
	arbA := sSwap.Runs["ARB_A"]
	arbA.ArbiterTargetRunID = "L2B"
	sSwap.Runs["ARB_A"] = arbA
	if Green(sSwap, p) {
		t.Fatalf("expected SpecArbiter targeting 5B run to be rejected")
	}

	// Empty ArbiterTargetRunID on post-cutover proof MUST fail.
	sEmptyTarget := s
	sEmptyTarget.Runs = make(map[string]book.Run, len(s.Runs))
	for k, v := range s.Runs {
		sEmptyTarget.Runs[k] = v
	}
	arbB := sEmptyTarget.Runs["ARB_B"]
	arbB.ArbiterTargetRunID = ""
	sEmptyTarget.Runs["ARB_B"] = arbB
	if Green(sEmptyTarget, p) {
		t.Fatalf("expected empty ArbiterTargetRunID on post-cutover proof to be rejected")
	}
}

func TestGreenRejectsPartialRebase(t *testing.T) {
	s, p := seedDualState(t)
	for _, field := range []*string{&p.RebasedFrom, &p.RebasedReplayBase, &p.RebaseL1, &p.DiffSHA256} {
		*field = "unexpected"
		if Green(s, p) {
			t.Errorf("accepted partial rebase: %+v", p)
		}
		*field = ""
	}
}

// Keep the original review receipts and replay the same two checks in reverse
// path order on the new SHA. The second pass starts at the latest arbiter end.
func rebaseProof(s book.State, p book.Proof) book.Proof {
	p.ReviewedSHA, p.RebasedFrom, p.RebasedReplayBase = p.SHA, p.Main, p.Main
	p.Main, p.SHA = strings.Repeat("d", 40), strings.Repeat("e", 40)
	p.DiffSHA256, p.Hygiene = strings.Repeat("f", 64), p.SHA
	p.L1, p.RebaseL1, p.Files = "C1,C2", "R1,R2", 2
	task := s.Tasks[p.Task]
	task.SHA, task.AllowedPaths = p.SHA, []string{"src/b"}
	s.Tasks[p.Task] = task
	for _, c := range []struct {
		id, path, sha string
		start, end    int64
	}{
		{"C1", "unit", p.ReviewedSHA, 1100, 1150}, {"C2", "lint", p.ReviewedSHA, 1150, 1200},
		{"R1", "lint", p.SHA, 1360, 1380}, {"R2", "unit", p.SHA, 1380, 1400},
	} {
		r := s.Runs["C1"]
		r.ID, r.SHA, r.Start, r.End = c.id, c.sha, c.start, c.end
		s.Runs[r.ID] = r
		s.Checks[r.ID] = book.Check{ID: r.ID, Run: r.ID, SHA: r.SHA, Path: c.path, Passed: 1}
	}
	return p
}

func TestGreenRebasedReplayBases(t *testing.T) {
	s, p := seedDualState(t)
	p = rebaseProof(s, p)
	if p.RebasedReplayBase != p.RebasedFrom || !Green(s, p) {
		t.Fatal("ordinary diamond should replay from the original main")
	}
	p.RebasedReplayBase = strings.Repeat("c", 40)
	if !Green(s, p) {
		t.Fatal("dependency merge should allow a distinct replay base")
	}
	p.At = 0
	if !Green(s, p) {
		t.Fatal("provisional proof rejected")
	}
	task := s.Tasks[p.Task]
	task.AllowedPaths = nil
	s.Tasks[p.Task] = task
	if Green(s, p) {
		t.Fatal("rebased task without declared paths accepted")
	}
}

func TestGreenRebasedMetadataAndCheckList(t *testing.T) {
	s, p := seedDualState(t)
	p = rebaseProof(s, p)
	for name, change := range map[string]func(*book.Proof){
		"no review":      func(q *book.Proof) { q.ReviewedSHA = "" },
		"unchanged head": func(q *book.Proof) { q.ReviewedSHA = q.SHA },
		"unchanged base": func(q *book.Proof) { q.RebasedFrom = q.Main },
		"bad main":       func(q *book.Proof) { q.Main = "HEAD" },
		"bad original":   func(q *book.Proof) { q.RebasedFrom = strings.Repeat("z", 40) },
		"no replay base": func(q *book.Proof) { q.RebasedReplayBase = "" },
		"short digest":   func(q *book.Proof) { q.DiffSHA256 = q.SHA },
		"non-hex digest": func(q *book.Proof) { q.DiffSHA256 = strings.Repeat("g", 64) },
		"old hygiene":    func(q *book.Proof) { q.Hygiene = q.ReviewedSHA },
		"old checks":     func(q *book.Proof) { q.RebaseL1 = q.L1 },
		"missing checks": func(q *book.Proof) { q.RebaseL1 = "" },
		"incomplete":     func(q *book.Proof) { q.RebaseL1 = "R1" },
		"duplicate":      func(q *book.Proof) { q.RebaseL1 = "R1,R1" },
		"reversed":       func(q *book.Proof) { q.RebaseL1 = "R2,R1" },
		"early receipt":  func(q *book.Proof) { q.At-- },
	} {
		q := p
		change(&q)
		if Green(s, q) {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestGreenRebasedReviewBindings(t *testing.T) {
	s, p := seedArbitratedState(t)
	p = rebaseProof(s, p)
	if !Green(s, p) {
		t.Fatal("rebased dual arbitration rejected")
	}
	for id, r := range s.Runs {
		bad := r
		bad.SHA = p.SHA
		if r.Role == "check" && r.SHA == p.SHA {
			bad.SHA = p.ReviewedSHA
		}
		s.Runs[id] = bad
		if Green(s, p) {
			t.Errorf("wrong SHA accepted for %s", id)
		}
		s.Runs[id] = r
	}
	for _, id := range []string{p.L2, p.L2Spec, p.Arbiter, p.SpecArbiter} {
		r := s.Runs[id]
		bad := r
		bad.End = s.Runs["R1"].Start + 1
		s.Runs[id] = bad
		if Green(s, p) {
			t.Errorf("post-rebase checks started before %s finished", id)
		}
		s.Runs[id] = r
	}
}

func TestGreenRebasedCheckBinding(t *testing.T) {
	s, p := seedDualState(t)
	p = rebaseProof(s, p)
	for name, change := range map[string]func(*book.Run, *book.Check){
		"overlap":     func(r *book.Run, _ *book.Check) { r.Start-- },
		"other role":  func(r *book.Run, _ *book.Check) { r.Role = "worker" },
		"attempt":     func(r *book.Run, _ *book.Check) { r.AttemptID = "other" },
		"manifest":    func(r *book.Run, _ *book.Check) { r.ManifestSHA256 = "" },
		"old receipt": func(_ *book.Run, f *book.Check) { f.SHA = p.ReviewedSHA },
		"failed":      func(_ *book.Run, f *book.Check) { f.Failed++ },
		"wrong run":   func(_ *book.Run, f *book.Check) { f.Run = "C1" },
		"path drift":  func(_ *book.Run, f *book.Check) { f.Path = "other" },
		"repeat path": func(_ *book.Run, f *book.Check) { f.Path = "lint" },
	} {
		r, f := s.Runs["R2"], s.Checks["R2"]
		oldRun, oldCheck := r, f
		change(&r, &f)
		s.Runs["R2"], s.Checks["R2"] = r, f
		if Green(s, p) {
			t.Errorf("accepted %s", name)
		}
		s.Runs["R2"], s.Checks["R2"] = oldRun, oldCheck
	}
}

func TestGreenRebasedCannotSkipL2(t *testing.T) {
	s, p := seedDualState(t)
	s.Projects = map[string]book.Project{"demo": {ID: "demo"}}
	s.Tasks[p.Task] = book.Task{ID: p.Task, Project: "demo", Role: "worker", Profile: book.ProfileQuick, SHA: p.SHA}
	p.L2Skipped, p.L2, p.L2Spec = true, "", ""
	if !Green(s, p) {
		t.Fatal("expected legacy quick proof to allow a skip")
	}
	if Green(s, rebaseProof(s, p)) {
		t.Fatal("rebased proof must never skip L2")
	}
}

// Insert Simplify after both arbiters, before any rebase. Each phase starts
// exactly at the previous phase's end so a one-tick overlap must fail.
func seedSimplifiedState(t *testing.T, rebase bool) (book.State, book.Proof) {
	t.Helper()
	s, p := seedArbitratedState(t)
	original, target := p.SHA, strings.Repeat("7", 40)
	if rebase {
		p = rebaseProof(s, p)
		p.ReviewedSHA = target
	} else {
		p.SHA, p.Hygiene = target, target
	}
	p.SimplifiedFrom, p.SimplifyDiffSHA256 = original, strings.Repeat("8", 64)
	p.SimplifyFinder, p.SimplifyApply, p.SimplifyCheck = "find", "apply", "verify"
	task := s.Tasks[p.Task]
	task.SHA, task.Simplify, task.Simplification = p.SHA, true, "done"
	task.SimplificationAttempted, task.SimplifyApplyStarted = true, true
	task.SimplifiedFromSHA, task.SimplifyDiffSHA256 = original, p.SimplifyDiffSHA256
	task.SimplifyFinderRunID, task.SimplifyApplyRunID, task.SimplifyCheckRunID = "find", "apply", "verify"
	s.Tasks[p.Task] = task

	at := s.Runs[p.SpecArbiter].End
	add := func(template, id, role, verdict, sha string) {
		r := s.Runs[template]
		r.ID, r.Role, r.Verdict, r.SHA = id, role, verdict, sha
		r.Start, r.End = at, at+10
		at = r.End
		s.Runs[id] = r
	}
	add(p.L2, "find", "simplify_finder", "REQUEST_CHANGES", original)
	add(p.Worker, "apply", "simplify_apply", "DONE", target)
	ids := strings.Split(p.L1, ",")
	slices.Reverse(ids)
	for i, id := range ids {
		f := s.Checks[id]
		ids[i] = "S" + id
		f.ID, f.Run, f.SHA = ids[i], ids[i], target
		s.Checks[f.ID] = f
		add(id, f.ID, "check", "DONE", target)
	}
	p.SimplifyL1 = strings.Join(ids, ",")
	add(p.L2, "verify", "simplify_check", "APPROVE", target)
	if rebase {
		for id := range strings.SplitSeq(p.RebaseL1, ",") {
			add(id, id, "check", "DONE", p.SHA)
		}
	}
	p.At = at
	return s, p
}

func TestGreenTransformationChains(t *testing.T) {
	for _, rebase := range []bool{false, true} {
		s, p := seedArbitratedState(t)
		if rebase {
			p = rebaseProof(s, p)
		}
		if !Green(s, p) {
			t.Fatalf("ordinary chain rejected (rebase=%t)", rebase)
		}
		task := s.Tasks[p.Task]
		task.Simplification, task.SimplificationAttempted, task.SimplifyFinderRunID = "skipped", true, "no-edits"
		s.Tasks[p.Task] = task
		if !Green(s, p) {
			t.Fatal("skipped Simplify must retain the original green chain")
		}
		s, p = seedSimplifiedState(t, rebase)
		if !Green(s, p) {
			t.Fatalf("simplified chain rejected (rebase=%t)", rebase)
		}
		p.At = 0
		if !Green(s, p) {
			t.Fatal("provisional simplified chain rejected")
		}
	}
}

func TestGreenSimplifyAllOrNone(t *testing.T) {
	fields := func(p *book.Proof) []*string {
		return []*string{&p.SimplifiedFrom, &p.SimplifyFinder, &p.SimplifyApply, &p.SimplifyL1, &p.SimplifyCheck, &p.SimplifyDiffSHA256}
	}
	plain, original := seedDualState(t)
	s, p := seedSimplifiedState(t, false)
	for i, field := range fields(&p) {
		q := original
		*fields(&q)[i] = *field
		if Green(plain, q) {
			t.Errorf("accepted lone Simplify field %d", i)
		}
		q = p
		*fields(&q)[i] = ""
		if Green(s, q) {
			t.Errorf("accepted missing Simplify field %d", i)
		}
	}
	for name, change := range map[string]func(*book.Task, *book.Proof){
		"not attempted": func(t *book.Task, _ *book.Proof) { t.SimplificationAttempted = false },
		"not verified":  func(t *book.Task, _ *book.Proof) { t.Simplification = "pending" },
		"from":          func(t *book.Task, _ *book.Proof) { t.SimplifiedFromSHA = p.Main },
		"digest":        func(t *book.Task, _ *book.Proof) { t.SimplifyDiffSHA256 = strings.Repeat("1", 64) },
		"short digest":  func(t *book.Task, q *book.Proof) { t.SimplifyDiffSHA256, q.SimplifyDiffSHA256 = p.SHA, p.SHA },
		"invalid digest": func(t *book.Task, q *book.Proof) {
			q.SimplifyDiffSHA256 = strings.Repeat("z", 64)
			t.SimplifyDiffSHA256 = q.SimplifyDiffSHA256
		},
		"finder id":     func(t *book.Task, _ *book.Proof) { t.SimplifyFinderRunID = "other" },
		"apply id":      func(t *book.Task, _ *book.Proof) { t.SimplifyApplyRunID = "other" },
		"check id":      func(t *book.Task, _ *book.Proof) { t.SimplifyCheckRunID = "other" },
		"early receipt": func(_ *book.Task, q *book.Proof) { q.At-- },
		"old hygiene":   func(_ *book.Task, q *book.Proof) { q.Hygiene = q.SimplifiedFrom },
	} {
		task, q := s.Tasks[p.Task], p
		change(&task, &q)
		s.Tasks[p.Task] = task
		if Green(s, q) {
			t.Errorf("accepted %s", name)
		}
		s, p = seedSimplifiedState(t, false)
	}
	// Put the proof on a row that would otherwise permit L2Skipped.
	task := s.Tasks[p.Task]
	task.Stage3Required, task.Profile, task.RequireSpecReview = false, book.ProfileQuick, false
	s.Tasks[p.Task], s.Projects[task.Project] = task, book.Project{ID: task.Project}
	p.L2Skipped, p.L2, p.L2Spec, p.Arbiter, p.SpecArbiter = true, "", "", "", ""
	if Green(s, p) {
		t.Fatal("accepted Simplify on a legacy quick L2 skip")
	}
}

func TestGreenSimplifyRunBindings(t *testing.T) {
	s, p := seedSimplifiedState(t, true)
	for id, r := range s.Runs {
		for name, change := range map[string]func(*book.Run){
			"wrong sha":      func(v *book.Run) { v.SHA = p.Main },
			"wrong manifest": func(v *book.Run) { v.ManifestSHA256 = "" },
			"other attempt":  func(v *book.Run) { v.AttemptID = "previous" },
			"other task":     func(v *book.Run) { v.Task = "T02" },
			"failed":         func(v *book.Run) { v.Status = "fail" },
			"wrong role":     func(v *book.Run) { v.Role = "teamlead" },
		} {
			bad := r
			change(&bad)
			s.Runs[id] = bad
			if Green(s, p) {
				t.Errorf("accepted %s on %s", name, id)
			}
			s.Runs[id] = r
		}
	}
	for _, id := range []string{"find", "apply", "SC2", "SC1", "verify", "R1", "R2"} {
		r := s.Runs[id]
		r.Start--
		s.Runs[id] = r
		if Green(s, p) {
			t.Errorf("accepted overlapping %s", id)
		}
		r.Start++
		s.Runs[id] = r
	}
	for id, verdict := range map[string]string{"find": "APPROVE", "apply": "APPROVE", "verify": "REQUEST_CHANGES"} {
		old := s.Runs[id]
		r := old
		r.Verdict = verdict
		s.Runs[id] = r
		if Green(s, p) {
			t.Errorf("accepted %s verdict on %s", verdict, id)
		}
		s.Runs[id] = old
	}
	for _, checks := range []string{"SC1", "SC1,SC1", "SC1,SC2", "C1,C2", "R1,R2"} {
		q := p
		q.SimplifyL1 = checks
		if Green(s, q) {
			t.Errorf("accepted invalid simplified check list %q", checks)
		}
	}
	for _, id := range []string{"SC1", "R1"} {
		old := s.Checks[id]
		f := old
		f.Path = "replacement"
		s.Checks[id] = f
		if Green(s, p) {
			t.Errorf("accepted path drift on %s", id)
		}
		s.Checks[id] = old
	}
	check, apply := s.Runs[p.SimplifyCheck], s.Runs[p.SimplifyApply]
	check.Provider, check.Family, check.Model = apply.Provider, apply.Family, apply.Model
	s.Runs[check.ID] = check
	if Green(s, p) {
		t.Fatal("accepted the apply family checking its own edits")
	}
}

// Journal the complete transition rather than manufacturing Rollback or R on
// a final proof. An empty failure stage models a successful second release.
func journalRelease(t *testing.T, b *book.Book, candidate book.Proof, failed string) book.Proof {
	t.Helper()
	var binding book.ReleaseBinding
	if err := b.Change(0, "release_step", func(x *book.Tx) (err error) {
		binding, err = AcceptCandidate(x, candidate, targetDigest)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	r := strings.Repeat("e", 40)
	stages := []string{book.ReleaseMerge, book.ReleasePush, book.ReleaseCI, book.ReleaseDeploy}
	if failed != book.ReleaseDeploy {
		stages = append(stages, book.ReleaseSmoke)
	}
	if failed != "" && binding.Role == "release" {
		stages = append(stages, book.ReleaseCompensate, book.ReleaseRevertFF, book.ReleaseRevertPush, book.ReleaseRestore, book.ReleaseProbe)
	}
	for _, stage := range stages {
		intent := begin(t, b, binding, stage)
		e := book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: intent.Expected, EvidenceSHA256: digest([]byte(stage))}
		switch stage {
		case failed:
			e.Outcome, e.FailureCode = book.ReleaseFailed, "RELEASE_"+strings.ToUpper(stage)
			e.FailureDigest, e.LogSHA256 = digest([]byte("private failure")), digest([]byte("private log"))
		case book.ReleaseMerge:
			e.Observed.Local = candidate.SHA
		case book.ReleasePush:
			e.Observed.Remote = candidate.SHA
		case book.ReleaseDeploy:
			e.Observed.Deployed = candidate.SHA
		case book.ReleaseCompensate:
			e.RollbackCommit, e.TreeEqual = r, true
		case book.ReleaseRevertFF:
			e.Observed.Local = r
		case book.ReleaseRevertPush:
			e.Observed.Remote = r
		case book.ReleaseRestore:
			e.Observed.Deployed = candidate.Base
		}
		if err := observe(b, intent, e); err != nil {
			t.Fatal(stage, err)
		}
	}
	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.ReleaseProof(binding)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRecordRecoveryFullTenFieldInheritance(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	s, p := seedDualState(t)
	parent := s.Tasks["T01"]
	parent.Profile = book.ProfileHardened
	parent.SecurityAudit = true
	parent.FastTrack = false
	parent.UrgentIncident = true
	parent.PlanPath = "docs/plan.md"
	parent.DoD, parent.ReviewMode = "Keep the release scoped", "dual"
	parent.UrgentDecisionID = "D0"
	parent.AllowedPaths = []string{"v3/internal/release/release.go", "v3/internal/engine/engine.go"}
	p.ID, p.At = "", 0

	if err := b.Change(0, "seed", func(x *book.Tx) error {
		x.Put(s.Projects[parent.Project])
		x.Put(book.Request{ID: "R1", Project: parent.Project, Title: "Release", Outcome: "Done", Raw: "Release", Status: "active", Profile: book.ProfileHardened, Created: x.At})
		sr := s.SpecReviews["SR1"]
		sr.At, sr.Profile = x.At, parent.Profile
		x.Put(sr)
		x.Put(parent)
		x.Put(book.Question{ID: "Q1", Task: parent.ID, SHA: p.SHA, Kind: "release_confirm", Status: "answered"})
		x.Put(book.Decision{ID: "D1", Actor: "owner", Task: parent.ID, Question: "Q1", SHA: p.SHA, At: x.At})
		for _, r := range s.Runs {
			x.Put(r)
		}
		for _, c := range s.Checks {
			x.Put(c)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	p = journalRelease(t, b, p, book.ReleaseSmoke)
	if err := b.Change(0, "record_failed_release", func(x *book.Tx) error {
		return Record(x, p)
	}); err != nil {
		t.Fatalf("Record failed: %v", err)
	}

	got, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	rec := got.Tasks["T02"]
	if rec.ID != "T02" || rec.Project != parent.Project || rec.Role != "recovery" || rec.Parent != "T01" || rec.Status != "queued" {
		t.Fatalf("expected recovery task T02, got %+v", rec)
	}
	if rec.Branch != "df/T02" {
		t.Fatalf("expected recovery task branch %q, got %q", "df/T02", rec.Branch)
	}
	d := got.Decisions["D2"]
	if rec.SHA != p.RollbackCommit || rec.BaseAfterDeps != rec.SHA || rec.PinnedMain != rec.SHA || rec.SHA == p.SHA || rec.SHA == p.Base ||
		d.SHA != p.SHA || d.Actor != "recovery" || d.Failure != "P1" || d.Task != rec.ID || !validDigest(d.Ref) || !book.Clean(rec.Feedback) ||
		!strings.Contains(rec.Feedback, "RELEASE_SMOKE") || strings.Contains(rec.Feedback+d.Reason+d.Ref, p.FailureDigest) ||
		got.Proofs[d.Failure].FailureDigest != p.FailureDigest || got.Tasks[parent.ID].SHA != p.SHA || got.Tasks[parent.ID].Status != "failed" {
		t.Fatal("lost the failure, leaked private evidence or confused S, R and B")
	}
	if rec.Request != parent.Request || rec.DoD != parent.DoD || rec.ReviewMode != parent.ReviewMode || rec.UrgentDecisionID != parent.UrgentDecisionID ||
		rec.Profile != parent.Profile ||
		rec.Stage3Required != parent.Stage3Required ||
		rec.RequireSpecReview != parent.RequireSpecReview ||
		rec.SecurityAudit != parent.SecurityAudit ||
		rec.FastTrack != parent.FastTrack ||
		rec.UrgentIncident != parent.UrgentIncident ||
		rec.SpecPath != parent.SpecPath ||
		rec.SpecReviewID != parent.SpecReviewID ||
		rec.PlanPath != parent.PlanPath ||
		!slices.Equal(rec.AllowedPaths, parent.AllowedPaths) {
		t.Fatalf("recovery task did not inherit all 10 fields:\ngot:  %+v\nwant: %+v", rec, parent)
	}
}

func TestRecordLegacyRollbackDoesNotGrantNewRecovery(t *testing.T) {
	s, p := seedDualState(t)
	s.Requests = map[string]book.Request{"R1": {ID: "R1", Project: publishingProject}}
	p.ID, p.At = "", 0
	p.Merge, p.Push, p.CI, p.Failed, p.Rollback = p.SHA, p.SHA, p.SHA, book.ReleaseDeploy, p.Base
	x := &book.Tx{State: s, At: 2000}
	if err := Record(x, p); err != nil || len(x.Decisions) != 0 || len(x.Tasks) != 1 || x.Questions["Q1"].Kind != "red_stop" {
		t.Fatal("a bare rollback=B claim must freeze, not grant a new recovery", err)
	}
}

func TestRecordRecoveryCrashDeduplication(t *testing.T) {
	f, _ := newRollbackSite(t, book.ReleaseSmoke)
	_, git, sends := rollbackRemote(t, f)
	failed, err := f.execute(t.Context(), f.s, f.proof, allow, git)
	if err != nil || failed.RollbackCommit == "" {
		t.Fatal("missing rollback", err)
	}
	record := func(x *book.Tx) error { return Record(x, failed) }
	crash := errors.New("power loss before commit")
	if err := f.Journal.Change(0, "release", func(x *book.Tx) error {
		if err := record(x); err != nil {
			return err
		}
		return crash
	}); !errors.Is(err, crash) {
		t.Fatal(err)
	}
	reopen := func() *book.Book {
		t.Helper()
		b, err := book.OpenExisting(f.path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(b.Close)
		return b
	}
	f.Journal.Close()
	f.Journal = reopen()
	before := f.view(t)
	if len(before.Proofs)+len(before.Decisions) != 0 || len(before.Tasks) != 1 || before.Tasks[failed.Task].Status != "releasing" {
		t.Fatal("partially committed failure disposition")
	}
	for name, bad := range map[string]func(*book.Proof){
		"missing R":      func(p *book.Proof) { p.RollbackCommit = "" },
		"R is B":         func(p *book.Proof) { p.RollbackCommit = p.Base },
		"R is S":         func(p *book.Proof) { p.RollbackCommit = p.SHA },
		"other R":        func(p *book.Proof) { p.RollbackCommit = strings.Repeat("1", 40) },
		"other baseline": func(p *book.Proof) { p.Rollback = p.RollbackCommit },
		"other digest":   func(p *book.Proof) { p.FailureDigest = targetDigest },
	} {
		p := failed
		bad(&p)
		if err := f.Journal.Change(0, "release", func(x *book.Tx) error { return Record(x, p) }); err == nil {
			t.Fatal("published a child for", name)
		}
	}
	results := make(chan error, 2)
	for _, writer := range []*book.Book{f.Journal, reopen()} {
		go func() { results <- writer.Change(0, "release", record) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	f.Journal.Close() // lost acknowledgement after commit
	f.Journal = reopen()
	if err := f.Journal.Change(0, "release", record); err != nil {
		t.Fatal(err)
	}
	if err := f.Journal.Change(0, "release", func(x *book.Tx) error {
		bad := failed
		bad.FailureDigest = targetDigest
		return Record(x, bad)
	}); err == nil {
		t.Fatal("conflicting replay accepted")
	}
	s := f.view(t)
	if s.Seq != before.Seq+1 || len(s.Proofs) != 1 || len(s.Tasks) != 2 || len(s.Decisions) != 1 || len(*sends) != 2 ||
		s.Decisions["D1"].Failure != "P1" || s.Proofs["P1"].RollbackCommit != failed.RollbackCommit || s.Tasks["T02"].SHA != failed.RollbackCommit {
		t.Fatal("redelivery duplicated or changed the atomic proof/parent/decision/child")
	}
	for _, tc := range []struct {
		stage string
		alter func(*book.ReleaseStep)
	}{
		{book.ReleaseCompensate, func(v *book.ReleaseStep) { v.TreeEqual = false }},
		{book.ReleaseCompensate, func(v *book.ReleaseStep) { v.RollbackCommit = failed.Base }},
		{book.ReleaseRevertFF, func(v *book.ReleaseStep) { v.Observed.Local = failed.SHA }},
		{book.ReleaseRevertPush, func(v *book.ReleaseStep) { v.Observed.Remote = failed.Base }},
		{book.ReleaseRestore, func(v *book.ReleaseStep) { *v = book.ReleaseStep{} }},
		{book.ReleaseProbe, func(v *book.ReleaseStep) { v.Observed.Local = failed.SHA }},
		{book.ReleaseProbe, func(v *book.ReleaseStep) { v.Observed.Remote = failed.Base }},
		{book.ReleaseProbe, func(v *book.ReleaseStep) { v.Observed.Deployed = failed.RollbackCommit }},
	} {
		bad := f.view(t)
		key := bad.LastReleaseStep(f.Project).ResultKey(tc.stage)
		v := bad.ReleaseSteps[key]
		tc.alter(&v)
		bad.ReleaseSteps[key] = v
		if _, ok := PendingRecovery(bad, bad.Tasks["T02"]); ok {
			t.Fatal("unwitnessed rollback accepted", tc.stage)
		}
	}
}

func TestNoRecoveryGrandchild(t *testing.T) {
	f, site := newRollbackSite(t, book.ReleaseDeploy)
	_, git, sends := rollbackRemote(t, f)
	first, err := f.execute(t.Context(), f.s, f.proof, allow, git)
	if err != nil || first.RollbackCommit == "" {
		t.Fatal("root did not compensate", err)
	}
	if err := f.Journal.Change(0, "release", func(x *book.Tx) error { return Record(x, first) }); err != nil {
		t.Fatal(err)
	}
	checkRepeatFailure(t, f, git, first.RollbackCommit)
	s := f.view(t)
	last := s.LastReleaseStep(f.Project)
	second, err := s.ReleaseProof(last.ReleaseBinding)
	if err != nil || !Green(s, second) || second.Main != first.RollbackCommit || second.Base != first.Base || second.Rollback != "" {
		t.Fatal("invalid second failure", err)
	}
	for range 2 {
		if err := f.Journal.Change(0, "release", func(x *book.Tx) error { return Record(x, second) }); err != nil {
			t.Fatal(err)
		}
	}
	s = f.view(t)
	q := s.Questions["Q1"]
	if len(s.Tasks) != 2 || len(s.Decisions) != 1 || len(s.Proofs) != 2 || len(s.Questions) != 1 || site.probes != 1 ||
		len(*sends) != 3 || s.LastReleaseStep(f.Project) != last || s.Tasks[second.Task].Status != "waiting_owner" ||
		q.Kind != "red_stop" || !strings.HasPrefix(q.Text, "RECOVERY_FAILED") || q.Auto != nil || q.Status != "open" || q.Task != second.Task || q.SHA != second.SHA {
		t.Fatal("repeat must freeze at one owner stop without compensation, retry or grandchild")
	}
	if _, ok := PendingRecovery(s, s.Tasks[second.Task]); ok {
		t.Fatal("failed recovery retained dispatch authority")
	}
}

func TestRecordRecoveryBranchNamingAndLegacyPreservation(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	shaOld := strings.Repeat("1", 40)
	shaNew := strings.Repeat("2", 40)
	shaRec := strings.Repeat("3", 40)
	mainSHA := strings.Repeat("b", 40)
	manifest := strings.Repeat("c", 64)

	histProof := book.Proof{
		ID:             "P1",
		Task:           "T01",
		Branch:         "main",
		Main:           mainSHA,
		Base:           mainSHA,
		SHA:            shaOld,
		Worker:         "df3-hist-w1",
		L1:             "df3-hist-c1",
		L2:             "df3-hist-l2b",
		L2Spec:         "df3-hist-l2a",
		Hygiene:        shaOld,
		Files:          1,
		Merge:          shaOld,
		Push:           shaOld,
		CI:             shaOld,
		Deploy:         shaOld,
		Smoke:          shaOld,
		At:             1400,
		AttemptID:      "att-hist",
		ManifestSHA256: manifest,
	}

	if err := b.Change(0, "seed_legacy_and_release", func(x *book.Tx) error {
		x.Put(book.Project{ID: publishingProject, Name: "Catalog", Push: true, Slots: 2})
		x.Put(book.SpecReview{
			ID: "SR1", Project: publishingProject, CaseID: "case-1", Round: 1, SpecPath: "docs/spec.md",
			Profile: book.ProfileFeature, ManifestSHA256: manifest, Status: "pass", OpenFindings: 0, At: x.At,
		})
		x.Put(book.Request{ID: "R1", Project: publishingProject, Title: "Historical recovery", Outcome: "Done", Raw: "Historical recovery", Status: "done", Profile: book.ProfileFeature, Created: 100})
		x.Put(book.Request{ID: "R2", Project: publishingProject, Title: "Release rollback", Outcome: "Done", Raw: "Release rollback", Status: "active", Profile: book.ProfileFeature, Created: 200})

		// Historical recovery task with df3/T01 branch and historical df3-* runs + verified proof.
		x.Put(book.Task{
			ID: "T01", Request: "R1", Project: publishingProject, Profile: book.ProfileFeature,
			Role: "recovery", Status: "done", Branch: "df3/T01", SHA: shaOld, Release: "verified_in_book",
			Stage3Required: true, RequireSpecReview: true, SpecPath: "docs/spec.md", SpecReviewID: "SR1",
		})
		x.Put(book.Run{ID: "df3-hist-w1", Task: "T01", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", SHA: shaOld, Start: 1000, End: 1100, AttemptID: "att-hist", ManifestSHA256: manifest})
		x.Put(book.Run{ID: "df3-hist-c1", Task: "T01", Role: "check", Provider: "local", Model: "go", Status: "ok", Verdict: "DONE", SHA: shaOld, Start: 1100, End: 1200, AttemptID: "att-hist", ManifestSHA256: manifest})
		x.Put(book.Check{ID: "df3-hist-c1", Run: "df3-hist-c1", Path: "l1_cmd", SHA: shaOld, Passed: 1, Failed: 0, Exit: 0})
		x.Put(book.Run{ID: "df3-hist-l2b", Task: "T01", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "APPROVE", SHA: shaOld, Start: 1200, End: 1300, AttemptID: "att-hist", ManifestSHA256: manifest})
		x.Put(book.Run{ID: "df3-hist-l2a", Task: "T01", Role: "spec_critic", Provider: "devin", Family: "devin", Model: "swe-2.1", Status: "ok", Verdict: "APPROVE", SHA: shaOld, Start: 1205, End: 1310, AttemptID: "att-hist", ManifestSHA256: manifest})
		x.Put(histProof)

		// Historical release task with df3/T02 branch and df3-* runs that fails deploy + rolls back.
		x.Put(book.Task{
			ID: "T02", Request: "R2", Project: publishingProject, Profile: book.ProfileFeature,
			Role: "release", Title: "Ship v2", Status: "releasing", Branch: "df3/T02", SHA: shaNew, Release: "unverified",
			Stage3Required: true, RequireSpecReview: true, SpecPath: "docs/spec.md", SpecReviewID: "SR1",
		})
		x.Put(book.Run{ID: "df3-rel-w2", Task: "T02", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", SHA: shaNew, Start: 2000, End: 2100, AttemptID: "att-rel", ManifestSHA256: manifest})
		x.Put(book.Run{ID: "df3-rel-c2", Task: "T02", Role: "check", Provider: "local", Model: "go", Status: "ok", Verdict: "DONE", SHA: shaNew, Start: 2100, End: 2200, AttemptID: "att-rel", ManifestSHA256: manifest})
		x.Put(book.Check{ID: "df3-rel-c2", Run: "df3-rel-c2", Path: "l1_cmd", SHA: shaNew, Passed: 1, Failed: 0, Exit: 0})
		x.Put(book.Run{ID: "df3-rel-l2b2", Task: "T02", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "APPROVE", SHA: shaNew, Start: 2200, End: 2300, AttemptID: "att-rel", ManifestSHA256: manifest})
		x.Put(book.Run{ID: "df3-rel-l2a2", Task: "T02", Role: "spec_critic", Provider: "devin", Family: "devin", Model: "swe-2.1", Status: "ok", Verdict: "APPROVE", SHA: shaNew, Start: 2205, End: 2310, AttemptID: "att-rel", ManifestSHA256: manifest})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	failProof := book.Proof{
		Task:           "T02",
		Branch:         "main",
		Main:           mainSHA,
		Base:           mainSHA,
		SHA:            shaNew,
		Worker:         "df3-rel-w2",
		L1:             "df3-rel-c2",
		L2:             "df3-rel-l2b2",
		L2Spec:         "df3-rel-l2a2",
		Hygiene:        shaNew,
		Files:          1,
		AttemptID:      "att-rel",
		ManifestSHA256: manifest,
	}
	failProof = journalRelease(t, b, failProof, book.ReleaseDeploy)
	if err := b.Change(0, "record_rollback", func(x *book.Tx) error {
		return Record(x, failProof)
	}); err != nil {
		t.Fatalf("Record failed: %v", err)
	}

	got, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	// Historical recovery task T01, its df3-* runs, and verified proof P1 remain untouched and valid.
	if got.Tasks["T01"].Branch != "df3/T01" {
		t.Fatalf("historical recovery task T01 branch = %q, want df3/T01", got.Tasks["T01"].Branch)
	}
	if !Verified(got, got.Proofs["P1"]) {
		t.Fatalf("historical verified proof P1 with df3-* runs no longer verifies")
	}
	// Historical release parent T02 keeps its original df3/T02 branch.
	if got.Tasks["T02"].Branch != "df3/T02" || got.Tasks["T02"].Status != "failed" {
		t.Fatalf("historical release task T02 = status:%q branch:%q, want failed / df3/T02", got.Tasks["T02"].Status, got.Tasks["T02"].Branch)
	}
	// New rollback recovery task T03 gets canonical df/T03 branch.
	rec := got.Tasks["T03"]
	if rec.ID != "T03" || rec.Role != "recovery" || rec.Parent != "T02" || rec.Branch != "df/T03" {
		t.Fatalf("new recovery task T03 = %+v, want role=recovery parent=T02 branch=df/T03", rec)
	}

	// Verify the new df/T03 recovery task can be verified with canonical df-* run IDs.
	if err := b.Change(0, "review_recovery_with_df_runs", func(x *book.Tx) error {
		rec.SHA = shaRec
		rec.Worktree = "isolated"
		rec.Status = "releasing"
		x.Put(rec)
		x.Put(book.Run{ID: "df-rec-w3", Task: "T03", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", SHA: shaRec, Start: 3100, End: 3200, AttemptID: "att-rec", ManifestSHA256: manifest})
		x.Put(book.Run{ID: "df-rec-c3", Task: "T03", Role: "check", Provider: "local", Model: "go", Status: "ok", Verdict: "DONE", SHA: shaRec, Start: 3200, End: 3300, AttemptID: "att-rec", ManifestSHA256: manifest})
		x.Put(book.Check{ID: "df-rec-c3", Run: "df-rec-c3", Path: "l1_cmd", SHA: shaRec, Passed: 1, Failed: 0, Exit: 0})
		x.Put(book.Run{ID: "df-rec-l2b3", Task: "T03", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "APPROVE", SHA: shaRec, Start: 3300, End: 3400, AttemptID: "att-rec", ManifestSHA256: manifest})
		x.Put(book.Run{ID: "df-rec-l2a3", Task: "T03", Role: "spec_critic", Provider: "devin", Family: "devin", Model: "swe-2.1", Status: "ok", Verdict: "APPROVE", SHA: shaRec, Start: 3305, End: 3410, AttemptID: "att-rec", ManifestSHA256: manifest})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	repair := journalRelease(t, b, book.Proof{
		Task: "T03", Branch: "main", Main: failProof.RollbackCommit, Base: mainSHA, SHA: shaRec,
		Worker: "df-rec-w3", L1: "df-rec-c3", L2: "df-rec-l2b3", L2Spec: "df-rec-l2a3",
		Hygiene: shaRec, Files: 1, AttemptID: "att-rec", ManifestSHA256: manifest,
	}, "")
	if err := b.Change(0, "release", func(x *book.Tx) error { return Record(x, repair) }); err != nil {
		t.Fatalf("Record recovery proof with df-* runs failed: %v", err)
	}
	finalState, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if finalState.Tasks["T03"].Status != "done" || finalState.Tasks["T03"].Branch != "df/T03" {
		t.Fatalf("expected T03 done with branch df/T03, got %+v", finalState.Tasks["T03"])
	}
	if !Verified(finalState, finalState.Proofs["P1"]) || !Verified(finalState, finalState.Proofs["P3"]) {
		t.Fatalf("expected both historical P1 (df3-*) and new P3 (df-*) proofs to verify")
	}
}
