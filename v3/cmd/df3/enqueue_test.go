package main

import (
	"df3/internal/book"
	"df3/internal/engine"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/specreview"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnqueueHelpPlanSchema(t *testing.T) {
	var out strings.Builder
	if err := runEnqueue(t.Context(), []string{"--help"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "--simplify") {
		t.Fatal("missing --simplify flag")
	}
	for _, field := range []string{"plan_id", "project", "profile", "outcome", "spec_path", "tickets", "simplify",
		"id_ref", "title", "dod", "allowed_paths", "deps", "priority", "stack", "field", "review_mode", "security_audit"} {
		if !strings.Contains(out.String(), `"`+field+`"`) {
			t.Errorf("plan.json help missing %q", field)
		}
	}
}

func TestEnqueueSimplifyCLI(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}} {
		if _, err := runtime.Git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(dir, "private", "book.db")
	b, err := book.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	err = b.Change(0, "enroll", func(x *book.Tx) error {
		x.Put(book.Project{ID: "demo", Slots: 1, DefaultProfile: book.ProfileQuick})
		return nil
	})
	b.Close()
	if err != nil {
		t.Fatal(err)
	}
	fleet := filepath.Join(dir, "fleet.yaml")
	policy := fmt.Sprintf("projects:\n  - project: demo\n    repo: %q\n    default_profile: quick\n    seats: [{provider: agy, family: google, model: gemini-helium}]\n", dir)
	if err := os.WriteFile(fleet, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	plan := `{"plan_id":"tiny","project":"demo","profile":"quick","outcome":"fix typo","tickets":[{"id_ref":"typo","title":"fix typo","dod":"correct spelling","allowed_paths":["README.md"],"priority":2,"stack":"go","field":"brownfield"}]}`
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), []byte(plan), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--write", "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--fast-track", "--fast-track-reason", "typo", "--json"}
	var out strings.Builder
	if err := runEnqueue(t.Context(), append(args, "--simplify"), &out); err != nil {
		t.Fatal(err)
	}
	var res engine.EnqueueResult
	if err := json.Unmarshal([]byte(out.String()), &res); err != nil || len(res.Tasks) != 1 || !res.Tasks[0].Simplify {
		t.Fatalf("expected opt-in in task summary: %s, %v", out.String(), err)
	}
	if err := runEnqueue(t.Context(), args, &out); err == nil || !strings.HasPrefix(err.Error(), "ENQUEUE_CONFLICT") {
		t.Fatalf("missing CLI flag conflict: %v", err)
	}
}

