package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/verify"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func repo(t *testing.T) (string, string) {
	d := t.TempDir()
	t.Setenv("HOME", d)
	if e := os.WriteFile(filepath.Join(d, "unit.cjs"), []byte("require('node:test')('unit',()=>{})"), 0600); e != nil {
		t.Fatal(e)
	}
	var sha string
	for _, a := range [][]string{{"init", "-b", "main"}, {"add", "."}, {"commit", "-m", "base"}, {"rev-parse", "HEAD"}} {
		v, e := Git(d, a...)
		if e != nil {
			t.Fatal(e)
		}
		sha = v
	}
	return d, sha
}
func TestPatchFence(t *testing.T) {
	d, sha := repo(t)
	j := Job{Tree: d, SHA: sha, ID: "try", Role: "worker"}
	p := "diff --git a/new b/new\nnew file mode 100644\n--- /dev/null\n+++ b/new\n@@ -0,0 +1 @@\n+sample\n"
	for _, v := range []string{"sample", "secret=" + rand.Text()} {
		scope := []string{"new"}
		if v == "sample" {
			scope = []string{"other/"}
		}
		if _, e := apply(j, scope, strings.ReplaceAll(p, "sample", v)); e == nil || !Clean(d, sha) {
			t.Fatal("scope")
		}
	}
	if got, e := apply(j, []string{"new"}, p); e != nil || got == sha || !Clean(d, got) {
		t.Fatal(e)
	}
}
func TestRouting(t *testing.T) {
	bad := pool[0]
	bad.Model = "retired"
	if bad.Valid() {
		t.Fatal("unapproved")
	}
	if _, e := Route(pool, nil); e == nil {
		t.Fatal("unknown")
	}
	s, e := Route(pool, map[string]int{"codex/gpt-6.3-astra": 3, "agy/gemini-4-neon": 80})
	if e != nil || s.Family != "google" {
		t.Fatal(s, e)
	}
	for i, field := range []string{"brownfield", "bluefield", "greenfield"} {
		if v, e := Effort("go", "", field); e != nil || v != []string{"medium", "high", "persistent"}[i] {
			t.Fatal(field)
		}
	}
	if _, e := PlanEffort(Step{Stack: "python", Field: "greenfield", NewService: true}); e == nil {
		t.Fatal("stack")
	}
	if _, e := PlanEffort(Step{Stack: "python", Exception: "ML_DSP_EXCEPTION: NumPy", Field: "greenfield", NewService: true}); e != nil {
		t.Fatal(e)
	}
}
func TestTrust(t *testing.T) {
	home, tree := t.TempDir(), t.TempDir()
	for range 2 {
		if Trust(home, tree) != nil {
			t.Fatal("trust")
		}
	}
	p := filepath.Join(home, ".codex", "config.toml")
	f, e := os.Stat(p)
	if e != nil || f.Mode().Perm() != 0600 || Trust(home, p) == nil {
		t.Fatal("mode")
	}
}
func TestWatchdog(t *testing.T) {
	dir := t.TempDir()
	j := Job{ID: "slow", Seat: pool[0], Role: "critic", Tree: dir, ReadOnly: true, SHA: strings.Repeat("a", 40)}
	path := filepath.Join(dir, j.ID)
	runner := path + ".sh"
	os.WriteFile(runner, []byte("#!/bin/sh\nsleep 10\n"), 0700)
	v := ticket{Job: j, Runner: runner, Nonce: rand.Text(), ExternalIsolation: true, Wall: 2 * time.Second, Idle: 100 * time.Millisecond}
	b, _ := json.Marshal(v)
	if Atomic(path, b) != nil || Batch(t.Context(), path) != nil {
		t.Fatal("ticket")
	}
	r, e := Receipt(path)
	if e != nil || r.Verdict != "TIMEOUT" || Batch(t.Context(), path) == nil {
		t.Fatal("watchdog")
	}
	v.Nonce = rand.Text()
	b, _ = json.Marshal(v)
	if Atomic(path, b) != nil {
		t.Fatal("write")
	}
	if _, e = Receipt(path); e == nil {
		t.Fatal("stale receipt")
	}
}
func TestMeasured(t *testing.T) {
	d, sha := repo(t)
	var out strings.Builder
	if e := FileCheck([]string{"run", sha, "node", "--test", "--test-reporter=tap", filepath.Join(d, "unit.cjs")}, &out); e != nil {
		t.Fatal(e)
	}
	var r Result
	if json.Unmarshal([]byte(out.String()), &r) != nil || r.Exit != 0 || r.MiB < 1 || !verify.Passed(verify.Parse("node", []byte(r.Output))) {
		t.Fatal("resource receipt")
	}
}

func TestStdoutKeepsBatchAlive(t *testing.T) {
	dir := t.TempDir()
	j := Job{ID: "active", Seat: pool[0], Role: "check", Tree: dir, SHA: strings.Repeat("a", 40)}
	runner := filepath.Join(dir, "runner")
	reply, _ := json.Marshal(Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE"})
	script := "#!/bin/sh\nfor i in 1 2 3 4 5 6 7; do printf ' '; sleep .2; done\necho '" + string(reply) + "'\n"
	if err := os.WriteFile(runner, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	g := Gateway{Runner: runner, Dir: dir, Idle: 800 * time.Millisecond, Wall: 5 * time.Second, ExternalIsolation: true}
	if r, err := g.Call(t.Context(), j); err != nil || r.Verdict != "DONE" {
		t.Fatal(r.Verdict, err)
	}
}

func TestModelProse(t *testing.T) {
	if SensitiveDiff("+"+"1700000000000\n") || !SensitiveDiff("++"+strings.Repeat("1", 11)+"\n") {
		t.Fatal("diff marker changed phone detection")
	}
	for _, model := range []string{"gpt-4", "gpt-4o", "gemini-2.5-pro", "claude-code"} {
		if err := scanLines(strings.NewReader("+Compare "+model), true); err != nil || ModelsAllowed(model) {
			t.Error(model, err)
		}
	}
	for _, parts := range [][]string{{"gemini", "4", "argon"}, {"gpt", "6.2", "astra"}, {"gpt", "6.2", "sol"}, {"claude", "sonnet", "4"}} {
		line := "+Example " + strings.ToUpper(strings.Join(parts, "-")) + "-latest"
		if err := scanLines(strings.NewReader(line), true); err == nil || !strings.HasPrefix(err.Error(), "HYGIENE_MODEL") {
			t.Error("missed retired family", err)
		}
	}
}

func TestDirtyWorkerLimit(t *testing.T) {
	_, j := cliJob(t, pool[0], "worker")
	if err := os.WriteFile(filepath.Join(j.Tree, "unit.cjs"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	v := Submission{Command: "verdict", Verdict: "LIMIT", Run: j.ID, Dir: j.Tree}
	r, err := j.validate(v)
	if err != nil || r.SHA != j.SHA || r.Verdict != "LIMIT" {
		t.Fatal("limit rejected", err)
	}
	if _, err = j.checkReceipt(r); err != nil {
		t.Fatal("terminal recheck", err)
	}
	if _, err = j.CheckHead(j.SHA); err == nil {
		t.Fatal("dirty submission")
	}
	j.Role, j.ReadOnly = "critic", true
	if _, err = j.validate(v); err == nil {
		t.Fatal("dirty read-only verdict")
	}
}

func TestBatchReviewJobSanitized(t *testing.T) {
	dir := t.TempDir()
	capturedPath := filepath.Join(dir, "captured.json")
	runner := filepath.Join(dir, "runner.sh")
	script := "#!/bin/sh\ncat > '" + capturedPath + "'\n" +
		`printf '{"ID":"rev1","SHA":"` + strings.Repeat("a", 40) + `","Verdict":"APPROVE"}\n'` + "\n"
	if err := os.WriteFile(runner, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"critic", "arbiter"} {
		_ = os.Remove(capturedPath)
		j := Job{
			ID:                 "rev1",
			Role:               role,
			Tree:               dir,
			SHA:                strings.Repeat("a", 40),
			ReadOnly:           true,
			Seat:               pool[0],
			Pool:               pool,
			Feedback:           "SENSITIVE_PRIOR_FEEDBACK_LEAK",
			AgyMode:            AgyModeInteractivePersist,
			VerifyCmd:          "go test ./...",
			Deliverables:       []string{"reports/out.md"},
			WaveTimeoutSeconds: 1800,
			MaxWaves:           6,
			WallBudgetSeconds:  7200,
			MaxContinuations:   4,
		}
		// 1. Verify commandData (sandbox batch driver stdin) strips all worker/blind-sensitive fields.
		cmdPayload := commandData(j)
		for _, forbidden := range []string{"SENSITIVE_PRIOR_FEEDBACK_LEAK", pool[0].Model, pool[1].Model, AgyModeInteractivePersist, "reports/out.md"} {
			if strings.Contains(string(cmdPayload), forbidden) {
				t.Fatalf("role=%s commandData leaked %q: %s", role, forbidden, cmdPayload)
			}
		}
		// 2. Verify ExternalIsolation batch adapter stdin strips all worker/blind-sensitive fields.
		g := Gateway{Runner: runner, Dir: t.TempDir(), Idle: 2 * time.Second, Wall: 5 * time.Second, ExternalIsolation: true}
		res, err := g.Call(t.Context(), j)
		if err != nil || res.Verdict != "APPROVE" {
			t.Fatalf("role=%s batch call failed: res=%+v err=%v", role, res, err)
		}
		raw, err := os.ReadFile(capturedPath)
		if err != nil {
			t.Fatal(err)
		}
		var got Job
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.Feedback != "" || len(got.Pool) != 0 || got.Seat != (Seat{}) || got.AgyMode != "" || got.VerifyCmd != "" || len(got.Deliverables) != 0 || got.MaxWaves != 0 || got.WallBudgetSeconds != 0 {
			t.Fatalf("role=%s ExternalIsolation batch leaked fields: %+v", role, got)
		}
		for _, forbidden := range []string{"SENSITIVE_PRIOR_FEEDBACK_LEAK", pool[0].Model, pool[1].Model, AgyModeInteractivePersist, "reports/out.md"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("role=%s ExternalIsolation stdin leaked %q: %s", role, forbidden, raw)
			}
		}
	}
}

func TestHerdrFinishKeepOffBeforeKill(t *testing.T) {
	setupFakeHC := func(t *testing.T, term terminal, failKeep bool, finishOnKeep bool) (string, string) {
		t.Helper()
		binDir := t.TempDir()
		logPath := filepath.Join(binDir, "hc.log")
		statePath := filepath.Join(binDir, "state")
		liveJSON, err := json.Marshal(term)
		if err != nil {
			t.Fatal(err)
		}
		finTerm := term
		finTerm.State = "finished"
		finJSON, err := json.Marshal(finTerm)
		if err != nil {
			t.Fatal(err)
		}
		livePath := filepath.Join(binDir, "live.json")
		finPath := filepath.Join(binDir, "fin.json")
		if err := os.WriteFile(livePath, liveJSON, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(finPath, finJSON, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(statePath, []byte("live"), 0600); err != nil {
			t.Fatal(err)
		}
		keepAction := `printf '{"ok":true}\n'`
		if finishOnKeep {
			keepAction = `printf 'finished' > "` + statePath + `"; printf '{"ok":true}\n'`
		}
		if failKeep {
			keepAction = `printf '{"error":{"kind":"keep_failed"}}\n'; exit 1`
		}
		script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logPath + `"
case "$1" in
get)
	if [ "$(cat "` + statePath + `")" = "finished" ]; then
		cat "` + finPath + `"
	else
		cat "` + livePath + `"
	fi
	;;
keep)
	` + keepAction + `
	;;
kill)
	printf 'finished' > "` + statePath + `"
	cat "` + finPath + `"
	;;
*)
	exit 2
	;;
esac
`
		hcPath := filepath.Join(binDir, "hc")
		if err := os.WriteFile(hcPath, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
		return logPath, hcPath
	}

	cases := []struct {
		name string
		seat Seat
		role string
		mode string
	}{
		{"agy_worker", Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}, "worker", AgyModeInteractivePersist},
		{"devin_critic", Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, "critic", ""},
		{"pi_codex_critic", Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}, "critic", CodexModePi},
		{"native_codex_worker", Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}, "worker", ""},
		{"pi_worker", Seat{Provider: "pi", Family: "openai", Model: "gpt-6.3-astra"}, "worker", ""},
	}
	fakePiRunnerDir := t.TempDir()
	fakePiRunner := filepath.Join(fakePiRunnerDir, "pi-runner")
	if err := os.WriteFile(fakePiRunner, []byte("#!/usr/bin/env bash\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, j := cliJob(t, tc.seat, tc.role)
			if tc.seat.Provider == "pi" {
				j.Profile = book.ProfileFeature
				g.Interactive.PiRunnerBin = fakePiRunner
			}
			l, err := newLaunch(j, *g.Interactive)
			if err != nil {
				t.Fatal(err)
			}
			l.Mode = tc.mode
			tk := ticket{Job: j, Terminal: l, Space: g.Space, Nonce: rand.Text()}
			labels := tk.labels()
			if labels["herdr.space"] != g.Space || labels["space"] != g.Space {
				t.Fatalf("expected both herdr.space and space=%q, got %+v", g.Space, labels)
			}
			if keep, _ := tk.command(map[string]string{})["keep"].(bool); !keep {
				t.Fatalf("expected keep=true for %s", tc.name)
			}
			b := binding{Address: "t9", PID: 4242}
			term := terminal{Address: b.Address, Name: j.ID, Cwd: l.Dir, State: "live", PID: b.PID, Argv: l.Argv, Labels: labels}
			logPath, _ := setupFakeHC(t, term, false, false)

			if err := tk.finish(b); err != nil {
				t.Fatalf("finish failed for %s: %v", tc.name, err)
			}
			rawLog, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
			keepIdx, killIdx := -1, -1
			for i, line := range lines {
				if strings.HasPrefix(line, "keep --off --json -- "+b.Address) && keepIdx == -1 {
					keepIdx = i
				}
				if strings.HasPrefix(line, "kill --json -- "+b.Address) && killIdx == -1 {
					killIdx = i
				}
			}
			if keepIdx < 0 || killIdx < 0 || keepIdx >= killIdx {
				t.Fatalf("expected keep --off before kill, got log:\n%s", rawLog)
			}
		})
	}

	t.Run("keep_off_failure_aborts_before_kill", func(t *testing.T) {
		g, j := cliJob(t, Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}, "worker")
		l, err := newLaunch(j, *g.Interactive)
		if err != nil {
			t.Fatal(err)
		}
		tk := ticket{Job: j, Terminal: l, Space: g.Space, Nonce: rand.Text()}
		b := binding{Address: "t10", PID: 5252}
		term := terminal{Address: b.Address, Name: j.ID, Cwd: l.Dir, State: "live", PID: b.PID, Argv: l.Argv, Labels: tk.labels()}
		logPath, _ := setupFakeHC(t, term, true, false)

		if err := tk.finish(b); err == nil {
			t.Fatal("expected finish to fail when keep --off fails on live terminal")
		}
		rawLog, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawLog), "kill --json") {
			t.Fatalf("kill must not be called when keep --off fails on live terminal, log:\n%s", rawLog)
		}
	})

	t.Run("terminal_finishes_during_keep_off", func(t *testing.T) {
		g, j := cliJob(t, Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, "critic")
		l, err := newLaunch(j, *g.Interactive)
		if err != nil {
			t.Fatal(err)
		}
		tk := ticket{Job: j, Terminal: l, Space: g.Space, Nonce: rand.Text()}
		b := binding{Address: "t11", PID: 6262}
		term := terminal{Address: b.Address, Name: j.ID, Cwd: l.Dir, State: "live", PID: b.PID, Argv: l.Argv, Labels: tk.labels()}
		logPath, _ := setupFakeHC(t, term, false, true)

		if err := tk.finish(b); err != nil {
			t.Fatalf("expected nil when terminal finishes during keep --off, got %v", err)
		}
		rawLog, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rawLog), "keep --off --json -- "+b.Address) || strings.Contains(string(rawLog), "kill --json") {
			t.Fatalf("expected keep --off without kill when already finished, log:\n%s", rawLog)
		}
	})
}

