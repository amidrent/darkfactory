package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"df3/internal/book"
	"df3/internal/release"
)

type milestoneFixture struct {
	db, pin, evidence string
	key               ed25519.PrivateKey
	trust             milestoneTrust
	migration         book.MigrationReceipt
	proofs            []string
}

func milestonePutJSON(t *testing.T, path string, v any) {
	t.Helper()
	p, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, p, 0600); err != nil {
		t.Fatal(err)
	}
}

func milestoneSnapshot(t *testing.T, path string) book.VerifyResult {
	t.Helper()
	v, err := book.Verify(path)
	if err != nil || checkBookProofs(v.State) != nil {
		t.Fatalf("full Book verification: %v (%d proofs)", err, v.Proofs)
	}
	return v
}

// Exercise the real reducer, publication journal, Green and arbitration
// validators, without invoking a transport or using a production identity.
func seedMilestone(t *testing.T, newOptimization bool) milestoneFixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := milestoneFixture{db: bookVerifyPath(t), pin: filepath.Join(dir, "trust"), evidence: filepath.Join(dir, "matrix"), key: key,
		trust: milestoneTrust{SignerKey: hex.EncodeToString(pub), FrozenAtMS: 1000}}
	b, err := book.Open(f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	at := int64(600)
	change := func(kind string, fn func(*book.Tx) error) {
		t.Helper()
		at++
		if err := b.Change(at, kind, fn); err != nil {
			t.Fatalf("%s at %d: %v", kind, at, err)
		}
	}
	projects := slices.Concat(retainedProjects, usefulProjects)
	spec := func(x *book.Tx, tag, project string) {
		x.Put(book.SpecReview{ID: "SR" + tag, CaseID: "case" + tag, Project: project, SpecPath: "spec.md", PlanPath: "plan.json",
			ManifestSHA256: milestoneDigest("spec" + tag), Status: "pass", At: x.At, Round: 1})
	}
	candidate := func(x *book.Tx, n int, project string, legacy bool) book.Proof {
		tag := fmt.Sprint(n)
		sha, base := milestoneDigest("commit" + tag)[:40], milestoneDigest("base" + tag)[:40]
		p := book.Proof{Task: "T" + tag, SHA: sha, Base: base, Main: base, Branch: "main", Hygiene: sha, Worker: "W" + tag, L1: "C" + tag,
			Files: 1, L2: "L" + tag, AttemptID: "attempt-" + tag}
		if project == "music-restoration" {
			p.Branch = "master"
		}
		task := book.Task{ID: p.Task, Project: project, Profile: book.ProfileFeature, Role: "worker", Status: "done", SHA: sha}
		start := int64(20)
		if !legacy {
			start = x.SpecReviews["SR"+tag].At + 100
			task.Created, task.Stage3Required, task.RequireSpecReview = start-50, true, true
			task.SpecPath, task.PlanPath, task.SpecReviewID = "spec.md", "plan.json", "SR"+tag
			task.DoD, task.AllowedPaths, task.Request = "real workflow", []string{"tool.go"}, "R"+tag
			if project == "darkfactory" || project == "hilbert-agent" || !release.Allowed(project) {
				task.Profile = book.ProfileHardened
			}
			if release.Allowed(project) {
				task.Role, task.Status, task.Release = "release", "releasing", "unverified"
				if task.Profile == book.ProfileHardened {
					x.Put(book.Question{ID: "Q" + tag, Project: project, Task: p.Task, Kind: "release_confirm", Status: "answered", SHA: sha, At: 1300})
					x.Put(book.Decision{ID: "D" + tag, Actor: "owner", Task: p.Task, Question: "Q" + tag, SHA: sha, At: 1301})
				}
			}
			p.ManifestSHA256, p.L2Spec = milestoneDigest("spec"+tag), "S"+tag
			x.Put(book.Request{ID: task.Request, Project: project, Status: "done"})
		}
		x.Put(task)
		run := func(id, role, provider, family, model, verdict, target string, delta int64) {
			x.Put(book.Run{ID: id, Task: p.Task, AttemptID: p.AttemptID, SHA: sha, ManifestSHA256: p.ManifestSHA256,
				Role: role, Provider: provider, Family: family, Model: model, Verdict: verdict, ArbiterTargetRunID: target,
				Start: start + delta, End: start + delta + 10, Status: "ok", TokensKnown: true, TokensIn: 8, UsageSource: "unknown"})
		}
		run(p.Worker, "worker", "agy", "google", "gemini-4-neon", "DONE", "", 0)
		run(p.L1, "check", "local", "local", "command", "DONE", "", 10)
		x.Put(book.Check{ID: p.L1, Run: p.L1, Path: "l1_cmd", SHA: sha, Passed: 1})
		verdict := "APPROVE"
		if !legacy {
			run(p.L2Spec, "spec_critic", "pi", "deepseek", "deepseek-v4.1-flash", "APPROVE", "", 20)
			if project == "darkfactory" {
				p.Arbiter, verdict = "A"+tag, "DEADLOCK"
				run(p.Arbiter, "arbiter", "agy", "anthropic", "claude-opus-5.5", "APPROVE", p.L2, 30)
			}
		}
		run(p.L2, "critic", "codex", "openai", "gpt-6.3-astra", verdict, "", 20)
		return p
	}
	change("spec", func(x *book.Tx) error {
		for _, project := range projects {
			x.Put(book.Project{ID: project, Push: release.Allowed(project)})
		}
		x.Put(book.Project{ID: "moml-course"})
		spec(x, "64", "optimization")
		return nil
	})
	at = 900
	change("baseline", func(x *book.Tx) error {
		for n := 1; n <= 64; n++ {
			project := retainedProjects[(n-1)%len(retainedProjects)]
			switch n {
			case 63:
				project = "moml-course"
			case 64:
				project = "optimization" // fully reviewed, but frozen
			}
			p := candidate(x, n, project, n != 64)
			p.ID, p.At = fmt.Sprintf("P%d", n), x.At
			x.Put(p)
			f.trust.ProofIDs = append(f.trust.ProofIDs, p.ID)
		}
		return nil
	})
	at = 1010
	change("migration_receipt", func(x *book.Tx) error {
		head := milestoneDigest("legacy")
		f.migration = book.MigrationReceipt{ID: head, SourceHeadSHA256: head, BackupSHA256: milestoneDigest("backup"),
			KeptRows: x.Seq, SourceSeq: x.Seq + 3, DroppedTelemetryRows: 3, PolicyVersion: "dfc-split-v1", AtMs: x.At}
		x.Put(f.migration)
		return nil
	})
	at = 1100
	change("spec", func(x *book.Tx) error {
		spec(x, "75", "moml-course")
		for i, project := range projects {
			tag := fmt.Sprint(65 + i)
			spec(x, tag, project)
			if _, _, err := x.StartTrack(book.TrackRun{ID: fmt.Sprintf("%032x", i+1), Project: project, Kind: "research",
				Provider: "none", Family: "none", Model: "none", Start: x.At}, milestoneDigest("start"+tag)); err != nil {
				return err
			}
		}
		return nil
	})
	var candidates []book.Proof
	at = 1400
	change("reviews", func(x *book.Tx) error {
		for i, project := range projects {
			if project == "optimization" && !newOptimization {
				candidates = append(candidates, x.Proofs["P64"])
			} else {
				candidates = append(candidates, candidate(x, 65+i, project, false))
			}
			if _, _, err := x.FinishTrack(book.TrackRun{ID: fmt.Sprintf("%032x", i+1), Project: project, Status: book.TrackStatusOK,
				SummaryCode: book.TrackSummaryCompleted, Exit: new(0), End: x.At, DurationMS: 300}, milestoneDigest("end"+project)); err != nil {
				return err
			}
		}
		return nil
	})
	for i, p := range candidates {
		project := projects[i]
		if p.ID != "" { // already recorded before the freeze
			f.proofs = append(f.proofs, p.ID)
			continue
		}
		f.proofs = append(f.proofs, fmt.Sprintf("P%d", 65+i))
		if !release.Allowed(project) {
			change("accepted", func(x *book.Tx) error {
				p.ID, p.At = f.proofs[i], x.At
				x.Put(p)
				return nil
			})
			continue
		}
		var binding book.ReleaseBinding
		change("release_step", func(x *book.Tx) (err error) {
			binding, err = release.AcceptCandidate(x, p, milestoneDigest("target"+project))
			return err
		})
		heads := book.ReleaseHeads{Local: p.Base, Remote: p.Base, Deployed: p.Base}
		for _, stage := range []string{book.ReleaseMerge, book.ReleasePush, book.ReleaseCI, book.ReleaseDeploy, book.ReleaseSmoke} {
			var intent book.ReleaseStep
			change("release_step", func(x *book.Tx) (err error) {
				intent, err = release.BeginIntent(x, binding, stage)
				return err
			})
			switch stage {
			case book.ReleaseMerge:
				heads.Local = p.SHA
			case book.ReleasePush:
				heads.Remote = p.SHA
			case book.ReleaseDeploy:
				heads.Deployed = p.SHA
			}
			change("release_step", func(x *book.Tx) error {
				return release.RecordEvidence(x, intent, book.ReleaseEvidence{Outcome: book.ReleaseOK, Observed: heads, EvidenceSHA256: milestoneDigest(project + stage)})
			})
		}
		change("release", func(x *book.Tx) error {
			observed, err := x.ReleaseProof(binding)
			if err != nil {
				return err
			}
			return release.Record(x, observed)
		})
	}
	change("unrelated", func(x *book.Tx) error {
		p := candidate(x, 75, "moml-course", false)
		p.ID, p.At = fmt.Sprintf("P%d", len(x.Proofs)+1), x.At
		x.Put(p)
		_, _, err := x.StartTrack(book.TrackRun{ID: fmt.Sprintf("%032x", 11), Project: "moml-course", Kind: "research",
			Provider: "none", Family: "none", Model: "none", Start: x.At}, milestoneDigest("unrelated start"))
		return err
	})
	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	f.trust.CohortSHA256 = f.trust.baseline(s, f.migration)
	milestonePutJSON(t, f.pin, f.trust)
	return f
}

