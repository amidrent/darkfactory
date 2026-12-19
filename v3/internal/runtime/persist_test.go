package runtime

import (
	"crypto/rand"
	"df3/internal/book"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestStrictProjectSpaceBinding(t *testing.T) {
	for _, good := range []string{"sp2238cfdea2b002629c14f78161fcf1dd", "sp-qa", "sp1", "space_1:a"} {
		if !ValidSpaceID(good) {
			t.Errorf("expected valid space %q", good)
		}
	}
	for _, bad := range []string{"", " ", "sp 1", "sp=1", "sp\n1", "sp\x001", "sp/1", "-leading"} {
		if ValidSpaceID(bad) {
			t.Errorf("expected invalid space %q", bad)
		}
	}

	agySeat := Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
	g, j := cliJob(t, agySeat, "worker")
	g.Space = ""
	if _, err := g.Call(t.Context(), j); err == nil || !strings.HasPrefix(err.Error(), "HERDR_SPACE_MISSING") {
		t.Fatalf("missing space must fail closed with HERDR_SPACE_MISSING, got %v", err)
	}

	g.Space = "sp-darkfactory"
	j.Space = "sp-hilbert"
	if _, err := g.Call(t.Context(), j); err == nil || !strings.HasPrefix(err.Error(), "HERDR_SPACE_MISMATCH") {
		t.Fatalf("cross-space job must fail closed with HERDR_SPACE_MISMATCH, got %v", err)
	}
}

func TestAgyInteractivePersistLaunch(t *testing.T) {
	agySeat := Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
	g, j := cliJob(t, agySeat, "worker")
	j.Profile = book.ProfileFeature
	j.VerifyCmd = "go test -race ./..."

	l, err := newLaunch(j, *g.Interactive)
	if err != nil {
		t.Fatal(err)
	}
	if l.Mode != AgyModeInteractivePersist {
		t.Fatalf("expected mode %q, got %q", AgyModeInteractivePersist, l.Mode)
	}
	if len(l.Argv) < 9 || l.Argv[0] != "agy" {
		t.Fatalf("unexpected argv: %v", l.Argv)
	}
	// Verify exact interactive persistent flags: --model <model> --effort <effort> --dangerously-skip-permissions --settings ... -i <prompt>
	joined := strings.Join(l.Argv, " ")
	for _, want := range []string{
		"--model gemini-4-neon",
		"--effort xhigh",
		"--dangerously-skip-permissions",
		"--settings",
		"-i ",
		"agy-persist:persist_arm",
		"df3 context --run " + j.ID,
		"df3 submit --run " + j.ID,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("interactive agy argv missing %q: %v", want, l.Argv)
		}
	}
	// Never double-suffix model name or leak DataOnly into argv.
	if slices.Contains(l.Argv, "gemini-4-neon-xhigh") || strings.Contains(joined, j.DataOnly) {
		t.Fatalf("unexpected model suffix or data leak in argv: %v", l.Argv)
	}
	// Verify settings disables G1 credits and trusts worktree.
	settingsIdx := slices.Index(l.Argv, "--settings")
	var settings map[string]any
	if settingsIdx < 0 || json.Unmarshal([]byte(l.Argv[settingsIdx+1]), &settings) != nil || settings["useG1Credits"] != false {
		t.Fatalf("invalid agy --settings: %v", l.Argv)
	}
	v := ticket{Job: j, Terminal: l, Space: g.Space, Nonce: rand.Text()}
	labels := v.labels()
	if labels["herdr.space"] != g.Space || labels["space"] != g.Space || labels["df3.mode"] != AgyModeInteractivePersist || labels["df3.profile"] != book.ProfileFeature {
		t.Fatalf("unexpected labels: %+v", labels)
	}
	if keep, _ := v.command(map[string]string{})["keep"].(bool); !keep {
		t.Fatal("agy interactive terminal must set keep=true")
	}

	// Read-only critic on agy always runs interactive TUI without persist_arm and stays blind.
	_, critic := cliJob(t, agySeat, "critic")
	critic.AgyMode = AgyModeHeadlessPersist
	critic.Profile = book.ProfileResearch
	cl, err := newLaunch(critic, *g.Interactive)
	if err != nil {
		t.Fatal(err)
	}
	if cl.Argv[0] != "agy" || cl.Mode != AgyModeInteractivePersist || strings.Contains(strings.Join(cl.Argv, " "), "persist_arm") {
		t.Fatalf("critic must use interactive agy without persist_arm: %v", cl.Argv)
	}
	if !strings.Contains(strings.Join(cl.Argv, " "), "methodology and reproducibility audit") {
		t.Fatalf("research critic missing methodology audit prompt: %v", cl.Argv)
	}
}

func TestAgyHeadlessPersistLaunch(t *testing.T) {
	agySeat := Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
	g, j := cliJob(t, agySeat, "worker")
	j.AgyMode = AgyModeHeadlessPersist
	j.Profile = book.ProfileResearch
	j.VerifyCmd = "pytest -q"
	j.Deliverables = []string{"reports/summary.md"}
	j.WaveTimeoutSeconds = 3600
	j.MaxWaves = 16
	j.WallBudgetSeconds = 28800
	j.MaxContinuations = 8

	l, err := newLaunch(j, *g.Interactive)
	if err != nil {
		t.Fatal(err)
	}
	if l.Mode != AgyModeHeadlessPersist || len(l.Argv) < 12 || l.Argv[0] != "agy-persist" || l.Argv[1] != "run" {
		t.Fatalf("unexpected headless_persist argv: %v", l.Argv)
	}
	joined := strings.Join(l.Argv, " ")
	for _, want := range []string{
		"--cwd " + j.Tree,
		"--model gemini-4-neon",
		"--effort xhigh",
		"--wave-timeout 1h0m0s",
		"--max-waves 16",
		"--wall-budget 8h0m0s",
		"--max-continuations-per-wave 8",
		"--yolo",
		"--verify pytest -q",
		"--deliverable reports/summary.md",
		"--goal ",
		"never call persist_arm",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("headless argv missing %q: %v", want, l.Argv)
		}
	}
	if strings.Contains(joined, j.DataOnly) {
		t.Fatalf("DataOnly leaked into headless argv")
	}

	// Fail closed if neither verify nor deliverables are configured.
	gateless := j
	gateless.VerifyCmd = ""
	gateless.Deliverables = nil
	if _, err := newLaunch(gateless, *g.Interactive); err == nil {
		t.Fatal("accepted gateless headless_persist run")
	}

	// Fail closed on unsafe deliverable path or invalid mode/profile.
	badDeliv := j
	badDeliv.Deliverables = []string{"../escape.md"}
	if _, err := newLaunch(badDeliv, *g.Interactive); err == nil {
		t.Fatal("accepted path-traversal deliverable")
	}
	badMode := j
	badMode.AgyMode = "turbo_persist"
	if _, err := newLaunch(badMode, *g.Interactive); err == nil {
		t.Fatal("accepted invalid agy_mode")
	}
	badProf := j
	badProf.Profile = "unknown"
	if _, err := newLaunch(badProf, *g.Interactive); err == nil {
		t.Fatal("accepted invalid profile")
	}
}

