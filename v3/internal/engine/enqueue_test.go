package engine

import (
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/specreview"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type enqueueTestEnv struct {
	t              *testing.T
	dir            string
	repo           string
	storeDir       string
	book           *book.Book
	project        string
	defaultProfile string
	seats          []runtime.Seat
	now            int64
}

func newEnqueueTestEnv(t *testing.T) *enqueueTestEnv {
	t.Helper()
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@localhost"},
	} {
		if _, err := runtime.Git(repo, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# repo\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Git(repo, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Git(repo, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}

	bookDir := filepath.Join(dir, "book")
	if err := os.MkdirAll(bookDir, 0700); err != nil {
		t.Fatal(err)
	}
	b, err := book.Open(filepath.Join(bookDir, "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })

	storeDir := filepath.Join(dir, "spec-reviews")
	if err := os.MkdirAll(storeDir, 0700); err != nil {
		t.Fatal(err)
	}

	env := &enqueueTestEnv{
		t:        t,
		dir:      dir,
		repo:     repo,
		storeDir: storeDir,
		book:     b,
		project:  "demo",
		seats: []runtime.Seat{
			{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
			{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"},
			{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
			{Provider: "devin", Family: "devin", Model: "swe-2.1"},
			{Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5"},
			{Provider: "agy", Family: "google", Model: "gemini-4-hydrogen"},
		},
		now: time.Now().UnixMilli(),
	}
	if err := b.Change(env.now, "enroll", func(x *book.Tx) error {
		x.Put(book.Project{ID: "demo", Name: "Demo", Space: "sp1", Slots: 2, Rank: 1})
		x.Put(book.Project{ID: "other", Name: "Other", Space: "sp2", Slots: 1, Rank: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return env
}

func (e *enqueueTestEnv) cfg() EnqueueConfig {
	return EnqueueConfig{
		Book:               e.book,
		Project:            e.project,
		DefaultProfile:     e.defaultProfile,
		Repo:               e.repo,
		Branch:             "main",
		Seats:              e.seats,
		StoreDir:           e.storeDir,
		AllowTempStoreTest: true,
		Now:                func() int64 { return e.now },
	}
}

func (e *enqueueTestEnv) writeRepoFile(rel string, content []byte) string {
	e.t.Helper()
	full := filepath.Join(e.repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0644); err != nil {
		e.t.Fatal(err)
	}
	return full
}

func (e *enqueueTestEnv) recordSpecReview(project, specPath, planPath, ticketsPath, profile, status string, openFindings int, caseID, prevID string, round int) (book.SpecReview, string) {
	e.t.Helper()
	pkt, err := specreview.ReadPacket(e.repo, project, specPath, planPath, ticketsPath)
	if err != nil {
		e.t.Fatalf("ReadPacket: %v", err)
	}
	if caseID == "" {
		caseID = book.SpecReviewCaseID(project, pkt.SpecPath)
	}
	reportPayload := []byte(fmt.Sprintf(`{"case_id":%q,"round":%d,"status":%q}`, caseID, round, status))
	stored, err := specreview.WriteArtifacts(e.storeDir, true, pkt, caseID, round, reportPayload)
	if err != nil {
		e.t.Fatalf("WriteArtifacts: %v", err)
	}
	var committed book.SpecReview
	err = e.book.Change(0, "spec_review", func(x *book.Tx) error {
		sr := book.SpecReview{
			CaseID:         caseID,
			PreviousID:     prevID,
			Project:        project,
			Round:          round,
			SpecPath:       pkt.SpecPath,
			PlanPath:       pkt.PlanPath,
			TicketsPath:    pkt.TicketsPath,
			Profile:        profile,
			SpecSHA256:     pkt.SpecSHA256,
			PlanSHA256:     pkt.PlanSHA256,
			TicketsSHA256:  pkt.TicketsSHA256,
			ManifestSHA256: pkt.ManifestSHA256,
			ReportRelPath:  stored.ReportRelPath,
			ReportSHA256:   stored.ReportSHA256,
			Status:         status,
			OpenFindings:   openFindings,
			Summary:        "blind review",
		}
		var rErr error
		committed, rErr = x.RecordSpecReview(sr)
		return rErr
	})
	if err != nil {
		e.t.Fatalf("RecordSpecReview: %v", err)
	}
	return committed, stored.ReportAbsPath
}

func (e *enqueueTestEnv) recordUrgentDecision(project, ref, outcome string, expiresAt int64) book.Decision {
	e.t.Helper()
	var committed book.Decision
	err := e.book.Change(e.now, "decide", func(x *book.Tx) error {
		var dErr error
		committed, dErr = x.RecordOwnerDecision(book.Decision{
			Kind:       "urgent_fast_track",
			Project:    project,
			Ref:        ref,
			Outcome:    outcome,
			Reason:     "urgent production hotfix",
			AuthSource: "cli_owner_key",
			ExpiresAt:  expiresAt,
		})
		return dErr
	})
	if err != nil {
		e.t.Fatalf("RecordOwnerDecision: %v", err)
	}
	return committed
}

func assertFaultCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected fault %q, got nil", want)
	}
	var flt *fault.Fault
	if !errors.As(err, &flt) {
		t.Fatalf("expected *fault.Fault %q, got %T (%v)", want, err, err)
	}
	if flt.Code != want {
		t.Fatalf("expected fault code %q, got %q (%s)", want, flt.Code, flt.Detail)
	}
}

func validNormalPlan() EnqueuePlan {
	return EnqueuePlan{
		PlanID:      "wave1-plan-01",
		Project:     "demo",
		Profile:     book.ProfileFeature,
		Outcome:     "Implement feature cleanly with tests",
		SpecPath:    "docs/spec.md",
		TicketsPath: "docs/tickets.md",
		Tickets: []EnqueueTicket{
			{
				IDRef:          "t1",
				Title:          "Core schema",
				DoD:            "Schema tests pass",
				AllowedPaths:   []string{"v3/internal/engine/enqueue.go"},
				Priority:       2,
				Stack:          "go",
				Field:          "brownfield",
				PreferredModel: "agy/gemini-4-neon",
				ReviewMode:     "code_only",
			},
			{
				IDRef:          "t2",
				Title:          "Python ML service",
				DoD:            "ML unit tests pass",
				Deps:           []string{"t1"},
				AllowedPaths:   []string{"v3/internal/specreview/"},
				Priority:       3,
				Stack:          "python",
				Field:          "bluefield",
				NewService:     true,
				Exception:      "ML_DSP_EXCEPTION: NumPy",
				PreferredModel: "devin/swe-2.1",
				ReviewMode:     "dual",
			},
			{
				IDRef:         "t3",
				Title:         "Security hardening",
				DoD:           "Security tests pass",
				Deps:          []string{"t1", "t2"},
				AllowedPaths:  []string{"v3/cmd/df3/enqueue.go", "v3/cmd/df3/main.go"},
				Priority:      1,
				Stack:         "go",
				Field:         "greenfield",
				SecurityAudit: true,
			},
		},
	}
}

func marshalPlan(t *testing.T, p EnqueuePlan) []byte {
	t.Helper()
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestEnqueueNormalDAGIdempotentAndRequestTransition(t *testing.T) {
	env := newEnqueueTestEnv(t)
	plan := validNormalPlan()
	env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))
	env.writeRepoFile("docs/tickets.md", []byte("# Tickets\n"))
	env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))

	sr, _ := env.recordSpecReview("demo", "docs/spec.md", "docs/plan.json", "docs/tickets.md", book.ProfileFeature, "pass", 0, "", "", 1)

	// Seed a waiting_spec_review request.
	if err := env.book.Change(0, "intake", func(x *book.Tx) error {
		x.Put(book.Request{
			ID:       "R1",
			Project:  "demo",
			Title:    "Wave 1",
			Outcome:  "Ship wave 1",
			Raw:      "Ship wave 1",
			Profile:  book.ProfileFeature,
			Priority: 2,
			Status:   "waiting_spec_review",
			Created:  x.At,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	req := EnqueueRequest{
		PlanFile:     "docs/plan.json",
		SpecReviewID: sr.ID,
		RequestID:    "R1",
	}
	res, err := Enqueue(env.cfg(), req)
	if err != nil {
		t.Fatalf("Enqueue failed: %v", err)
	}
	if res.Idempotent {
		t.Fatalf("expected Idempotent=false on first enqueue")
	}
	if res.RequestID != "R1" {
		t.Fatalf("expected RequestID R1, got %q", res.RequestID)
	}
	if len(res.Tasks) != 3 {
		t.Fatalf("expected 3 tasks, got %d", len(res.Tasks))
	}

	// Inspect Book state.
	st, err := env.book.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if st.Requests["R1"].Status != "active" {
		t.Fatalf("expected R1 status active, got %q", st.Requests["R1"].Status)
	}
	t1 := st.Tasks[res.Tasks[0].TaskID]
	t2 := st.Tasks[res.Tasks[1].TaskID]
	t3 := st.Tasks[res.Tasks[2].TaskID]

	for _, tk := range []book.Task{t1, t2, t3} {
		if !tk.Stage3Required {
			t.Fatalf("task %s must have Stage3Required=true", tk.ID)
		}
		if tk.SpecReviewID != sr.ID || tk.SpecPath != "docs/spec.md" || tk.PlanPath != "docs/plan.json" {
			t.Fatalf("task %s missing spec/plan binding: %+v", tk.ID, tk)
		}
		if tk.Source != "" {
			t.Fatalf("task %s must have empty Source so scheduler does not block as shadow", tk.ID)
		}
	}
	if t1.Status != "queued" || t2.Status != "waiting_deps" || t3.Status != "waiting_deps" {
		t.Fatalf("unexpected statuses: t1=%s t2=%s t3=%s", t1.Status, t2.Status, t3.Status)
	}
	if len(t2.Deps) != 1 || t2.Deps[0] != t1.ID {
		t.Fatalf("unexpected t2 deps: %v", t2.Deps)
	}
	if len(t3.Deps) != 2 || t3.Deps[0] != t1.ID || t3.Deps[1] != t2.ID {
		t.Fatalf("unexpected t3 deps: %v", t3.Deps)
	}
	if t1.RequireSpecReview {
		t.Fatalf("intermediate code_only worker t1 should have RequireSpecReview=false")
	}
	if !t2.RequireSpecReview {
		t.Fatalf("explicit dual worker t2 should have RequireSpecReview=true")
	}
	if t3.RequireSpecReview {
		t.Fatalf("intermediate default worker t3 on feature profile should have RequireSpecReview=false")
	}
	if !t3.SecurityAudit {
		t.Fatalf("t3 should preserve SecurityAudit=true")
	}
	if t1.Preferred != "agy/gemini-4-neon" || t2.Preferred != "devin/swe-2.1" {
		t.Fatalf("unexpected preferred models: t1=%q t2=%q", t1.Preferred, t2.Preferred)
	}
	if t1.Effort != "high" || t2.Effort != "high" || t3.Effort != "persistent" {
		t.Fatalf("unexpected efforts: t1=%s t2=%s t3=%s", t1.Effort, t2.Effort, t3.Effort)
	}

	// Idempotent retry must return identical DAG and NOT append new book events.
	beforeCount, _ := env.book.Count()
	res2, err := Enqueue(env.cfg(), req)
	if err != nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
	afterCount, _ := env.book.Count()
	if !res2.Idempotent {
		t.Fatalf("expected Idempotent=true on retry")
	}
	if afterCount != beforeCount {
		t.Fatalf("expected zero new book events on idempotent retry, got %d -> %d", beforeCount, afterCount)
	}
	if res2.Digest != res.Digest || res2.RequestID != res.RequestID || len(res2.Tasks) != len(res.Tasks) {
		t.Fatalf("idempotent result mismatch: %+v vs %+v", res2, res)
	}

	// Retrying same (project, plan_id) with a DIFFERENT --request-id must fail ENQUEUE_CONFLICT.
	if err := env.book.Change(0, "intake", func(x *book.Tx) error {
		x.Put(book.Request{ID: "R2", Project: "demo", Title: "Other", Outcome: "Other", Raw: "Other", Status: "waiting_spec_review", Priority: 3, Created: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	conflictReq := req
	conflictReq.RequestID = "R2"
	_, err = Enqueue(env.cfg(), conflictReq)
	assertFaultCode(t, err, "ENQUEUE_CONFLICT")
	stAfter, _ := env.book.View(0)
	if stAfter.Requests["R2"].Status != "waiting_spec_review" {
		t.Fatalf("ENQUEUE_CONFLICT must leave zero partial writes; R2 status=%s", stAfter.Requests["R2"].Status)
	}
}

func TestEnqueueDigestCanonicalRFC8785(t *testing.T) {
	got := EnqueueDigest("R1", "SR2", "abc123", "hotfix", "D5")
	wantRaw := `{"fast_track_reason":"hotfix","manifest_sha256":"abc123","request_id":"R1","spec_review_id":"SR2","urgent_decision_id":"D5"}`
	sum := sha256.Sum256([]byte(wantRaw))
	want := fmt.Sprintf("%x", sum)
	if got != want {
		t.Fatalf("EnqueueDigest mismatch:\n got=%s\nwant=%s", got, want)
	}
}

func TestEnqueueSimplifyPolicyAndReceipts(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name, profile string
		fast, flag    bool
		plan, ticket  *bool
		want          bool
	}{
		{"feature", book.ProfileFeature, false, false, nil, nil, true},
		{"hardened", book.ProfileHardened, false, false, nil, nil, true},
		{"quick", book.ProfileQuick, false, false, nil, nil, false},
		{"research", book.ProfileResearch, false, false, nil, nil, false},
		{"fast", book.ProfileFeature, true, false, nil, nil, false},
		{"fast_flag", book.ProfileFeature, true, true, nil, nil, true},
		{"fast_plan", book.ProfileQuick, true, false, &on, nil, true},
		{"ticket_opt_in", book.ProfileResearch, false, false, &off, &on, true},
		{"ticket_opt_out", book.ProfileFeature, false, true, &on, &off, false},
		{"plan_over_flag", book.ProfileQuick, false, true, &off, nil, false},
		{"quick_flag", book.ProfileQuick, false, true, nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnqueueTestEnv(t)
			env.setProjectPolicy(book.ProfileQuick, false)
			plan := validNormalPlan()
			plan.Tickets, plan.TicketsPath = plan.Tickets[:1], ""
			plan.Profile, plan.Simplify, plan.Tickets[0].Simplify = tc.profile, tc.plan, tc.ticket
			req := EnqueueRequest{PlanFile: "plan.json", FastTrack: tc.fast, Simplify: tc.flag}
			if tc.fast {
				plan.SpecPath, req.FastTrackReason = "", "Small change"
			}
			env.writeRepoFile(req.PlanFile, marshalPlan(t, plan))
			if !tc.fast {
				env.writeRepoFile(plan.SpecPath, []byte("# Spec\n"))
				sr, _ := env.recordSpecReview(plan.Project, plan.SpecPath, req.PlanFile, "", plan.Profile, "pass", 0, "", "", 1)
				req.SpecReviewID = sr.ID
			}
			res, err := Enqueue(env.cfg(), req)
			if err != nil || len(res.Tasks) != 1 || res.Tasks[0].Simplify != tc.want {
				t.Fatalf("initial enqueue: %+v, %v", res, err)
			}
			state, err := env.book.View(0)
			if err != nil || state.Tasks[res.Tasks[0].TaskID].Simplify != tc.want {
				t.Fatalf("persisted task: %+v, %v", state.Tasks, err)
			}
			var receipt enqueueReceipt
			raw := state.Signals[enqueueSignalID(plan.Project, plan.PlanID)].Ref
			legacy := EnqueueDigest("", req.SpecReviewID, res.ManifestSHA256, req.FastTrackReason, "")
			if json.Unmarshal([]byte(raw), &receipt) != nil || receipt.Simplify != tc.flag || (receipt.Digest == legacy) == tc.flag {
				t.Fatalf("incorrect flag binding: %s", raw)
			}
			again, err := Enqueue(env.cfg(), req)
			if err != nil || !again.Idempotent || again.Tasks[0].Simplify != tc.want || again.Digest != res.Digest {
				t.Fatalf("replay: %+v, %v", again, err)
			}
			req.Simplify = !req.Simplify
			_, err = Enqueue(env.cfg(), req)
			assertFaultCode(t, err, "ENQUEUE_CONFLICT")
		})
	}
}

func TestEnqueueDraftHygieneBeforeAnyWrite(t *testing.T) {
	e := newEnqueueTestEnv(t)
	p := validNormalPlan()
	const planPath = "docs/plan.json"
	clean := map[string][]byte{planPath: marshalPlan(t, p), p.SpecPath: []byte("Spec"), p.TicketsPath: []byte("Tickets")}
	for rel, data := range clean {
		e.writeRepoFile(rel, data)
	}
	sr, _ := e.recordSpecReview(e.project, p.SpecPath, planPath, p.TicketsPath, p.Profile, "pass", 0, "", "", 1)
	req := EnqueueRequest{PlanFile: planPath, SpecReviewID: sr.ID}
	before, err := e.book.Count()
	if err != nil {
		t.Fatal(err)
	}
	check := func(req EnqueueRequest, want string) {
		t.Helper()
		_, err := Enqueue(e.cfg(), req)
		assertFaultCode(t, err, "HYGIENE_PLAN_DRAFT")
		if err.Error() != "HYGIENE_PLAN_DRAFT · "+want {
			t.Fatal("expected only relative draft path, line and kind")
		}
		if n, err := e.book.Count(); err != nil || n != before {
			t.Fatalf("rejected draft changed Book: count=%d err=%v", n, err)
		}
	}
	p.Outcome = strings.Join([]string{"contact", "example.invalid"}, "@")
	for _, tc := range []struct {
		path string
		data []byte
		want string
	}{
		{planPath, marshalPlan(t, p), ":5:private"},
		{p.SpecPath, []byte("# Spec\n" + strings.Join([]string{"gpt", "6.2", "astra"}, "-")), ":2:retired_model"},
		{p.TicketsPath, []byte(strings.Join([]string{"worker", "tail1", "ts", "net"}, ".")), ":1:magicdns"},
		{p.SpecPath, []byte("spec\x00"), ":0:binary"},
	} {
		e.writeRepoFile(tc.path, tc.data)
		check(req, tc.path+tc.want)
		e.writeRepoFile(tc.path, clean[tc.path])
	}
	// External fast-track files have no manifest path; only expose their basename.
	external := filepath.Join(e.dir, "quick.bundle")
	if err := os.WriteFile(external, clean[planPath], 0600); err != nil {
		t.Fatal(err)
	}
	check(EnqueueRequest{PlanFile: external, FastTrack: true, FastTrackReason: "Small change"}, "quick.bundle:0:bundle")
	if _, err := Enqueue(e.cfg(), req); err != nil {
		t.Fatalf("restored clean packet: %v", err)
	}
}

func TestEnqueueStrictJSONDecoding(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "unknown_top_level_field",
			raw:  `{"plan_id":"p-1","project":"demo","profile":"feature","outcome":"ok","spec_path":"docs/spec.md","extra":1,"tickets":[{"id_ref":"t1","title":"T","dod":"D","allowed_paths":["a.go"],"priority":1,"stack":"go","field":"brownfield"}]}`,
		},
		{
			name: "unknown_ticket_field",
			raw:  `{"plan_id":"p-1","project":"demo","profile":"feature","outcome":"ok","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"T","dod":"D","allowed_paths":["a.go"],"priority":1,"stack":"go","field":"brownfield","rogue":true}]}`,
		},
		{
			name: "duplicate_key",
			raw:  `{"plan_id":"p-1","plan_id":"p-2","project":"demo","profile":"feature","outcome":"ok","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"T","dod":"D","allowed_paths":["a.go"],"priority":1,"stack":"go","field":"brownfield"}]}`,
		},
		{
			name: "case_insensitive_duplicate_key",
			raw:  `{"plan_id":"p-1","PLAN_ID":"p-2","project":"demo","profile":"feature","outcome":"ok","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"T","dod":"D","allowed_paths":["a.go"],"priority":1,"stack":"go","field":"brownfield"}]}`,
		},
		{
			name: "trailing_tokens",
			raw:  `{"plan_id":"p-1","project":"demo","profile":"feature","outcome":"ok","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"T","dod":"D","allowed_paths":["a.go"],"priority":1,"stack":"go","field":"brownfield"}]} {}`,
		},
		{
			name: "not_object",
			raw:  `[1,2,3]`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := "docs/bad-" + tc.name + ".json"
			env.writeRepoFile(rel, []byte(tc.raw))
			_, err := Enqueue(env.cfg(), EnqueueRequest{
				PlanFile:     rel,
				SpecReviewID: "SR1",
			})
			assertFaultCode(t, err, "PLAN_JSON")
		})
	}
}

func TestEnqueuePlanValidationBoundaries(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))

	runCase := func(name string, mutate func(*EnqueuePlan), fastTrack bool, wantCode string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			p := EnqueuePlan{
				PlanID:   "valid-plan-1",
				Project:  "demo",
				Profile:  book.ProfileFeature,
				Outcome:  "clean outcome",
				SpecPath: "docs/spec.md",
				Tickets: []EnqueueTicket{
					{
						IDRef:        "t1",
						Title:        "First ticket",
						DoD:          "Tests pass",
						AllowedPaths: []string{"v3/internal/engine/enqueue.go"},
						Priority:     2,
						Stack:        "go",
						Field:        "brownfield",
					},
				},
			}
			mutate(&p)
			rel := "docs/case-" + name + ".json"
			env.writeRepoFile(rel, marshalPlan(t, p))
			req := EnqueueRequest{PlanFile: rel}
			if fastTrack {
				req.FastTrack = true
				req.FastTrackReason = "small fix"
			} else {
				req.SpecReviewID = "SR1"
			}
			_, err := Enqueue(env.cfg(), req)
			assertFaultCode(t, err, wantCode)
		})
	}

	runCase("bad_plan_id_upper", func(p *EnqueuePlan) { p.PlanID = "BadPlan" }, false, "PLAN_ID")
	runCase("bad_plan_id_short", func(p *EnqueuePlan) { p.PlanID = "a" }, false, "PLAN_ID")
	runCase("project_mismatch", func(p *EnqueuePlan) { p.Project = "other" }, false, "PLAN_PROJECT_MISMATCH")
	runCase("bad_profile", func(p *EnqueuePlan) { p.Profile = "turbo" }, false, "PLAN_PROFILE")
	runCase("empty_profile", func(p *EnqueuePlan) { p.Profile = "" }, false, "PLAN_PROFILE")
	runCase("empty_outcome", func(p *EnqueuePlan) { p.Outcome = "   " }, false, "PLAN_OUTCOME")
	runCase("missing_spec_normal", func(p *EnqueuePlan) { p.SpecPath = "" }, false, "PLAN_SPEC_PATH")
	runCase("spec_forbidden_fast_track", func(p *EnqueuePlan) { p.SpecPath = "docs/spec.md" }, true, "FAST_TRACK_SPEC_FORBIDDEN")
	runCase("bad_tickets_path", func(p *EnqueuePlan) { p.TicketsPath = "../escape.md" }, false, "PLAN_TICKETS_PATH")
	runCase("zero_tickets", func(p *EnqueuePlan) { p.Tickets = nil }, false, "PLAN_TICKETS")
	runCase("too_many_tickets", func(p *EnqueuePlan) {
		p.Tickets = make([]EnqueueTicket, 26)
		for i := range p.Tickets {
			p.Tickets[i] = EnqueueTicket{
				IDRef:        fmt.Sprintf("t%d", i+1),
				Title:        "Ticket",
				DoD:          "Done",
				AllowedPaths: []string{"a.go"},
				Priority:     3,
				Stack:        "go",
				Field:        "brownfield",
			}
		}
	}, false, "PLAN_TICKETS")
	runCase("dup_id_ref", func(p *EnqueuePlan) {
		p.Tickets = append(p.Tickets, p.Tickets[0])
	}, false, "PLAN_ID_REF")
	runCase("disallowed_model_in_title", func(p *EnqueuePlan) {
		p.Tickets[0].Title = "Use gpt-9.9-unknown here"
	}, false, "PLAN_TITLE")
	runCase("empty_dod", func(p *EnqueuePlan) {
		p.Tickets[0].DoD = ""
	}, false, "PLAN_DOD")
	runCase("empty_allowed_paths", func(p *EnqueuePlan) {
		p.Tickets[0].AllowedPaths = nil
	}, false, "PLAN_ALLOWED_PATHS")
	runCase("leading_slash_allowed_path", func(p *EnqueuePlan) {
		p.Tickets[0].AllowedPaths = []string{"/etc/passwd"}
	}, false, "PLAN_ALLOWED_PATHS")
	runCase("dotdot_allowed_path", func(p *EnqueuePlan) {
		p.Tickets[0].AllowedPaths = []string{"v3/../secret.go"}
	}, false, "PLAN_ALLOWED_PATHS")
	runCase("git_allowed_path", func(p *EnqueuePlan) {
		p.Tickets[0].AllowedPaths = []string{".git/config"}
	}, false, "PLAN_ALLOWED_PATHS")
	runCase("priority_low", func(p *EnqueuePlan) { p.Tickets[0].Priority = 0 }, false, "PLAN_PRIORITY")
	runCase("priority_high", func(p *EnqueuePlan) { p.Tickets[0].Priority = 6 }, false, "PLAN_PRIORITY")
	runCase("bad_field", func(p *EnqueuePlan) { p.Tickets[0].Field = "redfield" }, false, "PLAN_EFFORT")
	runCase("new_service_python_no_exception", func(p *EnqueuePlan) {
		p.Tickets[0].Stack = "python"
		p.Tickets[0].NewService = true
	}, false, "PLAN_EFFORT")
	runCase("new_service_python_bad_exception", func(p *EnqueuePlan) {
		p.Tickets[0].Stack = "python"
		p.Tickets[0].NewService = true
		p.Tickets[0].Exception = "ML_DSP_EXCEPTION: Flask"
	}, false, "PLAN_EFFORT")
	runCase("preferred_model_unknown", func(p *EnqueuePlan) {
		p.Tickets[0].PreferredModel = "agy/nonexistent"
	}, false, "PLAN_MODEL")
	runCase("preferred_model_not_worker_eligible_anthropic", func(p *EnqueuePlan) {
		p.Tickets[0].PreferredModel = "devin/claude-opus-5.5"
	}, false, "PLAN_MODEL")
	runCase("preferred_model_not_worker_eligible_hydrogen", func(p *EnqueuePlan) {
		p.Tickets[0].PreferredModel = "agy/gemini-4-hydrogen"
	}, false, "PLAN_MODEL")
	runCase("bad_review_mode", func(p *EnqueuePlan) {
		p.Tickets[0].ReviewMode = "triple"
	}, false, "PLAN_REVIEW_MODE")
	runCase("dup_deps", func(p *EnqueuePlan) {
		t2 := p.Tickets[0]
		t2.IDRef = "t2"
		t2.Deps = []string{"t1", "t1"}
		p.Tickets = append(p.Tickets, t2)
	}, false, "PLAN_DEPS")
	runCase("unknown_dep", func(p *EnqueuePlan) {
		p.Tickets[0].Deps = []string{"missing"}
	}, false, "PLAN_DEPS")
	runCase("self_cycle", func(p *EnqueuePlan) {
		p.Tickets[0].Deps = []string{"t1"}
	}, false, "PLAN_CYCLE")
	runCase("three_node_cycle", func(p *EnqueuePlan) {
		t1 := p.Tickets[0]
		t2 := p.Tickets[0]
		t3 := p.Tickets[0]
		t1.IDRef, t1.Deps = "t1", []string{"t3"}
		t2.IDRef, t2.Deps = "t2", []string{"t1"}
		t3.IDRef, t3.Deps = "t3", []string{"t2"}
		p.Tickets = []EnqueueTicket{t1, t2, t3}
	}, false, "PLAN_CYCLE")
	runCase("fast_track_hardened", func(p *EnqueuePlan) {
		p.SpecPath = ""
		p.Profile = book.ProfileHardened
	}, true, "FAST_TRACK_HARDENED")
	runCase("fast_track_dual", func(p *EnqueuePlan) {
		p.SpecPath = ""
		p.Tickets[0].ReviewMode = "dual"
	}, true, "FAST_TRACK_DUAL")
	runCase("fast_track_multi_ticket", func(p *EnqueuePlan) {
		p.SpecPath = ""
		t2 := p.Tickets[0]
		t2.IDRef = "t2"
		p.Tickets = append(p.Tickets, t2)
	}, true, "FAST_TRACK_TICKETS")
}

func TestEnqueuePreferredModelRespectsRoleProviders(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.setProjectPolicy(book.ProfileQuick, false)
	env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))
	p := EnqueuePlan{
		PlanID:  "role-provider-test",
		Project: "demo",
		Profile: book.ProfileQuick,
		Outcome: "clean outcome",
		Tickets: []EnqueueTicket{
			{
				IDRef:          "t1",
				Title:          "Quick fix",
				DoD:            "Done",
				AllowedPaths:   []string{"a.go"},
				Priority:       2,
				Stack:          "go",
				Field:          "brownfield",
				PreferredModel: "codex/gpt-6.3-astra",
			},
		},
	}
	env.writeRepoFile("docs/plan.json", marshalPlan(t, p))

	cfg := env.cfg()
	cfg.RoleProviders = map[string][]string{"worker": {"agy"}}
	_, err := Enqueue(cfg, EnqueueRequest{
		PlanFile:        "docs/plan.json",
		FastTrack:       true,
		FastTrackReason: "small fix",
	})
	assertFaultCode(t, err, "PLAN_MODEL")
}

func TestEnqueueSpecReviewVerificationFailures(t *testing.T) {
	env := newEnqueueTestEnv(t)
	plan := validNormalPlan()
	plan.Tickets = plan.Tickets[:1]
	plan.TicketsPath = ""
	env.writeRepoFile("docs/spec.md", []byte("# Spec v1\n"))
	env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))

	// 1. Unknown spec-review-id
	_, err := Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: "SR999"})
	assertFaultCode(t, err, "SPEC_REVIEW_NOT_FOUND")

	// 2. Round 1 revise -> SPEC_REVIEW_NOT_PASSED
	sr1, _ := env.recordSpecReview("demo", "docs/spec.md", "docs/plan.json", "", book.ProfileFeature, "revise", 1, "", "", 1)
	_, err = Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr1.ID})
	assertFaultCode(t, err, "SPEC_REVIEW_NOT_PASSED")

	// 3. Round 2 pass -> then Round 3 revise supersedes Round 2 -> SPEC_REVIEW_SUPERSEDED
	sr2, _ := env.recordSpecReview("demo", "docs/spec.md", "docs/plan.json", "", book.ProfileFeature, "pass", 0, sr1.CaseID, sr1.ID, 2)
	srLast := sr2
	for round := 3; round <= book.MaxSpecReviewRounds; round++ {
		srLast, _ = env.recordSpecReview("demo", "docs/spec.md", "docs/plan.json", "", book.ProfileFeature, "revise", 1, sr1.CaseID, srLast.ID, round)
	}
	_, err = Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr2.ID})
	assertFaultCode(t, err, "SPEC_REVIEW_SUPERSEDED")

	// 4. Owner-authorized handoff to Case B Round 1 pass -> tamper spec.md -> SPEC_REVIEW_STALE
	if err := env.book.Change(0, "decide", func(x *book.Tx) error {
		_, err := x.RecordOwnerDecision(book.Decision{
			Kind:       "spec_finding",
			Project:    sr1.Project,
			CaseID:     sr1.CaseID,
			Ref:        book.RoundCapResetRef,
			Outcome:    "approved",
			Reason:     "Start a new case after " + srLast.ID,
			AuthSource: "cli_owner_key",
		})
		return err
	}); err != nil {
		t.Fatalf("RecordOwnerDecision: %v", err)
	}
	sr4, reportAbs := env.recordSpecReview("demo", "docs/spec.md", "docs/plan.json", "", book.ProfileFeature, "pass", 0, "case-b", "", 1)
	env.writeRepoFile("docs/spec.md", []byte("# Spec v1 MUTATED\n"))
	_, err = Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr4.ID})
	assertFaultCode(t, err, "SPEC_REVIEW_STALE")

	// Restore spec.md, tamper permanent report -> SPEC_REVIEW_STALE
	env.writeRepoFile("docs/spec.md", []byte("# Spec v1\n"))
	if err := os.WriteFile(reportAbs, []byte(`{"tampered":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr4.ID})
	assertFaultCode(t, err, "SPEC_REVIEW_STALE")

	// Delete permanent report -> SPEC_REVIEW_STALE
	if err := os.Remove(reportAbs); err != nil {
		t.Fatal(err)
	}
	_, err = Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr4.ID})
	assertFaultCode(t, err, "SPEC_REVIEW_STALE")

	// 5. SpecReview from another project -> SPEC_REVIEW_MISMATCH
	otherPlan := plan
	otherPlan.Project = "other"
	env.writeRepoFile("docs/other-plan.json", marshalPlan(t, otherPlan))
	srOther, _ := env.recordSpecReview("other", "docs/spec.md", "docs/other-plan.json", "", book.ProfileFeature, "pass", 0, "", "", 1)
	_, err = Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: srOther.ID})
	assertFaultCode(t, err, "SPEC_REVIEW_MISMATCH")
}

func TestEnqueueFastTrackAndSingleUseUrgentDecision(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.setProjectPolicy(book.ProfileQuick, false)
	ftPlan := EnqueuePlan{
		PlanID:  "hotfix-01",
		Project: "demo",
		Profile: book.ProfileQuick,
		Outcome: "Fix production panic",
		Tickets: []EnqueueTicket{
			{
				IDRef:        "fix1",
				Title:        "Guard nil pointer",
				DoD:          "Regression test passes",
				AllowedPaths: []string{"v3/internal/engine/enqueue.go"},
				Priority:     1,
				Stack:        "go",
				Field:        "brownfield",
			},
		},
	}
	env.writeRepoFile("docs/hotfix1.json", marshalPlan(t, ftPlan))

	// Normal fast-track without urgent decision.
	normalFTPlan := ftPlan
	normalFTPlan.PlanID = "hotfix-normal"
	env.writeRepoFile("docs/hotfix-normal.json", marshalPlan(t, normalFTPlan))
	resNorm, err := Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:        "docs/hotfix-normal.json",
		FastTrack:       true,
		FastTrackReason: "Small 5-line bugfix",
	})
	if err != nil {
		t.Fatalf("normal fast-track failed: %v", err)
	}
	if !resNorm.FastTrack || resNorm.Tasks[0].UrgentIncident || resNorm.Tasks[0].RequireSpecReview || !resNorm.Tasks[0].Stage3Required {
		t.Fatalf("unexpected normal fast-track task flags: %+v", resNorm.Tasks[0])
	}

	// Urgent decision: wrong ref -> URGENT_DECISION_MISMATCH
	dWrongRef := env.recordUrgentDecision("demo", "other-plan", "approved", env.now+3600_000)
	_, err = Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:         "docs/hotfix1.json",
		FastTrack:        true,
		FastTrackReason:  "Urgent hotfix",
		UrgentDecisionID: dWrongRef.ID,
	})
	assertFaultCode(t, err, "URGENT_DECISION_MISMATCH")

	// Urgent decision: rejected -> URGENT_DECISION_MISMATCH
	dRejected := env.recordUrgentDecision("demo", "hotfix-01", "rejected", env.now+3600_000)
	_, err = Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:         "docs/hotfix1.json",
		FastTrack:        true,
		FastTrackReason:  "Urgent hotfix",
		UrgentDecisionID: dRejected.ID,
	})
	assertFaultCode(t, err, "URGENT_DECISION_MISMATCH")

	// Revoke rejected so we can record a fresh active decision for hotfix-01, then test revocation.
	env.now += 100
	if err := env.book.Change(env.now, "revoke", func(x *book.Tx) error {
		return x.RevokeOwnerDecision(dRejected.ID, "superseded")
	}); err != nil {
		t.Fatal(err)
	}
	env.now += 100
	dRevoked := env.recordUrgentDecision("demo", "hotfix-01", "approved", env.now+3600_000)
	env.now += 100
	if err := env.book.Change(env.now, "revoke", func(x *book.Tx) error {
		return x.RevokeOwnerDecision(dRevoked.ID, "changed mind")
	}); err != nil {
		t.Fatal(err)
	}
	_, err = Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:         "docs/hotfix1.json",
		FastTrack:        true,
		FastTrackReason:  "Urgent hotfix",
		UrgentDecisionID: dRevoked.ID,
	})
	assertFaultCode(t, err, "URGENT_DECISION_REVOKED")

	// Expired urgent decision -> URGENT_DECISION_EXPIRED
	env.now += 100
	dExpired := env.recordUrgentDecision("demo", "hotfix-01", "approved", env.now+10_000)
	env.now += 20_000
	_, err = Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:         "docs/hotfix1.json",
		FastTrack:        true,
		FastTrackReason:  "Urgent hotfix",
		UrgentDecisionID: dExpired.ID,
	})
	assertFaultCode(t, err, "URGENT_DECISION_EXPIRED")

	// Valid approved urgent decision -> succeeds and records decision_consumed:<ID>.
	env.now += 100
	dValid := env.recordUrgentDecision("demo", "hotfix-01", "approved", env.now+3600_000)
	resUrgent, err := Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:         "docs/hotfix1.json",
		FastTrack:        true,
		FastTrackReason:  "Urgent hotfix",
		UrgentDecisionID: dValid.ID,
	})
	if err != nil {
		t.Fatalf("valid urgent enqueue failed: %v", err)
	}
	if !resUrgent.Tasks[0].UrgentIncident || !resUrgent.Tasks[0].FastTrack || !resUrgent.Tasks[0].Stage3Required {
		t.Fatalf("unexpected urgent task flags: %+v", resUrgent.Tasks[0])
	}
	st, _ := env.book.View(0)
	sig := st.Signals[book.DecisionConsumedSignalID(dValid.ID)]
	if sig.Kind != book.SignalDecisionConsumed || sig.Ref != "hotfix-01" {
		t.Fatalf("expected decision_consumed signal for %s -> hotfix-01, got %+v", dValid.ID, sig)
	}

	// Idempotent retry of same plan with same urgent decision succeeds.
	resRetry, err := Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:         "docs/hotfix1.json",
		FastTrack:        true,
		FastTrackReason:  "Urgent hotfix",
		UrgentDecisionID: dValid.ID,
	})
	if err != nil || !resRetry.Idempotent {
		t.Fatalf("expected idempotent retry to succeed, got res=%+v err=%v", resRetry, err)
	}

	// Retry same plan with different fast-track-reason -> ENQUEUE_CONFLICT.
	_, err = Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:         "docs/hotfix1.json",
		FastTrack:        true,
		FastTrackReason:  "Different reason",
		UrgentDecisionID: dValid.ID,
	})
	assertFaultCode(t, err, "ENQUEUE_CONFLICT")

	// Reusing the consumed urgent decision on another plan_id -> URGENT_DECISION_REUSED.
	ftPlan2 := ftPlan
	ftPlan2.PlanID = "hotfix-02"
	env.writeRepoFile("docs/hotfix2.json", marshalPlan(t, ftPlan2))
	beforeCount, _ := env.book.Count()
	_, err = Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:         "docs/hotfix2.json",
		FastTrack:        true,
		FastTrackReason:  "Try to replay urgent decision",
		UrgentDecisionID: dValid.ID,
	})
	assertFaultCode(t, err, "URGENT_DECISION_REUSED")
	afterCount, _ := env.book.Count()
	if afterCount != beforeCount {
		t.Fatalf("expected zero partial writes on URGENT_DECISION_REUSED")
	}
}

func TestEnqueueRequestIDValidation(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.setProjectPolicy(book.ProfileQuick, false)
	ftPlan := EnqueuePlan{
		PlanID:  "req-check-01",
		Project: "demo",
		Profile: book.ProfileQuick,
		Outcome: "Fix",
		Tickets: []EnqueueTicket{
			{
				IDRef:        "t1",
				Title:        "Fix bug",
				DoD:          "Tests pass",
				AllowedPaths: []string{"a.go"},
				Priority:     2,
				Stack:        "go",
				Field:        "brownfield",
			},
		},
	}
	env.writeRepoFile("docs/req.json", marshalPlan(t, ftPlan))

	// Missing request-id
	_, err := Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:        "docs/req.json",
		FastTrack:       true,
		FastTrackReason: "fix",
		RequestID:       "R404",
	})
	assertFaultCode(t, err, "REQUEST_NOT_FOUND")

	// Wrong project request-id & already-active request-id
	if err := env.book.Change(0, "intake", func(x *book.Tx) error {
		x.Put(book.Request{ID: "R_OTHER", Project: "other", Title: "T", Outcome: "O", Raw: "R", Status: "waiting_spec_review", Priority: 2, Created: x.At})
		x.Put(book.Request{ID: "R_ACTIVE", Project: "demo", Title: "T", Outcome: "O", Raw: "R", Status: "active", Priority: 2, Created: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	_, err = Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:        "docs/req.json",
		FastTrack:       true,
		FastTrackReason: "fix",
		RequestID:       "R_OTHER",
	})
	assertFaultCode(t, err, "REQUEST_MISMATCH")

	_, err = Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:        "docs/req.json",
		FastTrack:       true,
		FastTrackReason: "fix",
		RequestID:       "R_ACTIVE",
	})
	assertFaultCode(t, err, "REQUEST_STATE")
}

func TestEnqueueUnenrolledProjectInBook(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.setProjectPolicy(book.ProfileQuick, false)
	ftPlan := EnqueuePlan{
		PlanID:  "ghost-plan",
		Project: "ghost",
		Profile: book.ProfileQuick,
		Outcome: "Fix",
		Tickets: []EnqueueTicket{
			{
				IDRef:        "t1",
				Title:        "Fix",
				DoD:          "Done",
				AllowedPaths: []string{"a.go"},
				Priority:     2,
				Stack:        "go",
				Field:        "brownfield",
			},
		},
	}
	env.writeRepoFile("docs/ghost.json", marshalPlan(t, ftPlan))
	cfg := env.cfg()
	cfg.Project = "ghost"
	_, err := Enqueue(cfg, EnqueueRequest{
		PlanFile:        "docs/ghost.json",
		FastTrack:       true,
		FastTrackReason: "fix",
	})
	assertFaultCode(t, err, "PROJECT_NOT_ENROLLED")
}

func TestEnqueuePreferredModelAgyOpusD139(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))

	// Positive case: agy/claude-opus-5.5 is worker-eligible per D-139.
	plan := EnqueuePlan{
		PlanID:   "agy-opus-worker-01",
		Project:  "demo",
		Profile:  book.ProfileFeature,
		Outcome:  "Verify D-139 opt-in AGY Opus worker",
		SpecPath: "docs/spec.md",
		Tickets: []EnqueueTicket{
			{
				IDRef:          "t1",
				Title:          "Opt-in AGY Opus worker task",
				DoD:            "Unit tests pass",
				AllowedPaths:   []string{"v3/internal/runtime/policy.go"},
				Priority:       2,
				Stack:          "go",
				Field:          "bluefield",
				PreferredModel: "agy/claude-opus-5.5",
			},
		},
	}
	env.writeRepoFile("docs/plan-agy-opus.json", marshalPlan(t, plan))
	sr, _ := env.recordSpecReview("demo", "docs/spec.md", "docs/plan-agy-opus.json", "", book.ProfileFeature, "pass", 0, "", "", 1)

	res, err := Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:     "docs/plan-agy-opus.json",
		SpecReviewID: sr.ID,
	})
	if err != nil {
		t.Fatalf("Enqueue with preferred_model=agy/claude-opus-5.5 failed: %v", err)
	}
	if len(res.Tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(res.Tasks))
	}
	st, err := env.book.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Tasks[res.Tasks[0].TaskID].Preferred; got != "agy/claude-opus-5.5" {
		t.Fatalf("expected task Preferred=agy/claude-opus-5.5, got %q", got)
	}

	// Negative case: pi/claude-opus-5.5 remains ineligible for worker even when enrolled.
	cfgWithPiOpus := env.cfg()
	cfgWithPiOpus.Seats = append(cfgWithPiOpus.Seats, runtime.Seat{Provider: "pi", Family: "anthropic", Model: "claude-opus-5.5"})
	piPlan := plan
	piPlan.PlanID = "pi-opus-worker-01"
	piPlan.Tickets[0].PreferredModel = "pi/claude-opus-5.5"
	env.writeRepoFile("docs/plan-pi-opus.json", marshalPlan(t, piPlan))
	_, err = Enqueue(cfgWithPiOpus, EnqueueRequest{
		PlanFile:     "docs/plan-pi-opus.json",
		SpecReviewID: sr.ID,
	})
	assertFaultCode(t, err, "PLAN_MODEL")
}

func TestEnqueueSeatKeyRoleProvidersWorkerAdmissionAndDispatch(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))

	astra := runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	neon := runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
	opus := runtime.Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"}
	prodSeats := []runtime.Seat{neon, astra, opus}

	makePlan := func(planID, specRel, preferred string) string {
		env.writeRepoFile(specRel, []byte("# Spec "+planID+"\n"))
		p := EnqueuePlan{
			PlanID:   planID,
			Project:  "demo",
			Profile:  book.ProfileFeature,
			Outcome:  "Verify seat-key worker role_providers",
			SpecPath: specRel,
			Tickets: []EnqueueTicket{
				{
					IDRef:          "t1",
					Title:          "Seat-key worker test",
					DoD:            "Unit tests pass",
					AllowedPaths:   []string{"v3/internal/engine/enqueue.go"},
					Priority:       2,
					Stack:          "go",
					Field:          "bluefield",
					PreferredModel: preferred,
				},
			},
		}
		rel := "docs/plan-" + planID + ".json"
		env.writeRepoFile(rel, marshalPlan(t, p))
		return rel
	}

	// 1. Default production worker: ["codex", "agy/gemini-4-neon"] accepts agy/gemini-4-neon.
	neonPlan := makePlan("seatkey-neon-ok", "docs/spec-seatkey-neon.md", "agy/gemini-4-neon")
	srNeon, _ := env.recordSpecReview("demo", "docs/spec-seatkey-neon.md", neonPlan, "", book.ProfileFeature, "pass", 0, "", "", 1)
	cfgDefault := env.cfg()
	cfgDefault.Seats = prodSeats
	cfgDefault.RoleProviders = map[string][]string{
		"teamlead":    {"agy/gemini-4-neon"},
		"worker":      {"codex", "agy/gemini-4-neon"},
		"critic":      {"codex", "agy/gemini-4-neon"},
		"spec_review": {"codex", "agy/gemini-4-neon"},
		"arbiter":     {"agy/claude-opus-5.5", "codex", "agy/gemini-4-neon"},
	}
	resNeon, err := Enqueue(cfgDefault, EnqueueRequest{PlanFile: neonPlan, SpecReviewID: srNeon.ID})
	if err != nil {
		t.Fatalf("expected agy/gemini-4-neon to be accepted under worker=[codex, agy/gemini-4-neon], got %v", err)
	}
	if resNeon.Tasks[0].Preferred != "agy/gemini-4-neon" {
		t.Fatalf("got preferred %q, want agy/gemini-4-neon", resNeon.Tasks[0].Preferred)
	}

	// 2. Same production worker: ["codex", "agy/gemini-4-neon"] rejects agy/claude-opus-5.5 with PLAN_MODEL.
	opusBlockedPlan := makePlan("seatkey-opus-blocked", "docs/spec-seatkey-opus-blocked.md", "agy/claude-opus-5.5")
	srOpusBlocked, _ := env.recordSpecReview("demo", "docs/spec-seatkey-opus-blocked.md", opusBlockedPlan, "", book.ProfileFeature, "pass", 0, "", "", 1)
	_, err = Enqueue(cfgDefault, EnqueueRequest{PlanFile: opusBlockedPlan, SpecReviewID: srOpusBlocked.ID})
	assertFaultCode(t, err, "PLAN_MODEL")

	// 3. Explicit opt-in worker: ["codex", "agy/gemini-4-neon", "agy/claude-opus-5.5"] accepts agy/claude-opus-5.5
	// through BOTH Enqueue admission AND Engine worker dispatch routing.
	opusAllowedPlan := makePlan("seatkey-opus-allowed", "docs/spec-seatkey-opus-allowed.md", "agy/claude-opus-5.5")
	srOpusAllowed, _ := env.recordSpecReview("demo", "docs/spec-seatkey-opus-allowed.md", opusAllowedPlan, "", book.ProfileFeature, "pass", 0, "", "", 1)
	cfgOptIn := cfgDefault
	cfgOptIn.RoleProviders = map[string][]string{
		"teamlead":    {"agy/gemini-4-neon"},
		"worker":      {"codex", "agy/gemini-4-neon", "agy/claude-opus-5.5"},
		"critic":      {"codex", "agy/gemini-4-neon"},
		"spec_review": {"codex", "agy/gemini-4-neon"},
		"arbiter":     {"agy/claude-opus-5.5", "codex", "agy/gemini-4-neon"},
	}
	resOpus, err := Enqueue(cfgOptIn, EnqueueRequest{PlanFile: opusAllowedPlan, SpecReviewID: srOpusAllowed.ID})
	if err != nil {
		t.Fatalf("expected agy/claude-opus-5.5 to be accepted when explicitly listed in worker role_providers, got %v", err)
	}
	st, err := env.book.View(0)
	if err != nil {
		t.Fatal(err)
	}
	task := st.Tasks[resOpus.Tasks[0].TaskID]
	if task.Preferred != "agy/claude-opus-5.5" {
		t.Fatalf("expected task Preferred=agy/claude-opus-5.5, got %q", task.Preferred)
	}

	eng := Engine{Policy: Policy{
		Seats:         prodSeats,
		RoleProviders: cfgOptIn.RoleProviders,
	}}
	q := map[string]int{key(astra): 80, key(neon): 80, key(opus): 75}
	gotWorker, err := eng.routeWorkerForTask(task, q, nil)
	if err != nil || gotWorker != opus {
		t.Fatalf("dispatch routeWorkerForTask = %+v err=%v, want %+v", gotWorker, err, opus)
	}
}

func TestEnqueueBranchNamingAndLegacyPreservation(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))
	env.writeRepoFile("docs/tickets.md", []byte("# Tickets\n"))

	// Seed a historical df3/* task in book.db before enqueuing new tasks.
	if err := env.book.Change(env.now-1000, "seed_legacy", func(x *book.Tx) error {
		x.Put(book.Task{
			ID:      "T01",
			Request: "R0",
			Project: "demo",
			Profile: book.ProfileFeature,
			Title:   "Historical pre-rebrand task",
			Role:    "worker",
			Status:  "done",
			Branch:  "df3/T01",
			Effort:  "high",
			Max:     2,
			Created: x.At,
			Release: "not_required",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	plan := validNormalPlan()
	plan.PlanID = "w2r-p1-09-branch-naming"
	env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))
	sr, _ := env.recordSpecReview("demo", "docs/spec.md", "docs/plan.json", "docs/tickets.md", book.ProfileFeature, "pass", 0, "", "", 1)

	res, err := Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:     "docs/plan.json",
		SpecReviewID: sr.ID,
	})
	if err != nil {
		t.Fatalf("Enqueue failed: %v", err)
	}
	if len(res.Tasks) != 3 {
		t.Fatalf("expected 3 tasks, got %d", len(res.Tasks))
	}

	st, err := env.book.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Tasks["T01"].Branch; got != "df3/T01" {
		t.Fatalf("historical task T01 branch mutated: got %q, want %q", got, "df3/T01")
	}
	for _, tk := range res.Tasks {
		stored, ok := st.Tasks[tk.TaskID]
		if !ok {
			t.Fatalf("enqueued task %s missing from book", tk.TaskID)
		}
		wantBranch := "df/" + tk.TaskID
		if stored.Branch != wantBranch {
			t.Fatalf("enqueued task %s branch = %q, want %q", tk.TaskID, stored.Branch, wantBranch)
		}
	}

	// Idempotent replay must preserve both historical df3/* and new df/* branches.
	replay, err := Enqueue(env.cfg(), EnqueueRequest{
		PlanFile:     "docs/plan.json",
		SpecReviewID: sr.ID,
	})
	if err != nil {
		t.Fatalf("idempotent replay failed: %v", err)
	}
	if !replay.Idempotent {
		t.Fatalf("expected idempotent replay")
	}
	stAfter, err := env.book.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if got := stAfter.Tasks["T01"].Branch; got != "df3/T01" {
		t.Fatalf("historical task T01 branch changed after replay: got %q", got)
	}
	for _, tk := range replay.Tasks {
		wantBranch := "df/" + tk.TaskID
		if got := stAfter.Tasks[tk.TaskID].Branch; got != wantBranch {
			t.Fatalf("replayed task %s branch = %q, want %q", tk.TaskID, got, wantBranch)
		}
	}
}

func TestEnqueueReviewBundleContinuityAndFailClosed(t *testing.T) {
	setupCandidateCase := func(t *testing.T, planID string, withTickets bool) (*enqueueTestEnv, string, specreview.Packet, string, []byte, book.SpecReview, string, string) {
		t.Helper()
		env := newEnqueueTestEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		dfStore := filepath.Join(home, ".local", "state", "df-live", "spec-reviews")
		df3Store := filepath.Join(home, ".local", "state", "df3-live", "spec-reviews")
		if err := os.MkdirAll(dfStore, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(df3Store, 0700); err != nil {
			t.Fatal(err)
		}

		env.writeRepoFile("docs/spec.md", []byte("# Unified Bundle Spec\n"))
		ticketsPath := ""
		if withTickets {
			ticketsPath = "docs/tickets.md"
			env.writeRepoFile(ticketsPath, []byte("# Unified Tickets\n"))
		}
		plan := validNormalPlan()
		plan.PlanID = planID
		plan.Tickets = plan.Tickets[:1]
		plan.TicketsPath = ticketsPath
		planRel := "docs/plan-" + planID + ".json"
		env.writeRepoFile(planRel, marshalPlan(t, plan))

		pkt, err := specreview.ReadPacket(env.repo, "demo", "docs/spec.md", planRel, ticketsPath)
		if err != nil {
			t.Fatalf("ReadPacket: %v", err)
		}
		caseID := book.SpecReviewCaseID("demo", pkt.SpecPath)
		reportPayload := []byte(fmt.Sprintf(`{"case_id":%q,"round":1,"status":"pass"}`, caseID))

		storedLegacy, err := specreview.WriteArtifacts(df3Store, true, pkt, caseID, 1, reportPayload)
		if err != nil {
			t.Fatalf("WriteArtifacts(df3Store): %v", err)
		}

		var committed book.SpecReview
		if err := env.book.Change(0, "spec_review", func(x *book.Tx) error {
			var rErr error
			committed, rErr = x.RecordSpecReview(book.SpecReview{
				CaseID:         caseID,
				Project:        "demo",
				Round:          1,
				SpecPath:       pkt.SpecPath,
				PlanPath:       pkt.PlanPath,
				TicketsPath:    pkt.TicketsPath,
				Profile:        book.ProfileFeature,
				SpecSHA256:     pkt.SpecSHA256,
				PlanSHA256:     pkt.PlanSHA256,
				TicketsSHA256:  pkt.TicketsSHA256,
				ManifestSHA256: pkt.ManifestSHA256,
				ReportRelPath:  storedLegacy.ReportRelPath,
				ReportSHA256:   storedLegacy.ReportSHA256,
				Status:         "pass",
				OpenFindings:   0,
				Summary:        "blind review",
			})
			return rErr
		}); err != nil {
			t.Fatalf("RecordSpecReview: %v", err)
		}
		return env, planRel, pkt, caseID, reportPayload, committed, dfStore, df3Store
	}

	t.Run("legacy_only_df3_live_succeeds_when_both_roots_exist", func(t *testing.T) {
		env, planRel, _, _, _, sr, dfStore, _ := setupCandidateCase(t, "w2r-p1-10-legacy", true)
		// Populate an unrelated round in df-live so df-live is non-empty.
		unrelated := filepath.Join(dfStore, "demo", "other-case", "round-1")
		if err := os.MkdirAll(unrelated, 0700); err != nil {
			t.Fatal(err)
		}
		cfg := env.cfg()
		cfg.StoreDir = "" // Use CandidateStoreDirs(HOME)
		res, err := Enqueue(cfg, EnqueueRequest{PlanFile: planRel, SpecReviewID: sr.ID})
		if err != nil {
			t.Fatalf("expected legacy-only df3-live bundle to succeed when both roots exist, got %v", err)
		}
		if len(res.Tasks) != 1 || res.SpecReviewID != sr.ID {
			t.Fatalf("unexpected enqueue result: %+v", res)
		}
	})

	t.Run("canonical_df_live_and_identical_both_roots_succeed", func(t *testing.T) {
		env, planRel, pkt, caseID, reportPayload, sr, dfStore, _ := setupCandidateCase(t, "w2r-p1-10-both-identical", false)
		if _, err := specreview.WriteArtifacts(dfStore, true, pkt, caseID, 1, reportPayload); err != nil {
			t.Fatalf("WriteArtifacts(dfStore): %v", err)
		}
		cfg := env.cfg()
		cfg.StoreDir = ""
		res, err := Enqueue(cfg, EnqueueRequest{PlanFile: planRel, SpecReviewID: sr.ID})
		if err != nil {
			t.Fatalf("expected identical complete copies in df-live and df3-live to succeed, got %v", err)
		}
		if len(res.Tasks) != 1 {
			t.Fatalf("unexpected enqueue result: %+v", res)
		}
	})

	t.Run("partial_copy_in_df_live_fails_closed_even_when_df3_live_complete", func(t *testing.T) {
		env, planRel, pkt, caseID, reportPayload, sr, dfStore, _ := setupCandidateCase(t, "w2r-p1-10-partial", false)
		dfArt, err := specreview.WriteArtifacts(dfStore, true, pkt, caseID, 1, reportPayload)
		if err != nil {
			t.Fatalf("WriteArtifacts(dfStore): %v", err)
		}
		if err := os.Remove(dfArt.PlanSnapPath); err != nil {
			t.Fatal(err)
		}
		cfg := env.cfg()
		cfg.StoreDir = ""
		beforeCount, _ := env.book.Count()
		_, err = Enqueue(cfg, EnqueueRequest{PlanFile: planRel, SpecReviewID: sr.ID})
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
		afterCount, _ := env.book.Count()
		if afterCount != beforeCount {
			t.Fatalf("expected zero partial writes on partial bundle failure, got %d -> %d", beforeCount, afterCount)
		}
	})

	t.Run("conflicting_copy_across_df_live_and_df3_live_fails_closed", func(t *testing.T) {
		env, planRel, pkt, caseID, reportPayload, sr, dfStore, _ := setupCandidateCase(t, "w2r-p1-10-conflict", false)
		dfArt, err := specreview.WriteArtifacts(dfStore, true, pkt, caseID, 1, reportPayload)
		if err != nil {
			t.Fatalf("WriteArtifacts(dfStore): %v", err)
		}
		if err := os.WriteFile(dfArt.SpecSnapPath, []byte("# Conflicting Spec Copy\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := env.cfg()
		cfg.StoreDir = ""
		beforeCount, _ := env.book.Count()
		_, err = Enqueue(cfg, EnqueueRequest{PlanFile: planRel, SpecReviewID: sr.ID})
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
		afterCount, _ := env.book.Count()
		if afterCount != beforeCount {
			t.Fatalf("expected zero partial writes on conflicting bundle failure, got %d -> %d", beforeCount, afterCount)
		}
	})

	t.Run("partial_or_conflicting_df3_live_fails_closed_even_when_df_live_complete", func(t *testing.T) {
		env, planRel, pkt, caseID, reportPayload, sr, dfStore, df3Store := setupCandidateCase(t, "w2r-p1-10-df3-corrupt", false)
		if _, err := specreview.WriteArtifacts(dfStore, true, pkt, caseID, 1, reportPayload); err != nil {
			t.Fatalf("WriteArtifacts(dfStore): %v", err)
		}
		df3Spec := filepath.Join(df3Store, filepath.Dir(filepath.FromSlash(sr.ReportRelPath)), "spec.snapshot")
		if err := os.WriteFile(df3Spec, []byte("# Corrupt Legacy Spec Copy\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := env.cfg()
		cfg.StoreDir = ""
		beforeCount, _ := env.book.Count()
		_, err := Enqueue(cfg, EnqueueRequest{PlanFile: planRel, SpecReviewID: sr.ID})
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
		afterCount, _ := env.book.Count()
		if afterCount != beforeCount {
			t.Fatalf("expected zero partial writes when df3-live conflicts with complete df-live, got %d -> %d", beforeCount, afterCount)
		}

		if err := os.Remove(df3Spec); err != nil {
			t.Fatal(err)
		}
		_, err = Enqueue(cfg, EnqueueRequest{PlanFile: planRel, SpecReviewID: sr.ID})
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
	})

	t.Run("explicit_store_dir_rejects_missing_or_tampered_snapshots", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		plan := validNormalPlan()
		plan.PlanID = "w2r-p1-10-explicit"
		plan.Tickets = plan.Tickets[:1]
		env.writeRepoFile("docs/spec.md", []byte("# Explicit Spec\n"))
		env.writeRepoFile("docs/tickets.md", []byte("# Explicit Tickets\n"))
		env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))
		sr, reportAbs := env.recordSpecReview("demo", "docs/spec.md", "docs/plan.json", "docs/tickets.md", book.ProfileFeature, "pass", 0, "", "", 1)
		roundDir := filepath.Dir(reportAbs)

		// Tamper tickets.snapshot while report.json remains valid -> SPEC_REVIEW_STALE.
		if err := os.WriteFile(filepath.Join(roundDir, "tickets.snapshot"), []byte("# Tampered Tickets\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr.ID})
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")

		// Restore tickets.snapshot, delete spec.snapshot -> SPEC_REVIEW_STALE.
		if err := os.WriteFile(filepath.Join(roundDir, "tickets.snapshot"), []byte("# Explicit Tickets\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(roundDir, "spec.snapshot")); err != nil {
			t.Fatal(err)
		}
		_, err = Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr.ID})
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
	})

	t.Run("production_disallows_tmp_candidate_store", func(t *testing.T) {
		tmpHome, err := os.MkdirTemp("/tmp", "df-tmp-store-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmpHome) })

		env, planRel, pkt, caseID, reportPayload, sr, _, _ := setupCandidateCase(t, "w2r-p1-10-notmp", false)
		dfStore := filepath.Join(tmpHome, ".local", "state", "df-live", "spec-reviews")
		if _, err := specreview.WriteArtifacts(dfStore, true, pkt, caseID, 1, reportPayload); err != nil {
			t.Fatalf("WriteArtifacts(tmpHome dfStore): %v", err)
		}
		t.Setenv("HOME", tmpHome)
		cfg := env.cfg()
		cfg.StoreDir = ""
		cfg.AllowTempStoreTest = false
		_, err = Enqueue(cfg, EnqueueRequest{PlanFile: planRel, SpecReviewID: sr.ID})
		assertFaultCode(t, err, "STORE_DIR_TMP")
	})
}

func TestDraftResolvesStrictDefaultsProfilesAndDiagnostics(t *testing.T) {
	seats := []runtime.Seat{
		{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
		{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
	}
	baseCfg := DraftConfig{Project: "demo", Seats: seats}
	minimal := []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"Report tests pass","allowed_paths":["report.go"],"stack":"go"}]}`)

	res, err := Draft(baseCfg, DraftRequest{Input: minimal})
	if err != nil {
		t.Fatalf("Draft minimal: %v", err)
	}
	plan := res.Plan
	if plan.Project != "demo" || plan.Profile != book.ProfileFeature || plan.Simplify == nil || !*plan.Simplify {
		t.Fatalf("resolved profile/simplify mismatch: %+v", plan)
	}
	if len(plan.Tickets) != 1 {
		t.Fatalf("ticket count = %d", len(plan.Tickets))
	}
	tk := plan.Tickets[0]
	if tk.Deps == nil || len(tk.Deps) != 0 || tk.Priority != 2 || tk.Field != "brownfield" || tk.ReviewMode != "dual" || tk.Stack != "go" {
		t.Fatalf("ticket defaults mismatch: %+v", tk)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"deps":[]`) {
		t.Fatalf("complete plan must emit explicit empty deps: %s", raw)
	}
	decoded, err := decodeStrictPlan(raw)
	if err != nil {
		t.Fatalf("draft output must decode as strict plan: %v", err)
	}
	if _, err := validatePlan("demo", decoded, false, workerEligibleSeats(seats, nil), false, "", nil); err != nil {
		t.Fatalf("draft output must pass shared validation: %v", err)
	}
	if !res.Diagnostics.Valid || res.Diagnostics.Profile != book.ProfileFeature || !res.Diagnostics.Simplify || !res.Diagnostics.Stage3Required || len(res.Diagnostics.Gates) != 1 {
		t.Fatalf("diagnostics mismatch: %+v", res.Diagnostics)
	}
	gate := res.Diagnostics.Gates[0]
	if gate.IDRef != "t1" || gate.Role != "worker" || gate.ReviewMode != "dual" || !gate.RequireSpecReview || gate.SecurityAudit || gate.FastTrack || gate.UrgentIncident || !gate.Simplify {
		t.Fatalf("gate mismatch: %+v", gate)
	}

	// Enrolled default_profile applies when input and flag omit profile.
	hardCfg := DraftConfig{Project: "demo", DefaultProfile: book.ProfileHardened, Seats: seats}
	hardRes, err := Draft(hardCfg, DraftRequest{Input: minimal})
	if err != nil {
		t.Fatalf("Draft with hardened default: %v", err)
	}
	if hardRes.Plan.Profile != book.ProfileHardened || !*hardRes.Plan.Simplify || !hardRes.Diagnostics.Gates[0].RequireSpecReview {
		t.Fatalf("hardened diagnostics mismatch: %+v", hardRes)
	}

	// Explicit input and flag profile must match and resolve research as a code profile.
	researchIn := []byte(`{"plan_id":"draft-one","profile":"research","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"Report tests pass","allowed_paths":["report.go"],"stack":"go"}]}`)
	researchRes, err := Draft(baseCfg, DraftRequest{Input: researchIn, Profile: "research"})
	if err != nil {
		t.Fatalf("Draft research: %v", err)
	}
	if researchRes.Plan.Profile != book.ProfileResearch || *researchRes.Plan.Simplify || researchRes.Diagnostics.Simplify {
		t.Fatalf("research profile or simplify mismatch: %+v", researchRes)
	}
	featureMatch := []byte(`{"plan_id":"draft-one","profile":"feature","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"Report tests pass","allowed_paths":["report.go"],"stack":"go"}]}`)
	if _, err := Draft(DraftConfig{Project: "demo", DefaultProfile: book.ProfileFeature, Seats: seats}, DraftRequest{Input: featureMatch, Profile: "feature"}); err != nil {
		t.Fatalf("matching input/flag profile rejected: %v", err)
	}

	// Explicit simplify overrides before Stage 3 and stays in emitted bytes.
	noSimplify := []byte(`{"plan_id":"draft-one","simplify":false,"outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"Report tests pass","allowed_paths":["report.go"],"stack":"go"}]}`)
	noSimpRes, err := Draft(baseCfg, DraftRequest{Input: noSimplify})
	if err != nil || noSimpRes.Plan.Simplify == nil || *noSimpRes.Plan.Simplify || noSimpRes.Diagnostics.Simplify {
		t.Fatalf("explicit simplify=false not resolved: %+v, %v", noSimpRes, err)
	}
	flagSimplify, err := Draft(DraftConfig{Project: "demo", Seats: seats, Simplify: true}, DraftRequest{Input: researchIn, Profile: "research"})
	if err != nil || !*flagSimplify.Plan.Simplify || !flagSimplify.Diagnostics.Simplify {
		t.Fatalf("--simplify flag not resolved: %+v, %v", flagSimplify, err)
	}
	ticketOverride := []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","simplify":false,"title":"Add report","dod":"Report tests pass","allowed_paths":["report.go"],"stack":"go"}]}`)
	ticketRes, err := Draft(baseCfg, DraftRequest{Input: ticketOverride})
	if err != nil || !ticketRes.Diagnostics.Simplify || ticketRes.Diagnostics.Gates[0].Simplify {
		t.Fatalf("ticket simplify override mismatch: %+v, %v", ticketRes, err)
	}

	retiredModel := "claude-" + "sonnet"
	privateEmail := "secret" + "@" + "example.com"
	retiredInput := []byte(fmt.Sprintf(`{"plan_id":"draft-one","outcome":"Use %s here","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`, retiredModel))
	privateInput := []byte(fmt.Sprintf(`{"plan_id":"draft-one","outcome":"Contact %s","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`, privateEmail))
	cases := []struct {
		name string
		cfg  DraftConfig
		req  DraftRequest
		code string
	}{
		{"profile_conflict", baseCfg, DraftRequest{Input: featureMatch, Profile: "quick"}, "PROFILE_CONFLICT"},
		{"invalid_input_profile", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","profile":"bogus","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_PROFILE"},
		{"invalid_flag_profile", baseCfg, DraftRequest{Input: minimal, Profile: "bogus"}, "PLAN_PROFILE"},
		{"invalid_enrolled_default", DraftConfig{Project: "demo", DefaultProfile: "bogus", Seats: seats}, DraftRequest{Input: minimal}, "PLAN_PROFILE"},
		{"downgrade_hardened", hardCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","profile":"quick","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PROFILE_DOWNGRADE"},
		{"downgrade_feature_flag", hardCfg, DraftRequest{Input: minimal, Profile: "feature"}, "PROFILE_DOWNGRADE"},
		{"downgrade_feature_default", DraftConfig{Project: "demo", DefaultProfile: book.ProfileFeature, Seats: seats}, DraftRequest{Input: []byte(`{"plan_id":"draft-one","profile":"quick","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PROFILE_DOWNGRADE"},
		{"project_mismatch", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","project":"other","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_PROJECT_MISMATCH"},
		{"duplicate_key", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"a","plan_id":"b","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_JSON"},
		{"unknown_fast_track_field", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","fast_track":true,"outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_JSON"},
		{"unknown_ticket_field", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go","rogue":true}]}`)}, "PLAN_JSON"},
		{"retired_model_outcome", baseCfg, DraftRequest{Input: retiredInput}, "HYGIENE_PLAN_DRAFT"},
		{"private_input", baseCfg, DraftRequest{Input: privateInput}, "HYGIENE_PLAN_DRAFT"},
		{"empty_input", baseCfg, DraftRequest{Input: nil}, "PLAN_JSON"},
		{"oversize_input", baseCfg, DraftRequest{Input: append(append([]byte(nil), minimal...), make([]byte, maxEnqueueDraftInputBytes)...)}, "PLAN_JSON"},
		{"missing_plan_id", baseCfg, DraftRequest{Input: []byte(`{"outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_ID"},
		{"missing_outcome", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_OUTCOME"},
		{"missing_spec", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_SPEC_PATH"},
		{"missing_tickets", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md"}`)}, "PLAN_TICKETS"},
		{"missing_id_ref", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_ID_REF"},
		{"missing_title", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_TITLE"},
		{"missing_dod", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_DOD"},
		{"missing_allowed_paths", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","stack":"go"}]}`)}, "PLAN_ALLOWED_PATHS"},
		{"invalid_allowed_path", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["/etc/passwd"],"stack":"go"}]}`)}, "PLAN_ALLOWED_PATHS"},
		{"missing_stack", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Add report","dod":"D","allowed_paths":["a.go"]}]}`)}, "PLAN_EFFORT"},
		{"explicit_zero_priority", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","priority":0,"title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_PRIORITY"},
		{"bad_review_mode", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","review_mode":"triple","title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_REVIEW_MODE"},
		{"self_cycle", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","deps":["t1"],"title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_CYCLE"},
		{"unknown_dep", baseCfg, DraftRequest{Input: []byte(`{"plan_id":"draft-one","outcome":"Add report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","deps":["missing"],"title":"Add report","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)}, "PLAN_DEPS"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Draft(tc.cfg, tc.req)
			assertFaultCode(t, err, tc.code)
		})
	}
}

func TestEnqueueSharedScopePublishPolicyAndMissingReview(t *testing.T) {
	t.Run("publish_single_guard_before_mutation", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		if err := env.book.Change(env.now, "policy", func(x *book.Tx) error {
			x.Put(book.Project{ID: "demo", Name: "Demo", Space: "sp1", Slots: 2, Rank: 1, Push: true})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		cfg := env.cfg()
		cfg.Publish = true
		plan := validNormalPlan()
		env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))
		before, _ := env.book.Count()
		req := EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: "SR1"}

		_, err := Enqueue(cfg, req)
		assertFaultCode(t, err, "PUBLISH_SINGLE_REQUIRED")
		state, _ := env.book.View(0)
		_, err = Validate(cfg, state, req)
		assertFaultCode(t, err, "PUBLISH_SINGLE_REQUIRED")
		after, _ := env.book.Count()
		if after != before {
			t.Fatalf("publish guard mutated Book: before=%d after=%d", before, after)
		}

		multiInput := []byte(`{"plan_id":"pub-multi","outcome":"Publish work","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"One","dod":"D","allowed_paths":["a.go"],"stack":"go"},{"id_ref":"t2","deps":["t1"],"title":"Two","dod":"D","allowed_paths":["b.go"],"stack":"go"}]}`)
		_, err = Draft(DraftConfig{Project: "demo", Seats: env.seats, Publish: true}, DraftRequest{Input: multiInput})
		assertFaultCode(t, err, "PUBLISH_SINGLE_REQUIRED")

		singleInput := []byte(`{"plan_id":"pub-one","outcome":"Publish work","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"One","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)
		res, err := Draft(DraftConfig{Project: "demo", Seats: env.seats, Publish: true}, DraftRequest{Input: singleInput})
		if err != nil || len(res.Diagnostics.Gates) != 1 || res.Diagnostics.Gates[0].Role != "release" || !res.Diagnostics.Gates[0].RequireSpecReview {
			t.Fatalf("single publish draft gate mismatch: %+v, %v", res, err)
		}
	})

	t.Run("scope_omission_shared_validation", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		plan := validNormalPlan()
		plan.Tickets[0].AllowedPaths = nil
		env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))
		before, _ := env.book.Count()
		req := EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: "SR1"}
		_, err := Enqueue(env.cfg(), req)
		assertFaultCode(t, err, "PLAN_ALLOWED_PATHS")
		state, _ := env.book.View(0)
		_, err = Validate(env.cfg(), state, req)
		assertFaultCode(t, err, "PLAN_ALLOWED_PATHS")
		after, _ := env.book.Count()
		if after != before {
			t.Fatalf("scope omission mutated Book: before=%d after=%d", before, after)
		}
	})

	t.Run("profile_downgrade_validate_and_enqueue", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		cfg := env.cfg()
		cfg.DefaultProfile = book.ProfileFeature
		plan := validNormalPlan()
		plan.Profile = book.ProfileQuick
		plan.Tickets = plan.Tickets[:1]
		plan.TicketsPath = ""
		env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))
		env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))
		before, _ := env.book.Count()
		req := EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: "SR1"}
		_, err := Enqueue(cfg, req)
		assertFaultCode(t, err, "PROFILE_DOWNGRADE")
		state, _ := env.book.View(0)
		_, err = Validate(cfg, state, req)
		assertFaultCode(t, err, "PROFILE_DOWNGRADE")
		after, _ := env.book.Count()
		if after != before {
			t.Fatalf("profile downgrade mutated Book: before=%d after=%d", before, after)
		}
	})

	t.Run("missing_review_and_fast_track_misuse", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		plan := validNormalPlan()
		plan.Tickets = plan.Tickets[:1]
		plan.TicketsPath = ""
		env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))
		env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))
		state, _ := env.book.View(0)
		before, _ := env.book.Count()

		_, err := Validate(env.cfg(), state, EnqueueRequest{PlanFile: "docs/plan.json"})
		assertFaultCode(t, err, "SPEC_REVIEW_REQUIRED")
		_, err = Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json"})
		assertFaultCode(t, err, "SPEC_REVIEW_REQUIRED")
		_, err = Validate(env.cfg(), state, EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: "SR999"})
		assertFaultCode(t, err, "SPEC_REVIEW_NOT_FOUND")

		badReqs := []struct {
			name string
			req  EnqueueRequest
			code string
		}{
			{"fast_no_reason", EnqueueRequest{PlanFile: "docs/plan.json", FastTrack: true}, "FAST_TRACK_REASON"},
			{"fast_with_review", EnqueueRequest{PlanFile: "docs/plan.json", FastTrack: true, FastTrackReason: "small", SpecReviewID: "SR1"}, "ENQUEUE_MODE"},
			{"reason_without_fast", EnqueueRequest{PlanFile: "docs/plan.json", FastTrackReason: "small", SpecReviewID: "SR1"}, "ENQUEUE_MODE"},
			{"urgent_without_fast", EnqueueRequest{PlanFile: "docs/plan.json", UrgentDecisionID: "D1", SpecReviewID: "SR1"}, "ENQUEUE_MODE"},
		}
		for _, tc := range badReqs {
			t.Run(tc.name, func(t *testing.T) {
				_, err := Validate(env.cfg(), state, tc.req)
				assertFaultCode(t, err, tc.code)
			})
		}

		ftWithSpec := plan
		ftWithSpec.PlanID = "ft-spec"
		env.writeRepoFile("docs/ft-spec.json", marshalPlan(t, ftWithSpec))
		_, err = Validate(env.cfg(), state, EnqueueRequest{PlanFile: "docs/ft-spec.json", FastTrack: true, FastTrackReason: "small"})
		assertFaultCode(t, err, "FAST_TRACK_SPEC_FORBIDDEN")

		ftNoSpec := plan
		ftNoSpec.PlanID = "ft-ok"
		ftNoSpec.SpecPath = ""
		ftNoSpec.Tickets = append(ftNoSpec.Tickets, ftNoSpec.Tickets[0])
		ftNoSpec.Tickets[1].IDRef = "t2"
		env.writeRepoFile("docs/ft-multi.json", marshalPlan(t, ftNoSpec))
		_, err = Validate(env.cfg(), state, EnqueueRequest{PlanFile: "docs/ft-multi.json", FastTrack: true, FastTrackReason: "small"})
		assertFaultCode(t, err, "FAST_TRACK_TICKETS")

		ftHardened := ftNoSpec
		ftHardened.PlanID = "ft-hardened"
		ftHardened.Tickets = ftHardened.Tickets[:1]
		ftHardened.Profile = book.ProfileHardened
		env.writeRepoFile("docs/ft-hardened.json", marshalPlan(t, ftHardened))
		_, err = Validate(env.cfg(), state, EnqueueRequest{PlanFile: "docs/ft-hardened.json", FastTrack: true, FastTrackReason: "small"})
		assertFaultCode(t, err, "FAST_TRACK_HARDENED")

		ftDual := ftNoSpec
		ftDual.PlanID = "ft-dual"
		ftDual.Tickets = ftDual.Tickets[:1]
		ftDual.Tickets[0].ReviewMode = "dual"
		env.writeRepoFile("docs/ft-dual.json", marshalPlan(t, ftDual))
		_, err = Validate(env.cfg(), state, EnqueueRequest{PlanFile: "docs/ft-dual.json", FastTrack: true, FastTrackReason: "small"})
		assertFaultCode(t, err, "FAST_TRACK_DUAL")

		after, _ := env.book.Count()
		if after != before {
			t.Fatalf("validate misuse mutated Book: before=%d after=%d", before, after)
		}
	})
}

func TestValidateReadOnlyPreflightIdempotencyAndUrgentDecision(t *testing.T) {
	t.Run("normal_review_preflight_and_safe_replay", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		plan := validNormalPlan()
		env.writeRepoFile("docs/spec.md", []byte("# Spec v1\n"))
		env.writeRepoFile("docs/tickets.md", []byte("# Tickets v1\n"))
		env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))
		sr, _ := env.recordSpecReview("demo", "docs/spec.md", "docs/plan.json", "docs/tickets.md", book.ProfileFeature, "pass", 0, "", "", 1)
		before, _ := env.book.Count()
		state, _ := env.book.View(0)
		req := EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr.ID}

		diag, err := Validate(env.cfg(), state, req)
		if err != nil {
			t.Fatalf("Validate: %v", err)
		}
		if !diag.Valid || diag.Idempotent || diag.Project != "demo" || diag.PlanID != plan.PlanID || diag.Profile != book.ProfileFeature || !diag.Simplify || !diag.Stage3Required || len(diag.Gates) != len(plan.Tickets) {
			t.Fatalf("unexpected diagnostics: %+v", diag)
		}
		if diag.ManifestSHA256 == "" || diag.Digest == "" {
			t.Fatalf("missing manifest/digest diagnostics: %+v", diag)
		}
		afterValidate, _ := env.book.Count()
		if afterValidate != before {
			t.Fatalf("Validate mutated Book: before=%d after=%d", before, afterValidate)
		}

		res, err := Enqueue(env.cfg(), req)
		if err != nil || res.Idempotent || len(res.Tasks) != len(plan.Tickets) {
			t.Fatalf("Enqueue: %+v, %v", res, err)
		}
		if res.Digest != diag.Digest || res.ManifestSHA256 != diag.ManifestSHA256 {
			t.Fatalf("validate/enqueue digest mismatch: %+v vs %+v", res, diag)
		}
		afterEnqueue, _ := env.book.Count()
		if afterEnqueue <= afterValidate {
			t.Fatalf("enqueue did not publish facts")
		}

		state2, _ := env.book.View(0)
		diag2, err := Validate(env.cfg(), state2, req)
		if err != nil || !diag2.Valid || !diag2.Idempotent || diag2.Digest != res.Digest {
			t.Fatalf("idempotent Validate: %+v, %v", diag2, err)
		}
		again, err := Enqueue(env.cfg(), req)
		if err != nil || !again.Idempotent || again.Digest != res.Digest || again.RequestID != res.RequestID {
			t.Fatalf("idempotent Enqueue: %+v, %v", again, err)
		}
		for i := range res.Tasks {
			if again.Tasks[i].TaskID != res.Tasks[i].TaskID {
				t.Fatalf("replay task IDs changed: %+v vs %+v", again.Tasks, res.Tasks)
			}
		}
		afterReplay, _ := env.book.Count()
		if afterReplay != afterEnqueue {
			t.Fatalf("idempotent replay mutated Book: before=%d after=%d", afterEnqueue, afterReplay)
		}

		conflictReq := req
		conflictReq.RequestID = "R999"
		_, err = Validate(env.cfg(), state2, conflictReq)
		assertFaultCode(t, err, "ENQUEUE_CONFLICT")
		conflictSimplify := req
		conflictSimplify.Simplify = true
		_, err = Enqueue(env.cfg(), conflictSimplify)
		assertFaultCode(t, err, "ENQUEUE_CONFLICT")
		afterConflicts, _ := env.book.Count()
		if afterConflicts != afterReplay {
			t.Fatalf("conflicting replay mutated Book: before=%d after=%d", afterReplay, afterConflicts)
		}
	})

	t.Run("digest_drift_after_review", func(t *testing.T) {
		for _, mode := range []string{"plan_drift", "spec_drift"} {
			t.Run(mode, func(t *testing.T) {
				env := newEnqueueTestEnv(t)
				plan := validNormalPlan()
				plan.Tickets = plan.Tickets[:1]
				plan.TicketsPath = ""
				env.writeRepoFile("docs/spec.md", []byte("# Spec v1\n"))
				env.writeRepoFile("docs/plan.json", marshalPlan(t, plan))
				sr, _ := env.recordSpecReview("demo", "docs/spec.md", "docs/plan.json", "", book.ProfileFeature, "pass", 0, "", "", 1)
				if mode == "plan_drift" {
					drifted := plan
					drifted.Outcome = "Changed after review"
					env.writeRepoFile("docs/plan.json", marshalPlan(t, drifted))
				} else {
					env.writeRepoFile("docs/spec.md", []byte("# Spec drifted after review\n"))
				}
				before, _ := env.book.Count()
				state, _ := env.book.View(0)
				req := EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr.ID}
				_, err := Validate(env.cfg(), state, req)
				assertFaultCode(t, err, "SPEC_REVIEW_STALE")
				_, err = Enqueue(env.cfg(), req)
				assertFaultCode(t, err, "SPEC_REVIEW_STALE")
				after, _ := env.book.Count()
				if after != before {
					t.Fatalf("drift mutated Book: before=%d after=%d", before, after)
				}
			})
		}
	})

	t.Run("urgent_validate_does_not_consume", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		env.setProjectPolicy(book.ProfileQuick, false)
		ftPlan := EnqueuePlan{
			PlanID:  "ft-validate",
			Project: "demo",
			Profile: book.ProfileQuick,
			Outcome: "Urgent hotfix",
			Tickets: []EnqueueTicket{{
				IDRef:        "fix1",
				Title:        "Guard nil",
				DoD:          "Regression test passes",
				AllowedPaths: []string{"v3/internal/engine/enqueue.go"},
				Priority:     1,
				Stack:        "go",
				Field:        "brownfield",
			}},
		}
		env.writeRepoFile("docs/ft.json", marshalPlan(t, ftPlan))
		d := env.recordUrgentDecision("demo", ftPlan.PlanID, "approved", env.now+3600_000)
		req := EnqueueRequest{PlanFile: "docs/ft.json", FastTrack: true, FastTrackReason: "Urgent hotfix", UrgentDecisionID: d.ID}
		before, _ := env.book.Count()
		state, _ := env.book.View(0)
		diag, err := Validate(env.cfg(), state, req)
		if err != nil || !diag.Valid || diag.Idempotent || !diag.FastTrack {
			t.Fatalf("Validate urgent: %+v, %v", diag, err)
		}
		stateAfterValidate, _ := env.book.View(0)
		_, _, consumedBy := stateAfterValidate.DecisionStatus(d.ID, env.now)
		if consumedBy != "" {
			t.Fatalf("Validate consumed urgent decision by %q", consumedBy)
		}
		afterValidate, _ := env.book.Count()
		if afterValidate != before {
			t.Fatalf("Validate urgent mutated Book: before=%d after=%d", before, afterValidate)
		}

		res, err := Enqueue(env.cfg(), req)
		if err != nil || !res.FastTrack || res.UrgentDecisionID != d.ID {
			t.Fatalf("Enqueue urgent: %+v, %v", res, err)
		}
		stateAfterEnqueue, _ := env.book.View(0)
		_, _, consumedBy = stateAfterEnqueue.DecisionStatus(d.ID, env.now)
		if consumedBy != ftPlan.PlanID {
			t.Fatalf("enqueue did not consume urgent decision: %q", consumedBy)
		}
		replayDiag, err := Validate(env.cfg(), stateAfterEnqueue, req)
		if err != nil || !replayDiag.Idempotent || replayDiag.Digest != res.Digest {
			t.Fatalf("idempotent urgent Validate: %+v, %v", replayDiag, err)
		}

		reusePlan := ftPlan
		reusePlan.PlanID = "ft-other"
		env.writeRepoFile("docs/ft-other.json", marshalPlan(t, reusePlan))
		reuseReq := req
		reuseReq.PlanFile = "docs/ft-other.json"
		stateNow, _ := env.book.View(0)
		_, err = Validate(env.cfg(), stateNow, reuseReq)
		assertFaultCode(t, err, "URGENT_DECISION_REUSED")
	})
}

func TestDraftOutputRoundTripsThroughReviewedEnqueue(t *testing.T) {
	env := newEnqueueTestEnv(t)
	input := []byte(`{"plan_id":"roundtrip-01","outcome":"Ship totals","spec_path":"docs/spec.md","tickets_path":"docs/tickets.md","tickets":[{"id_ref":"core","title":"Core totals","dod":"Core tests pass","allowed_paths":["report.go"],"stack":"go"},{"id_ref":"tests","deps":["core"],"title":"Totals tests","dod":"Report tests pass","allowed_paths":["report_test.go"],"stack":"go"}]}`)
	draftRes, err := Draft(DraftConfig{Project: "demo", DefaultProfile: book.ProfileFeature, Seats: env.seats}, DraftRequest{Input: input})
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	planBytes, err := json.Marshal(draftRes.Plan)
	if err != nil {
		t.Fatal(err)
	}
	env.writeRepoFile("docs/spec.md", []byte("# Roundtrip spec\n"))
	env.writeRepoFile("docs/tickets.md", []byte("# Roundtrip tickets\n"))
	env.writeRepoFile("docs/plan.json", planBytes)
	sr, _ := env.recordSpecReview("demo", "docs/spec.md", "docs/plan.json", "docs/tickets.md", draftRes.Plan.Profile, "pass", 0, "", "", 1)

	state, _ := env.book.View(0)
	diag, err := Validate(env.cfg(), state, EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr.ID})
	if err != nil || !diag.Valid || diag.Profile != book.ProfileFeature || !diag.Simplify || len(diag.Gates) != 2 {
		t.Fatalf("Validate roundtrip: %+v, %v", diag, err)
	}
	res, err := Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr.ID})
	if err != nil || len(res.Tasks) != 2 {
		t.Fatalf("Enqueue roundtrip: %+v, %v", res, err)
	}
	for _, task := range res.Tasks {
		if task.Role != "worker" || task.Simplify != true || task.RequireSpecReview != true || task.Stage3Required != true || task.ReviewMode != "dual" || task.Priority != 2 || task.SecurityAudit || task.FastTrack {
			t.Fatalf("roundtrip task gates mismatch: %+v", task)
		}
	}
	if res.Tasks[0].IDRef != "core" || res.Tasks[1].IDRef != "tests" || len(res.Tasks[1].Deps) != 1 || res.Tasks[1].Deps[0] != res.Tasks[0].TaskID {
		t.Fatalf("roundtrip dependency mapping mismatch: %+v", res.Tasks)
	}
	saved, err := os.ReadFile(filepath.Join(env.repo, "docs", "plan.json"))
	if err != nil || string(saved) != string(planBytes) {
		t.Fatalf("reviewed plan bytes were mutated")
	}
	stateAfter, _ := env.book.View(0)
	diagReplay, err := Validate(env.cfg(), stateAfter, EnqueueRequest{PlanFile: "docs/plan.json", SpecReviewID: sr.ID})
	if err != nil || !diagReplay.Idempotent || diagReplay.Digest != res.Digest {
		t.Fatalf("Validate replay after roundtrip: %+v, %v", diagReplay, err)
	}
}

func (e *enqueueTestEnv) setProjectPolicy(profile string, push bool) {
	e.t.Helper()
	if err := e.book.Change(e.now, "policy", func(x *book.Tx) error {
		x.Put(book.Project{ID: "demo", Name: "Demo", Space: "sp1", Slots: 2, Rank: 1, DefaultProfile: profile, Push: push})
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	e.defaultProfile = profile
}

func fastTrackPlan(planID, profile string) EnqueuePlan {
	return EnqueuePlan{
		PlanID:  planID,
		Project: "demo",
		Profile: profile,
		Outcome: "Small clean fix",
		Tickets: []EnqueueTicket{{
			IDRef:        "t1",
			Title:        "Small fix",
			DoD:          "Regression test passes",
			AllowedPaths: []string{"a.go"},
			Priority:     2,
			Stack:        "go",
			Field:        "brownfield",
			ReviewMode:   "code_only",
		}},
	}
}

func TestEnqueueBookPolicyCrossCheckValidateAndEnqueue(t *testing.T) {
	t.Run("book_default_profile_downgrade", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		env.setProjectPolicy(book.ProfileFeature, false)
		plan := fastTrackPlan("policy-downgrade", book.ProfileQuick)
		env.writeRepoFile("docs/policy-downgrade.json", marshalPlan(t, plan))
		req := EnqueueRequest{PlanFile: "docs/policy-downgrade.json", FastTrack: true, FastTrackReason: "small fix"}
		before, _ := env.book.Count()

		_, err := Enqueue(env.cfg(), req)
		assertFaultCode(t, err, "PROFILE_DOWNGRADE")
		if !strings.Contains(err.Error(), " · ") {
			t.Fatalf("expected corrective hint, got %v", err)
		}
		state, _ := env.book.View(0)
		_, err = Validate(env.cfg(), state, req)
		assertFaultCode(t, err, "PROFILE_DOWNGRADE")
		after, _ := env.book.Count()
		if after != before {
			t.Fatalf("policy downgrade mutated Book: before=%d after=%d", before, after)
		}
	})

	t.Run("book_yaml_default_profile_mismatch", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		env.setProjectPolicy(book.ProfileQuick, false)
		plan := fastTrackPlan("policy-profile-mismatch", book.ProfileFeature)
		env.writeRepoFile("docs/policy-profile-mismatch.json", marshalPlan(t, plan))
		cfg := env.cfg()
		cfg.DefaultProfile = book.ProfileFeature
		req := EnqueueRequest{PlanFile: "docs/policy-profile-mismatch.json", FastTrack: true, FastTrackReason: "small fix"}
		before, _ := env.book.Count()

		_, err := Enqueue(cfg, req)
		assertFaultCode(t, err, "PROJECT_POLICY_MISMATCH")
		state, _ := env.book.View(0)
		_, err = Validate(cfg, state, req)
		assertFaultCode(t, err, "PROJECT_POLICY_MISMATCH")
		after, _ := env.book.Count()
		if after != before {
			t.Fatalf("policy mismatch mutated Book: before=%d after=%d", before, after)
		}
	})

	t.Run("book_push_mismatch_both_directions", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		env.setProjectPolicy(book.ProfileQuick, true)
		plan := fastTrackPlan("policy-push-stale-false", book.ProfileQuick)
		env.writeRepoFile("docs/policy-push-a.json", marshalPlan(t, plan))
		req := EnqueueRequest{PlanFile: "docs/policy-push-a.json", FastTrack: true, FastTrackReason: "small fix"}
		before, _ := env.book.Count()

		_, err := Enqueue(env.cfg(), req)
		assertFaultCode(t, err, "PROJECT_POLICY_MISMATCH")
		state, _ := env.book.View(0)
		_, err = Validate(env.cfg(), state, req)
		assertFaultCode(t, err, "PROJECT_POLICY_MISMATCH")
		after, _ := env.book.Count()
		if after != before {
			t.Fatalf("push mismatch mutated Book: before=%d after=%d", before, after)
		}

		env2 := newEnqueueTestEnv(t)
		env2.setProjectPolicy(book.ProfileQuick, false)
		plan2 := fastTrackPlan("policy-push-stale-true", book.ProfileQuick)
		env2.writeRepoFile("docs/policy-push-b.json", marshalPlan(t, plan2))
		cfg2 := env2.cfg()
		cfg2.Publish = true
		req2 := EnqueueRequest{PlanFile: "docs/policy-push-b.json", FastTrack: true, FastTrackReason: "small fix"}
		_, err = Enqueue(cfg2, req2)
		assertFaultCode(t, err, "PROJECT_POLICY_MISMATCH")
		state2, _ := env2.book.View(0)
		_, err = Validate(cfg2, state2, req2)
		assertFaultCode(t, err, "PROJECT_POLICY_MISMATCH")
	})

	t.Run("resolved_omitted_defaults_both_directions", func(t *testing.T) {
		cases := []struct {
			name        string
			bookProfile string
			yamlProfile string
			planProfile string
		}{
			{"book_quick_yaml_omitted", book.ProfileQuick, "", book.ProfileQuick},
			{"book_omitted_yaml_quick", "", book.ProfileQuick, book.ProfileFeature},
			{"book_omitted_yaml_hardened", "", book.ProfileHardened, book.ProfileHardened},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				env := newEnqueueTestEnv(t)
				env.setProjectPolicy(tc.bookProfile, false)
				planRel := "docs/policy-resolved-" + tc.name + ".json"
				plan := fastTrackPlan("policy-resolved-"+tc.name, tc.planProfile)
				cfg := env.cfg()
				cfg.DefaultProfile = tc.yamlProfile
				var req EnqueueRequest
				if tc.planProfile == book.ProfileHardened {
					env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))
					plan.SpecPath = "docs/spec.md"
					env.writeRepoFile(planRel, marshalPlan(t, plan))
					sr, _ := env.recordSpecReview("demo", "docs/spec.md", planRel, "", book.ProfileHardened, "pass", 0, "", "", 1)
					req = EnqueueRequest{PlanFile: planRel, SpecReviewID: sr.ID}
				} else {
					env.writeRepoFile(planRel, marshalPlan(t, plan))
					req = EnqueueRequest{PlanFile: planRel, FastTrack: true, FastTrackReason: "small fix"}
				}
				before, _ := env.book.Count()

				_, err := Enqueue(cfg, req)
				assertFaultCode(t, err, "PROJECT_POLICY_MISMATCH")
				state, _ := env.book.View(0)
				_, err = Validate(cfg, state, req)
				assertFaultCode(t, err, "PROJECT_POLICY_MISMATCH")
				after, _ := env.book.Count()
				if after != before {
					t.Fatalf("resolved policy mismatch mutated Book: before=%d after=%d", before, after)
				}
			})
		}
	})

	t.Run("book_push_multi_ticket_guard", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		env.setProjectPolicy(book.ProfileQuick, true)
		plan := validNormalPlan()
		plan.PlanID = "policy-push-multi"
		env.writeRepoFile("docs/policy-push-multi.json", marshalPlan(t, plan))
		cfg := env.cfg()
		cfg.Publish = true
		req := EnqueueRequest{PlanFile: "docs/policy-push-multi.json", SpecReviewID: "SR1"}
		before, _ := env.book.Count()

		_, err := Enqueue(cfg, req)
		assertFaultCode(t, err, "PUBLISH_SINGLE_REQUIRED")
		state, _ := env.book.View(0)
		_, err = Validate(cfg, state, req)
		assertFaultCode(t, err, "PUBLISH_SINGLE_REQUIRED")
		after, _ := env.book.Count()
		if after != before {
			t.Fatalf("publish guard mutated Book: before=%d after=%d", before, after)
		}
	})
}

func TestEnqueueProjectScopeIntersectionDraftValidateEnqueue(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.setProjectPolicy(book.ProfileQuick, false)
	scope := []string{"v3/internal/engine/"}
	bad := fastTrackPlan("scope-out", book.ProfileQuick)
	bad.Tickets[0].AllowedPaths = []string{"docs/outside.md"}
	env.writeRepoFile("docs/scope-out.json", marshalPlan(t, bad))
	badInput := []byte(`{"plan_id":"scope-draft-out","outcome":"Fix","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Fix","dod":"D","allowed_paths":["docs/outside.md"],"stack":"go"}]}`)

	_, err := Draft(DraftConfig{Project: "demo", Seats: env.seats, ProjectScope: scope}, DraftRequest{Input: badInput})
	assertFaultCode(t, err, "PLAN_SCOPE_EMPTY")
	if !strings.Contains(err.Error(), "tickets[0].allowed_paths") || !strings.Contains(err.Error(), "v3/internal/engine/") {
		t.Fatalf("scope error must be indexed and mention enrolled scope: %v", err)
	}

	cfg := env.cfg()
	cfg.ProjectScope = scope
	req := EnqueueRequest{PlanFile: "docs/scope-out.json", FastTrack: true, FastTrackReason: "small fix"}
	before, _ := env.book.Count()
	_, err = Enqueue(cfg, req)
	assertFaultCode(t, err, "PLAN_SCOPE_EMPTY")
	state, _ := env.book.View(0)
	_, err = Validate(cfg, state, req)
	assertFaultCode(t, err, "PLAN_SCOPE_EMPTY")
	after, _ := env.book.Count()
	if after != before {
		t.Fatalf("scope rejection mutated Book: before=%d after=%d", before, after)
	}

	goodInput := []byte(`{"plan_id":"scope-draft-in","outcome":"Fix","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Fix","dod":"D","allowed_paths":["v3/internal/engine/enqueue.go"],"stack":"go"}]}`)
	if _, err := Draft(DraftConfig{Project: "demo", Seats: env.seats, ProjectScope: scope}, DraftRequest{Input: goodInput}); err != nil {
		t.Fatalf("in-scope draft rejected: %v", err)
	}
	good := fastTrackPlan("scope-in", book.ProfileQuick)
	good.Tickets[0].AllowedPaths = []string{"v3/internal/engine/enqueue.go"}
	env.writeRepoFile("docs/scope-in.json", marshalPlan(t, good))
	if _, err := Enqueue(cfg, EnqueueRequest{PlanFile: "docs/scope-in.json", FastTrack: true, FastTrackReason: "small fix"}); err != nil {
		t.Fatalf("in-scope enqueue rejected: %v", err)
	}
}

func TestEnqueueRequestProfileMismatchValidateAndEnqueue(t *testing.T) {
	t.Run("explicit_quick_request", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		if err := env.book.Change(0, "intake", func(x *book.Tx) error {
			x.Put(book.Request{ID: "R1", Project: "demo", Title: "T", Outcome: "O", Raw: "O", Profile: book.ProfileQuick, Priority: 2, Status: "waiting_spec_review", Created: x.At})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		plan := fastTrackPlan("request-profile-mismatch", book.ProfileFeature)
		env.writeRepoFile("docs/request-profile-mismatch.json", marshalPlan(t, plan))
		req := EnqueueRequest{PlanFile: "docs/request-profile-mismatch.json", FastTrack: true, FastTrackReason: "small fix", RequestID: "R1"}
		before, _ := env.book.Count()

		_, err := Enqueue(env.cfg(), req)
		assertFaultCode(t, err, "REQUEST_PROFILE_MISMATCH")
		if !strings.Contains(err.Error(), " · ") {
			t.Fatalf("expected corrective fix hint, got %v", err)
		}
		state, _ := env.book.View(0)
		_, err = Validate(env.cfg(), state, req)
		assertFaultCode(t, err, "REQUEST_PROFILE_MISMATCH")
		after, _ := env.book.Count()
		if after != before {
			t.Fatalf("request profile mismatch mutated Book: before=%d after=%d", before, after)
		}
		stateAfter, _ := env.book.View(0)
		if stateAfter.Requests["R1"].Status != "waiting_spec_review" || stateAfter.Requests["R1"].Profile != book.ProfileQuick {
			t.Fatalf("request mutated on profile mismatch: %+v", stateAfter.Requests["R1"])
		}
	})

	t.Run("legacy_empty_request_profile", func(t *testing.T) {
		env := newEnqueueTestEnv(t)
		env.setProjectPolicy(book.ProfileQuick, false)
		if err := env.book.Change(0, "intake", func(x *book.Tx) error {
			x.Put(book.Request{ID: "R1", Project: "demo", Title: "T", Outcome: "O", Raw: "O", Profile: "", Priority: 2, Status: "waiting_spec_review", Created: x.At})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		plan := fastTrackPlan("legacy-request-profile-mismatch", book.ProfileQuick)
		env.writeRepoFile("docs/legacy-request-profile-mismatch.json", marshalPlan(t, plan))
		req := EnqueueRequest{PlanFile: "docs/legacy-request-profile-mismatch.json", FastTrack: true, FastTrackReason: "small fix", RequestID: "R1"}
		before, _ := env.book.Count()

		_, err := Enqueue(env.cfg(), req)
		assertFaultCode(t, err, "REQUEST_PROFILE_MISMATCH")
		state, _ := env.book.View(0)
		_, err = Validate(env.cfg(), state, req)
		assertFaultCode(t, err, "REQUEST_PROFILE_MISMATCH")
		after, _ := env.book.Count()
		if after != before {
			t.Fatalf("legacy request profile mismatch mutated Book: before=%d after=%d", before, after)
		}
		stateAfter, _ := env.book.View(0)
		if stateAfter.Requests["R1"].Status != "waiting_spec_review" || stateAfter.Requests["R1"].Profile != "" {
			t.Fatalf("legacy request mutated on profile mismatch: %+v", stateAfter.Requests["R1"])
		}
	})
}

func TestEnqueueActionableHintsCycleIndicesTicketsPathAndDraftConsistency(t *testing.T) {
	env := newEnqueueTestEnv(t)
	env.writeRepoFile("docs/spec.md", []byte("# Spec\n"))
	env.writeRepoFile("docs/tickets.md", []byte("# Tickets\n"))

	plan := validNormalPlan()
	plan.PlanID = "hint-tickets-path"
	plan.Tickets = plan.Tickets[:1]
	plan.TicketsPath = "docs/tickets.md"
	env.writeRepoFile("docs/hint-tickets-path.json", marshalPlan(t, plan))
	_, err := Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/hint-tickets-path.json"})
	assertFaultCode(t, err, "SPEC_REVIEW_REQUIRED")
	if !strings.Contains(err.Error(), "--tickets TICKETS") {
		t.Fatalf("spec-review fix hint must include literal --tickets placeholder when plan has tickets_path: %v", err)
	}
	if strings.Contains(err.Error(), "docs/tickets.md") {
		t.Fatalf("spec-review fix hint must not echo raw plan tickets_path: %v", err)
	}
	plan.TicketsPath = "docs/private notes.md"
	plan.PlanID = "hint-tickets-raw-path"
	env.writeRepoFile("docs/hint-tickets-raw-path.json", marshalPlan(t, plan))
	_, err = Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/hint-tickets-raw-path.json"})
	assertFaultCode(t, err, "SPEC_REVIEW_REQUIRED")
	if !strings.Contains(err.Error(), "--tickets TICKETS") || strings.Contains(err.Error(), "docs/private notes.md") {
		t.Fatalf("spec-review fix hint must use placeholder and never echo raw tickets_path: %v", err)
	}

	cycle := EnqueuePlan{
		PlanID:   "hint-cycle",
		Project:  "demo",
		Profile:  book.ProfileFeature,
		Outcome:  "Cycle detection",
		SpecPath: "docs/spec.md",
		Tickets: []EnqueueTicket{
			{IDRef: "t1", Title: "One", DoD: "D", AllowedPaths: []string{"a.go"}, Deps: []string{"t3"}, Priority: 2, Stack: "go", Field: "brownfield"},
			{IDRef: "t2", Title: "Two", DoD: "D", AllowedPaths: []string{"b.go"}, Deps: []string{"t1"}, Priority: 2, Stack: "go", Field: "brownfield"},
			{IDRef: "t3", Title: "Three", DoD: "D", AllowedPaths: []string{"c.go"}, Deps: []string{"t2"}, Priority: 2, Stack: "go", Field: "brownfield"},
		},
	}
	env.writeRepoFile("docs/hint-cycle.json", marshalPlan(t, cycle))
	_, err = Enqueue(env.cfg(), EnqueueRequest{PlanFile: "docs/hint-cycle.json", SpecReviewID: "SR1"})
	assertFaultCode(t, err, "PLAN_CYCLE")
	for _, field := range []string{"tickets[0]", "tickets[1]", "tickets[2]"} {
		if !strings.Contains(err.Error(), field) {
			t.Fatalf("cycle error missing field index %s: %v", field, err)
		}
	}

	seats := []runtime.Seat{
		{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
	}
	reviewModeEmpty := []byte(`{"plan_id":"hint-review-mode","outcome":"Fix","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Fix","dod":"D","allowed_paths":["a.go"],"stack":"go","review_mode":""}]}`)
	res, err := Draft(DraftConfig{Project: "demo", Seats: seats}, DraftRequest{Input: reviewModeEmpty})
	if err != nil {
		t.Fatalf("Draft explicit empty review_mode: %v", err)
	}
	if res.Plan.Tickets[0].ReviewMode != "dual" || len(res.Diagnostics.Gates) != 1 || !res.Diagnostics.Gates[0].RequireSpecReview {
		t.Fatalf("explicit empty review_mode must inherit dual: %+v, %+v", res.Plan.Tickets[0], res.Diagnostics.Gates)
	}
	minimal := []byte(`{"plan_id":"hint-no-seats","outcome":"Fix","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Fix","dod":"D","allowed_paths":["a.go"],"stack":"go"}]}`)
	_, err = Draft(DraftConfig{Project: "demo"}, DraftRequest{Input: minimal})
	assertFaultCode(t, err, "PROJECT_SEATS")
}
