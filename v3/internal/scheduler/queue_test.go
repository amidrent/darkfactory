package scheduler

import (
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/release"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRankAndFence(t *testing.T) {
	x := &book.Tx{At: 100}
	l := Limits{Slots: 4, FreeMiB: 16, SlotMiB: 1}
	for i, id := range []string{"a", "b", "c", "d", "e"} {
		p := "a"
		if i == 3 {
			p = "b"
		}
		x.Put(book.Project{ID: p, Rank: map[string]int{"a": 2, "b": 1}[p], Slots: 3})
		v := book.Task{ID: id, Branch: "shared", Project: p, Status: "queued", Priority: 1}
		if i < 2 {
			v.Priority = 5
		}
		if i == 1 || i == 2 {
			v.Deps = []string{string(id[0] - 1)}
		}
		if i == 4 {
			v.Parent = "a"
			v.Role = "recovery"
			v.Priority = 5
		}
		x.Put(v)
	}
	rows := Rank(x.State, l)
	if rows[0].ID != "d" || rows[1].Boost != "b" || rows[1].Priority != 1 || rows[4].Recovery {
		t.Fatal(rows)
	}
	x.Put(book.Proof{ID: "p", SHA: "s", Task: "a", Failed: "deploy", Base: "b", Rollback: "b"})
	x.Put(book.Decision{ID: "D", Task: "e", SHA: "s", Actor: "recovery", Failure: "p"})
	if Proven(x.State, x.Tasks["e"]) {
		t.Fatal("unproven preemption")
	}
	candidate := x.Tasks["e"]
	candidate.Role = "worker"
	x.Put(candidate)
	v, e := Tick(x, l, "a")
	if e != nil || x.Queues["100"].Expected != "d" {
		t.Fatal(e)
	}
	if _, e = Tick(x, l, "e"); e == nil {
		t.Fatal("double writer")
	}
	x.At = v.Until
	if Renew(x, v, true) == nil {
		t.Fatal("stale")
	}
}

func recoveryQueue(t *testing.T) book.State {
	t.Helper()
	base, sha, revert := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	manifest := strings.Repeat("d", 64)
	x := &book.Tx{At: 20}
	x.Put(book.Project{ID: "agent-catalog", Push: true, Slots: 1})
	x.Put(book.Request{ID: "R1", Project: "agent-catalog", Status: "active"})
	x.Put(book.SpecReview{ID: "SR1", Project: "agent-catalog", CaseID: "review", Round: 1, Status: "pass", SpecPath: "spec.md", ManifestSHA256: manifest, At: x.At})
	x.Put(book.Task{ID: "T01", Request: "R1", Project: "agent-catalog", Role: "release", SHA: sha, Status: "releasing",
		Profile: book.ProfileFeature, SpecReviewID: "SR1", Stage3Required: true, RequireSpecReview: true, SecurityAudit: true,
		SpecPath: "spec.md", PlanPath: "plan.md", ReviewMode: "dual", AllowedPaths: []string{"src/a", "src/b"}, DoD: "Repair only the reviewed paths"})
	p := book.Proof{Task: "T01", AttemptID: "att-root", Branch: "main", Main: base, Base: base, SHA: sha, Hygiene: sha,
		Worker: "worker", L1: "check", L2: "critic", L2Spec: "spec_critic", SharedCriticFamily: true, Files: 1, ManifestSHA256: manifest}
	for i, role := range []string{p.Worker, p.L1, p.L2, p.L2Spec} {
		r := book.Run{ID: role, Task: p.Task, Role: role, Start: int64(i + 1), End: int64(i + 2), AttemptID: p.AttemptID,
			SHA: sha, ManifestSHA256: manifest, Status: "ok", Verdict: "DONE", Provider: "agy", Family: "google", Model: "gemini-4-neon"}
		if i >= 2 {
			r.Verdict, r.Provider, r.Family, r.Model = "APPROVE", "codex", "openai", "gpt-6.3-astra"
		}
		x.Put(r)
	}
	x.Put(book.Check{ID: p.L1, Run: p.L1, Path: "check", SHA: sha, Passed: 1})
	next := func() *book.Tx {
		x = &book.Tx{State: x.State, At: x.At + 1}
		return x
	}
	binding, err := release.AcceptCandidate(next(), p, strings.Repeat("e", 64))
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{book.ReleaseMerge, book.ReleasePush, book.ReleaseCI, book.ReleaseDeploy, book.ReleaseCompensate,
		book.ReleaseRevertFF, book.ReleaseRevertPush, book.ReleaseRestore, book.ReleaseProbe} {
		intent, err := release.BeginIntent(next(), binding, stage)
		if err != nil {
			t.Fatal(stage, err)
		}
		e := book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: intent.Expected, EvidenceSHA256: manifest}
		switch stage {
		case book.ReleaseMerge:
			e.Observed.Local = sha
		case book.ReleasePush:
			e.Observed.Remote = sha
		case book.ReleaseDeploy:
			e.Outcome, e.FailureCode, e.FailureDigest, e.LogSHA256 = book.ReleaseFailed, "RELEASE_DEPLOY", manifest, manifest
		case book.ReleaseCompensate:
			e.TreeEqual, e.RollbackCommit = true, revert
		case book.ReleaseRevertFF:
			e.Observed.Local = revert
		case book.ReleaseRevertPush:
			e.Observed.Remote = revert
		}
		if err := release.RecordEvidence(next(), intent, e); err != nil {
			t.Fatal(stage, err)
		}
	}
	failed, err := x.ReleaseProof(binding)
	if err != nil {
		t.Fatal(err)
	}
	if err := release.Record(next(), failed); err != nil {
		t.Fatal(err)
	}
	return x.State
}