func (f milestoneFixture) manifest(t *testing.T, v book.VerifyResult, phase string) book.MilestoneManifest {
	t.Helper()
	s := v.State
	m := book.MilestoneManifest{Phase: phase, SourceHead: v.HeadSHA256, BuildSHA: s.Proofs[f.proofs[0]].SHA,
		ProofIDs: slices.Clone(f.proofs), ObservedAtMS: time.Now().UnixMilli()}
	for _, slot := range []string{"hub", "worker", "peer-1", "peer-2"} {
		m.Hosts = append(m.Hosts, book.MilestoneHost{ID: slot, ObservedAt: [2]int64{m.ObservedAtMS - 3600000, m.ObservedAtMS - 1000},
			Units: 3, Timers: 1, SHA256: milestoneDigest(phase + slot)})
	}
	checks := m1Checks
	if phase == "M2" {
		checks = m2Checks
	}
	for _, name := range slices.Concat(commonMilestoneChecks, checks) {
		c := book.MilestoneCheck{Name: name, Passed: true, SHA256: milestoneDigest(phase + name)}
		switch name {
		case "book.verify":
			c.SHA256 = v.StateSHA256
		case "fleet.restart_timer_cycle":
			hosts, _ := json.Marshal(m.Hosts)
			report := `{"schema":"df-fleet-acceptance.v1","ok":true,"code":"pass","passed":4,"hosts":` + string(hosts) + `}`
			c.SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(report)))
		case "portfolio.baseline":
			c.SHA256 = f.trust.baseline(s, f.migration)
		case "book.cutover":
			c.SHA256 = f.migration.SourceHeadSHA256
		case "book.backup":
			c.SHA256 = f.migration.BackupSHA256
		case "book.rehearsal":
			c.DurationMS = 59999
		case "usage.pi", "usage.codex", "usage.agy", "usage.opencode":
			c.RunID = map[string]string{"usage.pi": "S65", "usage.codex": "L65", "usage.agy": "W65", "usage.opencode": "W66"}[name]
		case "tracking.launch_finish":
			c.SHA256 = milestoneTracking(s, f.trust.FrozenAtMS)
		case "arbitration.live":
			rows := release.ArbitrationEvidence(s)
			if len(rows) != 1 {
				t.Fatal("expected one qualifying arbitration")
			}
			c.SHA256 = milestoneDigest(rows[0])
		case "m1.seal":
			if prior, ok := s.MilestoneFor("M1"); ok {
				c.SHA256 = prior.ManifestSHA256
			}
		}
		m.Checks = append(m.Checks, c)
	}
	for _, id := range m.ProofIDs {
		p := s.Proofs[id]
		project := s.Tasks[p.Task].Project
		a := book.MilestoneArtifact{Project: project, ProofID: id, SHA: p.SHA, ManifestSHA256: p.ManifestSHA256,
			DiffSHA256: milestoneDigest(id + "diff"), BeforeSHA256: milestoneDigest(id + "before"), AfterSHA256: milestoneDigest(id + "after"),
			RollbackSHA256: milestoneDigest(id + "rollback"), OwnerSHA256: milestoneDigest(id + "owner"),
			Delivery: "local_locked", DeliverySHA256: milestoneDigest(id + "locked")}
		if release.Allowed(project) {
			a.Delivery, a.DeliverySHA256 = "native", s.LastReleaseStep(project).EvidenceSHA256
		}
		m.Artifacts = append(m.Artifacts, a)
	}
	for i, c := range m.Checks {
		for j, a := range m.Artifacts[4:] {
			if c.Name == fmt.Sprintf("useful.m1-%d", 61+j) {
				m.Checks[i].SHA256 = milestoneDigest(a)
			}
		}
	}
	return m
}