func writeEnqueueCLIEnrollment(t *testing.T, dir, defaultProfile string, publish bool) (string, string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@localhost"},
		{"commit", "--allow-empty", "-m", "base"},
	} {
		if _, err := runtime.Git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(dir, "private", "book.db")
	b, err := book.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	err = b.Change(0, "enroll", func(x *book.Tx) error {
		x.Put(book.Project{ID: "demo", Slots: 1, DefaultProfile: defaultProfile, Push: publish})
		return nil
	})
	b.Close()
	if err != nil {
		t.Fatal(err)
	}
	fleet := filepath.Join(dir, "fleet.yaml")
	policy := fmt.Sprintf("projects:\n  - project: demo\n    repo: %q\n    default_profile: %s\n    publish: %t\n    seats: [{provider: agy, family: google, model: gemini-4-neon}]\n", dir, defaultProfile, publish)
	if err := os.WriteFile(fleet, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	return db, fleet
}

func bookEventCount(t *testing.T, db string) int {
	t.Helper()
	b, err := book.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	n, err := b.Count()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEnqueueDraftCLIStrictResolutionAndNoBook(t *testing.T) {
	dir := t.TempDir()
	fleet := filepath.Join(dir, "fleet.yaml")
	policy := fmt.Sprintf("projects:\n  - project: demo\n    repo: %q\n    default_profile: feature\n    publish: false\n    seats: [{provider: agy, family: google, model: gemini-4-neon}]\n", dir)
	if err := os.WriteFile(fleet, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	bookPath := filepath.Join(dir, "private", "book.db")
	minimal := `{"plan_id":"cli-draft-01","outcome":"Fix report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Fix report","dod":"Report tests pass","allowed_paths":["report.go"],"stack":"go"}]}`

	var out strings.Builder
	if err := runEnqueueWithInput(t.Context(), []string{"--draft", "--fleet", fleet, "--project", "demo", "--input", "-", "--json"}, &out, strings.NewReader(minimal)); err != nil {
		t.Fatalf("draft CLI: %v", err)
	}
	var plan engine.EnqueuePlan
	if err := json.Unmarshal([]byte(out.String()), &plan); err != nil {
		t.Fatalf("draft output must be one strict plan JSON: %v (%s)", err, out.String())
	}
	if plan.PlanID != "cli-draft-01" || plan.Project != "demo" || plan.Profile != book.ProfileFeature || plan.Simplify == nil || !*plan.Simplify {
		t.Fatalf("unexpected drafted plan: %+v", plan)
	}
	if len(plan.Tickets) != 1 || plan.Tickets[0].Deps == nil || len(plan.Tickets[0].Deps) != 0 || plan.Tickets[0].Priority != 2 || plan.Tickets[0].Field != "brownfield" || plan.Tickets[0].ReviewMode != "dual" {
		t.Fatalf("unexpected drafted ticket defaults: %+v", plan.Tickets)
	}
	if _, err := os.Stat(bookPath); !os.IsNotExist(err) {
		t.Fatalf("draft must not create or open Book: stat err=%v", err)
	}

	privateEmail := "secret" + "@" + "example.com"
	bad := []struct {
		name  string
		args  []string
		input string
		code  string
	}{
		{"draft_write_conflict", []string{"--draft", "--write", "--fleet", fleet, "--project", "demo", "--input", "-", "--json"}, minimal, "ENQUEUE_FLAGS"},
		{"draft_book_conflict", []string{"--draft", "--book", bookPath, "--fleet", fleet, "--project", "demo", "--input", "-", "--json"}, minimal, "ENQUEUE_FLAGS"},
		{"draft_fast_track_conflict", []string{"--draft", "--fast-track", "--fleet", fleet, "--project", "demo", "--input", "-", "--json"}, minimal, "ENQUEUE_FLAGS"},
		{"draft_input_path", []string{"--draft", "--fleet", fleet, "--project", "demo", "--input", "plan.json", "--json"}, minimal, "ENQUEUE_FLAGS"},
		{"draft_missing_input", []string{"--draft", "--fleet", fleet, "--project", "demo", "--json"}, minimal, "ENQUEUE_FLAGS"},
		{"draft_profile_conflict", []string{"--draft", "--fleet", fleet, "--project", "demo", "--profile", "quick", "--input", "-", "--json"}, `{"plan_id":"cli-draft-01","profile":"feature","outcome":"Fix report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Fix report","dod":"D","allowed_paths":["report.go"],"stack":"go"}]}`, "PROFILE_CONFLICT"},
		{"draft_profile_downgrade", []string{"--draft", "--fleet", fleet, "--project", "demo", "--profile", "quick", "--input", "-", "--json"}, minimal, "PROFILE_DOWNGRADE"},
		{"draft_oversize", []string{"--draft", "--fleet", fleet, "--project", "demo", "--input", "-", "--json"}, strings.Repeat(" ", maxEnqueueInputBytes+1), "PLAN_JSON"},
		{"draft_pii_no_echo", []string{"--draft", "--fleet", fleet, "--project", "demo", "--input", "-", "--json"}, fmt.Sprintf(`{"plan_id":"cli-draft-01","outcome":"Fix report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"contact %s","dod":"D","allowed_paths":["report.go"],"stack":"go"}]}`, privateEmail), "HYGIENE_PLAN_DRAFT"},
		{"draft_invalid_model_no_echo", []string{"--draft", "--fleet", fleet, "--project", "demo", "--input", "-", "--json"}, `{"plan_id":"cli-draft-01","outcome":"Fix report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Use gpt-9.9-unknown here","dod":"D","allowed_paths":["report.go"],"stack":"go"}]}`, "PLAN_TITLE"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			var got strings.Builder
			err := runEnqueueWithInput(t.Context(), tc.args, &got, strings.NewReader(tc.input))
			assertCLIFaultCode(t, err, tc.code)
			if strings.Contains(err.Error(), privateEmail) || strings.Contains(err.Error(), "gpt-9.9-unknown") {
				t.Fatalf("error leaked raw input: %v", err)
			}
			if tc.name == "draft_write_conflict" && got.Len() != 0 {
				t.Fatalf("failed draft wrote output: %s", got.String())
			}
		})
	}
	if _, err := os.Stat(bookPath); !os.IsNotExist(err) {
		t.Fatalf("draft errors must not create Book: stat err=%v", err)
	}
}

func TestEnqueueValidateCLIReadOnlyFastTrackReplay(t *testing.T) {
	dir := t.TempDir()
	db, fleet := writeEnqueueCLIEnrollment(t, dir, book.ProfileFeature, false)
	plan := `{"plan_id":"cli-validate-01","project":"demo","profile":"feature","outcome":"Fix typo","tickets":[{"id_ref":"typo","title":"Fix typo","dod":"Tests pass","allowed_paths":["README.md"],"deps":[],"priority":2,"stack":"go","field":"brownfield","review_mode":"code_only"}]}`
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), []byte(plan), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--validate", "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--fast-track", "--fast-track-reason", "small typo", "--json"}
	before := bookEventCount(t, db)
	var out strings.Builder
	if err := runEnqueueWithInput(t.Context(), args, &out, strings.NewReader("")); err != nil {
		t.Fatalf("validate CLI: %v", err)
	}
	var diag engine.EnqueueDiagnostics
	if err := json.Unmarshal([]byte(out.String()), &diag); err != nil {
		t.Fatalf("validate JSON: %v (%s)", err, out.String())
	}
	if !diag.Valid || diag.Idempotent || diag.Project != "demo" || diag.PlanID != "cli-validate-01" || diag.Profile != book.ProfileFeature || diag.Simplify || !diag.FastTrack || !diag.Stage3Required || len(diag.Gates) != 1 {
		t.Fatalf("unexpected validate diagnostics: %+v", diag)
	}
	if diag.Gates[0].Role != "worker" || diag.Gates[0].FastTrack != true || diag.Gates[0].RequireSpecReview || diag.Gates[0].Simplify {
		t.Fatalf("unexpected fast-track gate: %+v", diag.Gates[0])
	}
	if after := bookEventCount(t, db); after != before {
		t.Fatalf("validate mutated Book: before=%d after=%d", before, after)
	}

	bad := []struct {
		name string
		args []string
		code string
	}{
		{"validate_write_conflict", append(append([]string{}, args...), "--write"), "ENQUEUE_FLAGS"},
		{"draft_validate_conflict", []string{"--draft", "--validate", "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--json"}, "ENQUEUE_FLAGS"},
		{"validate_profile_flag", append(append([]string{}, args...), "--profile", "feature"), "ENQUEUE_FLAGS"},
		{"validate_missing_review", []string{"--validate", "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--json"}, "SPEC_REVIEW_REQUIRED"},
		{"validate_fasttrack_missing_reason", []string{"--validate", "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--fast-track", "--json"}, "FAST_TRACK_REASON"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			var got strings.Builder
			err := runEnqueueWithInput(t.Context(), tc.args, &got, strings.NewReader(""))
			assertCLIFaultCode(t, err, tc.code)
		})
	}

	var enqOut strings.Builder
	enqArgs := []string{"--write", "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--fast-track", "--fast-track-reason", "small typo", "--json"}
	if err := runEnqueueWithInput(t.Context(), enqArgs, &enqOut, strings.NewReader("")); err != nil {
		t.Fatalf("enqueue CLI: %v", err)
	}
	var res engine.EnqueueResult
	if err := json.Unmarshal([]byte(enqOut.String()), &res); err != nil || res.Idempotent || len(res.Tasks) != 1 || res.Digest != diag.Digest {
		t.Fatalf("unexpected enqueue result: %+v, %v", res, err)
	}
	afterEnqueue := bookEventCount(t, db)
	if afterEnqueue <= before {
		t.Fatalf("enqueue did not append facts")
	}

	var replayOut strings.Builder
	if err := runEnqueueWithInput(t.Context(), args, &replayOut, strings.NewReader("")); err != nil {
		t.Fatalf("validate replay: %v", err)
	}
	var replayDiag engine.EnqueueDiagnostics
	if err := json.Unmarshal([]byte(replayOut.String()), &replayDiag); err != nil || !replayDiag.Idempotent || replayDiag.Digest != res.Digest {
		t.Fatalf("unexpected replay diagnostics: %+v, %v", replayDiag, err)
	}
	if after := bookEventCount(t, db); after != afterEnqueue {
		t.Fatalf("validate replay mutated Book: before=%d after=%d", afterEnqueue, after)
	}

	conflictArgs := []string{"--validate", "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--fast-track", "--fast-track-reason", "different reason", "--json"}
	var conflictOut strings.Builder
	err := runEnqueueWithInput(t.Context(), conflictArgs, &conflictOut, strings.NewReader(""))
	assertCLIFaultCode(t, err, "ENQUEUE_CONFLICT")
	if after := bookEventCount(t, db); after != afterEnqueue {
		t.Fatalf("validate conflict mutated Book: before=%d after=%d", afterEnqueue, after)
	}
}