func TestIntersectScopeAndEmptyFailClosed(t *testing.T) {
	// Both empty -> unrestricted nil.
	if got, err := IntersectScope(nil, nil); err != nil || got != nil {
		t.Fatalf("expected nil, nil for empty inputs, got %v, %v", got, err)
	}
	// Single non-empty side returns a clone of that side.
	if got, err := IntersectScope([]string{"src/a.go"}, nil); err != nil || !slices.Equal(got, []string{"src/a.go"}) {
		t.Fatalf("expected task scope passthrough, got %v, %v", got, err)
	}
	if got, err := IntersectScope(nil, []string{"src/"}); err != nil || !slices.Equal(got, []string{"src/"}) {
		t.Fatalf("expected project scope passthrough, got %v, %v", got, err)
	}
	// Overlapping file/dir combinations keep the tighter intersection.
	cases := []struct {
		name string
		a, b []string
		want []string
	}{
		{"file_in_dir", []string{"src/a.go", "docs/b.md"}, []string{"src/"}, []string{"src/a.go"}},
		{"dir_contains_file", []string{"src/"}, []string{"src/a.go", "docs/b.md"}, []string{"src/a.go"}},
		{"sub_dir_in_dir", []string{"v3/internal/runtime/"}, []string{"v3/"}, []string{"v3/internal/runtime/"}},
		{"dir_contains_sub_dir", []string{"v3/"}, []string{"v3/internal/runtime/"}, []string{"v3/internal/runtime/"}},
		{"exact_match", []string{"a.go", "b.go"}, []string{"b.go", "c.go"}, []string{"b.go"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := IntersectScope(tc.a, tc.b)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("IntersectScope(%v, %v) = %v, %v; want %v, nil", tc.a, tc.b, got, err, tc.want)
			}
		})
	}
	// Disjoint non-empty scopes MUST fail closed with SCOPE_EMPTY (never unrestricted nil).
	disjoint := [][2][]string{
		{{"docs/a.md"}, {"src/"}},
		{{"src/"}, {"src2/"}},
		{{"src"}, {"src/"}},
		{{"a.go"}, {"b.go"}},
	}
	for _, pair := range disjoint {
		got, err := IntersectScope(pair[0], pair[1])
		if err == nil || !strings.HasPrefix(fault.Text(err, ""), "SCOPE_EMPTY · ") || got != nil {
			t.Fatalf("IntersectScope(%v, %v) must fail closed with SCOPE_EMPTY, got %v, %v", pair[0], pair[1], got, err)
		}
	}
}

