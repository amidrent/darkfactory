package book

import (
	"bytes"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"
)

func seedReleaseSteps(t *testing.T) (*Book, string, ReleaseStep) {
	t.Helper()
	b, path := openTestBook(t)
	sha, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	task := Task{ID: "T1", Project: "agent-catalog", Role: "release", Status: "releasing", SHA: sha}
	p := Proof{Task: task.ID, SHA: sha, Base: base, Main: base, Hygiene: sha, Branch: "main", Files: 1,
		Worker: "W1", L1: "C1", L2: "L2", AttemptID: "att-1", ManifestSHA256: strings.Repeat("c", 64)}
	if err := b.Change(10, "seed", func(x *Tx) error {
		x.Put(Project{ID: task.Project, Push: true})
		x.Put(task)
		for i, r := range []Run{{ID: p.Worker, Role: "worker", Verdict: "DONE", Family: "google"},
			{ID: p.L1, Role: "check", Verdict: "DONE"}, {ID: p.L2, Role: "critic", Verdict: "APPROVE", Family: "openai"}} {
			r.Task, r.SHA, r.AttemptID, r.ManifestSHA256 = p.Task, sha, p.AttemptID, p.ManifestSHA256
			r.Start, r.End, r.Status = int64(i+1), int64(i+2), "ok"
			x.Put(r)
		}
		x.Put(Check{ID: p.L1, Run: p.L1, Path: "l1", SHA: sha, Passed: 1})
		x.Put(Proof{ID: "P1", Task: "historical", Base: base, Rollback: base, Failed: ReleaseDeploy, At: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return b, path, NewReleaseCandidate(task, p, strings.Repeat("d", 64), 11)
}

func putStep(t *testing.T, b *Book, v ReleaseStep) {
	t.Helper()
	if err := b.Change(v.At, "release_step", func(x *Tx) error { return x.PutReleaseStep(v) }); err != nil {
		t.Fatalf("%s %s: %v", v.Stage, v.Outcome, err)
	}
}

func stepOK(heads ReleaseHeads) ReleaseEvidence {
	return ReleaseEvidence{Outcome: ReleaseOK, Observed: heads, EvidenceSHA256: strings.Repeat("e", 64)}
}

func TestReleaseStepReducerRejectsForgedTransitions(t *testing.T) {
	b, _, root := seedReleaseSteps(t)
	reject := func(v ReleaseStep) {
		t.Helper()
		before := verifyTestState(t, b)
		if err := b.Change(v.At, "release_step", func(x *Tx) error { x.Put(v); return nil }); !errors.Is(err, ErrDenied) {
			t.Fatalf("write accepted invalid %s %s: %v", v.Stage, v.Outcome, err)
		}
		raw, err := marshalPatch(State{ReleaseSteps: map[string]ReleaseStep{v.ID: v}})
		if err != nil {
			t.Fatal(err)
		}
		if err := reduceEvent(&before, before.Seq+1, Mark{v.At, "release_step", v.ID}, "book.ReleaseStep", raw, reduceReplay); !errors.Is(err, ErrDenied) {
			t.Fatalf("replay accepted invalid %s %s: %v", v.Stage, v.Outcome, err)
		}
		if !reflect.DeepEqual(before, verifyTestState(t, b)) {
			t.Fatal("rejected event changed state")
		}
	}
	bad := root
	bad.Candidate.L1 = "other"
	reject(bad)
	bad = root
	bad.CandidateSHA256 = strings.Repeat("1", 64)
	reject(bad)
	bad = root
	bad.TargetManifestSHA256 = "not-a-digest"
	reject(bad)
	bad = root
	bad.Candidate.AttemptID = "att-2"
	reject(NewReleaseCandidate(verifyTestState(t, b).Tasks[root.Task], bad.Candidate, root.TargetManifestSHA256, root.At))
	putStep(t, b, root)
	intent := root.Intent(ReleaseMerge, 12)
	e := stepOK(ReleaseHeads{root.SHA, root.Candidate.Base, root.Candidate.Base})
	reject(root.Intent(ReleasePush, 12))
	reject(intent.Result(e, 12)) // no committed intent
	for _, mutate := range []func(*ReleaseStep){
		func(v *ReleaseStep) { v.ID += "-alias" }, func(v *ReleaseStep) { v.Prior = "pushed" },
		func(v *ReleaseStep) { v.Expected.Remote = v.SHA }, func(v *ReleaseStep) { v.EvidenceSHA256 = e.EvidenceSHA256 },
		func(v *ReleaseStep) { v.TargetManifestSHA256 = strings.Repeat("9", 64) },
		func(v *ReleaseStep) { v.CandidateSHA256 = strings.Repeat("0", 64) },
	} {
		bad = intent
		mutate(&bad)
		reject(bad)
	}
	if err := b.Change(12, "release_step", func(x *Tx) error {
		x.Put(intent)
		x.Put(intent.Result(e, x.At))
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatal("intent and evidence admitted in the same transaction")
	}
	putStep(t, b, intent)
	result := intent.Result(e, 13)
	for _, mutate := range []func(*ReleaseStep){
		func(v *ReleaseStep) { v.Observed.Remote = v.SHA }, func(v *ReleaseStep) { v.Observed.Local = "" },
		func(v *ReleaseStep) { v.FailureCode = "untrusted output" }, func(v *ReleaseStep) { v.TreeEqual = true },
		func(v *ReleaseStep) { v.EvidenceSHA256 = "" }, func(v *ReleaseStep) { v.Stage = ReleasePush },
		func(v *ReleaseStep) { v.Outcome = "verified" }, func(v *ReleaseStep) { v.Candidate = root.Candidate },
	} {
		bad = result
		mutate(&bad)
		reject(bad)
	}
	putStep(t, b, result)
	// A transaction callback can mutate its copy, but the reducer must
	// compare the actual predecessor after serializing the proposed patch.
	result.EvidenceSHA256, result.At = strings.Repeat("1", 64), 14
	if err := b.Change(14, "release_step", func(x *Tx) error {
		delete(x.ReleaseSteps, result.ID)
		return x.PutReleaseStep(result)
	}); !errors.Is(err, ErrDenied) {
		t.Fatal("callback rewrote a completed release step")
	}
	reject(result)
	if _, err := b.EventsSince(0, 0, 100); err != nil {
		t.Fatal(err)
	}
	s := verifyTestState(t, b)
	delete(s.ReleaseSteps, root.ID)
	if validReleaseProjection(s) || len(verifyTestState(t, b).ReleaseSteps) != 3 {
		t.Fatal("missing candidate or aliased projection")
	}
}

func TestReleaseStepCompensationRequiresKnownFirstFailure(t *testing.T) {
	sha := strings.Repeat("a", 40)
	heads := ReleaseHeads{sha, sha, sha}
	failed := ReleaseStep{ReleaseBinding: ReleaseBinding{Role: "release", SHA: sha}, Stage: ReleaseSmoke, Expected: heads,
		ReleaseEvidence: ReleaseEvidence{Outcome: ReleaseFailed, FailureCode: "RELEASE_SMOKE", Observed: heads}}
	if failed.nextStage() != ReleaseCompensate {
		t.Fatal("proven first smoke failure did not authorize compensation")
	}
	for _, change := range []func(*ReleaseStep){
		func(v *ReleaseStep) { v.Role = "recovery" }, func(v *ReleaseStep) { v.Stage = ReleaseCI },
		func(v *ReleaseStep) { v.Outcome = ReleaseUncertain }, func(v *ReleaseStep) { v.FailureCode = "RELEASE_RED_STOP" },
		func(v *ReleaseStep) { v.Observed.Remote = strings.Repeat("c", 40) }, func(v *ReleaseStep) { v.Observed.Deployed = "" },
	} {
		stop := failed
		change(&stop)
		if stop.nextStage() != "" {
			t.Fatal("uncertain, ineligible or repeated failure authorized an effect")
		}
	}
}

func TestReleaseRollbackProofReplayVerifyAndMigrate(t *testing.T) {
	b, path, root := seedReleaseSteps(t)
	legacy := verifyTestState(t, b)
	for _, marshal := range []func(State) ([]byte, error){marshalPatch, marshalProjection} {
		raw, err := marshal(legacy)
		if err != nil || bytes.Contains(raw, []byte("ReleaseSteps")) || bytes.Contains(raw, []byte("RollbackCommit")) || bytes.Contains(raw, []byte("FailureDigest")) {
			t.Fatalf("changed historical wire representation: %v", err)
		}
	}
	putStep(t, b, root)
	last := root
	advance := func(stage string, e ReleaseEvidence) {
		t.Helper()
		intent := last.Intent(stage, last.At+1)
		putStep(t, b, intent)
		last = intent.Result(e, intent.At+1)
		putStep(t, b, last)
	}
	s, base, r := root.SHA, root.Candidate.Base, strings.Repeat("f", 40)
	pushed := ReleaseHeads{s, s, base}
	advance(ReleaseMerge, stepOK(ReleaseHeads{s, base, base}))
	advance(ReleasePush, stepOK(pushed))
	advance(ReleaseCI, stepOK(pushed))
	failed := ReleaseEvidence{Outcome: ReleaseFailed, Observed: pushed, EvidenceSHA256: strings.Repeat("1", 64),
		FailureCode: "RELEASE_DEPLOY", FailureDigest: strings.Repeat("2", 64), LogSHA256: strings.Repeat("3", 64)}
	advance(ReleaseDeploy, failed)
	comp := last.Intent(ReleaseCompensate, last.At+1)
	putStep(t, b, comp)
	rollback := stepOK(pushed)
	for _, bad := range []ReleaseEvidence{rollback, {Outcome: ReleaseOK, Observed: pushed, EvidenceSHA256: rollback.EvidenceSHA256, TreeEqual: true, RollbackCommit: base}} {
		if err := b.Change(comp.At+1, "release_step", func(x *Tx) error { return x.PutReleaseStep(comp.Result(bad, x.At)) }); !errors.Is(err, ErrDenied) {
			t.Fatal("revert without proven tree equality or distinct R admitted")
		}
	}
	rollback.TreeEqual, rollback.RollbackCommit = true, r
	last = comp.Result(rollback, comp.At+1)
	putStep(t, b, last)
	if err := b.Change(last.At+1, "release_step", func(x *Tx) error { return x.PutReleaseStep(last.Intent(ReleaseCompensate, x.At)) }); !errors.Is(err, ErrDenied) {
		t.Fatal("duplicate compensation")
	}
	advance(ReleaseRevertFF, stepOK(ReleaseHeads{r, s, base}))
	advance(ReleaseRevertPush, stepOK(ReleaseHeads{r, r, base}))
	advance(ReleaseRestore, stepOK(ReleaseHeads{r, r, base}))
	if _, err := verifyTestState(t, b).ReleaseProof(root.ReleaseBinding); !errors.Is(err, ErrDenied) {
		t.Fatal("restore without probe became a rollback receipt")
	}
	if err := b.Change(last.At+1, "premature", func(x *Tx) error {
		p := root.Candidate
		p.ID, p.At, p.Failed, p.FailureDigest = "P2", x.At, ReleaseDeploy, failed.FailureDigest
		p.Merge, p.Push, p.CI = s, s, s
		x.Put(p)
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatal("premature final proof consumed the failed candidate")
	}
	advance(ReleaseProbe, stepOK(ReleaseHeads{r, r, base}))
	p, err := verifyTestState(t, b).ReleaseProof(root.ReleaseBinding)
	if err != nil || p.Failed != ReleaseDeploy || p.FailureDigest != failed.FailureDigest || p.Rollback != base || p.RollbackCommit != r ||
		p.SHA != s || p.Merge != s || p.Push != s || p.CI != s || p.Deploy != "" || p.Smoke != "" || p.ID != "" {
		t.Fatalf("incorrect reconstruction: %+v, %v", p, err)
	}
	p.ID, p.At = "P2", last.At+1
	bad := p
	bad.FailureDigest = failed.LogSHA256
	if err := b.Change(p.At, "proof", func(x *Tx) error { x.Put(bad); return nil }); !errors.Is(err, ErrDenied) {
		t.Fatal("proof with different failure digest admitted")
	}
	if err := b.Change(p.At, "proof", func(x *Tx) error { x.Put(p); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(p.At+1, "duplicate", func(x *Tx) error {
		duplicate := p
		duplicate.ID, duplicate.At = "P3", x.At
		x.Put(duplicate)
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatal("another proof ID re-finalized the same compensation")
	}
	before := verifyTestState(t, b)
	for _, v := range before.ReleaseSteps {
		cut, err := b.View(v.At)
		if err != nil || cut.LastReleaseStep(v.Project) != v || cut.Proofs[p.ID].ID != "" {
			t.Fatalf("bad release prefix at %d: %v", v.At, err)
		}
	}
	b.Close()
	v, err := Verify(path)
	if err != nil || !reflect.DeepEqual(v.State, before) {
		t.Fatalf("Verify differs from live: %v", err)
	}
	for _, write := range []bool{false, true} {
		options := migrationTestOptions(path, write, func(p, gen string, _ time.Time) (MigrationStore, error) {
			return newTestTelemetryStore(p, gen), nil
		})
		result, err := Migrate(t.Context(), options)
		if err != nil || result.Members["keep.ReleaseSteps"] != len(before.ReleaseSteps) {
			t.Fatalf("migration write=%t lost release steps: %v", write, err)
		}
	}
	after, err := Verify(path)
	if err != nil || !maps.Equal(after.State.ReleaseSteps, before.ReleaseSteps) || !maps.Equal(after.State.Proofs, before.Proofs) || after.State.Proofs["P1"] != legacy.Proofs["P1"] {
		t.Fatalf("migrated receipts differ: %v", err)
	}
}

func TestReleaseProofFailureFieldsRequireAcceptedRootOnColdOpen(t *testing.T) {
	for name, mutate := range map[string]func(*Proof){
		"FailureDigest":  func(p *Proof) { p.FailureDigest = strings.Repeat("1", 64) },
		"RollbackCommit": func(p *Proof) { p.RollbackCommit = strings.Repeat("a", 40) },
	} {
		t.Run(name, func(t *testing.T) {
			b, path, _ := seedReleaseSteps(t)
			state := cloneState(b.live)
			if len(state.ReleaseSteps) != 0 {
				t.Fatal("stale snapshot unexpectedly retained release steps")
			}
			p := state.Proofs["P1"]
			mutate(&p)
			state.Proofs["P1"] = p
			raw, err := marshalProjection(state)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.db.Exec(`UPDATE book_state SET state_json=?,state_sha256=?`,
				raw, projectionDigest(projectionFormat, state.Seq, b.verified.hash, state.Last, raw)); err != nil {
				t.Fatal(err)
			}
			b.Close()
			rejectProjectionOpen(t, path)
		})
	}
	t.Run("legacy empty fields remain readable", func(t *testing.T) {
		b, path, _ := seedReleaseSteps(t)
		b.Close()
		opened, err := OpenExisting(path)
		if err != nil {
			t.Fatal(err)
		}
		opened.Close()
	})
}

func TestReleaseFailedProofRemainsReadableAfterRecoveryAcceptedOnColdOpen(t *testing.T) {
	b, path := openTestBook(t)
	sha, base, rollback := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("f", 40)
	manifest := strings.Repeat("c", 64)
	task := Task{ID: "T1", Project: "agent-catalog", Role: "release", Status: "releasing", SHA: sha}
	candidate := Proof{Task: task.ID, SHA: sha, Base: base, Main: base, Hygiene: sha, Branch: "main", Files: 1,
		Worker: "W1", L1: "C1", L2: "L2", AttemptID: "att-1", ManifestSHA256: manifest}
	if err := b.Change(10, "seed", func(x *Tx) error {
		x.Put(Project{ID: task.Project, Push: true})
		x.Put(task)
		for i, r := range []Run{{ID: candidate.Worker, Role: "worker", Verdict: "DONE", Family: "google"},
			{ID: candidate.L1, Role: "check", Verdict: "DONE"}, {ID: candidate.L2, Role: "critic", Verdict: "APPROVE", Family: "openai"}} {
			r.Task, r.SHA, r.AttemptID, r.ManifestSHA256 = candidate.Task, sha, candidate.AttemptID, candidate.ManifestSHA256
			r.Start, r.End, r.Status = int64(i+1), int64(i+2), "ok"
			x.Put(r)
		}
		x.Put(Check{ID: candidate.L1, Run: candidate.L1, Path: "l1", SHA: sha, Passed: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	root := NewReleaseCandidate(task, candidate, strings.Repeat("d", 64), 11)
	putStep(t, b, root)
	last := root
	advance := func(stage string, e ReleaseEvidence) {
		t.Helper()
		intent := last.Intent(stage, last.At+1)
		putStep(t, b, intent)
		last = intent.Result(e, intent.At+1)
		putStep(t, b, last)
	}
	heads := ReleaseHeads{sha, sha, base}
	advance(ReleaseMerge, stepOK(ReleaseHeads{sha, base, base}))
	advance(ReleasePush, stepOK(heads))
	advance(ReleaseCI, stepOK(heads))
	failed := ReleaseEvidence{Outcome: ReleaseFailed, Observed: heads, EvidenceSHA256: strings.Repeat("1", 64),
		FailureCode: "RELEASE_DEPLOY", FailureDigest: strings.Repeat("2", 64), LogSHA256: strings.Repeat("3", 64)}
	advance(ReleaseDeploy, failed)
	comp := last.Intent(ReleaseCompensate, last.At+1)
	putStep(t, b, comp)
	rollbackEvidence := stepOK(heads)
	rollbackEvidence.TreeEqual, rollbackEvidence.RollbackCommit = true, rollback
	last = comp.Result(rollbackEvidence, comp.At+1)
	putStep(t, b, last)
	advance(ReleaseRevertFF, stepOK(ReleaseHeads{rollback, sha, base}))
	advance(ReleaseRevertPush, stepOK(ReleaseHeads{rollback, rollback, base}))
	advance(ReleaseRestore, stepOK(ReleaseHeads{rollback, rollback, base}))
	advance(ReleaseProbe, stepOK(ReleaseHeads{rollback, rollback, base}))
	proof, err := verifyTestState(t, b).ReleaseProof(root.ReleaseBinding)
	if err != nil || proof.RollbackCommit != rollback || proof.FailureDigest != failed.FailureDigest {
		t.Fatalf("failed release proof did not retain compensation: %+v, %v", proof, err)
	}
	proof.ID, proof.At = "P1", last.At+1
	if err := b.Change(proof.At, "proof", func(x *Tx) error { x.Put(proof); return nil }); err != nil {
		t.Fatal(err)
	}

	recoverySHA := strings.Repeat("9", 40)
	recoveryTask := Task{ID: "T02", Project: task.Project, Parent: task.ID, Role: "recovery", Status: "releasing", SHA: recoverySHA}
	recoveryProof := Proof{Task: recoveryTask.ID, SHA: recoverySHA, Base: base, Main: rollback, Hygiene: recoverySHA,
		Branch: "main", Files: 1, Worker: "W2", L1: "C2", L2: "L2b", AttemptID: "att-2", ManifestSHA256: strings.Repeat("7", 64)}
	recoverySeedAt, recoveryAt := proof.At+1, proof.At+10
	if err := b.Change(recoverySeedAt, "recovery_seed", func(x *Tx) error {
		x.Put(recoveryTask)
		for i, r := range []Run{{ID: recoveryProof.Worker, Role: "worker", Verdict: "DONE", Family: "google"},
			{ID: recoveryProof.L1, Role: "check", Verdict: "DONE"}, {ID: recoveryProof.L2, Role: "critic", Verdict: "APPROVE", Family: "openai"}} {
			r.Task, r.SHA, r.AttemptID, r.ManifestSHA256 = recoveryTask.ID, recoverySHA, recoveryProof.AttemptID, recoveryProof.ManifestSHA256
			r.Start, r.End, r.Status = int64(i+1), int64(i+2), "ok"
			x.Put(r)
		}
		x.Put(Check{ID: recoveryProof.L1, Run: recoveryProof.L1, Path: "l1", SHA: recoverySHA, Passed: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	recoveryRoot := NewReleaseCandidate(recoveryTask, recoveryProof, strings.Repeat("8", 64), recoveryAt)
	putStep(t, b, recoveryRoot)
	b.Close()
	opened, err := OpenExisting(path)
	if err != nil {
		t.Fatalf("cold open rejected valid failed proof after a recovery candidate: %v", err)
	}
	defer opened.Close()
	state := verifyTestState(t, opened)
	if got := state.Proofs["P1"]; got.FailureDigest != failed.FailureDigest || got.RollbackCommit != rollback {
		t.Fatalf("failed compensated proof not readable after cold open: %+v", got)
	}
	if got := state.ReleaseSteps[recoveryRoot.ID]; got.ReleaseBinding != recoveryRoot.ReleaseBinding || got.Stage != ReleaseAccepted {
		t.Fatalf("recovery candidate not persisted after cold open: %+v", got)
	}
}