func TestEnqueueValidateCLINormalSpecReviewAndDigestDrift(t *testing.T) {
	dir := t.TempDir()
	db, fleet := writeEnqueueCLIEnrollment(t, dir, book.ProfileFeature, false)
	home, err := os.MkdirTemp(".", ".enqueue-test-home-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	home, err = filepath.Abs(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0755); err != nil {
		t.Fatal(err)
	}
	spec := []byte("# Reviewed Spec\n")
	plan := engine.EnqueuePlan{
		PlanID:   "cli-reviewed-01",
		Project:  "demo",
		Profile:  book.ProfileFeature,
		Outcome:  "Ship reviewed feature",
		SpecPath: "docs/spec.md",
		Tickets: []engine.EnqueueTicket{{
			IDRef:        "impl",
			Title:        "Implement feature",
			DoD:          "Tests pass",
			AllowedPaths: []string{"report.go"},
			Priority:     2,
			Stack:        "go",
			Field:        "brownfield",
			ReviewMode:   "dual",
		}},
	}
	planBytes, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "spec.md"), spec, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "plan.json"), planBytes, 0644); err != nil {
		t.Fatal(err)
	}
	pkt, err := specreview.ReadPacket(dir, "demo", "docs/spec.md", "docs/plan.json", "")
	if err != nil {
		t.Fatalf("ReadPacket: %v", err)
	}
	storeDir := filepath.Join(home, ".local", "state", "df-live", "spec-reviews")
	if err := os.MkdirAll(storeDir, 0700); err != nil {
		t.Fatal(err)
	}
	caseID := book.SpecReviewCaseID("demo", pkt.SpecPath)
	reportPayload := []byte(fmt.Sprintf(`{"case_id":%q,"round":1,"status":"pass"}`, caseID))
	stored, err := specreview.WriteArtifacts(storeDir, false, pkt, caseID, 1, reportPayload)
	if err != nil {
		t.Fatalf("WriteArtifacts: %v", err)
	}
	b, err := book.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	var sr book.SpecReview
	err = b.Change(0, "spec_review", func(x *book.Tx) error {
		var rErr error
		sr, rErr = x.RecordSpecReview(book.SpecReview{
			CaseID:         caseID,
			Project:        "demo",
			Round:          1,
			SpecPath:       pkt.SpecPath,
			PlanPath:       pkt.PlanPath,
			Profile:        book.ProfileFeature,
			SpecSHA256:     pkt.SpecSHA256,
			PlanSHA256:     pkt.PlanSHA256,
			ManifestSHA256: pkt.ManifestSHA256,
			ReportRelPath:  stored.ReportRelPath,
			ReportSHA256:   stored.ReportSHA256,
			Status:         "pass",
			OpenFindings:   0,
			Summary:        "blind review",
		})
		return rErr
	})
	b.Close()
	if err != nil {
		t.Fatalf("RecordSpecReview: %v", err)
	}

	validateArgs := []string{"--validate", "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "docs/plan.json", "--spec-review-id", sr.ID, "--json"}
	before := bookEventCount(t, db)
	var out strings.Builder
	if err := runEnqueueWithInput(t.Context(), validateArgs, &out, strings.NewReader("")); err != nil {
		t.Fatalf("validate reviewed plan: %v", err)
	}
	var diag engine.EnqueueDiagnostics
	if err := json.Unmarshal([]byte(out.String()), &diag); err != nil || !diag.Valid || diag.Idempotent || diag.SpecReviewID != sr.ID || diag.Profile != book.ProfileFeature || !diag.Simplify || len(diag.Gates) != 1 || !diag.Gates[0].RequireSpecReview {
		t.Fatalf("unexpected reviewed validate diagnostics: %+v, %v", diag, err)
	}
	if after := bookEventCount(t, db); after != before {
		t.Fatalf("validate reviewed plan mutated Book: before=%d after=%d", before, after)
	}

	enqArgs := []string{"--write", "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "docs/plan.json", "--spec-review-id", sr.ID, "--json"}
	var enqOut strings.Builder
	if err := runEnqueueWithInput(t.Context(), enqArgs, &enqOut, strings.NewReader("")); err != nil {
		t.Fatalf("enqueue reviewed plan: %v", err)
	}
	var res engine.EnqueueResult
	if err := json.Unmarshal([]byte(enqOut.String()), &res); err != nil || res.Idempotent || len(res.Tasks) != 1 || !res.Tasks[0].RequireSpecReview || !res.Tasks[0].Simplify || !res.Tasks[0].Stage3Required || res.Digest != diag.Digest {
		t.Fatalf("unexpected reviewed enqueue result: %+v, %v", res, err)
	}
	afterEnqueue := bookEventCount(t, db)
	if afterEnqueue <= before {
		t.Fatalf("reviewed enqueue did not append facts")
	}

	var replayOut strings.Builder
	if err := runEnqueueWithInput(t.Context(), validateArgs, &replayOut, strings.NewReader("")); err != nil {
		t.Fatalf("validate reviewed replay: %v", err)
	}
	var replayDiag engine.EnqueueDiagnostics
	if err := json.Unmarshal([]byte(replayOut.String()), &replayDiag); err != nil || !replayDiag.Idempotent || replayDiag.Digest != res.Digest {
		t.Fatalf("unexpected reviewed replay diagnostics: %+v, %v", replayDiag, err)
	}

	drifted := plan
	drifted.Outcome = "Changed after reviewed bytes"
	driftedBytes, err := json.Marshal(drifted)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "plan.json"), driftedBytes, 0644); err != nil {
		t.Fatal(err)
	}
	var driftOut strings.Builder
	err = runEnqueueWithInput(t.Context(), validateArgs, &driftOut, strings.NewReader(""))
	assertCLIFaultCode(t, err, "ENQUEUE_CONFLICT")
	if after := bookEventCount(t, db); after != afterEnqueue {
		t.Fatalf("drift validate mutated Book: before=%d after=%d", afterEnqueue, after)
	}
}

