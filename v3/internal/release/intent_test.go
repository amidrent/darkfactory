package release

import (
	"df3/internal/book"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var targetDigest = strings.Repeat("d", 64)

func TestIntentBindsGreenCandidateBeforeEffects(t *testing.T) {
	s, p := seedSimplifiedState(t, true)
	s.Requests = map[string]book.Request{"R1": {ID: "R1", Project: publishingProject}}
	p.ID, p.At, p.Base = "", 0, p.Main
	for name, change := range map[string]func(*book.Proof){
		"already recorded": func(p *book.Proof) { p.ID = "P1" },
		"effect":           func(p *book.Proof) { p.Merge = p.SHA },
		"old attempt":      func(p *book.Proof) { p.AttemptID = "old" },
		"branch":           func(p *book.Proof) { p.Branch = "master" },
		"wrong base":       func(p *book.Proof) { p.Base = p.RebasedFrom },
		"manifest":         func(p *book.Proof) { p.ManifestSHA256 = targetDigest },
		"hygiene":          func(p *book.Proof) { p.Hygiene = p.ReviewedSHA },
		"L2 skipped":       func(p *book.Proof) { p.L2Skipped = true },
		"simplify":         func(p *book.Proof) { p.SimplifyCheck = "" },
		"rebase":           func(p *book.Proof) { p.RebaseL1 = p.L1 },
		"arbiter":          func(p *book.Proof) { p.SpecArbiter = p.Arbiter },
	} {
		t.Run(name, func(t *testing.T) {
			bad := p
			change(&bad)
			x := &book.Tx{State: s, At: 2000}
			if _, err := AcceptCandidate(x, bad, targetDigest); err == nil {
				t.Fatal("invalid input authorized a release")
			}
		})
	}
	x := &book.Tx{State: s, At: 2000}
	binding, err := AcceptCandidate(x, p, targetDigest)
	if err != nil || len(x.Proofs) != 0 || x.ReleaseSteps[binding.StageKey(book.ReleaseAccepted)].Candidate != p {
		t.Fatalf("complete review and transformation chain not pinned: %v", err)
	}
	for _, change := range []func(*book.ReleaseBinding){
		func(b *book.ReleaseBinding) { b.Project = "darkfactory" }, func(b *book.ReleaseBinding) { b.Task = "T2" },
		func(b *book.ReleaseBinding) { b.AttemptID += "2" }, func(b *book.ReleaseBinding) { b.SHA = p.ReviewedSHA },
	} {
		other := binding
		change(&other)
		if other.StageKey(book.ReleaseMerge) == binding.StageKey(book.ReleaseMerge) {
			t.Fatal("stage key omitted candidate identity")
		}
	}
	for _, change := range []func(*book.ReleaseBinding){
		func(b *book.ReleaseBinding) { b.TargetManifestSHA256 = p.ManifestSHA256 },
		func(b *book.ReleaseBinding) { b.CandidateSHA256 = targetDigest },
	} {
		other := binding
		change(&other)
		if _, err := BeginIntent(&book.Tx{State: x.State, At: 2001}, other, book.ReleaseMerge); err == nil || other.StageKey(book.ReleaseMerge) != binding.StageKey(book.ReleaseMerge) {
			t.Fatal("a different digest acquired a fresh action slot")
		}
	}
	// A new stop after candidate validation fences the very first action.
	x.Questions = map[string]book.Question{"Q1": {ID: "Q1", Project: publishingProject, Kind: "red_stop", Status: "open"}}
	if _, err := BeginIntent(&book.Tx{State: x.State, At: 2001}, binding, book.ReleaseMerge); err == nil {
		t.Fatal("unresolved stop ignored")
	}
}

func TestIntentHardenedConfirmationIsLiveAndSHABound(t *testing.T) {
	s, p := seedDualState(t)
	s.Requests = map[string]book.Request{"R1": {ID: "R1", Project: publishingProject}}
	p.ID, p.At = "", 0
	task := s.Tasks[p.Task]
	task.Profile = book.ProfileHardened
	s.Tasks[p.Task] = task
	s.Questions = map[string]book.Question{"Q1": {ID: "Q1", Task: task.ID, Kind: "release_confirm", Status: "answered", SHA: p.SHA}}
	d := book.Decision{ID: "D1", Actor: "owner", Task: task.ID, Question: "Q1", SHA: p.Main, At: 1500, ExpiresAt: 2001}
	s.Decisions = map[string]book.Decision{d.ID: d}
	if _, err := AcceptCandidate(&book.Tx{State: s, At: 2000}, p, targetDigest); err == nil {
		t.Fatal("accepted stale SHA consent")
	}
	d.SHA = p.SHA
	s.Decisions[d.ID] = d
	x := &book.Tx{State: s, At: 2000}
	binding, err := AcceptCandidate(x, p, targetDigest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BeginIntent(&book.Tx{State: x.State, At: 2001}, binding, book.ReleaseMerge); err == nil {
		t.Fatal("expired confirmation reused for intent")
	}
}

func intentBook(t *testing.T) (*book.Book, string, book.ReleaseBinding) {
	t.Helper()
	s, p := seedDualState(t)
	p.ID, p.At = "", 0
	task := s.Tasks[p.Task]
	// Historical dual-review policy, but real attempt/manifest and receipts.
	task.Stage3Required, task.SpecReviewID = false, ""
	path := filepath.Join(t.TempDir(), "private", "book.db")
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	if err := b.Change(2000, "seed", func(x *book.Tx) error {
		x.Put(s.Projects[publishingProject])
		x.Put(book.Request{ID: task.Request, Project: task.Project})
		x.Put(task)
		for _, r := range s.Runs {
			x.Put(r)
		}
		x.Put(s.Checks[p.L1])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var binding book.ReleaseBinding
	if err := b.Change(2001, "release_step", func(x *book.Tx) (err error) {
		binding, err = AcceptCandidate(x, p, targetDigest)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return b, path, binding
}

func begin(t *testing.T, b *book.Book, binding book.ReleaseBinding, stage string) book.ReleaseStep {
	t.Helper()
	var v book.ReleaseStep
	if err := b.Change(0, "release_step", func(x *book.Tx) (err error) {
		v, err = BeginIntent(x, binding, stage)
		return err
	}); err != nil {
		t.Fatalf("begin %s: %v", stage, err)
	}
	return v
}

func observe(b *book.Book, intent book.ReleaseStep, evidence book.ReleaseEvidence) error {
	return b.Change(0, "release_step", func(x *book.Tx) error { return RecordEvidence(x, intent, evidence) })
}

func TestReleaseIntentRestartAtEveryStage(t *testing.T) {
	b, path, binding := intentBook(t)
	reopen := func() book.State {
		t.Helper()
		b.Close()
		var err error
		b, err = book.OpenExisting(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(b.Close)
		s, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := reopen()
	base := s.LastReleaseStep(binding.Project).Candidate.Base
	heads := book.ReleaseHeads{Local: base, Remote: base, Deployed: base}
	for i, tc := range []struct{ stage, prior, pending, after string }{
		{book.ReleaseMerge, "accepted", "merging", "merged"}, {book.ReleasePush, "merged", "pushing", "pushed"},
		{book.ReleaseCI, "pushed", "ci", "ci"}, {book.ReleaseDeploy, "ci", "deploy", "deploy"}, {book.ReleaseSmoke, "deploy", "smoke", "verified"},
	} {
		intent := begin(t, b, binding, tc.stage)
		s = reopen()
		if s.LastReleaseStep(binding.Project) != intent || intent.Prior != tc.prior || intent.StateName() != tc.pending || intent.Expected != heads || len(s.Proofs) != 0 {
			t.Fatalf("wrong durable intent at %s", tc.stage)
		}
		if _, err := s.ReleaseProof(binding); err == nil {
			t.Fatal("incomplete effect produced a proof")
		}
		if err := b.Change(0, "duplicate", func(x *book.Tx) error {
			_, err := BeginIntent(x, binding, tc.stage)
			return err
		}); !errors.Is(err, ErrUncertain) {
			t.Fatalf("pending %s was eligible for replay: %v", tc.stage, err)
		}
		switch tc.stage {
		case book.ReleaseMerge:
			heads.Local = binding.SHA
		case book.ReleasePush:
			heads.Remote = binding.SHA
		case book.ReleaseDeploy:
			heads.Deployed = binding.SHA
		}
		e := book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: heads, EvidenceSHA256: strings.Repeat("e", 64)}
		if err := observe(b, intent, e); err != nil {
			t.Fatal(err)
		}
		if err := observe(b, intent, e); err != nil {
			t.Fatal("identical delivery was not idempotent")
		}
		e.EvidenceSHA256 = strings.Repeat("f", 64)
		if err := observe(b, intent, e); !errors.Is(err, book.ErrDenied) {
			t.Fatal("different evidence replaced the result")
		}
		s = reopen()
		result := s.LastReleaseStep(binding.Project)
		if s.Seq != 4+2*i || result.Prior != tc.pending || result.StateName() != tc.after || result.At <= intent.At || result.Observed != heads {
			t.Fatalf("wrong durable result at %s", tc.stage)
		}
	}
	p, err := s.ReleaseProof(binding)
	if err != nil || Verified(s, p) || len(s.Proofs) != 0 {
		t.Fatal("provisional candidate treated as final")
	}
	if err := b.Change(0, "release", func(x *book.Tx) error { return Record(x, p) }); err != nil {
		t.Fatal(err)
	}
	s = reopen()
	if len(s.Proofs) != 1 || !Verified(s, s.Proofs["P1"]) || s.Tasks[p.Task].Status != "done" {
		t.Fatal("final proof did not preserve the verified chain")
	}
	b.Close()
	v, err := book.Verify(path)
	if err != nil || !reflect.DeepEqual(s, v.State) {
		t.Fatalf("full replay changed the journal: %v", err)
	}
}

func TestReleaseIntentProjectFenceAndLostAuthority(t *testing.T) {
	b, path, binding := intentBook(t)
	// Even another Green task with its own receipts cannot displace an
	// accepted candidate before its first intent is committed.
	var other book.Proof
	if err := b.Change(0, "sibling", func(x *book.Tx) error {
		other = x.LastReleaseStep(binding.Project).Candidate
		task := x.Tasks[other.Task]
		task.ID, other.Task, other.AttemptID = "T02", "T02", "att-02"
		x.Put(task)
		for _, id := range []*string{&other.Worker, &other.L1, &other.L2, &other.L2Spec} {
			r := x.Runs[*id]
			*id += "b"
			r.ID, r.Task, r.AttemptID = *id, task.ID, other.AttemptID
			x.Put(r)
		}
		x.Put(book.Check{ID: other.L1, Run: other.L1, SHA: other.SHA, Path: "l1", Passed: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "release_step", func(x *book.Tx) error {
		if !candidateAllowed(x, other) {
			t.Fatal("sibling fixture must pass the candidate gate")
		}
		_, err := AcceptCandidate(x, other, targetDigest)
		return err
	}); !errors.Is(err, book.ErrDenied) {
		t.Fatal("sibling displaced the pending project root")
	}
	second, err := book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	results := make(chan error, 2)
	for _, writer := range []*book.Book{b, second} {
		go func() {
			results <- writer.Change(0, "release_step", func(x *book.Tx) error {
				_, err := BeginIntent(x, binding, book.ReleaseMerge)
				return err
			})
		}()
	}
	a, c := <-results, <-results
	if !(a == nil && errors.Is(c, ErrUncertain) || c == nil && errors.Is(a, ErrUncertain)) {
		t.Fatalf("expected exactly one durable action slot: %v, %v", a, c)
	}
	if err := b.Change(0, "disable", func(x *book.Tx) error {
		project := x.Projects[binding.Project]
		project.Push = false
		x.Put(project)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	intent := s.LastReleaseStep(binding.Project)
	heads := intent.Expected
	heads.Local = binding.SHA
	if err := observe(b, intent, book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: heads, EvidenceSHA256: targetDigest}); err != nil {
		t.Fatal("lost evidence after authority was withdrawn")
	}
	if err := b.Change(0, "release_step", func(x *book.Tx) error {
		_, err := BeginIntent(x, binding, book.ReleasePush)
		return err
	}); !errors.Is(err, book.ErrDenied) {
		t.Fatal("candidate authorized a push after withdrawal")
	}
}

func TestReleaseIntentUncertainPushIsNotANoop(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		b, _, binding := intentBook(t)
		intent := begin(t, b, binding, book.ReleaseMerge)
		heads := intent.Expected
		heads.Local = binding.SHA
		e := book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: heads, EvidenceSHA256: targetDigest}
		if err := observe(b, intent, e); err != nil {
			t.Fatal(err)
		}
		push := begin(t, b, binding, book.ReleasePush)
		if uncertain {
			e.Outcome, e.FailureCode = book.ReleaseUncertain, "RELEASE_UNCERTAIN"
		} else {
			e.Outcome, e.FailureCode, e.FailureDigest = book.ReleaseFailed, "RELEASE_NOT_PUSHED", strings.Repeat("1", 64)
		}
		if err := observe(b, push, e); err != nil {
			t.Fatal(err)
		}
		for _, stage := range []string{book.ReleasePush, book.ReleaseCI, book.ReleaseCompensate, book.ReleaseReset} {
			err := b.Change(0, "release_step", func(x *book.Tx) error {
				_, err := BeginIntent(x, binding, stage)
				return err
			})
			if (err == nil) != (!uncertain && stage == book.ReleaseReset) || uncertain && !errors.Is(err, ErrUncertain) {
				t.Fatalf("uncertain=%t stage=%s: %v", uncertain, stage, err)
			}
		}
	}
}