func TestProvenRecoveryBindsFailedProofAndReviewedScope(t *testing.T) {
	limits := Limits{Slots: 1, SlotMiB: 1, FreeMiB: 2}
	s := recoveryQueue(t)
	child := s.Tasks["T02"]
	if rows := Rank(s, limits); len(rows) != 1 || !rows[0].Recovery || rows[0].Blocked != "" || !Proven(s, child) || child.SHA != s.Proofs["P1"].RollbackCommit {
		t.Fatalf("valid rollback not dispatchable: %+v", rows)
	}
	for _, field := range []string{"scope", "both scopes", "order", "profile", "DoD", "security", "review", "spec", "plan", "cutover", "feedback",
		"digest", "decision S", "parent S", "start S", "start B", "missing R", "duplicate decision", "duplicate child", "dependency"} {
		t.Run(field, func(t *testing.T) {
			s := recoveryQueue(t)
			c, parent, d, p := s.Tasks["T02"], s.Tasks["T01"], s.Decisions["D1"], s.Proofs["P1"]
			switch field {
			case "scope":
				c.AllowedPaths = nil
			case "both scopes":
				parent.AllowedPaths, c.AllowedPaths = []string{"src/"}, []string{"src/"}
			case "order":
				c.AllowedPaths[0], c.AllowedPaths[1] = c.AllowedPaths[1], c.AllowedPaths[0]
			case "profile":
				c.Profile = book.ProfileQuick
			case "DoD":
				c.DoD = ""
			case "security":
				c.SecurityAudit = false
			case "review":
				c.ReviewMode = "code_only"
			case "spec":
				c.SpecReviewID = ""
			case "plan":
				c.PlanPath = "different.md"
			case "cutover":
				c.Stage3Required = false
			case "feedback":
				c.Feedback += " extra"
			case "digest":
				p.FailureDigest = strings.Repeat("e", 64)
			case "decision S":
				d.SHA = c.SHA
			case "parent S":
				parent.SHA = c.SHA
			case "start S":
				c.SHA = p.SHA
			case "start B":
				c.SHA = p.Base
			case "missing R":
				p.RollbackCommit = ""
			case "duplicate decision":
				s.Decisions["D2"] = book.Decision{ID: "D2", Actor: "recovery", Task: "T03", Failure: p.ID}
			case "duplicate child":
				s.Tasks["T03"] = book.Task{ID: "T03", Parent: parent.ID, Role: "recovery"}
			case "dependency":
				c.Deps = []string{"T01"}
			}
			s.Tasks[c.ID], s.Tasks[parent.ID], s.Decisions[d.ID], s.Proofs[p.ID] = c, parent, d, p
			if Proven(s, c) || Rank(s, limits)[0].Recovery {
				t.Fatal("interchangeable recovery grant")
			}
		})
	}
}

