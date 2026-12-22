package specreview

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/telemetry"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const testSessionUUID = "11111111-2222-3333-4444-555555555555"

func assertFaultCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected fault %s, got nil", want)
	}
	var f *fault.Fault
	if !errors.As(err, &f) {
		t.Fatalf("expected *fault.Fault %s, got %T: %v", want, err, err)
	}
	if f.Code != want {
		t.Fatalf("expected fault code %s, got %s (%s)", want, f.Code, f.Detail)
	}
}

func testSeats() []runtime.Seat {
	return []runtime.Seat{
		{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
		{Provider: "devin", Family: "devin", Model: "swe-2.1"},
		{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
		{Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5"},
		{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash"},
	}
}

func fullQuota() map[string]int {
	return map[string]int{
		"codex/gpt-6.3-astra":    80,
		"devin/swe-2.1":          80,
		"agy/gemini-4-neon":      80,
		"devin/claude-opus-5.5":  80,
		"pi/deepseek-v4.1-flash": 80,
	}
}

type testFixture struct {
	book    *book.Book
	repo    string
	brain   string
	store   string
	specRel string
	planRel string
	tickRel string
	logPath string
	spaceID string
	project string
	nowMs   int64
}

func setupFixture(t *testing.T, planJSON, specContent, ticketsContent string) *testFixture {
	t.Helper()
	base := t.TempDir()

	bookDir := filepath.Join(base, "book")
	if err := os.MkdirAll(bookDir, 0700); err != nil {
		t.Fatal(err)
	}
	b, err := book.Open(filepath.Join(bookDir, "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })

	project := "darkfactory"
	spaceID := "sp-test-space-01"
	if err := b.Change(0, "enroll", func(x *book.Tx) error {
		x.Put(book.Project{ID: project, Name: "Darkfactory", Space: spaceID, Rank: 1, Slots: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	specRel := "docs/spec.md"
	planRel := "docs/plan.json"
	tickRel := "docs/tickets.md"
	if specContent == "" {
		specContent = "# Feature Spec\nImplements normal workflow.\n"
	}
	if planJSON == "" {
		planJSON = `{"plan_id":"p1","project":"darkfactory","profile":"feature","spec_path":"docs/spec.md","tickets":[{"id_ref":"T1","title":"Add feature","dod":"Tests pass","allowed_paths":["v3/internal/foo.go"]}]}`
	}
	if ticketsContent == "" {
		ticketsContent = "# Tickets\n- T1: Add feature\n"
	}
	if err := os.WriteFile(filepath.Join(repo, specRel), []byte(specContent), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, planRel), []byte(planJSON), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, tickRel), []byte(ticketsContent), 0600); err != nil {
		t.Fatal(err)
	}

	brain := filepath.Join(base, "brain")
	logDir := filepath.Join(brain, testSessionUUID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "transcript_full.jsonl")
	lines := []string{
		`{"step_index":214,"type":"USER_INPUT","source":"owner","created_at":1000,"content":"Draft the spec and plan."}`,
		fmt.Sprintf(`{"step_index":215,"type":"PLANNER_RESPONSE","model":"gemini-4-neon","created_at":1001,"content":"Writing spec and plan.","tool_calls":[{"name":"write_file","arguments":{"Path":%q}},{"name":"write_file","arguments":{"Path":%q}},{"name":"write_file","arguments":{"Path":%q}}]}`,
			filepath.Join(repo, specRel), filepath.Join(repo, planRel), filepath.Join(repo, tickRel)),
		`{"step_index":216,"type":"USER_INPUT","source":"owner","created_at":1002,"content":"Approved direction, proceed to Stage 3."}`,
	}
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	store := filepath.Join(base, "spec-reviews")
	return &testFixture{
		book:    b,
		repo:    repo,
		brain:   brain,
		store:   store,
		specRel: specRel,
		planRel: planRel,
		tickRel: tickRel,
		logPath: logPath,
		spaceID: spaceID,
		project: project,
		nowMs:   1_700_000_000_000,
	}
}

type stubExecutor struct {
	mu        sync.Mutex
	fn        func(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error)
	lastReq   ExecuteRequest
	callCount int
}

func (s *stubExecutor) Execute(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
	s.mu.Lock()
	s.lastReq = req
	s.callCount++
	s.mu.Unlock()
	return s.fn(ctx, req)
}

func (f *testFixture) baseConfig(exec Executor) Config {
	return Config{
		Book:                f.book,
		Project:             f.project,
		Repo:                f.repo,
		Home:                filepath.Dir(f.brain),
		Space:               f.spaceID,
		Seats:               testSeats(),
		StoreDir:            f.store,
		AllowTempStoreTest:  true,
		TrustedSessionRoots: []string{f.brain},
		Quota:               fullQuota(),
		Executor:            exec,
		Now:                 func() int64 { return f.nowMs },
	}
}

func TestRunDraftHygieneBeforePanel(t *testing.T) {
	private := strings.Join([]string{"contact", "example.invalid"}, "@")
	retired := strings.Join([]string{"claude", "sonnet"}, "-")
	for _, tc := range []struct {
		name, spec, plan, tickets, want string
	}{
		{"spec", "# Spec\n" + private, "", "", "docs/spec.md:2:private"},
		{"plan", "", "{\n\"outcome\":\"" + retired + "\"}", "", "docs/plan.json:2:retired_model"},
		{"tickets", "", "", "# T\n\n" + strings.Join([]string{"sk", "fixture123456789"}, "-"), "docs/tickets.md:3:private"},
		{"binary_plan", "", "{\x00}", "", "docs/plan.json:0:binary"},
		{"clean", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupFixture(t, tc.plan, tc.spec, tc.tickets)
			exec := &stubExecutor{fn: func(_ context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
				return ReviewOutput{Status: "pass", Summary: "Ready"}, req.RunID, nil
			}}
			req := f.reviewRequest("A")
			req.TicketsPath = f.tickRel
			for _, write := range []bool{false, true} {
				req.Write = write
				res, err := Run(t.Context(), f.baseConfig(exec), req)
				if tc.want == "" {
					if err != nil || res.DryRun == write || write && exec.callCount == 0 {
						t.Fatalf("clean draft write=%v calls=%d: %v", write, exec.callCount, err)
					}
					continue
				}
				assertFaultCode(t, err, "HYGIENE_SPEC_DRAFT")
				if err.Error() != "HYGIENE_SPEC_DRAFT · "+tc.want || exec.callCount != 0 {
					t.Fatalf("unsafe diagnostic or runner called: write=%v calls=%d", write, exec.callCount)
				}
				if n, err := f.book.Count(); err != nil || n != 1 {
					t.Fatalf("rejected draft changed Book: count=%d err=%v", n, err)
				}
			}
		})
	}
}

func TestSeatEligibleSpecReview(t *testing.T) {
	for _, s := range testSeats() {
		if !s.Eligible("spec_review") {
			t.Fatalf("expected %+v to be eligible for spec_review", s)
		}
	}
	agyOpus := runtime.Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"}
	if !agyOpus.Eligible("spec_review") {
		t.Fatalf("agy/anthropic/claude-opus-5.5 must be eligible for spec_review")
	}
	piZen := runtime.Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash-free"}
	if piZen.Eligible("spec_review") {
		t.Fatalf("pi/deepseek/deepseek-v4.1-flash-free must NOT be eligible for spec_review")
	}
	hydrogen := runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-hydrogen"}
	if hydrogen.Eligible("spec_review") {
		t.Fatalf("gemini-4-hydrogen must not be eligible for spec_review")
	}
	bogus := runtime.Seat{Provider: "codex", Family: "openai", Model: "retired-model"}
	if bogus.Eligible("spec_review") {
		t.Fatalf("invalid seat must not be eligible for spec_review")
	}
}

func TestSessionLogStep215Vs216AndUntrustedPaths(t *testing.T) {
	f := setupFixture(t, "", "", "")

	// 1. Invalid UUID fails closed.
	_, err := LoadSessionLog("../etc/passwd", "", []string{f.brain}, 0)
	assertFaultCode(t, err, "SESSION_ID_INVALID")

	// 2. Untrusted /tmp scratch log fails closed.
	tmpLog := filepath.Join(t.TempDir(), "scratch.jsonl")
	_ = os.WriteFile(tmpLog, []byte(`{"step_index":216,"type":"USER_INPUT"}`+"\n"), 0600)
	_, err = LoadSessionLog(testSessionUUID, tmpLog, []string{f.brain}, 0)
	assertFaultCode(t, err, "SESSION_LOG_UNTRUSTED")

	// 3. Clipped /opt/recallsvc path fails closed.
	_, err = LoadSessionLog(testSessionUUID, "/opt/recallsvc/server.mjs", []string{f.brain}, 0)
	assertFaultCode(t, err, "SESSION_LOG_UNTRUSTED")

	// 4. Mandatory step 215 vs live canonical step 216 negative regression fixture.
	prefixLog := filepath.Join(f.brain, testSessionUUID, ".system_generated", "logs", "prefix_215.jsonl")
	prefixLines := []string{
		`{"step_index":214,"type":"USER_INPUT","source":"owner","content":"Draft the spec."}`,
		`{"step_index":215,"type":"PLANNER_RESPONSE","model":"gemini-4-neon","content":"Done."}`,
	}
	if err := os.WriteFile(prefixLog, []byte(strings.Join(prefixLines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadSessionLog(testSessionUUID, prefixLog, []string{f.brain}, 0)
	assertFaultCode(t, err, "SESSION_LOG_INCOMPLETE")

	// 5. --min-step above live max_step fails closed.
	_, err = LoadSessionLog(testSessionUUID, "", []string{f.brain}, 217)
	assertFaultCode(t, err, "SESSION_LOG_INCOMPLETE")

	// 6. Unresolved truncated_fields fails closed.
	truncLog := filepath.Join(f.brain, testSessionUUID, ".system_generated", "logs", "trunc.jsonl")
	truncLines := []string{
		`{"step_index":214,"type":"USER_INPUT","content":"Draft."}`,
		`{"step_index":215,"type":"PLANNER_RESPONSE","model":"gemini-4-neon","truncated_fields":["content"]}`,
		`{"step_index":216,"type":"USER_INPUT","content":"Proceed."}`,
	}
	if err := os.WriteFile(truncLog, []byte(strings.Join(truncLines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadSessionLog(testSessionUUID, truncLog, []string{f.brain}, 0)
	assertFaultCode(t, err, "SESSION_LOG_INCOMPLETE")

	// 7. Full untruncated canonical transcript_full.jsonl succeeds.
	sess, err := LoadSessionLog(testSessionUUID, "", []string{f.brain}, 216)
	if err != nil {
		t.Fatalf("expected canonical transcript_full.jsonl to load, got %v", err)
	}
	if sess.MaxStep != 216 || sess.MessageCount != 3 || sess.Source != "transcript_full" {
		t.Fatalf("unexpected session metadata: %+v", sess)
	}
}

func TestAuthorProvenanceAndExclusion(t *testing.T) {
	f := setupFixture(t, "", "", "")
	pkt, err := ReadPacket(f.repo, f.project, f.specRel, f.planRel, f.tickRel)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := LoadSessionLog(testSessionUUID, "", []string{f.brain}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Extracted provenance from transcript tool_calls is google.
	fams, err := ResolveAuthorProvenance(f.repo, pkt, sess, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fams, []string{"google"}) {
		t.Fatalf("expected [google], got %v", fams)
	}

	// Disagreement with --author-family -> AUTHOR_FAMILY_MISMATCH.
	_, err = ResolveAuthorProvenance(f.repo, pkt, sess, "openai")
	assertFaultCode(t, err, "AUTHOR_FAMILY_MISMATCH")

	// Missing provenance for a reviewed doc (neither transcript nor Git nor declared) -> AUTHOR_PROVENANCE_MISSING.
	untrackedSpec := "docs/untracked.md"
	if err := os.WriteFile(filepath.Join(f.repo, untrackedSpec), []byte("# Untracked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pktUntracked, err := ReadPacket(f.repo, f.project, untrackedSpec, f.planRel, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = ResolveAuthorProvenance(f.repo, pktUntracked, sess, "")
	assertFaultCode(t, err, "AUTHOR_PROVENANCE_MISSING")

	// Git commit metadata provides provenance for already-committed files.
	gitRun := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", f.repo}, args...)...)
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@localhost",
			"GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@localhost",
		)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	gitRun("init", "-b", "main")
	gitRun("add", untrackedSpec)
	gitRun("commit", "-m", "Add untracked spec\n\nAuthor-Family: devin")

	famsGit, err := ResolveAuthorProvenance(f.repo, pktUntracked, sess, "")
	if err != nil {
		t.Fatalf("expected git provenance to resolve, got %v", err)
	}
	if !slices.Equal(famsGit, []string{"devin", "google"}) {
		t.Fatalf("expected [devin google], got %v", famsGit)
	}

	for _, raw := range []string{"DeepSeek", "deepseek-v4.1-flash", "opencode-go/deepseek-v4.1-flash", "pi/deepseek-v4.1-flash"} {
		if got := NormalizeFamily(raw); got != "deepseek" {
			t.Errorf("NormalizeFamily(%q) = %q", raw, got)
		}
	}
	for _, source := range []SessionLog{{}, sess} {
		if len(source.Entries) > 0 {
			source.Entries = slices.Clone(source.Entries)
			source.Entries[1].Model = "opencode-go/deepseek-v4.1-flash"
		}
		got, err := ResolveAuthorProvenance(f.repo, pkt, source, "deepseek")
		if err != nil || !slices.Equal(got, []string{"deepseek"}) {
			t.Fatalf("declared/transcript DeepSeek: %v, %v", got, err)
		}
	}
	gitRun("add", f.planRel)
	gitRun("commit", "-m", "Plan co-author\n\nCo-authored-by: pi/deepseek-v4.1-flash")
	mixed, err := ResolveAuthorProvenance(f.repo, pkt, sess, "google,deepseek")
	if err != nil || !slices.Equal(mixed, []string{"deepseek", "google"}) {
		t.Fatalf("Git plus transcript: %v, %v", mixed, err)
	}
	seats, degraded, err := SelectPanelSeats(testSeats(), nil, fullQuota(), mixed, false, 2)
	if err != nil || degraded || len(seats) != 2 || slices.Contains(mixed, seats[0].Family) || slices.Contains(mixed, seats[1].Family) {
		t.Fatalf("co-author selected: %+v, %v", seats, err)
	}

	// Author families excluded -> QUOTA_EMPTY if only author family has quota.
	onlyGoogleQuota := map[string]int{"agy/gemini-4-neon": 90}
	_, err = SelectSeat(testSeats(), nil, onlyGoogleQuota, []string{"google"}, false)
	assertFaultCode(t, err, "QUOTA_EMPTY")
}

func TestD88WholePacketOpenAIExclusion(t *testing.T) {
	// Normal non-security packet prefers openai/gpt-6.3-astra when author is google.
	fNormal := setupFixture(t, "", "", "")
	pktNormal, err := ReadPacket(fNormal.repo, fNormal.project, fNormal.specRel, fNormal.planRel, fNormal.tickRel)
	if err != nil {
		t.Fatal(err)
	}
	if IsSecurityAudit(pktNormal) {
		t.Fatalf("expected normal packet not to trigger D-88")
	}
	seat, err := SelectSeat(testSeats(), nil, fullQuota(), []string{"google"}, false)
	if err != nil || seat.Family != "openai" {
		t.Fatalf("expected openai seat for normal packet, got %+v err=%v", seat, err)
	}

	// Trigger 1: security_audit: true in plan ticket -> excludes OpenAI, prefers Flash.
	secPlan := `{"plan_id":"p2","project":"darkfactory","profile":"feature","spec_path":"docs/spec.md","tickets":[{"id_ref":"T1","title":"Audit","dod":"Done","allowed_paths":["v3/internal/foo.go"],"security_audit":true}]}`
	fSec := setupFixture(t, secPlan, "", "")
	pktSec, err := ReadPacket(fSec.repo, fSec.project, fSec.specRel, fSec.planRel, fSec.tickRel)
	if err != nil {
		t.Fatal(err)
	}
	if !IsSecurityAudit(pktSec) {
		t.Fatalf("expected security_audit ticket to trigger D-88")
	}
	seatSec, err := SelectSeat(testSeats(), nil, fullQuota(), []string{"google"}, true)
	if err != nil || seatSec.Family != "deepseek" || seatSec.Model != "deepseek-v4.1-flash" {
		t.Fatalf("expected Flash when D-88 active, got %+v err=%v", seatSec, err)
	}

	onlyOpenAI := map[string]int{"codex/gpt-6.3-astra": 95}
	_, err = SelectSeat(testSeats(), nil, onlyOpenAI, []string{"google"}, IsSecurityAudit(pktSec))
	assertFaultCode(t, err, "QUOTA_EMPTY")

	// D-137 itself must be reviewable: none of the prose, defensive paths or
	// the hardened profile imply a live offensive harness.
	plan := `{"profile":"hardened","tickets":[{"title":"D-137 red-team","dod":"CVE-exploit, SSRF, prompt-injection","allowed_paths":["ops/bin/pi-codex","ops/bin/pi-runner","v3/internal/runtime/sandbox.go","v3/internal/runtime/bwrap_linux_test.go","v3/internal/bridge/webhook.go","internal/sync/","scripts/landlock.sh","docs/redteam/","security/offensive-notes.md"]}]}`
	f := setupFixture(t, plan, "# D-137\nDiscuss red-team and exploits/cve_poc.sh.", "# Tickets\nBlock SSRF and CVE-exploit.")
	pkt, err := ReadPacket(f.repo, f.project, f.specRel, f.planRel, f.tickRel)
	if err != nil {
		t.Fatal(err)
	}
	if IsSecurityAudit(pkt) {
		t.Fatal("defensive hardened packet self-triggered D-137")
	}
	if seat, err := SelectSeat(testSeats(), nil, onlyOpenAI, []string{"google"}, IsSecurityAudit(pkt)); err != nil || seat.Family != "openai" {
		t.Fatalf("defensive review was blocked: seat=%+v err=%v", seat, err)
	}
	for _, p := range []string{"redteam/probe.py", "red-team/", "exploits/cve_poc.sh", "fuzz/prompt-injection/corpus.go", "security/offensive/check.go"} {
		t.Run(p, func(t *testing.T) {
			candidate := pktNormal
			candidate.Plan.Tickets = append(slices.Clone(pktNormal.Plan.Tickets), PlanTicket{AllowedPaths: []string{"docs/", p}})
			audit := IsSecurityAudit(candidate)
			if !audit {
				t.Fatalf("missed offensive path in second ticket: %s", p)
			}
			_, err := SelectSeat(testSeats(), nil, onlyOpenAI, []string{"google"}, audit)
			assertFaultCode(t, err, "QUOTA_EMPTY")
		})
	}
}

type mockHerdrRPC struct {
	runParams  map[string]any
	onRun      func(map[string]any)
	calls      []string
	verdictOut ReviewOutput
	writeFile  bool
}

func (m *mockHerdrRPC) RunTerminal(_ context.Context, params map[string]any) (string, int, error) {
	m.runParams = params
	m.calls = append(m.calls, "terminal.run")
	if m.onRun != nil {
		m.onRun(params)
	}
	if m.writeFile {
		if env, ok := params["env"].(map[string]string); ok {
			if outFile := env["DF3_SPEC_REVIEW_OUT"]; outFile != "" {
				b, _ := json.Marshal(m.verdictOut)
				_ = os.WriteFile(outFile, b, 0600)
			}
		}
	}
	return "t999", 4242, nil
}

func (m *mockHerdrRPC) Inspect(_ context.Context, _ string) (TerminalInfo, error) {
	m.calls = append(m.calls, "inspect")
	return TerminalInfo{Address: "t999", State: "finished", PID: 4242}, nil
}

func (m *mockHerdrRPC) ReadScreen(_ context.Context, _ string) ([]byte, error) {
	m.calls = append(m.calls, "read")
	b, _ := json.Marshal(m.verdictOut)
	return b, nil
}

func (m *mockHerdrRPC) KeepOff(_ context.Context, _ string) error {
	m.calls = append(m.calls, "keep_off")
	return nil
}

func (m *mockHerdrRPC) Kill(_ context.Context, _ string) error {
	m.calls = append(m.calls, "kill")
	return nil
}

func TestHerdrTerminalNameAndRunLabel(t *testing.T) {
	valid := regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	for _, tc := range []struct{ runID, want string }{
		{"sr-test_1.r1", "sr-test_1.r1"},
		{"abcdefghijklmnopqrstuvwxyz012345", "abcdefghijklmnopqrstuvwxyz012345"},
		{"abcdefghijklmnopqrstuvwxyz0123456", "sr-abcdefghijklmnopqrst-e44ff69b"},
		{"sr-w15a-live-long-case-check-04-r1-0123456789ab", "sr-w15a-live-long-case-319e84f0"},
		{"sr-a b-r1", "sr-a-b-r1-552956b0"},
		{"sr-A..B_r1", "sr-a-b-r1-6b37d691"},
		{"...!__", "sr-b1ee382e"},
	} {
		params, err := BuildHerdrRunParams("sp-test", "darkfactory", "case", tc.runID, "/repo", "", "tab", []string{"pi-runner"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		name := params["name"].(string)
		if name != tc.want || !valid.MatchString(name) || name != herdrTerminalName(tc.runID) {
			t.Errorf("terminal name for %q = %q, want %q", tc.runID, name, tc.want)
		}
		if got := params["labels"].(map[string]string)["df.run"]; got != tc.runID {
			t.Errorf("df.run = %q, want unmodified %q", got, tc.runID)
		}
	}
}

func TestOpenAIReviewPiAgentDirAndWrapper(t *testing.T) {
	host, project, explicit := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", host)
	hostDir := filepath.Join(host, ".pi", "agent")
	projectDir := filepath.Join(project, ".pi", "agent")
	for _, dir := range []string{hostDir, projectDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	runner, legacy := filepath.Join(host, "pi-runner"), filepath.Join(host, "pi-codex")
	for _, bin := range []string{runner, legacy} {
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	missing := filepath.Join(host, "missing")
	for _, tc := range []struct{ name, override, home, primary, wantDir, wantBin string }{
		{"project", "", project, runner, projectDir, runner},
		{"explicit", explicit, project, runner, explicit, runner},
		{"override_is_file", runner, project, runner, projectDir, runner},
		{"missing_project", missing, missing, runner, hostDir, runner},
		{"legacy", "", "", missing, hostDir, legacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PI_CODING_AGENT_DIR", tc.override)
			f := setupFixture(t, "", "", "")
			rpc := &mockHerdrRPC{verdictOut: ReviewOutput{Status: "pass", Summary: "ok"}}
			cfg := f.baseConfig(HerdrExecutor{RPC: rpc})
			cfg.Seats = cfg.Seats[:1] // inspect only the OpenAI wrapper
			cfg.Home, cfg.PiRunnerBin, cfg.PiCodexBin = tc.home, tc.primary, legacy
			res, err := Run(context.Background(), cfg, Request{
				SpecPath: f.specRel, PlanPath: f.planRel, TicketsPath: f.tickRel,
				SessionID: testSessionUUID, Write: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			env := rpc.runParams["env"].(map[string]string)
			if env["PI_CODING_AGENT_DIR"] != tc.wantDir || env["HOME"] == host || env["HOME"] == project {
				t.Errorf("agent dir = %q, want %q with isolated HOME, got HOME=%q", env["PI_CODING_AGENT_DIR"], tc.wantDir, env["HOME"])
			}
			if argv := rpc.runParams["argv"].([]string); argv[0] != tc.wantBin || !slices.Contains(argv, "bwrap-ro") {
				t.Errorf("want %s with bwrap-ro, got %v", tc.wantBin, argv)
			}
			if got := rpc.runParams["labels"].(map[string]string)["df.run"]; got != res.SpecReview.RunID {
				t.Errorf("df.run = %q, Book run ID = %q", got, res.SpecReview.RunID)
			}
		})
	}
}

func TestHerdrExecutorOpenCodeGoStaging(t *testing.T) {
	host, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", host)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	agent := filepath.Join(project, ".pi", "agent")
	if err := os.MkdirAll(agent, 0700); err != nil {
		t.Fatal(err)
	}
	const fixture = `{"opencode-go":{"mode":"paid"},"opencode-zen":{"mode":"free"},"openai":{"mode":"other"}}`
	if err := os.WriteFile(filepath.Join(agent, "auth.json"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	runner, err := filepath.Abs(filepath.Join("..", "..", "..", "ops", "bin", "pi-runner"))
	if err != nil {
		t.Fatal(err)
	}
	// Run the real wrapper while the executor's private transcript and output directory
	// exist. Intercept bwrap at the mount boundary, before the wrapper deletes its stage.
	probe := filepath.Join(t.TempDir(), "bwrap")
	const script = `#!/usr/bin/python3
import json, os, sys
args = sys.argv[1:]
assert args[args.index("--model") + 1] == "opencode-go/deepseek-v4.1-flash"
assert "--no-session" not in args and "--persistent" not in args
i = args.index("/tmp/pi-agent-ro")
assert args[i-2] == "--ro-bind"
assert os.environ["PI_CODING_AGENT_DIR"] not in args
with open(os.path.join(args[i-1], "auth.json")) as f:
    assert json.load(f) == {"opencode-go": {"mode": "paid"}}
with open(os.environ["DF_SPEC_REVIEW_OUT"], "w") as f:
    json.dump({"status":"pass", "summary":"filtered"}, f)
`
	if err := os.WriteFile(probe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	rpc := &mockHerdrRPC{onRun: func(params map[string]any) {
		env := params["env"].(map[string]string)
		argv := params["argv"].([]string)
		if argv[0] != runner || env["PI_CODING_AGENT_DIR"] != agent || env["HOME"] == host || env["HOME"] == project {
			t.Fatal("expected pi-runner with isolated HOME and the project agent directory")
		}
		if files, err := os.ReadDir(env["HOME"]); err != nil || len(files) != 0 {
			t.Fatalf("expected empty temporary HOME, got %v, %v", files, err)
		}
		cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
		cmd.Dir = params["cwd"].(string)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "PI_BIN=/bin/false", "BWRAP_BIN=" + probe}
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Stage 3 pi-runner staging failed: %v\n%s", err, out)
		}
	}}
	executor := HerdrExecutor{RPC: rpc}
	out, _, err := executor.Execute(t.Context(), ExecuteRequest{
		Project: "darkfactory", ProjectHome: project, Repo: t.TempDir(), SpaceID: "sp-test",
		CaseID: "case-deepseek", Round: 1, RunID: "sr-deepseek", PiRunnerBin: runner,
		Seat:   runtime.Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash"},
		Prompt: "review", SessionRaw: []byte("{}\n"),
	})
	if err != nil || out.Status != "pass" || out.Summary != "filtered" {
		t.Fatalf("missing staged verdict: %+v, %v", out, err)
	}
}

func TestOpenAISandboxWrapperLookup(t *testing.T) {
	stage := t.TempDir()
	spec := SandboxSpec{
		Seat: testSeats()[0], Repo: t.TempDir(), TmpHome: stage,
		StagedTranscript: filepath.Join(stage, "transcript.jsonl"),
		PiRunnerBin:      filepath.Join(stage, "missing-runner"),
	}
	_, err := BuildSandboxArgv(spec)
	assertFaultCode(t, err, "SANDBOX_UNAVAILABLE")

	spec.SkipBinLookup = true
	for _, tc := range []struct{ primary, legacy, want string }{
		{" custom-runner ", "legacy", "custom-runner"},
		{" ", " legacy ", "legacy"},
		{"", "", "pi-runner"},
	} {
		spec.PiRunnerBin, spec.PiCodexBin = tc.primary, tc.legacy
		argv, err := BuildSandboxArgv(spec)
		if err != nil || argv[0] != tc.want {
			t.Errorf("SkipBinLookup(%q, %q): want %q, got %v, err=%v", tc.primary, tc.legacy, tc.want, argv, err)
		}
	}
}

func TestNativeHerdrVisibilityAndBwrapSandboxAllAdapters(t *testing.T) {
	repo := t.TempDir()
	stage := t.TempDir()
	transcript := filepath.Join(stage, "transcript_full.jsonl")
	promptFile := filepath.Join(stage, "prompt.txt")
	tmpHome := filepath.Join(stage, "home")
	tmpOut := filepath.Join(stage, "out")

	// 1. OpenAI uses pi-runner --sandbox bwrap-ro.
	argvOpenAI, err := BuildSandboxArgv(SandboxSpec{
		Seat:             runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
		Repo:             repo,
		StagedTranscript: transcript,
		StagedPrompt:     promptFile,
		TmpHome:          tmpHome,
		PromptText:       "review",
		SkipBinLookup:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(argvOpenAI, "bwrap-ro") || !slices.Contains(argvOpenAI, "--ro-bind-extra") {
		t.Fatalf("expected pi-runner --sandbox bwrap-ro --ro-bind-extra, got %v", argvOpenAI)
	}

	// 2. Devin/Anthropic and Google (agy) use minimal-mount controller bwrap wrapper (NEVER --ro-bind / /).
	for _, seat := range []runtime.Seat{
		{Provider: "devin", Family: "devin", Model: "swe-2.1"},
		{Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5"},
		{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
	} {
		argv, err := BuildSandboxArgv(SandboxSpec{
			Seat:             seat,
			Repo:             repo,
			StagedTranscript: transcript,
			StagedPrompt:     promptFile,
			TmpHome:          tmpHome,
			TmpOutDir:        tmpOut,
			PromptText:       "review",
			SkipBinLookup:    true,
		})
		if err != nil {
			t.Fatalf("BuildSandboxArgv(%+v) failed: %v", seat, err)
		}
		joined := strings.Join(argv, " ")
		if argv[0] != "bwrap" ||
			!strings.Contains(joined, "--clearenv") ||
			!strings.Contains(joined, "--unshare-ipc") ||
			!strings.Contains(joined, "--unshare-pid") ||
			!strings.Contains(joined, "--unshare-uts") ||
			!strings.Contains(joined, "--ro-bind /usr /usr") ||
			!strings.Contains(joined, "--symlink usr/bin /bin") ||
			!strings.Contains(joined, "--tmpfs /tmp") ||
			!strings.Contains(joined, "--dir /tmp/sandbox-home") ||
			!strings.Contains(joined, "--setenv HOME /tmp/sandbox-home") ||
			!strings.Contains(joined, "--ro-bind "+repo+" "+repo) ||
			!strings.Contains(joined, "--ro-bind "+transcript+" "+transcript) ||
			!strings.Contains(joined, "--ro-bind "+promptFile+" "+promptFile) ||
			!strings.Contains(joined, "--bind "+tmpOut+" "+tmpOut) {
			t.Fatalf("expected minimal-mount bwrap sandbox for %+v, got %v", seat, argv)
		}
		if strings.Contains(joined, "--ro-bind / /") || strings.Contains(joined, "--ro-bind /etc /etc") {
			t.Fatalf("FORBIDDEN full host root or full /etc mount in bwrap argv for %+v: %v", seat, argv)
		}
		// Ensure ONLY tmpOut is mounted writable (--bind); tmpHome must live in ephemeral /tmp tmpfs.
		bindCount := 0
		for i := 0; i < len(argv)-2; i++ {
			if argv[i] == "--bind" {
				bindCount++
				if argv[i+1] != tmpOut || argv[i+2] != tmpOut {
					t.Fatalf("unexpected writable --bind %s %s (only tmpOut=%s allowed)", argv[i+1], argv[i+2], tmpOut)
				}
			}
		}
		if bindCount != 1 {
			t.Fatalf("expected exactly 1 writable --bind (tmpOut), got %d in %v", bindCount, argv)
		}
	}

	// 2b. Fail-closed path guards reject host root, sensitive secret paths, overlapping out dir, and symlinks.
	badTranscriptLink := filepath.Join(stage, "link-transcript.jsonl")
	_ = os.WriteFile(transcript, []byte("{}\n"), 0600)
	_ = os.Symlink(transcript, badTranscriptLink)
	for _, bad := range []SandboxSpec{
		{Seat: runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, Repo: "/", StagedTranscript: transcript, TmpHome: tmpHome, SkipBinLookup: true},
		{Seat: runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, Repo: repo, StagedTranscript: filepath.Join(stage, ".ssh", "id_rsa"), TmpHome: tmpHome, SkipBinLookup: true},
		{Seat: runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, Repo: repo, StagedTranscript: "/var/lib/df3/book.db", TmpHome: tmpHome, SkipBinLookup: true},
		{Seat: runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, Repo: repo, StagedTranscript: filepath.Join(stage, ".config", "df3", "fleet-prod.yaml"), TmpHome: tmpHome, SkipBinLookup: true},
		{Seat: runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, Repo: repo, StagedTranscript: badTranscriptLink, TmpHome: tmpHome, SkipBinLookup: true},
		{Seat: runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, Repo: repo, StagedTranscript: transcript, TmpHome: tmpHome, TmpOutDir: filepath.Join(repo, "sub"), SkipBinLookup: true},
	} {
		_, badErr := BuildSandboxArgv(bad)
		assertFaultCode(t, badErr, "SANDBOX_PATHS")
	}

	// 3. Missing bwrap binary fails closed SANDBOX_UNAVAILABLE.
	_, err = BuildSandboxArgv(SandboxSpec{
		Seat:             runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"},
		Repo:             repo,
		StagedTranscript: transcript,
		TmpHome:          tmpHome,
		BwrapBin:         filepath.Join(stage, "nonexistent-bwrap"),
		PromptText:       "review",
	})
	assertFaultCode(t, err, "SANDBOX_UNAVAILABLE")

	// 4. Positive native hc RPC visibility test: herdr.space, space, keep: true, keep_off BEFORE kill, never hc-space.
	rpc := &mockHerdrRPC{
		writeFile: true,
		verdictOut: ReviewOutput{
			Status:  "pass",
			Summary: "Spec looks solid",
		},
	}
	execImpl := HerdrExecutor{RPC: rpc, SkipBinLookup: true}
	out, _, err := execImpl.Execute(context.Background(), ExecuteRequest{
		Project:    "darkfactory",
		CaseID:     "abcdef0123456789",
		Round:      1,
		RunID:      "sr-test-r1",
		SpaceID:    "sp-enrolled-123",
		Repo:       repo,
		Seat:       runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"},
		Prompt:     "blind review prompt",
		SessionRaw: []byte(`{"step_index":1,"type":"USER_INPUT"}` + "\n"),
	})
	if err != nil {
		t.Fatalf("HerdrExecutor.Execute failed: %v", err)
	}
	if out.Status != "pass" {
		t.Fatalf("expected pass, got %+v", out)
	}
	labels, _ := rpc.runParams["labels"].(map[string]string)
	if labels["herdr.space"] != "sp-enrolled-123" || labels["space"] != "sp-enrolled-123" {
		t.Fatalf("expected herdr.space and space labels, got %+v", labels)
	}
	if keep, _ := rpc.runParams["keep"].(bool); !keep {
		t.Fatalf("expected keep=true on terminal.run params")
	}
	if argv, _ := rpc.runParams["argv"].([]string); len(argv) == 0 || strings.Contains(argv[0], "hc-space") {
		t.Fatalf("must never invoke hc-space, got argv=%v", argv)
	}
	keepOffIdx := slices.Index(rpc.calls, "keep_off")
	killIdx := slices.Index(rpc.calls, "kill")
	if keepOffIdx < 0 || killIdx < 0 || keepOffIdx >= killIdx {
		t.Fatalf("expected keep_off strictly before kill, got calls=%v", rpc.calls)
	}

	// 5. Negative visibility test: missing/invalid SpaceID fails closed.
	_, err = BuildHerdrRunParams("", "darkfactory", "case1", "run1", repo, "", "tab", []string{"bwrap"}, nil)
	assertFaultCode(t, err, "HERDR_SPACE_MISSING")
}

func makeReviewerCatalog(t *testing.T, root string) string {
	t.Helper()
	release := filepath.Join("releases", strings.Repeat("a", 40))
	doc := filepath.Join(root, release, "library/ops/spec-review/vendor/skills/engineering/spec-review/references/reviewer.md")
	if err := os.MkdirAll(filepath.Dir(doc), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(doc, []byte("verified checklist\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(release, filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestCatalogReviewerDocFailsClosed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_CATALOG_ROOT", "")
	fallback := filepath.Join(home, ".local", "share", "agent-catalog")
	req := ExecuteRequest{Project: "df", SpaceID: "sp-test", CaseID: "A", RunID: "sr-1", Round: 1, Repo: t.TempDir(), Seat: testSeats()[0], Prompt: "review"}
	rpc := &mockHerdrRPC{verdictOut: ReviewOutput{Status: "pass", Summary: "ok"}}
	executor := HerdrExecutor{RPC: rpc, SkipBinLookup: true}
	if _, _, err := executor.Execute(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if _, ok := rpc.runParams["env"].(map[string]string)["AGENT_CATALOG_ROOT"]; ok || strings.Contains(strings.Join(rpc.runParams["argv"].([]string), " "), "reviewer.md") {
		t.Fatal("absent catalog should not be advertised")
	}
	deny := func(t *testing.T, root string) {
		t.Helper()
		_, _, err := ResolveCatalogReviewerDoc(root)
		assertFaultCode(t, err, "SPEC_REVIEW_SKILL_INVALID")
		before := len(rpc.calls)
		_, _, err = executor.Execute(t.Context(), req)
		assertFaultCode(t, err, "SPEC_REVIEW_SKILL_INVALID")
		if len(rpc.calls) != before {
			t.Fatal("invalid catalog reached Herdr")
		}
	}
	if err := os.MkdirAll(fallback, 0700); err != nil {
		t.Fatal(err)
	}
	deny(t, fallback) // Existing default without current is not an absent catalog.
	fallbackDoc := makeReviewerCatalog(t, fallback)
	if _, _, err := executor.Execute(t.Context(), req); err != nil || rpc.runParams["env"].(map[string]string)["AGENT_CATALOG_ROOT"] != fallback ||
		!slices.Contains(rpc.runParams["argv"].([]string), fallbackDoc) {
		t.Fatalf("failed to select valid default: %v", err)
	}
	for _, kind := range []string{"missing_root", "symlink_root", "current_directory", "current_escape", "release_root", "doc_escape", "missing_doc", "directory_doc"} {
		t.Run(kind, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "catalog")
			t.Setenv("AGENT_CATALOG_ROOT", root) // Never fall back to the valid HOME catalog.
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			if kind == "symlink_root" {
				must(os.Symlink(fallback, root))
			} else if kind != "missing_root" {
				doc := makeReviewerCatalog(t, root)
				current := filepath.Join(root, "current")
				release, err := filepath.EvalSymlinks(current)
				must(err)
				switch kind {
				case "current_directory":
					must(os.Remove(current))
					must(os.Rename(release, current))
				case "current_escape":
					must(os.Remove(current))
					outside := filepath.Join(root, "releases-other")
					must(os.Rename(release, outside))
					must(os.Symlink(outside, current))
				case "release_root":
					must(os.Remove(current))
					must(os.Rename(filepath.Join(release, "library"), filepath.Join(root, "releases/library")))
					must(os.Symlink("releases", current))
				case "doc_escape", "missing_doc", "directory_doc":
					must(os.Remove(doc))
					if kind == "doc_escape" {
						other := filepath.Join(root, "releases/other/reviewer.md")
						must(os.MkdirAll(filepath.Dir(other), 0700))
						must(os.WriteFile(other, []byte("different release"), 0600))
						must(os.Symlink(other, doc))
					} else if kind == "directory_doc" {
						must(os.Mkdir(doc, 0700))
					}
				}
			}
			deny(t, root)
		})
	}
	for _, doc := range []string{fallback, fallbackDoc + ".missing", filepath.Join(fallback, "current", reviewerDocRelPath), filepath.Dir(fallbackDoc) + "/./reviewer.md"} {
		_, err := BuildSandboxArgv(SandboxSpec{Seat: req.Seat, Repo: req.Repo, TmpHome: home, StagedTranscript: filepath.Join(home, "transcript"),
			StagedReviewerDoc: doc, SkipBinLookup: true})
		assertFaultCode(t, err, "SPEC_REVIEW_SKILL_INVALID")
	}
	_, err := BuildSandboxArgv(SandboxSpec{Seat: req.Seat, Repo: req.Repo, TmpHome: home, StagedTranscript: filepath.Join(home, "transcript"),
		StagedReviewerDoc: fallbackDoc, TmpOutDir: filepath.Dir(fallbackDoc), SkipBinLookup: true})
	assertFaultCode(t, err, "SANDBOX_PATHS")
}

func TestHerdrExecutorReviewerDocReadableRO(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap not installed on host")
	}
	home, parent, binDir := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("PATH", binDir+":/usr/bin:/bin")
	makeReviewerCatalog(t, filepath.Join(home, ".local/share/agent-catalog"))
	root := filepath.Join(parent, "catalog")
	doc := makeReviewerCatalog(t, root)
	alias := filepath.Join(home, "parent-alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(alias, "catalog")
	t.Setenv("AGENT_CATALOG_ROOT", override)
	if gotRoot, gotDoc, err := ResolveCatalogReviewerDoc(override); err != nil || gotRoot != root || gotDoc != doc {
		t.Fatalf("catalog resolution: root=%q doc=%q err=%v", gotRoot, gotDoc, err)
	}
	runner, err := filepath.Abs("../../../ops/bin/pi-runner")
	if err != nil {
		t.Fatal(err)
	}
	// Execute both real bwrap routes, substituting only the provider CLI. The
	// probe reads the path from the actual prompt and writes the verdict itself.
	probe := filepath.Join(binDir, "agy")
	const script = `#!/usr/bin/python3
import errno, json, os, sys
line = sys.argv[-1].splitlines()[0]
path = line.removeprefix("Read-only Stage 3 checklist: ")
with open(path) as f:
    assert f.read() == "verified checklist\n"
try:
    os.open(path, os.O_WRONLY)
except OSError as e:
    assert e.errno == errno.EROFS, e
else:
    raise AssertionError("writable checklist")
with open(os.environ["DF_SPEC_REVIEW_OUT"], "w") as f:
    json.dump({"status":"pass", "summary":"read-only"}, f)
`
	if err := os.WriteFile(probe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, seat := range []runtime.Seat{testSeats()[0], testSeats()[2]} {
		t.Run(seat.Provider, func(t *testing.T) {
			rpc := &mockHerdrRPC{onRun: func(params map[string]any) {
				argv := params["argv"].([]string)
				env := params["env"].(map[string]string)
				prompt := argv[len(argv)-1]
				if env["AGENT_CATALOG_ROOT"] != root || !strings.HasPrefix(prompt, "Read-only Stage 3 checklist: "+doc+"\n") || !strings.Contains(prompt, "MUST read") {
					t.Fatalf("unverified root or prompt: %q, %q", env["AGENT_CATALOG_ROOT"], prompt)
				}
				i := slices.Index(argv, doc)
				if i < 1 || (seat.Provider == "codex" && argv[i-1] != "--ro-bind-extra") || (seat.Provider == "agy" && (argv[i-1] != "--ro-bind" || argv[i+1] != doc)) {
					t.Fatalf("missing read-only checklist mount: %v", argv)
				}
				idx := slices.IndexFunc(argv, func(arg string) bool { return strings.HasSuffix(arg, "/prompt.txt") })
				if idx < 0 {
					t.Fatal("missing staged prompt")
				}
				if staged, err := os.ReadFile(argv[idx]); err != nil || string(staged) != prompt {
					t.Fatalf("prompt on disk differs from argv: %v", err)
				}
				cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
				cmd.Dir = params["cwd"].(string)
				cmd.Env = []string{"PATH=/usr/bin:/bin", "PI_BIN=" + probe}
				for k, v := range env {
					cmd.Env = append(cmd.Env, k+"="+v)
				}
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("sandbox checklist probe: %v\n%s", err, out)
				}
			}}
			executor := HerdrExecutor{RPC: rpc}
			out, _, err := executor.Execute(t.Context(), ExecuteRequest{Project: "df", SpaceID: "sp-test", CaseID: "A", RunID: "sr-1", Round: 1,
				Repo: t.TempDir(), Seat: seat, PiRunnerBin: runner, Prompt: "review", SessionRaw: []byte("{}\n")})
			if err != nil || out.Summary != "read-only" {
				t.Fatalf("missing probe verdict: %+v, %v", out, err)
			}
		})
	}
}

func TestBwrapMinimalMountIsolationRealOS(t *testing.T) {
	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap not installed on host")
	}

	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	stage := filepath.Join(root, "stage")
	outsideDir := filepath.Join(root, "host-outside")
	tmpHome := filepath.Join(stage, "home")
	tmpOut := filepath.Join(stage, "out")
	for _, d := range []string{repo, stage, outsideDir, tmpHome, tmpOut} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	specFile := filepath.Join(repo, "spec.md")
	if err := os.WriteFile(specFile, []byte("# Spec Content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(stage, "transcript_full.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"step_index":1}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	promptFile := filepath.Join(stage, "prompt.txt")
	if err := os.WriteFile(promptFile, []byte("blind prompt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	canaryHostFile := filepath.Join(outsideDir, "canary-host.txt")
	if err := os.WriteFile(canaryHostFile, []byte("OUTSIDE_SANDBOX_CANARY\n"), 0600); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(tmpOut, "verdict.json")

	argv, err := BuildSandboxArgv(SandboxSpec{
		Seat:             runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
		Repo:             repo,
		StagedTranscript: transcript,
		StagedPrompt:     promptFile,
		TmpHome:          tmpHome,
		TmpOutDir:        tmpOut,
		OutFile:          outFile,
		PromptText:       "review",
		BwrapBin:         bwrapPath,
		SkipBinLookup:    true,
	})
	if err != nil {
		t.Fatalf("BuildSandboxArgv failed: %v", err)
	}

	// Replace inner adapter command after "--" with a shell probe verifying OS isolation.
	sep := slices.Index(argv, "--")
	if sep < 0 {
		t.Fatalf("missing -- separator in bwrap argv: %v", argv)
	}
	probeScript := fmt.Sprintf(`set -eu
# 1. Host files outside mounts and full /etc must NOT be visible.
test ! -e %q
test ! -e /etc/shadow
# 2. Host canary env must be stripped by --clearenv.
test -z "${DF3_TEST_CANARY_ENV:-}"
# 3. HOME is isolated inside ephemeral /tmp/sandbox-home.
test "$HOME" = "/tmp/sandbox-home"
echo ephemeral > "$HOME/scratch.txt"
# 4. Repo is readable but strictly read-only.
grep -q "Spec Content" %q
if touch %q 2>/dev/null; then exit 11; fi
# 5. Staged transcript and prompt are readable but strictly read-only.
grep -q "step_index" %q
if sh -c 'echo x >> "$1"' _ %q 2>/dev/null; then exit 12; fi
grep -q "blind prompt" %q
if sh -c 'echo x >> "$1"' _ %q 2>/dev/null; then exit 13; fi
# 6. Staged out dir IS writable.
echo '{"status":"pass","summary":"ok"}' > %q
`, canaryHostFile, specFile, filepath.Join(repo, "evil.txt"), transcript, transcript, promptFile, promptFile, outFile)

	cmdArgs := append(slices.Clone(argv[1:sep+1]), "/bin/sh", "-c", probeScript)
	cmd := exec.Command(bwrapPath, cmdArgs...)
	cmd.Env = append(os.Environ(), "DF3_TEST_CANARY_ENV=must_be_cleared")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real bwrap isolation probe failed: %v\noutput:\n%s", err, string(out))
	}

	// Verify verdict was written to staged out dir and tmpHome on host received zero writeback.
	gotOut, err := os.ReadFile(outFile)
	if err != nil || !strings.Contains(string(gotOut), `"status":"pass"`) {
		t.Fatalf("expected verdict.json in tmpOut, err=%v got=%q", err, string(gotOut))
	}
	if _, err := os.Stat(filepath.Join(tmpHome, "scratch.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected zero host writeback to tmpHome, but scratch.txt appeared")
	}
}

func TestRound1ReviseDecideRound2PassAndAntiReset(t *testing.T) {
	f := setupFixture(t, "", "", "")

	// D-63: store dir inside /tmp fails closed when allowTempForTest=false.
	_, err := ValidateStoreDir("/tmp/df3-spec-reviews", false)
	assertFaultCode(t, err, "STORE_DIR_TMP")

	// Round 1: revise with F1 (User decision needed) and F2 (Author fix).
	execR1 := &stubExecutor{
		fn: func(_ context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
			if req.Seat.Family != "openai" {
				return ReviewOutput{Status: "pass", Summary: "No other blockers"}, req.RunID, nil
			}
			return ReviewOutput{
				Status:  "revise",
				Summary: "Two findings must be resolved before implementation",
				Findings: []book.SpecFinding{
					{ID: "F1", Category: "architecture", ResolutionMarker: "User decision needed", Status: "open"},
					{ID: "F2", Category: "clarity", ResolutionMarker: "Author fix", Status: "open"},
				},
			}, "SpecReview R1", nil
		},
	}
	res1, err := Run(context.Background(), f.baseConfig(execR1), Request{
		SpecPath:    f.specRel,
		PlanPath:    f.planRel,
		TicketsPath: f.tickRel,
		SessionID:   testSessionUUID,
		Write:       true,
	})
	if err != nil {
		t.Fatalf("Round 1 failed: %v", err)
	}
	if res1.SpecReview.ID != "SR1" || res1.Round != 1 || res1.SpecReview.Status != "revise" || res1.SpecReview.OpenFindings != 2 {
		t.Fatalf("unexpected Round 1 result: %+v", res1.SpecReview)
	}
	if res1.Run == nil || res1.Run.Role != "spec_review" || res1.Run.ManifestSHA256 != res1.ManifestSHA256 {
		t.Fatalf("expected atomic book.Run with Role=spec_review and ManifestSHA256, got %+v", res1.Run)
	}

	// Verify 0600 permanent report and immutable snapshots exist.
	round1Dir := filepath.Join(f.store, res1.CaseID, "r1", res1.Run.ID)
	if st, err := os.Stat(round1Dir); err != nil || st.Mode().Perm() != 0700 {
		t.Fatalf("expected private invocation directory, got %v, %v", st, err)
	}
	for _, name := range []string{"report.json", "spec.snapshot", "plan.snapshot", "tickets.snapshot"} {
		st, statErr := os.Stat(filepath.Join(round1Dir, name))
		if statErr != nil || st.Mode().Perm() != 0600 {
			t.Fatalf("expected 0600 artifact %s, err=%v stat=%v", name, statErr, st)
		}
	}

	// Open-case anti-reset: attempting fresh --case-id for same spec fails closed.
	_, err = Run(context.Background(), f.baseConfig(execR1), Request{
		SpecPath:  f.specRel,
		PlanPath:  f.planRel,
		CaseID:    "freshcase9999999",
		SessionID: testSessionUUID,
		Write:     false,
	})
	assertFaultCode(t, err, "SPEC_REVIEW_OPEN_CASE_EXISTS")

	// Chain broken: wrong --previous-id fails closed.
	_, err = Run(context.Background(), f.baseConfig(execR1), Request{
		SpecPath:   f.specRel,
		PlanPath:   f.planRel,
		PreviousID: "SR999",
		SessionID:  testSessionUUID,
		Write:      false,
	})
	assertFaultCode(t, err, "SPEC_REVIEW_CHAIN_BROKEN")

	// Round 2 negative: F1 fixed without owner decision -> OWNER_DECISION_REQUIRED.
	execNoDecision := &stubExecutor{
		fn: func(_ context.Context, _ ExecuteRequest) (ReviewOutput, string, error) {
			return ReviewOutput{
				Status:  "pass",
				Summary: "Claimed fixed without owner decision",
				Findings: []book.SpecFinding{
					{ID: "F1", Status: "fixed", EvidenceRef: "spec §2"},
					{ID: "F2", Status: "fixed", EvidenceRef: "spec §3"},
				},
			}, "SpecReview R2", nil
		},
	}
	_, err = Run(context.Background(), f.baseConfig(execNoDecision), Request{
		SpecPath:    f.specRel,
		PlanPath:    f.planRel,
		TicketsPath: f.tickRel,
		SessionID:   testSessionUUID,
		Write:       true,
	})
	assertFaultCode(t, err, "OWNER_DECISION_REQUIRED")

	// Record owner decision D1 for F1, then revoke it and verify OWNER_DECISION_REVOKED.
	var d1 book.Decision
	if err := f.book.Change(0, "owner", func(x *book.Tx) error {
		var rErr error
		d1, rErr = x.RecordOwnerDecision(book.Decision{
			Kind:       "spec_finding",
			Project:    f.project,
			CaseID:     res1.CaseID,
			Ref:        "F1",
			Outcome:    "selected_option",
			ChoiceText: "Use native hc RPC directly",
			Reason:     "CTO step 212 mandate",
			AuthSource: "cli_owner_key",
		})
		return rErr
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.book.Change(0, "owner", func(x *book.Tx) error {
		return x.RevokeOwnerDecision(d1.ID, "superseded")
	}); err != nil {
		t.Fatal(err)
	}
	execRevoked := &stubExecutor{
		fn: func(_ context.Context, _ ExecuteRequest) (ReviewOutput, string, error) {
			return ReviewOutput{
				Status:  "pass",
				Summary: "Using revoked decision",
				Findings: []book.SpecFinding{
					{ID: "F1", Status: "fixed", EvidenceRef: d1.ID},
					{ID: "F2", Status: "fixed", EvidenceRef: "spec §3"},
				},
			}, "SpecReview R2", nil
		},
	}
	_, err = Run(context.Background(), f.baseConfig(execRevoked), Request{
		SpecPath:    f.specRel,
		PlanPath:    f.planRel,
		TicketsPath: f.tickRel,
		SessionID:   testSessionUUID,
		Write:       true,
	})
	assertFaultCode(t, err, "OWNER_DECISION_REVOKED")

	// Record fresh active owner decision D2 for F1.
	var d2 book.Decision
	if err := f.book.Change(0, "owner", func(x *book.Tx) error {
		var rErr error
		d2, rErr = x.RecordOwnerDecision(book.Decision{
			Kind:       "spec_finding",
			Project:    f.project,
			CaseID:     res1.CaseID,
			Ref:        "F1",
			Outcome:    "selected_option",
			ChoiceText: "Use native hc RPC with keep --off before kill",
			Reason:     "Avoid hc-space exit 2",
			AuthSource: "cli_owner_key",
		})
		return rErr
	}); err != nil {
		t.Fatal(err)
	}

	// Round 2 negative: still_open finding with status "pass" -> SPEC_REVIEW_OPEN_FINDINGS.
	execStillOpenPass := &stubExecutor{
		fn: func(_ context.Context, _ ExecuteRequest) (ReviewOutput, string, error) {
			return ReviewOutput{
				Status:  "pass",
				Summary: "Invalid pass with still_open",
				Findings: []book.SpecFinding{
					{ID: "F1", Status: "fixed", EvidenceRef: d2.ID},
					{ID: "F2", Status: "still_open", EvidenceRef: "missing detail"},
				},
			}, "SpecReview R2", nil
		},
	}
	_, err = Run(context.Background(), f.baseConfig(execStillOpenPass), Request{
		SpecPath:    f.specRel,
		PlanPath:    f.planRel,
		TicketsPath: f.tickRel,
		SessionID:   testSessionUUID,
		Write:       true,
	})
	assertFaultCode(t, err, "SPEC_REVIEW_OPEN_FINDINGS")

	// Round 2 positive: verbatim owner decision D2 fed into reviewer prompt -> pass!
	execR2 := &stubExecutor{
		fn: func(_ context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
			if !strings.Contains(req.Prompt, d2.Outcome) || !strings.Contains(req.Prompt, d2.ChoiceText) || !strings.Contains(req.Prompt, d2.Reason) {
				return ReviewOutput{}, "", errors.New("missing verbatim owner decision in Stage 3 prompt")
			}
			return ReviewOutput{
				Status:  "pass",
				Summary: "All findings resolved and verified against owner decision",
				Findings: []book.SpecFinding{
					{ID: "F1", Category: "architecture", ResolutionMarker: "User decision needed", Status: "fixed", EvidenceRef: d2.ID},
					{ID: "F2", Category: "clarity", ResolutionMarker: "Author fix", Status: "fixed", EvidenceRef: "spec §2.3"},
				},
			}, "SpecReview R2", nil
		},
	}
	res2, err := Run(context.Background(), f.baseConfig(execR2), Request{
		SpecPath:    f.specRel,
		PlanPath:    f.planRel,
		TicketsPath: f.tickRel,
		PreviousID:  res1.SpecReview.ID,
		SessionID:   testSessionUUID,
		Write:       true,
	})
	if err != nil {
		t.Fatalf("Round 2 failed: %v", err)
	}
	if res2.SpecReview.ID != "SR2" || res2.Round != 2 || res2.PreviousID != "SR1" || res2.SpecReview.Status != "pass" || res2.SpecReview.OpenFindings != 0 {
		t.Fatalf("unexpected Round 2 result: %+v", res2.SpecReview)
	}
}

func TestCalibratedPromptAndVerdict(t *testing.T) {
	const doc = "/catalog/releases/r1/reviewer.md"
	for round := 1; round <= MaxSpecReviewRounds; round++ {
		plan := CasePlan{CaseID: "A", Round: round}
		prompt := BuildReviewPromptWithSkill(Packet{}, plan, nil, doc)
		for _, want := range []string{doc, "MUST read", "before issuing a verdict", "Agreed-decision violation", "Requirements conflict",
			"Ambiguous wording", "Requirements gap", "Unverifiable acceptance", "concrete counterexample", "Restore agreement",
			"User decision needed", "Verify fact", "Author fix", `P2 nits NEVER block status: "pass"`} {
			if !strings.Contains(prompt, want) {
				t.Errorf("R%d: missing %q in prompt", round, want)
			}
		}
		if strings.Contains(prompt, "delta-only") != (round >= 2) || strings.Contains(prompt, "new P0/P1") != (round >= 2) ||
			strings.Contains(prompt, "final convergence sign-off") != (round == MaxSpecReviewRounds) ||
			strings.Contains(prompt, "Round 5 is the final convergence sign-off") != (round == 5) ||
			strings.Contains(prompt, "there is no round 6.") != (round == 5) {
			t.Errorf("wrong R%d scope: %s", round, prompt)
		}
		plain := BuildReviewPrompt(Packet{}, plan, nil)
		if strings.Contains(prompt+plain, "$AGENT_CATALOG_ROOT") || strings.Contains(plain, "reviewer.md") {
			t.Error("advertised an unverified checklist")
		}
	}
	for _, id := range []string{"ROUND_CAP", "round_cap", " Round_Cap "} {
		_, err := ValidateFindings(book.State{}, "df", "A", nil, ReviewOutput{Status: "revise", Findings: []book.SpecFinding{{ID: id, Status: "open"}}}, 1)
		assertFaultCode(t, err, "FINDING_INVALID")
	}
	for _, status := range []string{"revise", "block"} {
		for _, findings := range [][]book.SpecFinding{nil, {{ID: "F", Status: "fixed"}}} {
			_, err := ValidateFindings(book.State{}, "df", "A", nil, ReviewOutput{Status: status, Findings: findings}, 1)
			assertFaultCode(t, err, "SPEC_REVIEW_NO_OPEN_FINDINGS")
		}
	}
}

func TestValidateFindingsSensitiveFields(t *testing.T) {
	mail := strings.Join([]string{"sample", "example.invalid"}, "@")
	for _, tc := range []struct {
		field string
		f     book.SpecFinding
	}{
		{"ID", book.SpecFinding{ID: mail}},
		{"category", book.SpecFinding{ID: "F", Category: mail}},
		{"resolution marker", book.SpecFinding{ID: "F", ResolutionMarker: mail}},
		{"evidence_ref", book.SpecFinding{ID: "F", EvidenceRef: mail}},
		{"evidence_ref", book.SpecFinding{ID: "F", EvidenceRef: "Bearer " + strings.Repeat("x", 12)}},
	} {
		tc.f.Status = "open"
		_, err := ValidateFindings(book.State{}, "df", "A", nil, ReviewOutput{Status: "revise", Findings: []book.SpecFinding{tc.f}}, 1)
		assertFaultCode(t, err, "FINDING_INVALID")
		if msg := err.Error(); !strings.Contains(msg, tc.field+" contains sensitive data") || !strings.Contains(msg, "redacted before retrying") ||
			strings.Contains(msg, "unsafe characters") || strings.Contains(msg, mail) || strings.Contains(msg, "Bearer") {
			t.Errorf("misleading or unredacted diagnostic: %s", msg)
		}
	}
	out := ReviewOutput{Status: "revise", Findings: []book.SpecFinding{{ID: "F", Status: "open", EvidenceRef: "bad\x00value"}}}
	_, err := ValidateFindings(book.State{}, "df", "A", nil, out, 1)
	assertFaultCode(t, err, "FINDING_INVALID")
	if !strings.Contains(err.Error(), "unsafe characters") {
		t.Errorf("non-sensitive validation changed: %v", err)
	}
}

func (f *testFixture) reviewRequest(caseID string) Request {
	return Request{SpecPath: f.specRel, PlanPath: f.planRel, SessionID: testSessionUUID, CaseID: caseID, Write: true}
}

func (f *testFixture) decideForA(t *testing.T, ref, outcome string, expires int64) book.Decision {
	t.Helper()
	var d book.Decision
	if err := f.book.Change(f.nowMs, "owner", func(x *book.Tx) error {
		var err error
		d, err = x.RecordOwnerDecision(book.Decision{Project: f.project, CaseID: "A", Kind: "spec_finding", Ref: ref,
			Outcome: outcome, ChoiceText: "option B", Reason: "review handoff", AuthSource: "cli_owner_key", ExpiresAt: expires})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.nowMs = d.At
	return d
}

func (f *testFixture) revokeReviewDecision(t *testing.T, d book.Decision) {
	t.Helper()
	if err := f.book.Change(f.nowMs, "revoke", func(x *book.Tx) error {
		f.nowMs = x.At
		return x.RevokeOwnerDecision(d.ID, "superseded")
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRoundCapHandoffAndColdReplay(t *testing.T) {
	for _, after := range []string{"expire", "revoke"} {
		t.Run(after, func(t *testing.T) {
			f := setupFixture(t, "", "", "")
			executor := &stubExecutor{fn: func(_ context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
				if req.Round == 1 && req.Seat.Family != "openai" {
					return ReviewOutput{Status: "pass", Summary: "No other blockers"}, req.RunID, nil
				}
				finding := book.SpecFinding{ID: "F", Status: "open", ResolutionMarker: "User decision needed"}
				if req.Round > 1 {
					finding.Status, finding.EvidenceRef = "still_open", "spec section 2"
				}
				status := "revise"
				if req.CaseID == "B" {
					finding.ResolutionMarker = "Author fix"
					if req.Round == 2 {
						status, finding.Status = "pass", "fixed"
					}
				}
				return ReviewOutput{Status: status, Summary: "review", Findings: []book.SpecFinding{finding}}, "tab", nil
			}}
			cfg := f.baseConfig(executor)
			commit := func(caseID string, round int, status string) book.SpecReview {
				t.Helper()
				res, err := Run(t.Context(), cfg, f.reviewRequest(caseID))
				if err != nil || res.Round != round || res.SpecReview.Status != status {
					t.Fatalf("%s R%d: %+v, %v", caseID, round, res.SpecReview, err)
				}
				f.nowMs = res.SpecReview.At
				return res.SpecReview
			}
			deny := func(caseID, code string) {
				t.Helper()
				before := executor.callCount
				_, err := Run(t.Context(), cfg, f.reviewRequest(caseID))
				assertFaultCode(t, err, code)
				for _, want := range []string{"Observatory (:7313)", "Herdr Book", "round-cap reset button", "dfc decide --write --project " + f.project, "--kind spec_finding --case-id A --ref ROUND_CAP --outcome approved --reason"} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("missing %q in %v", want, err)
					}
				}
				if executor.callCount != before {
					t.Fatalf("launched reviewer despite %s", code)
				}
				err = f.book.Change(f.nowMs, "denied", func(x *book.Tx) error {
					sr := book.SpecReview{Project: f.project, SpecPath: f.specRel, CaseID: caseID, Round: 1, Status: "pass"}
					if caseID == "A" {
						sr.Round, sr.PreviousID = 6, "SR5"
					}
					_, err := x.RecordSpecReview(sr)
					return err
				})
				if !errors.Is(err, book.ErrDenied) {
					t.Fatalf("Book did not enforce %s: %v", code, err)
				}
			}
			for r := 1; r <= 5; r++ {
				commit("A", r, "revise")
			}
			const blocked = "SPEC_REVIEW_OPEN_CASE_EXISTS"
			deny("A", "SPEC_REVIEW_ROUND_CAP")
			deny("B", blocked)
			unresolved := f.decideForA(t, book.RoundCapResetRef, "approved", 0)
			deny("B", blocked) // Cannot silently drop the product decision.
			f.revokeReviewDecision(t, unresolved)
			choice := f.decideForA(t, "F", "selected_option", 0)
			deny("B", blocked) // No active reset.
			for _, outcome := range []string{"rejected", "selected_option", "approved"} {
				d := f.decideForA(t, book.RoundCapResetRef, outcome, 0)
				if outcome != "approved" {
					deny("B", blocked)
				}
				f.revokeReviewDecision(t, d)
				deny("B", blocked)
			}
			expired := f.decideForA(t, book.RoundCapResetRef, "approved", f.nowMs+10)
			f.nowMs = expired.ExpiresAt
			deny("B", blocked)
			reset := f.decideForA(t, book.RoundCapResetRef, "approved", f.nowMs+600_000)
			deny("A", "SPEC_REVIEW_ROUND_CAP")
			first := commit("B", 1, "revise")
			if after == "revoke" {
				f.revokeReviewDecision(t, reset)
				f.revokeReviewDecision(t, choice)
			} else {
				f.nowMs = reset.ExpiresAt
				if err := f.book.Change(f.nowMs, "advance", func(x *book.Tx) error {
					x.Put(book.Signal{ID: "clock", At: x.At})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			last := commit("B", 2, "pass")
			f.book.Close()
			cold, err := book.OpenExisting(filepath.Join(filepath.Dir(f.repo), "book", "book.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer cold.Close()
			s, err := cold.View(0)
			if err != nil || len(s.SpecReviews) != 7 || len(s.Runs) != 14 || s.SpecReviews[last.ID].PreviousID != first.ID || s.SpecReviews[last.ID].Status != "pass" {
				t.Fatalf("cold replay: %d reviews, %d runs, err=%v", len(s.SpecReviews), len(s.Runs), err)
			}
			if book.HasApprovedRoundCapReset(s, f.project, "A", s.SpecReviews["SR5"], last.At) {
				t.Fatal("control: reset still active after B R1")
			}
			if plan, err := ResolveCaseRoundAt(s, f.project, f.specRel, "B", last.ID, last.At); err != nil || plan.Round != 3 {
				t.Fatalf("B R3 continuation after replay: %+v, %v", plan, err)
			}
		})
	}
}

func TestReverseOrderCannotSupersedeCappedCase(t *testing.T) {
	for _, approved := range []bool{false, true} {
		t.Run(fmt.Sprintf("preapproved=%v", approved), func(t *testing.T) {
			f := setupFixture(t, "", "", "")
			if approved {
				f.decideForA(t, "F", "approved", 0)
				f.decideForA(t, book.RoundCapResetRef, "approved", 0)
			}
			// Same timestamp: numeric SR order must still disqualify the old B R1.
			if err := f.book.Change(0, "reverse", func(x *book.Tx) error {
				if _, err := x.RecordSpecReview(book.SpecReview{Project: f.project, SpecPath: f.specRel, CaseID: "B", Round: 1, Status: "pass"}); err != nil {
					return err
				}
				prev := ""
				for round := 1; round <= MaxSpecReviewRounds; round++ {
					sr, err := x.RecordSpecReview(book.SpecReview{Project: f.project, SpecPath: f.specRel, CaseID: "A", Round: round,
						PreviousID: prev, Status: "revise", Findings: []book.SpecFinding{{ID: "F", Status: "open", ResolutionMarker: "User decision needed"}}})
					if err != nil {
						return err
					}
					prev = sr.ID
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			s, err := f.book.View(0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ResolveCaseRound(s, f.project, f.specRel, "B", "SR1")
			assertFaultCode(t, err, "SPEC_REVIEW_OPEN_CASE_EXISTS")
			err = f.book.Change(0, "continue", func(x *book.Tx) error {
				_, err := x.RecordSpecReview(book.SpecReview{Project: f.project, SpecPath: f.specRel, CaseID: "B", Round: 2, PreviousID: "SR1", Status: "pass"})
				return err
			})
			if !errors.Is(err, book.ErrDenied) {
				t.Fatalf("old B R1 allowed B R2: %v", err)
			}
		})
	}
}

func TestRunRechecksCapAndResetInTransaction(t *testing.T) {
	for _, tc := range []struct{ caseID, code string }{{"A", "SPEC_REVIEW_ROUND_CAP"}, {"B", "SPEC_REVIEW_OPEN_CASE_EXISTS"}} {
		t.Run(tc.code, func(t *testing.T) {
			f := setupFixture(t, "", "", "")
			advance := func(round int) {
				t.Helper()
				if err := f.book.Change(0, "advance", func(x *book.Tx) error {
					sr := book.SpecReview{Project: f.project, SpecPath: f.specRel, CaseID: "A", Round: round, Status: "pass"}
					if round > 1 {
						sr.PreviousID = fmt.Sprintf("SR%d", round-1)
					}
					if round == MaxSpecReviewRounds {
						sr.Status, sr.Findings = "revise", []book.SpecFinding{{ID: "F", Status: "open"}}
					}
					_, err := x.RecordSpecReview(sr)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			for round := 1; round < MaxSpecReviewRounds; round++ {
				advance(round)
			}
			if tc.caseID == "B" {
				advance(MaxSpecReviewRounds)
			}
			reset := f.decideForA(t, book.RoundCapResetRef, "approved", 0)
			executor := &stubExecutor{fn: func(context.Context, ExecuteRequest) (ReviewOutput, string, error) {
				if tc.caseID == "A" {
					advance(MaxSpecReviewRounds) // Concurrent final round: no extension even with approval.
				} else {
					f.revokeReviewDecision(t, reset) // After launch but before B R1 commits.
				}
				return ReviewOutput{Status: "pass", Summary: "late"}, "tab", nil
			}}
			cfg := f.baseConfig(executor)
			cfg.Seats = cfg.Seats[:1] // one concurrent Book mutation
			_, err := Run(t.Context(), cfg, f.reviewRequest(tc.caseID))
			assertFaultCode(t, err, tc.code)
			s, err := f.book.View(0)
			if err != nil || executor.callCount != 1 || len(s.Runs) != 0 || len(s.SpecReviews) != MaxSpecReviewRounds {
				t.Fatalf("non-atomic rejection: runs=%d reviews=%d err=%v", len(s.Runs), len(s.SpecReviews), err)
			}
		})
	}
}

func panelPass(_ context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
	return ReviewOutput{Status: "pass", Summary: "All clear"}, req.RunID, nil
}

func TestPanelSizePolicy(t *testing.T) {
	for _, profile := range []string{book.ProfileQuick, book.ProfileFeature, book.ProfileHardened, book.ProfileResearch} {
		t.Run(profile, func(t *testing.T) {
			f := setupFixture(t, fmt.Sprintf(`{"profile":%q}`, profile), "", "")
			executor := &stubExecutor{fn: panelPass}
			cfg := f.baseConfig(executor)
			req := f.reviewRequest("A")
			req.Write = false
			for _, n := range []int{-1, 0, 1, 2, 3} {
				req.PanelSize = n
				res, err := Run(t.Context(), cfg, req)
				if n < 0 || n > 2 || n == 1 && profile != book.ProfileQuick {
					assertFaultCode(t, err, "SPEC_REVIEW_PANEL_INVALID")
					continue
				}
				want := n
				if want == 0 {
					want = 2
				}
				if err != nil || !res.DryRun || res.PanelDegraded || res.PanelSize != want || len(res.SelectedSeats) != want ||
					res.SelectedSeat != res.SelectedSeats[0] || len(res.Runs) != want || res.Run != nil || res.Runs[0].ID != "" {
					t.Fatalf("--panel %d: %+v err=%v", n, res, err)
				}
			}
			if executor.callCount != 0 {
				t.Fatal("dry run launched a seat")
			}
			req.Write, req.PanelSize = true, 1
			degraded := profile != book.ProfileQuick
			if degraded {
				req.PanelSize = 2
				cfg.Quota = map[string]int{"codex/gpt-6.3-astra": 10, "pi/deepseek-v4.1-flash": 4, "agy/gemini-4-neon": 90}
			}
			res, err := Run(t.Context(), cfg, req)
			if err != nil || res.PanelDegraded != degraded || res.SpecReview.PanelDegraded != degraded || res.PanelSize != 1 ||
				res.SpecReview.PanelSize != 1 || len(res.SpecReview.Members) != 1 || len(res.Runs) != 1 || executor.callCount != 1 {
				t.Fatalf("single reviewer: %+v err=%v", res, err)
			}
		})
	}
}

func TestPanelFallbackAndIndependence(t *testing.T) {
	seats := append(testSeats(), runtime.Seat{Provider: "pi", Family: "openai", Model: "gpt-6.3-astra"})
	quota := fullQuota()
	quota["pi/gpt-6.3-astra"] = 90
	roles := map[string][]string{"spec_review": {"codex", "pi/gpt-6.3-astra"}, "arbiter": {"pi/deepseek-v4.1-flash", "agy"}}
	got, degraded, err := SelectPanelSeats(seats, roles, quota, []string{"google"}, false, 2)
	if err != nil || degraded || len(got) != 2 || got[0].Family != "openai" || got[1].Family != "deepseek" {
		t.Fatalf("second seat must use an independent arbiter: %+v, %v", got, err)
	}
	got, degraded, err = SelectPanelSeats(seats, roles, quota, nil, true, 2)
	if err != nil || degraded || len(got) != 2 || got[0].Family != "deepseek" || got[1].Family != "google" {
		t.Fatalf("audit exclusions must cover both seats: %+v, %v", got, err)
	}
	delete(roles, "arbiter")
	got, degraded, err = SelectPanelSeats(seats, roles, quota, nil, false, 2)
	if err != nil || !degraded || len(got) != 1 {
		t.Fatalf("two providers of one family must degrade: %+v, %v", got, err)
	}
	_, _, err = SelectPanelSeats(seats, roles, quota, nil, true, 2)
	assertFaultCode(t, err, "QUOTA_EMPTY")
}

func TestConcurrentPanelProvenanceAndConvergence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_CATALOG_ROOT", "")
	f := setupFixture(t, "", "", "")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	entered := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	var stages [2]string
	defects := []book.SpecFinding{
		{ID: "F1", Category: "Requirements conflict", ResolutionMarker: "User decision needed", Status: "open", EvidenceRef: "spec section 1"},
		{ID: "F1", Category: "Requirements gap", ResolutionMarker: "Author fix", Status: "open", EvidenceRef: "plan ticket 2"},
	}
	executor := &stubExecutor{fn: func(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
		i, status := 0, "revise"
		if req.Seat.Family == "deepseek" {
			i, status = 1, "block"
		}
		rpc := &mockHerdrRPC{writeFile: true, verdictOut: ReviewOutput{Status: status, Summary: req.Seat.Model, Findings: []book.SpecFinding{defects[i]}}}
		rpc.onRun = func(params map[string]any) {
			argv := params["argv"].([]string)
			if !slices.Contains(argv, "bwrap-ro") || params["labels"].(map[string]string)["df.run"] != req.RunID {
				t.Errorf("incorrect sandbox or run binding for %s", req.RunID)
			}
			stages[i] = params["env"].(map[string]string)["DF_SPEC_REVIEW_OUT"]
			close(entered[i])
			select {
			case <-entered[1-i]: // a sequential launch cannot cross this barrier
			case <-ctx.Done():
				t.Error("other seat never reached terminal.run")
			}
		}
		return (HerdrExecutor{RPC: rpc, SkipBinLookup: true}).Execute(ctx, req)
	}}
	cfg := f.baseConfig(executor)
	cfg.Machine, cfg.TerminalMachines = "default", map[string]string{"pi": "second"}
	res, err := Run(ctx, cfg, f.reviewRequest("A"))
	if err != nil {
		t.Fatal(err)
	}
	sr := res.SpecReview
	if res.PanelSize != 2 || res.PanelDegraded || len(res.Runs) != 2 || res.Run == nil || *res.Run != res.Runs[0] ||
		res.SelectedSeat != res.SelectedSeats[0] || sr.RunID != res.Run.ID || sr.PanelSize != 2 || len(sr.Members) != 2 ||
		sr.Status != "block" || sr.OpenFindings != 2 || len(sr.Findings) != 2 || stages[0] == stages[1] || res.Runs[0].Tab == res.Runs[1].Tab {
		t.Fatalf("incomplete panel: %+v", res)
	}
	state, err := f.book.View(0)
	if err != nil || len(state.Runs) != 2 || len(state.SpecReviews) != 1 || state.Seq != 2 {
		t.Fatalf("panel not in one Book event: runs=%d reviews=%d seq=%d err=%v", len(state.Runs), len(state.SpecReviews), state.Seq, err)
	}
	for i, run := range res.Runs {
		m, got := sr.Members[i], sr.Findings[i]
		runPattern := regexp.MustCompile(fmt.Sprintf(`^sr-A-r1-s%d-[a-f0-9]{12}$`, i+1))
		if !runPattern.MatchString(run.ID) || state.Runs[run.ID] != run || run.Role != "spec_review" || run.ManifestSHA256 != sr.ManifestSHA256 ||
			run.Family != []string{"openai", "deepseek"}[i] || run.Machine != []string{"default", "second"}[i] || !strings.Contains(run.Tab, run.ID) ||
			m.RunID != run.ID || m.Family != run.Family || m.Status != []string{"revise", "block"}[i] || m.OpenFindings != 1 || m.Summary != run.Model {
			t.Fatalf("seat %d receipt: %+v, %+v", i, m, run)
		}
		want := defects[i]
		if got.ID != fmt.Sprintf("F1-s%d", i+1) || got.Category != want.Category || got.ResolutionMarker != want.ResolutionMarker || got.EvidenceRef != want.EvidenceRef ||
			!slices.Equal(got.RunIDs, []string{run.ID}) || !slices.Equal(got.FoundBy, []string{run.Family + "/" + run.Model}) {
			t.Fatalf("defect collapsed or misattributed: %+v", got)
		}
	}
	raw, err := os.ReadFile(filepath.Join(f.store, sr.ReportRelPath))
	if err != nil || sha256Hex(raw) != sr.ReportSHA256 {
		t.Fatalf("report hash mismatch: %v", err)
	}
	var report struct {
		Size     int                     `json:"panel_size"`
		Degraded *bool                   `json:"panel_degraded"`
		Members  []book.SpecReviewMember `json:"members"`
		Findings []struct {
			FoundBy []string `json:"found_by"`
			RunIDs  []string `json:"run_ids"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(raw, &report); err != nil || report.Size != 2 || report.Degraded == nil || *report.Degraded ||
		!slices.Equal(report.Members, sr.Members) || len(report.Findings) != 2 || !slices.Equal(report.Findings[1].RunIDs, sr.Findings[1].RunIDs) ||
		!slices.Equal(report.Findings[0].FoundBy, sr.Findings[0].FoundBy) {
		t.Fatalf("missing report provenance: %+v, %v", report, err)
	}

	// Now both IDs are canonical. One seat still objects, and the other
	// cites an owner decision. Preserve both notes and only count one open ID.
	d := f.decideForA(t, "F1-s1", "approved", 0)
	cfg.Executor = &stubExecutor{fn: func(_ context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
		for _, defect := range sr.Findings {
			if !strings.Contains(req.Prompt, "ID="+defect.ID) || !strings.Contains(req.Prompt, defect.EvidenceRef) {
				return ReviewOutput{}, "", errors.New("next round lost the disambiguated ID or evidence")
			}
		}
		status, first, second, marker := "pass", "dismissed", "fixed", "Author fix"
		if req.Seat.Family == "deepseek" {
			status, first, second, marker = "revise", "fixed", "still_open", "User decision needed"
		}
		return ReviewOutput{Status: status, Summary: "updated", Findings: []book.SpecFinding{
			{ID: "F1-s2", Status: second, ResolutionMarker: marker, EvidenceRef: "see plan"},
			{ID: "F1-s1", Status: first, EvidenceRef: d.ID + ": " + strings.Repeat("界", 3000)},
		}}, req.RunID, nil
	}}
	r2, err := Run(ctx, cfg, f.reviewRequest("A"))
	if err != nil || r2.SpecReview.Status != "revise" || r2.SpecReview.OpenFindings != 1 || len(r2.SpecReview.Findings) != 2 {
		t.Fatalf("round 2: %+v err=%v", r2.SpecReview, err)
	}
	closed, open := r2.SpecReview.Findings[0], r2.SpecReview.Findings[1]
	if closed.ID != "F1-s1" || closed.Status != "fixed" || closed.ResolutionMarker != "User decision needed" || extractDecisionRef(closed.EvidenceRef) != d.ID ||
		len([]rune(closed.EvidenceRef)) > 4096 || !book.Clean(closed.EvidenceRef) || open.ID != "F1-s2" || open.Status != "still_open" || open.ResolutionMarker != "User decision needed" {
		t.Fatalf("incorrect prior merge: %+v, %+v", closed, open)
	}
	for _, finding := range r2.SpecReview.Findings {
		if !slices.Equal(finding.RunIDs, []string{r2.Runs[0].ID, r2.Runs[1].ID}) || len(finding.FoundBy) != 2 {
			t.Fatalf("missing current votes: %+v", finding)
		}
		for i, run := range r2.Runs {
			if finding.FoundBy[i] != run.Family+"/"+run.Model || !strings.Contains(finding.EvidenceRef, "["+finding.FoundBy[i]+"]") {
				t.Fatalf("missing tagged note for %s", run.ID)
			}
		}
	}
}

func TestPanelReservesFindingIDsBeforeRenaming(t *testing.T) {
	runs := []book.Run{{ID: "one", Family: "a", Model: "m"}, {ID: "two", Family: "b", Model: "m"}}
	plan := CasePlan{Prev: &book.SpecReview{Findings: []book.SpecFinding{{ID: "X-s2", Status: "open"}}}}
	outputs := []ReviewOutput{
		{Status: "revise", Summary: "one", Findings: []book.SpecFinding{{ID: "X", Status: "open"}, {ID: "X-s2", Status: "open", EvidenceRef: "not fixed"}}},
		{Status: "revise", Summary: "two", Findings: []book.SpecFinding{{ID: "X", Status: "open"}, {ID: "X-s1", Status: "open"}, {ID: "X-s1-p1", Status: "open"}, {ID: "X-s2", Status: "dismissed", EvidenceRef: "disagree"}}},
	}
	got, err := AggregatePanelOutputs(book.State{}, "df", plan, runs, outputs, 1)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, finding := range got.Findings {
		ids = append(ids, finding.ID)
	}
	if !slices.Equal(ids, []string{"X-s2", "X-s1-p2", "X-s2-p1", "X-s1", "X-s1-p1"}) || got.OpenFindings != 5 || got.Findings[0].Status != "still_open" {
		t.Fatalf("collision: %+v", got)
	}
}

func TestPanelFailureCancelsSibling(t *testing.T) {
	for _, code := range []string{"HERDR_INSPECT", "SPEC_REVIEW_TIMEOUT", "SPEC_REVIEW_OUTPUT", "SPEC_REVIEW_OPEN_FINDINGS"} {
		t.Run(code, func(t *testing.T) {
			f := setupFixture(t, "", "", "")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			started, stopped := make(chan struct{}), make(chan struct{})
			executor := &stubExecutor{fn: func(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
				if req.Seat.Family == "openai" {
					close(started)
					<-ctx.Done()
					close(stopped)
					return ReviewOutput{}, "", ctx.Err()
				}
				select {
				case <-started:
				case <-ctx.Done():
					return ReviewOutput{}, "", ctx.Err()
				}
				switch code {
				case "SPEC_REVIEW_OUTPUT":
					out, err := ParseReviewOutput([]byte(`{"status":"pass","summary":"ok","findings":[{"ID":"F","Status":"fixed","RunIDs":["fake"]}]}`))
					return out, "", err
				case "SPEC_REVIEW_OPEN_FINDINGS":
					return ReviewOutput{Status: "pass", Summary: "invalid", Findings: []book.SpecFinding{{ID: "F", Status: "open"}}}, "", nil
				default:
					return ReviewOutput{}, "", fault.New(code, "seat two failed")
				}
			}}
			res, err := Run(ctx, f.baseConfig(executor), f.reviewRequest("A"))
			assertFaultCode(t, err, code)
			select {
			case <-stopped:
			default:
				t.Fatal("controller did not wait for sibling cleanup")
			}
			s, err := f.book.View(0)
			if ctx.Err() != nil || err != nil || len(s.Runs) != 2 || len(s.SpecReviews) != 0 || s.Seq != 2 ||
				res.Run == nil || len(res.Runs) != 2 || *res.Run != res.Runs[0] || res.SpecReview.ID != "" {
				t.Fatalf("failed panel must record both executions but no round: ctx=%v runs=%d reviews=%d err=%v", ctx.Err(), len(s.Runs), len(s.SpecReviews), err)
			}
			for _, r := range res.Runs {
				if s.Runs[r.ID] != r || r.End == 0 || r.Status == "ok" || r.TokensKnown || r.CostKnown {
					t.Fatalf("failed execution lost, accepted, or incorrectly measured: %+v", r)
				}
			}
		})
	}
}

func TestPanelRechecksMinorityDecisionAtCommit(t *testing.T) {
	f := setupFixture(t, "", "", "")
	if err := f.book.Change(0, "legacy", func(x *book.Tx) error {
		f.nowMs = x.At
		_, err := x.RecordSpecReview(book.SpecReview{CaseID: "A", Project: f.project, SpecPath: f.specRel, Round: 1, Status: "revise",
			Findings: []book.SpecFinding{{ID: "F", Status: "open", ResolutionMarker: "User decision needed"}}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	d := f.decideForA(t, "F", "approved", f.nowMs+600_000)
	executor := &stubExecutor{fn: func(_ context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
		if req.Seat.Family == "openai" {
			return ReviewOutput{Status: "pass", Summary: "closed", Findings: []book.SpecFinding{{ID: "F", Status: "fixed", EvidenceRef: d.ID}}}, req.RunID, nil
		}
		// The vote was valid at the injected review clock, but is expired by
		// x.At. Validating just the still_open aggregate would miss this.
		err := f.book.Change(d.ExpiresAt, "advance", func(x *book.Tx) error {
			x.Put(book.Signal{ID: "clock", At: x.At})
			return nil
		})
		return ReviewOutput{Status: "revise", Summary: "not fixed", Findings: []book.SpecFinding{{ID: "F", Status: "still_open", EvidenceRef: "missing detail"}}}, req.RunID, err
	}}
	_, err := Run(t.Context(), f.baseConfig(executor), f.reviewRequest("A"))
	assertFaultCode(t, err, "OWNER_DECISION_EXPIRED")
	if s, err := f.book.View(0); err != nil || len(s.Runs) != 0 || len(s.SpecReviews) != 1 {
		t.Fatalf("partial panel commit: %v", err)
	}
}

func TestPanelRejectsChangedManifest(t *testing.T) {
	f := setupFixture(t, "", "", "")
	executor := &stubExecutor{fn: func(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
		if req.Seat.Family == "deepseek" {
			if err := os.WriteFile(filepath.Join(f.repo, f.specRel), []byte("modified"), 0600); err != nil {
				return ReviewOutput{}, "", err
			}
		}
		return panelPass(ctx, req)
	}}
	_, err := Run(t.Context(), f.baseConfig(executor), f.reviewRequest("A"))
	assertFaultCode(t, err, "REPO_MUTATED")
	if s, err := f.book.View(0); err != nil || len(s.SpecReviews) != 0 || len(s.Runs) != 0 {
		t.Fatalf("mutated manifest committed: %v", err)
	}
}

func TestConcurrentSameRoundFailsClosed(t *testing.T) {
	f := setupFixture(t, "", "", "")

	// Hold one real controller at execution until its competitor has published.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started, release := make(chan struct{}, 2), make(chan struct{})
	slow := &stubExecutor{fn: func(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
		started <- struct{}{}
		select {
		case <-release:
			return ReviewOutput{Status: "pass", Summary: "late writer"}, req.RunID, nil
		case <-ctx.Done():
			return ReviewOutput{}, "", ctx.Err()
		}
	}}
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, f.baseConfig(slow), f.reviewRequest("A"))
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("late writer exited before the race: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	winner, err := Run(ctx, f.baseConfig(&stubExecutor{fn: panelPass}), f.reviewRequest("A"))
	close(release)
	lateErr := <-done
	if err != nil {
		t.Fatal(err)
	}
	assertFaultCode(t, lateErr, "SPEC_REVIEW_CONCURRENT_ROUND")
	s, err := f.book.View(0)
	if err != nil || len(s.Runs) != 2 || len(s.SpecReviews) != 1 {
		t.Fatalf("partial commit: runs=%d reviews=%d err=%v", len(s.Runs), len(s.SpecReviews), err)
	}
	sr := s.SpecReviews[winner.SpecReview.ID]
	if sr.ReportSHA256 != winner.SpecReview.ReportSHA256 || sr.RunID != winner.Run.ID {
		t.Fatalf("winner changed: %+v", sr)
	}
	if _, err := ResolveReviewBundle([]string{f.store}, true, sr.ReportRelPath, sr.ReportSHA256, sr.SpecSHA256, sr.PlanSHA256, sr.TicketsSHA256); err != nil {
		t.Fatalf("loser overwrote winning report or snapshots: %v", err)
	}
}

func TestCLISpecReviewFleetAndRepoMismatch(t *testing.T) {
	f := setupFixture(t, "", "", "")

	// Build df3 binary into temp dir so cmd/df3/spec_review.go is exercised end-to-end.
	bin := filepath.Join(t.TempDir(), "dfc")
	v3Root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", bin, "./cmd/df3")
	build.Dir = v3Root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/df3 failed: %v\n%s", err, string(out))
	}

	bookPath := filepath.Join(filepath.Dir(f.repo), "book", "book.db")
	quotaFile := filepath.Join(t.TempDir(), "quota.json")
	writeCap := func(pct int) {
		t.Helper()
		raw := fmt.Appendf(nil, `{"at":%d,"remaining":{"codex/gpt-6.3-astra":%d,"devin/swe-2.1":95}}`, time.Now().UnixMilli(), pct)
		if err := os.WriteFile(quotaFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeCap(99)

	fleetPath := filepath.Join(t.TempDir(), "fleet.yaml")
	fleetYAML := fmt.Sprintf(`slots: 2
memory_per_slot_mib: 512
projects:
  - project: %s
    repo: %s
    home: %s
    space: %s
    quotafile: %s
    seats:
      - provider: codex
        family: openai
        model: gpt-6.3-astra
      - provider: devin
        family: devin
        model: swe-2.1
      - provider: agy
        family: google
        model: gemini-4-neon
`, f.project, f.repo, filepath.Dir(f.brain), f.spaceID, quotaFile)

	// 1. Non-0600 fleet YAML fails closed with POLICY_MODE.
	if err := os.WriteFile(fleetPath, []byte(fleetYAML), 0644); err != nil {
		t.Fatal(err)
	}
	cmdBadPerm := exec.Command(bin, "spec-review",
		"--book", bookPath,
		"--fleet", fleetPath,
		"--project", f.project,
		"--spec", f.specRel,
		"--plan", f.planRel,
		"--session-id", testSessionUUID,
		"--session-log", f.logPath,
	)
	outBadPerm, err := cmdBadPerm.CombinedOutput()
	if err == nil || !strings.Contains(string(outBadPerm), "POLICY_MODE") {
		t.Fatalf("expected POLICY_MODE for 0644 fleet YAML, err=%v out=%s", err, string(outBadPerm))
	}

	// Fix permissions to 0600.
	if err := os.Chmod(fleetPath, 0600); err != nil {
		t.Fatal(err)
	}

	// 2. Untrusted --repo override fails closed with REPO_MISMATCH.
	otherRepo := t.TempDir()
	cmdRepoMismatch := exec.Command(bin, "spec-review",
		"--book", bookPath,
		"--fleet", fleetPath,
		"--project", f.project,
		"--repo", otherRepo,
		"--spec", f.specRel,
		"--plan", f.planRel,
		"--session-id", testSessionUUID,
		"--session-log", f.logPath,
	)
	outRepo, err := cmdRepoMismatch.CombinedOutput()
	if err == nil || !strings.Contains(string(outRepo), "REPO_MISMATCH") {
		t.Fatalf("expected REPO_MISMATCH for mismatched --repo, err=%v out=%s", err, string(outRepo))
	}

	// 3. Valid dry-run with enrolled 0600 fleet YAML and matching --repo succeeds and emits JSON.
	// Stage canonical brain under enrolled home/.gemini/antigravity-cli/brain so default trusted roots match.
	homeBrain := filepath.Join(filepath.Dir(f.brain), ".gemini", "antigravity-cli", "brain", testSessionUUID, ".system_generated", "logs")
	if err := os.MkdirAll(homeBrain, 0700); err != nil {
		t.Fatal(err)
	}
	rawLog, err := os.ReadFile(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeBrain, "transcript_full.jsonl"), rawLog, 0600); err != nil {
		t.Fatal(err)
	}
	cmdDry := exec.Command(bin, "spec-review",
		"--book", bookPath,
		"--fleet", fleetPath,
		"--project", f.project,
		"--repo", f.repo,
		"--spec", f.specRel,
		"--plan", f.planRel,
		"--tickets", f.tickRel,
		"--session-id", testSessionUUID,
		"--json",
	)
	wantDenied := func() {
		t.Helper()
		if out, err := exec.Command(bin, cmdDry.Args[1:]...).CombinedOutput(); err == nil || !strings.Contains(string(out), "QUOTA_EMPTY") {
			t.Fatalf("unsigned capacity or wrong denial: %s err=%v", out, err)
		}
	}
	wantDenied() // A fresh unsigned file alone is never capacity.
	store, err := telemetry.OpenStore(filepath.Join(filepath.Dir(bookPath), "telemetry.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceQuota(t.Context(), map[runtime.Seat]telemetry.QuotaObservation{
		testSeats()[0]: {AtMs: time.Now().UnixMilli(), Remaining: new(85)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	writeCap(0)
	wantDenied() // The enrolled file can still veto a signed positive.
	writeCap(99)
	outDry, err := cmdDry.CombinedOutput()
	if err != nil {
		t.Fatalf("expected CLI dry-run to succeed, err=%v out=%s", err, string(outDry))
	}
	if state, err := f.book.View(0); err != nil || state.Seq != 1 || len(state.Signals) != 0 {
		t.Fatalf("quota refresh or dry run changed Book: seq=%d signals=%d err=%v", state.Seq, len(state.Signals), err)
	}
	var parsed Result
	if err := json.Unmarshal(outDry, &parsed); err != nil {
		t.Fatalf("failed to decode CLI JSON output: %v\n%s", err, string(outDry))
	}
	if !parsed.DryRun || parsed.Round != 1 || parsed.SelectedSeat.Family != "openai" || parsed.ManifestSHA256 == "" ||
		parsed.PanelSize != 1 || !parsed.PanelDegraded || !slices.Equal(parsed.SelectedSeats, []runtime.Seat{parsed.SelectedSeat}) || len(parsed.Runs) != 1 {
		t.Fatalf("unexpected CLI dry-run result: %+v", parsed)
	}
	args := append(slices.Clone(cmdDry.Args[1:len(cmdDry.Args)-1]), "--panel", "1")
	if out, err := exec.Command(bin, args...).CombinedOutput(); err == nil || !strings.Contains(string(out), "SPEC_REVIEW_PANEL_INVALID") {
		t.Fatalf("feature --panel 1: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(f.repo, f.planRel), []byte(`{"profile":"quick"}`), 0600); err != nil {
		t.Fatal(err)
	}
	log := strings.ReplaceAll(string(rawLog), "gemini-4-neon", "opencode-go/deepseek-v4.1-flash")
	if err := os.WriteFile(filepath.Join(homeBrain, "transcript_full.jsonl"), []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bin, append(args, "--author-family", "deepseek")...).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "panel_size=1 panel_degraded=false seats=codex/gpt-6.3-astra") {
		t.Fatalf("quick --panel 1: %v %s", err, out)
	}
}

func TestStage3HardeningDevinDangerousAndOpenAIInteractiveRwBindOut(t *testing.T) {
	repo := t.TempDir()
	stage := t.TempDir()
	transcript := filepath.Join(stage, "transcript_full.jsonl")
	promptFile := filepath.Join(stage, "prompt.txt")
	tmpHome := filepath.Join(stage, "home")
	tmpOut := filepath.Join(stage, "out")

	// 1. Devin Stage 3 seats must use --permission-mode dangerous (never smart).
	for _, seat := range []runtime.Seat{
		{Provider: "devin", Family: "devin", Model: "swe-2.1"},
		{Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5"},
	} {
		argv, err := BuildSandboxArgv(SandboxSpec{
			Seat:             seat,
			Repo:             repo,
			StagedTranscript: transcript,
			StagedPrompt:     promptFile,
			TmpHome:          tmpHome,
			TmpOutDir:        tmpOut,
			OutFile:          filepath.Join(tmpOut, "verdict.json"),
			PromptText:       "review",
			SkipBinLookup:    true,
		})
		if err != nil {
			t.Fatalf("BuildSandboxArgv(%+v) failed: %v", seat, err)
		}
		sep := slices.Index(argv, "--")
		if sep < 0 {
			t.Fatalf("missing -- separator in argv: %v", argv)
		}
		inner := argv[sep+1:]
		pmIdx := slices.Index(inner, "--permission-mode")
		if pmIdx < 0 || pmIdx+1 >= len(inner) || inner[pmIdx+1] != "dangerous" {
			t.Fatalf("Devin Stage 3 (%+v) must set --permission-mode dangerous, got inner=%v", seat, inner)
		}
		if slices.Contains(inner, "smart") {
			t.Fatalf("Devin Stage 3 (%+v) must not use smart permission mode, got inner=%v", seat, inner)
		}
	}

	// 2. OpenAI Stage 3 uses pi-runner --sandbox bwrap-ro --interactive + --rw-bind-out when TmpOutDir is set.
	argvWithOut, err := BuildSandboxArgv(SandboxSpec{
		Seat:             runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
		Repo:             repo,
		StagedTranscript: transcript,
		StagedPrompt:     promptFile,
		TmpHome:          tmpHome,
		TmpOutDir:        tmpOut,
		OutFile:          filepath.Join(tmpOut, "verdict.json"),
		PromptText:       "review",
		SkipBinLookup:    true,
	})
	if err != nil {
		t.Fatalf("BuildSandboxArgv(openai with out) failed: %v", err)
	}
	dashIdx := slices.Index(argvWithOut, "--")
	if dashIdx < 0 {
		t.Fatalf("missing -- separator in openai argv: %v", argvWithOut)
	}
	flags := argvWithOut[:dashIdx]
	if !slices.Contains(flags, "--interactive") {
		t.Fatalf("OpenAI Stage 3 argv missing --interactive: %v", argvWithOut)
	}
	rwIdx := slices.Index(flags, "--rw-bind-out")
	if rwIdx < 0 || rwIdx+1 >= len(flags) || flags[rwIdx+1] != tmpOut {
		t.Fatalf("OpenAI Stage 3 argv missing --rw-bind-out %s: %v", tmpOut, argvWithOut)
	}

	// Without TmpOutDir, --interactive is still set and --rw-bind-out is omitted.
	argvNoOut, err := BuildSandboxArgv(SandboxSpec{
		Seat:             runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
		Repo:             repo,
		StagedTranscript: transcript,
		StagedPrompt:     promptFile,
		TmpHome:          tmpHome,
		PromptText:       "review",
		SkipBinLookup:    true,
	})
	if err != nil {
		t.Fatalf("BuildSandboxArgv(openai without out) failed: %v", err)
	}
	if !slices.Contains(argvNoOut, "--interactive") {
		t.Fatalf("OpenAI Stage 3 argv without outDir missing --interactive: %v", argvNoOut)
	}
	if slices.Contains(argvNoOut, "--rw-bind-out") {
		t.Fatalf("OpenAI Stage 3 argv without outDir must omit --rw-bind-out: %v", argvNoOut)
	}
}

type liveInteractiveRPC struct {
	mu      sync.Mutex
	calls   []string
	onStart func(outFile string)
}

func (l *liveInteractiveRPC) RunTerminal(_ context.Context, params map[string]any) (string, int, error) {
	l.mu.Lock()
	l.calls = append(l.calls, "terminal.run")
	l.mu.Unlock()
	if l.onStart != nil {
		if env, ok := params["env"].(map[string]string); ok {
			l.onStart(env["DF3_SPEC_REVIEW_OUT"])
		}
	}
	return "t888", 8888, nil
}

func (l *liveInteractiveRPC) Inspect(_ context.Context, _ string) (TerminalInfo, error) {
	l.mu.Lock()
	l.calls = append(l.calls, "inspect")
	l.mu.Unlock()
	return TerminalInfo{Address: "t888", State: "live", PID: 8888}, nil
}

func (l *liveInteractiveRPC) ReadScreen(_ context.Context, _ string) ([]byte, error) {
	l.mu.Lock()
	l.calls = append(l.calls, "read")
	l.mu.Unlock()
	return []byte("interactive TUI prompt>"), nil
}

func (l *liveInteractiveRPC) KeepOff(_ context.Context, _ string) error {
	l.mu.Lock()
	l.calls = append(l.calls, "keep_off")
	l.mu.Unlock()
	return nil
}

func (l *liveInteractiveRPC) Kill(_ context.Context, _ string) error {
	l.mu.Lock()
	l.calls = append(l.calls, "kill")
	l.mu.Unlock()
	return nil
}

func (l *liveInteractiveRPC) snapshotCalls() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

func TestHerdrExecutorLiveInteractiveOutFilePollEarlyExit(t *testing.T) {
	repo := t.TempDir()

	t.Run("breaks_early_after_stable_verdict_and_calls_keep_off_before_kill", func(t *testing.T) {
		var wg sync.WaitGroup
		rpc := &liveInteractiveRPC{
			onStart: func(outFile string) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					// 1. Write partial/invalid JSON first; poller must NOT break early.
					time.Sleep(25 * time.Millisecond)
					_ = os.WriteFile(outFile, []byte(`{"status":"pass"`), 0600)

					// 2. Write valid draft v1, then overwrite within 250ms stability window with v2.
					time.Sleep(45 * time.Millisecond)
					draft, _ := json.Marshal(ReviewOutput{Status: "revise", Summary: "Draft verdict v1"})
					_ = os.WriteFile(outFile, draft, 0600)

					time.Sleep(80 * time.Millisecond)
					finalVerdict, _ := json.Marshal(ReviewOutput{Status: "pass", Summary: "Final stable interactive verdict"})
					_ = os.WriteFile(outFile, finalVerdict, 0600)
				}()
			},
		}

		execImpl := HerdrExecutor{
			RPC:           rpc,
			PollInterval:  20 * time.Millisecond,
			SkipBinLookup: true,
		}
		start := time.Now()
		out, _, err := execImpl.Execute(context.Background(), ExecuteRequest{
			Project:     "darkfactory",
			CaseID:      "case-live-poll-1",
			Round:       1,
			RunID:       "sr-live-poll-1",
			SpaceID:     "sp-enrolled-123",
			Repo:        repo,
			Seat:        runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"},
			Prompt:      "blind review",
			SessionRaw:  []byte(`{"step_index":1,"type":"USER_INPUT"}` + "\n"),
			WallTimeout: 5 * time.Second,
		})
		wg.Wait()
		if err != nil {
			t.Fatalf("Execute failed on live interactive verdict: %v", err)
		}
		if out.Status != "pass" || out.Summary != "Final stable interactive verdict" {
			t.Fatalf("unexpected parsed verdict: %+v", out)
		}
		if elapsed := time.Since(start); elapsed >= 3*time.Second {
			t.Fatalf("expected early exit well before wall timeout, took %v", elapsed)
		}
		calls := rpc.snapshotCalls()
		keepOffIdx := slices.Index(calls, "keep_off")
		killIdx := slices.Index(calls, "kill")
		if keepOffIdx < 0 || killIdx < 0 || keepOffIdx >= killIdx {
			t.Fatalf("expected KeepOff strictly before Kill on live early exit, got calls=%v", calls)
		}
		if slices.Contains(calls, "read") {
			t.Fatalf("expected stable outFile verdict without falling back to ReadScreen, calls=%v", calls)
		}
	})

	t.Run("does_not_break_on_partial_json_and_cleans_up_on_timeout", func(t *testing.T) {
		rpc := &liveInteractiveRPC{
			onStart: func(outFile string) {
				_ = os.WriteFile(outFile, []byte(`{"status":"pass","summary":`), 0600)
			},
		}
		execImpl := HerdrExecutor{
			RPC:           rpc,
			PollInterval:  20 * time.Millisecond,
			SkipBinLookup: true,
		}
		_, _, err := execImpl.Execute(context.Background(), ExecuteRequest{
			Project:     "darkfactory",
			CaseID:      "case-live-poll-2",
			Round:       1,
			RunID:       "sr-live-poll-2",
			SpaceID:     "sp-enrolled-123",
			Repo:        repo,
			Seat:        runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
			Prompt:      "blind review",
			SessionRaw:  []byte(`{"step_index":1,"type":"USER_INPUT"}` + "\n"),
			WallTimeout: 180 * time.Millisecond,
		})
		assertFaultCode(t, err, "SPEC_REVIEW_TIMEOUT")
		calls := rpc.snapshotCalls()
		keepOffIdx := slices.Index(calls, "keep_off")
		killIdx := slices.Index(calls, "kill")
		if keepOffIdx < 0 || killIdx < 0 || keepOffIdx >= killIdx {
			t.Fatalf("expected KeepOff strictly before Kill on timeout, got calls=%v", calls)
		}
	})
}

func TestBwrapMinimalROAuthMountHelperAndRealOSIsolation(t *testing.T) {
	fakeHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	externalAuthTargetDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Populate Devin auth files (credentials.toml via symlink to verify realpath dereferencing)
	// plus unrelated private files that MUST NEVER be mounted.
	realDevinCred := filepath.Join(externalAuthTargetDir, "devin-creds-real.toml")
	if err := os.WriteFile(realDevinCred, []byte("mode = \"fixture-devin\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	devinShareDir := filepath.Join(fakeHome, ".local", "share", "devin")
	devinConfigDir := filepath.Join(fakeHome, ".config", "devin")
	for _, d := range []string{
		devinShareDir,
		filepath.Join(devinShareDir, "cli"),
		filepath.Join(devinShareDir, "mcp"),
		devinConfigDir,
		filepath.Join(fakeHome, ".ssh"),
		filepath.Join(fakeHome, ".config", "df"),
		filepath.Join(fakeHome, ".config", "df3"),
		filepath.Join(fakeHome, ".local", "state", "df-live"),
		filepath.Join(fakeHome, ".local", "state", "df3-live"),
		filepath.Join(fakeHome, ".gemini", "antigravity-cli", "brain", "sess-1"),
		filepath.Join(fakeHome, ".gemini", "antigravity-cli", "conversations"),
	} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realDevinCred, filepath.Join(devinShareDir, "credentials.toml")); err != nil {
		t.Fatal(err)
	}
	devinCfgPath := filepath.Join(devinConfigDir, "config.json")
	if err := os.WriteFile(devinCfgPath, []byte(`{"theme":"dark"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Unrelated host files that must stay completely unmounted and invisible.
	for rel, body := range map[string]string{
		".ssh/id_ed25519":                               "ssh-fixture\n",
		".bashrc":                                       "export FIXTURE=1\n",
		".config/df/fleet-prod.yaml":                    "projects: []\n",
		".config/df3/fleet-prod.yaml":                   "projects: []\n",
		".local/state/df-live/book.db":                  "sqlite-fixture\n",
		".local/state/df3-live/book.db":                 "sqlite-fixture\n",
		".local/share/devin/mcp/unrelated.json":         "{}\n",
		".local/share/devin/cli/host-session.db":        "host-session\n",
		".gemini/antigravity-cli/brain/sess-1/notes.md": "private-brain\n",
		".gemini/antigravity-cli/conversations/c1.pb":   "private-conv\n",
		".gemini/antigravity-cli/settings.json":         "{}\n",
	} {
		if err := os.WriteFile(filepath.Join(fakeHome, rel), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// Populate AGY minimal auth files (regular files).
	agyDir := filepath.Join(fakeHome, ".gemini", "antigravity-cli")
	agyOauthPath := filepath.Join(agyDir, "antigravity-oauth-token")
	agyInstallPath := filepath.Join(agyDir, "installation_id")
	agyStatePath := filepath.Join(agyDir, "jetski_state.pbtxt")
	if err := os.WriteFile(agyOauthPath, []byte("fixture-agy-oauth\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyInstallPath, []byte("install-0001\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyStatePath, []byte("state: ready\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// 1. Direct helper unit checks for devin, agy, and forbidden targets.
	t.Run("helper_devin_minimal_ro_only", func(t *testing.T) {
		var dirs []string
		mounts := map[string]string{}
		mountCLIAuthRO("devin", fakeHome, fakeHome,
			func(d string) { dirs = append(dirs, d) },
			func(src, dst string) { mounts[dst] = src },
		)
		for _, wantDir := range []string{
			"/tmp/sandbox-home/.local/share/devin",
			"/tmp/sandbox-home/.local/share/devin/cli",
			"/tmp/sandbox-home/.config/devin",
		} {
			if !slices.Contains(dirs, wantDir) {
				t.Fatalf("devin missing required tmpfs dir %s in %v", wantDir, dirs)
			}
		}
		if len(mounts) != 2 {
			t.Fatalf("expected exactly 2 devin auth RO mounts, got %d: %+v", len(mounts), mounts)
		}
		if mounts["/tmp/sandbox-home/.local/share/devin/credentials.toml"] != realDevinCred {
			t.Fatalf("expected dereferenced realpath %s for devin credentials.toml, got %q",
				realDevinCred, mounts["/tmp/sandbox-home/.local/share/devin/credentials.toml"])
		}
		if mounts["/tmp/sandbox-home/.config/devin/config.json"] != devinCfgPath {
			t.Fatalf("expected %s for devin config.json, got %q",
				devinCfgPath, mounts["/tmp/sandbox-home/.config/devin/config.json"])
		}
		for dst, src := range mounts {
			if src == fakeHome || dst == fakeHome {
				t.Fatalf("helper must NEVER mount full host home: %s -> %s", src, dst)
			}
		}
	})

	t.Run("helper_agy_minimal_ro_only", func(t *testing.T) {
		var dirs []string
		mounts := map[string]string{}
		mountCLIAuthRO("agy", fakeHome, fakeHome,
			func(d string) { dirs = append(dirs, d) },
			func(src, dst string) { mounts[dst] = src },
		)
		for _, wantDir := range []string{
			"/tmp/sandbox-home/.gemini",
			"/tmp/sandbox-home/.gemini/antigravity-cli",
		} {
			if !slices.Contains(dirs, wantDir) {
				t.Fatalf("agy missing required tmpfs dir %s in %v", wantDir, dirs)
			}
		}
		if len(mounts) != 3 {
			t.Fatalf("expected exactly 3 agy auth RO mounts, got %d: %+v", len(mounts), mounts)
		}
		if mounts["/tmp/sandbox-home/.gemini/antigravity-cli/antigravity-oauth-token"] != agyOauthPath ||
			mounts["/tmp/sandbox-home/.gemini/antigravity-cli/installation_id"] != agyInstallPath ||
			mounts["/tmp/sandbox-home/.gemini/antigravity-cli/jetski_state.pbtxt"] != agyStatePath {
			t.Fatalf("unexpected agy RO mounts: %+v", mounts)
		}
		for dst, src := range mounts {
			if src == fakeHome || dst == fakeHome {
				t.Fatalf("helper must NEVER mount full host home: %s -> %s", src, dst)
			}
		}
	})

	t.Run("helper_rejects_non_regular_and_forbidden_symlink_targets", func(t *testing.T) {
		badHome, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(badHome, ".local", "share", "devin"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(badHome, ".config", "devin", "config.json"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(badHome, ".ssh"), 0700); err != nil {
			t.Fatal(err)
		}
		sshKey := filepath.Join(badHome, ".ssh", "id_ed25519")
		if err := os.WriteFile(sshKey, []byte("ssh-fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
		// Symlink pointing to ~/.ssh/id_ed25519 must be refused, and directory config.json must be skipped.
		if err := os.Symlink(sshKey, filepath.Join(badHome, ".local", "share", "devin", "credentials.toml")); err != nil {
			t.Fatal(err)
		}
		mounts := map[string]string{}
		mountCLIAuthRO("devin", badHome, badHome, func(string) {}, func(src, dst string) { mounts[dst] = src })
		if len(mounts) != 0 {
			t.Fatalf("expected 0 mounts for directory and forbidden symlink target, got %+v", mounts)
		}
	})

	// 2. Real BuildSandboxArgv (SkipBinLookup: false) + real OS bwrap execution proving:
	//    - provider auth files are readable and EROFS on write,
	//    - ephemeral writes stay in /tmp/sandbox-home with ZERO writeback to fakeHome,
	//    - unrelated host files (.ssh, .bashrc, book.db, brain/, mcp/) stay ENOENT,
	//    - custom binary dir is added to sandbox PATH so CLI self-invocation succeeds.
	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skipf("bwrap not installed in container/host: %v", err)
	}
	t.Setenv("HOME", fakeHome)
	fakeBinDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, binName := range []string{"devin", "agy"} {
		binPath := filepath.Join(fakeBinDir, binName)
		if err := os.WriteFile(binPath, []byte("#!/usr/bin/env sh\necho "+binName+"_SELF_OK\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", fakeBinDir+":/usr/bin:/bin")

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	stage := filepath.Join(root, "stage")
	tmpHome := filepath.Join(stage, "home")
	tmpOut := filepath.Join(stage, "out")
	for _, d := range []string{repo, stage, tmpHome, tmpOut} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	transcript := filepath.Join(stage, "transcript_full.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"step_index":1}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	promptFile := filepath.Join(stage, "prompt.txt")
	if err := os.WriteFile(promptFile, []byte("prompt\n"), 0600); err != nil {
		t.Fatal(err)
	}

	assertNoFullHomeMount := func(t *testing.T, argv []string) {
		t.Helper()
		for i := 0; i < len(argv)-2; i++ {
			if argv[i] == "--ro-bind" || argv[i] == "--bind" {
				if argv[i+1] == fakeHome || argv[i+2] == fakeHome {
					t.Fatalf("FORBIDDEN full host HOME mount %s %s %s in argv: %v", argv[i], argv[i+1], argv[i+2], argv)
				}
			}
		}
	}

	t.Run("real_bwrap_devin_auth_and_path", func(t *testing.T) {
		argv, err := BuildSandboxArgv(SandboxSpec{
			Seat:             runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"},
			Repo:             repo,
			StagedTranscript: transcript,
			StagedPrompt:     promptFile,
			TmpHome:          tmpHome,
			TmpOutDir:        tmpOut,
			OutFile:          filepath.Join(tmpOut, "verdict.json"),
			PromptText:       "review",
			BwrapBin:         bwrapPath,
			SkipBinLookup:    false,
		})
		if err != nil {
			t.Fatalf("BuildSandboxArgv(devin) failed: %v", err)
		}
		assertNoFullHomeMount(t, argv)
		joined := strings.Join(argv, " ")
		if !strings.Contains(joined, "--setenv PATH "+fakeBinDir+":/usr/local/bin:/usr/bin:/bin") {
			t.Fatalf("expected custom binDir in sandbox PATH, got argv=%v", argv)
		}

		sep := slices.Index(argv, "--")
		probe := fmt.Sprintf(`set -eu
grep -q 'fixture-devin' /tmp/sandbox-home/.local/share/devin/credentials.toml
grep -q '"theme":"dark"' /tmp/sandbox-home/.config/devin/config.json
if sh -c 'echo x >> "$1"' _ /tmp/sandbox-home/.local/share/devin/credentials.toml 2>/dev/null; then exit 21; fi
if sh -c 'echo x >> "$1"' _ /tmp/sandbox-home/.config/devin/config.json 2>/dev/null; then exit 22; fi
echo ephemeral > /tmp/sandbox-home/.local/share/devin/cli/ephemeral.json
test ! -e /tmp/sandbox-home/.local/share/devin/cli/host-session.db
test ! -e /tmp/sandbox-home/.local/share/devin/mcp
test ! -e %q
test ! -e %q
test ! -e %q
test ! -e %q
test ! -e %q
test ! -e %q
test "$(devin)" = "devin_SELF_OK"
`, filepath.Join(fakeHome, ".ssh"), filepath.Join(fakeHome, ".bashrc"),
			filepath.Join(fakeHome, ".config", "df", "fleet-prod.yaml"),
			filepath.Join(fakeHome, ".local", "state", "df-live", "book.db"),
			filepath.Join(fakeHome, ".local", "state", "df3-live", "book.db"),
			filepath.Join(fakeHome, ".gemini"))

		cmdArgs := append(slices.Clone(argv[1:sep+1]), "/bin/sh", "-c", probe)
		if out, err := exec.Command(bwrapPath, cmdArgs...).CombinedOutput(); err != nil {
			t.Fatalf("real bwrap devin auth probe failed: %v\n%s", err, string(out))
		}
		if _, err := os.Stat(filepath.Join(devinShareDir, "cli", "ephemeral.json")); !os.IsNotExist(err) {
			t.Fatalf("ephemeral devin write leaked to host fakeHome")
		}
	})

	t.Run("real_bwrap_agy_auth_and_path", func(t *testing.T) {
		argv, err := BuildSandboxArgv(SandboxSpec{
			Seat:             runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
			Repo:             repo,
			StagedTranscript: transcript,
			StagedPrompt:     promptFile,
			TmpHome:          tmpHome,
			TmpOutDir:        tmpOut,
			OutFile:          filepath.Join(tmpOut, "verdict.json"),
			PromptText:       "review",
			BwrapBin:         bwrapPath,
			SkipBinLookup:    false,
		})
		if err != nil {
			t.Fatalf("BuildSandboxArgv(agy) failed: %v", err)
		}
		assertNoFullHomeMount(t, argv)
		joined := strings.Join(argv, " ")
		if !strings.Contains(joined, "--setenv PATH "+fakeBinDir+":/usr/local/bin:/usr/bin:/bin") {
			t.Fatalf("expected custom binDir in sandbox PATH, got argv=%v", argv)
		}

		sep := slices.Index(argv, "--")
		probe := fmt.Sprintf(`set -eu
grep -q 'fixture-agy-oauth' /tmp/sandbox-home/.gemini/antigravity-cli/antigravity-oauth-token
grep -q 'install-0001' /tmp/sandbox-home/.gemini/antigravity-cli/installation_id
grep -q 'state: ready' /tmp/sandbox-home/.gemini/antigravity-cli/jetski_state.pbtxt
if sh -c 'echo x >> "$1"' _ /tmp/sandbox-home/.gemini/antigravity-cli/antigravity-oauth-token 2>/dev/null; then exit 31; fi
if sh -c 'echo x >> "$1"' _ /tmp/sandbox-home/.gemini/antigravity-cli/installation_id 2>/dev/null; then exit 32; fi
if sh -c 'echo x >> "$1"' _ /tmp/sandbox-home/.gemini/antigravity-cli/jetski_state.pbtxt 2>/dev/null; then exit 33; fi
echo ephemeral > /tmp/sandbox-home/.gemini/antigravity-cli/cache.tmp
test ! -e /tmp/sandbox-home/.gemini/antigravity-cli/brain
test ! -e /tmp/sandbox-home/.gemini/antigravity-cli/conversations
test ! -e /tmp/sandbox-home/.gemini/antigravity-cli/settings.json
test ! -e %q
test ! -e %q
test ! -e %q
test "$(agy)" = "agy_SELF_OK"
`, filepath.Join(fakeHome, ".ssh"), filepath.Join(fakeHome, ".bashrc"),
			filepath.Join(fakeHome, ".local", "share", "devin"))

		cmdArgs := append(slices.Clone(argv[1:sep+1]), "/bin/sh", "-c", probe)
		if out, err := exec.Command(bwrapPath, cmdArgs...).CombinedOutput(); err != nil {
			t.Fatalf("real bwrap agy auth probe failed: %v\n%s", err, string(out))
		}
		if _, err := os.Stat(filepath.Join(agyDir, "cache.tmp")); !os.IsNotExist(err) {
			t.Fatalf("ephemeral agy write leaked to host fakeHome")
		}
	})
}

type finishedMockRPC struct {
	mu      sync.Mutex
	calls   []string
	onStart func(outFile string)
	screen  []byte
}

func (f *finishedMockRPC) RunTerminal(_ context.Context, params map[string]any) (string, int, error) {
	f.mu.Lock()
	f.calls = append(f.calls, "terminal.run")
	f.mu.Unlock()
	if f.onStart != nil {
		if env, ok := params["env"].(map[string]string); ok {
			f.onStart(env["DF3_SPEC_REVIEW_OUT"])
		}
	}
	return "t777", 7777, nil
}

func (f *finishedMockRPC) Inspect(_ context.Context, _ string) (TerminalInfo, error) {
	f.mu.Lock()
	f.calls = append(f.calls, "inspect")
	f.mu.Unlock()
	return TerminalInfo{Address: "t777", State: "finished", PID: 7777}, nil
}

func (f *finishedMockRPC) ReadScreen(_ context.Context, _ string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, "read")
	f.mu.Unlock()
	return f.screen, nil
}

func (f *finishedMockRPC) KeepOff(_ context.Context, _ string) error {
	f.mu.Lock()
	f.calls = append(f.calls, "keep_off")
	f.mu.Unlock()
	return nil
}

func (f *finishedMockRPC) Kill(_ context.Context, _ string) error {
	f.mu.Lock()
	f.calls = append(f.calls, "kill")
	f.mu.Unlock()
	return nil
}

func (f *finishedMockRPC) snapshotCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func TestReadVerdictOutFileAndHostileOutFileNoHang(t *testing.T) {
	// 1. Direct unit tests for readVerdictOutFile.
	t.Run("helper_accepts_regular_within_limit_and_rejects_hostile_files", func(t *testing.T) {
		dir := t.TempDir()

		// Valid regular JSON file.
		validFile := filepath.Join(dir, "valid.json")
		validBody := []byte(`{"status":"pass","summary":"ok"}`)
		if err := os.WriteFile(validFile, validBody, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := readVerdictOutFile(validFile)
		if err != nil || string(got) != string(validBody) {
			t.Fatalf("readVerdictOutFile(valid) = (%q, %v), want (%q, nil)", got, err, validBody)
		}

		// Exact maxVerdictOutBytes boundary regular file succeeds.
		exactFile := filepath.Join(dir, "exact.json")
		if err := os.WriteFile(exactFile, make([]byte, maxVerdictOutBytes), 0600); err != nil {
			t.Fatal(err)
		}
		if b, err := readVerdictOutFile(exactFile); err != nil || len(b) != maxVerdictOutBytes {
			t.Fatalf("readVerdictOutFile(exact max) = (len=%d, %v), want (len=%d, nil)", len(b), err, maxVerdictOutBytes)
		}

		// Missing file returns os.ErrNotExist.
		if _, err := readVerdictOutFile(filepath.Join(dir, "missing.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected os.ErrNotExist for missing file, got %v", err)
		}

		// FIFO with no writer must NOT block and must return SPEC_REVIEW_OUTPUT.
		fifoPath := filepath.Join(dir, "verdict.fifo")
		if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = readVerdictOutFile(fifoPath)
		assertFaultCode(t, err, "SPEC_REVIEW_OUTPUT")
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("readVerdictOutFile(fifo) took too long: %v", elapsed)
		}

		// Symlink to /dev/zero must fail immediately via O_NOFOLLOW (ELOOP), never reading /dev/zero.
		symZero := filepath.Join(dir, "sym-zero.json")
		if err := os.Symlink("/dev/zero", symZero); err != nil {
			t.Fatal(err)
		}
		start = time.Now()
		_, err = readVerdictOutFile(symZero)
		if err == nil || !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("expected ELOOP on symlink to /dev/zero, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("readVerdictOutFile(symlink /dev/zero) took too long: %v", elapsed)
		}

		// Symlink to a valid regular JSON file must also fail immediately via O_NOFOLLOW (ELOOP).
		symValid := filepath.Join(dir, "sym-valid.json")
		if err := os.Symlink(validFile, symValid); err != nil {
			t.Fatal(err)
		}
		if _, err := readVerdictOutFile(symValid); err == nil || !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("expected ELOOP on symlink to valid JSON, got %v", err)
		}

		// Directory at outFile must fail with SPEC_REVIEW_OUTPUT.
		dirPath := filepath.Join(dir, "dir.json")
		if err := os.MkdirAll(dirPath, 0700); err != nil {
			t.Fatal(err)
		}
		_, err = readVerdictOutFile(dirPath)
		assertFaultCode(t, err, "SPEC_REVIEW_OUTPUT")

		// Oversized regular file (maxVerdictOutBytes + 1024) must fail with SPEC_REVIEW_OUTPUT.
		bigFile := filepath.Join(dir, "oversize.json")
		if err := os.WriteFile(bigFile, make([]byte, maxVerdictOutBytes+1024), 0600); err != nil {
			t.Fatal(err)
		}
		_, err = readVerdictOutFile(bigFile)
		assertFaultCode(t, err, "SPEC_REVIEW_OUTPUT")
	})

	// Shared hostile outFile plant helpers for full HerdrExecutor.Execute tests.
	validTargetDir := t.TempDir()
	validTargetFile := filepath.Join(validTargetDir, "target-verdict.json")
	validTargetJSON, _ := json.Marshal(ReviewOutput{Status: "pass", Summary: "Symlink target must be ignored"})
	if err := os.WriteFile(validTargetFile, validTargetJSON, 0600); err != nil {
		t.Fatal(err)
	}
	oversizeBuf := make([]byte, maxVerdictOutBytes+1024)
	for i := range oversizeBuf {
		oversizeBuf[i] = ' '
	}
	copy(oversizeBuf, `{"status":"pass","summary":"oversize"}`)

	hostileCases := []struct {
		name  string
		plant func(t *testing.T, outFile string)
	}{
		{
			name: "fifo",
			plant: func(t *testing.T, outFile string) {
				if err := syscall.Mkfifo(outFile, 0600); err != nil {
					t.Errorf("mkfifo(%s) failed: %v", outFile, err)
				}
			},
		},
		{
			name: "symlink_dev_zero",
			plant: func(t *testing.T, outFile string) {
				if err := os.Symlink("/dev/zero", outFile); err != nil {
					t.Errorf("symlink(/dev/zero, %s) failed: %v", outFile, err)
				}
			},
		},
		{
			name: "symlink_valid_json",
			plant: func(t *testing.T, outFile string) {
				if err := os.Symlink(validTargetFile, outFile); err != nil {
					t.Errorf("symlink(%s, %s) failed: %v", validTargetFile, outFile, err)
				}
			},
		},
		{
			name: "oversize_regular_file",
			plant: func(t *testing.T, outFile string) {
				if err := os.WriteFile(outFile, oversizeBuf, 0600); err != nil {
					t.Errorf("write oversize(%s) failed: %v", outFile, err)
				}
			},
		},
	}

	repo := t.TempDir()

	// 2. Full HerdrExecutor.Execute live polling mode (State == "live"):
	//    None of the hostile outFile types may hang; Execute must hit WallTimeout promptly
	//    and invoke KeepOff strictly before Kill.
	for _, tc := range hostileCases {
		t.Run("execute_live_poll_"+tc.name, func(t *testing.T) {
			rpc := &liveInteractiveRPC{
				onStart: func(outFile string) {
					tc.plant(t, outFile)
				},
			}
			execImpl := HerdrExecutor{
				RPC:           rpc,
				PollInterval:  20 * time.Millisecond,
				SkipBinLookup: true,
			}
			start := time.Now()
			_, _, err := execImpl.Execute(context.Background(), ExecuteRequest{
				Project:     "darkfactory",
				CaseID:      "case-hostile-live-" + tc.name,
				Round:       1,
				RunID:       "sr-hostile-live-" + tc.name,
				SpaceID:     "sp-enrolled-123",
				Repo:        repo,
				Seat:        runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"},
				Prompt:      "blind review",
				SessionRaw:  []byte(`{"step_index":1,"type":"USER_INPUT"}` + "\n"),
				WallTimeout: 180 * time.Millisecond,
			})
			assertFaultCode(t, err, "SPEC_REVIEW_TIMEOUT")
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("live poll hung on hostile outFile %s: elapsed=%v", tc.name, elapsed)
			}
			calls := rpc.snapshotCalls()
			keepOffIdx := slices.Index(calls, "keep_off")
			killIdx := slices.Index(calls, "kill")
			if keepOffIdx < 0 || killIdx < 0 || keepOffIdx >= killIdx {
				t.Fatalf("expected KeepOff strictly before Kill for live %s, got calls=%v", tc.name, calls)
			}
		})
	}

	// 3. Full HerdrExecutor.Execute post-exit fallback mode (State == "finished"):
	//    Hostile outFile must fail closed promptly with SPEC_REVIEW_OUTPUT (never hanging)
	//    and invoke KeepOff strictly before Kill.
	screenFallbackJSON, _ := json.Marshal(ReviewOutput{Status: "pass", Summary: "Screen verdict"})
	for _, tc := range hostileCases {
		t.Run("execute_post_exit_"+tc.name, func(t *testing.T) {
			rpc := &finishedMockRPC{
				screen: screenFallbackJSON,
				onStart: func(outFile string) {
					tc.plant(t, outFile)
				},
			}
			execImpl := HerdrExecutor{
				RPC:           rpc,
				PollInterval:  20 * time.Millisecond,
				SkipBinLookup: true,
			}
			start := time.Now()
			_, _, err := execImpl.Execute(context.Background(), ExecuteRequest{
				Project:     "darkfactory",
				CaseID:      "case-hostile-fin-" + tc.name,
				Round:       1,
				RunID:       "sr-hostile-fin-" + tc.name,
				SpaceID:     "sp-enrolled-123",
				Repo:        repo,
				Seat:        runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"},
				Prompt:      "blind review",
				SessionRaw:  []byte(`{"step_index":1,"type":"USER_INPUT"}` + "\n"),
				WallTimeout: 2 * time.Second,
			})
			assertFaultCode(t, err, "SPEC_REVIEW_OUTPUT")
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("post-exit fallback hung on hostile outFile %s: elapsed=%v", tc.name, elapsed)
			}
			calls := rpc.snapshotCalls()
			keepOffIdx := slices.Index(calls, "keep_off")
			killIdx := slices.Index(calls, "kill")
			if keepOffIdx < 0 || killIdx < 0 || keepOffIdx >= killIdx {
				t.Fatalf("expected KeepOff strictly before Kill for post-exit %s, got calls=%v", tc.name, calls)
			}
		})
	}

	// 4. Positive control: absent outFile on finished terminal still falls back cleanly to ReadScreen.
	t.Run("execute_post_exit_missing_outfile_falls_back_to_screen", func(t *testing.T) {
		rpc := &finishedMockRPC{
			screen: screenFallbackJSON,
		}
		execImpl := HerdrExecutor{
			RPC:           rpc,
			PollInterval:  20 * time.Millisecond,
			SkipBinLookup: true,
		}
		out, _, err := execImpl.Execute(context.Background(), ExecuteRequest{
			Project:     "darkfactory",
			CaseID:      "case-missing-outfile",
			Round:       1,
			RunID:       "sr-missing-outfile",
			SpaceID:     "sp-enrolled-123",
			Repo:        repo,
			Seat:        runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
			Prompt:      "blind review",
			SessionRaw:  []byte(`{"step_index":1,"type":"USER_INPUT"}` + "\n"),
			WallTimeout: 2 * time.Second,
		})
		if err != nil || out.Status != "pass" || out.Summary != "Screen verdict" {
			t.Fatalf("expected clean ReadScreen fallback when outFile absent, got (%+v, %v)", out, err)
		}
		calls := rpc.snapshotCalls()
		keepOffIdx := slices.Index(calls, "keep_off")
		killIdx := slices.Index(calls, "kill")
		if keepOffIdx < 0 || killIdx < 0 || keepOffIdx >= killIdx {
			t.Fatalf("expected KeepOff strictly before Kill, got calls=%v", calls)
		}
	})

	// 5. Stability re-read swap attack: valid regular JSON on poll #1 swapped to FIFO before the 250ms re-read.
	t.Run("execute_live_poll_stability_reread_swap_to_fifo_no_hang", func(t *testing.T) {
		var wg sync.WaitGroup
		rpc := &liveInteractiveRPC{
			onStart: func(outFile string) {
				valid, _ := json.Marshal(ReviewOutput{Status: "pass", Summary: "initial"})
				_ = os.WriteFile(outFile, valid, 0600)
				wg.Add(1)
				go func() {
					defer wg.Done()
					time.Sleep(80 * time.Millisecond)
					_ = os.Remove(outFile)
					_ = syscall.Mkfifo(outFile, 0600)
				}()
			},
		}
		execImpl := HerdrExecutor{
			RPC:           rpc,
			PollInterval:  20 * time.Millisecond,
			SkipBinLookup: true,
		}
		start := time.Now()
		_, _, err := execImpl.Execute(context.Background(), ExecuteRequest{
			Project:     "darkfactory",
			CaseID:      "case-hostile-swap-fifo",
			Round:       1,
			RunID:       "sr-hostile-swap-fifo",
			SpaceID:     "sp-enrolled-123",
			Repo:        repo,
			Seat:        runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"},
			Prompt:      "blind review",
			SessionRaw:  []byte(`{"step_index":1,"type":"USER_INPUT"}` + "\n"),
			WallTimeout: 450 * time.Millisecond,
		})
		wg.Wait()
		assertFaultCode(t, err, "SPEC_REVIEW_TIMEOUT")
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("stability re-read hung after FIFO swap: elapsed=%v", elapsed)
		}
		calls := rpc.snapshotCalls()
		keepOffIdx := slices.Index(calls, "keep_off")
		killIdx := slices.Index(calls, "kill")
		if keepOffIdx < 0 || killIdx < 0 || keepOffIdx >= killIdx {
			t.Fatalf("expected KeepOff strictly before Kill after FIFO swap, got calls=%v", calls)
		}
	})
}

func TestBuildSandboxArgvOpenCodeGo(t *testing.T) {
	stage := t.TempDir()
	base := SandboxSpec{
		Repo: t.TempDir(), TmpHome: filepath.Join(stage, "home"), TmpOutDir: filepath.Join(stage, "out"),
		StagedTranscript: filepath.Join(stage, "transcript.jsonl"), StagedPrompt: filepath.Join(stage, "prompt.txt"),
		PromptText: "review spec", SkipBinLookup: true,
	}
	for _, tc := range []struct{ model, wantModel string }{
		{"deepseek-v4.1-flash", "opencode-go/deepseek-v4.1-flash"},
		{"deepseek-v4-pro", "deepseek/deepseek-v4-pro"},
	} {
		spec := base
		spec.Seat = runtime.Seat{Provider: "pi", Family: "deepseek", Model: tc.model}
		argv, err := BuildSandboxArgv(spec)
		want := []string{"pi-runner", "--model", tc.wantModel, "--thinking", "high",
			"--cwd", spec.Repo, "--sandbox", "bwrap-ro", "--interactive",
			"--ro-bind-extra", spec.StagedTranscript, "--ro-bind-extra", spec.StagedPrompt,
			"--rw-bind-out", spec.TmpOutDir, "--tools", "read,grep,find,ls,bash", "--", spec.PromptText}
		if err != nil || !slices.Equal(argv, want) {
			t.Fatalf("%s Stage 3: got %v, %v; want %v", tc.model, argv, err, want)
		}
		spec.SkipBinLookup = false
		spec.PiRunnerBin = filepath.Join(stage, "missing")
		_, err = BuildSandboxArgv(spec)
		assertFaultCode(t, err, "SANDBOX_UNAVAILABLE")
	}
}

func TestBuildSandboxArgvAgyOpusAndPiZen(t *testing.T) {
	repo := t.TempDir()
	stage := t.TempDir()
	transcript := filepath.Join(stage, "transcript_full.jsonl")
	promptFile := filepath.Join(stage, "prompt.txt")
	tmpHome := filepath.Join(stage, "home")
	tmpOut := filepath.Join(stage, "out")

	// 1. agy/anthropic/claude-opus-5.5 maps to hyphenated CLI model "claude-opus-5-5" with effort "high".
	argvOpus, err := BuildSandboxArgv(SandboxSpec{
		Seat:             runtime.Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"},
		Repo:             repo,
		StagedTranscript: transcript,
		StagedPrompt:     promptFile,
		TmpHome:          tmpHome,
		TmpOutDir:        tmpOut,
		PromptText:       "review spec",
		SkipBinLookup:    true,
	})
	if err != nil {
		t.Fatalf("BuildSandboxArgv(agy/claude-opus-5.5) failed: %v", err)
	}
	sep := slices.Index(argvOpus, "--")
	if sep < 0 {
		t.Fatalf("missing -- separator in bwrap argv: %v", argvOpus)
	}
	inner := argvOpus[sep+1:]
	wantInner := []string{"agy", "--model", "claude-opus-5-5", "--effort", "high", "--dangerously-skip-permissions", "-p", "review spec"}
	if !slices.Equal(inner, wantInner) {
		t.Fatalf("unexpected inner agy opus argv:\n got=%v\nwant=%v", inner, wantInner)
	}
	if slices.Contains(argvOpus, "claude-opus-5.5") {
		t.Fatalf("bwrap argv leaked dotted claude-opus-5.5 instead of claude-opus-5-5: %v", argvOpus)
	}

	// 2. pi/deepseek/deepseek-v4.1-flash-free is rejected fail-closed with SANDBOX_SEAT.
	_, err = BuildSandboxArgv(SandboxSpec{
		Seat:             runtime.Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash-free"},
		Repo:             repo,
		StagedTranscript: transcript,
		StagedPrompt:     promptFile,
		TmpHome:          tmpHome,
		TmpOutDir:        tmpOut,
		PromptText:       "review spec",
		SkipBinLookup:    true,
	})
	assertFaultCode(t, err, "SANDBOX_SEAT")

	// 3. Other Pi seats retain the no-session controller bwrap route.
	argvPiNeon, err := BuildSandboxArgv(SandboxSpec{
		Seat:             runtime.Seat{Provider: "pi", Family: "google", Model: "gemini-4-neon"},
		Repo:             repo,
		StagedTranscript: transcript,
		StagedPrompt:     promptFile,
		TmpHome:          tmpHome,
		TmpOutDir:        tmpOut,
		PromptText:       "review spec",
		SkipBinLookup:    true,
	})
	if err != nil {
		t.Fatalf("BuildSandboxArgv(pi/gemini-4-neon) failed: %v", err)
	}
	sepPi := slices.Index(argvPiNeon, "--")
	if sepPi < 0 || !slices.Contains(argvPiNeon[sepPi+1:], "google/gemini-4-neon") || !slices.Contains(argvPiNeon[sepPi+1:], "--no-session") {
		t.Fatalf("expected no-session Pi with google/gemini-4-neon, got %v", argvPiNeon)
	}
}

func TestSelectSeatSeatKeyAndArbiterFallback(t *testing.T) {
	astra := runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	neon := runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
	opus := runtime.Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"}
	piZen := runtime.Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash-free"}

	seats := []runtime.Seat{neon, astra, opus}
	roleProviders := map[string][]string{
		"spec_review": {"codex", "agy/gemini-4-neon"},
		"arbiter":     {"agy/claude-opus-5.5", "codex", "agy/gemini-4-neon"},
	}
	fullQ := map[string]int{
		"codex/gpt-6.3-astra": 80,
		"agy/gemini-4-neon":   75,
		"agy/claude-opus-5.5": 95,
	}

	// 1. Routine Google-authored picks Astra (Opus untouched).
	if seat, err := SelectSeat(seats, roleProviders, fullQ, []string{"google"}, false); err != nil || seat != astra {
		t.Fatalf("routine google-authored = %+v err=%v, want %+v", seat, err, astra)
	}

	// 2. Routine OpenAI-authored picks Neon via exact seat key "agy/gemini-4-neon" (Opus untouched).
	if seat, err := SelectSeat(seats, roleProviders, fullQ, []string{"openai"}, false); err != nil || seat != neon {
		t.Fatalf("routine openai-authored = %+v err=%v, want %+v", seat, err, neon)
	}

	// 3. Primary outage (Astra exhausted on google-authored, or Neon exhausted on openai-authored) falls back to arbiter -> Opus.
	astraOutQ := map[string]int{"codex/gpt-6.3-astra": 0, "agy/gemini-4-neon": 75, "agy/claude-opus-5.5": 68}
	if seat, err := SelectSeat(seats, roleProviders, astraOutQ, []string{"google"}, false); err != nil || seat != opus {
		t.Fatalf("primary outage (astra=0) = %+v err=%v, want %+v", seat, err, opus)
	}
	neonOutQ := map[string]int{"codex/gpt-6.3-astra": 80, "agy/gemini-4-neon": 0, "agy/claude-opus-5.5": 68}
	if seat, err := SelectSeat(seats, roleProviders, neonOutQ, []string{"openai"}, false); err != nil || seat != opus {
		t.Fatalf("primary outage (neon=0) = %+v err=%v, want %+v", seat, err, opus)
	}

	// 4. D-137 security audit on Google-authored excludes openai + google -> falls back to arbiter -> picks Opus.
	if seat, err := SelectSeat(seats, roleProviders, fullQ, []string{"google"}, true); err != nil || seat != opus {
		t.Fatalf("D-137 audit google-authored = %+v err=%v, want %+v", seat, err, opus)
	}

	// 5. Invalidated AGY subscription:agy/claude-opus-5.5 Ref:"0" via ResolveBookQuota fails closed QUOTA_EMPTY.
	now := time.Now().UnixMilli()
	state := book.State{
		Signals: map[string]book.Signal{
			"subscription:codex/gpt-6.3-astra": {ID: "subscription:codex/gpt-6.3-astra", Kind: "subscription", At: now, Ref: "80"},
			"subscription:agy/gemini-4-neon":   {ID: "subscription:agy/gemini-4-neon", Kind: "subscription", At: now, Ref: "75"},
			"subscription:agy/claude-opus-5.5": {ID: "subscription:agy/claude-opus-5.5", Kind: "subscription", At: now, Ref: "0"},
		},
	}
	resolvedQ := ResolveBookQuota(state, seats, nil, now+1000)
	if resolvedQ["agy/claude-opus-5.5"] != 0 {
		t.Fatalf("expected ResolveBookQuota opus=0, got %v", resolvedQ)
	}
	_, err := SelectSeat(seats, roleProviders, resolvedQ, []string{"google"}, true)
	assertFaultCode(t, err, "QUOTA_EMPTY")

	// 6. Without configured arbiter role_providers, D-137 audit fails closed instead of bypassing spec_review restriction.
	noArbiterRoles := map[string][]string{"spec_review": {"codex", "agy/gemini-4-neon"}}
	_, err = SelectSeat(seats, noArbiterRoles, fullQ, []string{"google"}, true)
	assertFaultCode(t, err, "QUOTA_EMPTY")

	// 7. Ineligible spec_review seat (pi/deepseek-v4.1-flash-free) listed in arbiter is still rejected fail-closed.
	seatsWithZen := []runtime.Seat{neon, astra, piZen}
	zenArbiterRoles := map[string][]string{
		"spec_review": {"codex", "agy/gemini-4-neon"},
		"arbiter":     {"pi/deepseek-v4.1-flash-free", "codex", "agy/gemini-4-neon"},
	}
	zenQ := map[string]int{
		"codex/gpt-6.3-astra":         80,
		"agy/gemini-4-neon":           75,
		"pi/deepseek-v4.1-flash-free": 90,
	}
	_, err = SelectSeat(seatsWithZen, zenArbiterRoles, zenQ, []string{"google"}, true)
	assertFaultCode(t, err, "QUOTA_EMPTY")
}

func TestNormalizeFamilyAndAuthorProvenanceRejectsBareAgy(t *testing.T) {
	if got := NormalizeFamily("agy"); got != "" {
		t.Fatalf("NormalizeFamily(agy) = %q, want empty (agy hosts both google and anthropic models)", got)
	}
	if got := NormalizeFamily("agy/claude-opus-5.5"); got != "anthropic" {
		t.Fatalf("NormalizeFamily(agy/claude-opus-5.5) = %q, want anthropic", got)
	}
	if got := NormalizeFamily("agy/gemini-4-neon"); got != "google" {
		t.Fatalf("NormalizeFamily(agy/gemini-4-neon) = %q, want google", got)
	}

	f := setupFixture(t, "", "", "")
	pkt, err := ReadPacket(f.repo, f.project, f.specRel, f.planRel, f.tickRel)
	if err != nil {
		t.Fatal(err)
	}
	// Session transcript in an isolated session UUID where PLANNER_RESPONSE has only ambiguous source:"agy" and empty model.
	ambigUUID := "22222222-3333-4444-5555-666666666666"
	ambigDir := filepath.Join(f.brain, ambigUUID, ".system_generated", "logs")
	if err := os.MkdirAll(ambigDir, 0700); err != nil {
		t.Fatal(err)
	}
	ambigLog := filepath.Join(ambigDir, "transcript_full.jsonl")
	lines := []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Draft spec."}`,
		fmt.Sprintf(`{"step_index":2,"type":"PLANNER_RESPONSE","source":"agy","model":"","tool_calls":[{"name":"write_file","arguments":{"Path":%q}},{"name":"write_file","arguments":{"Path":%q}},{"name":"write_file","arguments":{"Path":%q}}]}`,
			filepath.Join(f.repo, f.specRel), filepath.Join(f.repo, f.planRel), filepath.Join(f.repo, f.tickRel)),
		`{"step_index":3,"type":"USER_INPUT","content":"Proceed."}`,
	}
	if err := os.WriteFile(ambigLog, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sess, err := LoadSessionLog(ambigUUID, ambigLog, []string{f.brain}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Without model or explicit --author-family, bare source:"agy" MUST NOT be inferred as google.
	_, err = ResolveAuthorProvenance(f.repo, pkt, sess, "")
	assertFaultCode(t, err, "AUTHOR_PROVENANCE_MISSING")

	// Mixed authorship regression: even when Git commits establish Author-Family: openai
	// (and --author-family openai is supplied), an ambiguous bare source:"agy" edit to a reviewed
	// document MUST fail closed with AUTHOR_PROVENANCE_MISSING instead of silently dropping the co-author.
	gitRun := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", f.repo}, args...)...)
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@localhost",
			"GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@localhost",
		)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	gitRun("init", "-b", "main")
	gitRun("add", f.specRel, f.planRel, f.tickRel)
	gitRun("commit", "-m", "Draft spec and plan\n\nAuthor-Family: openai")

	_, err = ResolveAuthorProvenance(f.repo, pkt, sess, "")
	assertFaultCode(t, err, "AUTHOR_PROVENANCE_MISSING")
	_, err = ResolveAuthorProvenance(f.repo, pkt, sess, "openai")
	assertFaultCode(t, err, "AUTHOR_PROVENANCE_MISSING")
}

func TestPanelVerifiedQuotaOnly(t *testing.T) {
	f := setupFixture(t, "", "", "")
	cfg := f.baseConfig(nil)
	cfg.AllowTempStoreTest = false
	req := f.reviewRequest("A")
	req.Write = false
	// Static policy is not a grant, even if explicitly populated in memory.
	if _, err := Run(t.Context(), cfg, req); err == nil {
		t.Fatal("untrusted static grant")
	} else {
		assertFaultCode(t, err, "QUOTA_EMPTY")
	}
	cfg.QuotaAt = f.nowMs
	path, err := telemetry.BookStorePath(f.book)
	if err != nil {
		t.Fatal(err)
	}
	store, err := telemetry.OpenStore(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	seat := cfg.Seats[0]
	id := seat.Provider + "/" + seat.Model
	obs := map[runtime.Seat]telemetry.QuotaObservation{seat: {AtMs: f.nowMs, Remaining: new(60)}}
	if err := store.ReplaceQuota(t.Context(), obs); err != nil {
		t.Fatal(err)
	}
	state, err := f.book.View(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		delta int64
		want  int
	}{
		{-1, -1}, {0, 60}, {3_599_999, 60}, {3_600_000, -1},
	} {
		q := cfg.ResolveBookQuotaAt(t.Context(), state, f.nowMs+tc.delta)
		if got, ok := q[id]; ok != (tc.want >= 0) || ok && (got != tc.want || len(q) != 1) {
			t.Fatalf("delta=%d got %v want %d", tc.delta, q, tc.want)
		}
	}
	if res, err := Run(t.Context(), cfg, req); err != nil || !res.PanelDegraded || res.PanelSize != 1 || res.SelectedSeat != seat {
		t.Fatalf("panel expanded beyond signed subset: %+v err=%v", res.SelectedSeats, err)
	}
	cfg.Quota[id] = 4
	_, err = Run(t.Context(), cfg, req)
	assertFaultCode(t, err, "QUOTA_EMPTY")
	cfg.Quota[id] = 100
	obs[seat] = telemetry.QuotaObservation{AtMs: f.nowMs, Remaining: new(0)}
	if err := store.ReplaceQuota(t.Context(), obs); err != nil {
		t.Fatal(err)
	}
	_, err = Run(t.Context(), cfg, req)
	assertFaultCode(t, err, "QUOTA_EMPTY")
	if len(state.Signals) != 0 || cfg.Quota[id] != 100 {
		t.Fatal("routing mutated caller's state or cap")
	}
}

func TestResolveBookQuotaAtRespectsNewerInvalidationAndCooldown(t *testing.T) {
	now := int64(1_800_000_000_000)
	opus := runtime.Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"}
	neon := runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
	seats := []runtime.Seat{neon, opus}

	// 1. Newer subscription Ref:"0" invalidation overrides older QuotaFile observation.
	stInv := book.State{
		Signals: map[string]book.Signal{
			"subscription:agy/claude-opus-5.5": {ID: "subscription:agy/claude-opus-5.5", Kind: "subscription", Ref: "0", At: now - 10_000},
			"subscription:agy/gemini-4-neon":   {ID: "subscription:agy/gemini-4-neon", Kind: "subscription", Ref: "55", At: now - 120_000},
		},
	}
	fileQ := map[string]int{
		"agy/claude-opus-5.5": 68,
		"agy/gemini-4-neon":   72,
	}
	got := ResolveBookQuotaAt(stInv, seats, fileQ, now-60_000, now)
	if got["agy/claude-opus-5.5"] != 0 {
		t.Fatalf("expected newer subscription invalidation to override QuotaFile 68 -> 0, got %d", got["agy/claude-opus-5.5"])
	}
	if got["agy/gemini-4-neon"] != 55 {
		t.Fatalf("unsigned file raised historical quota: %v", got)
	}

	// 2. Active 5m quota:<id> Ref:"0" cooldown overrides QuotaFile even when observed at the same timestamp or static override.
	stCD := book.State{
		Signals: map[string]book.Signal{
			"quota:agy/claude-opus-5.5": {ID: "quota:agy/claude-opus-5.5", Kind: "quota", Ref: "0", At: now - 30_000},
		},
	}
	gotCD := ResolveBookQuotaAt(stCD, seats, fileQ, now-10_000, now)
	if gotCD["agy/claude-opus-5.5"] != 0 {
		t.Fatalf("expected active 5m zero cooldown to override QuotaFile 68 -> 0, got %d", gotCD["agy/claude-opus-5.5"])
	}
	gotStaticCD := ResolveBookQuota(stCD, seats, fileQ, now)
	if gotStaticCD["agy/claude-opus-5.5"] != 0 {
		t.Fatalf("expected active 5m zero cooldown to override static Quota 68 -> 0, got %d", gotStaticCD["agy/claude-opus-5.5"])
	}
}

func TestDefaultStoreDirAndCandidateStoreDirs(t *testing.T) {
	t.Run("fresh_home_uses_df_live", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		got, err := DefaultStoreDir()
		if err != nil {
			t.Fatalf("DefaultStoreDir() failed: %v", err)
		}
		want := filepath.Join(home, ".local", "state", "df-live", "spec-reviews")
		if got != want {
			t.Fatalf("DefaultStoreDir() = %q, want %q", got, want)
		}
	})

	t.Run("legacy_only_home_falls_back_to_df3_live", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		if err := os.MkdirAll(filepath.Join(home, ".local", "state", "df3-live"), 0700); err != nil {
			t.Fatal(err)
		}
		got, err := DefaultStoreDir()
		if err != nil {
			t.Fatalf("DefaultStoreDir() failed: %v", err)
		}
		want := filepath.Join(home, ".local", "state", "df3-live", "spec-reviews")
		if got != want {
			t.Fatalf("DefaultStoreDir() = %q, want %q", got, want)
		}
	})

	t.Run("canonical_only_home_uses_df_live", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		if err := os.MkdirAll(filepath.Join(home, ".local", "state", "df-live"), 0700); err != nil {
			t.Fatal(err)
		}
		got, err := DefaultStoreDir()
		if err != nil {
			t.Fatalf("DefaultStoreDir() failed: %v", err)
		}
		want := filepath.Join(home, ".local", "state", "df-live", "spec-reviews")
		if got != want {
			t.Fatalf("DefaultStoreDir() = %q, want %q", got, want)
		}
	})

	t.Run("both_exist_prefers_df_live", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		for _, dir := range []string{
			filepath.Join(home, ".local", "state", "df-live"),
			filepath.Join(home, ".local", "state", "df3-live"),
		} {
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
		}
		got, err := DefaultStoreDir()
		if err != nil {
			t.Fatalf("DefaultStoreDir() failed: %v", err)
		}
		want := filepath.Join(home, ".local", "state", "df-live", "spec-reviews")
		if got != want {
			t.Fatalf("DefaultStoreDir() = %q, want %q", got, want)
		}
	})

	t.Run("candidate_store_dirs_order_and_fallback", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		want := []string{
			filepath.Join(home, ".local", "state", "df-live", "spec-reviews"),
			filepath.Join(home, ".local", "state", "df3-live", "spec-reviews"),
		}
		if got := CandidateStoreDirs(home); !slices.Equal(got, want) {
			t.Fatalf("CandidateStoreDirs(%q) = %v, want %v", home, got, want)
		}
		if got := CandidateStoreDirs(""); !slices.Equal(got, want) {
			t.Fatalf("CandidateStoreDirs(\"\") = %v, want %v", got, want)
		}
		if got := CandidateStoreDirs("relative/home"); len(got) != 0 {
			t.Fatalf("CandidateStoreDirs(relative) = %v, want empty", got)
		}
	})
}

func TestResolveReviewBundleContinuityAndFailClosed(t *testing.T) {
	f := setupFixture(t, "", "", "")
	pktWithTickets, err := ReadPacket(f.repo, f.project, f.specRel, f.planRel, f.tickRel)
	if err != nil {
		t.Fatal(err)
	}
	pktNoTickets, err := ReadPacket(f.repo, f.project, f.specRel, f.planRel, "")
	if err != nil {
		t.Fatal(err)
	}
	reportPayload := []byte(`{"status":"pass","summary":"verified"}` + "\n")
	caseID := book.SpecReviewCaseID(f.project, f.specRel)

	t.Run("legacy_round_and_immutable_invocation", func(t *testing.T) {
		root := t.TempDir()
		for _, dirs := range [][]string{{caseID, "r1"}, {caseID, "r1", "sr-primary"}} {
			art, err := writeBundle(root, true, pktWithTickets, reportPayload, dirs...)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := writeBundle(root, true, pktWithTickets, []byte("replacement"), dirs...); err == nil {
				t.Fatal("bundle overwrite allowed")
			}
			bundle, err := ResolveReviewBundle([]string{root}, true, art.ReportRelPath, art.ReportSHA256,
				pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
			if err != nil || bundle.ReportAbsPath != art.ReportAbsPath || bundle.TicketSnapPath != art.TicketSnapPath {
				t.Fatalf("resolve %v: %+v err=%v", dirs, bundle, err)
			}
		}
		if err := os.Symlink(filepath.Join(root, caseID, "r1"), filepath.Join(root, caseID, "r2")); err != nil {
			t.Fatal(err)
		}
		_, err := writeBundle(root, true, pktWithTickets, reportPayload, caseID, "r2", "sr-symlink")
		assertFaultCode(t, err, "STORE_PATH")
		_, err = ResolveReviewBundle([]string{root}, true, caseID+"/r2/sr-primary/report.json", sha256Hex(reportPayload),
			pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
	})

	t.Run("legacy_only_when_both_roots_exist", func(t *testing.T) {
		home, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		roots := CandidateStoreDirs(home)
		// df-live store exists and even holds a different round; round 1 lives only in df3-live.
		if _, err := WriteArtifacts(roots[0], true, pktWithTickets, caseID, 2, reportPayload); err != nil {
			t.Fatal(err)
		}
		legacyArt, err := WriteArtifacts(roots[1], true, pktWithTickets, caseID, 1, reportPayload)
		if err != nil {
			t.Fatal(err)
		}

		got, err := ResolveReviewBundle(roots, true, legacyArt.ReportRelPath, legacyArt.ReportSHA256,
			pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		if err != nil {
			t.Fatalf("ResolveReviewBundle legacy-only failed: %v", err)
		}
		if got.StoreRoot != roots[1] || got.ReportAbsPath != legacyArt.ReportAbsPath ||
			got.SpecSnapPath != legacyArt.SpecSnapPath || got.PlanSnapPath != legacyArt.PlanSnapPath ||
			got.TicketSnapPath != legacyArt.TicketSnapPath {
			t.Fatalf("unexpected resolved legacy bundle: %+v", got)
		}
	})

	t.Run("identical_complete_in_both_roots_prefers_canonical_df_live", func(t *testing.T) {
		home, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		roots := CandidateStoreDirs(home)
		dfArt, err := WriteArtifacts(roots[0], true, pktWithTickets, caseID, 1, reportPayload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := WriteArtifacts(roots[1], true, pktWithTickets, caseID, 1, reportPayload); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveReviewBundle(roots, true, dfArt.ReportRelPath, dfArt.ReportSHA256,
			pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		if err != nil {
			t.Fatalf("expected identical bundles across roots to resolve canonical df-live, got: %v", err)
		}
		if got.StoreRoot != roots[0] || got.ReportAbsPath != dfArt.ReportAbsPath {
			t.Fatalf("expected canonical df-live bundle %s, got %+v", roots[0], got)
		}
	})

	t.Run("without_tickets_snapshot_and_unexpected_tickets_fails_closed", func(t *testing.T) {
		home, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		roots := CandidateStoreDirs(home)
		art, err := WriteArtifacts(roots[0], true, pktNoTickets, caseID, 1, reportPayload)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ResolveReviewBundle(roots, true, art.ReportRelPath, art.ReportSHA256,
			pktNoTickets.SpecSHA256, pktNoTickets.PlanSHA256, "")
		if err != nil {
			t.Fatalf("ResolveReviewBundle without tickets failed: %v", err)
		}
		if got.TicketSnapPath != "" {
			t.Fatalf("expected empty TicketSnapPath, got %q", got.TicketSnapPath)
		}
		// Planting an unexpected tickets.snapshot when ticketsSHA is empty must fail closed.
		unexpected := filepath.Join(filepath.Dir(art.ReportAbsPath), "tickets.snapshot")
		if err := os.WriteFile(unexpected, []byte("unexpected\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err = ResolveReviewBundle(roots, true, art.ReportRelPath, art.ReportSHA256,
			pktNoTickets.SpecSHA256, pktNoTickets.PlanSHA256, "")
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
	})

	t.Run("partial_only_fails_closed", func(t *testing.T) {
		for _, dropFile := range []string{"report.json", "spec.snapshot", "plan.snapshot", "tickets.snapshot"} {
			t.Run("missing_"+dropFile, func(t *testing.T) {
				home, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				roots := CandidateStoreDirs(home)
				art, err := WriteArtifacts(roots[0], true, pktWithTickets, caseID, 1, reportPayload)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(filepath.Dir(art.ReportAbsPath), dropFile)); err != nil {
					t.Fatal(err)
				}
				_, err = ResolveReviewBundle(roots, true, art.ReportRelPath, art.ReportSHA256,
					pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
				assertFaultCode(t, err, "SPEC_REVIEW_STALE")
			})
		}
	})

	t.Run("partial_in_one_root_and_complete_in_other_fails_closed", func(t *testing.T) {
		for _, partialRootIdx := range []int{0, 1} {
			t.Run(fmt.Sprintf("partial_root_%d", partialRootIdx), func(t *testing.T) {
				home, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				roots := CandidateStoreDirs(home)
				art0, err := WriteArtifacts(roots[0], true, pktWithTickets, caseID, 1, reportPayload)
				if err != nil {
					t.Fatal(err)
				}
				art1, err := WriteArtifacts(roots[1], true, pktWithTickets, caseID, 1, reportPayload)
				if err != nil {
					t.Fatal(err)
				}
				target := art0
				if partialRootIdx == 1 {
					target = art1
				}
				if err := os.Remove(target.PlanSnapPath); err != nil {
					t.Fatal(err)
				}
				_, err = ResolveReviewBundle(roots, true, art0.ReportRelPath, art0.ReportSHA256,
					pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
				assertFaultCode(t, err, "SPEC_REVIEW_STALE")
			})
		}
	})

	t.Run("conflicting_copies_across_roots_fail_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			tamperRoot int
			tamperFile string
		}{
			{"df3_tampered_report", 1, "report.json"},
			{"df_tampered_spec", 0, "spec.snapshot"},
			{"df3_tampered_plan", 1, "plan.snapshot"},
			{"df3_tampered_tickets", 1, "tickets.snapshot"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				roots := CandidateStoreDirs(home)
				art0, err := WriteArtifacts(roots[0], true, pktWithTickets, caseID, 1, reportPayload)
				if err != nil {
					t.Fatal(err)
				}
				art1, err := WriteArtifacts(roots[1], true, pktWithTickets, caseID, 1, reportPayload)
				if err != nil {
					t.Fatal(err)
				}
				target := art0
				if tc.tamperRoot == 1 {
					target = art1
				}
				if err := os.WriteFile(filepath.Join(filepath.Dir(target.ReportAbsPath), tc.tamperFile), []byte("tampered\n"), 0600); err != nil {
					t.Fatal(err)
				}
				_, err = ResolveReviewBundle(roots, true, art0.ReportRelPath, art0.ReportSHA256,
					pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
				assertFaultCode(t, err, "SPEC_REVIEW_STALE")
			})
		}
	})

	t.Run("symlink_escape_and_invalid_inputs_fail_closed", func(t *testing.T) {
		home, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		roots := CandidateStoreDirs(home)
		art, err := WriteArtifacts(roots[0], true, pktWithTickets, caseID, 1, reportPayload)
		if err != nil {
			t.Fatal(err)
		}

		// D-63: /tmp store without allowTemp fails closed STORE_DIR_TMP.
		_, err = ResolveReviewBundle([]string{"/tmp/df-spec-reviews"}, false, art.ReportRelPath, art.ReportSHA256,
			pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		assertFaultCode(t, err, "STORE_DIR_TMP")

		// Missing required hashes or bad reportRelPath fail closed SPEC_REVIEW_STALE.
		_, err = ResolveReviewBundle(roots, true, art.ReportRelPath, "", pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
		_, err = ResolveReviewBundle(roots, true, art.ReportRelPath, art.ReportSHA256, "", pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
		_, err = ResolveReviewBundle(roots, true, art.ReportRelPath, art.ReportSHA256, pktWithTickets.SpecSHA256, "", pktWithTickets.TicketsSHA256)
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
		_, err = ResolveReviewBundle(roots, true, "../escape/report.json", art.ReportSHA256, pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
		_, err = ResolveReviewBundle(roots, true, "report.json", art.ReportSHA256, pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")

		// Replacing report.json with a symlink to an external file containing identical bytes still fails closed.
		outside := filepath.Join(t.TempDir(), "report.json")
		if err := os.WriteFile(outside, reportPayload, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(art.ReportAbsPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, art.ReportAbsPath); err != nil {
			t.Fatal(err)
		}
		_, err = ResolveReviewBundle(roots, true, art.ReportRelPath, art.ReportSHA256,
			pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")

		// Missing in all roots fails closed.
		emptyHome := t.TempDir()
		_, err = ResolveReviewBundle(CandidateStoreDirs(emptyHome), true, art.ReportRelPath, art.ReportSHA256,
			pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
	})

	t.Run("symlink_dedup_and_round_dir_symlink_rejected", func(t *testing.T) {
		home, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		roots := CandidateStoreDirs(home)
		art, err := WriteArtifacts(roots[0], true, pktWithTickets, caseID, 1, reportPayload)
		if err != nil {
			t.Fatal(err)
		}
		// Symlink df3-live -> df-live: ResolveReviewBundle deduplicates physical store roots.
		if err := os.Symlink(filepath.Join(home, ".local", "state", "df-live"), filepath.Join(home, ".local", "state", "df3-live")); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveReviewBundle(roots, true, art.ReportRelPath, art.ReportSHA256,
			pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		if err != nil {
			t.Fatalf("expected symlink-deduplicated store roots to succeed, got: %v", err)
		}
		if got.StoreRoot != roots[0] {
			t.Fatalf("expected resolved StoreRoot %s, got %s", roots[0], got.StoreRoot)
		}

		// Intra-store symlinked round directory must fail closed SPEC_REVIEW_STALE.
		round2Dir := filepath.Join(filepath.Dir(filepath.Dir(art.ReportAbsPath)), "round-2")
		if err := os.Symlink(filepath.Dir(art.ReportAbsPath), round2Dir); err != nil {
			t.Fatal(err)
		}
		round2Rel := strings.Replace(art.ReportRelPath, "/round-1/", "/round-2/", 1)
		_, err = ResolveReviewBundle([]string{roots[0]}, true, round2Rel, art.ReportSHA256,
			pktWithTickets.SpecSHA256, pktWithTickets.PlanSHA256, pktWithTickets.TicketsSHA256)
		assertFaultCode(t, err, "SPEC_REVIEW_STALE")
	})
}

func TestSandboxDualEnvLabelsPrefixAndConfigDfGuards(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	stage := filepath.Join(root, "stage")
	tmpHome := filepath.Join(stage, "home")
	tmpOut := filepath.Join(stage, "out")
	for _, d := range []string{repo, stage, tmpHome, tmpOut} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	transcript := filepath.Join(stage, "transcript_full.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"step_index":1}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(tmpOut, "verdict.json")

	// 1. BuildSandboxArgv passes BOTH DF_SPEC_REVIEW_* and DF3_SPEC_REVIEW_* into bwrap --clearenv.
	argv, err := BuildSandboxArgv(SandboxSpec{
		Seat:             runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
		Repo:             repo,
		CaseID:           "case-dual-env-1",
		StagedTranscript: transcript,
		TmpHome:          tmpHome,
		TmpOutDir:        tmpOut,
		OutFile:          outFile,
		PromptText:       "review",
		SkipBinLookup:    true,
	})
	if err != nil {
		t.Fatalf("BuildSandboxArgv failed: %v", err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{
		"--setenv DF_SPEC_REVIEW_OUT " + outFile,
		"--setenv DF3_SPEC_REVIEW_OUT " + outFile,
		"--setenv DF_SPEC_REVIEW_CASE case-dual-env-1",
		"--setenv DF3_SPEC_REVIEW_CASE case-dual-env-1",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in bwrap argv, got: %v", want, argv)
		}
	}

	// 2. Deny BOTH /.config/df* and /.config/df3* AND /.local/state/df-live / df3-live sensitive files (raw + resolved).
	cfgDfDir := filepath.Join(root, ".config", "df")
	cfgDf3Dir := filepath.Join(root, ".config", "df3")
	stateDfDir := filepath.Join(root, ".local", "state", "df-live")
	stateDf3Dir := filepath.Join(root, ".local", "state", "df3-live")
	for _, d := range []string{cfgDfDir, cfgDf3Dir, stateDfDir, stateDf3Dir} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfgDfFile := filepath.Join(cfgDfDir, "fleet-prod.yaml")
	cfgDf3File := filepath.Join(cfgDf3Dir, "fleet-prod.yaml")
	stateDfBook := filepath.Join(stateDfDir, "book.db")
	stateDfLog := filepath.Join(stateDfDir, "daemon.log")
	stateDf3Book := filepath.Join(stateDf3Dir, "book.db")
	for _, p := range []string{cfgDfFile, cfgDf3File, stateDfBook, stateDfLog, stateDf3Book} {
		if err := os.WriteFile(p, []byte("secret\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Resolved-parent symlink pointing into /.config/df.
	linkParent := filepath.Join(root, "alias-cfg")
	if err := os.Symlink(cfgDfDir, linkParent); err != nil {
		t.Fatal(err)
	}
	resolvedViaParent := filepath.Join(linkParent, "fleet-prod.yaml")

	for _, badPath := range []string{
		cfgDfFile,
		cfgDf3File,
		resolvedViaParent,
		stateDfBook,
		stateDfLog,
		stateDf3Book,
		filepath.Join(stateDfDir, "serve.env"),
		filepath.Join(stateDf3Dir, "serve.env"),
	} {
		_, err := BuildSandboxArgv(SandboxSpec{
			Seat:             runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
			Repo:             repo,
			StagedTranscript: badPath,
			TmpHome:          tmpHome,
			SkipBinLookup:    true,
		})
		assertFaultCode(t, err, "SANDBOX_PATHS")
	}
	for _, badDir := range []string{cfgDfDir, cfgDf3Dir, stateDfDir, stateDf3Dir} {
		_, err := BuildSandboxArgv(SandboxSpec{
			Seat:             runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
			Repo:             repo,
			StagedTranscript: transcript,
			TmpHome:          tmpHome,
			TmpOutDir:        badDir,
			SkipBinLookup:    true,
		})
		assertFaultCode(t, err, "SANDBOX_PATHS")
	}

	// Worktree repos under df-live/trees and df3-live/trees remain valid.
	for _, treeDir := range []string{
		filepath.Join(stateDfDir, "trees", "darkfactory", "T101"),
		filepath.Join(stateDf3Dir, "trees", "darkfactory", "T101"),
	} {
		if err := os.MkdirAll(treeDir, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := BuildSandboxArgv(SandboxSpec{
			Seat:             runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
			Repo:             treeDir,
			StagedTranscript: transcript,
			TmpHome:          tmpHome,
			SkipBinLookup:    true,
		}); err != nil {
			t.Fatalf("expected worktree repo %s to be allowed, got: %v", treeDir, err)
		}
	}

	// Auth symlink guard blocks /.config/df, /.config/df3, /.local/state/df-live, and /.local/state/df3-live.
	for _, target := range []string{cfgDfFile, cfgDf3File, stateDfBook, stateDfLog, stateDf3Book} {
		badHome, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(badHome, ".local", "share", "devin"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(badHome, ".local", "share", "devin", "credentials.toml")); err != nil {
			t.Fatal(err)
		}
		mounts := map[string]string{}
		mountCLIAuthRO("devin", badHome, badHome, func(string) {}, func(src, dst string) { mounts[dst] = src })
		if len(mounts) != 0 {
			t.Fatalf("expected forbidden auth symlink target %s to be blocked, got mounts=%+v", target, mounts)
		}
	}

	// 3. BuildHerdrRunParams emits canonical df.* labels with zero legacy df3.* labels.
	params, err := BuildHerdrRunParams("sp-test-01", "darkfactory", "case-dual-1", "sr-run-1", repo, "", "tab", []string{"bwrap"}, nil)
	if err != nil {
		t.Fatalf("BuildHerdrRunParams failed: %v", err)
	}
	labels := params["labels"].(map[string]string)
	for k, want := range map[string]string{
		"df.role":    "spec_review",
		"df.project": "darkfactory",
		"df.case":    "case-dual-1",
		"df.run":     "sr-run-1",
	} {
		if labels[k] != want {
			t.Fatalf("label %q = %q, want %q", k, labels[k], want)
		}
	}
	for k := range labels {
		if strings.HasPrefix(k, "df3.") {
			t.Fatalf("unexpected legacy label %q in BuildHerdrRunParams: %+v", k, labels)
		}
	}

	// 4. HerdrExecutor.Execute uses df-sr-stage-* temp prefix and passes dual DF_SPEC_REVIEW_* / DF3_SPEC_REVIEW_* env.
	rpc := &mockHerdrRPC{
		writeFile:  true,
		verdictOut: ReviewOutput{Status: "pass", Summary: "ok"},
	}
	execImpl := HerdrExecutor{RPC: rpc, SkipBinLookup: true}
	if _, _, err := execImpl.Execute(context.Background(), ExecuteRequest{
		Project:    "darkfactory",
		CaseID:     "case-dual-2",
		Round:      1,
		RunID:      "sr-dual-r1",
		SpaceID:    "sp-enrolled-123",
		Repo:       repo,
		Seat:       runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
		Prompt:     "blind review prompt",
		SessionRaw: []byte(`{"step_index":1,"type":"USER_INPUT"}` + "\n"),
	}); err != nil {
		t.Fatalf("HerdrExecutor.Execute failed: %v", err)
	}
	env := rpc.runParams["env"].(map[string]string)
	if env["DF_SPEC_REVIEW_OUT"] == "" || env["DF_SPEC_REVIEW_OUT"] != env["DF3_SPEC_REVIEW_OUT"] {
		t.Fatalf("expected matching DF_SPEC_REVIEW_OUT and DF3_SPEC_REVIEW_OUT, got env=%+v", env)
	}
	if env["DF_SPEC_REVIEW_CASE"] != "case-dual-2" || env["DF3_SPEC_REVIEW_CASE"] != "case-dual-2" {
		t.Fatalf("expected matching DF_SPEC_REVIEW_CASE and DF3_SPEC_REVIEW_CASE, got env=%+v", env)
	}
	stageParentBase := filepath.Base(filepath.Dir(filepath.Dir(env["DF_SPEC_REVIEW_OUT"])))
	if !strings.HasPrefix(stageParentBase, "df-sr-stage-") {
		t.Fatalf("expected staging dir prefix df-sr-stage-*, got %q (from %q)", stageParentBase, env["DF_SPEC_REVIEW_OUT"])
	}
}