func (f milestoneFixture) sign(m book.MilestoneManifest) milestoneEvidence {
	return milestoneEvidence{m, hex.EncodeToString(ed25519.Sign(f.key, m.SigningBytes()))}
}

func (f milestoneFixture) run(t *testing.T, phase string, success bool, extra ...string) string {
	t.Helper()
	args := append([]string{"--phase", phase, "--book", f.db, "--evidence", f.evidence, "--json"}, extra...)
	var out bytes.Buffer
	err := runMilestoneWithTrust(t.Context(), args, &out, f.pin)
	if !success {
		if err == nil || !strings.Contains(err.Error(), "MILESTONE_BLOCKED") || out.String() != "{\"ok\":false,\"code\":\"MILESTONE_BLOCKED\",\"retryable\":false}\n" {
			t.Fatalf("not safely blocked: %v %s", err, out.String())
		}
		return ""
	}
	if err != nil || !json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"ok":true`) || strings.Contains(out.String(), f.trust.SignerKey) || strings.Contains(out.String(), "P65") {
		t.Fatalf("milestone result: %v %s", err, out.String())
	}
	return out.String()
}

func testMilestoneMatrix(t *testing.T, f milestoneFixture, v book.VerifyResult) {
	t.Helper()
	// Each perturbation is freshly signed: a successful signature check must
	// not hide an incomplete or inconsistent acceptance matrix.
	for _, name := range slices.Concat(commonMilestoneChecks, m1Checks) {
		t.Run("missing-"+name, func(t *testing.T) {
			m := f.manifest(t, v, "M1")
			m.Checks = slices.DeleteFunc(m.Checks, func(c book.MilestoneCheck) bool { return c.Name == name })
			seal, err := book.NewMilestone(m, f.trust.SignerKey, f.sign(m).Signature)
			if err == nil && completeChecks(seal) {
				t.Fatal("missing gate accepted")
			}
		})
	}
	for name, mutate := range map[string]func(*book.MilestoneManifest){
		"proxy-counter":     func(m *book.MilestoneManifest) { m.Checks[0].Name = "green_count" },
		"false":             func(m *book.MilestoneManifest) { m.Checks[1].Passed = false },
		"duplicate-check":   func(m *book.MilestoneManifest) { m.Checks[1].Name = m.Checks[0].Name },
		"reused-receipt":    func(m *book.MilestoneManifest) { m.Checks[1].SHA256 = m.Checks[0].SHA256 },
		"bad-head":          func(m *book.MilestoneManifest) { m.SourceHead = milestoneDigest("other") },
		"bad-build":         func(m *book.MilestoneManifest) { m.BuildSHA = m.Artifacts[1].SHA },
		"future":            func(m *book.MilestoneManifest) { m.ObservedAtMS += 60000 },
		"stale":             func(m *book.MilestoneManifest) { m.ObservedAtMS -= 901000 },
		"missing-host":      func(m *book.MilestoneManifest) { m.Hosts = m.Hosts[:3] },
		"duplicate-host":    func(m *book.MilestoneManifest) { m.Hosts[1].ID = "hub" },
		"host-one-cycle":    func(m *book.MilestoneManifest) { m.Hosts[1].ObservedAt[1] = m.Hosts[1].ObservedAt[0] },
		"host-other-report": func(m *book.MilestoneManifest) { m.Hosts[2].SHA256 = milestoneDigest("not the verified report") },
		"host-stale": func(m *book.MilestoneManifest) {
			m.Hosts[0].ObservedAt[1] = m.ObservedAtMS - 901000
			for i, c := range m.Checks {
				if c.Name == "fleet.restart_timer_cycle" {
					m.Checks[i].SHA256 = fleetAcceptanceDigest(m.Hosts)
				}
			}
		},
		"duplicate-project": func(m *book.MilestoneManifest) { m.Artifacts[3].Project = m.Artifacts[2].Project },
		"missing-project":   func(m *book.MilestoneManifest) { m.Artifacts = m.Artifacts[1:] },
		"old-proof":         func(m *book.MilestoneManifest) { m.Artifacts[4].ProofID, m.ProofIDs[4] = "P1", "P1" },
		"duplicate-proof":   func(m *book.MilestoneManifest) { m.Artifacts[2].ProofID, m.ProofIDs[2] = "P65", "P65" },
		"track-as-proof":    func(m *book.MilestoneManifest) { m.ProofIDs[4] = fmt.Sprintf("%032x", 5) },
		"no-useful-change":  func(m *book.MilestoneManifest) { m.Artifacts[4].AfterSHA256 = m.Artifacts[4].BeforeSHA256 },
		"other-ticket":      func(m *book.MilestoneManifest) { m.Artifacts[4].BeforeSHA256 = milestoneDigest("unrelated") },
		"empty-owner":       func(m *book.MilestoneManifest) { m.Artifacts[6].OwnerSHA256 = "" },
		"wrong-local":       func(m *book.MilestoneManifest) { m.Artifacts[6].Delivery = "native" },
		"other-smoke":       func(m *book.MilestoneManifest) { m.Artifacts[0].DeliverySHA256 = milestoneDigest("other") },
		"missing-deploy":    func(m *book.MilestoneManifest) { m.Artifacts[0].DeliverySHA256 = "" },
		"late-rehearsal": func(m *book.MilestoneManifest) {
			for i, c := range m.Checks {
				if c.Name == "book.rehearsal" {
					m.Checks[i].DurationMS = 60000
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := f.manifest(t, v, "M1")
			mutate(&m)
			seal, err := book.NewMilestone(m, f.trust.SignerKey, f.sign(m).Signature)
			if err == nil {
				_, err = verifyMilestone(v, seal, f.trust, time.Now().UnixMilli())
			}
			if !errors.Is(err, book.ErrDenied) {
				t.Fatal("incomplete signed matrix accepted")
			}
		})
	}
	m := f.manifest(t, v, "M1")
	seal, err := book.NewMilestone(m, f.trust.SignerKey, f.sign(m).Signature)
	if err != nil {
		t.Fatal(err)
	}
	if milestonePortfolio(v.State, seal, v.State.Proofs["P74"].At) {
		t.Fatal("old cohort accepted as six new useful proofs")
	}
	for name, mutate := range map[string]func(*book.State){
		"moved-original":      func(s *book.State) { task := s.Tasks["T1"]; task.Project = "agent-catalog"; s.Tasks[task.ID] = task },
		"unverified-original": func(s *book.State) { delete(s.Checks, "C1") },
		"lost-original":       func(s *book.State) { delete(s.Proofs, "P1") },
		"missing-migration":   func(s *book.State) { s.MigrationReceipts = nil },
		"no-arbiter":          func(s *book.State) { delete(s.Runs, "A65") },
		"wrong-target":        func(s *book.State) { r := s.Runs["A65"]; r.ArbiterTargetRunID = "S65"; s.Runs[r.ID] = r },
		"no-sibling":          func(s *book.State) { delete(s.Runs, "S65") },
		"no-consent":          func(s *book.State) { delete(s.Decisions, "D65") },
		"no-stage3":           func(s *book.State) { r := s.SpecReviews["SR69"]; r.Status = "revise"; s.SpecReviews[r.ID] = r },
		"superseded":          func(s *book.State) { r := s.SpecReviews["SR69"]; r.ID, r.Round = "SR100", 2; s.SpecReviews[r.ID] = r },
		"fast-track":          func(s *book.State) { r := s.Proofs["P71"]; r.FastTrack = true; s.Proofs[r.ID] = r },
		"pre-freeze":          func(s *book.State) { r := s.Tasks["T71"]; r.Created = 1000; s.Tasks[r.ID] = r },
		"unfinished":          func(s *book.State) { r := s.Tasks["T71"]; r.Status = "failed"; s.Tasks[r.ID] = r },
		"empty-scope":         func(s *book.State) { r := s.Tasks["T71"]; r.AllowedPaths = nil; s.Tasks[r.ID] = r },
		"no-journal":          func(s *book.State) { s.ReleaseSteps = nil },
		"no-deploy": func(s *book.State) {
			delete(s.ReleaseSteps, s.LastReleaseStep("agent-catalog").ResultKey(book.ReleaseDeploy))
		},
		"private-push":   func(s *book.State) { p := s.Projects["optimization"]; p.Push = true; s.Projects[p.ID] = p },
		"private-merge":  func(s *book.State) { p := s.Proofs["P71"]; p.Merge = p.SHA; s.Proofs[p.ID] = p },
		"no-measurement": func(s *book.State) { r := s.Runs["S65"]; r.TokensKnown = false; s.Runs[r.ID] = r },
		"legacy-counter": func(s *book.State) { r := s.Runs["S65"]; r.UsageSource = ""; s.Runs[r.ID] = r },
		"missing-launch": func(s *book.State) { delete(s.TrackRuns, fmt.Sprintf("%032x", 9)) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := v
			s := &bad.State
			s.Proofs, s.Checks, s.Tasks, s.Projects = maps.Clone(s.Proofs), maps.Clone(s.Checks), maps.Clone(s.Tasks), maps.Clone(s.Projects)
			s.Runs, s.SpecReviews, s.Decisions = maps.Clone(s.Runs), maps.Clone(s.SpecReviews), maps.Clone(s.Decisions)
			s.ReleaseSteps, s.TrackRuns = maps.Clone(s.ReleaseSteps), maps.Clone(s.TrackRuns)
			mutate(s)
			if _, err := verifyMilestone(bad, seal, f.trust, time.Now().UnixMilli()); !errors.Is(err, book.ErrDenied) {
				t.Fatal("invalid Book evidence accepted")
			}
		})
	}
}

func testMilestoneAuthority(t *testing.T, f milestoneFixture, m book.MilestoneManifest) {
	t.Helper()
	e := f.sign(m)
	wire, _ := json.Marshal(e)
	for name, raw := range map[string]string{
		"counter":   strings.Replace(string(wire), `"phase":`, `"green_projects":10,"phase":`, 1),
		"alias":     strings.Replace(string(wire), `"phase":`, `"Phase":`, 1),
		"duplicate": strings.Replace(string(wire), `"phase":`, `"phase":"M1","phase":`, 1),
		"null":      strings.Replace(string(wire), `"passed":`, `"run_id":null,"passed":`, 1),
		"trailing":  string(wire) + `{}`, "oversize": strings.Repeat(" ", 128<<10) + string(wire),
		"tampered": strings.Replace(string(wire), m.Hosts[0].SHA256, milestoneDigest("forged"), 1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(f.evidence, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			f.run(t, "M1", false, "--write")
		})
	}
	_, other, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	milestonePutJSON(t, f.evidence, milestoneEvidence{m, hex.EncodeToString(ed25519.Sign(other, m.SigningBytes()))})
	f.run(t, "M1", false, "--write")
	milestonePutJSON(t, f.evidence, e)
	for _, flags := range [][]string{{"--book", f.db}, {"--json"}, {"--write", "--write=false"}, {"--write=maybe"}, {"--signer", "self"}, {"operand"}} {
		f.run(t, "M1", false, flags...)
	}
	for _, path := range []string{f.pin, f.evidence} {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		f.run(t, "M1", false, "--write")
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	linked := f
	linked.evidence = f.evidence + ".link"
	if err := os.Symlink(f.evidence, linked.evidence); err != nil {
		t.Fatal(err)
	}
	linked.run(t, "M1", false, "--write")
	via := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(filepath.Dir(f.evidence), via); err != nil {
		t.Fatal(err)
	}
	linked.evidence = filepath.Join(via, filepath.Base(f.evidence))
	linked.run(t, "M1", false, "--write")
	if err := os.Link(f.evidence, f.evidence+".hard"); err != nil {
		t.Fatal(err)
	}
	f.run(t, "M1", false, "--write")
	if err := os.Remove(f.evidence + ".hard"); err != nil {
		t.Fatal(err)
	}
}

func testMilestoneTransaction(t *testing.T, f milestoneFixture, v book.VerifyResult, m book.MilestoneManifest) {
	t.Helper()
	b, err := book.OpenExisting(f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seal, err := book.NewMilestone(m, f.trust.SignerKey, f.sign(m).Signature)
	if err != nil {
		t.Fatal(err)
	}
	deny := func(kind string, fn func(*book.Tx)) {
		t.Helper()
		if err := b.Change(0, kind, func(x *book.Tx) error { fn(x); return nil }); !errors.Is(err, book.ErrDenied) {
			t.Fatalf("transaction not denied: %v", err)
		}
	}
	if err := b.Change(0, "check", func(x *book.Tx) error {
		alias := v
		alias.HeadSHA256 = milestoneDigest("other chain")
		if !x.MatchesSnapshot(v) || x.MatchesSnapshot(alias) {
			return book.ErrDenied
		}
		alias = v
		alias.StateSHA256 = milestoneDigest("other projection")
		if x.MatchesSnapshot(alias) {
			return book.ErrDenied
		}
		return nil
	}); err != nil {
		t.Fatal("same-sequence substitution was not fenced", err)
	}
	deny("other", func(x *book.Tx) { x.Put(seal) })
	deny("milestone", func(x *book.Tx) { x.Put(seal); x.Put(book.Signal{ID: "extra"}) })
	deny("milestone", func(x *book.Tx) { bad := seal; bad.SignerKey = milestoneDigest("wrong"); x.Put(bad) })
	m2 := f.manifest(t, v, "M2")
	orphan, err := book.NewMilestone(m2, f.trust.SignerKey, f.sign(m2).Signature)
	if err != nil {
		t.Fatal(err)
	}
	deny("milestone", func(x *book.Tx) { x.Put(orphan) })
	if err := b.Change(m.ObservedAtMS+901000, "milestone", func(x *book.Tx) error { x.Put(seal); return nil }); !errors.Is(err, book.ErrDenied) {
		t.Fatal("reducer accepted stale evidence")
	}
	if err := b.Change(2000, "advance", func(x *book.Tx) error { x.Put(book.Signal{ID: "concurrent"}); return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := writeMilestone(t.Context(), f.db, v, seal); !errors.Is(err, book.ErrDenied) {
		t.Fatalf("stale verified snapshot: %v", err)
	}
	deny("milestone", func(x *book.Tx) { x.Put(seal) })
	if now := milestoneSnapshot(t, f.db); now.Seq != v.Seq+1 || len(now.State.Milestones) != 0 {
		t.Fatal("failed append advanced Book")
	}
}

func testMilestoneClone(t *testing.T, f milestoneFixture, v book.VerifyResult, seal book.Milestone) {
	t.Helper()
	b, err := book.OpenExisting(f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	view, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	m := view.Milestones[seal.ID]
	m.ProofIDs[0], m.Checks[0].Name, m.Artifacts[0].Project, m.Hosts[0].ID = "changed", "changed", "changed", "changed"
	delete(view.Milestones, seal.ID)
	if err := b.Change(0, "milestone", func(x *book.Tx) error { x.Put(seal); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "milestone", func(x *book.Tx) error {
		delete(x.Milestones, seal.ID)
		x.Put(seal)
		return nil
	}); !errors.Is(err, book.ErrDenied) {
		t.Fatal("callback rewrote the seal")
	}
	for _, at := range []int64{0, seal.AtMS} {
		got, err := b.View(at)
		if err != nil || got.Seq != v.Seq || !reflect.DeepEqual(got.Milestones, v.State.Milestones) {
			t.Fatalf("clone/replay at %d: %v", at, err)
		}
	}
	if _, err := b.EventsSince(0, 0, 100); err != nil {
		t.Fatal(err)
	}
}

func testMilestoneM2Predecessor(t *testing.T, f milestoneFixture, v book.VerifyResult) {
	t.Helper()
	prior, ok := v.State.MilestoneFor("M1")
	if !ok {
		t.Fatal("missing M1")
	}
	wrong := f.manifest(t, v, "M2")
	for i, c := range wrong.Checks {
		if c.Name == "m1.seal" {
			wrong.Checks[i].SHA256 = milestoneDigest("another receipt")
		}
	}
	milestonePutJSON(t, f.evidence, f.sign(wrong))
	f.run(t, "M2", false, "--write")

	// Even a structurally valid, correctly signed row is not by itself a
	// qualifying M1 exit. Its disputed proof must match the original Book.
	bad := prior.MilestoneManifest
	for i, c := range bad.Checks {
		if c.Name == "arbitration.live" {
			bad.Checks[i].SHA256 = milestoneDigest("another dispute")
		}
	}
	forged, err := book.NewMilestone(bad, f.trust.SignerKey, f.sign(bad).Signature)
	if err != nil {
		t.Fatal(err)
	}
	forged.AtMS = prior.AtMS
	copy := v.State
	copy.Milestones = map[string]book.Milestone{forged.ID: forged}
	if verifiedM1(t.Context(), f.db, copy, f.trust) {
		t.Fatal("M2 admitted on a non-qualifying M1")
	}

	// A real later pair changes the tracking reconciliation digest. It must
	// not retroactively alter the cut used to revalidate the signed M1.
	b, err := book.OpenExisting(f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const id = "abcdefabcdefabcdefabcdefabcdefab"
	if err := b.Change(0, "start", func(x *book.Tx) error {
		_, _, err := x.StartTrack(book.TrackRun{ID: id, Project: "darkfactory", Kind: "research", Start: x.At,
			Provider: "none", Family: "none", Model: "none"}, milestoneDigest("later start"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "finish", func(x *book.Tx) error {
		_, _, err := x.FinishTrack(book.TrackRun{ID: id, Project: "darkfactory", Status: book.TrackStatusOK, End: x.At,
			DurationMS: x.At - x.TrackRuns[id].Start, Exit: new(0), SummaryCode: book.TrackSummaryCompleted}, milestoneDigest("later finish"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMilestoneCLI(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"milestone", "--help"}} {
		var out bytes.Buffer
		if err := runWithOut(t.Context(), args, &out); err != nil || !strings.Contains(out.String(), "dfc milestone --phase M1|M2") {
			t.Fatal(err, out.String())
		}
	}
	if _, err, raw := bookVerifyJSON(t, t.Context(), "milestone", "--phase", "M3", "--json"); err == nil || !strings.Contains(raw, "MILESTONE_BLOCKED") {
		t.Fatal(err, raw)
	}
}

func TestMilestoneMixedCohort(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fresh bool
	}{
		{"new-useful-proof-with-unrelated-proof-and-running-track", true},
		{"frozen-useful-proof-only", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedMilestone(t, tc.fresh)
			v := milestoneSnapshot(t, f.db)
			e := f.sign(f.manifest(t, v, "M1"))
			seal, err := book.NewMilestone(e.Manifest, f.trust.SignerKey, e.Signature)
			// Even the old optimization proof passes review and delivery. Only
			// the freeze distinguishes it from the new useful change.
			if err != nil || !milestonePortfolio(v.State, seal, 0) || milestonePortfolio(v.State, seal, f.trust.FrozenAtMS) != tc.fresh {
				t.Fatalf("unexpected portfolio eligibility: %v", err)
			}
			milestonePutJSON(t, f.evidence, e)
			f.run(t, "M1", tc.fresh, "--write")
			got := milestoneSnapshot(t, f.db)
			saved, ok := got.State.MilestoneFor("M1")
			if tc.fresh {
				if !ok || !seal.SameSeal(saved) || got.Seq != v.Seq+1 {
					t.Fatal("mixed Book did not seal the new useful proof")
				}
			} else if ok || got.HeadSHA256 != v.HeadSHA256 {
				t.Fatal("denied frozen proof advanced Book")
			}
		})
	}
}

func TestMilestoneAdmission(t *testing.T) {
	f := seedMilestone(t, true)
	v := milestoneSnapshot(t, f.db)
	if v.Proofs != 75 || len(v.State.ReleaseSteps) != 88 {
		t.Fatal("incomplete fixture")
	}
	m := f.manifest(t, v, "M1")
	milestonePutJSON(t, f.evidence, f.sign(m))
	if raw := f.run(t, "M1", true); !strings.Contains(raw, `"written":false`) || !strings.Contains(raw, `"duplicate":false`) {
		t.Fatal(raw)
	}
	f.run(t, "M2", false, "--write")
	m2 := f.manifest(t, v, "M2")
	milestonePutJSON(t, f.evidence, f.sign(m2))
	f.run(t, "M2", false, "--write")
	if got := milestoneSnapshot(t, f.db); got.HeadSHA256 != v.HeadSHA256 || got.StateSHA256 != v.StateSHA256 {
		t.Fatal("dry run or denied M2 changed Book")
	}
	t.Run("matrix", func(t *testing.T) { testMilestoneMatrix(t, f, v) })
	t.Run("authority", func(t *testing.T) { testMilestoneAuthority(t, f, m) })
	t.Run("transaction", func(t *testing.T) { testMilestoneTransaction(t, f, v, m) })
	v = milestoneSnapshot(t, f.db)
	for _, phase := range []string{"M1", "M2"} {
		manifest := f.manifest(t, v, phase)
		evidence := f.sign(manifest)
		milestonePutJSON(t, f.evidence, evidence)
		if raw := f.run(t, phase, true, "--write"); !strings.Contains(raw, `"written":true`) {
			t.Fatal(raw)
		}
		if raw := f.run(t, phase, true, "--write"); !strings.Contains(raw, `"duplicate":true`) || !strings.Contains(raw, `"written":false`) {
			t.Fatal(raw)
		}
		got := milestoneSnapshot(t, f.db)
		seal, ok := got.State.MilestoneFor(phase)
		if !ok || got.Seq != v.Seq+1 || seal.ID != phase+":"+seal.ManifestSHA256 || seal.SourceHead != v.HeadSHA256 ||
			!reflect.DeepEqual(got.State.Proofs, v.State.Proofs) || !reflect.DeepEqual(got.State.Decisions, v.State.Decisions) ||
			!reflect.DeepEqual(got.State.Tasks, v.State.Tasks) || !reflect.DeepEqual(seal.MilestoneManifest, manifest) {
			t.Fatal("expected exactly one immutable seal, no task, decision or proof changes")
		}
		conflict := f.manifest(t, got, phase)
		conflict.Checks[3].SHA256 = milestoneDigest("conflict")
		milestonePutJSON(t, f.evidence, f.sign(conflict))
		f.run(t, phase, false, "--write")
		testMilestoneClone(t, f, got, seal)
		v = got
		if phase == "M1" {
			testMilestoneM2Predecessor(t, f, got)
			v = milestoneSnapshot(t, f.db)
			if v.Seq != got.Seq+2 || milestoneTracking(v.State, f.trust.FrozenAtMS) == seal.CheckDigest("tracking.launch_finish") {
				t.Fatal("unexpected change between phases")
			}
		}
	}
	first, _ := v.State.MilestoneFor("M1")
	if duplicate, err := verifyMilestone(v, first, f.trust, first.AtMS+86400000); !duplicate || err != nil {
		t.Fatal("identical retry after later events and expiry was not a no-op", err)
	}
	if end := milestoneSnapshot(t, f.db); end.Seq != v.Seq || len(end.State.Milestones) != 2 {
		t.Fatal("duplicate or conflicting seal moved the head")
	}
}