func TestGatewayScopeParityInteractiveAndBatch(t *testing.T) {
	// 1. Batch ExternalIsolation: effectiveScope assigned to BOTH Job.Scope and ticket.Scope.
	t.Run("batch_external_isolation_parity", func(t *testing.T) {
		dir := t.TempDir()
		capturedPath := filepath.Join(dir, "captured.json")
		runner := filepath.Join(dir, "runner.sh")
		sha := strings.Repeat("b", 40)
		script := "#!/bin/sh\ncat > '" + capturedPath + "'\n" +
			`printf '{"ID":"batch1","SHA":"` + sha + `","Verdict":"DONE"}\n'` + "\n"
		if err := os.WriteFile(runner, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		spool := t.TempDir()
		g := Gateway{
			Runner:            runner,
			Dir:               spool,
			Scope:             []string{"src/", "docs/"},
			Idle:              2 * time.Second,
			Wall:              5 * time.Second,
			ExternalIsolation: true,
		}
		j := Job{
			ID:        "batch1",
			Role:      "worker",
			Tree:      dir,
			SHA:       sha,
			Seat:      pool[0],
			Scope:     []string{"src/allowed.go", "other/nope.go"},
			ScopeMode: "strict",
		}
		res, err := g.Call(t.Context(), j)
		if err != nil || res.Verdict != "DONE" {
			t.Fatalf("batch Call failed: res=%+v err=%v", res, err)
		}
		// Verify ticket saved to spool has BOTH tk.Job.Scope and tk.Scope == ["src/allowed.go"].
		rawTicket, err := os.ReadFile(filepath.Join(spool, j.ID))
		if err != nil {
			t.Fatal(err)
		}
		var tk ticket
		if err := json.Unmarshal(rawTicket, &tk); err != nil {
			t.Fatal(err)
		}
		wantScope := []string{"src/allowed.go"}
		if !slices.Equal(tk.Scope, wantScope) || !slices.Equal(tk.Job.Scope, wantScope) {
			t.Fatalf("ticket scope mismatch: tk.Scope=%v tk.Job.Scope=%v want=%v", tk.Scope, tk.Job.Scope, wantScope)
		}
		// Verify stdin Job passed to runner received the same effectiveScope.
		rawJob, err := os.ReadFile(capturedPath)
		if err != nil {
			t.Fatal(err)
		}
		var gotJob Job
		if err := json.Unmarshal(rawJob, &gotJob); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(gotJob.Scope, wantScope) {
			t.Fatalf("runner stdin Job.Scope=%v want=%v", gotJob.Scope, wantScope)
		}
	})

	// 2. Empty intersection fails closed in BOTH batch and interactive gateways without creating a ticket.
	t.Run("empty_intersection_fail_closed_batch_and_interactive", func(t *testing.T) {
		sha := strings.Repeat("c", 40)
		// Batch gateway
		spoolBatch := t.TempDir()
		gb := Gateway{
			Runner: "/usr/bin/false",
			Dir:    spoolBatch,
			Scope:  []string{"src/"},
			Idle:   2 * time.Second,
			Wall:   5 * time.Second,
		}
		jb := Job{ID: "empty1", Role: "worker", Tree: spoolBatch, SHA: sha, Seat: pool[0], Scope: []string{"docs/only.md"}}
		if _, err := gb.Call(t.Context(), jb); err == nil || !strings.HasPrefix(fault.Text(err, ""), "SCOPE_EMPTY · ") {
			t.Fatalf("expected SCOPE_EMPTY for batch empty intersection, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(spoolBatch, jb.ID)); !os.IsNotExist(err) {
			t.Fatalf("ticket must not be created on SCOPE_EMPTY")
		}
		// Interactive gateway
		gInt, jInt := cliJob(t, pool[0], "worker")
		gInt.Scope = []string{"src/"}
		jInt.Scope = []string{"docs/only.md"}
		if _, err := gInt.Call(t.Context(), jInt); err == nil || !strings.HasPrefix(fault.Text(err, ""), "SCOPE_EMPTY · ") {
			t.Fatalf("expected SCOPE_EMPTY for interactive empty intersection, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(gInt.Dir, jInt.ID)); !os.IsNotExist(err) {
			t.Fatalf("interactive ticket must not be created on SCOPE_EMPTY")
		}
	})

	// 3. Interactive mailbox parity: context exposes effectiveScope; submit enforces strict effectiveScope,
	//    and sandbox batch patch apply enforces the exact same effectiveScope.
	t.Run("interactive_mailbox_and_batch_patch_parity", func(t *testing.T) {
		g, j := cliJob(t, pool[0], "worker")
		g.Scope = []string{"src/", "docs/"}
		j.Scope = []string{"src/allowed.go"}
		j.ScopeMode = "strict"
		j.BaseAfterDeps = j.SHA

		eff, err := IntersectScope(j.Scope, g.Scope)
		if err != nil || !slices.Equal(eff, []string{"src/allowed.go"}) {
			t.Fatalf("unexpected effectiveScope: %v %v", eff, err)
		}
		j.Scope = eff
		tk := ticket{Job: j, Scope: eff, Nonce: rand.Text()}
		m, err := openMailbox(t.Context(), g.Interactive.Root, filepath.Join(g.Dir, j.ID), tk)
		if err != nil {
			t.Fatal(err)
		}
		defer m.stop()

		origDir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(j.Tree); err != nil {
			t.Fatal(err)
		}
		defer os.Chdir(origDir)
		t.Setenv("DF_RUN_ID", "")
		t.Setenv("DF_RUN_RECEIPT", "")
		t.Setenv("DF_RUN_PROOF", "")
		t.Setenv("DF_CONFINED_GIT", "")
		t.Setenv("DF3_CONFINED_GIT", "")
		t.Setenv("DF3_RUN_ID", j.ID)
		t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF3_RUN_PROOF", m.key)

		// df3 context returns effectiveScope
		var ctxBuf bytes.Buffer
		if err := Send(t.Context(), Submission{Command: "context", Run: j.ID}, &ctxBuf); err != nil {
			t.Fatalf("context failed: %v", err)
		}
		var ctxJob Job
		if err := json.Unmarshal(ctxBuf.Bytes(), &ctxJob); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ctxJob.Scope, eff) {
			t.Fatalf("interactive context Scope=%v want=%v", ctxJob.Scope, eff)
		}

		// Batch patch apply rejects docs/outside.md (in g.Scope, outside effectiveScope)
		outsidePatch := "diff --git a/docs/outside.md b/docs/outside.md\nnew file mode 100644\n--- /dev/null\n+++ b/docs/outside.md\n@@ -0,0 +1 @@\n+nope\n"
		if _, err := apply(j, tk.Scope, outsidePatch); err == nil {
			t.Fatal("batch apply must reject path outside effectiveScope even when inside g.Scope")
		}

		// Interactive submit also rejects docs/outside.md with SCOPE_STRICT
		if err := os.MkdirAll(filepath.Join(j.Tree, "docs"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(j.Tree, "docs", "outside.md"), []byte("nope\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(j.Tree, "add", "docs/outside.md"); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(j.Tree, "commit", "-m", "outside"); err != nil {
			t.Fatal(err)
		}
		badSHA, err := Git(j.Tree, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		var subBuf bytes.Buffer
		err = Send(t.Context(), Submission{Command: "submit", Run: j.ID, SHA: badSHA, Evidence: "tried outside"}, &subBuf)
		if err == nil || !strings.Contains(err.Error(), "SCOPE_STRICT") {
			t.Fatalf("interactive submit must reject outside effectiveScope with SCOPE_STRICT, got %v", err)
		}

		// Reset to base and commit inside effectiveScope -> accepted by interactive submit
		if _, err := Git(j.Tree, "reset", "--hard", j.SHA); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(j.Tree, "src"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(j.Tree, "src", "allowed.go"), []byte("package src\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(j.Tree, "add", "src/allowed.go"); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(j.Tree, "commit", "-m", "inside"); err != nil {
			t.Fatal(err)
		}
		goodSHA, err := Git(j.Tree, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		subBuf.Reset()
		if err := Send(t.Context(), Submission{Command: "submit", Run: j.ID, SHA: goodSHA, Evidence: "inside scope"}, &subBuf); err != nil {
			t.Fatalf("interactive submit inside effectiveScope failed: %v", err)
		}
	})
}

func TestFastTrackSubmitBoundaries(t *testing.T) {
	makeLines := func(prefix string, n int) []byte {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "%s line %d\n", prefix, i+1)
		}
		return []byte(b.String())
	}
	initFT := func(t *testing.T, urgent bool) (Job, string) {
		t.Helper()
		_, j := cliJob(t, pool[0], "worker")
		j.Scope = nil
		j.ScopeMode = "strict"
		j.BaseAfterDeps = j.SHA
		j.FastTrack = true
		j.UrgentIncident = urgent
		return j, j.SHA
	}
	commitAll := func(t *testing.T, dir, msg string) string {
		t.Helper()
		if _, err := Git(dir, "add", "-A"); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(dir, "commit", "-m", msg); err != nil {
			t.Fatal(err)
		}
		sha, err := Git(dir, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	submit := func(j Job, sha string) error {
		_, err := j.validate(Submission{
			Command:  "submit",
			Run:      j.ID,
			Dir:      j.Tree,
			SHA:      sha,
			Evidence: "fast-track test",
		})
		return err
	}

	// 1. Exactly 1 file and 20 added+deleted lines -> PASS.
	t.Run("pass_1_file_20_lines", func(t *testing.T) {
		j, _ := initFT(t, false)
		if err := os.WriteFile(filepath.Join(j.Tree, "ft.txt"), makeLines("ok", 20), 0644); err != nil {
			t.Fatal(err)
		}
		sha := commitAll(t, j.Tree, "add 20 lines")
		if err := submit(j, sha); err != nil {
			t.Fatalf("expected 1 file / 20 lines fast-track to pass, got %v", err)
		}
	})

	// 2. 1 file and 21 lines (non-urgent) -> FAST_TRACK_EXCEEDED; urgent -> PASS.
	t.Run("21_lines_normal_vs_urgent", func(t *testing.T) {
		j, _ := initFT(t, false)
		if err := os.WriteFile(filepath.Join(j.Tree, "ft.txt"), makeLines("big", 21), 0644); err != nil {
			t.Fatal(err)
		}
		sha := commitAll(t, j.Tree, "add 21 lines")
		if err := submit(j, sha); err == nil || !strings.HasPrefix(fault.Text(err, ""), "FAST_TRACK_EXCEEDED · ") {
			t.Fatalf("expected FAST_TRACK_EXCEEDED for 21 lines, got %v", err)
		}
		j.UrgentIncident = true
		if err := submit(j, sha); err != nil {
			t.Fatalf("expected urgent fast-track to lift 20-line cap, got %v", err)
		}
	})

	// 3. 2 files (1 line each) -> FAST_TRACK_EXCEEDED even when UrgentIncident is true.
	t.Run("2_files_rejected_even_when_urgent", func(t *testing.T) {
		for _, urgent := range []bool{false, true} {
			j, _ := initFT(t, urgent)
			if err := os.WriteFile(filepath.Join(j.Tree, "a.txt"), []byte("a\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(j.Tree, "b.txt"), []byte("b\n"), 0644); err != nil {
				t.Fatal(err)
			}
			sha := commitAll(t, j.Tree, "two files")
			if err := submit(j, sha); err == nil || !strings.HasPrefix(fault.Text(err, ""), "FAST_TRACK_EXCEEDED · ") {
				t.Fatalf("urgent=%v: expected FAST_TRACK_EXCEEDED for 2 files, got %v", urgent, err)
			}
		}
	})

	// 4. Binary file -> FAST_TRACK_EXCEEDED even when UrgentIncident is true.
	t.Run("binary_rejected_even_when_urgent", func(t *testing.T) {
		for _, urgent := range []bool{false, true} {
			j, _ := initFT(t, urgent)
			if err := os.WriteFile(filepath.Join(j.Tree, "blob.bin"), []byte{0x00, 0x01, 0x02, 0xff, 0x00}, 0644); err != nil {
				t.Fatal(err)
			}
			sha := commitAll(t, j.Tree, "binary")
			if err := submit(j, sha); err == nil || !strings.HasPrefix(fault.Text(err, ""), "FAST_TRACK_EXCEEDED · ") {
				t.Fatalf("urgent=%v: expected FAST_TRACK_EXCEEDED for binary file, got %v", urgent, err)
			}
		}
	})

	// 5. Rename -> FAST_TRACK_EXCEEDED even when UrgentIncident is true.
	t.Run("rename_rejected_even_when_urgent", func(t *testing.T) {
		for _, urgent := range []bool{false, true} {
			j, _ := initFT(t, urgent)
			if _, err := Git(j.Tree, "mv", "unit.cjs", "renamed.cjs"); err != nil {
				t.Fatal(err)
			}
			sha := commitAll(t, j.Tree, "rename")
			if err := submit(j, sha); err == nil || !strings.HasPrefix(fault.Text(err, ""), "FAST_TRACK_EXCEEDED · ") {
				t.Fatalf("urgent=%v: expected FAST_TRACK_EXCEEDED for rename, got %v", urgent, err)
			}
		}
	})

	// 6. Mode-only change -> FAST_TRACK_EXCEEDED even when UrgentIncident is true.
	t.Run("mode_only_rejected_even_when_urgent", func(t *testing.T) {
		for _, urgent := range []bool{false, true} {
			j, _ := initFT(t, urgent)
			if err := os.Chmod(filepath.Join(j.Tree, "unit.cjs"), 0755); err != nil {
				t.Fatal(err)
			}
			sha := commitAll(t, j.Tree, "chmod")
			if err := submit(j, sha); err == nil || !strings.HasPrefix(fault.Text(err, ""), "FAST_TRACK_EXCEEDED · ") {
				t.Fatalf("urgent=%v: expected FAST_TRACK_EXCEEDED for mode-only change, got %v", urgent, err)
			}
		}
	})

	// 7. Cumulative rework check against BaseAfterDeps (12 lines + 10 lines = 22 > 20).
	t.Run("cumulative_rework_exceeds_lines_from_base_after_deps", func(t *testing.T) {
		j, base0 := initFT(t, false)
		if err := os.WriteFile(filepath.Join(j.Tree, "ft.txt"), makeLines("r1", 12), 0644); err != nil {
			t.Fatal(err)
		}
		sha1 := commitAll(t, j.Tree, "attempt 1")
		if err := submit(j, sha1); err != nil {
			t.Fatalf("attempt 1 (12 lines) should pass, got %v", err)
		}
		// Rework attempt: j.SHA advances to sha1, but j.BaseAfterDeps stays base0.
		j.SHA = sha1
		j.BaseAfterDeps = base0
		existing, err := os.ReadFile(filepath.Join(j.Tree, "ft.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(j.Tree, "ft.txt"), append(existing, makeLines("r2", 10)...), 0644); err != nil {
			t.Fatal(err)
		}
		sha2 := commitAll(t, j.Tree, "attempt 2")
		if err := submit(j, sha2); err == nil || !strings.HasPrefix(fault.Text(err, ""), "FAST_TRACK_EXCEEDED · ") {
			t.Fatalf("cumulative rework (22 lines from BaseAfterDeps) must fail with FAST_TRACK_EXCEEDED, got %v", err)
		}
	})
}

func TestSimplifyRoleMatrix(t *testing.T) {
	runner := filepath.Join(t.TempDir(), "pi-runner")
	if err := os.WriteFile(runner, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Interactive{PiRunnerBin: runner, CodexBackend: CodexBackendPiPersistent}
	for _, role := range []string{"worker", "critic", "spec_critic", "arbiter", "check", "spec_review", "teamlead", "unknown",
		"simplify_apply", "simplify_finder", "simplify_check"} {
		writable := role == "worker" || role == "simplify_apply"
		review := slices.Contains([]string{"critic", "spec_critic", "arbiter", "simplify_finder", "simplify_check"}, role)
		if IsWritableRole(role) != writable || IsReviewRole(role) != review {
			t.Errorf("incorrect capabilities for %s", role)
		}
	}
	for _, tc := range []struct {
		role, like string
		terms      []string
	}{
		{"simplify_finder", "critic", []string{"git diff <ScopeBase> <SHA>", "BaseAfterDeps", "Reuse", "Simplification", "Efficiency", "Altitude", "Prompts/Docs"}},
		{"simplify_apply", "worker", []string{"Feedback", "Scope", "behavior-preserving", "taste"}},
		{"simplify_check", "critic", []string{"git diff <CompareBaseSHA> <SHA>", "ONLY", "L1", "caller safety"}},
	} {
		t.Run(tc.role, func(t *testing.T) {
			for _, seat := range append(slices.Clone(pool), Seat{}) {
				if seat.Eligible(tc.role) != seat.Eligible(tc.like) {
					t.Errorf("eligibility drift for %+v", seat)
				}
			}
			j := Job{Role: tc.role, Task: "T1", ID: "simplify", Effort: "high", Profile: book.ProfileFeature,
				Tree: t.TempDir(), ReadOnly: tc.like == "critic", Feedback: "private input"}
			for _, seat := range []Seat{{"pi", "deepseek", "deepseek-v4.1-flash"}, pool[0]} {
				j.Seat = seat
				l, err := newLaunch(j, cfg)
				if err != nil {
					t.Fatal(err)
				}
				prompt := l.Argv[len(l.Argv)-1]
				if strings.Contains(prompt, j.Feedback) || !strings.Contains(prompt, "dfc context --run "+j.ID) {
					t.Fatal("prompt must use the receipt socket, not inline job data")
				}
				for _, term := range tc.terms {
					if !strings.Contains(prompt, term) || !strings.Contains(instructions(j), term) {
						t.Errorf("missing %q in CLI or JSON task", term)
					}
				}
				if j.ReadOnly {
					if l.ConfinedGit || shouldUsePiPersistent(j) || !hasArgSeq(l.Argv, "--sandbox", "bwrap-ro", "--interactive", "--tools", "read,grep,find,ls,bash") ||
						!strings.Contains(prompt, "dfc verdict --run simplify --verdict APPROVE") ||
						!strings.Contains(prompt, "dfc verdict --run simplify --verdict REQUEST_CHANGES --finding '") || strings.Contains(prompt, "P0/P1") {
						t.Fatalf("incorrect reviewer launch: %v", l.Argv)
					}
				} else if !l.ConfinedGit || !shouldUsePiPersistent(j) || l.Mode != CodexModePiPersistent ||
					!hasArgSeq(l.Argv, "--sandbox", "bwrap-rw") || !strings.Contains(prompt, "DF_BASE_SHA") ||
					!strings.Contains(prompt, `dfc submit --run simplify --sha "$(git rev-parse HEAD)" --evidence '`) {
					t.Fatalf("incorrect apply launch: %v", l.Argv)
				}
				bad := j
				bad.ReadOnly = !bad.ReadOnly
				if _, err := newLaunch(bad, cfg); err == nil {
					t.Fatal("accepted reversed write capability")
				}
				missing := cfg
				missing.PiRunnerBin += ".missing"
				if _, err := newLaunch(j, missing); err == nil {
					t.Fatal("missing wrapper weakened isolation")
				}
			}
			j.Seat, j.Profile = Seat{"pi", "deepseek", "deepseek-v4.1-flash"}, book.ProfileHardened
			if _, err := newLaunch(j, cfg); err == nil {
				t.Fatal("local hardened Pi launch allowed")
			}
			external := cfg
			external.Machine, external.ExternalSandbox = "isolated", true
			if _, err := newLaunch(j, external); err == nil {
				t.Fatal("external sandbox bypassed the hardened seat exclusion")
			}
			if j.ReadOnly {
				for _, tc := range []struct {
					profile string
					host    Interactive
					sandbox string
				}{
					{book.ProfileFeature, Interactive{}, "workspace-write"},
					{book.ProfileHardened, Interactive{}, "workspace-write"},
					{book.ProfileHardened, cfg, "workspace-write"}, // hardened falls back to native Codex
					{book.ProfileHardened, external, "danger-full-access"},
				} {
					native := j
					native.Seat, native.Profile = pool[0], tc.profile
					l, err := newLaunch(native, tc.host)
					if err != nil || l.Argv[0] != "codex" || !hasArgSeq(l.Argv, "--sandbox", tc.sandbox) ||
						hasArgSeq(l.Argv, "-c", "sandbox_workspace_write.network_access=true") != !tc.host.ExternalSandbox {
						t.Fatalf("%s native reviewer receipt sandbox: %+v %v", tc.profile, l, err)
					}
				}
				for _, seat := range []Seat{{"agy", "google", "gemini-helium"}, {"devin", "devin", "swe-2.1"}} {
					unconfined := j
					unconfined.Seat = seat
					if _, err := newLaunch(unconfined, cfg); err == nil {
						t.Fatalf("unconfined native reviewer allowed: %v", seat)
					}
					if _, err := newLaunch(unconfined, external); err != nil {
						t.Fatalf("enrolled isolated reviewer %v rejected: %v", seat, err)
					}
				}
			}
			j.Profile = book.ProfileQuick
			l, err := newLaunch(j, cfg)
			if err != nil || shouldUsePiPersistent(j) || l.ConfinedGit != !j.ReadOnly || hasArgSeq(l.Argv, "--sandbox", "bwrap-rw") != !j.ReadOnly {
				t.Fatalf("quick isolation: %+v, %v", l, err)
			}
		})
	}
}

func TestSimplifyBatchAndSandbox(t *testing.T) {
	tree, sha := repo(t)
	g := Gateway{Dir: t.TempDir(), Runner: filepath.Join(t.TempDir(), "runner"), Idle: 5 * time.Second, Wall: 15 * time.Second, ExternalIsolation: true}
	for _, role := range []string{"simplify_finder", "simplify_check", "simplify_apply"} {
		j := Job{ID: role, Role: role, ReadOnly: role != "simplify_apply", Seat: pool[0], SHA: sha, Tree: tree,
			Scope: []string{"unit.cjs"}, CompareBaseSHA: strings.Repeat("b", 40), Feedback: "finder notes", Pool: pool,
			WorkerEvidence: "prior evidence", VerifyCmd: "test", SpecSnapshotPath: "snapshot", Deliverables: []string{"report"}}
		verdict := "APPROVE"
		if !j.ReadOnly {
			verdict = "DONE"
		}
		reply, _ := json.Marshal(Result{ID: j.ID, SHA: sha, Verdict: verdict})
		capture := filepath.Join(g.Dir, "input")
		script := "#!/bin/sh\ncat > '" + capture + "'\nprintf '%s\\n' '" + string(reply) + "'\n"
		if err := os.WriteFile(g.Runner, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		if r, err := g.Call(t.Context(), j); err != nil || r.Verdict != verdict {
			t.Fatalf("%s batch: %v, %v", role, r, err)
		}
		raw, err := os.ReadFile(capture)
		if err != nil {
			t.Fatal(err)
		}
		for _, data := range [][]byte{raw, commandData(j)} {
			var got Job
			if err := json.Unmarshal(data, &got); err != nil || got.CompareBaseSHA != j.CompareBaseSHA || !slices.Equal(got.Scope, j.Scope) {
				t.Fatalf("%s lost comparison context: %v", role, err)
			}
			if j.ReadOnly && (got.Seat != (Seat{}) || got.Pool != nil || got.Feedback != "" || got.WorkerEvidence != "" ||
				got.SpecSnapshotPath != "" || got.VerifyCmd != "" || got.Deliverables != nil || bytes.Contains(data, []byte("P0/P1"))) {
				t.Fatalf("%s leaked worker or critic context", role)
			}
			if !j.ReadOnly && got.Feedback != j.Feedback {
				t.Fatal("apply lost finder notes")
			}
		}
		tk := ticket{Job: j, Runner: g.Runner, Scope: j.Scope}
		if cmd, err := sandbox(t.Context(), tk); err != nil || !hasArgSeq(cmd.Args, "--ro-bind", tree, "/work") {
			t.Fatalf("%s sandbox: %v", role, err)
		}
		tk.Job.ReadOnly = !j.ReadOnly
		if _, err := sandbox(t.Context(), tk); err == nil {
			t.Fatalf("%s accepted reversed sandbox capability", role)
		}
		patch := "diff --git a/unit.cjs b/unit.cjs\n--- a/unit.cjs\n+++ b/unit.cjs\n@@ -1 +1 @@\n-require('node:test')('unit',()=>{})\n\\ No newline at end of file\n+require('node:test')('unit', () => {})\n"
		data, _ := json.Marshal(Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE", Patch: patch})
		r, err := result(j, data, j.Scope)
		if j.ReadOnly {
			if err == nil || !Clean(tree, sha) {
				t.Fatal("reviewer applied a patch")
			}
		} else if err != nil || r.SHA == j.SHA || r.Patch != "" || !Clean(tree, r.SHA) {
			t.Fatalf("apply did not commit a clean scoped patch: %+v, %v", r, err)
		}
	}
}

// Exercise the actual Linux driver boundary when unprivileged namespaces
// are available. The caller-supplied runner cannot write even for apply:
// it returns a patch to the controller, not an interactive write lease.
func TestSimplifyBwrapBatch(t *testing.T) {
	if err := exec.CommandContext(t.Context(), "bwrap", "--unshare-all", "--ro-bind", "/usr", "/usr", "--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64", "--", "/usr/bin/true").Run(); err != nil {
		t.Skipf("bubblewrap namespaces unavailable: %v", err)
	}
	tree, sha := repo(t)
	g := Gateway{Dir: t.TempDir(), Runner: filepath.Join(t.TempDir(), "driver"), Idle: 5 * time.Second, Wall: 15 * time.Second}
	for _, role := range []string{"simplify_finder", "simplify_check", "simplify_apply"} {
		j := Job{ID: role, Role: role, ReadOnly: role != "simplify_apply", Seat: pool[0], Tree: tree, SHA: sha,
			Scope: []string{"unit.cjs"}, Feedback: "private-finder-notes", CompareBaseSHA: strings.Repeat("b", 40)}
		script := `#!/bin/sh
set -eu
test ! -w /work && test -r /work/unit.cjs || exit 1
payload=$(cat)
case "$payload" in *'"CompareBaseSHA":"` + j.CompareBaseSHA + `"'*) ;; *) exit 2 ;; esac
case "$3:$payload" in
  simplify_apply:*private-finder-notes*) verdict=DONE ;;
  *private-finder-notes*) exit 3 ;;
  simplify_check:*|simplify_finder:*) verdict=APPROVE ;;
  *) exit 4 ;;
esac
printf '{"ID":"%s","SHA":"` + sha + `","Verdict":"%s"}\n' "$3" "$verdict"
`
		if err := os.WriteFile(g.Runner, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		got, err := g.Call(t.Context(), j)
		if err != nil || got.SHA != sha || j.ReadOnly && got.Verdict != "APPROVE" || !j.ReadOnly && got.Verdict != "DONE" {
			t.Fatalf("%s bwrap: %+v %v", role, got, err)
		}
	}
}

func simplifyMailbox(t *testing.T, g Gateway, j Job, confined bool) (*mailbox, string) {
	t.Helper()
	tk := ticket{Job: j, Nonce: rand.Text()}
	if confined {
		tk = confinedTicket(t, j)
	}
	path := filepath.Join(g.Dir, j.ID)
	m, err := openMailbox(t.Context(), g.Interactive.Root, path, tk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.stop)
	t.Chdir(j.Tree)
	for _, key := range []string{"RUN_ID", "RUN_RECEIPT", "RUN_PROOF", "CONFINED_GIT", "BASE_SHA"} {
		t.Setenv("DF3_"+key, "")
	}
	t.Setenv("DF_RUN_ID", j.ID)
	t.Setenv("DF_RUN_RECEIPT", m.Addr().String())
	t.Setenv("DF_RUN_PROOF", m.key)
	t.Setenv("DF_BASE_SHA", j.SHA)
	t.Setenv("DF_CONFINED_GIT", "")
	if confined {
		t.Setenv("DF_CONFINED_GIT", "1")
	}
	return m, path
}

func TestSimplifyReviewReceipts(t *testing.T) {
	g, j := cliJob(t, pool[0], "simplify_finder")
	j.CompareBaseSHA, j.Feedback, j.WorkerEvidence = strings.Repeat("b", 40), "worker feedback", "worker evidence"
	j.Checks = []book.Check{{Path: "unit", Passed: 1}}
	for _, role := range []string{"simplify_finder", "simplify_check"} {
		t.Run(role, func(t *testing.T) {
			j.Role, j.ID = role, role
			m, _ := simplifyMailbox(t, g, j, false)
			var out bytes.Buffer
			if err := Send(t.Context(), Submission{Run: j.ID, Command: "context"}, &out); err != nil {
				t.Fatal(err)
			}
			var got Job
			if json.Unmarshal(out.Bytes(), &got) != nil || got.CompareBaseSHA != j.CompareBaseSHA || got.Main != j.Main ||
				!slices.Equal(got.Scope, j.Scope) || !slices.Equal(got.Checks, j.Checks) || got.Feedback != "" || got.WorkerEvidence != "" || got.Pool != nil {
				t.Fatal("wrong review context")
			}
			v := Submission{Command: "verdict", Run: j.ID, Dir: j.Tree, Verdict: "APPROVE"}
			if r, err := j.validate(v); err != nil || r.Verdict != "APPROVE" {
				t.Fatal("approval rejected", err)
			}
			v.Finding = "unresolved issue"
			if _, err := j.validate(v); err == nil {
				t.Fatal("accepted APPROVE with findings")
			}
			v.Verdict, v.Finding = "DEADLOCK", ""
			if _, err := j.validate(v); err == nil {
				t.Fatal("accepted non-Simplify verdict")
			}
			v.Verdict = "REQUEST_CHANGES"
			for _, v.Finding = range []string{"", " \t", "bad\x00data"} {
				if err := Send(t.Context(), v, io.Discard); err == nil || !strings.Contains(err.Error(), "REVIEW_FINDING") {
					t.Fatalf("invalid finding: %v", err)
				}
			}
			v.Finding = "1. Reuse the shared predicate"
			if role == "simplify_check" {
				v.Finding = "Existing caller now receives nil"
			}
			if err := Send(t.Context(), v, io.Discard); err != nil {
				t.Fatal(err)
			}
			if r := <-m.accepted; r.Finding != v.Finding || r.Verdict != v.Verdict || r.SHA != j.SHA {
				t.Fatalf("wrong verdict receipt: %+v", r)
			}
		})
	}
}

func TestSimplifyApplyReceipts(t *testing.T) {
	for _, confined := range []bool{false, true} {
		t.Run(fmt.Sprintf("confined=%t", confined), func(t *testing.T) {
			g, j, main, _, base := makeLinkedWorktreeJob(t, "df3/T11")
			j.Role, j.Profile, j.Feedback = "simplify_apply", book.ProfileFeature, "1. Reuse predicate"
			v := Submission{Command: "submit", Run: j.ID, Dir: j.Tree, SHA: base, Evidence: "no safe edits"}
			t.Run("unchanged", func(t *testing.T) {
				m, path := simplifyMailbox(t, g, j, confined)
				var out bytes.Buffer
				if err := Send(t.Context(), Submission{Run: j.ID, Command: "context"}, &out); err != nil || !strings.Contains(out.String(), j.Feedback) {
					t.Fatal("missing finder notes", err)
				}
				bad := v
				bad.NoChanges, bad.SHA = true, strings.Repeat("e", 40)
				if reply := sendRawSubmission(t, m.Addr().String(), m.key, bad); reply.OK {
					t.Fatal("accepted wrong SHA with NoChanges")
				}
				bad = v
				bad.Evidence = ""
				if err := Send(t.Context(), bad, io.Discard); err == nil {
					t.Fatal("accepted empty evidence")
				}
				if err := os.WriteFile("new.txt", []byte("staged\n"), 0600); err != nil {
					t.Fatal(err)
				}
				boundaryGit(t, j.Tree, "add", "new.txt")
				bad = v
				bad.NoChanges = true
				if reply := sendRawSubmission(t, m.Addr().String(), m.key, bad); reply.OK || !strings.Contains(reply.Message, "DIRTY_TREE") {
					t.Fatalf("accepted dirty host index: %v", reply)
				}
				if got := boundaryGit(t, j.Tree, "diff", "--cached", "--name-only"); got != "new.txt" {
					t.Fatalf("no-op changed the index: %q", got)
				}
				boundaryGit(t, j.Tree, "restore", "--staged", "new.txt")
				if err := os.Remove("new.txt"); err != nil {
					t.Fatal(err)
				}
				if err := Send(t.Context(), v, io.Discard); err != nil {
					t.Fatal(err)
				}
				r := <-m.accepted
				data, err := os.ReadFile(path + ".pending")
				var stored Result
				if err != nil || json.Unmarshal(data, &stored) != nil || !stored.NoChanges || stored.SHA != base || !r.NoChanges ||
					r.SHA != base || r.Verdict != "DONE" || !Clean(j.Tree, base) {
					t.Fatalf("invalid no-op receipt: %+v, %v", r, err)
				}
			})
			t.Run("changed", func(t *testing.T) {
				j.ID = "apply-edits"
				v.Run, v.Evidence = j.ID, "scoped edits tested"
				m, _ := simplifyMailbox(t, g, j, confined)
				if confined {
					v.SHA, v.Bundle = buildExternalCommitBundle(t, main, j.Tree, base, "unit.cjs", "changed\n", "simplify")
				} else {
					v.SHA = commitDelta(t, j.Tree, "unit.cjs", "changed\n")
				}
				if err := Send(t.Context(), v, io.Discard); err != nil {
					t.Fatal(err)
				}
				if got := <-m.accepted; got.NoChanges || got.SHA != v.SHA || got.Verdict != "DONE" || !Clean(j.Tree, v.SHA) {
					t.Fatalf("invalid edit receipt: %+v", got)
				}
			})
		})
	}
}

func TestWorkerRequiresChangedSubmit(t *testing.T) {
	g, j := cliJob(t, pool[0], "worker")
	m, _ := simplifyMailbox(t, g, j, false)
	v := Submission{Command: "submit", Run: j.ID, SHA: j.SHA, Evidence: "no edits"}
	for _, v.NoChanges = range []bool{false, true} {
		if err := Send(t.Context(), v, io.Discard); err == nil || !strings.Contains(err.Error(), "GIT_ANCESTRY") {
			t.Fatalf("worker accepted unchanged SHA: %v", err)
		}
	}
	select {
	case <-m.accepted:
		t.Fatal("rejected submit produced a receipt")
	default:
	}
}

func TestSpecCriticEligibility(t *testing.T) {
	for _, s := range pool {
		want := s.Model != "gemini-4-hydrogen"
		if got := s.Eligible("spec_critic"); got != want {
			t.Fatalf("Seat%+v.Eligible(spec_critic) = %v, want %v", s, got, want)
		}
	}
	unenrolled := Seat{Provider: "agy", Family: "google", Model: "gemini-9-unknown"}
	if unenrolled.Eligible("spec_critic") {
		t.Fatal("unenrolled seat must not be eligible for spec_critic")
	}
}

func TestSpecCriticBatchAndContextDelivery(t *testing.T) {
	t.Run("batch_accepts_spec_critic_and_delivers_5A_fields", func(t *testing.T) {
		dir := t.TempDir()
		capturedPath := filepath.Join(dir, "captured.json")
		runner := filepath.Join(dir, "runner.sh")
		sha := strings.Repeat("a", 40)
		script := "#!/bin/sh\ncat > '" + capturedPath + "'\n" +
			`printf '{"ID":"sc1","SHA":"` + sha + `","Verdict":"APPROVE"}\n'` + "\n"
		if err := os.WriteFile(runner, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		j := Job{
			ID:               "sc1",
			Role:             "spec_critic",
			Tree:             dir,
			SHA:              sha,
			ReadOnly:         true,
			Seat:             pool[1], // agy/google/gemini-4-neon
			SpecSnapshotPath: "/state/spec-reviews/SR1/spec.md",
			PlanSnapshotPath: "/state/spec-reviews/SR1/plan.md",
			TaskDoD:          "Verify all 5A fields and tests",
			WorkerEvidence:   "go vet and go test -race passed",
		}
		g := Gateway{Runner: runner, Dir: t.TempDir(), Idle: 2 * time.Second, Wall: 5 * time.Second, ExternalIsolation: true}
		res, err := g.Call(t.Context(), j)
		if err != nil || res.Verdict != "APPROVE" {
			t.Fatalf("spec_critic batch call failed: res=%+v err=%v", res, err)
		}
		if res.TokensKnown || res.CostKnown {
			t.Fatalf("unmetered batch result must leave TokensKnown/CostKnown false: %+v", res)
		}
		raw, err := os.ReadFile(capturedPath)
		if err != nil {
			t.Fatal(err)
		}
		var got Job
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.SpecSnapshotPath != j.SpecSnapshotPath || got.PlanSnapshotPath != j.PlanSnapshotPath ||
			got.TaskDoD != j.TaskDoD || got.WorkerEvidence != j.WorkerEvidence {
			t.Fatalf("batch spec_critic payload lost 5A fields: got=%+v", got)
		}
	})

	t.Run("batch_rejects_unknown_role", func(t *testing.T) {
		dir := t.TempDir()
		j := Job{ID: "badrole", Seat: pool[1], Role: "not_a_role", Tree: dir, ReadOnly: true, SHA: strings.Repeat("b", 40)}
		path := filepath.Join(dir, j.ID)
		v := ticket{Job: j, Runner: "/bin/true", Nonce: rand.Text(), ExternalIsolation: true, Wall: 2 * time.Second, Idle: time.Second}
		b, _ := json.Marshal(v)
		if err := Atomic(path, b); err != nil {
			t.Fatal(err)
		}
		if err := Batch(t.Context(), path); err != book.ErrDenied {
			t.Fatalf("Batch with unknown role = %v, want ErrDenied", err)
		}
	})

	t.Run("interactive_context_and_verdict_for_spec_critic", func(t *testing.T) {
		g, j := cliJob(t, pool[1], "spec_critic")
		j.ReadOnly = true
		j.Diff = "raw diff omitted from context"
		j.SpecSnapshotPath = "/state/spec-reviews/SR42/spec.md"
		j.PlanSnapshotPath = "/state/spec-reviews/SR42/plan.md"
		j.TaskDoD = "Implement spec_critic and verify telemetry"
		j.WorkerEvidence = "cd v3 && go vet ./... && go test -race -count=1 ./..."

		tk := ticket{Job: j, Nonce: rand.Text()}
		mb, err := openMailbox(t.Context(), g.Interactive.Root, filepath.Join(g.Dir, j.ID), tk)
		if err != nil {
			t.Fatal(err)
		}
		defer mb.stop()

		t.Chdir(j.Tree)
		t.Setenv("DF_RUN_ID", "")
		t.Setenv("DF_RUN_RECEIPT", "")
		t.Setenv("DF_RUN_PROOF", "")
		t.Setenv("DF_CONFINED_GIT", "")
		t.Setenv("DF3_CONFINED_GIT", "")
		t.Setenv("DF3_RUN_ID", j.ID)
		t.Setenv("DF3_RUN_RECEIPT", mb.Addr().String())
		t.Setenv("DF3_RUN_PROOF", mb.key)

		// 1. dfc context delivers 5A fields cleanly.
		var ctxBuf bytes.Buffer
		if err := Send(t.Context(), Submission{Command: "context", Run: j.ID}, &ctxBuf); err != nil {
			t.Fatalf("spec_critic context failed: %v", err)
		}
		var ctxJob Job
		if err := json.Unmarshal(ctxBuf.Bytes(), &ctxJob); err != nil {
			t.Fatalf("decode context JSON: %v", err)
		}
		if ctxJob.Role != "spec_critic" || ctxJob.Tree != "." || ctxJob.Diff != "" {
			t.Fatalf("unexpected context envelope: role=%q tree=%q diff=%q", ctxJob.Role, ctxJob.Tree, ctxJob.Diff)
		}
		if ctxJob.SpecSnapshotPath != j.SpecSnapshotPath ||
			ctxJob.PlanSnapshotPath != j.PlanSnapshotPath ||
			ctxJob.TaskDoD != j.TaskDoD ||
			ctxJob.WorkerEvidence != j.WorkerEvidence {
			t.Fatalf("5A context fields mismatch: got=%+v", ctxJob)
		}

		// 2. Role mismatch and invalid verdicts are rejected while leaving mailbox open.
		var out bytes.Buffer
		if err := Send(t.Context(), Submission{Command: "submit", Run: j.ID, SHA: j.SHA, Evidence: "nope"}, &out); err == nil || !strings.Contains(err.Error(), "ROLE_MISMATCH") {
			t.Fatalf("spec_critic submit should fail with ROLE_MISMATCH, got %v", err)
		}
		if err := Send(t.Context(), Submission{Command: "verdict", Run: j.ID, Verdict: "DONE"}, &out); err == nil || !strings.Contains(err.Error(), "REVIEW_VALUE") {
			t.Fatalf("spec_critic DONE verdict should fail with REVIEW_VALUE, got %v", err)
		}
		if err := Send(t.Context(), Submission{Command: "verdict", Run: j.ID, Verdict: "REQUEST_CHANGES", Finding: "missing prefix"}, &out); err == nil || !strings.Contains(err.Error(), "REVIEW_FINDING") {
			t.Fatalf("spec_critic REQUEST_CHANGES without P0/P1 should fail with REVIEW_FINDING, got %v", err)
		}

		// 3. Valid REQUEST_CHANGES and APPROVE/DEADLOCK/LIMIT via validate leave TokensKnown/CostKnown false.
		for _, sub := range []Submission{
			{Command: "verdict", Run: j.ID, Dir: j.Tree, Verdict: "APPROVE"},
			{Command: "verdict", Run: j.ID, Dir: j.Tree, Verdict: "DEADLOCK"},
			{Command: "verdict", Run: j.ID, Dir: j.Tree, Verdict: "LIMIT"},
			{Command: "verdict", Run: j.ID, Dir: j.Tree, Verdict: "REQUEST_CHANGES", Finding: "P0 Spec requirement 2.4 missing"},
		} {
			res, err := j.validate(sub)
			if err != nil {
				t.Fatalf("spec_critic validate(%s) failed: %v", sub.Verdict, err)
			}
			if res.Verdict != sub.Verdict || res.TokensKnown || res.CostKnown {
				t.Fatalf("spec_critic validate(%s) unexpected result: %+v", sub.Verdict, res)
			}
		}

		// 4. Final verdict over mailbox is accepted cleanly with unmetered telemetry flags false.
		out.Reset()
		if err := Send(t.Context(), Submission{Command: "verdict", Run: j.ID, Verdict: "APPROVE"}, &out); err != nil {
			t.Fatalf("spec_critic verdict APPROVE failed: %v", err)
		}
		accepted := <-mb.accepted
		if accepted.Verdict != "APPROVE" || accepted.TokensKnown || accepted.CostKnown {
			t.Fatalf("accepted spec_critic result unexpected: %+v", accepted)
		}
	})
}

func TestProviderSpecCriticAndTelemetryKnownFlags(t *testing.T) {
	runDriver := func(t *testing.T, j Job, handler http.HandlerFunc) (Result, error) {
		t.Helper()
		dir := t.TempDir()
		t.Chdir(dir)
		if err := os.WriteFile("module.go", []byte("package m\n"), 0600); err != nil {
			t.Fatal(err)
		}
		socket := filepath.Join(dir, "provider.sock")
		l, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		srv := http.Server{Handler: handler}
		go srv.Serve(l)
		defer srv.Close()

		inBytes, err := json.Marshal(j)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = DriverWithSeat(t.Context(), j.Seat, bytes.NewReader(inBytes), &out, socket)
		if err != nil {
			return Result{}, err
		}
		var r Result
		if err := json.Unmarshal(out.Bytes(), &r); err != nil {
			t.Fatalf("decode driver output: %v (%s)", err, out.String())
		}
		return r, nil
	}

	baseJob := func() Job {
		return Job{
			ID:               "sc-drv",
			SHA:              strings.Repeat("c", 40),
			Role:             "spec_critic",
			Seat:             pool[1], // agy/google/gemini-4-neon
			Scope:            []string{"module.go"},
			ReadOnly:         true,
			SpecSnapshotPath: "/state/spec-reviews/SR9/spec.md",
			PlanSnapshotPath: "/state/spec-reviews/SR9/plan.md",
			TaskDoD:          "Verify spec compliance",
			WorkerEvidence:   "tests green",
		}
	}

	// Verify spec_critic prompt instructions include spec verification contract.
	if prompt := instructions(baseJob()); !strings.Contains(prompt, "SpecSnapshotPath") || !strings.Contains(prompt, "APPROVE") {
		t.Fatalf("spec_critic instructions missing expected contract: %s", prompt)
	}

	// 1. Metered provider with usage and explicit non-zero X-DF3-Cost-Micro -> TokensKnown=true, CostKnown=true.
	t.Run("metered_tokens_and_cost", func(t *testing.T) {
		j := baseJob()
		j.MaxCostMicro = 1000
		res, err := runDriver(t, j, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-DF3-Cost-Micro", "450")
			payload, _ := json.Marshal(Result{ID: j.ID, SHA: j.SHA, Verdict: "APPROVE"})
			fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":120,"completion_tokens":35}}`, j.Seat.Model, string(payload))
		})
		if err != nil {
			t.Fatalf("metered spec_critic driver failed: %v", err)
		}
		if res.Verdict != "APPROVE" || !res.TokensKnown || res.TokensIn != 120 || res.TokensOut != 35 || !res.CostKnown || res.CostMicro != 450 {
			t.Fatalf("unexpected metered result: %+v", res)
		}
	})

	// 2. Metered free run with X-DF3-Cost-Micro: "0" and MaxCostMicro == 0 -> TokensKnown=true, CostKnown=true, CostMicro=0.
	t.Run("metered_measured_zero_cost", func(t *testing.T) {
		j := baseJob()
		j.MaxCostMicro = 0
		res, err := runDriver(t, j, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-DF3-Cost-Micro", "0")
			payload, _ := json.Marshal(Result{ID: j.ID, SHA: j.SHA, Verdict: "APPROVE"})
			fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, j.Seat.Model, string(payload))
		})
		if err != nil {
			t.Fatalf("measured zero cost driver failed: %v", err)
		}
		if !res.TokensKnown || res.TokensIn != 10 || res.TokensOut != 5 || !res.CostKnown || res.CostMicro != 0 {
			t.Fatalf("expected measured zero cost (CostKnown=true, CostMicro=0), got %+v", res)
		}
	})

	// 3. Metered tokens with no X-DF3-Cost-Micro header and MaxCostMicro == 0 -> TokensKnown=true, CostKnown=false (ignores spoofed CostKnown from LLM).
	t.Run("tokens_known_cost_unknown_and_no_spoof", func(t *testing.T) {
		j := baseJob()
		j.MaxCostMicro = 0
		res, err := runDriver(t, j, func(w http.ResponseWriter, r *http.Request) {
			// Untrusted LLM attempts to spoof CostKnown=true and CostMicro=99.
			payload, _ := json.Marshal(Result{ID: j.ID, SHA: j.SHA, Verdict: "APPROVE", CostKnown: true, CostMicro: 99})
			fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":42,"completion_tokens":18}}`, j.Seat.Model, string(payload))
		})
		if err != nil {
			t.Fatalf("tokens-known/cost-unknown driver failed: %v", err)
		}
		if !res.TokensKnown || res.TokensIn != 42 || res.TokensOut != 18 || res.CostKnown || res.CostMicro != 0 {
			t.Fatalf("expected TokensKnown=true and CostKnown=false (no spoof), got %+v", res)
		}
	})

	// 4. MaxCostMicro > 0 without X-DF3-Cost-Micro header -> fails closed with ErrDenied.
	t.Run("max_cost_without_header_denied", func(t *testing.T) {
		j := baseJob()
		j.MaxCostMicro = 500
		_, err := runDriver(t, j, func(w http.ResponseWriter, r *http.Request) {
			payload, _ := json.Marshal(Result{ID: j.ID, SHA: j.SHA, Verdict: "APPROVE"})
			fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, j.Seat.Model, string(payload))
		})
		if err != book.ErrDenied {
			t.Fatalf("missing cost header with MaxCostMicro>0 = %v, want ErrDenied", err)
		}
	})

	// 5. HTTP 429 rate-limit -> Verdict=LIMIT with TokensKnown=false, CostKnown=false.
	t.Run("rate_limit_429_unmetered", func(t *testing.T) {
		j := baseJob()
		res, err := runDriver(t, j, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		})
		if err != nil {
			t.Fatalf("429 driver failed: %v", err)
		}
		if res.Verdict != "LIMIT" || res.TokensKnown || res.CostKnown {
			t.Fatalf("expected LIMIT with TokensKnown=false, CostKnown=false, got %+v", res)
		}
	})

	// 6. Ineligible seat (gemini-4-hydrogen) for spec_critic -> ErrDenied.
	t.Run("ineligible_seat_denied", func(t *testing.T) {
		j := baseJob()
		j.Seat = Seat{Provider: "agy", Family: "google", Model: "gemini-4-hydrogen"}
		_, err := runDriver(t, j, func(w http.ResponseWriter, r *http.Request) {
			t.Error("provider server should not be called for ineligible seat")
		})
		if err != book.ErrDenied {
			t.Fatalf("ineligible seat for spec_critic = %v, want ErrDenied", err)
		}
	})
}

func TestHerdrLivePostRebootFinishedPIDZero(t *testing.T) {
	setupLiveCase := func(t *testing.T, modify func(*terminal)) (string, string, string) {
		t.Helper()
		g, j := cliJob(t, Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, "critic")
		l, err := newLaunch(j, *g.Interactive)
		if err != nil {
			t.Fatal(err)
		}
		tk := ticket{Job: j, Terminal: l, Space: g.Space, Nonce: rand.Text(), Wall: time.Hour, Idle: time.Minute}
		path := filepath.Join(g.Dir, j.ID)
		if err := saveTicket(path, tk); err != nil {
			t.Fatal(err)
		}
		b := binding{Address: "t9", PID: 4242}
		bBytes, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		if err := Atomic(path+".terminal", bBytes); err != nil {
			t.Fatal(err)
		}
		pidPath := tk.pidPath(path)
		if err := Atomic(pidPath, []byte("4242")); err != nil {
			t.Fatal(err)
		}
		term := terminal{
			Address: b.Address,
			Name:    j.ID,
			Cwd:     l.Dir,
			State:   "finished",
			PID:     0,
			Argv:    slices.Clone(l.Argv),
			Labels:  tk.labels(),
		}
		if modify != nil {
			modify(&term)
		}
		termJSON, err := json.Marshal(term)
		if err != nil {
			t.Fatal(err)
		}
		binDir := t.TempDir()
		termFile := filepath.Join(binDir, "term.json")
		if err := os.WriteFile(termFile, termJSON, 0600); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\nif [ \"$1\" = \"get\" ]; then cat \"" + termFile + "\"; exit 0; fi\nexit 2\n"
		if err := os.WriteFile(filepath.Join(binDir, "hc"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
		return g.Dir, j.ID, pidPath
	}

	t.Run("finished_pid_zero_strict_match_releases_lease_and_removes_pid", func(t *testing.T) {
		spool, id, pidPath := setupLiveCase(t, nil)
		if Live(spool, id) {
			t.Fatal("expected Live() to release lease for strictly matching finished terminal with PID=0")
		}
		if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
			t.Fatalf("expected pidPath %s to be removed, stat err=%v", pidPath, err)
		}
	})

	toLegacyLabels := func(v *terminal) {
		legacy := make(map[string]string, len(v.Labels))
		for k, val := range v.Labels {
			if strings.HasPrefix(k, "df.") {
				legacy["df3."+strings.TrimPrefix(k, "df.")] = val
			} else {
				legacy[k] = val
			}
		}
		v.Labels = legacy
	}

	t.Run("release_legacy_df3_labels_finished_pid_zero", func(t *testing.T) {
		spool, id, pidPath := setupLiveCase(t, toLegacyLabels)
		if Live(spool, id) {
			t.Fatal("expected Live() to release lease for complete nonce-verified legacy df3.* finished terminal with PID=0")
		}
		if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
			t.Fatalf("expected pidPath %s to be removed for legacy terminal, stat err=%v", pidPath, err)
		}
	})

	mismatchCases := []struct {
		name   string
		modify func(*terminal)
	}{
		{"address_mismatch", func(v *terminal) { v.Address = "t99" }},
		{"name_mismatch", func(v *terminal) { v.Name = "df3-other" }},
		{"cwd_mismatch", func(v *terminal) { v.Cwd = "/tmp/other" }},
		{"argv_mismatch", func(v *terminal) { v.Argv = append(v.Argv, "--extra") }},
		{"nonce_label_mismatch", func(v *terminal) { v.Labels["df.run"] = "wrong-nonce-hash" }},
		{"legacy_nonce_label_mismatch", func(v *terminal) { toLegacyLabels(v); v.Labels["df3.run"] = "wrong-nonce-hash" }},
		{"mixed_tampered_canonical_and_valid_legacy", func(v *terminal) {
			toLegacyLabels(v)
			v.Labels["df.run"] = "wrong-nonce-hash"
		}},
		{"mixed_valid_canonical_and_tampered_legacy", func(v *terminal) {
			v.Labels["df3.run"] = "wrong-nonce-hash"
		}},
		{"space_label_missing", func(v *terminal) { delete(v.Labels, "herdr.space") }},
		{"finished_nonzero_pid_mismatch", func(v *terminal) { v.PID = 9999 }},
		{"live_pid_zero", func(v *terminal) { v.State = "live"; v.PID = 0 }},
		{"live_matching_pid", func(v *terminal) { v.State = "live"; v.PID = 4242 }},
	}
	for _, tc := range mismatchCases {
		t.Run("retain_"+tc.name, func(t *testing.T) {
			spool, id, pidPath := setupLiveCase(t, tc.modify)
			if !Live(spool, id) {
				t.Fatalf("%s: expected Live() to retain lease (return true)", tc.name)
			}
			if _, err := os.Stat(pidPath); err != nil {
				t.Fatalf("%s: expected pidPath %s to remain when lease retained, stat err=%v", tc.name, pidPath, err)
			}
		})
	}
}

func TestHerdrWaitDevinRateLimitAutoRetry(t *testing.T) {
	if devinRateLimitBuffer != 10*time.Second {
		t.Fatalf("default devinRateLimitBuffer = %v, want 10s", devinRateLimitBuffer)
	}
	if strings.TrimSpace(devinRateLimitResumeMsg) == "" {
		t.Fatal("devinRateLimitResumeMsg must be non-empty")
	}

	// Unit tests for screen rate-limit parser.
	for _, tc := range []struct {
		name      string
		screen    string
		wantCount int
		wantDelay time.Duration
		wantOK    bool
	}{
		{"seconds_plural", `{"text":"Reached free model rate limit, will reset in 45 seconds"}`, 1, 45 * time.Second, true},
		{"second_singular", "Reached free model rate limit. reset in 1 second", 1, time.Second, true},
		{"minutes_plural", "Reached free model rate limit\nPlease wait, reset in 2 minutes", 1, 2 * time.Minute, true},
		{"minute_singular", "Reached free model rate limit - reset in 1 minute", 1, time.Minute, true},
		{"three_minutes_cap", "Reached free model rate limit, reset in 3 minutes", 1, 180 * time.Second, true},
		{"over_cap_parsed", "Reached free model rate limit, reset in 4 minutes", 1, 240 * time.Second, true},
		{"multiple_occurrences", "Reached free model rate limit reset in 90 seconds\nok\nReached free model rate limit reset in 15 seconds", 2, 15 * time.Second, true},
		{"no_match", "Working on tests...", 0, 0, false},
	} {
		t.Run("parse_"+tc.name, func(t *testing.T) {
			count, delay, ok := parseDevinRateLimit([]byte(tc.screen))
			if count != tc.wantCount || delay != tc.wantDelay || ok != tc.wantOK {
				t.Fatalf("parseDevinRateLimit = (%d, %v, %v), want (%d, %v, %v)", count, delay, ok, tc.wantCount, tc.wantDelay, tc.wantOK)
			}
		})
	}

	// Speed up buffer for deterministic wait() tests; restore on exit.
	origBuf := devinRateLimitBuffer
	devinRateLimitBuffer = 20 * time.Millisecond
	t.Cleanup(func() { devinRateLimitBuffer = origBuf })

	setupWaitHarness := func(t *testing.T, seat Seat, idle time.Duration, screenPath string) (ticket, binding, *mailbox, string) {
		t.Helper()
		g, j := cliJob(t, seat, "critic")
		l, err := newLaunch(j, *g.Interactive)
		if err != nil {
			t.Fatal(err)
		}
		tk := ticket{Job: j, Terminal: l, Space: g.Space, Nonce: rand.Text(), Wall: 5 * time.Second, Idle: idle}
		b := binding{Address: "t7", PID: 7777}
		term := terminal{Address: b.Address, Name: j.ID, Cwd: l.Dir, State: "live", PID: b.PID, Argv: l.Argv, Labels: tk.labels()}
		termJSON, err := json.Marshal(term)
		if err != nil {
			t.Fatal(err)
		}
		binDir := t.TempDir()
		termFile := filepath.Join(binDir, "term.json")
		logFile := filepath.Join(binDir, "hc.log")
		if err := os.WriteFile(termFile, termJSON, 0600); err != nil {
			t.Fatal(err)
		}
		script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logFile + `"
case "$1" in
get) cat "` + termFile + `" ;;
read) cat "` + screenPath + `" ;;
send) printf '{"ok":true}\n' ;;
*) exit 2 ;;
esac
`
		if err := os.WriteFile(filepath.Join(binDir, "hc"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
		mb := &mailbox{accepted: make(chan Result, 1)}
		return tk, b, mb, logFile
	}

	devinSeat := Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}

	t.Run("retries_sends_resume_resets_idle_and_does_not_refire_same_screen", func(t *testing.T) {
		screenFile := filepath.Join(t.TempDir(), "screen.json")
		if err := os.WriteFile(screenFile, []byte(`{"text":"Reached free model rate limit, reset in 0 seconds"}`), 0600); err != nil {
			t.Fatal(err)
		}
		tk, b, mb, logFile := setupWaitHarness(t, devinSeat, 400*time.Millisecond, screenFile)
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()

		go func() {
			// Wait past tick #1 (400ms) + retry buffer (20ms) + margin, then accept verdict.
			time.Sleep(650 * time.Millisecond)
			mb.accepted <- Result{ID: tk.Job.ID, SHA: tk.Job.SHA, Verdict: "APPROVE"}
		}()

		res, err := tk.wait(ctx, b, mb)
		if err != nil || res.Verdict != "APPROVE" {
			t.Fatalf("wait() = (%+v, %v), want APPROVE", res, err)
		}
		rawLog, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		wantSendLine := "send -- " + b.Address + " " + devinRateLimitResumeMsg
		sends := 0
		for _, line := range strings.Split(string(rawLog), "\n") {
			if strings.HasPrefix(line, "send -- "+b.Address) {
				sends++
				if line != wantSendLine {
					t.Fatalf("hc send line = %q, want non-empty resume message %q", line, wantSendLine)
				}
			}
		}
		if sends != 1 {
			t.Fatalf("expected exactly 1 hc send for single rate-limit occurrence, got %d; log:\n%s", sends, rawLog)
		}
	})

	t.Run("caps_at_3_retries", func(t *testing.T) {
		screenFile := filepath.Join(t.TempDir(), "screen.json")
		if err := os.WriteFile(screenFile, []byte("Reached free model rate limit reset in 0 seconds\n"), 0600); err != nil {
			t.Fatal(err)
		}
		tk, b, mb, logFile := setupWaitHarness(t, devinSeat, 60*time.Millisecond, screenFile)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()

		go func() {
			for i := range 3 {
				time.Sleep(90 * time.Millisecond)
				body := strings.Repeat("Reached free model rate limit reset in 0 seconds\n", i+2)
				_ = os.WriteFile(screenFile, []byte(body), 0600)
			}
			time.Sleep(150 * time.Millisecond)
			mb.accepted <- Result{ID: tk.Job.ID, SHA: tk.Job.SHA, Verdict: "APPROVE"}
		}()

		res, err := tk.wait(ctx, b, mb)
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unexpected wait error: %v", err)
		}
		_ = res
		rawLog, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		wantSendLine := "send -- " + b.Address + " " + devinRateLimitResumeMsg
		sends := 0
		for _, line := range strings.Split(string(rawLog), "\n") {
			if strings.HasPrefix(line, "send -- "+b.Address) {
				sends++
				if line != wantSendLine {
					t.Fatalf("hc send line = %q, want non-empty resume message %q", line, wantSendLine)
				}
			}
		}
		if sends != 3 {
			t.Fatalf("expected exactly 3 hc send retries (cap), got %d; log:\n%s", sends, rawLog)
		}
	})

	t.Run("skips_when_delay_over_180s", func(t *testing.T) {
		screenFile := filepath.Join(t.TempDir(), "screen.json")
		if err := os.WriteFile(screenFile, []byte("Reached free model rate limit, reset in 181 seconds"), 0600); err != nil {
			t.Fatal(err)
		}
		tk, b, mb, logFile := setupWaitHarness(t, devinSeat, 120*time.Millisecond, screenFile)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		_, err := tk.wait(ctx, b, mb)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected idle DeadlineExceeded when delay > 180s, got %v", err)
		}
		rawLog, _ := os.ReadFile(logFile)
		if strings.Contains(string(rawLog), "send -- ") {
			t.Fatalf("must not call hc send when delay > 180s; log:\n%s", rawLog)
		}
	})

	t.Run("skips_when_ctx_lacks_time", func(t *testing.T) {
		screenFile := filepath.Join(t.TempDir(), "screen.json")
		if err := os.WriteFile(screenFile, []byte("Reached free model rate limit, reset in 10 seconds"), 0600); err != nil {
			t.Fatal(err)
		}
		tk, b, mb, logFile := setupWaitHarness(t, devinSeat, 50*time.Millisecond, screenFile)
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := tk.wait(ctx, b, mb)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded when ctx lacks time, got %v", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("wait() should not block when ctx lacks time for delay+buffer")
		}
		rawLog, _ := os.ReadFile(logFile)
		if strings.Contains(string(rawLog), "send -- ") {
			t.Fatalf("must not call hc send when ctx lacks time; log:\n%s", rawLog)
		}
	})

	t.Run("interruptible_by_accepted_during_wait", func(t *testing.T) {
		screenFile := filepath.Join(t.TempDir(), "screen.json")
		if err := os.WriteFile(screenFile, []byte("Reached free model rate limit, reset in 3 seconds"), 0600); err != nil {
			t.Fatal(err)
		}
		tk, b, mb, logFile := setupWaitHarness(t, devinSeat, 50*time.Millisecond, screenFile)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		go func() {
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if raw, err := os.ReadFile(logFile); err == nil && strings.Contains(string(raw), "read --json") {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(30 * time.Millisecond)
			mb.accepted <- Result{ID: tk.Job.ID, SHA: tk.Job.SHA, Verdict: "APPROVE"}
		}()

		start := time.Now()
		res, err := tk.wait(ctx, b, mb)
		if err != nil || res.Verdict != "APPROVE" {
			t.Fatalf("expected interrupted APPROVE, got (%+v, %v)", res, err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("wait() was not interrupted promptly by m.accepted: elapsed=%v", time.Since(start))
		}
		rawLog, _ := os.ReadFile(logFile)
		if strings.Contains(string(rawLog), "send -- ") {
			t.Fatalf("must not call hc send when interrupted by m.accepted; log:\n%s", rawLog)
		}
	})

	t.Run("interruptible_by_ctx_cancel_during_wait", func(t *testing.T) {
		screenFile := filepath.Join(t.TempDir(), "screen.json")
		if err := os.WriteFile(screenFile, []byte("Reached free model rate limit, reset in 3 seconds"), 0600); err != nil {
			t.Fatal(err)
		}
		tk, b, mb, logFile := setupWaitHarness(t, devinSeat, 50*time.Millisecond, screenFile)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		go func() {
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if raw, err := os.ReadFile(logFile); err == nil && strings.Contains(string(raw), "read --json") {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		_, err := tk.wait(ctx, b, mb)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("wait() was not interrupted promptly by ctx cancel: elapsed=%v", time.Since(start))
		}
		rawLog, _ := os.ReadFile(logFile)
		if strings.Contains(string(rawLog), "send -- ") {
			t.Fatalf("must not call hc send when interrupted by ctx cancel; log:\n%s", rawLog)
		}
	})

	t.Run("non_devin_seat_ignores_rate_limit", func(t *testing.T) {
		screenFile := filepath.Join(t.TempDir(), "screen.json")
		if err := os.WriteFile(screenFile, []byte("Reached free model rate limit, reset in 0 seconds"), 0600); err != nil {
			t.Fatal(err)
		}
		agySeat := Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
		tk, b, mb, logFile := setupWaitHarness(t, agySeat, 120*time.Millisecond, screenFile)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		_, err := tk.wait(ctx, b, mb)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected idle DeadlineExceeded for non-devin seat, got %v", err)
		}
		rawLog, _ := os.ReadFile(logFile)
		if strings.Contains(string(rawLog), "send -- ") {
			t.Fatalf("non-devin seat must never call hc send on rate-limit text; log:\n%s", rawLog)
		}
	})
}

func TestHerdrWaitDevinNoResponseAutoNudge(t *testing.T) {
	if devinNoResponseSettleDelay != 2*time.Second {
		t.Fatalf("default devinNoResponseSettleDelay = %v, want 2s", devinNoResponseSettleDelay)
	}
	if devinNoResponseMaxRetries != 3 {
		t.Fatalf("devinNoResponseMaxRetries = %d, want 3", devinNoResponseMaxRetries)
	}
	origDelay := devinNoResponseSettleDelay
	devinNoResponseSettleDelay = 20 * time.Millisecond
	t.Cleanup(func() { devinNoResponseSettleDelay = origDelay })

	setupHarness := func(t *testing.T, seat Seat, idle time.Duration, screenPath string) (ticket, binding, *mailbox, string) {
		t.Helper()
		g, j := cliJob(t, seat, "critic")
		l, err := newLaunch(j, *g.Interactive)
		if err != nil {
			t.Fatal(err)
		}
		tk := ticket{Job: j, Terminal: l, Space: g.Space, Nonce: rand.Text(), Wall: 5 * time.Second, Idle: idle}
		b := binding{Address: "t8", PID: 8888}
		term := terminal{Address: b.Address, Name: j.ID, Cwd: l.Dir, State: "live", PID: b.PID, Argv: l.Argv, Labels: tk.labels()}
		termJSON, err := json.Marshal(term)
		if err != nil {
			t.Fatal(err)
		}
		binDir := t.TempDir()
		termFile := filepath.Join(binDir, "term.json")
		logFile := filepath.Join(binDir, "hc.log")
		if err := os.WriteFile(termFile, termJSON, 0600); err != nil {
			t.Fatal(err)
		}
		script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logFile + `"
case "$1" in
get) cat "` + termFile + `" ;;
read) cat "` + screenPath + `" ;;
send) printf '{"ok":true}\n' ;;
*) exit 2 ;;
esac
`
		if err := os.WriteFile(filepath.Join(binDir, "hc"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
		mb := &mailbox{accepted: make(chan Result, 1)}
		return tk, b, mb, logFile
	}

	devinSeat := Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}

	t.Run("dedupes_same_screen_resets_idle_and_accepts", func(t *testing.T) {
		screenFile := filepath.Join(t.TempDir(), "screen.json")
		if err := os.WriteFile(screenFile, []byte(`{"text":"Error: Model returned no response"}`), 0600); err != nil {
			t.Fatal(err)
		}
		// wait polls at most once a second. Give repeated reads slack under
		// -race, and don't let acceptance interrupt a potential second nudge.
		tk, b, mb, logFile := setupHarness(t, devinSeat, 3*time.Second, screenFile)
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		defer cancel()

		go func() {
			poll := time.NewTicker(10 * time.Millisecond)
			defer poll.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-poll.C:
					log, _ := os.ReadFile(logFile)
					if bytes.Count(log, []byte("get --json")) >= 3 {
						mb.accepted <- Result{ID: tk.Job.ID, SHA: tk.Job.SHA, Verdict: "APPROVE"}
						return
					}
				}
			}
		}()

		res, err := tk.wait(ctx, b, mb)
		if err != nil || res.Verdict != "APPROVE" {
			t.Fatalf("wait() = (%+v, %v), want APPROVE", res, err)
		}
		rawLog, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		if reads := bytes.Count(rawLog, []byte("read --json")); reads < 2 {
			t.Fatalf("expected at least two polls of the unchanged screen, got %d", reads)
		}
		wantSend := "send -- " + b.Address + " " + devinNoResponseResumeMsg
		sends := 0
		for _, line := range strings.Split(string(rawLog), "\n") {
			if strings.HasPrefix(line, "send -- "+b.Address) {
				sends++
				if line != wantSend {
					t.Fatalf("hc send line = %q, want %q", line, wantSend)
				}
			}
		}
		if sends != 1 {
			t.Fatalf("expected exactly 1 no-response nudge, got %d; log:\n%s", sends, rawLog)
		}
	})

	t.Run("caps_at_3_nudges", func(t *testing.T) {
		screenFile := filepath.Join(t.TempDir(), "screen.json")
		if err := os.WriteFile(screenFile, []byte("Model returned no response\n"), 0600); err != nil {
			t.Fatal(err)
		}
		tk, b, mb, logFile := setupHarness(t, devinSeat, 120*time.Millisecond, screenFile)
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()

		go func() {
			for i := range 4 {
				time.Sleep(160 * time.Millisecond)
				body := strings.Repeat("Model returned no response\n", i+2)
				_ = os.WriteFile(screenFile, []byte(body), 0600)
			}
			time.Sleep(250 * time.Millisecond)
			mb.accepted <- Result{ID: tk.Job.ID, SHA: tk.Job.SHA, Verdict: "APPROVE"}
		}()

		_, err := tk.wait(ctx, b, mb)
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unexpected wait error: %v", err)
		}
		rawLog, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		sends := 0
		for _, line := range strings.Split(string(rawLog), "\n") {
			if strings.HasPrefix(line, "send -- "+b.Address) {
				sends++
			}
		}
		if sends != 3 {
			t.Fatalf("expected exactly 3 no-response nudges (cap), got %d; log:\n%s", sends, rawLog)
		}
	})

	t.Run("non_devin_ignores_no_response", func(t *testing.T) {
		screenFile := filepath.Join(t.TempDir(), "screen.json")
		if err := os.WriteFile(screenFile, []byte("Model returned no response\n"), 0600); err != nil {
			t.Fatal(err)
		}
		agySeat := Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
		tk, b, mb, logFile := setupHarness(t, agySeat, 120*time.Millisecond, screenFile)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		_, err := tk.wait(ctx, b, mb)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected idle DeadlineExceeded for non-devin seat, got %v", err)
		}
		rawLog, _ := os.ReadFile(logFile)
		if strings.Contains(string(rawLog), "send -- ") {
			t.Fatalf("non-devin seat must never nudge on no-response text; log:\n%s", rawLog)
		}
	})
}

func setupLaunchEnvHC(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	// Fake hc implementing JSON-RPC hello + machine.exec returning env var names + PATH.
	fakeHC := filepath.Join(binDir, "hc")
	hcScript := `#!/usr/bin/env python3
import base64, json, sys
for line in sys.stdin:
    req = json.loads(line)
    if req["method"] == "hello":
        print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": {"ok": True}}), flush=True)
    elif req["method"] == "machine.exec":
        out = base64.b64encode(b"SECRET_KEY\nAGENT_CATALOG_ROOT\n/usr/bin:/bin\n").decode("ascii")
        print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": {"code": 0, "stdout": out, "truncated": False}}), flush=True)
`
	if err := os.WriteFile(fakeHC, []byte(hcScript), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	return binDir
}

func TestLaunchEnvExportsBaseSHAAndAgentCatalogRoot(t *testing.T) {
	binDir := setupLaunchEnvHC(t)
	t.Setenv("AGENT_CATALOG_ROOT", "")
	hostHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", hostHome)
	catalogDir := filepath.Join(hostHome, ".local", "share", "agent-catalog")
	makeStage5Catalog(t, catalogDir)

	cliHome := t.TempDir()
	runnerDir := t.TempDir()
	cfg := Interactive{
		Home:        cliHome,
		Bin:         filepath.Join(binDir, "dfc"),
		PiRunnerBin: filepath.Join(runnerDir, "pi-runner"),
	}
	j := Job{ID: "df3-envtest", Tree: t.TempDir(), SHA: strings.Repeat("a", 40), BaseBranch: "release/stable"}

	// The verified controller catalog is exported even though the seat has a different HOME.
	env, err := launchEnv(t.Context(), cfg, j, "/tmp/test.sock")
	if err != nil {
		t.Fatalf("launchEnv failed: %v", err)
	}
	if env["DF_RUN_ID"] != j.ID || env["DF3_RUN_ID"] != j.ID {
		t.Fatalf("RUN_ID mismatch: DF_RUN_ID=%q DF3_RUN_ID=%q want %q", env["DF_RUN_ID"], env["DF3_RUN_ID"], j.ID)
	}
	if env["DF_RUN_RECEIPT"] != "/tmp/test.sock" || env["DF3_RUN_RECEIPT"] != "/tmp/test.sock" {
		t.Fatalf("RUN_RECEIPT mismatch: DF_RUN_RECEIPT=%q DF3_RUN_RECEIPT=%q want %q", env["DF_RUN_RECEIPT"], env["DF3_RUN_RECEIPT"], "/tmp/test.sock")
	}
	if env["DF_BASE_SHA"] != j.SHA || env["DF3_BASE_SHA"] != j.SHA {
		t.Fatalf("BASE_SHA mismatch: DF_BASE_SHA=%q DF3_BASE_SHA=%q want %q", env["DF_BASE_SHA"], env["DF3_BASE_SHA"], j.SHA)
	}
	if env["DF_BASE_BRANCH"] != j.BaseBranch || env["DF3_BASE_BRANCH"] != j.BaseBranch {
		t.Fatalf("BASE_BRANCH mismatch: DF_BASE_BRANCH=%q DF3_BASE_BRANCH=%q want %q", env["DF_BASE_BRANCH"], env["DF3_BASE_BRANCH"], j.BaseBranch)
	}
	if _, ok := env["DF_COMPARE_BASE_SHA"]; ok {
		t.Fatal("unexpected comparison base")
	}
	j.Role, j.CompareBaseSHA = "simplify_check", strings.Repeat("b", 40)
	env, err = launchEnv(t.Context(), cfg, j, "/tmp/test.sock")
	if err != nil || env["DF_COMPARE_BASE_SHA"] != j.CompareBaseSHA || env["DF_BASE_SHA"] != j.SHA {
		t.Fatalf("comparison SHA lost or replaced base: %v", err)
	}
	if env["AGENT_CATALOG_ROOT"] != catalogDir {
		t.Fatalf("AGENT_CATALOG_ROOT = %q, want %q", env["AGENT_CATALOG_ROOT"], catalogDir)
	}
	if !strings.Contains(env["PATH"], runnerDir) {
		t.Fatalf("PATH missing PiRunnerBin dir %q: %q", runnerDir, env["PATH"])
	}
	if env["SECRET_KEY"] != "" {
		t.Fatalf("unexpected inherited SECRET_KEY=%q", env["SECRET_KEY"])
	}

	// Even a symlink to the same valid catalog is not a trusted root.
	if err := os.Rename(catalogDir, catalogDir+"-real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(catalogDir+"-real", catalogDir); err != nil {
		t.Fatal(err)
	}
	if env, err := launchEnv(t.Context(), cfg, j, "/tmp/test.sock"); env != nil || !strings.HasPrefix(fault.Text(err, ""), "CATALOG_SKILL_INVALID · ") {
		t.Fatalf("launchEnv accepted a symlinked catalog root: %v", err)
	}
}

func TestStage5CatalogRootSelection(t *testing.T) {
	setupLaunchEnvHC(t)
	cfg := Interactive{Home: t.TempDir()}
	j := Job{Task: "T5", Role: "spec_critic", Seat: pool[1], Tree: t.TempDir(), ReadOnly: true, Effort: "high"}
	home, badHome := t.TempDir(), t.TempDir()
	defaultRoot := filepath.Join(home, ".local/share/agent-catalog")
	defaultRelease := makeStage5Catalog(t, defaultRoot)
	badRoot := filepath.Join(badHome, ".local/share/agent-catalog")
	if err := os.MkdirAll(filepath.Join(badRoot, "current"), 0700); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	override := filepath.Join(parent, "store")
	release := makeStage5Catalog(t, override)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	viaAlias := filepath.Join(alias, "store")
	for _, tc := range []struct {
		name, home, override, wantRoot, wantRelease string
		invalid                                     bool
	}{
		{"override_beats_invalid_home", badHome, viaAlias, override, release, false},
		{"override_beats_valid_home", home, viaAlias, override, release, false},
		{"invalid_override_no_fallback", home, badRoot, "", "", true},
		{"missing_override_no_fallback", home, filepath.Join(parent, "missing"), "", "", true},
		{"invalid_default", badHome, "", "", "", true},
		{"valid_default", home, "", defaultRoot, defaultRelease, false},
		{"absent", t.TempDir(), "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", tc.home)
			t.Setenv("AGENT_CATALOG_ROOT", tc.override)
			l, launchErr := newLaunch(j, cfg)
			env, envErr := launchEnv(t.Context(), cfg, j, "/tmp/test.sock")
			if tc.invalid {
				if l != nil || env != nil || !strings.HasPrefix(fault.Text(launchErr, ""), "CATALOG_SKILL_INVALID · ") ||
					!strings.HasPrefix(fault.Text(envErr, ""), "CATALOG_SKILL_INVALID · ") {
					t.Fatalf("expected both launches to fail closed: newLaunch=%v, launchEnv=%v", launchErr, envErr)
				}
				return
			}
			if launchErr != nil || envErr != nil {
				t.Fatalf("newLaunch=%v, launchEnv=%v", launchErr, envErr)
			}
			prompt := l.Argv[len(l.Argv)-1]
			root, present := env["AGENT_CATALOG_ROOT"]
			if root != tc.wantRoot || present != (tc.wantRoot != "") {
				t.Fatalf("launchEnv root=%q present=%t, want %q", root, present, tc.wantRoot)
			}
			if !present {
				if root, release, configured, err := ResolveVerifiedCatalog(); err != nil || configured || root != "" || release != "" || strings.Contains(prompt, "SKILL.md") {
					t.Fatalf("absent catalog: (%q, %q, %t, %v), prompt=%s", root, release, configured, err, prompt)
				}
			} else if !strings.Contains(prompt, filepath.Join(tc.wantRelease, "library/ops/review/SKILL.md")) || strings.Contains(prompt, "/current/") {
				t.Fatalf("prompt did not use the verified release of %s: %s", root, prompt)
			}
		})
	}
}

func hasArgSeq(args []string, seq ...string) bool {
	if len(seq) == 0 || len(args) < len(seq) {
		return false
	}
	for i := 0; i <= len(args)-len(seq); i++ {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

func TestRuntimeLaunchersDualExportDFAndDF3Env(t *testing.T) {
	t.Run("core_launchEnv", func(t *testing.T) {
		binDir := t.TempDir()
		fakeHC := filepath.Join(binDir, "hc")
		hcScript := `#!/usr/bin/env python3
import base64, json, sys
for line in sys.stdin:
    req = json.loads(line)
    if req["method"] == "hello":
        print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": {"ok": True}}), flush=True)
    elif req["method"] == "machine.exec":
        names = "\n".join([
            "SECRET_KEY",
            "DF_OWNER_KEY",
            "DF3_OWNER_KEY",
            "DF_RUN_PROOF",
            "DF3_RUN_PROOF",
            "DF_RUN_ID",
            "DF3_RUN_ID",
            "DF_RUN_RECEIPT",
            "DF3_RUN_RECEIPT",
            "DF_BASE_SHA",
            "DF3_BASE_SHA",
            "DF_BASE_BRANCH",
            "DF3_BASE_BRANCH",
            "/usr/bin:/bin",
        ]) + "\n"
        out = base64.b64encode(names.encode("ascii")).decode("ascii")
        print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": {"code": 0, "stdout": out, "truncated": False}}), flush=True)
`
		if err := os.WriteFile(fakeHC, []byte(hcScript), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

		cfg := Interactive{Home: t.TempDir(), Bin: filepath.Join(binDir, "dfc")}
		j := Job{
			ID:         "df3-dualcore",
			Tree:       t.TempDir(),
			SHA:        strings.Repeat("b", 40),
			BaseBranch: "release/v2",
		}
		sock := "/tmp/df-dualcore.sock"
		env, err := launchEnv(t.Context(), cfg, j, sock)
		if err != nil {
			t.Fatalf("launchEnv failed: %v", err)
		}

		wantPairs := []struct {
			canonical string
			legacy    string
			want      string
		}{
			{"DF_RUN_ID", "DF3_RUN_ID", j.ID},
			{"DF_RUN_RECEIPT", "DF3_RUN_RECEIPT", sock},
			{"DF_BASE_SHA", "DF3_BASE_SHA", j.SHA},
			{"DF_BASE_BRANCH", "DF3_BASE_BRANCH", j.BaseBranch},
		}
		for _, p := range wantPairs {
			if env[p.canonical] != p.want {
				t.Errorf("%s = %q, want %q", p.canonical, env[p.canonical], p.want)
			}
			if env[p.legacy] != p.want {
				t.Errorf("%s = %q, want %q", p.legacy, env[p.legacy], p.want)
			}
		}
		for _, scrubbed := range []string{"SECRET_KEY", "DF_OWNER_KEY", "DF3_OWNER_KEY", "DF_RUN_PROOF", "DF3_RUN_PROOF"} {
			if env[scrubbed] != "" {
				t.Errorf("inherited %s was not scrubbed: %q", scrubbed, env[scrubbed])
			}
		}
	})

	t.Run("herdr_interact", func(t *testing.T) {
		g, j := cliJob(t, Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}, "worker")
		j.BaseBranch = "release/herdr"
		g.Wall = 5 * time.Second
		g.Idle = 50 * time.Millisecond

		binDir := t.TempDir()
		capturedPath := filepath.Join(binDir, "terminal-run-params.json")
		fakeHC := filepath.Join(binDir, "hc")
		hcScript := `#!/usr/bin/env python3
import base64, json, os, sys
captured = ` + fmt.Sprintf("%q", capturedPath) + `
args = sys.argv[1:]
if args and args[0] == "connect":
    for line in sys.stdin:
        req = json.loads(line)
        m = req["method"]
        if m == "hello":
            print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": {"ok": True}}), flush=True)
        elif m == "machine.exec":
            out = base64.b64encode(b"SECRET_KEY\nDF_RUN_PROOF\nDF3_RUN_PROOF\n/usr/bin:/bin\n").decode("ascii")
            print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": {"code": 0, "stdout": out, "truncated": False}}), flush=True)
        elif m == "terminal.run":
            with open(captured, "w") as f:
                json.dump(req["params"], f)
            print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": {"address": "tdual1234", "pid": 4242}}), flush=True)
elif args and args[0] == "get":
    with open(captured) as f:
        p = json.load(f)
    print(json.dumps({
        "address": "tdual1234",
        "name": p["name"],
        "cwd": p["cwd"],
        "state": "finished",
        "pid": 4242,
        "argv": p["argv"],
        "labels": p["labels"],
    }), flush=True)
else:
    sys.exit(2)
`
		if err := os.WriteFile(fakeHC, []byte(hcScript), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

		tk := ticket{
			Job:   j,
			Space: g.Space,
			Nonce: rand.Text(),
			Wall:  g.Wall,
			Idle:  g.Idle,
		}
		path := filepath.Join(g.Dir, j.ID)
		_, err := g.interact(t.Context(), tk, path)
		if err != nil {
			t.Fatalf("interact failed: %v", err)
		}

		raw, err := os.ReadFile(capturedPath)
		if err != nil {
			t.Fatalf("read captured terminal.run params: %v", err)
		}
		var captured struct {
			Argv []string          `json:"argv"`
			Env  map[string]string `json:"env"`
		}
		if err := json.Unmarshal(raw, &captured); err != nil {
			t.Fatalf("unmarshal captured params: %v", err)
		}

		proof := captured.Env["DF_RUN_PROOF"]
		if proof == "" {
			t.Fatal("missing DF_RUN_PROOF in terminal.run env")
		}
		if captured.Env["DF3_RUN_PROOF"] != proof {
			t.Fatalf("DF3_RUN_PROOF != DF_RUN_PROOF (len %d vs %d)", len(captured.Env["DF3_RUN_PROOF"]), len(proof))
		}
		for _, arg := range captured.Argv {
			if strings.Contains(arg, proof) {
				t.Fatal("DF_RUN_PROOF leaked into terminal.run argv")
			}
		}
		if captured.Env["DF_RUN_ID"] != j.ID || captured.Env["DF3_RUN_ID"] != j.ID {
			t.Fatalf("RUN_ID mismatch: DF=%q DF3=%q want %q", captured.Env["DF_RUN_ID"], captured.Env["DF3_RUN_ID"], j.ID)
		}
		sock := captured.Env["DF_RUN_RECEIPT"]
		if sock == "" || !filepath.IsAbs(sock) || filepath.Dir(sock) != g.Interactive.Root || captured.Env["DF3_RUN_RECEIPT"] != sock {
			t.Fatalf("RUN_RECEIPT mismatch: DF=%q DF3=%q want dir %q", sock, captured.Env["DF3_RUN_RECEIPT"], g.Interactive.Root)
		}
		if captured.Env["DF_BASE_SHA"] != j.SHA || captured.Env["DF3_BASE_SHA"] != j.SHA {
			t.Fatalf("BASE_SHA mismatch: DF=%q DF3=%q want %q", captured.Env["DF_BASE_SHA"], captured.Env["DF3_BASE_SHA"], j.SHA)
		}
		if captured.Env["DF_BASE_BRANCH"] != j.BaseBranch || captured.Env["DF3_BASE_BRANCH"] != j.BaseBranch {
			t.Fatalf("BASE_BRANCH mismatch: DF=%q DF3=%q want %q", captured.Env["DF_BASE_BRANCH"], captured.Env["DF3_BASE_BRANCH"], j.BaseBranch)
		}
		if captured.Env["SECRET_KEY"] != "" {
			t.Fatalf("unexpected inherited SECRET_KEY=%q", captured.Env["SECRET_KEY"])
		}
	})

	t.Run("docker_check_artifacts", func(t *testing.T) {
		binDir := t.TempDir()
		fakeDocker := filepath.Join(binDir, "docker")
		dockerScript := `#!/bin/sh
if [ "$1" = "info" ]; then
    printf '["name=seccomp","name=rootless"]\n'
    exit 0
fi
exit 0
`
		if err := os.WriteFile(fakeDocker, []byte(dockerScript), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
		t.Setenv("DOCKER_HOST", "unix:///dev/null")

		tree, sha := repo(t)
		image := "sha256:" + strings.Repeat("a", 64)

		artifactsDir := filepath.Join(t.TempDir(), "artifacts-run-1")
		tk := ticket{
			Job: Job{
				ID:        "df3-dockerchk",
				Role:      "check",
				ReadOnly:  true,
				Tree:      tree,
				SHA:       sha,
				Args:      []string{"command", "true"},
				Artifacts: artifactsDir,
			},
			Image: image,
			Nonce: "nonce123",
			Wall:  30 * time.Second,
		}
		cmd, err := docker(t.Context(), tk)
		if err != nil {
			t.Fatalf("docker() failed: %v", err)
		}
		if !hasArgSeq(cmd.Args, "--mount", "type=bind,src="+artifactsDir+",dst=/artifacts") {
			t.Fatalf("docker args missing artifacts bind mount: %v", cmd.Args)
		}
		if !hasArgSeq(cmd.Args, "-e", "DF_ARTIFACTS=/artifacts") {
			t.Fatalf("docker args missing -e DF_ARTIFACTS=/artifacts: %v", cmd.Args)
		}
		if !hasArgSeq(cmd.Args, "-e", "DF3_ARTIFACTS=/artifacts") {
			t.Fatalf("docker args missing -e DF3_ARTIFACTS=/artifacts: %v", cmd.Args)
		}

		// Also verify sandbox() dispatches to docker() when Image is set.
		artifactsViaSandbox := filepath.Join(t.TempDir(), "artifacts-run-2")
		tk.Job.Artifacts = artifactsViaSandbox
		cmdViaSandbox, err := sandbox(t.Context(), tk)
		if err != nil {
			t.Fatalf("sandbox(docker) failed: %v", err)
		}
		if !hasArgSeq(cmdViaSandbox.Args, "-e", "DF_ARTIFACTS=/artifacts") || !hasArgSeq(cmdViaSandbox.Args, "-e", "DF3_ARTIFACTS=/artifacts") {
			t.Fatalf("sandbox(docker) missing dual ARTIFACTS env: %v", cmdViaSandbox.Args)
		}

		// Without Artifacts configured, neither env var should be exported.
		tk.Job.Artifacts = ""
		cmdNoArt, err := docker(t.Context(), tk)
		if err != nil {
			t.Fatalf("docker(no artifacts) failed: %v", err)
		}
		if hasArgSeq(cmdNoArt.Args, "-e", "DF_ARTIFACTS=/artifacts") || hasArgSeq(cmdNoArt.Args, "-e", "DF3_ARTIFACTS=/artifacts") {
			t.Fatalf("docker(no artifacts) unexpectedly exported ARTIFACTS env: %v", cmdNoArt.Args)
		}
	})

	t.Run("sandbox_bwrap_check_artifacts", func(t *testing.T) {
		tree, sha := repo(t)
		artifactsDir := filepath.Join(t.TempDir(), "artifacts-bwrap-1")
		tk := ticket{
			Job: Job{
				ID:        "df3-bwrapchk",
				Role:      "check",
				ReadOnly:  true,
				Tree:      tree,
				SHA:       sha,
				Args:      []string{"command", "true"},
				Artifacts: artifactsDir,
			},
			Nonce: "nonce456",
			Wall:  30 * time.Second,
		}
		cmd, err := sandbox(t.Context(), tk)
		if err != nil {
			t.Fatalf("sandbox() failed: %v", err)
		}
		if !hasArgSeq(cmd.Args, "--bind", artifactsDir, "/artifacts") {
			t.Fatalf("sandbox args missing artifacts bind: %v", cmd.Args)
		}
		if !hasArgSeq(cmd.Args, "--setenv", "DF_ARTIFACTS", "/artifacts") {
			t.Fatalf("sandbox args missing --setenv DF_ARTIFACTS /artifacts: %v", cmd.Args)
		}
		if !hasArgSeq(cmd.Args, "--setenv", "DF3_ARTIFACTS", "/artifacts") {
			t.Fatalf("sandbox args missing --setenv DF3_ARTIFACTS /artifacts: %v", cmd.Args)
		}

		// Without Artifacts configured, neither env var should be exported.
		tk.Job.Artifacts = ""
		cmdNoArt, err := sandbox(t.Context(), tk)
		if err != nil {
			t.Fatalf("sandbox(no artifacts) failed: %v", err)
		}
		if hasArgSeq(cmdNoArt.Args, "--setenv", "DF_ARTIFACTS", "/artifacts") || hasArgSeq(cmdNoArt.Args, "--setenv", "DF3_ARTIFACTS", "/artifacts") {
			t.Fatalf("sandbox(no artifacts) unexpectedly exported ARTIFACTS env: %v", cmdNoArt.Args)
		}
	})
}

func TestSubmitEnvCompatStrict(t *testing.T) {
	t.Run("helper_matrix", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			primary string
			legacy  string
			want    string
			wantOK  bool
		}{
			{"both_empty", "", "", "", true},
			{"canonical_only", "canon", "", "canon", true},
			{"legacy_only", "", "leg", "leg", true},
			{"both_equal", "same", "same", "same", true},
			{"divergent", "canon-secret", "legacy-secret", "", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("DF_TEST_COMPAT", tc.primary)
				t.Setenv("DF3_TEST_COMPAT", tc.legacy)
				got, ok := envCompatStrict("DF_TEST_COMPAT", "DF3_TEST_COMPAT")
				if ok != tc.wantOK || got != tc.want {
					t.Fatalf("envCompatStrict(%q, %q) = (%q, %v), want (%q, %v)", tc.primary, tc.legacy, got, ok, tc.want, tc.wantOK)
				}
			})
		}
	})

	clearSubmitEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"DF_RUN_ID", "DF3_RUN_ID",
			"DF_RUN_RECEIPT", "DF3_RUN_RECEIPT",
			"DF_RUN_PROOF", "DF3_RUN_PROOF",
			"DF_BASE_SHA", "DF3_BASE_SHA",
			"DF_CONFINED_GIT", "DF3_CONFINED_GIT",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("send_and_confined_bundle_compat_and_conflicts", func(t *testing.T) {
		g, j := cliJob(t, Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}, "worker")
		j.Scope = []string{"file.txt"}
		j.ScopeMode = "strict"
		m, err := openMailbox(t.Context(), g.Interactive.Root, filepath.Join(g.Dir, j.ID), ticket{Job: j, Nonce: rand.Text()})
		if err != nil {
			t.Fatal(err)
		}
		defer m.stop()
		t.Chdir(j.Tree)

		// 1. Canonical-only DF_* succeeds.
		clearSubmitEnv(t)
		t.Setenv("DF_RUN_ID", j.ID)
		t.Setenv("DF_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF_RUN_PROOF", m.key)
		var buf bytes.Buffer
		if err := Send(t.Context(), Submission{Command: "context", Run: j.ID}, &buf); err != nil {
			t.Fatalf("canonical-only Send(context) failed: %v", err)
		}

		// 2. Legacy-only DF3_* succeeds.
		clearSubmitEnv(t)
		t.Setenv("DF3_RUN_ID", j.ID)
		t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF3_RUN_PROOF", m.key)
		buf.Reset()
		if err := Send(t.Context(), Submission{Command: "context", Run: j.ID}, &buf); err != nil {
			t.Fatalf("legacy-only Send(context) failed: %v", err)
		}

		// 3. Equal DF_* and DF3_* succeeds.
		clearSubmitEnv(t)
		t.Setenv("DF_RUN_ID", j.ID)
		t.Setenv("DF3_RUN_ID", j.ID)
		t.Setenv("DF_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF_RUN_PROOF", m.key)
		t.Setenv("DF3_RUN_PROOF", m.key)
		t.Setenv("DF_CONFINED_GIT", "0")
		t.Setenv("DF3_CONFINED_GIT", "0")
		buf.Reset()
		if err := Send(t.Context(), Submission{Command: "context", Run: j.ID}, &buf); err != nil {
			t.Fatalf("equal DF_*/DF3_* Send(context) failed: %v", err)
		}

		// 4. Divergent RUN_ID, RUN_RECEIPT, RUN_PROOF, CONFINED_GIT fail closed RUN_ENV with 0 secret leak.
		const secretA = "proof-secret-canonical-alpha"
		const secretB = "proof-secret-legacy-beta"
		for _, tc := range []struct {
			name string
			env  map[string]string
		}{
			{
				name: "divergent_run_id",
				env: map[string]string{
					"DF_RUN_ID": j.ID, "DF3_RUN_ID": "df3-other-id",
					"DF_RUN_RECEIPT": m.Addr().String(), "DF_RUN_PROOF": m.key,
				},
			},
			{
				name: "divergent_run_receipt",
				env: map[string]string{
					"DF_RUN_ID":      j.ID,
					"DF_RUN_RECEIPT": m.Addr().String(), "DF3_RUN_RECEIPT": "/tmp/other.sock",
					"DF_RUN_PROOF": m.key,
				},
			},
			{
				name: "divergent_run_proof",
				env: map[string]string{
					"DF_RUN_ID": j.ID, "DF_RUN_RECEIPT": m.Addr().String(),
					"DF_RUN_PROOF": secretA, "DF3_RUN_PROOF": secretB,
				},
			},
			{
				name: "divergent_confined_git",
				env: map[string]string{
					"DF_RUN_ID": j.ID, "DF_RUN_RECEIPT": m.Addr().String(), "DF_RUN_PROOF": m.key,
					"DF_CONFINED_GIT": "1", "DF3_CONFINED_GIT": "0",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clearSubmitEnv(t)
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				err := Send(t.Context(), Submission{Command: "context", Run: j.ID}, io.Discard)
				if err == nil || !strings.Contains(err.Error(), "RUN_ENV") {
					t.Fatalf("%s: expected RUN_ENV, got %v", tc.name, err)
				}
				if strings.Contains(err.Error(), secretA) || strings.Contains(err.Error(), secretB) || strings.Contains(err.Error(), m.key) {
					t.Fatalf("%s: leaked proof secret in error: %v", tc.name, err)
				}
			})
		}

		// 5. Confined bundle: divergent DF_BASE_SHA / DF3_BASE_SHA fails closed CONFINED_BASE_MISSING;
		//    canonical-only DF_CONFINED_GIT=1 + DF_BASE_SHA succeeds in building the bundle.
		if err := os.WriteFile(filepath.Join(j.Tree, "file.txt"), []byte("change\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(j.Tree, "add", "file.txt"); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(j.Tree, "commit", "-m", "confined test commit"); err != nil {
			t.Fatal(err)
		}
		headSHA, err := Git(j.Tree, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		clearSubmitEnv(t)
		t.Setenv("DF_RUN_ID", j.ID)
		t.Setenv("DF_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF_RUN_PROOF", m.key)
		t.Setenv("DF_CONFINED_GIT", "1")
		t.Setenv("DF_BASE_SHA", j.SHA)
		t.Setenv("DF3_BASE_SHA", headSHA)
		err = Send(t.Context(), Submission{Command: "submit", Run: j.ID, SHA: headSHA, Evidence: "conflict base"}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "CONFINED_BASE_MISSING") {
			t.Fatalf("divergent BASE_SHA expected CONFINED_BASE_MISSING, got %v", err)
		}

		clearSubmitEnv(t)
		t.Setenv("DF_BASE_SHA", j.SHA)
		bundle, err := buildConfinedBundle(t.Context(), j.Tree)
		if err != nil || len(bundle) == 0 {
			t.Fatalf("canonical-only buildConfinedBundle failed: len=%d err=%v", len(bundle), err)
		}
		clearSubmitEnv(t)
		t.Setenv("DF3_BASE_SHA", j.SHA)
		bundleLegacy, err := buildConfinedBundle(t.Context(), j.Tree)
		if err != nil || len(bundleLegacy) == 0 {
			t.Fatalf("legacy-only buildConfinedBundle failed: len=%d err=%v", len(bundleLegacy), err)
		}
		clearSubmitEnv(t)
		t.Setenv("DF_BASE_SHA", j.SHA)
		t.Setenv("DF3_BASE_SHA", j.SHA)
		bundleEqual, err := buildConfinedBundle(t.Context(), j.Tree)
		if err != nil || len(bundleEqual) == 0 {
			t.Fatalf("equal buildConfinedBundle failed: len=%d err=%v", len(bundleEqual), err)
		}
	})
}