func assertCLIFaultCode(t *testing.T, err error, want string) {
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

func writeEnqueueCLIEnrollmentPolicy(t *testing.T, dir, bookProfile string, bookPush bool, yamlProfile string, yamlPublish bool) (string, string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@localhost"},
		{"commit", "--allow-empty", "-m", "base"},
	} {
		if _, err := runtime.Git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(dir, "private", "book.db")
	b, err := book.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	err = b.Change(0, "enroll", func(x *book.Tx) error {
		x.Put(book.Project{ID: "demo", Slots: 1, DefaultProfile: bookProfile, Push: bookPush})
		return nil
	})
	b.Close()
	if err != nil {
		t.Fatal(err)
	}
	fleet := filepath.Join(dir, "fleet.yaml")
	profileLine := ""
	if yamlProfile != "" {
		profileLine = fmt.Sprintf("    default_profile: %s\n", yamlProfile)
	}
	policy := fmt.Sprintf("projects:\n  - project: demo\n    repo: %q\n%s    publish: %t\n    seats: [{provider: agy, family: google, model: gemini-4-neon}]\n", dir, profileLine, yamlPublish)
	if err := os.WriteFile(fleet, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	return db, fleet
}

func seedCLIReviewedSpecReview(t *testing.T, dir, db, planRel, specRel, profile string) string {
	t.Helper()
	home, err := os.MkdirTemp(".", ".enqueue-policy-home-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	home, err = filepath.Abs(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	pkt, err := specreview.ReadPacket(dir, "demo", specRel, planRel, "")
	if err != nil {
		t.Fatalf("ReadPacket: %v", err)
	}
	storeDir := filepath.Join(home, ".local", "state", "df-live", "spec-reviews")
	if err := os.MkdirAll(storeDir, 0700); err != nil {
		t.Fatal(err)
	}
	caseID := book.SpecReviewCaseID("demo", pkt.SpecPath)
	reportPayload := []byte(fmt.Sprintf(`{"case_id":%q,"round":1,"status":"pass"}`, caseID))
	stored, err := specreview.WriteArtifacts(storeDir, false, pkt, caseID, 1, reportPayload)
	if err != nil {
		t.Fatalf("WriteArtifacts: %v", err)
	}
	b, err := book.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	var sr book.SpecReview
	err = b.Change(0, "spec_review", func(x *book.Tx) error {
		var rErr error
		sr, rErr = x.RecordSpecReview(book.SpecReview{
			CaseID:         caseID,
			Project:        "demo",
			Round:          1,
			SpecPath:       pkt.SpecPath,
			PlanPath:       pkt.PlanPath,
			Profile:        profile,
			SpecSHA256:     pkt.SpecSHA256,
			PlanSHA256:     pkt.PlanSHA256,
			TicketsSHA256:  pkt.TicketsSHA256,
			ManifestSHA256: pkt.ManifestSHA256,
			ReportRelPath:  stored.ReportRelPath,
			ReportSHA256:   stored.ReportSHA256,
			Status:         "pass",
			OpenFindings:   0,
			Summary:        "blind review",
		})
		return rErr
	})
	b.Close()
	if err != nil {
		t.Fatalf("RecordSpecReview: %v", err)
	}
	return sr.ID
}

func TestEnqueueCLIPolicyCrossCheckValidateAndWrite(t *testing.T) {
	cases := []struct {
		name        string
		bookProfile string
		yamlProfile string
		bookPush    bool
		yamlPublish bool
		planProfile string
		wantCode    string
		fastTrack   bool
	}{
		{"downgrade", book.ProfileFeature, book.ProfileQuick, false, false, book.ProfileQuick, "PROFILE_DOWNGRADE", true},
		{"profile_mismatch", book.ProfileQuick, book.ProfileFeature, false, false, book.ProfileFeature, "PROJECT_POLICY_MISMATCH", true},
		{"push_mismatch", book.ProfileQuick, book.ProfileQuick, false, true, book.ProfileQuick, "PROJECT_POLICY_MISMATCH", true},
		{"book_quick_yaml_omitted", book.ProfileQuick, "", false, false, book.ProfileQuick, "PROJECT_POLICY_MISMATCH", true},
		{"book_omitted_yaml_quick", "", book.ProfileQuick, false, false, book.ProfileFeature, "PROJECT_POLICY_MISMATCH", true},
		{"book_omitted_yaml_hardened", "", book.ProfileHardened, false, false, book.ProfileHardened, "PROJECT_POLICY_MISMATCH", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db, fleet := writeEnqueueCLIEnrollmentPolicy(t, dir, tc.bookProfile, tc.bookPush, tc.yamlProfile, tc.yamlPublish)
			var plan string
			if tc.fastTrack {
				plan = fmt.Sprintf(`{"plan_id":"cli-policy-%s","project":"demo","profile":"%s","outcome":"Small clean fix","tickets":[{"id_ref":"t1","title":"Small fix","dod":"Tests pass","allowed_paths":["a.go"],"priority":2,"stack":"go","field":"brownfield","review_mode":"code_only"}]}`, tc.name, tc.planProfile)
			} else {
				plan = fmt.Sprintf(`{"plan_id":"cli-policy-%s","project":"demo","profile":"%s","outcome":"Small clean fix","spec_path":"spec.md","tickets":[{"id_ref":"t1","title":"Small fix","dod":"Tests pass","allowed_paths":["a.go"],"priority":2,"stack":"go","field":"brownfield","review_mode":"dual"}]}`, tc.name, tc.planProfile)
				if err := os.WriteFile(filepath.Join(dir, "spec.md"), []byte("# Spec\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "plan.json"), []byte(plan), 0600); err != nil {
				t.Fatal(err)
			}
			srID := ""
			if !tc.fastTrack {
				srID = seedCLIReviewedSpecReview(t, dir, db, "plan.json", "spec.md", tc.planProfile)
			}
			before := bookEventCount(t, db)
			for _, mode := range []string{"--validate", "--write"} {
				t.Run(mode, func(t *testing.T) {
					var out, errOut strings.Builder
					args := []string{mode, "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json"}
					if tc.fastTrack {
						args = append(args, "--fast-track", "--fast-track-reason", "small fix")
					} else {
						args = append(args, "--spec-review-id", srID)
					}
					args = append(args, "--json")
					err := runEnqueueWithIO(t.Context(), args, &out, strings.NewReader(""), &errOut)
					assertCLIFaultCode(t, err, tc.wantCode)
					if after := bookEventCount(t, db); after != before {
						t.Fatalf("%s mutated Book: before=%d after=%d", mode, before, after)
					}
				})
			}
		})
	}
}

func TestEnqueueCLIRequestProfileMismatchValidateAndWrite(t *testing.T) {
	t.Run("explicit_quick_request", func(t *testing.T) {
		dir := t.TempDir()
		db, fleet := writeEnqueueCLIEnrollment(t, dir, book.ProfileFeature, false)
		b, err := book.Open(db)
		if err != nil {
			t.Fatal(err)
		}
		err = b.Change(0, "intake", func(x *book.Tx) error {
			x.Put(book.Request{ID: "R1", Project: "demo", Title: "T", Outcome: "O", Raw: "O", Profile: book.ProfileQuick, Priority: 2, Status: "waiting_spec_review", Created: x.At})
			return nil
		})
		b.Close()
		if err != nil {
			t.Fatal(err)
		}
		plan := `{"plan_id":"cli-request-profile","project":"demo","profile":"feature","outcome":"Small clean fix","tickets":[{"id_ref":"t1","title":"Small fix","dod":"Tests pass","allowed_paths":["a.go"],"priority":2,"stack":"go","field":"brownfield","review_mode":"code_only"}]}`
		if err := os.WriteFile(filepath.Join(dir, "plan.json"), []byte(plan), 0600); err != nil {
			t.Fatal(err)
		}
		before := bookEventCount(t, db)
		for _, mode := range []string{"--validate", "--write"} {
			t.Run(mode, func(t *testing.T) {
				var out, errOut strings.Builder
				args := []string{mode, "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--request-id", "R1", "--fast-track", "--fast-track-reason", "small fix", "--json"}
				err := runEnqueueWithIO(t.Context(), args, &out, strings.NewReader(""), &errOut)
				assertCLIFaultCode(t, err, "REQUEST_PROFILE_MISMATCH")
				if after := bookEventCount(t, db); after != before {
					t.Fatalf("%s mutated Book: before=%d after=%d", mode, before, after)
				}
			})
		}
		state, err := book.Open(db)
		if err != nil {
			t.Fatal(err)
		}
		st, err := state.View(0)
		state.Close()
		if err != nil {
			t.Fatal(err)
		}
		if r := st.Requests["R1"]; r.Status != "waiting_spec_review" || r.Profile != book.ProfileQuick {
			t.Fatalf("request mutated on profile mismatch: %+v", r)
		}
	})

	t.Run("legacy_empty_request_profile", func(t *testing.T) {
		dir := t.TempDir()
		db, fleet := writeEnqueueCLIEnrollment(t, dir, book.ProfileQuick, false)
		b, err := book.Open(db)
		if err != nil {
			t.Fatal(err)
		}
		err = b.Change(0, "intake", func(x *book.Tx) error {
			x.Put(book.Request{ID: "R1", Project: "demo", Title: "T", Outcome: "O", Raw: "O", Profile: "", Priority: 2, Status: "waiting_spec_review", Created: x.At})
			return nil
		})
		b.Close()
		if err != nil {
			t.Fatal(err)
		}
		plan := `{"plan_id":"cli-legacy-request-profile","project":"demo","profile":"quick","outcome":"Small clean fix","tickets":[{"id_ref":"t1","title":"Small fix","dod":"Tests pass","allowed_paths":["a.go"],"priority":2,"stack":"go","field":"brownfield","review_mode":"code_only"}]}`
		if err := os.WriteFile(filepath.Join(dir, "plan.json"), []byte(plan), 0600); err != nil {
			t.Fatal(err)
		}
		before := bookEventCount(t, db)
		for _, mode := range []string{"--validate", "--write"} {
			t.Run(mode, func(t *testing.T) {
				var out, errOut strings.Builder
				args := []string{mode, "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--request-id", "R1", "--fast-track", "--fast-track-reason", "small fix", "--json"}
				err := runEnqueueWithIO(t.Context(), args, &out, strings.NewReader(""), &errOut)
				assertCLIFaultCode(t, err, "REQUEST_PROFILE_MISMATCH")
				if after := bookEventCount(t, db); after != before {
					t.Fatalf("%s mutated Book: before=%d after=%d", mode, before, after)
				}
			})
		}
		state, err := book.Open(db)
		if err != nil {
			t.Fatal(err)
		}
		st, err := state.View(0)
		state.Close()
		if err != nil {
			t.Fatal(err)
		}
		if r := st.Requests["R1"]; r.Status != "waiting_spec_review" || r.Profile != "" {
			t.Fatalf("legacy request mutated on profile mismatch: %+v", r)
		}
	})
}

func TestEnqueueWriteRejectsInvalidPlanBeforeCreatingBook(t *testing.T) {
	dir := t.TempDir()
	_, fleet := writeEnqueueCLIEnrollment(t, dir, book.ProfileFeature, true)
	multi := `{"plan_id":"cli-publish-multi","project":"demo","profile":"feature","outcome":"Publish work","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"One","dod":"D","allowed_paths":["a.go"],"priority":2,"stack":"go","field":"brownfield"},{"id_ref":"t2","deps":["t1"],"title":"Two","dod":"D","allowed_paths":["b.go"],"priority":2,"stack":"go","field":"brownfield"}]}`
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), []byte(multi), 0600); err != nil {
		t.Fatal(err)
	}
	missingBook := filepath.Join(dir, "never-created", "book.db")
	var out, errOut strings.Builder
	args := []string{"--write", "--book", missingBook, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--spec-review-id", "SR1", "--json"}
	err := runEnqueueWithIO(t.Context(), args, &out, strings.NewReader(""), &errOut)
	assertCLIFaultCode(t, err, "PUBLISH_SINGLE_REQUIRED")
	if _, statErr := os.Stat(missingBook); !os.IsNotExist(statErr) {
		t.Fatalf("invalid write created Book file: stat err=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Dir(missingBook)); !os.IsNotExist(statErr) {
		t.Fatalf("invalid write created Book parent directory: stat err=%v", statErr)
	}

	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte(`{"plan_id":`), 0600); err != nil {
		t.Fatal(err)
	}
	missingBook2 := filepath.Join(dir, "never-created-2", "book.db")
	args[2], args[8] = missingBook2, "bad.json"
	err = runEnqueueWithIO(t.Context(), args, &out, strings.NewReader(""), &errOut)
	assertCLIFaultCode(t, err, "PLAN_JSON")
	if _, statErr := os.Stat(filepath.Dir(missingBook2)); !os.IsNotExist(statErr) {
		t.Fatalf("malformed write created Book parent directory: stat err=%v", statErr)
	}
}

func TestEnqueueDraftCLISeparatesPlanStdoutAndDiagnosticsStderr(t *testing.T) {
	dir := t.TempDir()
	fleet := filepath.Join(dir, "fleet.yaml")
	policy := fmt.Sprintf("projects:\n  - project: demo\n    repo: %q\n    default_profile: feature\n    publish: false\n    seats: [{provider: agy, family: google, model: gemini-4-neon}]\n", dir)
	if err := os.WriteFile(fleet, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	input := `{"plan_id":"cli-draft-diag","outcome":"Fix report","spec_path":"docs/spec.md","tickets":[{"id_ref":"t1","title":"Fix report","dod":"Report tests pass","allowed_paths":["report.go"],"stack":"go"}]}`
	var out, errOut strings.Builder
	if err := runEnqueueWithIO(t.Context(), []string{"--draft", "--fleet", fleet, "--project", "demo", "--input", "-", "--json"}, &out, strings.NewReader(input), &errOut); err != nil {
		t.Fatalf("draft CLI: %v", err)
	}
	dec := json.NewDecoder(strings.NewReader(out.String()))
	dec.DisallowUnknownFields()
	var plan engine.EnqueuePlan
	if err := dec.Decode(&plan); err != nil {
		t.Fatalf("stdout must parse strictly as EnqueuePlan: %v (%s)", err, out.String())
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		t.Fatalf("stdout must contain exactly one JSON plan object: %v (%s)", err, out.String())
	}
	if plan.PlanID != "cli-draft-diag" || plan.Project != "demo" || plan.Profile != book.ProfileFeature || len(plan.Tickets) != 1 || plan.Tickets[0].ReviewMode != "dual" {
		t.Fatalf("unexpected drafted plan: %+v", plan)
	}
	if strings.Contains(out.String(), "require_spec_review") || strings.Contains(out.String(), `"gates"`) {
		t.Fatalf("stdout contaminated with diagnostics: %s", out.String())
	}
	var diag engine.EnqueueDiagnostics
	if err := json.Unmarshal([]byte(errOut.String()), &diag); err != nil {
		t.Fatalf("stderr must be structured diagnostics JSON: %v (%s)", err, errOut.String())
	}
	if diag.Profile != book.ProfileFeature || !diag.Simplify || !diag.Stage3Required || len(diag.Gates) != 1 {
		t.Fatalf("unexpected stderr diagnostics: %+v", diag)
	}
	gate := diag.Gates[0]
	if gate.IDRef != "t1" || gate.Role != "worker" || !gate.RequireSpecReview || gate.SecurityAudit || !gate.Stage3Required || !gate.Simplify {
		t.Fatalf("unexpected stderr gate diagnostics: %+v", gate)
	}
	for _, want := range []string{`"profile":"feature"`, `"simplify":true`, `"require_spec_review":true`, `"security_audit":false`, `"stage3_required":true`} {
		if !strings.Contains(errOut.String(), want) {
			t.Fatalf("stderr diagnostics missing %s: %s", want, errOut.String())
		}
	}
}