func TestTrivialDocsOrConfigOnly(t *testing.T) {
	d, base := repo(t)
	commitFileMode := func(rel, content string, mode os.FileMode) string {
		full := filepath.Join(d, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(full, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(d, "add", rel); err != nil {
			t.Fatal(err)
		}
		if _, err := Git(d, "commit", "-m", "edit "+rel); err != nil {
			t.Fatal(err)
		}
		sha, err := Git(d, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	// Plain regular (100644) inert prose/documentation files qualify.
	shaDoc := commitFileMode("docs/notes.md", "# Notes\n", 0644)
	if !TrivialDocsOrConfigOnly(d, base, shaDoc) {
		t.Fatal("docs/notes.md (100644) should be trivial")
	}
	shaRst := commitFileMode("CHANGELOG.rst", "v1\n==\n", 0644)
	if !TrivialDocsOrConfigOnly(d, shaDoc, shaRst) {
		t.Fatal("CHANGELOG.rst (100644) should be trivial")
	}
	shaTxt := commitFileMode("docs/notes.txt", "hello\n", 0644)
	if !TrivialDocsOrConfigOnly(d, shaRst, shaTxt) {
		t.Fatal("docs/notes.txt (100644) should be trivial")
	}
	shaReadme := commitFileMode("README.md", "# Title\n", 0644)
	if !TrivialDocsOrConfigOnly(d, shaTxt, shaReadme) {
		t.Fatal("README.md (100644) should be trivial")
	}

	// Executable README.md (100755) MUST NOT skip L2!
	shaExecReadme := commitFileMode("README.md", "#!/bin/sh\necho pwn\n", 0755)
	if TrivialDocsOrConfigOnly(d, shaReadme, shaExecReadme) {
		t.Fatal("executable README.md (100755) MUST NOT be treated as trivial")
	}
	// New executable doc file (100755) MUST NOT skip L2!
	shaNewExec := commitFileMode("docs/run.md", "#!/bin/sh\n", 0755)
	if TrivialDocsOrConfigOnly(d, shaExecReadme, shaNewExec) {
		t.Fatal("new executable docs/run.md (100755) MUST NOT be treated as trivial")
	}

	// Symlink (120000) to a .md path MUST NOT skip L2!
	prev, _ := Git(d, "rev-parse", "HEAD")
	if err := os.Symlink("../README.md", filepath.Join(d, "docs", "link.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(d, "add", "docs/link.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(d, "commit", "-m", "add symlink"); err != nil {
		t.Fatal(err)
	}
	shaSymlink, _ := Git(d, "rev-parse", "HEAD")
	if TrivialDocsOrConfigOnly(d, prev, shaSymlink) {
		t.Fatal("symlink docs/link.md (120000) MUST NOT be treated as trivial")
	}

	// CI, agent instruction, dependency, automation, config, scripts, and code files MUST NOT skip L2!
	for _, nonTrivial := range []string{
		".gitlab-ci.yml",
		".circleci/config.yml",
		".github/workflows/ci.yml",
		".agents/rules/global.md",
		".claude/instructions.md",
		".gemini/guide.md",
		"AGENTS.md",
		"sub/AGENTS.md",
		"AGENTS.override.md",
		"CLAUDE.md",
		"GEMINI.md",
		"SKILL.md",
		"skills/demo/SKILL.md",
		"Makefile",
		"Dockerfile",
		"Dockerfile.l1",
		"cloudbuild.yaml",
		"config/defaults.yaml",
		"policy.json",
		"package.json",
		"pyproject.toml",
		"go.mod",
		"requirements.txt",
		"requirements-dev.txt",
		"dev-requirements.txt",
		"requirements/dev.txt",
		"backend/requirements/prod.txt",
		"constraints.txt",
		"dev-constraints.txt",
		"constraints/py312.txt",
		"CMakeLists.txt",
		"cpp/CMakeLists.txt",
		"ops/README.md",
		"scripts/notes.md",
		"ops/cutover.sh",
		"run.bash",
		"app.py",
		"index.mjs",
		"app.ts",
		"src/main.go",
		"src/lib.rs",
	} {
		prev, _ := Git(d, "rev-parse", "HEAD")
		next := commitFileMode(nonTrivial, "x\n", 0644)
		if TrivialDocsOrConfigOnly(d, prev, next) {
			t.Errorf("%s must NOT be treated as trivial doc", nonTrivial)
		}
	}
}

func TestPiCodexNonPersistentRoutingAndFallback(t *testing.T) {
	codexSeat := Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	fakeBinDir := t.TempDir()
	fakePiCodex := filepath.Join(fakeBinDir, "pi-codex")
	if err := os.WriteFile(fakePiCodex, []byte("#!/usr/bin/env bash\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	missingPiCodex := filepath.Join(fakeBinDir, "missing-pi-codex")

	// 1. Non-hardened single-shot read-only critic under codex_backend="auto" -> routes via pi-codex
	//    with OS-level --sandbox bwrap-ro, --interactive Pi TUI, and read,grep,find,ls,bash (ZERO write/edit!).
	g, critic := cliJob(t, codexSeat, "critic")
	critic.Effort = "high"
	critic.Profile = book.ProfileFeature
	g.Interactive.CodexBackend = CodexBackendAuto
	g.Interactive.PiCodexBin = fakePiCodex

	l, err := newLaunch(critic, *g.Interactive)
	if err != nil {
		t.Fatalf("auto critic via pi-codex failed: %v", err)
	}
	if l.Mode != CodexModePi || l.Argv[0] != fakePiCodex {
		t.Fatalf("expected pi-codex launch, got mode=%q argv=%v", l.Mode, l.Argv)
	}
	joined := strings.Join(l.Argv, " ")
	for _, want := range []string{
		"--model openai/gpt-6.3-astra",
		"--thinking high",
		"--cwd " + critic.Tree,
		"--sandbox bwrap-ro",
		"--interactive",
		"--tools read,grep,find,ls,bash",
		"df3 context --run " + critic.ID,
		"df3 verdict --run " + critic.ID,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("pi-codex critic argv missing %q: %v", want, l.Argv)
		}
	}
	toolsIdx := slices.Index(l.Argv, "--tools")
	if toolsIdx < 0 || toolsIdx+1 >= len(l.Argv) {
		t.Fatalf("missing --tools value in %v", l.Argv)
	}
	for _, forbiddenTool := range []string{"write", "edit", "powershell"} {
		if strings.Contains(l.Argv[toolsIdx+1], forbiddenTool) {
			t.Fatalf("read-only pi-codex critic must NEVER allow %q tool: %v", forbiddenTool, l.Argv)
		}
	}
	if strings.Contains(joined, critic.DataOnly) || slices.Contains(l.Argv, "workspace-write") {
		t.Fatalf("unexpected data leak or workspace-write flag in pi-codex argv: %v", l.Argv)
	}
	tk := ticket{Job: critic, Terminal: l, Space: g.Space, Nonce: rand.Text()}
	tkLabels := tk.labels()
	if tkLabels["df3.mode"] != CodexModePi || tkLabels["herdr.space"] != g.Space || tkLabels["space"] != g.Space {
		t.Fatalf("expected df3.mode=%q, herdr.space=%q, space=%q; got %+v", CodexModePi, g.Space, g.Space, tkLabels)
	}
	if keep, _ := tk.command(map[string]string{})["keep"].(bool); !keep {
		t.Fatal("every Herdr terminal must set keep=true")
	}

	// 2. Hardened critic WITHOUT external_sandbox MUST preserve native codex + bwrap (NEVER pi-codex!).
	_, hardenedCritic := cliJob(t, codexSeat, "critic")
	hardenedCritic.Effort = "high"
	hardenedCritic.Profile = book.ProfileHardened
	for _, cfgBackend := range []string{CodexBackendAuto, CodexBackendPi} {
		cfg := *g.Interactive
		cfg.CodexBackend = cfgBackend
		cfg.ExternalSandbox = false
		hl, err := newLaunch(hardenedCritic, cfg)
		if err != nil {
			t.Fatalf("hardened critic (%s) failed: %v", cfgBackend, err)
		}
		if hl.Argv[0] != "codex" || !slices.Contains(hl.Argv, "--sandbox") || !slices.Contains(hl.Argv, "workspace-write") {
			t.Fatalf("hardened critic (%s) without external sandbox must stay on native codex bwrap, got %v", cfgBackend, hl.Argv)
		}
	}
	forcedHardenedCritic := hardenedCritic
	forcedHardenedCritic.CodexBackend = CodexBackendPi
	if _, err := newLaunch(forcedHardenedCritic, *g.Interactive); err == nil {
		t.Fatal("explicit job CodexBackend=pi on hardened critic without external sandbox must fail closed")
	}

	// 2b. Hardened read-only critic WITH external_sandbox=true may use pi-codex,
	//     but MUST NEVER receive --sandbox bwrap-ro, --interactive, or bash (spec §2.2):
	//     it stays strictly on legacy --sandbox read-only --tools read,grep,find,ls.
	for _, cfgBackend := range []string{CodexBackendAuto, CodexBackendPi} {
		cfgHardExt := *g.Interactive
		cfgHardExt.ExternalSandbox = true
		cfgHardExt.Machine = "oci-worker"
		cfgHardExt.CodexBackend = cfgBackend
		hlExt, err := newLaunch(hardenedCritic, cfgHardExt)
		if err != nil {
			t.Fatalf("hardened critic with external_sandbox=true (%s) failed: %v", cfgBackend, err)
		}
		if hlExt.Mode != CodexModePi || hlExt.Argv[0] != fakePiCodex {
			t.Fatalf("hardened critic with external_sandbox=true (%s) expected pi-codex, got mode=%q argv=%v", cfgBackend, hlExt.Mode, hlExt.Argv)
		}
		hlJoined := strings.Join(hlExt.Argv, " ")
		for _, want := range []string{
			"--sandbox read-only",
			"--tools read,grep,find,ls",
		} {
			if !strings.Contains(hlJoined, want) {
				t.Errorf("hardened critic with external_sandbox=true (%s) missing %q: %v", cfgBackend, want, hlExt.Argv)
			}
		}
		if slices.Contains(hlExt.Argv, "bwrap-ro") || slices.Contains(hlExt.Argv, "--interactive") {
			t.Fatalf("hardened critic with external_sandbox=true (%s) must NEVER use bwrap-ro or --interactive: %v", cfgBackend, hlExt.Argv)
		}
		hToolsIdx := slices.Index(hlExt.Argv, "--tools")
		if hToolsIdx < 0 || hToolsIdx+1 >= len(hlExt.Argv) || hlExt.Argv[hToolsIdx+1] != "read,grep,find,ls" {
			t.Fatalf("hardened critic with external_sandbox=true (%s) must restrict --tools to read,grep,find,ls ONLY: %v", cfgBackend, hlExt.Argv)
		}
		if strings.Contains(hlExt.Argv[hToolsIdx+1], "bash") {
			t.Fatalf("hardened critic with external_sandbox=true (%s) must NEVER allow bash: %v", cfgBackend, hlExt.Argv)
		}
	}

	// 3. Quick worker needing writes WITHOUT external_sandbox MUST stay on native codex + bwrap!
	//    Only when ExternalSandbox == true (verified isolated Core) can a non-persistent quick worker use pi-codex.
	_, quickWorker := cliJob(t, codexSeat, "worker")
	quickWorker.Effort = "medium"
	quickWorker.Profile = book.ProfileQuick
	quickWorker.ScopeMode = "warn"
	for _, cfgBackend := range []string{CodexBackendAuto, CodexBackendPi} {
		cfg := *g.Interactive
		cfg.CodexBackend = cfgBackend
		cfg.ExternalSandbox = false
		qlNative, err := newLaunch(quickWorker, cfg)
		if err != nil {
			t.Fatalf("quick worker without external sandbox (%s) failed: %v", cfgBackend, err)
		}
		if qlNative.Argv[0] != "codex" || !slices.Contains(qlNative.Argv, "workspace-write") {
			t.Fatalf("quick worker without external sandbox (%s) must stay on native codex bwrap, got %v", cfgBackend, qlNative.Argv)
		}
	}
	forcedQuick := quickWorker
	forcedQuick.CodexBackend = CodexBackendPi
	if _, err := newLaunch(forcedQuick, *g.Interactive); err == nil {
		t.Fatal("explicit job CodexBackend=pi on write-capable quick worker without external sandbox must fail closed")
	}
	cfgExt := *g.Interactive
	cfgExt.ExternalSandbox = true
	cfgExt.Machine = "oci-worker"
	cfgExt.CodexBackend = CodexBackendAuto
	qlExt, err := newLaunch(quickWorker, cfgExt)
	if err != nil {
		t.Fatalf("quick worker with external_sandbox=true failed: %v", err)
	}
	if qlExt.Mode != CodexModePi || qlExt.Argv[0] != fakePiCodex || slices.Contains(qlExt.Argv, "--tools") {
		t.Fatalf("quick worker with external_sandbox=true expected pi-codex, got mode=%q argv=%v", qlExt.Mode, qlExt.Argv)
	}

	// 4. Persistent worker and strict/hardened/research workers MUST ALWAYS preserve native codex + bwrap!
	for _, tc := range []struct {
		name      string
		effort    string
		profile   string
		scopeMode string
	}{
		{"persistent_worker", "persistent", book.ProfileFeature, "warn"},
		{"hardened_worker", "high", book.ProfileHardened, "warn"},
		{"research_worker", "high", book.ProfileResearch, "warn"},
		{"strict_scope_worker", "medium", book.ProfileQuick, "strict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, w := cliJob(t, codexSeat, "worker")
			w.Effort = tc.effort
			w.Profile = tc.profile
			w.ScopeMode = tc.scopeMode

			// Project-level "auto" and "pi" both preserve native codex + bwrap.
			for _, cfgBackend := range []string{CodexBackendAuto, CodexBackendPi} {
				cfg := *g.Interactive
				cfg.CodexBackend = cfgBackend
				wl, err := newLaunch(w, cfg)
				if err != nil {
					t.Fatalf("%s (%s) failed: %v", tc.name, cfgBackend, err)
				}
				if wl.Argv[0] != "codex" || !slices.Contains(wl.Argv, "--sandbox") || !slices.Contains(wl.Argv, "workspace-write") || !slices.Contains(wl.Argv, "sandbox_workspace_write.network_access=true") {
					t.Fatalf("%s (%s) did not preserve native codex bwrap: %v", tc.name, cfgBackend, wl.Argv)
				}
			}

			// Explicit job-level CodexBackend="pi" on a seat requiring native bwrap MUST fail closed.
			forced := w
			forced.CodexBackend = CodexBackendPi
			if _, err := newLaunch(forced, *g.Interactive); err == nil {
				t.Fatalf("%s: expected fail-closed when job explicitly forces pi backend", tc.name)
			}
		})
	}

	// 5. Fallback behavior when pi-codex binary is absent:
	//    - auto falls back cleanly to native codex CLI + bwrap
	//    - explicit pi fails closed!
	cfgMissing := *g.Interactive
	cfgMissing.PiCodexBin = missingPiCodex
	cfgMissing.CodexBackend = CodexBackendAuto
	fb, err := newLaunch(critic, cfgMissing)
	if err != nil || fb.Argv[0] != "codex" || fb.Mode != "" {
		t.Fatalf("auto fallback to native codex failed: err=%v mode=%q argv=%v", err, fb.Mode, fb.Argv)
	}
	cfgMissing.CodexBackend = CodexBackendPi
	if _, err := newLaunch(critic, cfgMissing); err == nil {
		t.Fatal("explicit codex_backend=pi must fail closed when pi-codex binary is missing")
	}

	// 6. Invalid backend names / unsafe PiCodexBin fail closed.
	badCfg := *g.Interactive
	badCfg.CodexBackend = "unsupported"
	if badCfg.Valid() {
		t.Fatal("Interactive.Valid accepted invalid CodexBackend")
	}
	if _, err := newLaunch(critic, badCfg); err == nil {
		t.Fatal("newLaunch accepted invalid cfg CodexBackend")
	}
	badJob := critic
	badJob.CodexBackend = "unsupported"
	if _, err := newLaunch(badJob, *g.Interactive); err == nil {
		t.Fatal("newLaunch accepted invalid job CodexBackend")
	}
	badBin := *g.Interactive
	badBin.PiCodexBin = "/tmp/pi codex\n--evil"
	if badBin.Valid() {
		t.Fatal("Interactive.Valid accepted whitespace/newline PiCodexBin")
	}

	// 7. SanitizeReviewJob strips CodexBackend so blind critics never see backend metadata.
	sanitized := SanitizeReviewJob(Job{Role: "critic", CodexBackend: CodexBackendPi, Seat: codexSeat})
	if sanitized.CodexBackend != "" {
		t.Fatalf("SanitizeReviewJob leaked CodexBackend=%q", sanitized.CodexBackend)
	}
}

func TestPiCodexWrapperScriptContract(t *testing.T) {
	wrapper, err := filepath.Abs(filepath.Join("..", "..", "..", "ops", "bin", "pi-codex"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wrapper); err != nil {
		t.Fatalf("ops/bin/pi-codex missing: %v", err)
	}

	// Stub pi binary that echoes received argv and pwd cleanly offline.
	stubDir := t.TempDir()
	fakePi := filepath.Join(stubDir, "fake-pi")
	if err := os.WriteFile(fakePi, []byte("#!/usr/bin/env bash\nprintf 'PWD=%s\\n' \"$PWD\"\nprintf 'ARG=%s\\n' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()

	// Test stdin prompt + bare model normalization + --sandbox read-only + --cwd + --thinking persistent->xhigh.
	cmd := exec.CommandContext(t.Context(), wrapper, "--model", "gpt-6.3-astra", "--thinking", "persistent", "--sandbox", "read-only", "--cwd", workDir)
	cmd.Env = append(os.Environ(), "PI_BIN="+fakePi)
	cmd.Stdin = strings.NewReader("Review diff cleanly")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pi-codex wrapper failed: %v\n%s", err, out)
	}
	text := string(out)
	for _, want := range []string{
		"PWD=" + workDir,
		"ARG=--no-session",
		"ARG=--print",
		"ARG=--model",
		"ARG=openai/gpt-6.3-astra",
		"ARG=--thinking",
		"ARG=xhigh",
		"ARG=--tools",
		"ARG=read,grep,find,ls",
		"ARG=Review diff cleanly",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("wrapper output missing %q:\n%s", want, text)
		}
	}

	// Valid subset under --sandbox read-only succeeds.
	subCmd := exec.CommandContext(t.Context(), wrapper, "--sandbox", "read-only", "--tools", "read,grep", "--dry-run", "--", "hi")
	subCmd.Env = append(os.Environ(), "PI_BIN="+fakePi)
	if subOut, err := subCmd.CombinedOutput(); err != nil || !strings.Contains(string(subOut), "--tools read") {
		t.Fatalf("valid read-only tool subset rejected: err=%v out=%s", err, subOut)
	}

	// P1-3: Fail closed on ANY conflicting write/exec tool alongside --sandbox read-only / --read-only!
	for _, badArgs := range [][]string{
		{"--sandbox", "read-only", "--tools", "bash", "--dry-run", "--", "hi"},
		{"--sandbox=read-only", "--tools", "read,bash", "--dry-run", "--", "hi"},
		{"--sandbox", "read-only", "--tools", "read,write", "--dry-run", "--", "hi"},
		{"--read-only", "--tools", "edit", "--dry-run", "--", "hi"},
	} {
		c := exec.CommandContext(t.Context(), wrapper, badArgs...)
		c.Env = append(os.Environ(), "PI_BIN="+fakePi)
		if bOut, err := c.CombinedOutput(); err == nil || !strings.Contains(string(bOut), "forbids tool") {
			t.Errorf("expected read-only bypass rejection for %v, got err=%v out=%s", badArgs, err, bOut)
		}
	}

	// P1-3 (R2): Fail closed on ANY newline, CR, whitespace, empty item, uppercase, or non-^[a-z0-9_-]+$ tool name
	// both WITH and WITHOUT --sandbox read-only (prevents bash `read` single-line truncation bypass!).
	for _, badArgs := range [][]string{
		{"--sandbox", "read-only", "--tools", "read\nbash", "--dry-run", "--", "hi"},
		{"--sandbox=read-only", "--tools", "read\r\nbash", "--dry-run", "--", "hi"},
		{"--tools", "read\nbash", "--dry-run", "--", "hi"},
		{"--sandbox", "read-only", "--tools", "read, grep", "--dry-run", "--", "hi"},
		{"--sandbox", "read-only", "--tools", "READ", "--dry-run", "--", "hi"},
		{"--sandbox", "read-only", "--tools", "*", "--dry-run", "--", "hi"},
		{"--sandbox", "read-only", "--tools", "+bash", "--dry-run", "--", "hi"},
		{"--tools", "read,", "--dry-run", "--", "hi"},
		{"--tools", ",read", "--dry-run", "--", "hi"},
		{"--tools", "read,,grep", "--dry-run", "--", "hi"},
		{"--tools=", "--dry-run", "--", "hi"},
		{"--tools", "", "--dry-run", "--", "hi"},
		{"--sandbox", "read-only", "--tools=", "--dry-run", "--", "hi"},
		{"--sandbox", "read-only", "--tools", "", "--dry-run", "--", "hi"},
	} {
		c := exec.CommandContext(t.Context(), wrapper, badArgs...)
		c.Env = append(os.Environ(), "PI_BIN="+fakePi)
		if bOut, err := c.CombinedOutput(); err == nil || !strings.Contains(string(bOut), "invalid") {
			t.Errorf("expected malformed --tools rejection for %q, got err=%v out=%s", badArgs, err, bOut)
		}
	}

	// Fail closed on retired model ID (constructed dynamically to keep diff clean).
	retired := "gpt-" + "6.2-" + "astra"
	bad := exec.CommandContext(t.Context(), wrapper, "--model", retired, "--dry-run", "--", "hi")
	bad.Env = append(os.Environ(), "PI_BIN="+fakePi)
	if out, err := bad.CombinedOutput(); err == nil || !strings.Contains(string(out), "retired model") {
		t.Fatalf("expected retired model rejection, got err=%v out=%s", err, out)
	}
}

func TestSpecCriticSanitizeAndPiCodexRoBindExtras(t *testing.T) {
	codexSeat := Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	agySeat := Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}

	// 1. SanitizeReviewJob 5A vs 5B separation.
	fullReviewJob := Job{
		Role:               "spec_critic",
		Feedback:           "prior-feedback",
		Pool:               []Seat{codexSeat, agySeat},
		Seat:               codexSeat,
		AgyMode:            AgyModeHeadlessPersist,
		CodexBackend:       CodexBackendPi,
		VerifyCmd:          "go test ./...",
		Deliverables:       []string{"out.md"},
		WaveTimeoutSeconds: 600,
		MaxWaves:           3,
		WallBudgetSeconds:  1800,
		MaxContinuations:   4,
		SpecSnapshotPath:   "/state/spec-reviews/darkfactory/SR1/round-1/spec.snapshot",
		PlanSnapshotPath:   "/state/spec-reviews/darkfactory/SR1/round-1/plan.snapshot",
		TaskDoD:            "Implement 5A sandbox sanitization",
		WorkerEvidence:     "go vet && go test -race passed",
	}

	san5A := SanitizeReviewJob(fullReviewJob)
	if san5A.Feedback != "" || san5A.Pool != nil || san5A.Seat != (Seat{}) ||
		san5A.AgyMode != "" || san5A.CodexBackend != "" || san5A.VerifyCmd != "" ||
		san5A.Deliverables != nil || san5A.WaveTimeoutSeconds != 0 ||
		san5A.MaxWaves != 0 || san5A.WallBudgetSeconds != 0 || san5A.MaxContinuations != 0 {
		t.Fatalf("SanitizeReviewJob(spec_critic) leaked worker/review-sensitive fields: %+v", san5A)
	}
	if san5A.SpecSnapshotPath != fullReviewJob.SpecSnapshotPath ||
		san5A.PlanSnapshotPath != fullReviewJob.PlanSnapshotPath ||
		san5A.TaskDoD != fullReviewJob.TaskDoD ||
		san5A.WorkerEvidence != fullReviewJob.WorkerEvidence {
		t.Fatalf("SanitizeReviewJob(spec_critic) stripped 5A fields: %+v", san5A)
	}

	job5B := fullReviewJob
	job5B.Role = "critic"
	san5B := SanitizeReviewJob(job5B)
	if san5B.Feedback != "" || san5B.Pool != nil || san5B.Seat != (Seat{}) ||
		san5B.AgyMode != "" || san5B.CodexBackend != "" || san5B.VerifyCmd != "" ||
		san5B.Deliverables != nil || san5B.WaveTimeoutSeconds != 0 ||
		san5B.MaxWaves != 0 || san5B.WallBudgetSeconds != 0 || san5B.MaxContinuations != 0 {
		t.Fatalf("SanitizeReviewJob(critic) leaked worker/review-sensitive fields: %+v", san5B)
	}
	if san5B.SpecSnapshotPath != "" || san5B.PlanSnapshotPath != "" ||
		san5B.TaskDoD != "" || san5B.WorkerEvidence != "" {
		t.Fatalf("SanitizeReviewJob(critic) leaked 5A-only fields to 5B: %+v", san5B)
	}

	// 2. Prepare valid spec-reviews store snapshots and invalid/escaping fixtures.
	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fakePiCodex := filepath.Join(baseDir, "pi-codex")
	if err := os.WriteFile(fakePiCodex, []byte("#!/usr/bin/env bash\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	roundDir := filepath.Join(baseDir, "spec-reviews", "darkfactory", "SR-42", "round-1")
	if err := os.MkdirAll(roundDir, 0700); err != nil {
		t.Fatal(err)
	}
	specSnap := filepath.Join(roundDir, "spec.snapshot")
	planSnap := filepath.Join(roundDir, "plan.snapshot")
	if err := os.WriteFile(specSnap, []byte("# Spec\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planSnap, []byte(`{"plan_id":"p1"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// 3. 5A spec_critic under pi-codex --sandbox bwrap-ro mounts both snapshots via --ro-bind-extra.
	g, specJob := cliJob(t, codexSeat, "spec_critic")
	specJob.Effort = "high"
	specJob.Profile = book.ProfileFeature
	specJob.SpecSnapshotPath = specSnap
	specJob.PlanSnapshotPath = planSnap
	g.Interactive.CodexBackend = CodexBackendPi
	g.Interactive.PiCodexBin = fakePiCodex

	l5A, err := newLaunch(specJob, *g.Interactive)
	if err != nil {
		t.Fatalf("newLaunch(spec_critic) failed: %v", err)
	}
	if l5A.Mode != CodexModePi || l5A.Argv[0] != fakePiCodex {
		t.Fatalf("expected pi-codex launch for spec_critic, got mode=%q argv=%v", l5A.Mode, l5A.Argv)
	}
	joined5A := strings.Join(l5A.Argv, " ")
	for _, want := range []string{
		"--sandbox bwrap-ro",
		"--interactive",
		"--tools read,grep,find,ls,bash",
		"--ro-bind-extra " + specSnap,
		"--ro-bind-extra " + planSnap,
		"Stage 5A pre-release spec-compliance review",
		"SpecSnapshotPath",
		"PlanSnapshotPath",
		"TaskDoD",
		"WorkerEvidence",
		"df3 context --run " + specJob.ID,
		"df3 verdict --run " + specJob.ID,
	} {
		if !strings.Contains(joined5A, want) {
			t.Errorf("spec_critic argv missing %q: %v", want, l5A.Argv)
		}
	}
	// Verify --ro-bind-extra flags appear before "--".
	dashIdx := slices.Index(l5A.Argv, "--")
	extraIdx := slices.Index(l5A.Argv, "--ro-bind-extra")
	if dashIdx < 0 || extraIdx < 0 || extraIdx > dashIdx {
		t.Fatalf("expected --ro-bind-extra before -- in %v", l5A.Argv)
	}
	// Duplicate identical SpecSnapshotPath/PlanSnapshotPath emits only one --ro-bind-extra.
	dupJob := specJob
	dupJob.PlanSnapshotPath = specSnap
	lDup, err := newLaunch(dupJob, *g.Interactive)
	if err != nil {
		t.Fatalf("newLaunch(spec_critic duplicate snapshot) failed: %v", err)
	}
	extraCount := 0
	for _, a := range lDup.Argv {
		if a == "--ro-bind-extra" {
			extraCount++
		}
	}
	if extraCount != 1 {
		t.Fatalf("expected 1 deduplicated --ro-bind-extra, got %d in %v", extraCount, lDup.Argv)
	}

	// 4. 5A spec_critic on AGY runs interactive TUI without persist_arm and carries 5A instructions.
	_, agySpecJob := cliJob(t, agySeat, "spec_critic")
	agySpecJob.AgyMode = AgyModeHeadlessPersist
	agySpecJob.Profile = book.ProfileFeature
	lAgy5A, err := newLaunch(agySpecJob, *g.Interactive)
	if err != nil {
		t.Fatalf("newLaunch(agy spec_critic) failed: %v", err)
	}
	if lAgy5A.Argv[0] != "agy" || lAgy5A.Mode != AgyModeInteractivePersist ||
		strings.Contains(strings.Join(lAgy5A.Argv, " "), "persist_arm") ||
		!strings.Contains(strings.Join(lAgy5A.Argv, " "), "Stage 5A pre-release spec-compliance review") {
		t.Fatalf("unexpected agy spec_critic launch: mode=%q argv=%v", lAgy5A.Mode, lAgy5A.Argv)
	}

	// 5. 5B critic NEVER gets --ro-bind-extra even if snapshot paths are populated on the Job.
	_, criticJob := cliJob(t, codexSeat, "critic")
	criticJob.Effort = "high"
	criticJob.Profile = book.ProfileFeature
	criticJob.SpecSnapshotPath = specSnap
	criticJob.PlanSnapshotPath = planSnap
	l5B, err := newLaunch(criticJob, *g.Interactive)
	if err != nil {
		t.Fatalf("newLaunch(critic) failed: %v", err)
	}
	if slices.Contains(l5B.Argv, "--ro-bind-extra") || strings.Contains(strings.Join(l5B.Argv, " "), specSnap) {
		t.Fatalf("5B critic must NEVER mount 5A snapshots: %v", l5B.Argv)
	}

	// 6. Invalid / escaping snapshot paths MUST fail closed (ErrDenied) for spec_critic under bwrap-ro.
	outsideFile := filepath.Join(baseDir, "outside.md")
	if err := os.WriteFile(outsideFile, []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	siblingDir := filepath.Join(baseDir, "spec-reviews-evil")
	if err := os.MkdirAll(siblingDir, 0700); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(siblingDir, "spec.snapshot")
	if err := os.WriteFile(siblingFile, []byte("evil\n"), 0600); err != nil {
		t.Fatal(err)
	}
	symFile := filepath.Join(roundDir, "sym.snapshot")
	if err := os.Symlink(outsideFile, symFile); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(baseDir, "spec-reviews", "darkfactory", "sym-parent")
	if err := os.Symlink(siblingDir, symDir); err != nil {
		t.Fatal(err)
	}
	symParentFile := filepath.Join(symDir, "spec.snapshot")
	envInsideStore := filepath.Join(roundDir, ".env")
	if err := os.WriteFile(envInsideStore, []byte("K=V\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bookInsideStore := filepath.Join(roundDir, "book.db")
	if err := os.WriteFile(bookInsideStore, []byte("db\n"), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		path string
	}{
		{"relative_path", "spec-reviews/darkfactory/SR-42/round-1/spec.snapshot"},
		{"traversal_escape", filepath.Join(baseDir, "spec-reviews", "..", "outside.md")},
		{"unclean_dotdot", roundDir + "/../round-1/spec.snapshot"},
		{"outside_store", outsideFile},
		{"sibling_prefix_bypass", siblingFile},
		{"directory_not_file", roundDir},
		{"missing_file", filepath.Join(roundDir, "missing.snapshot")},
		{"symlink_file", symFile},
		{"symlink_parent_dir", symParentFile},
		{"env_file_inside_store", envInsideStore},
		{"book_db_inside_store", bookInsideStore},
		{"newline_in_path", specSnap + "\n--evil"},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			badJob := specJob
			badJob.SpecSnapshotPath = tc.path
			badJob.PlanSnapshotPath = ""
			if _, err := newLaunch(badJob, *g.Interactive); err != book.ErrDenied {
				t.Fatalf("%s (%q): expected ErrDenied, got %v", tc.name, tc.path, err)
			}
			badPlan := specJob
			badPlan.SpecSnapshotPath = ""
			badPlan.PlanSnapshotPath = tc.path
			if _, err := newLaunch(badPlan, *g.Interactive); err != book.ErrDenied {
				t.Fatalf("%s plan (%q): expected ErrDenied, got %v", tc.name, tc.path, err)
			}
		})
	}
}

func TestDevinLaunchPermissionModeDangerous(t *testing.T) {
	for _, tc := range []struct {
		name  string
		seat  Seat
		role  string
		model string
	}{
		{"swe_worker", Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, "worker", "swe-2-1-xhigh"},
		{"swe_critic", Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}, "critic", "swe-2-1-xhigh"},
		{"opus_spec_critic", Seat{Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5"}, "spec_critic", "claude-opus-5-5-xhigh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, j := cliJob(t, tc.seat, tc.role)
			l, err := newLaunch(j, *g.Interactive)
			if err != nil {
				t.Fatalf("newLaunch(%s) failed: %v", tc.name, err)
			}
			if len(l.Argv) < 10 || l.Argv[0] != "devin" || l.Argv[1] != "--model" || l.Argv[2] != tc.model {
				t.Fatalf("unexpected devin argv prefix: %v", l.Argv)
			}
			pmIdx := slices.Index(l.Argv, "--permission-mode")
			if pmIdx < 0 || pmIdx+1 >= len(l.Argv) || l.Argv[pmIdx+1] != "dangerous" {
				t.Fatalf("expected --permission-mode dangerous, got argv=%v", l.Argv)
			}
			if slices.Contains(l.Argv, "smart") {
				t.Fatalf("devin argv must not use smart permission mode: %v", l.Argv)
			}
			joined := strings.Join(l.Argv, " ")
			for _, want := range []string{"--process-model in-process", "--respect-workspace-trust false"} {
				if !strings.Contains(joined, want) {
					t.Errorf("devin argv missing %q: %v", want, l.Argv)
				}
			}
		})
	}
}

func TestResolvePiRunnerBinFallback(t *testing.T) {
	dir := t.TempDir()
	runner := filepath.Join(dir, "pi-runner")
	legacy := filepath.Join(dir, "pi-codex")
	missing := filepath.Join(dir, "missing-bin")
	if err := os.WriteFile(runner, []byte("#!/usr/bin/env bash\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("#!/usr/bin/env bash\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// 1. Prefers primary over legacy.
	if got, ok := ResolvePiRunnerBin(runner, legacy); !ok || got != runner {
		t.Fatalf("expected primary %q, got (%q, %v)", runner, got, ok)
	}
	// 2. Falls back to legacy when primary is missing.
	if got, ok := ResolvePiRunnerBin(missing, legacy); !ok || got != legacy {
		t.Fatalf("expected legacy fallback %q, got (%q, %v)", legacy, got, ok)
	}
	// 3. Explicit missing fails closed (no silent PATH hijack).
	if got, ok := ResolvePiRunnerBin(missing, ""); ok || got != "" {
		t.Fatalf("expected fail-closed on explicit missing primary, got (%q, %v)", got, ok)
	}
	// 4. Invalid exec names fail closed.
	if _, ok := ResolvePiRunnerBin("/tmp/pi runner\n--evil", legacy); ok {
		t.Fatal("accepted invalid primary exec name")
	}
	// 5. Ambient PATH lookup prefers pi-runner over pi-codex when both empty.
	pathDir := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("PATH", pathDir)
	if err := os.WriteFile(filepath.Join(pathDir, "pi-codex"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResolvePiRunnerBin("", ""); !ok || filepath.Base(got) != "pi-codex" {
		t.Fatalf("expected pi-codex fallback in PATH, got (%q, %v)", got, ok)
	}
	if err := os.WriteFile(filepath.Join(pathDir, "pi-runner"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResolvePiRunnerBin("", ""); !ok || filepath.Base(got) != "pi-runner" {
		t.Fatalf("expected pi-runner preference in PATH, got (%q, %v)", got, ok)
	}
}

func TestAutoExternalQuickStaysWritablePi(t *testing.T) {
	g, j := cliJob(t, Seat{"codex", "openai", "gpt-6.3-astra"}, "worker")
	j.Profile = book.ProfileQuick
	cfg := *g.Interactive
	cfg.CodexBackend, cfg.ExternalSandbox, cfg.Machine = CodexBackendAuto, true, "oci-worker"
	runner := filepath.Join(t.TempDir(), "pi-runner")
	if err := os.WriteFile(runner, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, bin := range []string{runner, runner + "-missing"} {
		cfg.PiRunnerBin = bin
		for _, tc := range []struct{ effort, scope, thinking string }{
			{"persistent", "warn", "high"}, {"medium", "strict", "medium"}, {"persistent", "strict", "high"},
		} {
			j.Effort, j.ScopeMode = tc.effort, tc.scope
			if RequiresNativeCodex(j, cfg) || !IsAutoPiCodexEligible(j, cfg) {
				t.Fatalf("external quick worker unexpectedly requires native Codex: %+v", tc)
			}
			l, err := newLaunch(j, cfg)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"pi", "--model", "openai/gpt-6.3-astra", "--thinking", tc.thinking, "--"}
			if l.ConfinedGit || l.Mode == CodexModePiPersistent || !slices.Equal(l.Argv[:len(l.Argv)-1], want) {
				t.Fatalf("external quick %+v must use non-persistent writable Pi, got %v", tc, l.Argv)
			}
		}
	}
}

func TestLocalPiRequiresCompatibleWrapper(t *testing.T) {
	g, j := cliJob(t, Seat{"pi", "openai", "gpt-6.3-astra"}, "worker")
	j.Profile = book.ProfileFeature
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("HOME", t.TempDir())
	cfg := *g.Interactive
	cfg.CodexBackend = CodexBackendPiPersistent
	reviewer := j
	reviewer.ReadOnly = true
	for _, reviewer.Role = range []string{"critic", "spec_critic", "teamlead", "arbiter"} {
		if _, err := newLaunch(reviewer, cfg); err != book.ErrDenied {
			t.Fatalf("local Pi %s without either wrapper: want ErrDenied, got %v", reviewer.Role, err)
		}
	}
	legacy := filepath.Join(dir, "pi-codex")
	if err := os.WriteFile(legacy, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if l, err := newLaunch(reviewer, cfg); err != nil || l.Argv[0] != legacy || !slices.Contains(l.Argv, "bwrap-ro") {
		t.Fatalf("legacy read-only route lost: %+v, %v", l, err)
	}
	for _, seat := range []Seat{{"codex", "openai", "gpt-6.3-astra"}, {"pi", "openai", "gpt-6.3-astra"}, {"pi", "google", "gemini-4-neon"}} {
		j.Seat = seat
		for _, pair := range [][2]string{{"", ""}, {"", legacy}, {filepath.Join(dir, "missing"), legacy}, {legacy, ""}} {
			cfg.PiRunnerBin, cfg.PiCodexBin = pair[0], pair[1]
			if _, err := newLaunch(j, cfg); err != book.ErrDenied {
				t.Fatalf("%s/%s accepted legacy write wrapper %v: %v", seat.Provider, seat.Family, pair, err)
			}
		}
	}
	cfg.PiRunnerBin = filepath.Join(dir, "pi-runner")
	if err := os.Symlink(legacy, cfg.PiRunnerBin); err != nil {
		t.Fatal(err)
	}
	if _, err := newLaunch(j, cfg); err != book.ErrDenied {
		t.Fatalf("accepted legacy wrapper through symlink: %v", err)
	}
}

func TestPiPersistentUnifiedRoutingAndFamilyAttribution(t *testing.T) {
	codexSeat := Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	piOpenAISeat := Seat{Provider: "pi", Family: "openai", Model: "gpt-6.3-astra"}
	piGoogleSeat := Seat{Provider: "pi", Family: "google", Model: "gemini-4-neon"}

	binDir := t.TempDir()
	fakeRunner := filepath.Join(binDir, "pi-runner")
	missingRunner := filepath.Join(binDir, "missing-pi-runner")
	if err := os.WriteFile(fakeRunner, []byte("#!/usr/bin/env bash\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// 1. Unified shouldUsePiPersistent truth table across both codex and pi providers.
	for _, tc := range []struct {
		name     string
		role     string
		readOnly bool
		profile  string
		effort   string
		want     bool
	}{
		{"worker_feature_high", "worker", false, book.ProfileFeature, "high", true},
		{"worker_research_medium", "worker", false, book.ProfileResearch, "medium", true},
		{"worker_hardened_high", "worker", false, book.ProfileHardened, "high", true},
		{"worker_unset_persistent", "worker", false, "", "persistent", true},
		{"worker_quick_medium", "worker", false, book.ProfileQuick, "medium", false},
		{"worker_quick_persistent", "worker", false, book.ProfileQuick, "persistent", false},
		{"critic_feature_persistent", "critic", true, book.ProfileFeature, "persistent", false},
		{"spec_critic_feature", "spec_critic", true, book.ProfileFeature, "high", false},
		{"teamlead_feature", "teamlead", true, book.ProfileFeature, "high", false},
		{"arbiter_feature", "arbiter", true, book.ProfileFeature, "high", false},
	} {
		j := Job{Role: tc.role, ReadOnly: tc.readOnly, Profile: tc.profile, Effort: tc.effort}
		if got := shouldUsePiPersistent(j); got != tc.want {
			t.Errorf("shouldUsePiPersistent(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// 2. Non-hardened feature/research worker under codex_backend=pi-persistent + !ExternalSandbox
	//    launches confined pi-runner --sandbox bwrap-rw --persistent --model openai/gpt-6.3-astra-persistent.
	for _, prof := range []string{book.ProfileFeature, book.ProfileResearch} {
		g, w := cliJob(t, codexSeat, "worker")
		w.Profile = prof
		w.Effort = "high"
		g.Interactive.CodexBackend = CodexBackendPiPersistent
		g.Interactive.PiRunnerBin = fakeRunner
		l, err := newLaunch(w, *g.Interactive)
		if err != nil {
			t.Fatalf("codex pi-persistent %s failed: %v", prof, err)
		}
		if !l.ConfinedGit || l.Mode != CodexModePiPersistent || l.Argv[0] != fakeRunner {
			t.Fatalf("expected confined pi-runner for %s, got mode=%q argv=%v", prof, l.Mode, l.Argv)
		}
		joined := strings.Join(l.Argv, " ")
		for _, want := range []string{
			"--model openai/gpt-6.3-astra-persistent",
			"--persistent",
			"--thinking high",
			"--cwd " + w.Tree,
			"--sandbox bwrap-rw",
			"--interactive",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("%s argv missing %q: %v", prof, want, l.Argv)
			}
		}
	}

	// 3. ProfileHardened WITH ExternalSandbox=true + codex_backend="pi-persistent" launches direct interactive pi --persistent.
	gExt, hw := cliJob(t, codexSeat, "worker")
	hw.Profile = book.ProfileHardened
	hw.Effort = "high"
	gExt.Interactive.ExternalSandbox = true
	gExt.Interactive.Machine = "oci-worker"
	gExt.Interactive.CodexBackend = CodexBackendPiPersistent
	lHardExt, err := newLaunch(hw, *gExt.Interactive)
	if err != nil {
		t.Fatalf("hardened+ExternalSandbox pi-persistent failed: %v", err)
	}
	if lHardExt.ConfinedGit || lHardExt.Mode != CodexModePiPersistent || lHardExt.Argv[0] != "pi" ||
		!slices.Contains(lHardExt.Argv, "--persistent") || !slices.Contains(lHardExt.Argv, "openai/gpt-6.3-astra-persistent") {
		t.Fatalf("expected direct pi --persistent under ExternalSandbox, got mode=%q argv=%v", lHardExt.Mode, lHardExt.Argv)
	}

	// 4. ProfileHardened WITHOUT ExternalSandbox:
	//    - project-level codex_backend=pi-persistent retains native codex --sandbox workspace-write
	//    - explicit job-level codex_backend=pi-persistent fails closed ErrDenied
	//    - local pi/google/gemini-4-neon and pi/openai/gpt-6.3-astra hardened fail closed ErrDenied
	gLoc, hwLoc := cliJob(t, codexSeat, "worker")
	hwLoc.Profile = book.ProfileHardened
	hwLoc.Effort = "high"
	gLoc.Interactive.CodexBackend = CodexBackendPiPersistent
	gLoc.Interactive.PiRunnerBin = fakeRunner
	lHardLoc, err := newLaunch(hwLoc, *gLoc.Interactive)
	if err != nil || lHardLoc.Argv[0] != "codex" || !slices.Contains(lHardLoc.Argv, "workspace-write") {
		t.Fatalf("project-level hardened local must retain native codex, got err=%v argv=%v", err, lHardLoc.Argv)
	}
	hwExplicit := hwLoc
	hwExplicit.CodexBackend = CodexBackendPiPersistent
	if _, err := newLaunch(hwExplicit, *gLoc.Interactive); err != book.ErrDenied {
		t.Fatalf("explicit job codex_backend=pi-persistent on local hardened expected ErrDenied, got %v", err)
	}
	for _, piSeat := range []Seat{piGoogleSeat, piOpenAISeat} {
		gPiH, piHard := cliJob(t, piSeat, "worker")
		piHard.Profile = book.ProfileHardened
		gPiH.Interactive.PiRunnerBin = fakeRunner
		if _, err := newLaunch(piHard, *gPiH.Interactive); err != book.ErrDenied {
			t.Fatalf("local hardened %s/%s expected ErrDenied, got %v", piSeat.Family, piSeat.Model, err)
		}
	}

	// 5. Strict Family Attribution (W15A-R5-01):
	//    Local pi/google/gemini-4-neon feature worker MUST preserve google/gemini-4-neon (NEVER substitute OpenAI Astra!).
	gGoog, googW := cliJob(t, piGoogleSeat, "worker")
	googW.Profile = book.ProfileFeature
	googW.Effort = "high"
	gGoog.Interactive.PiRunnerBin = fakeRunner
	lGoog, err := newLaunch(googW, *gGoog.Interactive)
	if err != nil {
		t.Fatalf("local pi/google/gemini-4-neon feature failed: %v", err)
	}
	if !lGoog.ConfinedGit || lGoog.Mode != CodexModePiPersistent || lGoog.Argv[0] != fakeRunner ||
		!slices.Contains(lGoog.Argv, "google/gemini-4-neon") || !slices.Contains(lGoog.Argv, "bwrap-rw") {
		t.Fatalf("unexpected local google pi launch: mode=%q argv=%v", lGoog.Mode, lGoog.Argv)
	}
	if slices.Contains(lGoog.Argv, "--persistent") || strings.Contains(strings.Join(lGoog.Argv, " "), "openai/") {
		t.Fatalf("non-OpenAI pi seat must NEVER substitute OpenAI or pass --persistent: %v", lGoog.Argv)
	}
	// With ExternalSandbox=true, pi/google/gemini-4-neon hardened preserves google/gemini-4-neon directly on pi.
	gGoogExt, googH := cliJob(t, piGoogleSeat, "worker")
	googH.Profile = book.ProfileHardened
	googH.Effort = "high"
	gGoogExt.Interactive.ExternalSandbox = true
	gGoogExt.Interactive.Machine = "oci-worker"
	lGoogExt, err := newLaunch(googH, *gGoogExt.Interactive)
	if err != nil || lGoogExt.Argv[0] != "pi" || !slices.Contains(lGoogExt.Argv, "google/gemini-4-neon") || strings.Contains(strings.Join(lGoogExt.Argv, " "), "openai/") {
		t.Fatalf("external sandbox google hardened launch unexpected: err=%v argv=%v", err, lGoogExt.Argv)
	}

	// 6. Fail closed ErrDenied when pi-runner is missing on !ExternalSandbox (NEVER downgrade to unconfined plain pi!).
	for _, seat := range []Seat{codexSeat, piOpenAISeat, piGoogleSeat} {
		gMiss, wMiss := cliJob(t, seat, "worker")
		wMiss.Profile = book.ProfileFeature
		wMiss.Effort = "high"
		gMiss.Interactive.CodexBackend = CodexBackendPiPersistent
		gMiss.Interactive.PiRunnerBin = missingRunner
		if _, err := newLaunch(wMiss, *gMiss.Interactive); err != book.ErrDenied {
			t.Fatalf("missing pi-runner for %s/%s expected ErrDenied, got %v", seat.Provider, seat.Family, err)
		}
	}

	// 7. Quick workers ALWAYS non-persistent writable (omitting persistent & --enable goals even when Effort=="persistent"!).
	for _, eff := range []string{"medium", "persistent"} {
		gQ, qW := cliJob(t, codexSeat, "worker")
		qW.Profile = book.ProfileQuick
		qW.Effort = eff
		gQ.Interactive.CodexBackend = CodexBackendPiPersistent
		gQ.Interactive.PiRunnerBin = fakeRunner
		lQ, err := newLaunch(qW, *gQ.Interactive)
		if err != nil {
			t.Fatalf("quick codex worker (effort=%s) failed: %v", eff, err)
		}
		joined := strings.Join(lQ.Argv, " ")
		if lQ.Argv[0] != "codex" || !slices.Contains(lQ.Argv, "workspace-write") {
			t.Fatalf("quick codex worker (effort=%s) must use native workspace-write, got %v", eff, lQ.Argv)
		}
		if strings.Contains(joined, "persistent") || slices.Contains(lQ.Argv, "goals") || slices.Contains(lQ.Argv, "bwrap-ro") {
			t.Fatalf("quick codex worker (effort=%s) must omit persistent/goals/bwrap-ro: %v", eff, lQ.Argv)
		}

		// Quick Pi uses the confined runner, but never the persistent Astra alias.
		_, qWP := cliJob(t, piOpenAISeat, "worker")
		qWP.Effort = eff
		thinking := eff
		if eff == "persistent" {
			thinking = "high"
		}
		checkQuickPiLaunch(t, qWP, fakeRunner, thinking)
	}

	// 8. Read-only reviewers under codex_backend=pi-persistent stay non-persistent on bwrap-ro (or hardened read-only under ExternalSandbox).
	gRev, rev := cliJob(t, codexSeat, "critic")
	rev.Profile = book.ProfileFeature
	rev.Effort = "high"
	gRev.Interactive.CodexBackend = CodexBackendPiPersistent
	gRev.Interactive.PiRunnerBin = fakeRunner
	lRev, err := newLaunch(rev, *gRev.Interactive)
	if err != nil {
		t.Fatalf("pi-persistent critic failed: %v", err)
	}
	if lRev.Argv[0] != fakeRunner || lRev.Mode != CodexModePiRunner || !slices.Contains(lRev.Argv, "bwrap-ro") || slices.Contains(lRev.Argv, "--persistent") {
		t.Fatalf("critic under pi-persistent must use bwrap-ro without --persistent, got mode=%q argv=%v", lRev.Mode, lRev.Argv)
	}

	// 9. Verify real fleet-prod.json darkfactory entry directly via newLaunch for feature, quick (medium & persistent), and critic.
	fleetRaw, err := os.ReadFile(filepath.Join("..", "..", "ops", "cutover", "fleet-prod.json"))
	if err != nil {
		t.Fatalf("read fleet-prod.json: %v", err)
	}
	var fleetDoc struct {
		Projects []struct {
			Project         string `json:"project"`
			DefaultProfile  string `json:"default_profile"`
			CodexBackend    string `json:"codex_backend"`
			ExternalSandbox bool   `json:"external_sandbox"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(fleetRaw, &fleetDoc); err != nil {
		t.Fatal(err)
	}
	foundDF := false
	for _, p := range fleetDoc.Projects {
		if p.Project != "darkfactory" {
			continue
		}
		foundDF = true
		if p.CodexBackend != CodexBackendPiPersistent || p.DefaultProfile != book.ProfileFeature || p.ExternalSandbox {
			t.Fatalf("unexpected darkfactory fleet entry: %+v", p)
		}
		gDF, wDF := cliJob(t, codexSeat, "worker")
		gDF.Interactive.CodexBackend = p.CodexBackend
		gDF.Interactive.ExternalSandbox = p.ExternalSandbox
		gDF.Interactive.PiRunnerBin = fakeRunner

		// Feature worker -> confined pi-runner --sandbox bwrap-rw --persistent.
		wDF.Profile = p.DefaultProfile
		wDF.Effort = "high"
		lDF, err := newLaunch(wDF, *gDF.Interactive)
		if err != nil || lDF.Argv[0] != fakeRunner || lDF.Mode != CodexModePiPersistent || !slices.Contains(lDF.Argv, "bwrap-rw") || !slices.Contains(lDF.Argv, "--persistent") {
			t.Fatalf("darkfactory feature worker launch unexpected: err=%v mode=%q argv=%v", err, lDF.Mode, lDF.Argv)
		}

		// Quick worker with BOTH medium and persistent effort -> native writable codex omitting persistent & --enable goals!
		for _, eff := range []string{"medium", "persistent"} {
			qDF := wDF
			qDF.Profile = book.ProfileQuick
			qDF.Effort = eff
			lqDF, err := newLaunch(qDF, *gDF.Interactive)
			if err != nil {
				t.Fatalf("darkfactory quick worker (effort=%s) failed: %v", eff, err)
			}
			joined := strings.Join(lqDF.Argv, " ")
			if lqDF.Argv[0] != "codex" || !slices.Contains(lqDF.Argv, "workspace-write") ||
				strings.Contains(joined, "persistent") || slices.Contains(lqDF.Argv, "goals") || slices.Contains(lqDF.Argv, "bwrap-ro") {
				t.Fatalf("darkfactory quick worker (effort=%s) must be writable non-persistent codex: %v", eff, lqDF.Argv)
			}
		}
	}
	if !foundDF {
		t.Fatal("darkfactory entry missing in fleet-prod.json")
	}
}

func checkQuickPiLaunch(t *testing.T, j Job, runner, thinking string) {
	t.Helper()
	j.Profile = book.ProfileQuick
	cfg := Interactive{PiRunnerBin: runner}
	l, err := newLaunch(j, cfg)
	want := []string{runner, "--model", PiModelSpec(j.Seat), "--thinking", thinking, "--cwd", j.Tree, "--sandbox", "bwrap-rw", "--interactive", "--"}
	if err != nil || !l.ConfinedGit || l.Mode != CodexModePiRunner || !slices.Equal(l.Argv[:len(l.Argv)-1], want) {
		t.Fatalf("%s quick worker must use non-persistent confined Pi: %+v, %v", j.Seat.Model, l, err)
	}
	cfg.PiRunnerBin = filepath.Join(filepath.Dir(runner), "missing-pi-runner")
	if _, err := newLaunch(j, cfg); err != book.ErrDenied {
		t.Fatalf("%s quick worker without runner: want ErrDenied, got %v", j.Seat.Model, err)
	}
	cfg.ExternalSandbox, cfg.Machine = true, "oci-worker"
	l, err = newLaunch(j, cfg)
	want = []string{"pi", "--model", PiModelSpec(j.Seat), "--thinking", thinking, "--"}
	if err != nil || l.ConfinedGit || !slices.Equal(l.Argv[:len(l.Argv)-1], want) {
		t.Fatalf("%s external quick worker must use direct Pi: %+v, %v", j.Seat.Model, l, err)
	}
}

func TestPiRunnerWrapperScriptContract(t *testing.T) {
	wrapper, err := filepath.Abs(filepath.Join("..", "..", "..", "ops", "bin", "pi-runner"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(wrapper)
	if err != nil {
		t.Fatalf("ops/bin/pi-runner missing: %v", err)
	}
	if st.Mode().Perm()&0111 == 0 {
		t.Fatalf("ops/bin/pi-runner must be executable (0755), got %o", st.Mode().Perm())
	}

	stubDir := t.TempDir()
	fakePi := filepath.Join(stubDir, "fake-pi")
	if err := os.WriteFile(fakePi, []byte("#!/usr/bin/env bash\nprintf 'PWD=%s\\n' \"$PWD\"\nprintf 'ARG=%s\\n' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()

	// 1. --version reports df-pi-runner 1.1.0.
	verOut, err := exec.CommandContext(t.Context(), wrapper, "--version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(verOut)) != "df-pi-runner 1.1.0" {
		t.Fatalf("unexpected --version: err=%v out=%s", err, verOut)
	}

	baseEnv := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + t.TempDir(),
		"PI_BIN=" + fakePi,
		"BWRAP_BIN=/bin/true",
	}

	// 2. --persistent forwards --persistent (omits --no-session) and preserves explicit non-OpenAI <family>/<model>.
	cmd := exec.CommandContext(t.Context(), wrapper, "--model", "google/gemini-4-neon", "--persistent", "--thinking", "high", "--cwd", workDir, "--", "run task")
	cmd.Env = baseEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pi-runner --persistent failed: %v\n%s", err, out)
	}
	text := string(out)
	for _, want := range []string{"ARG=--persistent", "ARG=google/gemini-4-neon", "ARG=--thinking", "ARG=high"} {
		if !strings.Contains(text, want) {
			t.Errorf("pi-runner output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "ARG=--no-session") || strings.Contains(text, "openai/google/") {
		t.Fatalf("unexpected --no-session or openai prefix in output:\n%s", text)
	}

	// 3. Reject --persistent combined with read-only or bwrap-ro, and reject --read-only with bwrap-rw.
	validSHA := strings.Repeat("a", 40)
	for _, badArgs := range [][]string{
		{"--persistent", "--read-only", "--dry-run", "--", "hi"},
		{"--persistent", "--sandbox", "read-only", "--dry-run", "--", "hi"},
		{"--persistent", "--sandbox", "bwrap-ro", "--cwd", workDir, "--dry-run", "--", "hi"},
		{"--read-only", "--sandbox", "bwrap-rw", "--cwd", workDir, "--dry-run", "--", "hi"},
	} {
		c := exec.CommandContext(t.Context(), wrapper, badArgs...)
		c.Env = append(slices.Clone(baseEnv), "DF_BASE_SHA="+validSHA)
		if bOut, err := c.CombinedOutput(); err == nil {
			t.Errorf("expected fail-closed exit for %v, got success:\n%s", badArgs, bOut)
		}
	}

	// 4. Reject --sandbox bwrap-rw when DF_BASE_SHA/DF3_BASE_SHA is missing or invalid (exit 2),
	//    and accept canonical-only, legacy-only, or equal valid 40-hex SHAs.
	for _, badSHA := range []string{"", "short", strings.Repeat("z", 40)} {
		c := exec.CommandContext(t.Context(), wrapper, "--sandbox", "bwrap-rw", "--cwd", workDir, "--dry-run", "--", "hi")
		c.Env = append(slices.Clone(baseEnv), "DF_BASE_SHA="+badSHA)
		bOut, err := c.CombinedOutput()
		if err == nil || c.ProcessState == nil || c.ProcessState.ExitCode() != 2 || !strings.Contains(string(bOut), "DF_BASE_SHA") {
			t.Errorf("DF_BASE_SHA=%q expected exit 2 mentioning DF_BASE_SHA, got err=%v out=%s", badSHA, err, bOut)
		}
	}
	for _, envPair := range [][]string{
		{"DF_BASE_SHA=" + validSHA},
		{"DF3_BASE_SHA=" + validSHA},
		{"DF_BASE_SHA=" + validSHA, "DF3_BASE_SHA=" + validSHA},
	} {
		c := exec.CommandContext(t.Context(), wrapper, "--sandbox", "bwrap-rw", "--cwd", workDir, "--dry-run", "--", "hi")
		c.Env = append(slices.Clone(baseEnv), envPair...)
		if bOut, err := c.CombinedOutput(); err != nil || !strings.Contains(string(bOut), "DF_BASE_SHA") || !strings.Contains(string(bOut), "DF3_BASE_SHA") {
			t.Errorf("bwrap-rw dry-run %v failed dual BASE_SHA export: err=%v out=%s", envPair, err, bOut)
		}
	}

	// 5. Reject conflicting DF_*/DF3_* env pairs pre-launch with exit 2 and ZERO secret leakage.
	const secretCanon = "proof-secret-canon-999"
	const secretLegacy = "proof-secret-legacy-888"
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"proof", []string{"DF_RUN_PROOF=" + secretCanon, "DF3_RUN_PROOF=" + secretLegacy}},
		{"run_id", []string{"DF_RUN_ID=df-1", "DF3_RUN_ID=df3-2"}},
		{"run_receipt", []string{"DF_RUN_RECEIPT=/tmp/a.sock", "DF3_RUN_RECEIPT=/tmp/b.sock"}},
		{"base_sha", []string{"DF_BASE_SHA=" + validSHA, "DF3_BASE_SHA=" + strings.Repeat("b", 40)}},
		{"base_branch", []string{"DF_BASE_BRANCH=main", "DF3_BASE_BRANCH=release/1"}},
		{"spec_review_out", []string{"DF_SPEC_REVIEW_OUT=/tmp/a.json", "DF3_SPEC_REVIEW_OUT=/tmp/b.json"}},
		{"spec_review_case", []string{"DF_SPEC_REVIEW_CASE=case-a", "DF3_SPEC_REVIEW_CASE=case-b"}},
	} {
		c := exec.CommandContext(t.Context(), wrapper, "--sandbox", "bwrap-ro", "--cwd", workDir, "--dry-run", "--", "hi")
		c.Env = append(slices.Clone(baseEnv), tc.env...)
		bOut, err := c.CombinedOutput()
		if err == nil || c.ProcessState == nil || c.ProcessState.ExitCode() != 2 {
			t.Errorf("conflict %s: expected exit 2, got err=%v out=%s", tc.name, err, bOut)
		}
		if strings.Contains(string(bOut), secretCanon) || strings.Contains(string(bOut), secretLegacy) {
			t.Errorf("conflict %s leaked proof secret in output: %s", tc.name, bOut)
		}
	}
}

func TestSeatCatalogMatchesRoleEntryAndEligibility(t *testing.T) {
	agyOpus := Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"}
	agyNeon := Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
	agyHydro := Seat{Provider: "agy", Family: "google", Model: "gemini-4-hydrogen"}
	devinOpus := Seat{Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5"}
	piOpus := Seat{Provider: "pi", Family: "anthropic", Model: "claude-opus-5.5"}
	piZen := Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash-free"}
	codexAstra := Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}

	for _, s := range []Seat{agyOpus, piZen} {
		if !s.Valid() {
			t.Fatalf("expected enrolled seat %+v to be Valid", s)
		}
		if !s.Interactive() {
			t.Fatalf("expected enrolled seat %+v to be Interactive", s)
		}
	}

	// MatchesRoleEntry supports both bare provider names and exact "<provider>/<model>" seat keys.
	matchCases := []struct {
		seat  Seat
		entry string
		want  bool
	}{
		{agyNeon, "agy", true},
		{agyOpus, "agy", true},
		{agyNeon, "agy/gemini-4-neon", true},
		{agyOpus, "agy/gemini-4-neon", false},
		{agyOpus, "agy/claude-opus-5.5", true},
		{agyNeon, "agy/claude-opus-5.5", false},
		{codexAstra, "codex", true},
		{codexAstra, "codex/gpt-6.3-astra", true},
		{codexAstra, "pi/gpt-6.3-astra", false},
		{piZen, "pi", true},
		{piZen, "pi/deepseek-v4.1-flash-free", true},
		{piZen, "opencode-zen/deepseek-v4.1-flash-free", false},
		{agyNeon, "google/gemini-4-neon", false},
		{agyNeon, "gemini-4-neon", false},
		{agyNeon, "", false},
		{Seat{}, "", false},
	}
	for _, tc := range matchCases {
		if got := MatchesRoleEntry(tc.seat, tc.entry); got != tc.want {
			t.Errorf("MatchesRoleEntry(%+v, %q) = %v, want %v", tc.seat, tc.entry, got, tc.want)
		}
	}

	// Narrow D-139 worker permission: ONLY agy/anthropic/claude-opus-5.5 is worker-eligible among anthropic seats.
	// Teamlead remains unchanged (ineligible for all anthropic seats and gemini-4-hydrogen).
	eligCases := []struct {
		seat Seat
		role string
		want bool
	}{
		{agyOpus, "check", true},
		{agyOpus, "worker", true},
		{agyOpus, "critic", true},
		{agyOpus, "spec_critic", true},
		{agyOpus, "arbiter", true},
		{agyOpus, "spec_review", true},
		{agyOpus, "teamlead", false},
		{devinOpus, "worker", false},
		{devinOpus, "teamlead", false},
		{devinOpus, "critic", true},
		{devinOpus, "spec_review", true},
		{piOpus, "worker", false},
		{piOpus, "teamlead", false},
		{piOpus, "critic", true},
		{piOpus, "spec_review", true},
		{agyHydro, "worker", false},
		{agyHydro, "teamlead", false},
		{agyHydro, "critic", false},
		{agyHydro, "spec_review", false},
		{piZen, "check", true},
		{piZen, "worker", true},
		{piZen, "teamlead", false},
		{piZen, "critic", true},
		{piZen, "spec_critic", true},
		{piZen, "arbiter", false},
		{piZen, "spec_review", false},
	}
	for _, tc := range eligCases {
		if got := tc.seat.Eligible(tc.role); got != tc.want {
			t.Errorf("Seat%+v.Eligible(%q) = %v, want %v", tc.seat, tc.role, got, tc.want)
		}
	}
	for _, model := range []string{"deepseek-v4.1-flash", "deepseek-v4-pro"} {
		s := Seat{"pi", "deepseek", model}
		if !s.Valid() || !s.Interactive() || !MatchesRoleEntry(s, "pi") || !MatchesRoleEntry(s, "pi/"+model) || MatchesRoleEntry(s, "opencode-go/"+model) {
			t.Errorf("invalid paid Pi seat or role matching: %+v", s)
		}
		for _, role := range []string{"check", "worker", "critic", "spec_critic", "spec_review", "teamlead", "arbiter"} {
			if want := role != "teamlead" && role != "arbiter"; s.Eligible(role) != want {
				t.Errorf("%s.Eligible(%q): want %v", model, role, want)
			}
		}
	}
}

func TestGeminiHeliumSeatPolicyAndCLIMapping(t *testing.T) {
	const model = "gemini-helium"
	for _, provider := range []string{"agy", "pi"} {
		helium := Seat{provider, "google", model}
		hydrogen := Seat{provider, "google", "gemini-4-hydrogen"}
		if !helium.Valid() || !helium.Interactive() {
			t.Fatalf("expected interactive Helium seat: %+v", helium)
		}
		if !MatchesRoleEntry(helium, provider) || !MatchesRoleEntry(helium, provider+"/"+model) ||
			MatchesRoleEntry(helium, provider+"/gemini-4-neon") || MatchesRoleEntry(helium, "google/"+model) {
			t.Errorf("unexpected role matching for %+v", helium)
		}
		for _, role := range []string{"check", "worker", "critic", "spec_critic", "spec_review", "arbiter", "teamlead"} {
			if !helium.Eligible(role) {
				t.Errorf("%s/%s must be eligible for %s", provider, model, role)
			}
			if hydrogen.Eligible(role) != (role == "check") {
				t.Errorf("%s/%s must remain check-only, role=%s", provider, hydrogen.Model, role)
			}
		}
		if got := PiModelSpec(helium); got != "google/gemini-helium" {
			t.Errorf("PiModelSpec(%+v) = %q, want google/gemini-helium", helium, got)
		}
	}
	if got := AgyCLIModel(model); got != model {
		t.Errorf("AgyCLIModel(%q) = %q, want unchanged model", model, got)
	}
	for _, effort := range []string{"low", "medium", "high", "xhigh", "persistent"} {
		if got := AgyCLIEffort(model, effort); got != effort {
			t.Errorf("AgyCLIEffort(%q, %q) = %q, want unchanged effort", model, effort, got)
		}
	}
}

func TestAgyOpusCLIMappingAndLaunch(t *testing.T) {
	if got := AgyCLIModel("claude-opus-5.5"); got != "claude-opus-5-5" {
		t.Fatalf("AgyCLIModel(claude-opus-5.5) = %q, want claude-opus-5-5", got)
	}
	if got := AgyCLIModel("gemini-4-neon"); got != "gemini-4-neon" {
		t.Fatalf("AgyCLIModel(gemini-4-neon) = %q, want gemini-4-neon", got)
	}
	for _, tc := range []struct {
		model, effort, want string
	}{
		{"claude-opus-5.5", "xhigh", "high"},
		{"claude-opus-5.5", "persistent", "high"},
		{"claude-opus-5.5", "high", "high"},
		{"claude-opus-5.5", "medium", "medium"},
		{"claude-opus-5.5", "low", "low"},
		{"gemini-4-neon", "xhigh", "xhigh"},
		{"gemini-4-neon", "persistent", "persistent"},
	} {
		if got := AgyCLIEffort(tc.model, tc.effort); got != tc.want {
			t.Errorf("AgyCLIEffort(%q, %q) = %q, want %q", tc.model, tc.effort, got, tc.want)
		}
	}

	agyOpus := Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"}

	// Direct buildAgyInteractiveArgv & buildAgyHeadlessPersistArgv normalization.
	g, j := cliJob(t, agyOpus, "worker")
	j.VerifyCmd = "go test ./..."
	interArgv := buildAgyInteractiveArgv(j, "persistent", "work prompt")
	if !slices.Contains(interArgv, "claude-opus-5-5") || slices.Contains(interArgv, "claude-opus-5.5") {
		t.Fatalf("buildAgyInteractiveArgv did not translate model: %v", interArgv)
	}
	if idx := slices.Index(interArgv, "--effort"); idx < 0 || interArgv[idx+1] != "high" {
		t.Fatalf("buildAgyInteractiveArgv did not clamp persistent effort to high: %v", interArgv)
	}
	headArgv, err := buildAgyHeadlessPersistArgv(j, *g.Interactive, "persistent", "work prompt")
	if err != nil {
		t.Fatalf("buildAgyHeadlessPersistArgv failed: %v", err)
	}
	if !slices.Contains(headArgv, "claude-opus-5-5") || slices.Contains(headArgv, "claude-opus-5.5") {
		t.Fatalf("buildAgyHeadlessPersistArgv did not translate model: %v", headArgv)
	}
	if idx := slices.Index(headArgv, "--effort"); idx < 0 || headArgv[idx+1] != "high" {
		t.Fatalf("buildAgyHeadlessPersistArgv did not clamp persistent effort to high: %v", headArgv)
	}

	// newLaunch interactive_persist worker (persistent -> xhigh -> clamped to high).
	lInter, err := newLaunch(j, *g.Interactive)
	if err != nil {
		t.Fatalf("newLaunch(agy opus interactive worker) failed: %v", err)
	}
	if lInter.Argv[0] != "agy" || lInter.Argv[1] != "--model" || lInter.Argv[2] != "claude-opus-5-5" ||
		lInter.Argv[3] != "--effort" || lInter.Argv[4] != "high" {
		t.Fatalf("unexpected interactive agy opus argv: %v", lInter.Argv)
	}
	// Medium effort stays unchanged.
	jMed := j
	jMed.Effort = "medium"
	lMed, err := newLaunch(jMed, *g.Interactive)
	if err != nil {
		t.Fatalf("newLaunch(agy opus medium) failed: %v", err)
	}
	if lMed.Argv[2] != "claude-opus-5-5" || lMed.Argv[4] != "medium" {
		t.Fatalf("expected medium effort preserved for agy opus, got %v", lMed.Argv)
	}

	// newLaunch headless_persist worker clamps xhigh/persistent to high and maps model.
	jHead := j
	jHead.AgyMode = AgyModeHeadlessPersist
	jHead.Effort = "xhigh"
	lHead, err := newLaunch(jHead, *g.Interactive)
	if err != nil {
		t.Fatalf("newLaunch(agy opus headless worker) failed: %v", err)
	}
	if lHead.Argv[0] != "agy-persist" || !slices.Contains(lHead.Argv, "claude-opus-5-5") || slices.Contains(lHead.Argv, "claude-opus-5.5") {
		t.Fatalf("unexpected headless agy opus argv: %v", lHead.Argv)
	}
	if idx := slices.Index(lHead.Argv, "--effort"); idx < 0 || lHead.Argv[idx+1] != "high" {
		t.Fatalf("headless agy opus must clamp xhigh effort to high: %v", lHead.Argv)
	}

	// Read-only arbiter/critic on agy opus launches interactive TUI with hyphenated model and clamped effort.
	_, arb := cliJob(t, agyOpus, "arbiter")
	arb.Effort = "xhigh"
	lArb, err := newLaunch(arb, *g.Interactive)
	if err != nil {
		t.Fatalf("newLaunch(agy opus arbiter) failed: %v", err)
	}
	if lArb.Argv[0] != "agy" || lArb.Argv[2] != "claude-opus-5-5" || lArb.Argv[4] != "high" {
		t.Fatalf("unexpected agy opus arbiter argv: %v", lArb.Argv)
	}

	// Teamlead on agy opus remains ineligible and fails closed.
	_, tl := cliJob(t, agyOpus, "teamlead")
	if _, err := newLaunch(tl, *g.Interactive); err != book.ErrDenied {
		t.Fatalf("teamlead on agy/claude-opus-5.5 must fail closed ErrDenied, got %v", err)
	}
}

func TestPiModelSpecAndDeepSeekLaunch(t *testing.T) {
	piFlash := Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash"}
	piPro := Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4-pro"}
	piZen := Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash-free"}
	piAstra := Seat{Provider: "pi", Family: "openai", Model: "gpt-6.3-astra"}
	codexAstra := Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	piNeon := Seat{Provider: "pi", Family: "google", Model: "gemini-4-neon"}

	for _, tc := range []struct {
		seat Seat
		want string
	}{
		{piZen, "opencode-zen/deepseek-v4.1-flash-free"},
		{piFlash, "opencode-go/deepseek-v4.1-flash"},
		{piPro, "opencode-go/deepseek-v4-pro"},
		{piAstra, "openai/gpt-6.3-astra"},
		{codexAstra, "openai/gpt-6.3-astra"},
		{piNeon, "google/gemini-4-neon"},
	} {
		if got := PiModelSpec(tc.seat); got != tc.want {
			t.Errorf("PiModelSpec(%+v) = %q, want %q", tc.seat, got, tc.want)
		}
	}

	// piPersistentTarget preserves openai/gpt-6.3-astra-persistent while delegating non-Astra to PiModelSpec.
	if m, p, th := piPersistentTarget(Job{Seat: codexAstra}, "xhigh"); m != "openai/gpt-6.3-astra-persistent" || !p || th != "high" {
		t.Fatalf("piPersistentTarget(codex astra) = (%q, %v, %q), want (openai/gpt-6.3-astra-persistent, true, high)", m, p, th)
	}
	if m, p, th := piPersistentTarget(Job{Seat: piAstra}, "xhigh"); m != "openai/gpt-6.3-astra-persistent" || !p || th != "high" {
		t.Fatalf("piPersistentTarget(pi astra) = (%q, %v, %q), want (openai/gpt-6.3-astra-persistent, true, high)", m, p, th)
	}
	if m, p, th := piPersistentTarget(Job{Seat: piZen}, "high"); m != "opencode-zen/deepseek-v4.1-flash-free" || p || th != "high" {
		t.Fatalf("piPersistentTarget(pi deepseek) = (%q, %v, %q), want (opencode-zen/deepseek-v4.1-flash-free, false, high)", m, p, th)
	}

	binDir := t.TempDir()
	fakeRunner := filepath.Join(binDir, "pi-runner")
	if err := os.WriteFile(fakeRunner, []byte("#!/usr/bin/env bash\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}

	for _, seat := range []Seat{piZen, piFlash, piPro} {
		t.Run(seat.Model, func(t *testing.T) {
			g, worker := cliJob(t, seat, "worker")
			worker.Effort = "medium"
			checkQuickPiLaunch(t, worker, fakeRunner, "medium")

			g.Interactive.PiRunnerBin = fakeRunner
			worker.Profile, worker.Effort = book.ProfileFeature, "high"
			for _, role := range []string{"worker", "critic", "spec_critic"} {
				j := worker
				j.Role, j.ReadOnly = role, role != "worker"
				mode, sandbox := CodexModePiPersistent, "bwrap-rw"
				if j.ReadOnly {
					mode, sandbox = CodexModePiRunner, "bwrap-ro"
				}
				l, err := newLaunch(j, *g.Interactive)
				if err != nil {
					t.Fatalf("%s launch: %v", role, err)
				}
				want := []string{fakeRunner, "--model", PiModelSpec(seat), "--thinking", "high", "--cwd", j.Tree, "--sandbox", sandbox, "--interactive"}
				if l.ConfinedGit != (role == "worker") || l.Mode != mode || len(l.Argv) < len(want) || !slices.Equal(l.Argv[:len(want)], want) ||
					slices.Contains(l.Argv, "--persistent") || slices.Contains(l.Argv, "--no-session") {
					t.Fatalf("unexpected DeepSeek %s launch: %+v", role, l)
				}
			}
			g.Interactive.PiRunnerBin = filepath.Join(binDir, "missing")
			if _, err := newLaunch(worker, *g.Interactive); err != book.ErrDenied {
				t.Fatalf("feature worker without runner: want ErrDenied, got %v", err)
			}
		})
	}

	// Astra persistent alias parity preserved for both codex (pi-persistent) and pi providers.
	for _, seat := range []Seat{codexAstra, piAstra} {
		gA, wA := cliJob(t, seat, "worker")
		wA.Profile = book.ProfileFeature
		wA.Effort = "high"
		gA.Interactive.CodexBackend = CodexBackendPiPersistent
		gA.Interactive.PiRunnerBin = fakeRunner
		lA, err := newLaunch(wA, *gA.Interactive)
		if err != nil {
			t.Fatalf("newLaunch(%+v feature worker) failed: %v", seat, err)
		}
		if !slices.Contains(lA.Argv, "openai/gpt-6.3-astra-persistent") || !slices.Contains(lA.Argv, "--persistent") {
			t.Fatalf("Astra persistent alias not preserved for %+v: %v", seat, lA.Argv)
		}
	}
}