func TestProvenHistoricalRollbackNeverDispatches(t *testing.T) {
	s := recoveryQueue(t)
	p, d, c := s.Proofs["P1"], s.Decisions["D1"], s.Tasks["T02"]
	s.ReleaseSteps = nil
	p.RollbackCommit, p.FailureDigest, d.Kind, d.Ref = "", "", "", ""
	c.SHA, c.PinnedMain, c.BaseAfterDeps, c.Feedback = p.SHA, "", "", p.Failed
	c.Status = "done"
	s.Proofs[p.ID], s.Decisions[d.ID], s.Tasks[c.ID] = p, d, c
	if !Proven(s, c) {
		t.Fatal("historical recovery is no longer readable")
	}
	c.Status = "queued"
	s.Tasks[c.ID] = c
	limits := Limits{Slots: 1, SlotMiB: 1, FreeMiB: 2}
	if Proven(s, c) || Rank(s, limits)[0].Blocked != "proof" {
		t.Fatal("legacy proof cannot grant a lease")
	}
	if _, err := Tick(&book.Tx{State: s, At: 100}, limits, c.ID); err != book.ErrDenied {
		t.Fatal("legacy recovery acquired publication authority")
	}
}

func TestGrantLocalHandoff(t *testing.T) {
	limits := Limits{Slots: 2, FreeMiB: 4, SlotMiB: 1}
	issue := func(at int64) book.Lease {
		t.Helper()
		x := &book.Tx{At: at}
		x.Put(book.Project{ID: "p", Slots: 2})
		x.Put(book.Task{ID: "a", Project: "p", Branch: "b", Status: "queued"})
		l, err := Tick(x, limits, "")
		if at == math.MaxInt64 {
			if err != book.ErrDenied || len(x.Leases) != 0 || len(x.Queues) != 0 || x.Tasks["a"].Status != "queued" {
				t.Fatal("overflow must not grant a lease", err)
			}
			return l
		}
		if err != nil || l.Token == "" || l.Until-at != 30_000 {
			t.Fatal("invalid grant", err)
		}
		return l
	}
	issue(math.MaxInt64)
	l := issue(time.Now().UnixMilli())
	bad := l
	bad.ID = "other"
	if _, err := TakeGrant(bad); err != book.ErrDenied {
		t.Fatal("cross-task handoff", err)
	}
	var claimed atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			deadline, err := TakeGrant(l)
			if err == nil {
				if deadline == deadline.Round(0) || deadline.UnixMilli() > l.Until || time.Until(deadline) > LeaseDuration {
					t.Error("handoff lost monotonic time or extended the grant")
				}
				claimed.Add(1)
			} else if err != book.ErrDenied {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if claimed.Load() != 1 {
		t.Fatalf("got %d owners", claimed.Load())
	}
	if _, err := TakeGrant(issue(1)); err != book.ErrDenied {
		t.Fatal("expired durable grant became live", err)
	}
	l = issue(time.Now().UnixMilli())
	FenceGrant(l)
	if _, err := TakeGrant(l); err != book.ErrDenied {
		t.Fatal("took over a previous controller's grant", err)
	}
}

func TestTaskHoldBlocksWriter(t *testing.T) {
	const bookDir = "book-a"
	l := Limits{Slots: 2, SlotMiB: 1, FreeMiB: 10, BookDir: bookDir}
	x := &book.Tx{At: 100}
	x.Put(book.Project{ID: "p", Slots: 2})
	x.Put(book.Task{ID: "a", Project: "p", Branch: "b", Status: "queued"})
	HoldTask(bookDir, "p", "a")
	t.Cleanup(func() { ReleaseTask(bookDir, "p", "a") })
	if rows := Rank(x.State, l); len(rows) != 1 || rows[0].Blocked != "writer" {
		t.Fatal("held task pin did not block writer", rows)
	}
	if lease, err := Tick(x, l, ""); err != nil || lease.Token != "" || x.Tasks["a"].Status != "queued" {
		t.Fatal("held task pin minted a lease", lease, err)
	}
	ReleaseTask(bookDir, "p", "a")
	if rows := Rank(x.State, l); len(rows) != 1 || rows[0].Blocked != "" {
		t.Fatal("released task pin stayed blocked", rows)
	}
	x.At = 101
	if lease, err := Tick(x, l, ""); err != nil || lease.ID != "a" || lease.Token == "" || x.Tasks["a"].Status != "running" {
		t.Fatal("released task pin was not dispatched", lease, err)
	}
}

func TestTaskHoldScopedByBook(t *testing.T) {
	const (
		bookA = "/books/a/data"
		bookB = "/books/b/data"
	)
	lA := Limits{Slots: 2, SlotMiB: 1, FreeMiB: 10, BookDir: bookA}
	lB := Limits{Slots: 2, SlotMiB: 1, FreeMiB: 10, BookDir: bookB}
	seed := func() *book.Tx {
		x := &book.Tx{At: 100}
		x.Put(book.Project{ID: "p", Slots: 2})
		x.Put(book.Task{ID: "a", Project: "p", Branch: "b", Status: "queued"})
		return x
	}
	HoldTask(bookA, "p", "a")
	t.Cleanup(func() { ReleaseTask(bookA, "p", "a") })
	if rows := Rank(seed().State, lA); len(rows) != 1 || rows[0].Blocked != "writer" {
		t.Fatal("Book A hold did not block its own writer", rows)
	}
	xB := seed()
	if rows := Rank(xB.State, lB); len(rows) != 1 || rows[0].Blocked != "" {
		t.Fatal("Book A hold leaked into independent Book B", rows)
	}
	if lease, err := Tick(xB, lB, ""); err != nil || lease.ID != "a" || lease.Token == "" {
		t.Fatal("independent Book B was fenced by Book A hold", lease, err)
	}
	if lease, err := Tick(seed(), lA, ""); err != nil || lease.Token != "" {
		t.Fatal("Book A dispatched its held task", lease, err)
	}
	// A second handle to the same Book identity shares the hold, while a
	// callback-free projection (no live Book key) is never blocked by it.
	if rows := Rank(seed().State, Limits{Slots: 2, SlotMiB: 1, FreeMiB: 10}); len(rows) != 1 || rows[0].Blocked != "" {
		t.Fatal("Book identity-free projection consulted runtime holds", rows)
	}
	ReleaseTask(bookA, "p", "a")
	if lease, err := Tick(seed(), lA, ""); err != nil || lease.ID != "a" || lease.Token == "" {
		t.Fatal("released Book A remained fenced", lease, err)
	}
}

func TestRenewDoesNotWriteOrExtend(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	l := book.Lease{ID: "a", Project: "p", Branch: "b", Token: "held", Until: 30_001, Run: "r", Runs: []string{"r"}}
	if err := b.Change(1, "grant", func(x *book.Tx) error { x.Put(l); return nil }); err != nil {
		t.Fatal(err)
	}
	for _, at := range []int64{8001, 16001, 24001} {
		if err := b.Change(at, "heartbeat", func(x *book.Tx) error { return Renew(x, l, false) }); err != nil {
			t.Fatal(err)
		}
	}
	s, err := b.View(0)
	if err != nil || s.Seq != 1 || s.Last != 1 || s.Leases[l.ID].Until != l.Until {
		t.Fatal("renewal was durable", err)
	}
	s.Projects = map[string]book.Project{"p": {Slots: 2}}
	s.Tasks = map[string]book.Task{"other": {ID: "other", Project: "p", Branch: "b", Status: "queued"}}
	s.Last = l.Until + 1
	if rows := Rank(s, Limits{Slots: 2, SlotMiB: 1, FreeMiB: 10}); len(rows) != 1 || rows[0].Blocked != "writer" {
		t.Fatal("elapsed timestamp unlocked a branch", rows)
	}
	for _, finish := range []bool{false, true} {
		for _, field := range []string{"branch", "project", "deadline", "owner"} {
			bad := l
			switch field {
			case "branch":
				bad.Branch = "other"
			case "project":
				bad.Project = "other"
			case "deadline":
				bad.Until++
			case "owner":
				bad.Token = ""
			}
			if err := b.Change(2, "stale", func(x *book.Tx) error { return Renew(x, bad, finish) }); err != book.ErrDenied {
				t.Fatal("mismatched grant", field, err)
			}
		}
		if err := b.Change(l.Until, "expired", func(x *book.Tx) error { return Renew(x, l, finish) }); err != book.ErrDenied {
			t.Fatal("stale grant accepted", err)
		}
	}
	if err := b.Change(l.Until-1, "finish", func(x *book.Tx) error { return Renew(x, l, true) }); err != nil {
		t.Fatal(err)
	}
	s, err = b.View(0)
	v := s.Leases[l.ID]
	if err != nil || s.Seq != 2 || v.Token != "" || v.Until != 0 || v.Run != "r" || len(v.Runs) != 1 || v.Runs[0] != "r" {
		t.Fatal("release lost binding or wrote extra events", err)
	}
}

func TestDecisionSHA256Canonical(t *testing.T) {
	s := book.State{
		Projects: map[string]book.Project{"z": {Slots: 1}, "a": {Slots: 3}},
		Leases: map[string]book.Lease{
			"b": {Project: "z", Branch: "a", Token: "held", Until: 100},
			"c": {Project: "a", Branch: "z", Token: "held"},
			"a": {Project: "a", Branch: "b", Token: "held"},
			"d": {Project: "a", Branch: "a"},
		},
	}
	q := book.Queue{ID: "snapshot", At: 200, Free: 400, Quota: map[string]int{"seat": 73},
		Rows: []book.Candidate{
			{ID: "z", Rank: 1, Priority: 2, Boost: "y", Recovery: true},
			{ID: "a", Blocked: "deps", Needs: []string{"z", "b"}},
		}, Expected: "z", Chosen: "a", Killed: true, Slots: 4, SlotMiB: 8,
	}
	// Pin the projection for offline replay, independently of the encoder.
	const canonical = `{"Rows":[{"ID":"z","Boost":"y","Blocked":"","Priority":2,"Rank":1,"Recovery":true,"Needs":[]},` +
		`{"ID":"a","Boost":"","Blocked":"deps","Priority":0,"Rank":0,"Recovery":false,"Needs":["z","b"]}],` +
		`"Expected":"z","Chosen":"a","Killed":true,"Slots":4,"SlotMiB":8,"ProjectSlots":{"a":3,"z":1},` +
		`"Occupied":[["a","b","a"],["a","z","c"],["z","a","b"]]}`
	want := fmt.Sprintf("%x", sha256.Sum256([]byte(canonical)))
	for range 10 {
		got, err := DecisionSHA256(s, q)
		if err != nil || got != want {
			t.Fatalf("decision digest %q, want %q: %v", got, want, err)
		}
		q.Rows[0].Needs = []string{}
		q.At++
		q.Free++
		q.Quota["seat"]++
	}
	q.Rows = nil
	empty, err := DecisionSHA256(s, q)
	q.Rows = []book.Candidate{}
	if got, e := DecisionSHA256(s, q); err != nil || e != nil || got != empty || got == want {
		t.Fatal("nil and empty rows must normalize to the same distinct key", err, e)
	}
}

func TestTickDecisionTransitions(t *testing.T) {
	x := &book.Tx{}
	x.Put(book.Project{ID: "p", Slots: 1})
	l := Limits{Slots: 3, SlotMiB: 1, FreeMiB: 10}
	check := func(name string, write bool) {
		t.Helper()
		x.At++
		lease, err := Tick(x, l, "")
		q, ok := x.Queues[fmt.Sprint(x.At)]
		if err != nil || lease.Token != "" || ok != write || ok && q.DecisionSHA256 == "" {
			t.Fatalf("%s: write=%t, want %t, err=%v", name, ok, write, err)
		}
	}
	check("initial idle", false)
	l.Killed = true
	check("stop", true)
	check("same stop", false)
	l.Killed = false
	check("resume", true)
	l.Slots++
	check("global slots", true)
	l.SlotMiB++
	check("slot size", true)
	x.Put(book.Project{ID: "p", Slots: 2})
	check("project slots", true)
	v := book.Lease{ID: "a", Project: "p", Branch: "b", Token: "held", Until: 1}
	x.Put(v)
	check("occupied even past deadline", true)
	v.Until, v.Token, v.Run = 1000, "renewed", "run"
	x.Put(v)
	check("same owner", false)
	v.Branch = "other"
	x.Put(v)
	check("branch changed", true)
	v.Project = "other"
	x.Put(v)
	check("project changed", true)
	x.Put(book.Lease{ID: v.ID})
	v.ID = "b"
	x.Put(v)
	check("task changed", true)
	x.Put(book.Lease{ID: v.ID})
	check("last release", true)
	check("continued idle", false)
	// A matching older snapshot must not mask a more recent legacy one.
	x.At++
	x.Put(book.Queue{ID: "legacy", At: x.At, Slots: l.Slots, SlotMiB: l.SlotMiB})
	check("missing legacy key", true)
	check("key established", false)
	x.Put(book.Queue{ID: "tie", At: x.At - 1})
	check("ambiguous latest", true)
	check("unambiguous latest", false)
}

func TestTickProjectGuards(t *testing.T) {
	x := &book.Tx{At: 1}
	x.Put(book.Project{ID: "p", Slots: 1})
	l := Limits{Slots: 1, SlotMiB: 1, FreeMiB: 10}
	x.Put(book.Lease{ID: "held", Project: "p", Branch: "b", Token: "held"})
	if _, err := TickProject(x, l, "p"); err != nil || len(x.Queues) != 1 {
		t.Fatal("initial occupied slot mistaken for empty idle", err)
	}
	x.At++
	x.Put(book.Lease{ID: "held"})
	x.Put(book.Task{ID: "task", Project: "p", Branch: "b", Status: "queued"})
	if _, err := TickProject(x, l, ""); err != book.ErrDenied {
		t.Fatal("empty project must not authorize a global grant", err)
	}
	// An invalid comparison input must fail before staging any grant facts.
	x.Put(book.Project{ID: "\xff", Slots: 1})
	if _, err := TickProject(x, l, "p"); err == nil || x.Tasks["task"].Status != "queued" ||
		x.Leases["task"].Token != "" || len(x.Queues) != 1 {
		t.Fatal("invalid digest input produced a partial grant", err)
	}
}

func TestTickTenThousandNoOps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store", "book.db")
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Change(1, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "p", Slots: 1})
		x.Put(book.Task{ID: "t", Project: "p", Branch: "b", Status: "queued"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	l := Limits{Slots: 1, SlotMiB: 10, FreeMiB: 10, Quota: map[string]int{}}
	l.QuotaReady = func(book.Task) bool { return l.Quota["seat"] >= 5 }
	run := func(at int64, ticks int) {
		t.Helper()
		if err := b.Change(at, "dispatch", func(x *book.Tx) error {
			for range ticks {
				l.FreeMiB++
				l.Quota["seat"] = (l.Quota["seat"] + 1) % 5
				if _, err := Tick(x, l, ""); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(at, err)
		}
	}
	run(2, 1)
	// Amortize SQLite schema checks under -race. A single Put anywhere in
	// a batch makes its patch nonempty and advances the event count.
	for i := range 100 {
		run(2+int64(i+1)*15_001, 100)
	}
	b.Close()
	b, err = book.OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	run(0, 1) // The first tick after restart must also be a no-op.
	if n, err := b.Count(); err != nil || n != 2 {
		t.Fatalf("seed + baseline: got %d events: %v", n, err)
	}
	s, err := b.View(0)
	q := s.Queues["2"]
	if err != nil || s.Seq != 2 || s.Last != 2 || len(q.Rows) != 1 || q.Rows[0].Blocked != "quota" {
		t.Fatalf("unstable baseline: seq=%d last=%d queue=%+v err=%v", s.Seq, s.Last, q, err)
	}
	if got, err := DecisionSHA256(s, q); err != nil || got != q.DecisionSHA256 {
		t.Fatalf("reopened digest %q, stored %q: %v", got, q.DecisionSHA256, err)
	}
}

func TestRepeatedGrantAndDeviationAreAtomic(t *testing.T) {
	for _, actual := range []string{"a", "b"} {
		t.Run(actual, func(t *testing.T) {
			b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if err := b.Change(1, "seed", func(x *book.Tx) error {
				x.Put(book.Project{ID: "p", Slots: 1})
				for _, id := range []string{"a", "b"} {
					x.Put(book.Task{ID: id, Branch: id, Project: "p", Status: "queued"})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			limits := Limits{Slots: 1, SlotMiB: 1, FreeMiB: 10}
			if err := b.Change(2, "dispatch", func(x *book.Tx) error {
				_, err := Tick(x, limits, "unknown")
				return err
			}); err != book.ErrDenied {
				t.Fatal("invalid override", err)
			}
			var lastToken, lastKey string
			for _, at := range []int64{2, 4} {
				var lease book.Lease
				if err := b.Change(at, "dispatch", func(x *book.Tx) error {
					var err error
					lease, err = Tick(x, limits, actual)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				s, err := b.View(at)
				q := s.Queues[fmt.Sprint(at)]
				if err != nil || s.Seq != int(at) || q.Expected != "a" || q.Chosen != actual || s.Tasks[actual].Status != "running" ||
					lease.Token == "" || lease.Token == lastToken || s.Leases[actual].Token != lease.Token {
					t.Fatalf("non-atomic grant at %d: seq=%d queue=%+v err=%v", at, s.Seq, q, err)
				}
				key, err := DecisionSHA256(s, q)
				if err != nil || q.DecisionSHA256 != key || at == 4 && key != lastKey {
					t.Fatal("grant digest must include post-allocation ownership, not token", err)
				}
				lastToken, lastKey = lease.Token, key
				if err := b.Change(at+1, "rework", func(x *book.Tx) error {
					task := x.Tasks[actual]
					task.Status = "rework"
					x.Put(task)
					return Renew(x, lease, true)
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
