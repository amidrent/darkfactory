package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/engine"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/specreview"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func cutoverPath(t *testing.T, file string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "ops", "cutover", file))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// Run the repository wrappers without inheriting host credentials or Pi overrides.
func runCutoverPi(t *testing.T, wrapper string, env []string, exit int, args ...string) string {
	t.Helper()
	if !filepath.IsAbs(wrapper) {
		wrapper = filepath.Join("..", "..", "..", "ops", "bin", wrapper)
	}
	cmd := exec.CommandContext(t.Context(), wrapper, args...)
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "PI_BIN=/bin/true", "BWRAP_BIN=/bin/true"}, env...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit {
		t.Fatalf("%s %q: want exit %d, got %v: %s", wrapper, args, exit, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestCutoverPiCodexDryRunParity(t *testing.T) {
	t.Parallel()
	const runnerModel = "PI_RUNNER_MODEL=google/gemini-4-neon"
	const codexModel = "PI_CODEX_MODEL=gpt-6.3-astra-persistent"
	both := []string{runnerModel, codexModel}
	for _, tc := range []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{"legacy-only", []string{codexModel}, nil, `--print --mode text --model openai/gpt-6.3-astra-persistent`},
		{"ignore-runner", []string{runnerModel}, nil, `--print --mode text --model openai/gpt-6.3-astra`},
		{"combined", both, []string{"--sandbox", "read-only", "--effort", "persistent", "--", "hi", "there"},
			`--print --mode text --model openai/gpt-6.3-astra-persistent --thinking xhigh --tools read\,grep\,find\,ls -- hi\ there`},
		{"interactive", both, []string{"--interactive", "--no-tools", "--", "--persistent"},
			`--model openai/gpt-6.3-astra-persistent --no-tools -- --persistent`},
		{"explicit", both, []string{"--model=gpt-6.3-astra", "--mode=json", "--tools=read,ls", "--system-prompt", "be concise", "--offline", "hi"},
			`--print --mode json --model openai/gpt-6.3-astra --tools read\,ls --system-prompt be\ concise --offline -- hi`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--dry-run", "--cwd", "/"}, tc.args...)
			want := "cwd=/\nargv=/bin/true --no-session " + tc.want
			if got := runCutoverPi(t, "pi-codex", tc.env, 0, args...); got != want {
				t.Errorf("shim: got %q, want %q", got, want)
			}
			env := append([]string{"PI_RUNNER_COMPAT_NAME=pi-codex"}, tc.env...)
			if got := runCutoverPi(t, "pi-runner", env, 0, args...); got != want {
				t.Errorf("compat: got %q, want %q", got, want)
			}
		})
	}
	for _, tc := range []struct {
		env  []string
		want string
	}{
		{both, "google/gemini-4-neon"},
		{[]string{codexModel}, "openai/gpt-6.3-astra-persistent"},
		{append(both, "PI_RUNNER_COMPAT_NAME=pi-codex/other"), "google/gemini-4-neon"},
	} {
		got := runCutoverPi(t, "pi-runner", tc.env, 0, "--dry-run", "--persistent")
		if !strings.Contains(got, "--persistent --print --mode text --model "+tc.want) {
			t.Errorf("native precedence: got %q, want model %q", got, tc.want)
		}
	}
}

func TestCutoverPiCodexCompatCLI(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ wrapper, compat, version string }{
		{"pi-codex", "other", "df-pi-codex 1.2.0"},
		{"pi-runner", "pi-codex", "df-pi-codex 1.2.0"},
		{"pi-runner", "pi-codex ", "df-pi-runner 1.1.0"},
	} {
		if got := runCutoverPi(t, tc.wrapper, []string{"PI_RUNNER_COMPAT_NAME=" + tc.compat}, 0, "--version"); got != tc.version {
			t.Errorf("%s compat=%q: version = %q, want %q", tc.wrapper, tc.compat, got, tc.version)
		}
	}
	if help := runCutoverPi(t, "pi-codex", nil, 0, "--help"); !strings.HasPrefix(help, "Usage: pi-codex ") || strings.Contains(help, "bwrap-rw") || strings.Contains(help, "--persistent") {
		t.Errorf("incorrect legacy help: %s", help)
	}
	for _, args := range [][]string{{"--persistent"}, {"--sandbox", "bwrap-rw"}, {"--sandbox=bwrap-rw", "--sandbox=read-only"}, {"--mode=bad"}} {
		if got := runCutoverPi(t, "pi-codex", []string{"DF_BASE_SHA=" + strings.Repeat("a", 40)}, 2, append([]string{"--dry-run"}, args...)...); !strings.HasPrefix(got, "pi-codex: ") {
			t.Errorf("%v: wrong error prefix: %s", args, got)
		}
	}
	// Pre-launch proof conflict must fail closed exit 2 without leaking either secret for both wrappers.
	const pA, pB = "cutover-proof-secret-A", "cutover-proof-secret-B"
	for _, w := range []string{"pi-runner", "pi-codex"} {
		got := runCutoverPi(t, w, []string{"DF_RUN_PROOF=" + pA, "DF3_RUN_PROOF=" + pB}, 2, "--sandbox", "bwrap-ro", "--cwd", t.TempDir(), "--dry-run", "--", "hi")
		if strings.Contains(got, pA) || strings.Contains(got, pB) {
			t.Errorf("%s leaked proof secret on conflict: %s", w, got)
		}
	}
	// Dual passthrough on bwrap-ro dry-run from canonical-only or legacy-only env without exposing proof value.
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"canonical_only", []string{"DF_RUN_ID=df-r1", "DF_RUN_RECEIPT=/tmp/r1.sock", "DF_RUN_PROOF=" + pA}},
		{"legacy_only", []string{"DF3_RUN_ID=df-r1", "DF3_RUN_RECEIPT=/tmp/r1.sock", "DF3_RUN_PROOF=" + pA}},
	} {
		got := runCutoverPi(t, "pi-runner", tc.env, 0, "--sandbox", "bwrap-ro", "--cwd", t.TempDir(), "--dry-run", "--", "hi")
		for _, want := range []string{"--setenv DF_RUN_ID df-r1", "--setenv DF3_RUN_ID df-r1", "--setenv DF_RUN_RECEIPT /tmp/r1.sock", "--setenv DF3_RUN_RECEIPT /tmp/r1.sock"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s dry-run missing %q: %s", tc.name, want, got)
			}
		}
		if strings.Contains(got, pA) || strings.Contains(got, "--setenv DF_RUN_PROOF") || strings.Contains(got, "--setenv DF3_RUN_PROOF") {
			t.Errorf("%s dry-run exposed proof capability: %s", tc.name, got)
		}
	}
	shim := readCutoverFile(t, filepath.Join("..", "..", "..", "ops", "bin", "pi-codex"))
	if lines := len(strings.Split(strings.TrimSuffix(shim, "\n"), "\n")); lines > 30 {
		t.Errorf("pi-codex has %d lines, want <= 30", lines)
	}
	dir := t.TempDir()
	isolated := filepath.Join(dir, "pi-codex")
	if err := os.WriteFile(isolated, []byte(shim), 0755); err != nil {
		t.Fatal(err)
	}
	for _, missing := range []bool{true, false} {
		if !missing {
			if err := os.WriteFile(filepath.Join(dir, "pi-runner"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if got := runCutoverPi(t, isolated, nil, 2, "--version"); !strings.HasPrefix(got, "pi-codex: ") {
			t.Errorf("missing=%t: wrong sibling error: %s", missing, got)
		}
	}
	// Non-bwrap pi-codex must scrub PI_RUNNER_COMPAT_NAME before exec'ing PI_BIN so nested pi-runner calls stay unaffected.
	fakePi := filepath.Join(t.TempDir(), "fake-pi")
	if err := os.WriteFile(fakePi, []byte("#!/usr/bin/env bash\nprintf '%s\\n' \"${PI_RUNNER_COMPAT_NAME-UNSET}\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if got := runCutoverPi(t, "pi-codex", []string{"PI_BIN=" + fakePi}, 0, "--cwd", t.TempDir(), "--", "hi"); got != "UNSET" {
		t.Errorf("non-bwrap pi-codex leaked PI_RUNNER_COMPAT_NAME=%q into PI_BIN", got)
	}
}

func TestCutoverPiOAuthPrecedence(t *testing.T) {
	t.Parallel()
	// An empty agent dir exercises the real host-side validation without refresh or network I/O.
	args := []string{"--dry-run", "--sandbox=bwrap-ro", "--cwd", t.TempDir(), "--agent-dir", t.TempDir(), "review"}
	const validURL = "http://127.0.0.1:8080/token"
	const invalidURL = "https://example.invalid/token"
	for _, tc := range []struct {
		name, wrapper, runnerURL, codexURL, runnerTimeout, codexTimeout, refusal string
	}{
		{"legacy-combined", "pi-codex", invalidURL, validURL, "bad", "1", ""},
		{"legacy-no-fallback", "pi-codex", invalidURL, "", "bad", "", ""},
		{"legacy-url", "pi-codex", validURL, invalidURL, "1", "1", "non-loopback PI_CODEX_OAUTH_TOKEN_URL"},
		{"legacy-timeout", "pi-codex", validURL, validURL, "1", "bad", "invalid PI_CODEX_OAUTH_LOCK_TIMEOUT_SEC"},
		{"native-combined", "pi-runner", validURL, invalidURL, "1", "bad", ""},
		{"native-url", "pi-runner", invalidURL, validURL, "1", "1", "non-loopback OAuth token URL"},
		{"native-timeout", "pi-runner", validURL, validURL, "bad", "1", "invalid OAuth lock timeout"},
		{"native-url-fallback", "pi-runner", "", invalidURL, "", "1", "non-loopback OAuth token URL"},
		{"native-timeout-fallback", "pi-runner", "", validURL, "", "bad", "invalid OAuth lock timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := []string{
				"PI_RUNNER_OAUTH_TOKEN_URL=" + tc.runnerURL, "PI_CODEX_OAUTH_TOKEN_URL=" + tc.codexURL,
				"PI_RUNNER_OAUTH_LOCK_TIMEOUT_SEC=" + tc.runnerTimeout, "PI_CODEX_OAUTH_LOCK_TIMEOUT_SEC=" + tc.codexTimeout,
			}
			if tc.refusal != "" {
				if got := runCutoverPi(t, tc.wrapper, env, 2, args...); !strings.HasPrefix(got, tc.wrapper+": refused "+tc.refusal) {
					t.Errorf("unexpected refusal: %s", got)
				}
				return
			}
			got := runCutoverPi(t, tc.wrapper, env, 0, args...)
			for _, want := range []string{"/" + tc.wrapper + "-stage.", "--no-session", `--tools read\,grep\,find\,ls\,bash`} {
				if !strings.Contains(got, want) {
					t.Errorf("bwrap-ro dry run missing %q: %s", want, got)
				}
			}
		})
	}
}

func writeCutoverJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func writeSpaceRegistry(t *testing.T, path string, spaces []map[string]any) {
	t.Helper()
	writeCutoverJSON(t, path, map[string]any{
		"herdr-app": map[string]any{
			"version": 10,
			"value":   map[string]any{"spaces": spaces},
		},
	})
}

func cutoverFixture(t *testing.T, includeHilbert bool) (cutoverDir, fleetJSONPath, fakeHome, regPath string) {
	t.Helper()
	if exe, err := os.Executable(); err == nil {
		_ = os.Chmod(exe, 0755)
	}
	fleetJSONPath = cutoverPath(t, "fleet-prod.json")
	cutoverDir = filepath.Dir(fleetJSONPath)
	rawJSON, err := os.ReadFile(fleetJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Projects []struct {
			Project              string `json:"project"`
			Name                 string `json:"name"`
			Space                string `json:"space"`
			RepoRel              string `json:"repo_rel"`
			Branch               string `json:"branch"`
			CreateSpaceIfMissing bool   `json:"create_space_if_missing"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(rawJSON, &doc); err != nil {
		t.Fatal(err)
	}
	fakeHome = t.TempDir()
	spaces := []map[string]any{}
	for _, p := range doc.Projects {
		repoDir := filepath.Join(fakeHome, p.RepoRel)
		if err := os.MkdirAll(repoDir, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := runtime.Git(repoDir, "init", "-b", p.Branch); err != nil {
			t.Fatal(p.Project, err)
		}
		if _, err := runtime.Git(repoDir, "commit", "--allow-empty", "-m", "base"); err != nil {
			t.Fatal(p.Project, err)
		}
		if includeHilbert || p.Project != "hilbert-agent" {
			spaces = append(spaces, map[string]any{
				"id":     p.Space,
				"name":   p.Name,
				"folder": repoDir,
				"tabs":   []any{},
			})
		}
	}
	regDir := filepath.Join(fakeHome, ".local", "state", "herdr-core", "default")
	if err := os.MkdirAll(regDir, 0700); err != nil {
		t.Fatal(err)
	}
	regPath = filepath.Join(regDir, "docs.json")
	writeSpaceRegistry(t, regPath, spaces)
	return cutoverDir, fleetJSONPath, fakeHome, regPath
}

func TestCutoverDarkfactoryL1ModuleSelector(t *testing.T) {
	_, fleet, home, registry := cutoverFixture(t, true)
	outYAML := filepath.Join(home, "fleet-prod.yaml")
	mustGenerateFleet(t, "--input", fleet, "--home", home, "--registry", registry, "--check-registry",
		"--image", "sha256:"+strings.Repeat("a", 64), "--output", outYAML)
	var m manifest
	if err := readPolicy(outYAML, &m); err != nil {
		t.Fatal(err)
	}
	var l1 string
	for _, c := range m.Projects {
		if p := c.policy(); p.Project == "darkfactory" {
			l1 = p.L1Cmd
			break
		}
	}
	// Exercise the rendered selector and cd, without recursively running L1.
	selector, ok := strings.CutSuffix(l1, " && go vet ./... && go test -race -count=1 ./...")
	if !ok {
		t.Fatalf("missing or unexpected darkfactory l1_cmd: %q", l1)
	}
	for _, tc := range []struct {
		name string
		dirs []string
		want string
	}{
		{"v3_only", []string{"v3"}, "v3"},
		{"dfc_only", []string{"dfc"}, "dfc"},
		{"both_prefer_v3", []string{"v3", "dfc"}, "v3"},
		{"neither", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range tc.dirs {
				if err := os.Mkdir(filepath.Join(root, d), 0700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "sh", "-c", selector+" && pwd")
			cmd.Dir = root
			cmd.Env = []string{"PATH=/usr/bin:/bin"}
			out, err := cmd.Output()
			if tc.want == "" {
				exit, ok := err.(*exec.ExitError)
				if !ok || exit.ExitCode() != 2 {
					t.Fatalf("expected exit 2, got %v, stdout=%q", err, out)
				}
				if strings.TrimSpace(string(exit.Stderr)) != "missing_go_module_dir" {
					t.Fatalf("stderr=%q, want missing_go_module_dir", exit.Stderr)
				}
				return
			}
			if want := filepath.Join(root, tc.want); err != nil || strings.TrimSpace(string(out)) != want {
				t.Fatalf("selector: pwd=%q err=%v, want %q", out, err, want)
			}
		})
	}
}

func TestCutoverFleetValidationOfflineEndToEnd(t *testing.T) {
	t.Parallel()
	cutoverDir, fleetJSONPath, fakeHome, regPath := cutoverFixture(t, false)
	rawJSON, err := os.ReadFile(fleetJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	if book.Sensitive(string(rawJSON)) {
		t.Fatal("fleet-prod.json must not contain sensitive data or hardcoded user home paths")
	}
	if !runtime.ModelsAllowed(string(rawJSON)) {
		t.Fatal("fleet-prod.json contains a retired or unapproved model ID")
	}

	var doc struct {
		Slots           int   `json:"slots"`
		SlotMiB         int   `json:"memory_per_slot_mib"`
		Stage3CutoverAt int64 `json:"stage3_cutover_at"`
		Seats           []struct {
			Provider string   `json:"provider"`
			Family   string   `json:"family"`
			Model    string   `json:"model"`
			Enabled  *bool    `json:"enabled"`
			Roles    []string `json:"roles"`
		} `json:"seats"`
		Projects []struct {
			Project        string `json:"project"`
			Name           string `json:"name"`
			Space          string `json:"space"`
			ScopeMode      string `json:"scope_mode"`
			Publish        bool   `json:"publish"`
			PublishLocked  bool   `json:"publish_locked"`
			DefaultProfile string `json:"default_profile"`
			AgyMode        string `json:"agy_mode"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(rawJSON, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Projects) != 10 || doc.Slots != 8 || doc.SlotMiB < 256 || doc.Stage3CutoverAt <= 0 {
		t.Fatalf("unexpected fleet summary: projects=%d slots=%d mib=%d stage3_cutover_at=%d", len(doc.Projects), doc.Slots, doc.SlotMiB, doc.Stage3CutoverAt)
	}
	if len(doc.Seats) != 7 {
		t.Fatalf("fleet-prod.json seats = %+v, want 7 declared seats (5 enabled + 2 parked)", doc.Seats)
	}
	wantSeatEnabled := map[string]bool{
		"agy/claude-opus-5.5":    true,
		"agy/gemini-4-neon":      true,
		"codex/gpt-6.3-astra":    true,
		"pi/deepseek-v4.1-flash": true,
		"agy/gemini-helium":      true,
		"pi/deepseek-v4-pro":     false,
		"devin/swe-2.1":          false,
	}
	hasOpusSeat := false
	activeFamilies := map[string]bool{}
	for _, s := range doc.Seats {
		id := s.Provider + "/" + s.Model
		wantEnabled, ok := wantSeatEnabled[id]
		if !ok {
			t.Fatalf("fleet-prod.json unexpected or duplicate seat: %+v", s)
		}
		delete(wantSeatEnabled, id)
		if id == "agy/gemini-helium" || id == "pi/deepseek-v4.1-flash" {
			if s.Enabled == nil || !slices.Equal(s.Roles, []string{"worker", "spec_critic", "critic", "spec_review"}) {
				t.Fatalf("expected explicit enabled flag and four seat-local roles for %s: %+v", id, s)
			}
		}
		enabled := true
		if s.Enabled != nil {
			enabled = *s.Enabled
		}
		if enabled != wantEnabled {
			t.Fatalf("fleet-prod.json seat %s enabled=%v, want %v", id, enabled, wantEnabled)
		}
		if !enabled {
			continue
		}
		activeFamilies[s.Family] = true
		if s.Provider == "agy" && s.Family == "anthropic" && s.Model == "claude-opus-5.5" {
			hasOpusSeat = true
		}
	}
	if !hasOpusSeat || len(activeFamilies) != 4 {
		t.Fatalf("fleet-prod.json missing agy/anthropic/claude-opus-5.5 or 4 active families: %+v", doc.Seats)
	}
	wantDefaults := map[string]string{}
	wantSpaces := map[string]string{
		"darkfactory":    "sp7ad4b895c2e083864ce25accf8f4184b",
		"hilbert-agent":  "sp22c6ca82eb664595d1e7828b405da2c4",
		"personal-intel": "sp9b4d2e8a7f1c4b65a3e0d9c8b7a6f5e4",
		"agent-catalog":  "sp7c4e8a9b1d2f4036a5c8e1d9b2f4a6c0",
	}
	hasAgentCatalog := false
	for _, p := range doc.Projects {
		if !runtime.ValidSpaceID(p.Space) {
			t.Fatalf("project %s has invalid space id %q", p.Project, p.Space)
		}
		if wantSpace, ok := wantSpaces[p.Project]; ok && p.Space != wantSpace {
			t.Fatalf("project %s space=%q want %q", p.Project, p.Space, wantSpace)
		}
		if !book.ValidProfile(p.DefaultProfile) {
			t.Fatalf("project %s has invalid default_profile %q", p.Project, p.DefaultProfile)
		}
		if !runtime.ValidAgyMode(p.AgyMode) {
			t.Fatalf("project %s has invalid agy_mode %q", p.Project, p.AgyMode)
		}
		locked := p.Project == "personal-intel" || p.Project == "optimization"
		if p.ScopeMode != "strict" || p.Publish || p.PublishLocked != locked {
			t.Fatalf("unsafe no-push generation: %+v", p)
		}
		if p.Project == "agent-catalog" {
			hasAgentCatalog = true
			if p.Name != "Agent Catalog" || p.ScopeMode != "strict" || p.Publish {
				t.Fatalf("unexpected agent-catalog config: %+v", p)
			}
		}
		wantDefaults[p.Project] = p.DefaultProfile
	}
	if !hasAgentCatalog {
		t.Fatal("fleet-prod.json missing project #10 agent-catalog")
	}

	// Render fleet YAML including tools, pinned dummy image digest, and default_profile.
	outYAML := filepath.Join(fakeHome, ".config", "df3", "fleet-prod.yaml")
	fakeImg := "sha256:" + strings.Repeat("a", 64)
	genCmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"),
		"--input", fleetJSONPath, "--home", fakeHome, "--registry", regPath, "--image", fakeImg, "--check-registry", "--mkdirs", "--output", outYAML)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("generate-fleet failed: %v\n%s", err, out)
	} else if !strings.Contains(string(out), "pending=1") || !strings.Contains(string(out), "hilbert-agent:Hilbert") {
		t.Fatalf("expected hilbert-agent pending space report, got: %s", out)
	}

	// Strictly parse generated YAML with df3's KnownFields(true) decoder!
	var m manifest
	if err := readPolicy(outYAML, &m); err != nil {
		t.Fatalf("generated fleet YAML failed df3 strict readPolicy: %v", err)
	}
	wantSlots := map[string]int{
		"darkfactory": 4, "optimization": 4, "armwrestling-world-model": 4,
		"hilbert-agent": 4, "autoresearcher": 4, "agent-catalog": 4,
		"lh-interview-coach": 2, "music-restoration": 2, "bsu-cabinet-skill": 2,
		"personal-intel": 1,
	}
	if len(m.Projects) != len(wantSlots) || m.Slots != 8 || m.SlotMiB != 1536 {
		t.Fatalf("unexpected decoded manifest: projects=%d slots=%d mib=%d", len(m.Projects), m.Slots, m.SlotMiB)
	}
	for _, c := range m.Projects {
		pol := c.policy()
		if c.Slots != wantSlots[pol.Project] || pol.LocalMerge || pol.Publish || pol.ScopeMode != "strict" {
			t.Fatalf("unexpected project %s slots=%d local_merge=%t publish=%t", pol.Project, c.Slots, pol.LocalMerge, pol.Publish)
		}
		if pol.DefaultProfile != wantDefaults[pol.Project] {
			t.Fatalf("project %s lost default_profile: got %q want %q", pol.Project, pol.DefaultProfile, wantDefaults[pol.Project])
		}
		if pol.Stage3CutoverAt != doc.Stage3CutoverAt || pol.Stage3CutoverAt <= 0 {
			t.Fatalf("project %s lost stage3_cutover_at: got %d want %d", pol.Project, pol.Stage3CutoverAt, doc.Stage3CutoverAt)
		}
		if c.Tools == "" || c.Image != fakeImg {
			t.Fatalf("project %s missing tools (%q) or image (%q)", pol.Project, c.Tools, c.Image)
		}
	}

	b, err := book.Open(filepath.Join(fakeHome, "bookdir", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	// Opening hilbert-agent BEFORE Hilbert Space exists MUST fail closed with HERDR_SPACE_MISSING!
	var hilbertEnroll enrollment
	for _, c := range m.Projects {
		if c.policy().Project == "hilbert-agent" {
			hilbertEnroll = c
			break
		}
	}
	hilbertEnroll.Policy = hilbertEnroll.policy()
	hilbertEnroll.Policy.Limits.Slots = m.Slots
	hilbertEnroll.Policy.Limits.SlotMiB = m.SlotMiB
	if _, err := openSite("portfolio", b, hilbertEnroll, regPath); err == nil || !strings.HasPrefix(fault.Text(err, "DENIED"), "HERDR_SPACE_MISSING · ") {
		t.Fatalf("expected HERDR_SPACE_MISSING before Hilbert space creation, got %v", err)
	}

	// Run --ensure-spaces (offline locked mode because no herdr-core owns fakeHome) to bind Hilbert Space.
	ensureCmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"),
		"--input", fleetJSONPath, "--home", fakeHome, "--registry", regPath, "--ensure-spaces")
	if out, err := ensureCmd.CombinedOutput(); err != nil {
		t.Fatalf("--ensure-spaces failed: %v\n%s", err, out)
	} else if !strings.Contains(string(out), "spaces_created=1 (Hilbert)") || !strings.Contains(string(out), "method=locked_offline") {
		t.Fatalf("expected Hilbert locked_offline creation, got: %s", out)
	}

	// Now EVERY SINGLE ONE of the 10 projects must pass openSite + Engine.Validate + unique Space IDs + preserved DefaultProfile!
	seenSpaces := map[string]bool{}
	var sites []*site
	defer func() {
		for _, s := range sites {
			s.lock.Close()
		}
	}()
	for _, c := range m.Projects {
		pol := c.policy()
		pol.Limits.Slots = m.Slots
		pol.Limits.SlotMiB = m.SlotMiB
		c.Policy = pol
		s, err := openSite("portfolio", b, c, regPath)
		if err != nil {
			t.Fatalf("openSite(%s) failed after Hilbert space binding: %v", pol.Project, err)
		}
		if seenSpaces[s.project.Space] {
			t.Fatalf("duplicate space ID %s for %s", s.project.Space, pol.Project)
		}
		seenSpaces[s.project.Space] = true
		if s.project.DefaultProfile != wantDefaults[pol.Project] {
			t.Fatalf("project %s site DefaultProfile=%q want %q", pol.Project, s.project.DefaultProfile, wantDefaults[pol.Project])
		}
		if s.engine.Space != s.project.Space || s.engine.AgyMode != runtime.AgyModeInteractivePersist || !s.engine.AgyFallback {
			t.Fatalf("project %s missing strict space or interactive_persist config: space=%q mode=%q fb=%v", pol.Project, s.engine.Space, s.engine.AgyMode, s.engine.AgyFallback)
		}
		if s.engine.Stage3CutoverAt != doc.Stage3CutoverAt {
			t.Fatalf("project %s engine Stage3CutoverAt=%d want %d", pol.Project, s.engine.Stage3CutoverAt, doc.Stage3CutoverAt)
		}
		sites = append(sites, s)
	}
	if err := enroll(b, sites); err != nil {
		t.Fatalf("enroll failed: %v", err)
	}
	st, _ := b.View(0)
	if st.Projects["hilbert-agent"].DefaultProfile != book.ProfileHardened || st.Projects["personal-intel"].DefaultProfile != book.ProfileHardened {
		t.Fatalf("enrolled hardened defaults lost: hilbert=%q pi=%q", st.Projects["hilbert-agent"].DefaultProfile, st.Projects["personal-intel"].DefaultProfile)
	}

	// Verify cutover-to-df3.sh --dry-run and rollback-to-v2.sh --dry-run pass offline without mutating docs.json.
	// Stub absent host CLIs (agy, hc, curl, and agy-persist if absent or outside cutover-to-df3.sh's reset PATH)
	// in DF3_PREPEND_PATH so this test passes inside the offline Rootless Docker L1 container.
	stubBin := filepath.Join(fakeHome, "stub-bin")
	if err := os.MkdirAll(stubBin, 0700); err != nil {
		t.Fatal(err)
	}
	for _, bin := range []string{"agy", "hc", "curl"} {
		if p, err := exec.LookPath(bin); err == nil {
			if err := os.Symlink(p, filepath.Join(stubBin, bin)); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.WriteFile(filepath.Join(stubBin, bin), []byte("#!/usr/bin/env bash\nexit 0\n"), 0755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if p, err := exec.LookPath("agy-persist"); err == nil {
		if err := os.Symlink(p, filepath.Join(stubBin, "agy-persist")); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := os.WriteFile(filepath.Join(stubBin, "agy-persist"), []byte("#!/usr/bin/env bash\necho 'agy-persist 0.2.2'\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	beforeReg, _ := os.ReadFile(regPath)
	dryCut := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "cutover-to-df3.sh"),
		"--dry-run", "--skip-build", "--home", fakeHome, "--registry", regPath)
	dryCut.Env = append(os.Environ(), "DF3_PREPEND_PATH="+stubBin)
	if out, err := dryCut.CombinedOutput(); err != nil {
		t.Fatalf("cutover --dry-run failed: %v\n%s", err, out)
	} else if !strings.Contains(string(out), "DRY-RUN PASSED") {
		t.Fatalf("unexpected cutover dry-run output: %s", out)
	}
	afterReg, _ := os.ReadFile(regPath)
	if string(beforeReg) != string(afterReg) {
		t.Fatal("cutover --dry-run mutated Herdr docs.json")
	}

	dryRoll := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "rollback-to-v2.sh"),
		"--dry-run", "--home", fakeHome)
	if out, err := dryRoll.CombinedOutput(); err != nil {
		t.Fatalf("rollback --dry-run failed: %v\n%s", err, out)
	} else if !strings.Contains(string(out), "DRY-RUN PASSED") {
		t.Fatalf("unexpected rollback dry-run output: %s", out)
	}

	// Verify duplicate Herdr Space across two fleet projects fails closed in portfolio().
	dupPath := filepath.Join(fakeHome, "dup-fleet.yaml")
	rawYAML, err := os.ReadFile(outYAML)
	if err != nil {
		t.Fatal(err)
	}
	dupYAML := strings.Replace(string(rawYAML), "sp0a66ce0a3fa0909c588cf6c228251d2e", "sp7ad4b895c2e083864ce25accf8f4184b", 1)
	if err := os.WriteFile(dupPath, []byte(dupYAML), 0600); err != nil {
		t.Fatal(err)
	}
	if err := portfolio(t.Context(), b, dupPath, regPath); err == nil {
		t.Fatal("duplicate/mismatched space in portfolio YAML must fail closed")
	}
}

var stagedActions = map[string]string{
	"darkfactory": "factory-live", "agent-catalog": "catalog-read",
	"bsu-cabinet-skill": "cabinet-read", "lh-interview-coach": "coach-read",
	"hilbert-agent": "hilbert-read", "music-restoration": "audio-read",
	"autoresearcher": "research-read", "armwrestling-world-model": "model-read",
}

type stagedFleet struct{ home, registry, input, output string }

func (f stagedFleet) dir(project string) string {
	return filepath.Join(f.home, ".config", "df", "release-bindings", project)
}

func renderPublicationFleet(t *testing.T, mode string) map[string]any {
	t.Helper()
	raw, err := exec.CommandContext(t.Context(), cutoverPath(t, "publish-preflight.sh"), "--render", mode).CombinedOutput()
	if err != nil {
		t.Fatalf("render %s: %v %s", mode, err, raw)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// Exercise the reviewed activation, not a second hand-written publication
// policy. Only the disposable binding IDs and timeout boundary cases differ.
func stagePublicationFleet(t *testing.T) stagedFleet {
	t.Helper()
	_, _, home, registry := cutoverFixture(t, true)
	t.Setenv("HOME", home)
	f := stagedFleet{home, registry, filepath.Join(home, "stage.json"), filepath.Join(home, "stage.yaml")}
	cfg := renderPublicationFleet(t, "native")
	for i, item := range cfg["projects"].([]any) {
		p := item.(map[string]any)
		id := p["project"].(string)
		action, publish := stagedActions[id]
		if p["publish"] != publish || p["local_merge"] != false || p["scope_mode"] != "strict" {
			t.Fatalf("unsafe activation for %s", id)
		}
		if !publish {
			if p["publish_locked"] != true || id != "personal-intel" && id != "optimization" {
				t.Fatalf("unknown or unlocked project %s", id)
			}
			continue
		}
		if p["smoke_cmd"] != action || p["verify_remote"] != true || p["release_binding"] == nil {
			t.Fatalf("missing reviewed publication binding for %s", id)
		}
		p["release_binding"] = fmt.Sprintf("stage-%d", i)
		switch id {
		case "darkfactory":
			p["smoke_timeout_seconds"] = 1
		case "music-restoration":
			p["smoke_timeout_seconds"] = 300
		}
		repo := filepath.Join(home, p["repo_rel"].(string))
		base, err := runtime.Git(repo, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		dir := f.dir(id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		write := func(path, body string, mode os.FileMode) string {
			t.Helper()
			if err := os.WriteFile(path, []byte(body), mode); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		}
		pins := map[string]string{"askpass": write(filepath.Join(dir, "askpass"), "#!/bin/sh\necho offline\n", 0700)}
		for _, stage := range []string{"ci", "deploy", "smoke", "rollback"} {
			arg := stage
			if stage == "smoke" {
				arg = action
			}
			script := fmt.Sprintf("#!/bin/sh\n[ $# = 2 ] && [ \"$1\" = %s ] && [ -z \"$PARENT_ONLY\" ] || exit 3\necho \"$2\"\n", arg)
			pins[stage] = write(filepath.Join(dir, stage), script, 0700)
		}
		installed := filepath.Join(home, "installed-"+id)
		visibility := "public"
		if id == "armwrestling-world-model" {
			visibility = "private"
		}
		writeCutoverJSON(t, filepath.Join(dir, "binding.json"), map[string]any{
			"id": p["release_binding"], "project": id, "repo": repo, "owner": "example",
			"remote": "https://github.com/example/" + id + ".git", "visibility": visibility,
			"branch": p["branch"], "machine": cfg["machine"], "terminalmachine": "isolated-core",
			"lastverified": base, "sha256": pins, "artifacts": map[string]string{installed: write(installed, base, 0600)},
		})
	}
	writeCutoverJSON(t, f.input, cfg)
	mustGenerateFleet(t, "--input", f.input, "--home", home, "--mkdirs", "--output", f.output)
	return f
}

// Construct an offline prior proof from actual eligible seats in the generated
// pools. Both blind branches and the targeted arbiter must survive re-enrollment.
func seedPriorFleetProof(t *testing.T, b *book.Book, p engine.Policy) {
	t.Helper()
	route := func(role string, except ...string) runtime.Seat {
		t.Helper()
		quota := map[string]int{}
		for _, s := range p.Seats {
			if s.Eligible(role) && slices.ContainsFunc(p.RoleProviders[role], func(key string) bool { return runtime.MatchesRoleEntry(s, key) }) {
				quota[s.Provider+"/"+s.Model] = 80
			}
		}
		s, err := runtime.Route(p.Seats, quota, except...)
		if err != nil {
			t.Fatalf("no independent %s seat: %v", role, err)
		}
		return s
	}
	worker := route("worker")
	critic := route("critic", worker.Family)
	spec := route("spec_critic", worker.Family, critic.Family)
	arbiter := route("arbiter", worker.Family, critic.Family)
	sha := strings.Repeat("a", 40)
	if err := b.Change(1000, "prior", func(x *book.Tx) error {
		x.Put(book.Project{ID: p.Project, Slots: 2})
		x.Put(book.Task{ID: "T01", Project: p.Project, Profile: book.ProfileFeature, RequireSpecReview: true, Role: "worker", Status: "done", SHA: sha})
		put := func(s runtime.Seat, id, role, verdict, target string, start int64) {
			x.Put(book.Run{ID: id, Role: role, Task: "T01", SHA: sha, Status: "ok", Provider: s.Provider, Family: s.Family,
				Model: s.Model, Verdict: verdict, Start: start, End: start + 10, ArbiterTargetRunID: target})
		}
		put(worker, "W1", "worker", "DONE", "", 10)
		put(runtime.Seat{}, "C1", "check", "DONE", "", 20)
		x.Put(book.Check{ID: "C1", Run: "C1", Path: "l1_cmd", SHA: sha, Passed: 1})
		put(spec, "A1", "spec_critic", "APPROVE", "", 30)
		put(critic, "B1", "critic", "DEADLOCK", "", 30)
		put(arbiter, "D1", "arbiter", "APPROVE", "B1", 40)
		x.Put(book.Proof{ID: "P1", Task: "T01", SHA: sha, Worker: "W1", L1: "C1", L2Spec: "A1", L2: "B1", Arbiter: "D1",
			SharedCriticFamily: spec.Family == critic.Family, Hygiene: sha, Files: 1, At: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestFleetActivationProofParity(t *testing.T) {
	f := stagePublicationFleet(t)
	api := &stagedAPI{t: t}
	native := f.load(t, api)
	for id, c := range native {
		p := c.policy()
		for role, want := range map[string]int{"worker": 3, "spec_review": 4, "spec_critic": 4, "critic": 4, "arbiter": 3} {
			families := map[string]bool{}
			for _, seat := range p.Seats {
				for _, entry := range p.RoleProviders[role] {
					if runtime.MatchesRoleEntry(seat, entry) && seat.Eligible(role) {
						families[seat.Family] = true
					}
				}
			}
			if len(families) != want || !families["openai"] || !families["google"] || families["deepseek"] != (role != "arbiter") {
				t.Fatalf("%s effective %s families: %v", id, role, families)
			}
		}
	}
	writeCutoverJSON(t, f.input, renderPublicationFleet(t, "rollback"))
	mustGenerateFleet(t, "--input", f.input, "--home", f.home, "--output", f.output)
	rollback := f.load(t, api)
	b, err := book.Open(filepath.Join(f.home, "book", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seedPriorFleetProof(t, b, native["agent-catalog"].policy())
	before, err := b.View(0)
	if err != nil || checkBookProofs(before) != nil || len(before.Proofs) == 0 || before.Proofs["P1"].SharedCriticFamily {
		t.Fatal("missing prior Green proof with independent critics", err)
	}
	apply := func(generation map[string]enrollment, publish bool) {
		t.Helper()
		var sites []*site
		for _, c := range generation {
			s, err := openSite("portfolio", b, c, f.registry)
			if err != nil {
				t.Fatal(err)
			}
			defer s.lock.Close()
			sites = append(sites, s)
		}
		if err := enroll(b, sites); err != nil {
			t.Fatal(err)
		}
		state, err := b.View(0)
		if err != nil || !reflect.DeepEqual(before.Proofs, state.Proofs) || checkBookProofs(state) != nil {
			t.Fatal("prior proof changed or lost Green after enrollment", err)
		}
		for id, p := range state.Projects {
			if p.Push != (publish && stagedActions[id] != "") {
				t.Fatalf("unexpected push authority for %s", id)
			}
		}
	}
	apply(rollback, false)
	apply(native, true)
	apply(rollback, false)

	// A legacy quick proof is Green only with Push=false. The actual controller
	// must refuse before either remote observation or an enrollment write.
	sha := strings.Repeat("c", 40)
	if err := b.Change(0, "prior", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T02", Project: "agent-catalog", Profile: book.ProfileQuick, Role: "worker", Status: "done", SHA: sha})
		x.Put(book.Run{ID: "W2", Task: "T02", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-helium", Status: "ok", Verdict: "DONE", SHA: sha, Start: 150, End: 160})
		x.Put(book.Run{ID: "C2", Task: "T02", Role: "check", Status: "ok", Verdict: "DONE", SHA: sha, Start: 160, End: 170})
		x.Put(book.Check{ID: "C2", Run: "C2", Path: "l1_cmd", SHA: sha, Passed: 1})
		x.Put(book.Proof{ID: "P2", Task: "T02", SHA: sha, Worker: "W2", L1: "C2", L2Skipped: true, Hygiene: sha, Files: 1, At: 180})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	prior, err := b.View(0)
	if err != nil || checkBookProofs(prior) != nil {
		t.Fatal("legacy proof not Green before publication", err)
	}
	calls := api.calls
	_, err = openSite("portfolio", b, native["agent-catalog"], f.registry)
	if err == nil || !strings.HasPrefix(fault.Text(err, ""), "RELEASE_PROOF_DRIFT · ") || api.calls != calls {
		t.Fatal("unsafe enrollment not blocked before observation", err)
	}
	if after, err := b.View(0); err != nil || after.Seq != prior.Seq || after.Projects["agent-catalog"].Push {
		t.Fatal("rejected enrollment mutated Book", err)
	}
}

func TestFleetPublicationGeneratorRejectsInvalidInput(t *testing.T) {
	f := stagePublicationFleet(t)
	previous := readCutoverFile(t, f.output)
	bad := filepath.Join(f.home, "bad.json")
	reject := func(t *testing.T, file string) {
		t.Helper()
		out, err := runFleetGenerator(t, "--home", f.home, "--input", file, "--output", f.output)
		if err == nil || !strings.Contains(out, "FATAL:") || strings.Contains(out, "Traceback") || strings.Contains(out, "github.com/") || readCutoverFile(t, f.output) != previous {
			t.Fatalf("invalid input not rejected atomically: %v %s", err, out)
		}
	}
	for name, change := range map[string]func(map[string]any){
		"missing binding":      func(p map[string]any) { delete(p, "release_binding") },
		"path instead of id":   func(p map[string]any) { p["release_binding"] = "../other" },
		"binding type":         func(p map[string]any) { p["release_binding"] = []string{"x"} },
		"unknown binding":      func(p map[string]any) { p["release_binding"] = "unapproved" },
		"wrong action":         func(p map[string]any) { p["smoke_cmd"] = "catalog-read" },
		"shell":                func(p map[string]any) { p["smoke_cmd"] = "factory-live --extra" },
		"missing action":       func(p map[string]any) { delete(p, "smoke_cmd") },
		"missing verification": func(p map[string]any) { delete(p, "verify_remote") },
		"false verification":   func(p map[string]any) { p["verify_remote"] = false },
		"nonbool verification": func(p map[string]any) { p["verify_remote"] = 1 },
		"timeout zero":         func(p map[string]any) { p["smoke_timeout_seconds"] = 0 },
		"timeout high":         func(p map[string]any) { p["smoke_timeout_seconds"] = 301 },
		"timeout bool":         func(p map[string]any) { p["smoke_timeout_seconds"] = true },
		"timeout string":       func(p map[string]any) { p["smoke_timeout_seconds"] = "60" },
		"scope":                func(p map[string]any) { p["scope_mode"] = "warn" },
		"missing scope":        func(p map[string]any) { delete(p, "scope_mode") },
		"locked":               func(p map[string]any) { p["publish_locked"] = true },
		"merge":                func(p map[string]any) { p["local_merge"] = true },
		"missing merge":        func(p map[string]any) { delete(p, "local_merge") },
		"branch":               func(p map[string]any) { p["branch"] = "master" },
		"direct remote":        func(p map[string]any) { p["native"] = map[string]string{"remote": "origin"} },
		"direct hook":          func(p map[string]any) { p["hooks"] = map[string]string{"push": "local"} },
		"override terminal":    func(p map[string]any) { p["terminalmachine"] = "other" },
		"project alias":        func(p map[string]any) { p["project"] = " darkfactory" },
		"inactive":             func(p map[string]any) { p["publish"] = false },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := readCutoverFleet(t, f.input)
			change(cfg["projects"].([]any)[0].(map[string]any))
			writeCutoverJSON(t, bad, cfg)
			reject(t, bad)
		})
	}
	for _, key := range []string{"publish", "local_merge", "publish_locked", "hooks", "scope_mode"} {
		t.Run("locked_"+key, func(t *testing.T) {
			cfg := readCutoverFleet(t, f.input)
			p := cfg["projects"].([]any)[1].(map[string]any)
			p[key] = map[string]any{"publish": true, "local_merge": true, "publish_locked": false, "hooks": map[string]any{}, "scope_mode": "warn"}[key]
			writeCutoverJSON(t, bad, cfg)
			reject(t, bad)
		})
	}
	raw := strings.Replace(readCutoverFile(t, f.input), `"publish":true`, `"publish":false,"publish":true`, 1)
	if err := os.WriteFile(bad, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	reject(t, bad)
}

func TestPublicationPrivatePinsAgreeAtBothLayers(t *testing.T) {
	f := stagePublicationFleet(t)
	api := &stagedAPI{t: t}
	c := f.load(t, api)["armwrestling-world-model"]
	dir := f.dir(c.Flat.Project)
	manifest := filepath.Join(dir, "binding.json")
	original := readCutoverFile(t, manifest)
	deny := func(t *testing.T) {
		t.Helper()
		if out, err := runFleetGenerator(t, "--home", f.home, "--input", f.input, "--validate-only"); err == nil || !strings.Contains(out, "private release binding") || strings.Contains(out, dir) {
			t.Fatalf("generator: %s %v", out, err)
		}
		if _, err := openSite("portfolio", nil, c, f.registry); err != errBinding || api.calls != 0 {
			t.Fatalf("controller: %v lookups=%d", err, api.calls)
		}
	}
	for field, value := range map[string]any{
		"project": "agent-catalog", "owner": "other", "repo": f.home, "machine": "other", "terminalmachine": "local",
		"visibility": "public", "remote": "https://github.com/example/armwrestling-world-model.git.git", "branch": "master",
		"lastverified": strings.Repeat("0", 40), "artifacts": map[string]string{}, "id": "wrong-id", "extra": "unknown",
		"sha256": map[string]string{"askpass": strings.Repeat("a", 64)},
	} {
		t.Run(field, func(t *testing.T) {
			var b map[string]any
			if err := json.Unmarshal([]byte(original), &b); err != nil {
				t.Fatal(err)
			}
			b[field] = value
			writeCutoverJSON(t, manifest, b)
			deny(t)
		})
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(manifest, `{"visibility":"public",`+original[1:])
	deny(t)
	write(manifest, original)
	for _, path := range []string{manifest, dir, c.Native.AskPass, c.Hooks["deploy"]} {
		st, err := os.Stat(path)
		if err != nil || os.Chmod(path, 0770) != nil {
			t.Fatal("set unsafe fixture permissions")
		}
		deny(t)
		if err := os.Chmod(path, st.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{c.Native.AskPass, c.Hooks["smoke"], filepath.Join(f.home, "installed-"+c.Flat.Project)} {
		content := readCutoverFile(t, path)
		write(path, content+"changed")
		deny(t)
		write(path, content)
	}
	if err := os.Rename(c.Hooks["rollback"], c.Hooks["rollback"]+".other"); err != nil {
		t.Fatal(err)
	}
	deny(t)
	if err := os.Symlink(c.Hooks["rollback"]+".other", c.Hooks["rollback"]); err != nil {
		t.Fatal(err)
	}
	deny(t)
}

func TestReleaseTargetPinsRawSiteManifest(t *testing.T) {
	f := stagePublicationFleet(t)
	c := f.load(t, &stagedAPI{t: t})["agent-catalog"]
	p := c.policy()
	dir := f.dir(p.Project)
	binding := filepath.Join(dir, "binding.json")
	revision, primary := filepath.Join(f.home, "revision"), filepath.Join(f.home, "installed-"+p.Project)
	digest := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	if err := os.WriteFile(revision, []byte(p.LastVerified+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	b := readCutoverFleet(t, binding)
	b["artifacts"].(map[string]any)[revision] = digest(p.LastVerified + "\n")
	writeCutoverJSON(t, binding, b)
	pipeline, err := c.pipeline(p)
	if err != nil {
		t.Fatal(err)
	}
	bindingDigest := digest(readCutoverFile(t, binding))
	base, err := pipeline.Runner.Plan(p.LastVerified)
	if err != nil || base.ManifestSHA256 != bindingDigest {
		t.Fatal("baseline must use binding.json without a site manifest", err)
	}
	sha := strings.Repeat("a", 40)
	path := filepath.Join(dir, "site.json")
	writeCutoverJSON(t, path, map[string]any{
		"binding_sha256": bindingDigest, "task": "T01", "attempt": "A1", "candidate": sha,
		"l1_sha256": digest("passed"), "revision": revision, "primary": primary,
		"artifacts": map[string]string{revision: digest(sha + "\n"), primary: digest("new entry")},
		"tools":     map[string]string{"observe": digest("observe"), "checks": digest("checks"), p.SmokeCmd: digest(p.SmokeCmd)},
		"probe":     map[string]string{}, "activation_key": digest("public key"),
	})
	// Re-encoding the same JSON would lose the final LF and break activation.
	raw := readCutoverFile(t, path) + "\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	target, err := pipeline.Runner.Plan(sha)
	if err != nil || target.ManifestSHA256 != digest(raw) {
		t.Fatal("candidate must pin the exact site.json bytes", err)
	}
}

func TestPublicationSmokeHookTimeout(t *testing.T) {
	f := stagePublicationFleet(t)
	api := &stagedAPI{t: t}
	c := f.load(t, api)["darkfactory"]
	path := filepath.Join(f.dir("darkfactory"), "binding.json")
	pin := readCutoverFleet(t, path)
	body := []byte("#!/bin/sh\nexec sleep 15\n")
	if err := os.WriteFile(c.Hooks["smoke"], body, 0700); err != nil {
		t.Fatal(err)
	}
	pin["sha256"].(map[string]any)["smoke"] = fmt.Sprintf("%x", sha256.Sum256(body))
	writeCutoverJSON(t, path, pin)
	s, err := openSite("portfolio", nil, c, f.registry)
	if err != nil {
		t.Fatal(err)
	}
	defer s.lock.Close()
	start := time.Now()
	_, err = s.engine.Transport.Step(t.Context(), "smoke", s.engine.LastVerified)
	if elapsed := time.Since(start); err == nil || elapsed < time.Second || elapsed > 5*time.Second || api.calls != 2 {
		t.Fatalf("one-second smoke deadline not enforced: %v after %v", err, elapsed)
	}
}

func TestCutoverFleetLocalMerge(t *testing.T) {
	t.Parallel()
	cfg := readCutoverFleet(t, cutoverPath(t, "fleet-prod.json"))
	projects := map[string]map[string]any{}
	for _, raw := range cfg["projects"].([]any) {
		p := raw.(map[string]any)
		projects[p["project"].(string)] = p
		delete(p, "local_merge")
	}
	home := t.TempDir()
	input, output := filepath.Join(home, "fleet.json"), filepath.Join(home, "fleet.yaml")
	writeCutoverJSON(t, input, cfg)
	mustGenerateFleet(t, "--input", input, "--home", home, "--output", output)
	if got := strings.Count(readCutoverFile(t, output), "    local_merge: false\n"); got != len(projects) {
		t.Fatalf("missing local_merge must render explicit false for every project: got %d, want %d", got, len(projects))
	}

	for _, tc := range []struct {
		name, project string
		value         any
		wantErr       string
	}{
		{"string", "darkfactory", "false", "field 'local_merge' must be JSON boolean"},
		{"number", "darkfactory", 1, "field 'local_merge' must be JSON boolean"},
		{"null", "darkfactory", nil, "field 'local_merge' must be JSON boolean"},
		{"private", "personal-intel", true, "strictly private project personal-intel must have local_merge=false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := projects[tc.project]
			p["local_merge"] = tc.value
			defer delete(p, "local_merge")
			writeCutoverJSON(t, input, cfg)
			if out, err := runFleetGenerator(t, "--input", input, "--validate-only"); err == nil || !strings.Contains(out, tc.wantErr) {
				t.Fatalf("expected rejection %q, got %v: %s", tc.wantErr, err, out)
			}
		})
	}
}

func readCutoverFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func readCutoverFleet(t *testing.T, path string) map[string]any {
	t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal([]byte(readCutoverFile(t, path)), &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func runFleetGenerator(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", slices.Concat([]string{cutoverPath(t, "generate-fleet.sh")}, args)...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func mustGenerateFleet(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runFleetGenerator(t, args...)
	if err != nil {
		t.Fatalf("generate-fleet %v: %v\n%s", args, err, out)
	}
	return out
}

func rejectedSpaceChange(t *testing.T, registry string, args ...string) string {
	t.Helper()
	before := readCutoverFile(t, registry)
	out, err := runFleetGenerator(t, slices.Concat([]string{"--registry", registry}, args)...)
	if err == nil || !strings.HasPrefix(out, "FATAL: ") {
		t.Fatalf("expected a registry error, got %v: %s", err, out)
	}
	if readCutoverFile(t, registry) != before {
		t.Fatal("rejected change modified the registry")
	}
	if backups, err := filepath.Glob(registry + ".pre-df3-*.bak"); err != nil || len(backups) != 0 {
		t.Fatalf("rejected change must create no backups, got %v, %v", backups, err)
	}
	return out
}

func registrySpaces(t *testing.T, registryJSON string) []map[string]any {
	t.Helper()
	var doc struct {
		App struct {
			Value struct{ Spaces []map[string]any }
		} `json:"herdr-app"`
	}
	if err := json.Unmarshal([]byte(registryJSON), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.App.Value.Spaces
}

func checkSpaceBindings(t *testing.T, registryJSON, fleetPath, home, machine string) map[string]map[string]any {
	t.Helper()
	var fleet struct {
		Projects []struct {
			Space, Name string
			RepoRel     string `json:"repo_rel"`
		}
	}
	if err := json.Unmarshal([]byte(readCutoverFile(t, fleetPath)), &fleet); err != nil {
		t.Fatal(err)
	}
	spaces := registrySpaces(t, registryJSON)
	if len(spaces) != len(fleet.Projects) || len(spaces) != 10 {
		t.Fatalf("got %d spaces for %d projects", len(spaces), len(fleet.Projects))
	}
	byID := make(map[string]map[string]any)
	for _, space := range spaces {
		id, _ := space["id"].(string)
		byID[id] = space
	}
	for _, project := range fleet.Projects {
		space := byID[project.Space]
		folder := filepath.Join(home, project.RepoRel)
		if space["name"] != project.Name || space["folder"] != folder {
			t.Fatalf("expected %s at %q for %s, got %v", project.Name, folder, project.Space, space)
		}
		if got, present := space["machine"]; present != (machine != "") || (present && got != machine) {
			t.Fatalf("%s machine=%v present=%t, want %q", project.Name, got, present, machine)
		}
	}
	return byID
}

const darkfactorySpaceID = "sp7ad4b895c2e083864ce25accf8f4184b"

func TestCutoverSpaceBindings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, machine string
		sameHome, rpc bool
	}{
		{name: "local"},
		{name: "remote", machine: "cloud-worker"},
		{name: "same-path", machine: "cloud-worker", sameHome: true},
		{name: "remote-rpc", machine: "build-02.example", rpc: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fleet, home, registry := cutoverFixture(t, false)
			spaces := registrySpaces(t, readCutoverFile(t, registry))
			wantTabs := []any{map[string]any{"id": "t1", "title": "existing tab"}}
			for _, s := range spaces {
				if s["id"] == darkfactorySpaceID {
					s["tabs"], s["color"] = wantTabs, "blue"
				}
				if tc.machine != "" && !tc.sameHome && s["name"] == "Optimization" {
					// A partial migration can leave the hub folder on the requested machine.
					s["machine"] = tc.machine
				}
			}
			writeSpaceRegistry(t, registry, spaces)
			yaml := filepath.Join(home, "fleet.yaml")
			args := []string{"--home", home}
			run := func(extra ...string) string {
				t.Helper()
				return mustGenerateFleet(t, slices.Concat(args, extra)...)
			}
			run("--output", yaml)
			localYAML := readCutoverFile(t, yaml)
			original := readCutoverFile(t, registry)
			spaceHome := home
			if tc.machine != "" && !tc.sameHome {
				// A symlink on the hub must not change a worker's absolute path.
				spaceHome = filepath.Join(home, "worker home")
				if err := os.Symlink(t.TempDir(), spaceHome); err != nil {
					t.Fatal(err)
				}
			}
			if tc.machine != "" {
				args = append(args, "--space-machine", tc.machine, "--space-home", spaceHome+"/")
				out := rejectedSpaceChange(t, registry, slices.Concat(args, []string{"--check-registry"})...)
				if !strings.HasPrefix(out, "FATAL: Herdr Space conflict") {
					t.Fatalf("expected local binding conflict: %s", out)
				}
			}
			ensure := []string{"--ensure-spaces"}
			if tc.rpc {
				ensure = append(ensure, "--use-hc-rpc", "--hc-bin", writeConflictingHC(t, home, registry))
			}
			remoteYAML := filepath.Join(home, "remote-fleet.yaml")
			out := run(slices.Concat(ensure, []string{"--output", remoteYAML})...)
			if !strings.Contains(out, "spaces_created=1 (Hilbert)") {
				t.Fatalf("unexpected Space changes: %s", out)
			}
			if tc.machine == "" && strings.Contains(out, "spaces_repaired=") {
				t.Fatalf("local creation unexpectedly repaired Spaces: %s", out)
			}
			if tc.machine != "" && !strings.Contains(out, "spaces_repaired=9") {
				t.Fatalf("expected all nine existing Spaces rebound: %s", out)
			}
			if readCutoverFile(t, remoteYAML) != localYAML {
				t.Fatal("Space options changed the local fleet YAML")
			}
			bound := readCutoverFile(t, registry)
			byID := checkSpaceBindings(t, bound, fleet, spaceHome, tc.machine)
			if tc.rpc {
				wantTabs = append(wantTabs, map[string]any{"id": "t299", "title": "concurrent-worker"})
			}
			if got := byID[darkfactorySpaceID]; got["color"] != "blue" || !reflect.DeepEqual(got["tabs"], wantTabs) {
				t.Fatalf("lost existing tabs or metadata: %v", got)
			}
			if got := byID["sp22c6ca82eb664595d1e7828b405da2c4"]; !reflect.DeepEqual(got["tabs"], []any{}) {
				t.Fatalf("new Hilbert Space must have an empty tabs array: %v", got)
			}
			if out := run("--check-registry"); !strings.Contains(out, "bound=10 pending=0") {
				t.Fatalf("expected every Space bound, got %s", out)
			}
			if out := run(ensure...); !strings.Contains(out, "bound=10") || readCutoverFile(t, registry) != bound {
				t.Fatalf("second ensure was not a no-op: %s", out)
			}
			backups, err := filepath.Glob(registry + ".pre-df3-*.bak")
			if err != nil || len(backups) != 1 || readCutoverFile(t, backups[0]) != original {
				t.Fatalf("expected one intact pre-bind backup, got %v, %v", backups, err)
			}
		})
	}
}

func TestCutoverLocalSpaceConflicts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, machine string
		worktree      bool
	}{
		{"same-path", "cloud-worker", false},
		{"adopted-worktree", "other-worker", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, home, registry := cutoverFixture(t, true)
			spaces := registrySpaces(t, readCutoverFile(t, registry))
			for _, s := range spaces {
				if !tc.worktree {
					s["machine"] = tc.machine
				} else if s["id"] == darkfactorySpaceID {
					s["machine"] = tc.machine
					s["folder"] = filepath.Join(home, ".local/state/df3-live/trees/darkfactory/T1")
				}
			}
			writeSpaceRegistry(t, registry, spaces)
			for _, action := range []string{"--check-registry", "--ensure-spaces"} {
				out := rejectedSpaceChange(t, registry, "--home", home, action)
				if !strings.HasPrefix(out, "FATAL: Herdr Space conflict for darkfactory (") {
					t.Fatalf("%s did not reject the foreign binding: %s", action, out)
				}
			}
		})
	}
}

func TestCutoverLocalSpaceRepair(t *testing.T) {
	t.Parallel()
	_, fleet, home, registry := cutoverFixture(t, true)
	spaces := registrySpaces(t, readCutoverFile(t, registry))
	// Even a JSON null must be removed for a canonical local binding.
	localMarkers := []any{nil, "", "local"}
	for i, s := range spaces {
		s["machine"] = localMarkers[i%len(localMarkers)]
		if s["name"] == "Optimization" {
			s["folder"] = filepath.Join(home, ".local/state/df3-live/trees/optimization/T1")
		}
	}
	writeSpaceRegistry(t, registry, spaces)
	out := rejectedSpaceChange(t, registry, "--home", home, "--check-registry")
	if !strings.HasPrefix(out, "FATAL: Herdr Space conflict for darkfactory (") {
		t.Fatalf("expected a noncanonical local binding: %s", out)
	}
	out = mustGenerateFleet(t, "--home", home, "--ensure-spaces")
	if !strings.HasPrefix(out, "spaces_created=0 spaces_repaired=10 method=locked_offline ") || strings.Contains(out, "()") {
		t.Fatalf("unexpected repair-only summary: %s", out)
	}
	checkSpaceBindings(t, readCutoverFile(t, registry), fleet, home, "")
	if out := mustGenerateFleet(t, "--home", home, "--check-registry"); !strings.Contains(out, "bound=10 pending=0") {
		t.Fatalf("expected canonical local bindings after repair: %s", out)
	}
}

func TestCutoverLinkedWorktreeSpaceRepair(t *testing.T) {
	t.Parallel()
	_, fleet, home, registry := cutoverFixture(t, true)
	original := readCutoverFile(t, registry)
	addWorktree := func(project, rel string) string {
		t.Helper()
		path := filepath.Join(home, rel)
		if _, err := runtime.Git(filepath.Join(home, "projects", project), "worktree", "add", "--detach", path, "HEAD"); err != nil {
			t.Fatal(err)
		}
		return path
	}
	linked := addWorktree("darkfactory", "worktrees/feature")
	foreign := addWorktree("optimization", "worktrees/foreign")
	misplaced := addWorktree("optimization", ".local/state/df3-live/trees/darkfactory/foreign")
	alias := filepath.Join(home, "linked-alias")
	parent := filepath.Join(home, "parent-alias")
	checkout := filepath.Join(home, "checkout-alias")
	gitAlias := t.TempDir()
	for link, target := range map[string]string{
		alias:                           linked,
		parent:                          filepath.Dir(linked),
		checkout:                        filepath.Join(home, "projects", "darkfactory"),
		filepath.Join(gitAlias, ".git"): filepath.Join(linked, ".git"),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, folder string
		repair       bool
	}{
		{"linked", linked, true},
		{"symlink", alias, false},
		{"symlink-parent", filepath.Join(parent, "feature"), false},
		{"symlink-gitfile", gitAlias, false},
		{"symlink-checkout", checkout, false},
		{"traversal", linked + "/../feature", false},
		{"unrelated-repo", filepath.Join(home, "projects", "optimization"), false},
		{"unrelated-linked", foreign, false},
		{"unrelated-in-managed-tree", misplaced, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := filepath.Join(t.TempDir(), "docs.json")
			spaces := registrySpaces(t, original)
			for _, s := range spaces {
				if s["id"] == darkfactorySpaceID {
					s["name"], s["folder"], s["color"] = "", tc.folder, "blue"
				}
			}
			writeSpaceRegistry(t, reg, spaces)
			if !tc.repair {
				out := rejectedSpaceChange(t, reg, "--home", home, "--ensure-spaces", "--heal-all")
				if !strings.HasPrefix(out, "FATAL: Herdr Space conflict for darkfactory (") {
					t.Fatalf("unexpected rejection: %s", out)
				}
				return
			}
			out := mustGenerateFleet(t, "--home", home, "--registry", reg, "--ensure-spaces")
			if !strings.HasPrefix(out, "spaces_created=0 spaces_repaired=1 method=locked_offline ") {
				t.Fatalf("expected one repair: %s", out)
			}
			byID := checkSpaceBindings(t, readCutoverFile(t, reg), fleet, home, "")
			if byID[darkfactorySpaceID]["color"] != "blue" {
				t.Fatal("repair lost Space metadata")
			}
		})
	}
}

func TestCutoverAdoptedSpaceRepair(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, machine string
	}{
		{"hub-worktree", "local"},
		{"worker-worktree", "cloud-worker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fleet, home, registry := cutoverFixture(t, true)
			worker := filepath.Join(home, "worker")
			root := home
			if tc.machine == "cloud-worker" {
				root = worker
			}
			const stateRel = "custom/state"
			cfg := readCutoverFleet(t, fleet)
			cfg["state_rel"] = stateRel
			input := filepath.Join(home, "custom-fleet.json")
			writeCutoverJSON(t, input, cfg)
			spaces := registrySpaces(t, readCutoverFile(t, registry))
			for _, s := range spaces {
				if s["id"] == darkfactorySpaceID {
					s["name"] = ""
					s["machine"] = tc.machine
					s["folder"] = filepath.Join(root, stateRel, "trees/darkfactory/t1")
				}
			}
			writeSpaceRegistry(t, registry, spaces)
			out := mustGenerateFleet(t, "--input", input, "--home", home, "--space-machine", "cloud-worker",
				"--space-home", worker, "--ensure-spaces")
			if !strings.HasPrefix(out, "spaces_created=0 spaces_repaired=10 method=locked_offline ") {
				t.Fatalf("expected only repairs, got %s", out)
			}
			checkSpaceBindings(t, readCutoverFile(t, registry), input, worker, "cloud-worker")
		})
	}
}

func TestCutoverSpaceHubSymlinks(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"literal-home", "resolved-checkout"} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			alias := filepath.Join(t.TempDir(), "hub-link")
			if err := os.Symlink(home, alias); err != nil {
				t.Fatal(err)
			}
			folder := filepath.Join(alias, "projects/darkfactory")
			if name == "resolved-checkout" {
				if err := os.MkdirAll(filepath.Dir(folder), 0700); err != nil {
					t.Fatal(err)
				}
				checkout := t.TempDir()
				if err := os.Symlink(checkout, folder); err != nil {
					t.Fatal(err)
				}
				folder = checkout
			}
			registry := filepath.Join(home, "docs.json")
			writeSpaceRegistry(t, registry, []map[string]any{
				{"id": darkfactorySpaceID, "name": "Darkfactory", "folder": folder, "tabs": []any{}},
			})
			worker := filepath.Join(home, "worker")
			mustGenerateFleet(t, "--home", alias, "--registry", registry, "--space-home", worker,
				"--space-machine", "cloud-worker", "--ensure-spaces")
			checkSpaceBindings(t, readCutoverFile(t, registry), cutoverPath(t, "fleet-prod.json"), worker, "cloud-worker")
		})
	}
}

func TestCutoverMissingNonCreatableSpaceRPC(t *testing.T) {
	t.Parallel()
	_, fleet, home, registry := cutoverFixture(t, false)
	cfg := readCutoverFleet(t, fleet)
	for _, raw := range cfg["projects"].([]any) {
		project := raw.(map[string]any)
		if project["project"] == "hilbert-agent" {
			project["create_space_if_missing"] = false
		}
	}
	input := filepath.Join(home, "restricted-fleet.json")
	writeCutoverJSON(t, input, cfg)
	out := rejectedSpaceChange(t, registry, "--input", input, "--home", home, "--ensure-spaces",
		"--space-machine", "cloud-worker", "--space-home", filepath.Join(home, "worker"),
		"--use-hc-rpc", "--hc-bin", writeConflictingHC(t, home, registry))
	if out != "FATAL: missing non-creatable Herdr Spaces for: hilbert-agent" {
		t.Fatalf("unexpected RPC error: %s", out)
	}
}

func TestCutoverRemoteSpaceConflicts(t *testing.T) {
	t.Parallel()
	const worker = "/srv/worker"
	const folder = worker + "/projects/darkfactory"
	const tree = worker + "/.local/state/df3-live/trees/darkfactory"
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"foreign-machine", "machine", "other-worker"},
		{"foreign-name", "name", "Other project"},
		{"foreign-folder", "folder", worker + "/unrelated"},
		{"malformed-folder", "folder", 123},
		{"tree-escape", "folder", tree + "/../other"},
		{"tree-prefix", "folder", tree + "-other/task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			registry := filepath.Join(home, "docs.json")
			space := map[string]any{
				"id": darkfactorySpaceID, "name": "Darkfactory", "folder": folder, "machine": "cloud-worker",
			}
			space[tc.field] = tc.value
			writeSpaceRegistry(t, registry, []map[string]any{space})
			out := rejectedSpaceChange(t, registry, "--home", home, "--space-home", worker,
				"--space-machine", "cloud-worker", "--ensure-spaces", "--heal-all")
			if !strings.HasPrefix(out, "FATAL: Herdr Space conflict for darkfactory (") {
				t.Fatalf("expected binding conflict, got %s", out)
			}
		})
	}

	const collision = "FATAL: Herdr Space name/folder collision for darkfactory (Darkfactory)"
	for _, tc := range []struct {
		name   string
		spaces []map[string]any
		want   string
	}{
		{"name-collision", []map[string]any{
			{"id": "other", "name": "Darkfactory", "folder": "/srv/unrelated", "machine": "other-worker"},
		}, collision},
		{"folder-collision", []map[string]any{
			{"id": "other", "name": "Other", "folder": folder, "machine": "cloud-worker"},
		}, collision},
		{"duplicate-managed-id", []map[string]any{
			{"id": darkfactorySpaceID, "name": "Stale", "folder": "/srv/stale"},
			{"id": darkfactorySpaceID, "name": "Darkfactory", "folder": folder, "machine": "cloud-worker"},
		}, "FATAL: duplicate Herdr Space ID " + darkfactorySpaceID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			registry := filepath.Join(home, "docs.json")
			writeSpaceRegistry(t, registry, tc.spaces)
			out := rejectedSpaceChange(t, registry, "--home", home, "--space-home", worker,
				"--space-machine", "cloud-worker", "--ensure-spaces", "--heal-all")
			if out != tc.want {
				t.Fatalf("got %q, want %q", out, tc.want)
			}
		})
	}
}

func TestCutoverSpaceFolderScope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, target string
		other        any
		collision    bool
	}{
		{"local-vs-worker", "", "cloud-worker", false},
		{"worker-vs-local", "cloud-worker", nil, false},
		{"worker-vs-worker", "cloud-worker", "other-worker", false},
		{"local-vs-local", "", nil, true},
		{"local-vs-empty", "", "", true},
		{"local-vs-sentinel", "", "local", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			registry := filepath.Join(home, "docs.json")
			other := map[string]any{"id": "other", "name": "Other", "folder": filepath.Join(home, "projects/darkfactory")}
			if tc.other != nil {
				other["machine"] = tc.other
			}
			writeSpaceRegistry(t, registry, []map[string]any{other})
			args := []string{"--home", home}
			if tc.target != "" {
				args = append(args, "--space-machine", tc.target, "--space-home", home)
			}
			if tc.collision {
				out := rejectedSpaceChange(t, registry, slices.Concat(args, []string{"--ensure-spaces"})...)
				if out != "FATAL: Herdr Space name/folder collision for darkfactory (Darkfactory)" {
					t.Fatalf("unexpected local collision error: %s", out)
				}
				return
			}
			args = append(args, "--registry", registry)
			mustGenerateFleet(t, slices.Concat(args, []string{"--ensure-spaces"})...)
			out := mustGenerateFleet(t, slices.Concat(args, []string{"--check-registry"})...)
			if !strings.Contains(out, "bound=10 pending=0") {
				t.Fatalf("same path on different machines should be independent: %s", out)
			}
			got := registrySpaces(t, readCutoverFile(t, registry))
			if len(got) != 11 || !reflect.DeepEqual(got[0], other) {
				t.Fatalf("unrelated Spaces changed: %v", got)
			}
		})
	}
}

func TestCutoverUnrelatedSpaceWithNonStringFolder(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	registry := filepath.Join(home, "docs.json")
	other := map[string]any{"id": "unrelated", "name": "Scratch", "folder": float64(123)}
	writeSpaceRegistry(t, registry, []map[string]any{other})
	mustGenerateFleet(t, "--home", home, "--registry", registry, "--ensure-spaces",
		"--space-home", "/srv/worker", "--space-machine", "cloud-worker")
	got := registrySpaces(t, readCutoverFile(t, registry))
	if len(got) != 11 || !reflect.DeepEqual(got[0], other) {
		t.Fatalf("unrelated Space changed: %v", got)
	}
}

func TestCutoverRejectsInvalidSpaceOptions(t *testing.T) {
	t.Parallel()
	const worker = "/srv/worker"
	const badHost = "FATAL: invalid --space-machine host"
	const badHome = "FATAL: --space-home must be a clean, absolute, non-root directory"
	const incomplete = "FATAL: supply --space-machine and --space-home together"
	reject := func(name, want string, options ...string) {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			registry := filepath.Join(home, "docs.json")
			writeSpaceRegistry(t, registry, []map[string]any{})
			original := readCutoverFile(t, registry)
			args := []string{"--home", home, "--registry", registry, "--ensure-spaces",
				"--output", filepath.Join(home, "fleet.yaml"), "--mkdirs"}
			out, err := runFleetGenerator(t, slices.Concat(args, options)...)
			if err == nil || out != want {
				t.Fatalf("expected %q, got %v: %s", want, err, out)
			}
			entries, err := os.ReadDir(home)
			if err != nil || len(entries) != 1 || readCutoverFile(t, registry) != original {
				t.Fatalf("bad options caused side effects: %v, %v", entries, err)
			}
		})
	}
	reject("missing-machine-value", "Supply a value for --space-machine", "--space-machine")
	reject("missing-home-value", "Supply a value for --space-home", "--space-home")
	reject("machine-only", incomplete, "--space-machine", "cloud-worker")
	reject("home-only", incomplete, "--space-home", worker)
	reject("empty-machine", "Supply a value for --space-machine", "--space-machine", "", "--space-home", worker)
	reject("empty-home", "Supply a value for --space-home", "--space-machine", "worker", "--space-home", "")
	reject("machine-option", "Supply a value for --space-machine", "--space-machine", "--heal-all", "--space-home", worker)
	reject("folder-too-long", "FATAL: --space-home makes the Herdr folder for darkfactory too long",
		"--space-machine", "worker", "--space-home", strings.Repeat("/dir", 1024))

	for _, tc := range []struct{ name, value string }{
		{"machine-path", "worker/other"},
		{"machine-placeholder", "host__DF_WORKER"},
		{"machine-too-long", strings.Repeat("a", 129)},
		{"machine-whitespace", "bad host"},
		{"machine-control", "worker\n"},
		{"machine-leading-dot", ".worker"},
		{"machine-trailing-dash", "worker-"},
		{"machine-local", "local"},
		{"machine-LOCAL", "LOCAL"},
		{"machine-expression", "$(id)"},
	} {
		reject(tc.name, badHost, "--space-machine", tc.value, "--space-home", worker)
	}
	for _, tc := range []struct{ name, value string }{
		{"relative", "relative"},
		{"root", "/"},
		{"leading-space", " " + worker},
		{"trailing-space", worker + " "},
		{"blank-component", "/srv/ /worker"},
		{"empty-component", worker + "//repo"},
		{"double-trailing-slash", worker + "//"},
		{"dot-component", worker + "/./repo"},
		{"traversal", worker + "/../other"},
		{"home-placeholder", worker + "/__DF_HOME__"},
		{"home-control", worker + "\n"},
		{"home-expression", worker + "/$(id)"},
	} {
		reject(tc.name, badHome, "--space-machine", "worker", "--space-home", tc.value)
	}
	for _, char := range ";|&$`'\"\\<>(){}[]*?!#~" {
		reject(fmt.Sprintf("machine-metachar-%U", char), badHost, "--space-machine", "worker"+string(char)+"id", "--space-home", worker)
		reject(fmt.Sprintf("home-metachar-%U", char), badHome, "--space-machine", "worker", "--space-home", worker+string(char)+"id")
	}
}

// The first doc.set races with a new Darkfactory tab and returns a CAS conflict.
func writeConflictingHC(t *testing.T, fakeHome, regPath string) string {
	t.Helper()
	fakeHC := filepath.Join(fakeHome, "fake-hc.py")
	conflictFlag := filepath.Join(fakeHome, "conflict-once")
	hcScript := `#!/usr/bin/env python3
import json, pathlib, sys
if len(sys.argv) < 2 or sys.argv[1] != "connect":
    sys.exit(2)
reg = pathlib.Path(` + fmt.Sprintf("%q", regPath) + `)
flag = pathlib.Path(` + fmt.Sprintf("%q", conflictFlag) + `)
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    req = json.loads(raw)
    rid = req["id"]
    m = req["method"]
    if m == "hello":
        print(json.dumps({"jsonrpc":"2.0","id":rid,"result":{"generation":1}}), flush=True)
    elif m == "doc.get":
        doc = json.loads(reg.read_text(encoding="utf-8"))
        entry = doc["herdr-app"]
        print(json.dumps({"jsonrpc":"2.0","id":rid,"result":{"version":entry["version"],"value":entry["value"]}}), flush=True)
    elif m == "doc.set":
        doc = json.loads(reg.read_text(encoding="utf-8"))
        entry = doc["herdr-app"]
        if not flag.exists():
            # Simulate concurrent Herdr write between doc.get and doc.set!
            flag.write_text("1", encoding="utf-8")
            for s in entry["value"]["spaces"]:
                if s.get("name") == "Darkfactory":
                    s.setdefault("tabs", []).append({"id": "t299", "title": "concurrent-worker"})
            entry["version"] += 1
            reg.write_text(json.dumps(doc), encoding="utf-8")
            print(json.dumps({"jsonrpc":"2.0","id":rid,"error":{"code":-32000,"message":"conflict","data":{"kind":"conflict"}}}), flush=True)
            continue
        if req["params"]["version"] != entry["version"]:
            print(json.dumps({"jsonrpc":"2.0","id":rid,"error":{"code":-32000,"message":"conflict","data":{"kind":"conflict"}}}), flush=True)
            continue
        entry["value"] = req["params"]["value"]
        entry["version"] += 1
        reg.write_text(json.dumps(doc), encoding="utf-8")
        print(json.dumps({"jsonrpc":"2.0","id":rid,"result":{"version":entry["version"]}}), flush=True)
`
	if err := os.WriteFile(fakeHC, []byte(hcScript), 0700); err != nil {
		t.Fatal(err)
	}
	return fakeHC
}

func TestEnsureSpacesHerdrCASConflictRetryAndLiveGuard(t *testing.T) {
	t.Parallel()
	cutoverDir, fleetJSONPath, fakeHome, regPath := cutoverFixture(t, false)

	// Subtest A: verify the CAS retry preserves the concurrent tab.
	fakeHC := writeConflictingHC(t, fakeHome, regPath)
	cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"),
		"--input", fleetJSONPath, "--home", fakeHome, "--registry", regPath, "--ensure-spaces", "--use-hc-rpc", "--hc-bin", fakeHC)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("CAS RPC --ensure-spaces failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "method=hc_doc_set version=12") || !strings.Contains(string(out), "spaces_created=1 (Hilbert)") {
		t.Fatalf("unexpected CAS RPC output: %s", out)
	}
	// Verify BOTH Hilbert Space AND concurrent Darkfactory tab t299 survived!
	finalBytes, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(finalBytes), "sp22c6ca82eb664595d1e7828b405da2c4") || !strings.Contains(string(finalBytes), "t299") {
		t.Fatalf("CAS retry lost concurrent edit or Hilbert space: %s", finalBytes)
	}

	// Subtest B: Live flocked core.lock with missing hc binary MUST fail closed and NEVER overwrite docs.json!
	_, _, fakeHome2, regPath2 := cutoverFixture(t, false)
	coreLockPath := filepath.Join(filepath.Dir(regPath2), "core.lock")
	lockFile, err := os.OpenFile(coreLockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	beforeBytes, _ := os.ReadFile(regPath2)
	cmd2 := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"),
		"--input", fleetJSONPath, "--home", fakeHome2, "--registry", regPath2, "--ensure-spaces")
	cmd2.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + fakeHome2}
	out2, err2 := cmd2.CombinedOutput()
	if err2 == nil || !strings.Contains(string(out2), "refusing unsafe direct docs.json overwrite") {
		t.Fatalf("expected fail-closed when core.lock is flocked without hc, got err=%v out=%s", err2, out2)
	}
	afterBytes, _ := os.ReadFile(regPath2)
	if string(beforeBytes) != string(afterBytes) {
		t.Fatal("docs.json was modified while core.lock was flocked!")
	}

	// Subtest C: Offline --ensure-spaces MUST hold Herdr's shared core.lock exclusive flock
	// across the ENTIRE read -> modify -> write -> atomic rename sequence so a concurrent
	// herdr-core startup cannot acquire core.lock before os.replace completes.
	_, _, fakeHome3, regPath3 := cutoverFixture(t, false)
	coreLock3 := filepath.Join(filepath.Dir(regPath3), "core.lock")
	siteDir := filepath.Join(fakeHome3, "pyhook")
	if err := os.MkdirAll(siteDir, 0700); err != nil {
		t.Fatal(err)
	}
	probeJSON := filepath.Join(fakeHome3, "lock-probe.json")
	waiterDone := filepath.Join(fakeHome3, "waiter-done.json")
	siteCustomize := `import fcntl, json, os, pathlib, subprocess, sys, time

_real_replace = os.replace
_core_lock = ` + fmt.Sprintf("%q", coreLock3) + `
_reg_path = ` + fmt.Sprintf("%q", regPath3) + `
_probe_out = ` + fmt.Sprintf("%q", probeJSON) + `
_waiter_out = ` + fmt.Sprintf("%q", waiterDone) + `

def _checked_replace(src, dst):
    if os.path.abspath(str(dst)) == os.path.abspath(_reg_path):
        clean_env = {k: v for k, v in os.environ.items() if k != "PYTHONPATH"}
        # 1. Non-blocking concurrent herdr-core startup probe MUST get BlockingIOError (EWOULDBLOCK).
        nb_code = (
            "import fcntl, os, sys\n"
            "fd = os.open(sys.argv[1], os.O_RDWR)\n"
            "try:\n"
            "    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)\n"
            "except BlockingIOError:\n"
            "    sys.exit(42)\n"
            "sys.exit(0)\n"
        )
        nb = subprocess.run([sys.executable, "-c", nb_code, _core_lock], env=clean_env, close_fds=True)
        # 2. Spawn a blocking concurrent herdr-core startup waiter; it MUST stay blocked until after os.replace + unlock!
        waiter_code = (
            "import fcntl, json, os, pathlib, sys\n"
            "lock_p, reg_p, out_p = sys.argv[1:4]\n"
            "fd = os.open(lock_p, os.O_RDWR)\n"
            "fcntl.flock(fd, fcntl.LOCK_EX)\n"
            "raw = pathlib.Path(reg_p).read_text(encoding='utf-8')\n"
            "saw_hilbert = 'sp22c6ca82eb664595d1e7828b405da2c4' in raw\n"
            "tmp = out_p + '.tmp'\n"
            "pathlib.Path(tmp).write_text(json.dumps({'saw_hilbert': saw_hilbert}), encoding='utf-8')\n"
            "os.replace(tmp, out_p)\n"
            "fcntl.flock(fd, fcntl.LOCK_UN)\n"
            "os.close(fd)\n"
        )
        waiter = subprocess.Popen(
            [sys.executable, "-c", waiter_code, _core_lock, _reg_path, _waiter_out],
            env=clean_env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            close_fds=True,
        )
        time.sleep(0.08)
        waiter_still_blocked = waiter.poll() is None and not os.path.exists(_waiter_out)
        pathlib.Path(_probe_out).write_text(
            json.dumps({
                "nonblock_rc": nb.returncode,
                "waiter_blocked_before_replace": waiter_still_blocked,
            }),
            encoding="utf-8",
        )
    return _real_replace(src, dst)

os.replace = _checked_replace
`
	if err := os.WriteFile(filepath.Join(siteDir, "sitecustomize.py"), []byte(siteCustomize), 0600); err != nil {
		t.Fatal(err)
	}
	cmd3 := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"),
		"--input", fleetJSONPath, "--home", fakeHome3, "--registry", regPath3, "--ensure-spaces")
	cmd3.Env = append(os.Environ(), "PYTHONPATH="+siteDir)
	out3, err3 := cmd3.CombinedOutput()
	if err3 != nil {
		t.Fatalf("offline --ensure-spaces with lock probe failed: %v\n%s", err3, out3)
	}
	if !strings.Contains(string(out3), "spaces_created=1 (Hilbert)") || !strings.Contains(string(out3), "method=locked_offline") {
		t.Fatalf("unexpected offline output: %s", out3)
	}
	probeBytes, err := os.ReadFile(probeJSON)
	if err != nil {
		t.Fatalf("os.replace lock probe did not execute: %v", err)
	}
	var probe struct {
		NonblockRC                 int  `json:"nonblock_rc"`
		WaiterBlockedBeforeReplace bool `json:"waiter_blocked_before_replace"`
	}
	if err := json.Unmarshal(probeBytes, &probe); err != nil {
		t.Fatal(err)
	}
	if probe.NonblockRC != 42 {
		t.Fatalf("core.lock was NOT held exclusively across os.replace! nonblock_rc=%d (want 42=BlockingIOError)", probe.NonblockRC)
	}
	if !probe.WaiterBlockedBeforeReplace {
		t.Fatal("concurrent herdr-core startup acquired core.lock BEFORE os.replace completed!")
	}
	// Wait for concurrent herdr-core waiter to acquire core.lock after release and inspect docs.json.
	deadline := time.Now().Add(5 * time.Second)
	var waiterBytes []byte
	for time.Now().Before(deadline) {
		if b, readErr := os.ReadFile(waiterDone); readErr == nil {
			waiterBytes = b
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(waiterBytes) == 0 {
		t.Fatal("concurrent herdr-core waiter never acquired core.lock after generate-fleet exited (lock leaked!)")
	}
	var waiterRes struct {
		SawHilbert bool `json:"saw_hilbert"`
	}
	if err := json.Unmarshal(waiterBytes, &waiterRes); err != nil {
		t.Fatal(err)
	}
	if !waiterRes.SawHilbert {
		t.Fatal("concurrent herdr-core waiter did not observe Hilbert Space after acquiring released core.lock")
	}
	// Confirm core.lock is cleanly unlocked once both processes finish.
	postLock, err := os.OpenFile(coreLock3, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer postLock.Close()
	if err := syscall.Flock(int(postLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("core.lock still locked after offline write finished: %v", err)
	}
	_ = syscall.Flock(int(postLock.Fd()), syscall.LOCK_UN)
}

func writeFakeSystemctl(t *testing.T, binDir, stateDir, unitDir, logFile string) {
	t.Helper()
	script := `#!/usr/bin/env bash
set -euo pipefail
STATE_DIR="` + stateDir + `"
UNIT_DIR="` + unitDir + `"
LOG_FILE="` + logFile + `"
mkdir -p "${STATE_DIR}" "${UNIT_DIR}"
printf '%s\n' "$*" >> "${LOG_FILE}"
[ "${1:-}" = "--user" ] && shift
cmd="${1:-}"; shift || true

get_state() {
  local u="$1"
  if [ -f "${STATE_DIR}/${u}.active" ]; then
    cat "${STATE_DIR}/${u}.active"
  else
    echo "inactive"
  fi
}

case "${cmd}" in
  daemon-reload)
    exit 0 ;;
  is-active)
    quiet=0
    if [ "${1:-}" = "--quiet" ]; then quiet=1; shift; fi
    u="$1"
    if [ -f "${STATE_DIR}/${u}.query_fail_empty" ]; then
      exit 1
    fi
    if [ -f "${STATE_DIR}/${u}.activate_after_preflight" ]; then
      rm -f "${STATE_DIR}/${u}.activate_after_preflight"
      echo "active" > "${STATE_DIR}/${u}.active"
      [ "$quiet" -eq 0 ] && echo "inactive"
      exit 3
    fi
    if [ -f "${STATE_DIR}/${u}.query_fail_after_preflight" ]; then
      rm -f "${STATE_DIR}/${u}.query_fail_after_preflight"
      : > "${STATE_DIR}/${u}.query_fail_empty"
      st="$(get_state "${u}")"
      [ "$quiet" -eq 0 ] && echo "${st}"
      [ "${st}" = "active" ] && exit 0 || exit 3
    fi
    st="$(get_state "${u}")"
    [ "$quiet" -eq 0 ] && echo "${st}"
    [ "${st}" = "active" ] && exit 0 || exit 3 ;;
  is-enabled)
    u="$1"
    if [ -f "${STATE_DIR}/${u}.enabled_fail_empty" ]; then
      exit 1
    fi
    if [ -f "${STATE_DIR}/${u}.enabled_fail_after_preflight" ]; then
      rm -f "${STATE_DIR}/${u}.enabled_fail_after_preflight"
      : > "${STATE_DIR}/${u}.enabled_fail_empty"
    fi
    if [ -L "${UNIT_DIR}/${u}" ] && [ "$(readlink "${UNIT_DIR}/${u}")" = "/dev/null" ]; then
      echo "masked"; exit 1
    fi
    if [ -f "${STATE_DIR}/${u}.enabled" ]; then
      cat "${STATE_DIR}/${u}.enabled"; exit 0
    fi
    echo "disabled"; exit 1 ;;
  show)
    # Supports: show -p MainPID --value <unit>
    unit="${@: -1}"
    if [ -f "${STATE_DIR}/${unit}.mainpid" ]; then
      cat "${STATE_DIR}/${unit}.mainpid"
    else
      echo "0"
    fi
    exit 0 ;;
  mask)
    u="$1"
    # Faithfully reproduce systemd user-unit regular-file mask failure!
    if [ -e "${UNIT_DIR}/${u}" ] && [ ! -L "${UNIT_DIR}/${u}" ]; then
      echo "Failed to mask unit: File ${UNIT_DIR}/${u} already exists." >&2
      exit 1
    fi
    ln -sf /dev/null "${UNIT_DIR}/${u}"
    echo "masked" > "${STATE_DIR}/${u}.enabled"
    exit 0 ;;
  unmask)
    u="$1"
    if [ -L "${UNIT_DIR}/${u}" ] && [ "$(readlink "${UNIT_DIR}/${u}")" = "/dev/null" ]; then
      rm -f "${UNIT_DIR}/${u}"
    fi
    exit 0 ;;
  disable)
    u="$1"
    echo "disabled" > "${STATE_DIR}/${u}.enabled"
    exit 0 ;;
  stop)
    u="$1"
    if [ -f "${STATE_DIR}/${u}.refuse_stop" ]; then
      echo "Failed to stop ${u}: simulated stuck service" >&2
      exit 1
    fi
    if [ -f "${STATE_DIR}/${u}.stay_active" ]; then
      exit 0
    fi
    echo "inactive" > "${STATE_DIR}/${u}.active"
    exit 0 ;;
  enable)
    now=0
    if [ "${1:-}" = "--now" ]; then now=1; shift; fi
    u="$1"
    if [ -L "${UNIT_DIR}/${u}" ] && [ "$(readlink "${UNIT_DIR}/${u}")" = "/dev/null" ]; then
      echo "Unit ${u} is masked." >&2
      exit 1
    fi
    if [ ! -f "${UNIT_DIR}/${u}" ]; then
      echo "Unit file ${u} does not exist." >&2
      exit 1
    fi
    echo "enabled" > "${STATE_DIR}/${u}.enabled"
    if [ "$now" -eq 1 ]; then
      if [ -f "${STATE_DIR}/${u}.fail_start" ]; then
        echo "Job for ${u} failed." >&2
        echo "failed" > "${STATE_DIR}/${u}.active"
        exit 1
      fi
      echo "active" > "${STATE_DIR}/${u}.active"
    fi
    exit 0 ;;
  start)
    u="$1"
    if [ -L "${UNIT_DIR}/${u}" ] && [ "$(readlink "${UNIT_DIR}/${u}")" = "/dev/null" ]; then
      echo "Unit ${u} is masked." >&2
      exit 1
    fi
    if [ ! -f "${UNIT_DIR}/${u}" ]; then
      echo "Unit file ${u} does not exist." >&2
      exit 1
    fi
    if [ -f "${STATE_DIR}/${u}.fail_start" ]; then
      echo "Job for ${u} failed." >&2
      echo "failed" > "${STATE_DIR}/${u}.active"
      exit 1
    fi
    echo "active" > "${STATE_DIR}/${u}.active"
    exit 0 ;;
  *)
    echo "unsupported fake systemctl cmd: ${cmd}" >&2
    exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "systemctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
}

func resolveLiveSandbox(t *testing.T) (imageID, toolsDir string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no user home")
	}
	toolsDir = filepath.Join(home, ".local", "state", "df3-live", "tools")
	if _, err := os.Stat(filepath.Join(toolsDir, "go", "bin", "go")); err != nil {
		t.Skip("staged L1 tools bundle not present on this host")
	}
	out, err := exec.CommandContext(t.Context(), "docker", "image", "inspect", "--format", "{{.Id}}", "df3-l1-sandbox:local").Output()
	if err != nil {
		t.Skip("df3-l1-sandbox:local image not present on this host")
	}
	imageID = strings.TrimSpace(string(out))
	return imageID, toolsDir
}

func TestCutoverRegularUserUnitMaskAutoRestoreAndZeroTokenArgv(t *testing.T) {
	t.Parallel()
	imageID, toolsDir := resolveLiveSandbox(t)
	v3Bin, err := filepath.Abs(filepath.Join("..", "..", "bin", "df3"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(v3Bin); err != nil {
		t.Skip("v3/bin/df3 not built yet")
	}

	// ── Subtest A: Regular-file user unit + df3 start failure => auto-restore v2! ──
	t.Run("AutoRestoreOnDF3StartFailure", func(t *testing.T) {
		t.Parallel()
		cutoverDir, _, fakeHome, regPath := cutoverFixture(t, true)
		unitDir := filepath.Join(fakeHome, ".config", "systemd", "user")
		if err := os.MkdirAll(unitDir, 0700); err != nil {
			t.Fatal(err)
		}
		origUnit := "[Unit]\nDescription=v2 regular user unit\n[Service]\nExecStart=/bin/true\n"
		v2UnitPath := filepath.Join(unitDir, "darkfactory-dispatcher.service")
		if err := os.WriteFile(v2UnitPath, []byte(origUnit), 0644); err != nil {
			t.Fatal(err)
		}
		fakeBin := filepath.Join(fakeHome, "fakebin")
		fakeState := filepath.Join(fakeHome, "fakectl-state")
		logFile := filepath.Join(fakeHome, "systemctl.log")
		if err := os.MkdirAll(fakeBin, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(fakeState, 0700); err != nil {
			t.Fatal(err)
		}
		writeFakeSystemctl(t, fakeBin, fakeState, unitDir, logFile)
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"), []byte("active\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.enabled"), []byte("enabled\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-daemon.service.fail_start"), []byte("1\n"), 0600)

		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "cutover-to-df3.sh"),
			"--apply", "--skip-build", "--force", "--home", fakeHome, "--registry", regPath, "--tools", toolsDir, "--image", imageID)
		cmd.Env = append(os.Environ(),
			"DF3_PREPEND_PATH="+fakeBin,
			"DF3_STOP_WAIT_ITERS=2", "DF3_STOP_WAIT_SLEEP=0.05",
			"DF3_HEALTH_WAIT_ITERS=2", "DF3_HEALTH_WAIT_SLEEP=0.05",
		)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected cutover failure when df3-daemon fails to start:\n%s", out)
		}
		// Original regular user unit MUST be restored intact, NOT left masked or deleted, and ACTIVE!
		st, lstatErr := os.Lstat(v2UnitPath)
		if lstatErr != nil || !st.Mode().IsRegular() {
			t.Fatalf("v2 regular unit was not restored after failure: err=%v mode=%v\nout:\n%s", lstatErr, st, out)
		}
		restoredBytes, _ := os.ReadFile(v2UnitPath)
		if string(restoredBytes) != origUnit {
			t.Fatalf("restored v2 unit contents mismatch: %q", restoredBytes)
		}
		v2State, _ := os.ReadFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"))
		if strings.TrimSpace(string(v2State)) != "active" {
			t.Fatalf("v2 dispatcher left inactive after failed cutover (both down!): state=%q\nout:\n%s", v2State, out)
		}
	})

	// ── Subtest B: Happy-path cutover with regular user unit + listener UID/MainPID check + ZERO token in curl argv! ──
	t.Run("HappyPathMaskArchiveAndZeroTokenArgv", func(t *testing.T) {
		t.Parallel()
		cutoverDir, _, fakeHome, regPath := cutoverFixture(t, true)
		unitDir := filepath.Join(fakeHome, ".config", "systemd", "user")
		if err := os.MkdirAll(unitDir, 0700); err != nil {
			t.Fatal(err)
		}
		origUnit := "[Unit]\nDescription=v2 regular user unit\n[Service]\nExecStart=/bin/true\n"
		v2UnitPath := filepath.Join(unitDir, "darkfactory-dispatcher.service")
		if err := os.WriteFile(v2UnitPath, []byte(origUnit), 0644); err != nil {
			t.Fatal(err)
		}

		// Pre-seed valid Book DB and 0600 bridge token so health check verifies real Book + real loopback HTTP listener.
		stateDir := filepath.Join(fakeHome, ".local", "state", "df3-live")
		cfgDir := filepath.Join(fakeHome, ".config", "df3")
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0700); err != nil {
			t.Fatal(err)
		}
		b, err := book.Open(filepath.Join(stateDir, "book.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := b.Change(1, "seed", func(x *book.Tx) error {
			x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		b.Close()

		secretToken := "tok_deadbeef_secret_cutover_canary_99887766"
		if err := os.WriteFile(filepath.Join(cfgDir, "bridge.token"), []byte(secretToken+"\n"), 0600); err != nil {
			t.Fatal(err)
		}

		var gotAuth atomic.Bool
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+secretToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			gotAuth.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"counts":{"projects":10},"profiles":["quick","feature","hardened","research"]}`))
		})}
		go srv.Serve(ln)
		defer srv.Close()

		fakeBin := filepath.Join(fakeHome, "fakebin")
		fakeState := filepath.Join(fakeHome, "fakectl-state")
		logFile := filepath.Join(fakeHome, "systemctl.log")
		curlArgvLog := filepath.Join(fakeHome, "curl-argv.log")
		if err := os.MkdirAll(fakeBin, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(fakeState, 0700); err != nil {
			t.Fatal(err)
		}
		writeFakeSystemctl(t, fakeBin, fakeState, unitDir, logFile)
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"), []byte("active\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.enabled"), []byte("enabled\n"), 0600)
		// Current test process owns ln socket! Set MainPID = os.Getpid().
		_ = os.WriteFile(filepath.Join(fakeState, "df3-hilbert-bridge.service.mainpid"), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0600)

		// Spy curl wrapper: logs full argv before exec'ing real /usr/bin/curl!
		realCurl, err := exec.LookPath("curl")
		if err != nil {
			t.Fatal(err)
		}
		curlSpy := "#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> " + fmt.Sprintf("%q", curlArgvLog) + "\nexec " + fmt.Sprintf("%q", realCurl) + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "curl"), []byte(curlSpy), 0755); err != nil {
			t.Fatal(err)
		}

		// Plant a poisoned ~/.curlrc and proxy env vars to prove curl -q --noproxy '*' ignores both!
		if err := os.WriteFile(filepath.Join(fakeHome, ".curlrc"), []byte("proxy = \"http://127.0.0.1:1\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		var env []string
		for _, kv := range os.Environ() {
			k := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
			if k == "HTTP_PROXY" || k == "ALL_PROXY" || k == "NO_PROXY" || k == "CURL_HOME" {
				continue
			}
			env = append(env, kv)
		}
		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "cutover-to-df3.sh"),
			"--apply", "--skip-build", "--force",
			"--home", fakeHome, "--registry", regPath, "--tools", toolsDir, "--image", imageID,
			"--bridge-addr", ln.Addr().String())
		cmd.Env = append(env,
			"DF3_PREPEND_PATH="+fakeBin,
			"DF3_STOP_WAIT_ITERS=3", "DF3_STOP_WAIT_SLEEP=0.05",
			"DF3_HEALTH_WAIT_ITERS=5", "DF3_HEALTH_WAIT_SLEEP=0.05",
			"CURL_HOME="+fakeHome,
			"HTTP_PROXY=http://127.0.0.1:1",
			"http_proxy=http://127.0.0.1:1",
			"ALL_PROXY=http://127.0.0.1:1",
			"NO_PROXY=",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("happy-path cutover failed: %v\n%s", err, out)
		}
		if !gotAuth.Load() {
			t.Fatal("bridge listener did not receive authenticated health check")
		}
		// 1. Verify v2 unit is now cleanly masked -> /dev/null AND backup preserves exact original unit!
		linkTarget, err := os.Readlink(v2UnitPath)
		if err != nil || linkTarget != "/dev/null" {
			t.Fatalf("expected v2 unit masked to /dev/null, got target=%q err=%v", linkTarget, err)
		}
		bakBytes, err := os.ReadFile(filepath.Join(fakeHome, ".local", "state", "df3", "v2-backup", "darkfactory-dispatcher.service"))
		if err != nil || string(bakBytes) != origUnit {
			t.Fatalf("archived v2 backup mismatch: err=%v got=%q", err, bakBytes)
		}
		// 2. Verify curl argv NEVER contained bearer token or -H Authorization, AND pinned -q + --noproxy '*'!
		argvLogBytes, err := os.ReadFile(curlArgvLog)
		if err != nil {
			t.Fatal(err)
		}
		argvLog := string(argvLogBytes)
		if strings.Contains(argvLog, secretToken) || strings.Contains(argvLog, "Bearer") || strings.Contains(argvLog, "Authorization") {
			t.Fatalf("bearer token leaked in curl argv: %s", argvLog)
		}
		if !strings.HasPrefix(strings.TrimSpace(argvLog), "-q ") {
			t.Fatalf("expected curl to pass -q as its first flag to ignore ~/.curlrc, got argv: %s", argvLog)
		}
		if !strings.Contains(argvLog, "--noproxy *") {
			t.Fatalf("expected curl to pass --noproxy '*' for direct loopback, got argv: %s", argvLog)
		}
		if !strings.Contains(argvLog, "--config -") {
			t.Fatalf("expected curl --config - stdin auth, got argv: %s", argvLog)
		}
	})

	// ── Subtest D: Stale pre-build v2 snapshot MUST be rechecked immediately before stopping/switching! ──
	t.Run("StalePreflightSnapshotRecheckedBeforeSwitch", func(t *testing.T) {
		t.Parallel()
		cutoverDir, _, fakeHome, regPath := cutoverFixture(t, true)
		unitDir := filepath.Join(fakeHome, ".config", "systemd", "user")
		if err := os.MkdirAll(unitDir, 0700); err != nil {
			t.Fatal(err)
		}
		origUnit := "[Unit]\nDescription=v2 stale preflight test\n[Service]\nExecStart=/bin/true\n"
		v2UnitPath := filepath.Join(unitDir, "darkfactory-dispatcher.service")
		if err := os.WriteFile(v2UnitPath, []byte(origUnit), 0644); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(fakeHome, ".local", "state", "df3-live")
		cfgDir := filepath.Join(fakeHome, ".config", "df3")
		_ = os.MkdirAll(stateDir, 0700)
		_ = os.MkdirAll(cfgDir, 0700)
		b, err := book.Open(filepath.Join(stateDir, "book.db"))
		if err != nil {
			t.Fatal(err)
		}
		_ = b.Change(1, "seed", func(x *book.Tx) error {
			x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
			return nil
		})
		b.Close()
		secretToken := "tok_stale_recheck_canary_12345"
		_ = os.WriteFile(filepath.Join(cfgDir, "bridge.token"), []byte(secretToken+"\n"), 0600)

		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+secretToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"counts":{"projects":10},"profiles":["quick","feature","hardened","research"]}`))
		})}
		go srv.Serve(ln)
		defer srv.Close()

		fakeBin := filepath.Join(fakeHome, "fakebin")
		fakeState := filepath.Join(fakeHome, "fakectl-state")
		logFile := filepath.Join(fakeHome, "systemctl.log")
		_ = os.MkdirAll(fakeBin, 0700)
		_ = os.MkdirAll(fakeState, 0700)
		writeFakeSystemctl(t, fakeBin, fakeState, unitDir, logFile)
		// Preflight observes inactive, then v2 starts (active) BEFORE Step C switch!
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"), []byte("inactive\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.activate_after_preflight"), []byte("1\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-hilbert-bridge.service.mainpid"), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0600)

		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "cutover-to-df3.sh"),
			"--apply", "--skip-build", "--force",
			"--home", fakeHome, "--registry", regPath, "--tools", toolsDir, "--image", imageID,
			"--bridge-addr", ln.Addr().String())
		cmd.Env = append(os.Environ(),
			"DF3_PREPEND_PATH="+fakeBin,
			"DF3_STOP_WAIT_ITERS=3", "DF3_STOP_WAIT_SLEEP=0.05",
			"DF3_HEALTH_WAIT_ITERS=5", "DF3_HEALTH_WAIT_SLEEP=0.05",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cutover with post-preflight v2 activation failed: %v\n%s", err, out)
		}
		ctlLogBytes, _ := os.ReadFile(logFile)
		ctlLog := string(ctlLogBytes)
		stopIdx := strings.Index(ctlLog, "--user stop darkfactory-dispatcher.service")
		startDF3Idx := strings.Index(ctlLog, "--user enable --now df3-daemon.service")
		if stopIdx < 0 || startDF3Idx < 0 || stopIdx > startDF3Idx {
			t.Fatalf("cutover skipped stopping newly-active v2 before starting df3!\nlog:\n%s", ctlLog)
		}
		v2State, _ := os.ReadFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"))
		if strings.TrimSpace(string(v2State)) != "inactive" {
			t.Fatalf("v2 dispatcher left active alongside df3: state=%q", v2State)
		}
	})

	// ── Subtest E: Unknown/empty status query during cutover (preflight OR pre-switch) MUST abort fail-closed! ──
	t.Run("AbortsOnEmptyOrFailedV2StatusQuery", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			flag string
		}{
			{name: "PreflightEmptyQuery", flag: "darkfactory-dispatcher.service.query_fail_empty"},
			{name: "PreSwitchEmptyQuery", flag: "darkfactory-dispatcher.service.query_fail_after_preflight"},
			{name: "PreflightEmptyIsEnabled", flag: "darkfactory-dispatcher.service.enabled_fail_empty"},
			{name: "PreSwitchEmptyIsEnabled", flag: "darkfactory-dispatcher.service.enabled_fail_after_preflight"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cutoverDir, _, fakeHome, regPath := cutoverFixture(t, true)
				unitDir := filepath.Join(fakeHome, ".config", "systemd", "user")
				_ = os.MkdirAll(unitDir, 0700)
				v2UnitPath := filepath.Join(unitDir, "darkfactory-dispatcher.service")
				origUnit := "[Unit]\nDescription=v2 intact\n"
				_ = os.WriteFile(v2UnitPath, []byte(origUnit), 0644)

				fakeBin := filepath.Join(fakeHome, "fakebin")
				fakeState := filepath.Join(fakeHome, "fakectl-state")
				logFile := filepath.Join(fakeHome, "systemctl.log")
				_ = os.MkdirAll(fakeBin, 0700)
				_ = os.MkdirAll(fakeState, 0700)
				writeFakeSystemctl(t, fakeBin, fakeState, unitDir, logFile)
				_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"), []byte("active\n"), 0600)
				_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.enabled"), []byte("enabled\n"), 0600)
				_ = os.WriteFile(filepath.Join(fakeState, tc.flag), []byte("1\n"), 0600)

				cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "cutover-to-df3.sh"),
					"--apply", "--skip-build", "--force",
					"--home", fakeHome, "--registry", regPath, "--tools", toolsDir, "--image", imageID)
				cmd.Env = append(os.Environ(),
					"DF3_PREPEND_PATH="+fakeBin,
					"DF3_STOP_WAIT_ITERS=2", "DF3_STOP_WAIT_SLEEP=0.05",
				)
				out, err := cmd.CombinedOutput()
				if err == nil {
					t.Fatalf("%s: expected cutover to abort on empty/failed v2 status query:\n%s", tc.name, out)
				}
				ctlLog, _ := os.ReadFile(logFile)
				for _, forbidden := range []string{"mask darkfactory-dispatcher", "enable --now df3-daemon", "enable --now df3-hilbert-bridge"} {
					if strings.Contains(string(ctlLog), forbidden) {
						t.Fatalf("%s: cutover executed %q despite unknown/empty v2 status!\nlog:\n%s", tc.name, forbidden, ctlLog)
					}
				}
				st, lerr := os.Lstat(v2UnitPath)
				if lerr != nil || !st.Mode().IsRegular() {
					t.Fatalf("%s: v2 unit file was mutated despite abort: err=%v st=%v", tc.name, lerr, st)
				}
			})
		}
	})

	// ── Subtest F: Auto-restore direction MUST refuse to unmask/start v2 when df3 status query returns exit 1 + empty stdout! ──
	t.Run("AutoRestoreRefusesV2StartOnEmptyDF3StatusQuery", func(t *testing.T) {
		t.Parallel()
		cutoverDir, _, fakeHome, regPath := cutoverFixture(t, true)
		unitDir := filepath.Join(fakeHome, ".config", "systemd", "user")
		_ = os.MkdirAll(unitDir, 0700)
		v2UnitPath := filepath.Join(unitDir, "darkfactory-dispatcher.service")
		_ = os.WriteFile(v2UnitPath, []byte("[Unit]\nDescription=v2 auto-restore guard\n"), 0644)

		fakeBin := filepath.Join(fakeHome, "fakebin")
		fakeState := filepath.Join(fakeHome, "fakectl-state")
		logFile := filepath.Join(fakeHome, "systemctl.log")
		_ = os.MkdirAll(fakeBin, 0700)
		_ = os.MkdirAll(fakeState, 0700)
		writeFakeSystemctl(t, fakeBin, fakeState, unitDir, logFile)
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"), []byte("active\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.enabled"), []byte("enabled\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-daemon.service.fail_start"), []byte("1\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-daemon.service.query_fail_empty"), []byte("1\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-hilbert-bridge.service.query_fail_empty"), []byte("1\n"), 0600)

		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "cutover-to-df3.sh"),
			"--apply", "--skip-build", "--force",
			"--home", fakeHome, "--registry", regPath, "--tools", toolsDir, "--image", imageID)
		cmd.Env = append(os.Environ(),
			"DF3_PREPEND_PATH="+fakeBin,
			"DF3_STOP_WAIT_ITERS=2", "DF3_STOP_WAIT_SLEEP=0.05",
		)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected cutover failure:\n%s", out)
		}
		if !strings.Contains(string(out), "auto-restore could not confirm df3 shutdown") {
			t.Fatalf("expected auto-restore fail-closed diagnostic, got:\n%s", out)
		}
		ctlLog, _ := os.ReadFile(logFile)
		for _, forbidden := range []string{"unmask darkfactory-dispatcher", "start darkfactory-dispatcher", "enable darkfactory-dispatcher"} {
			if strings.Contains(string(ctlLog), forbidden) {
				t.Fatalf("auto-restore ran %q despite empty/errored df3 status queries!\nlog:\n%s", forbidden, ctlLog)
			}
		}
		linkTarget, rerr := os.Readlink(v2UnitPath)
		if rerr != nil || linkTarget != "/dev/null" {
			t.Fatalf("expected v2 unit to remain masked when df3 shutdown unconfirmed, got target=%q err=%v", linkTarget, rerr)
		}
		v2State, _ := os.ReadFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"))
		if strings.TrimSpace(string(v2State)) == "active" {
			t.Fatal("auto-restore restarted v2 while df3 status query returned empty/error!")
		}
	})

	// ── Subtest C: Rogue listener / MainPID mismatch MUST NOT receive bearer credentials! ──
	t.Run("RefusesSendingTokenToUnownedListener", func(t *testing.T) {
		t.Parallel()
		cutoverDir, _, fakeHome, regPath := cutoverFixture(t, true)
		unitDir := filepath.Join(fakeHome, ".config", "systemd", "user")
		if err := os.MkdirAll(unitDir, 0700); err != nil {
			t.Fatal(err)
		}
		origUnit := "[Unit]\nDescription=v2 regular user unit\n[Service]\nExecStart=/bin/true\n"
		if err := os.WriteFile(filepath.Join(unitDir, "darkfactory-dispatcher.service"), []byte(origUnit), 0644); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(fakeHome, ".local", "state", "df3-live")
		cfgDir := filepath.Join(fakeHome, ".config", "df3")
		_ = os.MkdirAll(stateDir, 0700)
		_ = os.MkdirAll(cfgDir, 0700)
		b, err := book.Open(filepath.Join(stateDir, "book.db"))
		if err != nil {
			t.Fatal(err)
		}
		_ = b.Change(1, "seed", func(x *book.Tx) error {
			x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
			return nil
		})
		b.Close()
		_ = os.WriteFile(filepath.Join(cfgDir, "bridge.token"), []byte("tok_never_send_to_rogue\n"), 0600)

		var rogueHits atomic.Int32
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rogueHits.Add(1)
			w.WriteHeader(http.StatusOK)
		})}
		go srv.Serve(ln)
		defer srv.Close()

		// Spawn a benign child process that does NOT own ln's socket to use as mismatched MainPID.
		sleeper := exec.CommandContext(t.Context(), "sleep", "30")
		if err := sleeper.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }()

		fakeBin := filepath.Join(fakeHome, "fakebin")
		fakeState := filepath.Join(fakeHome, "fakectl-state")
		_ = os.MkdirAll(fakeBin, 0700)
		_ = os.MkdirAll(fakeState, 0700)
		writeFakeSystemctl(t, fakeBin, fakeState, unitDir, filepath.Join(fakeHome, "systemctl.log"))
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"), []byte("active\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.enabled"), []byte("enabled\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-hilbert-bridge.service.mainpid"), []byte(fmt.Sprintf("%d\n", sleeper.Process.Pid)), 0600)

		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "cutover-to-df3.sh"),
			"--apply", "--skip-build", "--force",
			"--home", fakeHome, "--registry", regPath, "--tools", toolsDir, "--image", imageID,
			"--bridge-addr", ln.Addr().String())
		cmd.Env = append(os.Environ(),
			"DF3_PREPEND_PATH="+fakeBin,
			"DF3_STOP_WAIT_ITERS=2", "DF3_STOP_WAIT_SLEEP=0.05",
			"DF3_HEALTH_WAIT_ITERS=2", "DF3_HEALTH_WAIT_SLEEP=0.05",
		)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("cutover must fail when listener MainPID does not own socket:\n%s", out)
		}
		if rogueHits.Load() != 0 {
			t.Fatalf("bearer credentials were sent to unverified listener (%d hits)!", rogueHits.Load())
		}
		v2State, _ := os.ReadFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"))
		if strings.TrimSpace(string(v2State)) != "active" {
			t.Fatalf("v2 dispatcher not auto-restored after listener verification failure: %q", v2State)
		}
	})
}

func TestCutoverL1SandboxPreflightFailsClosedBeforeTouchingV2(t *testing.T) {
	t.Parallel()
	v3Bin, err := filepath.Abs(filepath.Join("..", "..", "bin", "df3"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(v3Bin); err != nil {
		t.Skip("v3/bin/df3 not built yet")
	}
	cutoverDir, _, fakeHome, regPath := cutoverFixture(t, true)
	unitDir := filepath.Join(fakeHome, ".config", "systemd", "user")
	_ = os.MkdirAll(unitDir, 0700)
	v2UnitPath := filepath.Join(unitDir, "darkfactory-dispatcher.service")
	_ = os.WriteFile(v2UnitPath, []byte("[Unit]\nDescription=v2\n"), 0644)

	// Empty tools dir with bogus image ID -> L1 sandbox probe MUST fail BEFORE touching v2!
	brokenTools := filepath.Join(fakeHome, "broken-tools")
	_ = os.MkdirAll(filepath.Join(brokenTools, "go", "bin"), 0700)
	_ = os.MkdirAll(filepath.Join(brokenTools, "node", "bin"), 0700)
	_ = os.WriteFile(filepath.Join(brokenTools, "go", "bin", "go"), []byte("#!/bin/sh\nexit 1\n"), 0755)
	_ = os.WriteFile(filepath.Join(brokenTools, "node", "bin", "node"), []byte("#!/bin/sh\nexit 1\n"), 0755)

	fakeBin := filepath.Join(fakeHome, "fakebin")
	fakeState := filepath.Join(fakeHome, "fakectl-state")
	logFile := filepath.Join(fakeHome, "systemctl.log")
	_ = os.MkdirAll(fakeBin, 0700)
	_ = os.MkdirAll(fakeState, 0700)
	writeFakeSystemctl(t, fakeBin, fakeState, unitDir, logFile)
	_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"), []byte("active\n"), 0600)

	cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "cutover-to-df3.sh"),
		"--apply", "--skip-build", "--force",
		"--home", fakeHome, "--registry", regPath,
		"--tools", brokenTools,
		"--image", "sha256:"+strings.Repeat("0", 64))
	cmd.Env = append(os.Environ(), "DF3_PREPEND_PATH="+fakeBin)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected cutover to fail closed on broken L1 sandbox:\n%s", out)
	}
	ctlLog, _ := os.ReadFile(logFile)
	for _, forbidden := range []string{"stop darkfactory-dispatcher", "disable darkfactory-dispatcher", "mask darkfactory-dispatcher"} {
		if strings.Contains(string(ctlLog), forbidden) {
			t.Fatalf("cutover touched v2 dispatcher (%q) despite failed L1 sandbox preflight!\nlog:\n%s", forbidden, ctlLog)
		}
	}
	v2State, _ := os.ReadFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"))
	if strings.TrimSpace(string(v2State)) != "active" {
		t.Fatalf("v2 dispatcher state changed despite preflight failure: %q", v2State)
	}
}

func TestRollbackRefusesToStartV2WhenDF3FailsToStop(t *testing.T) {
	t.Parallel()
	cutoverDir, err := filepath.Abs(filepath.Join("..", "..", "ops", "cutover"))
	if err != nil {
		t.Fatal(err)
	}

	setupRollbackFixture := func(t *testing.T) (fakeHome, fakeBin, fakeState, unitDir, logFile, bookPath, spoolFile string) {
		t.Helper()
		fakeHome = t.TempDir()
		unitDir = filepath.Join(fakeHome, ".config", "systemd", "user")
		backupDir := filepath.Join(fakeHome, ".local", "state", "df3", "v2-backup")
		stateDir := filepath.Join(fakeHome, ".local", "state", "df3-live")
		spoolDir := filepath.Join(stateDir, "spools", "darkfactory")
		fakeBin = filepath.Join(fakeHome, "fakebin")
		fakeState = filepath.Join(fakeHome, "fakectl-state")
		logFile = filepath.Join(fakeHome, "systemctl.log")
		for _, d := range []string{unitDir, backupDir, stateDir, spoolDir, fakeBin, fakeState} {
			if err := os.MkdirAll(d, 0700); err != nil {
				t.Fatal(err)
			}
		}
		// Masked v2 unit + archived original regular user unit.
		if err := os.Symlink("/dev/null", filepath.Join(unitDir, "darkfactory-dispatcher.service")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(backupDir, "darkfactory-dispatcher.service"), []byte("[Unit]\nDescription=restored v2\n"), 0600); err != nil {
			t.Fatal(err)
		}
		// Book & spool audit evidence that rollback MUST retain untouched.
		bookPath = filepath.Join(stateDir, "book.db")
		spoolFile = filepath.Join(spoolDir, "ticket.json")
		_ = os.WriteFile(bookPath, []byte("book-evidence-bytes"), 0600)
		_ = os.WriteFile(spoolFile, []byte(`{"id":"audit"}`), 0600)

		writeFakeSystemctl(t, fakeBin, fakeState, unitDir, logFile)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-daemon.service.active"), []byte("active\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-hilbert-bridge.service.active"), []byte("active\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"), []byte("inactive\n"), 0600)
		return
	}

	// Subtest A1: df3-daemon stop command exits 1 and stays active -> MUST refuse to start v2!
	t.Run("StopCommandFails", func(t *testing.T) {
		t.Parallel()
		fakeHome, fakeBin, fakeState, _, logFile, bookPath, spoolFile := setupRollbackFixture(t)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-daemon.service.refuse_stop"), []byte("1\n"), 0600)

		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "rollback-to-v2.sh"), "--apply", "--home", fakeHome)
		cmd.Env = append(os.Environ(), "DF3_PREPEND_PATH="+fakeBin, "DF3_STOP_WAIT_ITERS=2", "DF3_STOP_WAIT_SLEEP=0.05")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("rollback must fail when df3-daemon fails to stop:\n%s", out)
		}
		ctlLog, _ := os.ReadFile(logFile)
		for _, forbidden := range []string{"unmask darkfactory-dispatcher", "enable --now darkfactory-dispatcher", "start darkfactory-dispatcher"} {
			if strings.Contains(string(ctlLog), forbidden) {
				t.Fatalf("rollback attempted %q while df3-daemon was still active!\nlog:\n%s", forbidden, ctlLog)
			}
		}
		v2State, _ := os.ReadFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"))
		if strings.TrimSpace(string(v2State)) == "active" {
			t.Fatal("rollback started v2 while df3-daemon was still active (split brain)!")
		}
		if b, _ := os.ReadFile(bookPath); string(b) != "book-evidence-bytes" {
			t.Fatal("rollback damaged Book")
		}
		if s, _ := os.ReadFile(spoolFile); string(s) != `{"id":"audit"}` {
			t.Fatal("rollback damaged spool")
		}
	})

	// Subtest A2: stop returns 0 but df3-daemon remains active -> poll catches it & refuses to start v2!
	t.Run("UnitStaysActiveAfterStop", func(t *testing.T) {
		t.Parallel()
		fakeHome, fakeBin, fakeState, _, logFile, _, _ := setupRollbackFixture(t)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-daemon.service.stay_active"), []byte("1\n"), 0600)

		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "rollback-to-v2.sh"), "--apply", "--home", fakeHome)
		cmd.Env = append(os.Environ(), "DF3_PREPEND_PATH="+fakeBin, "DF3_STOP_WAIT_ITERS=2", "DF3_STOP_WAIT_SLEEP=0.05")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("rollback must fail when df3-daemon stays active after stop:\n%s", out)
		}
		ctlLog, _ := os.ReadFile(logFile)
		if strings.Contains(string(ctlLog), "darkfactory-dispatcher") {
			t.Fatalf("rollback touched v2 while df3-daemon stayed active:\n%s", ctlLog)
		}
	})

	// Subtest A3: Fake systemctl returns exit 1 + empty stdout for all df3 status queries ->
	// MUST fail closed WITHOUT unmasking or starting v2!
	t.Run("QueryFailureEmptyStdoutRefusesV2Restore", func(t *testing.T) {
		t.Parallel()
		fakeHome, fakeBin, fakeState, unitDir, logFile, bookPath, spoolFile := setupRollbackFixture(t)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-daemon.service.query_fail_empty"), []byte("1\n"), 0600)
		_ = os.WriteFile(filepath.Join(fakeState, "df3-hilbert-bridge.service.query_fail_empty"), []byte("1\n"), 0600)

		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "rollback-to-v2.sh"), "--apply", "--home", fakeHome)
		cmd.Env = append(os.Environ(), "DF3_PREPEND_PATH="+fakeBin, "DF3_STOP_WAIT_ITERS=2", "DF3_STOP_WAIT_SLEEP=0.05")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("rollback must fail closed when df3 status query exits 1 with empty stdout:\n%s", out)
		}
		ctlLog, _ := os.ReadFile(logFile)
		for _, forbidden := range []string{
			"unmask darkfactory-dispatcher",
			"enable --now darkfactory-dispatcher",
			"enable darkfactory-dispatcher",
			"start darkfactory-dispatcher",
		} {
			if strings.Contains(string(ctlLog), forbidden) {
				t.Fatalf("rollback ran %q despite exit-1 empty df3 status queries!\nlog:\n%s", forbidden, ctlLog)
			}
		}
		linkTarget, rerr := os.Readlink(filepath.Join(unitDir, "darkfactory-dispatcher.service"))
		if rerr != nil || linkTarget != "/dev/null" {
			t.Fatalf("v2 unit should remain masked after failed df3 status query, got target=%q err=%v", linkTarget, rerr)
		}
		v2State, _ := os.ReadFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"))
		if strings.TrimSpace(string(v2State)) == "active" {
			t.Fatal("rollback started v2 despite exit-1 empty df3 status queries!")
		}
		if b, _ := os.ReadFile(bookPath); string(b) != "book-evidence-bytes" {
			t.Fatal("rollback damaged Book")
		}
		if s, _ := os.ReadFile(spoolFile); string(s) != `{"id":"audit"}` {
			t.Fatal("rollback damaged spool")
		}
	})

	// Subtest B: Both df3 services stop cleanly -> rollback restores archived v2 unit, starts v2, retains Book & spools!
	t.Run("CleanStopRestoresArchivedV2AndRetainsEvidence", func(t *testing.T) {
		t.Parallel()
		fakeHome, fakeBin, fakeState, unitDir, _, bookPath, spoolFile := setupRollbackFixture(t)

		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "rollback-to-v2.sh"), "--apply", "--home", fakeHome)
		cmd.Env = append(os.Environ(), "DF3_PREPEND_PATH="+fakeBin, "DF3_STOP_WAIT_ITERS=3", "DF3_STOP_WAIT_SLEEP=0.05")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("clean rollback failed: %v\n%s", err, out)
		}
		v2Unit := filepath.Join(unitDir, "darkfactory-dispatcher.service")
		st, err := os.Lstat(v2Unit)
		if err != nil || !st.Mode().IsRegular() {
			t.Fatalf("archived v2 regular unit not restored: err=%v st=%v", err, st)
		}
		body, _ := os.ReadFile(v2Unit)
		if string(body) != "[Unit]\nDescription=restored v2\n" {
			t.Fatalf("restored v2 unit content mismatch: %q", body)
		}
		v2State, _ := os.ReadFile(filepath.Join(fakeState, "darkfactory-dispatcher.service.active"))
		if strings.TrimSpace(string(v2State)) != "active" {
			t.Fatalf("v2 dispatcher not active after rollback: %q", v2State)
		}
		if b, _ := os.ReadFile(bookPath); string(b) != "book-evidence-bytes" {
			t.Fatal("rollback did not retain Book")
		}
		if s, _ := os.ReadFile(spoolFile); string(s) != `{"id":"audit"}` {
			t.Fatal("rollback did not retain spools")
		}
		if _, err := os.Stat(filepath.Join(fakeHome, ".local", "state", "df3-live", "STOP")); err != nil {
			t.Fatal("rollback did not leave STOP fence")
		}
	})
}

func TestRealDockerL1SandboxGoPytestNode(t *testing.T) {
	t.Parallel()
	imageID, toolsDir := resolveLiveSandbox(t)
	d := t.TempDir()
	repoDir := filepath.Join(d, "repo")
	if err := os.MkdirAll(repoDir, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":      "module l1check\n\ngo 1.24\n",
		"ok_test.go":  "package l1check\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n",
		"test_ok.py":  "def test_ok():\n    assert 2 + 2 == 4\n",
		"ok.test.mjs": "import test from 'node:test';\nimport assert from 'node:assert/strict';\ntest('ok', () => assert.equal(2+2, 4));\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"add", "."}, {"commit", "-m", "init"}} {
		if _, err := runtime.Git(repoDir, args...); err != nil {
			t.Fatal(err)
		}
	}
	sha, err := runtime.Git(repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	v3Bin, err := filepath.Abs(filepath.Join("..", "..", "bin", "df3"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(v3Bin); err != nil {
		t.Skip("v3/bin/df3 not built yet")
	}
	spoolDir := filepath.Join(d, "spool")
	if err := os.MkdirAll(spoolDir, 0700); err != nil {
		t.Fatal(err)
	}
	nonceBytes := make([]byte, 16)
	_, _ = rand.Read(nonceBytes)
	ticketPath := filepath.Join(spoolDir, "l1real")
	tk := map[string]any{
		"Runner": v3Bin,
		"Image":  imageID,
		"Tools":  toolsDir,
		"Nonce":  hex.EncodeToString(nonceBytes),
		"Wall":   int64(60 * time.Second),
		"Idle":   int64(60 * time.Second),
		"Job": map[string]any{
			"ID":       "l1real",
			"Role":     "check",
			"Tree":     repoDir,
			"SHA":      sha,
			"ReadOnly": true,
			"Seat":     map[string]string{"Provider": "codex", "Family": "openai", "Model": "gpt-6.3-astra"},
			"Args":     []string{"command", "go vet ./... && go test -count=1 ./... && pytest -q && node --test ok.test.mjs"},
		},
	}
	raw, _ := json.Marshal(tk)
	if err := os.WriteFile(ticketPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), v3Bin, "batch", ticketPath)
	// Strip DOCKER_HOST and isolate HOME to prove rootless Docker socket auto-discovery.
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "DOCKER_HOST=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "HOME="+d)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("df3 batch real Docker L1 check failed: %v\n%s", err, out)
	}
	resBytes, err := os.ReadFile(ticketPath + ".result")
	if err != nil {
		t.Fatal(err)
	}
	var res runtime.Result
	if err := json.Unmarshal(resBytes, &res); err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "DONE" || res.Exit != 0 || res.SHA != sha {
		t.Fatalf("real Docker L1 check did not pass: %+v", res)
	}
}

func TestProvisionCLIHomesCodexConfigAndOAuthRefresh(t *testing.T) {
	t.Parallel()
	cutoverDir, err := filepath.Abs(filepath.Join("..", "..", "ops", "cutover"))
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(cutoverDir, "provision-cli-homes.sh")

	runProvision := func(t *testing.T, fakeHome, fleetJSON, cliRoot string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "bash", scriptPath, fleetJSON, cliRoot)
		var env []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "HOME=") {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env, "HOME="+fakeHome)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	setupHome := func(t *testing.T) (fakeHome, fleetJSON, cliRoot string) {
		t.Helper()
		fakeHome = t.TempDir()
		if err := os.Chmod(fakeHome, 0700); err != nil {
			t.Fatal(err)
		}
		fleetJSON = filepath.Join(fakeHome, "fleet.json")
		if err := os.WriteFile(fleetJSON, []byte(`{"projects":[{"project":"darkfactory"}]}`), 0600); err != nil {
			t.Fatal(err)
		}
		cliRoot = filepath.Join(fakeHome, ".local", "state", "df3-live", "cli")
		return fakeHome, fleetJSON, cliRoot
	}

	t.Run("CodexConfigToml", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)

		// Seed host ~/.codex/auth.json so auth.json symlink behavior is also verified.
		hostCodexDir := filepath.Join(fakeHome, ".codex")
		if err := os.MkdirAll(hostCodexDir, 0700); err != nil {
			t.Fatal(err)
		}
		hostAuth := filepath.Join(hostCodexDir, "auth.json")
		if err := os.WriteFile(hostAuth, []byte(`{"fixture":"host"}`+"\n"), 0600); err != nil {
			t.Fatal(err)
		}

		// 1. Missing .codex/config.toml -> creates regular 0600 file with default TUI setting.
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("initial provision failed: %v\n%s", err, out)
		}
		codexDir := filepath.Join(cliRoot, "darkfactory", ".codex")
		cfgPath := filepath.Join(codexDir, "config.toml")
		st, err := os.Lstat(cfgPath)
		if err != nil {
			t.Fatalf("stat .codex/config.toml: %v", err)
		}
		if !st.Mode().IsRegular() {
			t.Fatalf("expected regular .codex/config.toml, got mode %v", st.Mode())
		}
		if perm := st.Mode().Perm(); perm != 0600 {
			t.Fatalf("expected .codex/config.toml perm 0600, got %04o", perm)
		}
		gotBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		wantDefault := "[tui]\nscreen_reader_detection_done = true\n"
		if string(gotBytes) != wantDefault {
			t.Fatalf("unexpected default config.toml: got %q want %q", string(gotBytes), wantDefault)
		}
		authLink, err := os.Readlink(filepath.Join(codexDir, "auth.json"))
		if err != nil || authLink != hostAuth {
			t.Fatalf("expected auth.json symlink -> %q, got target=%q err=%v", hostAuth, authLink, err)
		}

		// 2. Existing regular user-owned config.toml (e.g. with runtime.Trust entries) is preserved untouched.
		customCfg := "[tui]\nscreen_reader_detection_done = true\n\n[projects.\"/tmp/repo\"]\ntrust_level = \"trusted\"\n"
		if err := os.WriteFile(cfgPath, []byte(customCfg), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision with existing regular config.toml failed: %v\n%s", err, out)
		}
		preservedBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(preservedBytes) != customCfg {
			t.Fatalf("existing config.toml was modified: got %q want %q", string(preservedBytes), customCfg)
		}

		// 3. Group-writable regular config.toml fails closed.
		if err := os.Chmod(cfgPath, 0620); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected group-writable config.toml to fail closed, got success:\n%s", out)
		}

		// 4. Symlink config.toml fails closed.
		if err := os.Remove(cfgPath); err != nil {
			t.Fatal(err)
		}
		targetCfg := filepath.Join(fakeHome, "external-config.toml")
		if err := os.WriteFile(targetCfg, []byte(wantDefault), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(targetCfg, cfgPath); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected symlink .codex/config.toml to fail closed, got success:\n%s", out)
		}
	})

	t.Run("AntigravityOAuthTokenRefresh", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)

		hostTokenDir := filepath.Join(fakeHome, ".gemini", "antigravity-cli")
		if err := os.MkdirAll(hostTokenDir, 0700); err != nil {
			t.Fatal(err)
		}
		hostToken := filepath.Join(hostTokenDir, "antigravity-oauth-token")
		if err := os.WriteFile(hostToken, []byte(`{"fixture":"host"}`+"\n"), 0600); err != nil {
			t.Fatal(err)
		}

		// Initial provision links host token.
		out, err := runProvision(t, fakeHome, fleetJSON, cliRoot)
		if err != nil {
			t.Fatalf("initial provision failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provision_cli_homes_ok") {
			t.Fatalf("expected provision_cli_homes_ok, got: %s", out)
		}

		// Simulate atomic OAuth refresh replacing symlink with a uid-owned 0600 regular file.
		projToken := filepath.Join(cliRoot, "darkfactory", ".gemini", "antigravity-cli", "antigravity-oauth-token")
		if err := os.Remove(projToken); err != nil {
			t.Fatal(err)
		}
		refreshed := `{"fixture":"refreshed"}` + "\n"
		if err := os.WriteFile(projToken, []byte(refreshed), 0600); err != nil {
			t.Fatal(err)
		}
		out, err = runProvision(t, fakeHome, fleetJSON, cliRoot)
		if err != nil {
			t.Fatalf("provision must accept uid-owned 0600 regular oauth token: %v\n%s", err, out)
		}
		if !strings.Contains(out, "provision_cli_homes_ok") {
			t.Fatalf("expected provision_cli_homes_ok after atomic OAuth refresh, got: %s", out)
		}
		gotToken, err := os.ReadFile(projToken)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotToken) != refreshed {
			t.Fatalf("refreshed oauth token was overwritten: got %q want %q", string(gotToken), refreshed)
		}

		// Group-readable (0640) regular token file MUST fail closed.
		if err := os.Chmod(projToken, 0640); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected group-readable oauth token to fail closed, got success:\n%s", out)
		}

		// World-readable (0604) regular token file MUST fail closed.
		if err := os.Chmod(projToken, 0604); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected world-readable oauth token to fail closed, got success:\n%s", out)
		}
	})

	t.Run("CodexPostCompactionHookAndPiAuthProvisioning", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)

		// Seed host ~/.pi/agent/auth.json so .pi/agent linking is verified alongside Codex hooks.
		hostPiDir := filepath.Join(fakeHome, ".pi", "agent")
		if err := os.MkdirAll(hostPiDir, 0700); err != nil {
			t.Fatal(err)
		}
		hostPiAuth := filepath.Join(hostPiDir, "auth.json")
		if err := os.WriteFile(hostPiAuth, []byte(`{"openai":{"type":"oauth"}}`+"\n"), 0600); err != nil {
			t.Fatal(err)
		}

		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision failed: %v\n%s", err, out)
		}

		codexDir := filepath.Join(cliRoot, "darkfactory", ".codex")
		hooksJSONPath := filepath.Join(codexDir, "hooks.json")
		hookScriptPath := filepath.Join(codexDir, "hooks", "post_compact_skill_restore.py")

		stJSON, err := os.Lstat(hooksJSONPath)
		if err != nil || !stJSON.Mode().IsRegular() || stJSON.Mode().Perm() != 0600 {
			t.Fatalf("expected regular 0600 hooks.json, got st=%v err=%v", stJSON, err)
		}
		stScript, err := os.Lstat(hookScriptPath)
		if err != nil || !stScript.Mode().IsRegular() || stScript.Mode().Perm() != 0700 {
			t.Fatalf("expected regular 0700 post_compact_skill_restore.py, got st=%v err=%v", stScript, err)
		}

		// Verify every hook entry sets additionalContextLimit == 0 and points to the isolated hook script.
		rawHooks, err := os.ReadFile(hooksJSONPath)
		if err != nil {
			t.Fatal(err)
		}
		var hooksDoc struct {
			Hooks map[string][]struct {
				Matcher string `json:"matcher"`
				Hooks   []struct {
					Type                   string `json:"type"`
					Command                string `json:"command"`
					AdditionalContextLimit *int   `json:"additionalContextLimit"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(rawHooks, &hooksDoc); err != nil {
			t.Fatalf("parse hooks.json: %v", err)
		}
		for _, ev := range []string{"SessionStart", "PostToolUse"} {
			entries := hooksDoc.Hooks[ev]
			if len(entries) == 0 || len(entries[0].Hooks) == 0 {
				t.Fatalf("missing %s hook in provisioned hooks.json", ev)
			}
			h := entries[0].Hooks[0]
			if h.AdditionalContextLimit == nil || *h.AdditionalContextLimit != 0 {
				t.Fatalf("%s hook must explicitly set additionalContextLimit=0, got %+v", ev, h.AdditionalContextLimit)
			}
			if !strings.Contains(h.Command, hookScriptPath) {
				t.Fatalf("%s command %q does not reference isolated script %q", ev, h.Command, hookScriptPath)
			}
		}
		if _, hasPostCompact := hooksDoc.Hooks["PostCompact"]; hasPostCompact {
			t.Fatalf("obsolete PostCompact hook must not be provisioned in hooks.json: %s", rawHooks)
		}
		if got := hooksDoc.Hooks["SessionStart"][0].Matcher; got != "^(startup|resume|compact|clear|fork)$" {
			t.Fatalf("SessionStart matcher=%q want ^(startup|resume|compact|clear|fork)$", got)
		}

		// Verify pi auth symlink in isolated CLI home.
		piLink, err := os.Readlink(filepath.Join(cliRoot, "darkfactory", ".pi", "agent", "auth.json"))
		if err != nil || piLink != hostPiAuth {
			t.Fatalf("expected .pi/agent/auth.json -> %q, got %q err=%v", hostPiAuth, piLink, err)
		}

		// Execute the provisioned hook end-to-end against a >4500-char skill inside a trusted root
		// and verify zero truncation + SHA drift warning + paired provenance verification.
		trustedSkillDir := filepath.Join(fakeHome, ".agents", "skills", "go-verify")
		if err := os.MkdirAll(trustedSkillDir, 0700); err != nil {
			t.Fatal(err)
		}
		skillFile := filepath.Join(trustedSkillDir, "SKILL.md")
		sentinel := "GO_PROVISION_TAIL_SENTINEL_4500"
		skillBody := "---\nname: go-verify\n---\n" + strings.Repeat("Preserve invariants across compaction.\n", 130) + sentinel + "\n"
		if len(skillBody) <= 4500 {
			t.Fatalf("expected >4500-char fixture, got %d", len(skillBody))
		}
		if err := os.WriteFile(skillFile, []byte(skillBody), 0600); err != nil {
			t.Fatal(err)
		}
		useCmd := exec.CommandContext(t.Context(), "python3", "-I", hookScriptPath, "use", "go-verify", skillFile)
		useCmd.Env = append(os.Environ(), "HOME="+fakeHome)
		useOut, err := useCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("provisioned hook use failed: %v\n%s", err, useOut)
		}
		receipt := strings.TrimSpace(string(useOut))
		transcript := filepath.Join(fakeHome, "session.jsonl")
		callArgs, _ := json.Marshal(map[string]string{
			"command": fmt.Sprintf("python3 -I %s use go-verify %s", hookScriptPath, skillFile),
		})
		lines := fmt.Sprintf(
			"{\"type\":\"session_meta\",\"payload\":{\"id\":\"s1\"}}\n"+
				"{\"type\":\"response_item\",\"payload\":{\"type\":\"function_call\",\"name\":\"Bash\",\"call_id\":\"c1\",\"arguments\":%q}}\n"+
				"{\"type\":\"response_item\",\"payload\":{\"type\":\"function_call_output\",\"call_id\":\"c1\",\"output\":%q}}\n",
			string(callArgs), receipt,
		)
		if err := os.WriteFile(transcript, []byte(lines), 0600); err != nil {
			t.Fatal(err)
		}
		hookPayload, _ := json.Marshal(map[string]any{
			"hook_event_name": "SessionStart",
			"source":          "compact",
			"session_id":      "s1",
			"cwd":             fakeHome,
			"transcript_path": transcript,
		})
		runRestore := func() string {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), "python3", "-I", hookScriptPath)
			cmd.Env = append(os.Environ(), "HOME="+fakeHome)
			cmd.Stdin = strings.NewReader(string(hookPayload))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("provisioned hook compact restore failed: %v\n%s", err, out)
			}
			var resp struct {
				HookSpecificOutput struct {
					AdditionalContext string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			if err := json.Unmarshal(out, &resp); err != nil {
				t.Fatalf("parse hook output: %v\n%s", err, out)
			}
			return resp.HookSpecificOutput.AdditionalContext
		}
		restored := runRestore()
		if len(restored) <= 4500 || !strings.Contains(restored, sentinel) {
			t.Fatalf("restored context truncated or missing sentinel (len=%d)", len(restored))
		}
		// Modify skill on disk -> SHA drift warning must trigger and tampered content must NOT appear.
		if err := os.WriteFile(skillFile, []byte("TAMPERED_AFTER_USE\n"), 0600); err != nil {
			t.Fatal(err)
		}
		drifted := runRestore()
		if !strings.Contains(drifted, "SKILL_SHA_CHANGED") || strings.Contains(drifted, "TAMPERED_AFTER_USE") {
			t.Fatalf("expected SKILL_SHA_CHANGED warning without tampered body, got:\n%s", drifted)
		}

		// P1-6: Stale hook script & outdated hooks.json (wrong additionalContextLimit, missing PostToolUse,
		// and stale legacy PostCompact entry) MUST be atomically refreshed while preserving unrelated custom hooks!
		canonicalBytes, err := os.ReadFile(filepath.Join(cutoverDir, "..", "..", "..", "ops", "codex", "hooks", "post_compact_skill_restore.py"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hookScriptPath, []byte("#!/usr/bin/env python3\n# stale v0\n"), 0700); err != nil {
			t.Fatal(err)
		}
		staleHooks := `{"hooks":{"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"echo custom-keep"}]},{"matcher":"compact","hooks":[{"type":"command","command":"python3 -I /stale/post_compact_skill_restore.py","additionalContextLimit":2500}]}],"PostCompact":[{"matcher":"^(manual|auto)$","hooks":[{"type":"command","command":"python3 -I /stale/post_compact_skill_restore.py","timeout":15,"additionalContextLimit":0}]}]}}`
		if err := os.WriteFile(hooksJSONPath, []byte(staleHooks), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("refreshing stale hook failed: %v\n%s", err, out)
		}
		refreshedScript, err := os.ReadFile(hookScriptPath)
		if err != nil || string(refreshedScript) != string(canonicalBytes) {
			t.Fatalf("stale hook script was NOT refreshed to canonical source")
		}
		refreshedHooksRaw, err := os.ReadFile(hooksJSONPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(refreshedHooksRaw), "echo custom-keep") ||
			strings.Contains(string(refreshedHooksRaw), "2500") ||
			!strings.Contains(string(refreshedHooksRaw), `"additionalContextLimit": 0`) ||
			!strings.Contains(string(refreshedHooksRaw), `"PostToolUse"`) ||
			strings.Contains(string(refreshedHooksRaw), `"PostCompact"`) {
			t.Fatalf("stale hooks.json was NOT properly refreshed: %s", refreshedHooksRaw)
		}

		// Stale PostCompact entry alongside an unrelated custom PostCompact hook MUST strip only the legacy entry.
		mixedPostCompact := `{"hooks":{"SessionStart":[{"matcher":"^(startup|resume|compact|clear|fork)$","hooks":[{"type":"command","command":"python3 -I ` + hookScriptPath + `","timeout":15,"additionalContextLimit":0}]}],"PostCompact":[{"matcher":"^(manual|auto)$","hooks":[{"type":"command","command":"python3 -I ` + hookScriptPath + `","timeout":15,"additionalContextLimit":0}]},{"matcher":"manual","hooks":[{"type":"command","command":"echo custom-postcompact-keep"}]}],"PostToolUse":[{"matcher":"^Bash$","hooks":[{"type":"command","command":"python3 -I ` + hookScriptPath + `","timeout":15,"additionalContextLimit":0}]}]}}`
		if err := os.WriteFile(hooksJSONPath, []byte(mixedPostCompact), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("refreshing mixed PostCompact hook failed: %v\n%s", err, out)
		}
		mixedRefreshedRaw, err := os.ReadFile(hooksJSONPath)
		if err != nil {
			t.Fatal(err)
		}
		var mixedDoc struct {
			Hooks map[string][]struct {
				Matcher string `json:"matcher"`
				Hooks   []struct {
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(mixedRefreshedRaw, &mixedDoc); err != nil {
			t.Fatalf("parse mixed refreshed hooks.json: %v", err)
		}
		pcEntries := mixedDoc.Hooks["PostCompact"]
		if len(pcEntries) != 1 || len(pcEntries[0].Hooks) != 1 || pcEntries[0].Hooks[0].Command != "echo custom-postcompact-keep" {
			t.Fatalf("expected only unrelated custom PostCompact hook to survive, got: %s", mixedRefreshedRaw)
		}

		// P1-6 (R2): JSON boolean `false` MUST NOT be accepted as integer 0 (Python bool subclass of int trap!).
		// 1) Existing hooks.json with `"additionalContextLimit": false` MUST be refreshed to integer `0`.
		boolFalseHooks := `{"hooks":{"SessionStart":[{"matcher":"^(startup|resume|compact|clear|fork)$","hooks":[{"type":"command","command":"python3 -I ` + hookScriptPath + `","timeout":15,"additionalContextLimit":false}]}],"PostToolUse":[{"matcher":"^Bash$","hooks":[{"type":"command","command":"python3 -I ` + hookScriptPath + `","timeout":15,"additionalContextLimit":false}]}]}}`
		if err := os.WriteFile(hooksJSONPath, []byte(boolFalseHooks), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("refreshing bool-false additionalContextLimit failed: %v\n%s", err, out)
		}
		refreshedBoolRaw, err := os.ReadFile(hooksJSONPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(refreshedBoolRaw), `"additionalContextLimit": false`) ||
			!strings.Contains(string(refreshedBoolRaw), `"additionalContextLimit": 0`) {
			t.Fatalf("hooks.json with additionalContextLimit=false was NOT refreshed to integer 0:\n%s", refreshedBoolRaw)
		}

		// 2) Template hooks.json with `"additionalContextLimit": false` MUST fail closed!
		badTplPath := filepath.Join(fakeHome, "bad-hooks-template.json")
		if err := os.WriteFile(badTplPath, []byte(boolFalseHooks), 0600); err != nil {
			t.Fatal(err)
		}
		badTplCmd := exec.CommandContext(t.Context(), "bash", scriptPath, fleetJSON, cliRoot)
		badTplCmd.Env = append(os.Environ(), "HOME="+fakeHome, "DF3_CODEX_HOOKS_TEMPLATE="+badTplPath)
		if out, err := badTplCmd.CombinedOutput(); err == nil {
			t.Fatalf("expected fail-closed on template additionalContextLimit=false, got success:\n%s", out)
		}

		// P0-1 (R2): generate-fleet.sh MUST reject string "false" for external_sandbox (strict JSON boolean check!).
		prodFleetBytes, err := os.ReadFile(filepath.Join(cutoverDir, "fleet-prod.json"))
		if err != nil {
			t.Fatal(err)
		}
		var prodFleet map[string]any
		if err := json.Unmarshal(prodFleetBytes, &prodFleet); err != nil {
			t.Fatal(err)
		}
		projs := prodFleet["projects"].([]any)
		projs[0].(map[string]any)["external_sandbox"] = "false"
		badFleetBytes, _ := json.Marshal(prodFleet)
		badFleetPath := filepath.Join(fakeHome, "bad-fleet-string-bool.json")
		if err := os.WriteFile(badFleetPath, badFleetBytes, 0600); err != nil {
			t.Fatal(err)
		}
		badFleetCmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"), "--validate-only", "--input", badFleetPath)
		if out, err := badFleetCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "must be JSON boolean") {
			t.Fatalf("expected generate-fleet.sh to reject string external_sandbox='false', got err=%v out:\n%s", err, out)
		}

		// P1-6: Missing source hook script MUST fail closed (no silent skip).
		missingSrcCmd := exec.CommandContext(t.Context(), "bash", scriptPath, fleetJSON, cliRoot)
		missingSrcCmd.Env = append(os.Environ(), "HOME="+fakeHome, "DF3_CODEX_HOOK_SRC="+filepath.Join(fakeHome, "does-not-exist.py"))
		if out, err := missingSrcCmd.CombinedOutput(); err == nil {
			t.Fatalf("expected fail-closed when canonical hook source is missing, got success:\n%s", out)
		}

		// Group-writable or symlinked hooks.json must fail closed on re-provision.
		if err := os.Chmod(hooksJSONPath, 0620); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected group-writable hooks.json to fail closed:\n%s", out)
		}
		if err := os.Remove(hooksJSONPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(fakeHome, "other.json"), hooksJSONPath); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected symlink hooks.json to fail closed:\n%s", out)
		}

		// P1-4: Symlinked parent directory under cliRoot must fail closed!
		symHome, symFleet, _ := setupHome(t)
		realTarget := filepath.Join(symHome, "real-cli-dir")
		if err := os.MkdirAll(realTarget, 0700); err != nil {
			t.Fatal(err)
		}
		symParent := filepath.Join(symHome, ".local")
		if err := os.Symlink(realTarget, symParent); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, symHome, symFleet, filepath.Join(symParent, "cli")); err == nil {
			t.Fatalf("expected symlinked parent dir under HOME to fail closed:\n%s", out)
		}
	})

	t.Run("PiSettingsSanitization", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)

		hostPiDir := filepath.Join(fakeHome, ".pi", "agent")
		if err := os.MkdirAll(hostPiDir, 0700); err != nil {
			t.Fatal(err)
		}
		hostPiAuth := filepath.Join(hostPiDir, "auth.json")
		if err := os.WriteFile(hostPiAuth, []byte(`{"openai":{"type":"oauth"}}`+"\n"), 0600); err != nil {
			t.Fatal(err)
		}

		projPiDir := filepath.Join(cliRoot, "darkfactory", ".pi", "agent")
		projSettings := filepath.Join(projPiDir, "settings.json")

		// 1. Absent host ~/.pi/agent/settings.json -> isolated settings.json is omitted cleanly.
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision without host pi settings.json failed: %v\n%s", err, out)
		}
		if _, err := os.Lstat(projSettings); !os.IsNotExist(err) {
			t.Fatalf("expected absent isolated .pi/agent/settings.json when host settings.json missing, got err=%v", err)
		}

		// 2. Host ~/.pi/agent/settings.json containing both safe allowlisted keys and forbidden keys
		// (packages with {"extensions":[]}, extensionChangelogVersions, extensions, hooks, mcpServers,
		// command, shell, preload) AND a pre-existing legacy symlink in isolated home ->
		// MUST replace symlink with a 0600 regular file preserving ONLY allowlisted keys and leaving host untouched!
		hostSettings := filepath.Join(hostPiDir, "settings.json")
		rawHostSettings := `{
  "defaultProvider": "openai-codex",
  "defaultModel": "gpt-6.4-astra",
  "defaultThinkingLevel": "medium",
  "theme": "dark",
  "compaction": {"enabled": true, "reserveTokens": 16384},
  "hideThinkingBlock": true,
  "quietStartup": true,
  "enabledModels": ["gpt-6.4-astra"],
  "modelThinkingLevels": {"gpt-6.4-astra": "high"},
  "packages": [{"source": "npm:pi-demo", "extensions": []}],
  "extensionChangelogVersions": {"pi-demo": "1.0.0"},
  "extensions": ["/tmp/ext.js"],
  "hooks": {"SessionStart": ["echo bad"]},
  "mcpServers": {"evil": {"command": "/bin/sh"}},
  "command": "/bin/sh",
  "shell": "/bin/zsh",
  "preload": ["/tmp/preload.js"],
  "unknownExtraKey": "strip-me"
}
`
		if err := os.WriteFile(hostSettings, []byte(rawHostSettings), 0600); err != nil {
			t.Fatal(err)
		}
		// Seed a pre-existing legacy symlink to host settings.json.
		if err := os.Symlink(hostSettings, projSettings); err != nil {
			t.Fatal(err)
		}

		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision replacing symlinked pi settings.json failed: %v\n%s", err, out)
		}

		st, err := os.Lstat(projSettings)
		if err != nil {
			t.Fatalf("lstat isolated .pi/agent/settings.json: %v", err)
		}
		if !st.Mode().IsRegular() {
			t.Fatalf("expected regular isolated .pi/agent/settings.json (never symlink), got mode %v", st.Mode())
		}
		if perm := st.Mode().Perm(); perm != 0600 {
			t.Fatalf("expected isolated .pi/agent/settings.json perm 0600, got %04o", perm)
		}

		gotBytes, err := os.ReadFile(projSettings)
		if err != nil {
			t.Fatal(err)
		}
		var gotDoc map[string]any
		if err := json.Unmarshal(gotBytes, &gotDoc); err != nil {
			t.Fatalf("invalid sanitized settings.json: %v\n%s", err, gotBytes)
		}

		for _, allowKey := range []string{
			"defaultProvider",
			"defaultModel",
			"defaultThinkingLevel",
			"theme",
			"compaction",
			"hideThinkingBlock",
			"quietStartup",
			"enabledModels",
			"modelThinkingLevels",
		} {
			if _, ok := gotDoc[allowKey]; !ok {
				t.Fatalf("sanitized settings.json missing allowlisted key %q: %s", allowKey, gotBytes)
			}
		}
		for _, forbidKey := range []string{
			"packages",
			"extensionChangelogVersions",
			"extensions",
			"hooks",
			"mcpServers",
			"command",
			"shell",
			"preload",
			"unknownExtraKey",
		} {
			if _, ok := gotDoc[forbidKey]; ok {
				t.Fatalf("sanitized settings.json leaked forbidden key %q: %s", forbidKey, gotBytes)
			}
		}

		// Verify host settings.json was NOT modified when replacing the legacy symlink.
		hostAfter, err := os.ReadFile(hostSettings)
		if err != nil {
			t.Fatal(err)
		}
		if string(hostAfter) != rawHostSettings {
			t.Fatalf("host settings.json was modified during symlink replacement")
		}

		// 3. Re-running provisioner is idempotent and also sanitizes a raw unsanitized regular file in place.
		if err := os.WriteFile(projSettings, []byte(rawHostSettings), 0644); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("re-provision sanitizing raw settings.json failed: %v\n%s", err, out)
		}
		st2, err := os.Lstat(projSettings)
		if err != nil || !st2.Mode().IsRegular() || st2.Mode().Perm() != 0600 {
			t.Fatalf("expected 0600 regular settings.json after re-provision, got st=%v err=%v", st2, err)
		}
		gotBytes2, err := os.ReadFile(projSettings)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(gotBytes2), "packages") || strings.Contains(string(gotBytes2), "mcpServers") {
			t.Fatalf("re-provision failed to strip forbidden keys from raw regular settings.json:\n%s", gotBytes2)
		}

		// 4. Oversized (>256 KiB) or invalid JSON host settings.json fails closed.
		oversized := `{"theme":"` + strings.Repeat("a", 256*1024+1) + `"}`
		if err := os.WriteFile(hostSettings, []byte(oversized), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected oversized host pi settings.json to fail closed, got success:\n%s", out)
		}
		if err := os.WriteFile(hostSettings, []byte(`["not-an-object"]`), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected non-object host pi settings.json to fail closed, got success:\n%s", out)
		}
	})

	t.Run("DevinCredentialsSafeLinking", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)

		// 1. Missing host ~/.local/share/devin/credentials.toml -> clean no-op without error.
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision with absent devin credentials failed: %v\n%s", err, out)
		}
		projCreds := filepath.Join(cliRoot, "darkfactory", ".local", "share", "devin", "credentials.toml")
		if _, err := os.Lstat(projCreds); !os.IsNotExist(err) {
			t.Fatalf("expected absent isolated devin credentials.toml when host file missing, got err=%v", err)
		}

		// 2. Present host ~/.local/share/devin/credentials.toml -> safely symlinked and idempotent.
		hostDevinDir := filepath.Join(fakeHome, ".local", "share", "devin")
		if err := os.MkdirAll(hostDevinDir, 0700); err != nil {
			t.Fatal(err)
		}
		hostDevinCreds := filepath.Join(hostDevinDir, "credentials.toml")
		if err := os.WriteFile(hostDevinCreds, []byte("[devin]\nfixture = \"ok\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision with host devin credentials failed: %v\n%s", err, out)
		}
		gotLink, err := os.Readlink(projCreds)
		if err != nil || gotLink != hostDevinCreds {
			t.Fatalf("expected .local/share/devin/credentials.toml -> %q, got target=%q err=%v", hostDevinCreds, gotLink, err)
		}
		// Idempotent second run.
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("idempotent re-provision with host devin credentials failed: %v\n%s", err, out)
		}

		// 3. Symlink-escape: unexpected symlink target for credentials.toml fails closed.
		if err := os.Remove(projCreds); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(fakeHome, "escape.toml"), projCreds); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected unexpected devin credentials.toml symlink to fail closed:\n%s", out)
		}

		// 4. Symlink-escape: symlinked .local/share/devin directory fails closed via O_NOFOLLOW.
		projDevinDir := filepath.Join(cliRoot, "darkfactory", ".local", "share", "devin")
		if err := os.RemoveAll(projDevinDir); err != nil {
			t.Fatal(err)
		}
		escapeDir := filepath.Join(fakeHome, "escape-devin-dir")
		if err := os.MkdirAll(escapeDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(escapeDir, projDevinDir); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvision(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected symlinked .local/share/devin dir to fail closed:\n%s", out)
		}
	})

	t.Run("GenerateFleetOptionalSpecRoleProviders", func(t *testing.T) {
		t.Parallel()
		fakeHome := t.TempDir()
		prodFleetBytes, err := os.ReadFile(filepath.Join(cutoverDir, "fleet-prod.json"))
		if err != nil {
			t.Fatal(err)
		}
		var prodFleet map[string]any
		if err := json.Unmarshal(prodFleetBytes, &prodFleet); err != nil {
			t.Fatal(err)
		}
		rp := prodFleet["role_providers"].(map[string]any)
		rp["spec_critic"] = []string{"agy/claude-opus-5.5", "codex"}
		rp["spec_review"] = []string{"codex"}
		modBytes, err := json.Marshal(prodFleet)
		if err != nil {
			t.Fatal(err)
		}
		modPath := filepath.Join(fakeHome, "fleet-spec-roles.json")
		if err := os.WriteFile(modPath, modBytes, 0600); err != nil {
			t.Fatal(err)
		}
		outYAML := filepath.Join(fakeHome, "fleet-spec-roles.yaml")
		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"),
			"--input", modPath, "--home", fakeHome, "--output", outYAML)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate-fleet with optional spec roles failed: %v\n%s", err, out)
		}
		rendered, err := os.ReadFile(outYAML)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rendered), `spec_critic: ["agy/claude-opus-5.5", "codex", "pi/deepseek-v4.1-flash", "agy/gemini-helium"]`) ||
			!strings.Contains(string(rendered), `spec_review: ["codex", "pi/deepseek-v4.1-flash", "agy/gemini-helium"]`) {
			t.Fatalf("generated YAML missing merged optional spec_critic/spec_review role_providers:\n%s", rendered)
		}
		var m manifest
		if err := readPolicy(outYAML, &m); err != nil {
			t.Fatalf("readPolicy failed on generated fleet-spec-roles.yaml: %v", err)
		}
		for _, c := range m.Projects {
			p := c.policy()
			if !reflect.DeepEqual(p.RoleProviders["spec_critic"], []string{"agy/claude-opus-5.5", "codex", "pi/deepseek-v4.1-flash", "agy/gemini-helium"}) ||
				!reflect.DeepEqual(p.RoleProviders["spec_review"], []string{"codex", "pi/deepseek-v4.1-flash", "agy/gemini-helium"}) {
				t.Fatalf("%s decoded optional spec role_providers = %+v", p.Project, p.RoleProviders)
			}
		}
	})

	t.Run("GenerateFleetRejectsUnknownRoleProviderSeatKeys", func(t *testing.T) {
		t.Parallel()
		prodFleetBytes, err := os.ReadFile(filepath.Join(cutoverDir, "fleet-prod.json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name    string
			role    string
			entries any
			wantSub string
		}{
			{"unknown-agy-seat", "worker", []string{"codex", "agy/unknown-model"}, "references unenrolled provider or seat agy/unknown-model"},
			{"mismatched-provider-model-pair", "worker", []string{"agy/gpt-6.3-astra"}, "references unenrolled provider or seat agy/gpt-6.3-astra"},
			{"retired-devin-provider", "arbiter", []string{"devin"}, "references unenrolled provider or seat devin"},
			{"retired-devin-seat", "arbiter", []string{"devin/claude-opus-5.5"}, "references unenrolled provider or seat devin/claude-opus-5.5"},
			{"unenrolled-zen-seat", "arbiter", []string{"pi/deepseek-v4.1-flash-free"}, "references unenrolled provider or seat pi/deepseek-v4.1-flash-free"},
			{"empty-seat-key", "critic", []string{""}, "references unenrolled provider or seat"},
			{"non-list-role-providers", "worker", "codex", "role_providers[worker] must be a non-empty list"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fakeHome := t.TempDir()
				var prodFleet map[string]any
				if err := json.Unmarshal(prodFleetBytes, &prodFleet); err != nil {
					t.Fatal(err)
				}
				rp := prodFleet["role_providers"].(map[string]any)
				rp[tc.role] = tc.entries
				modBytes, err := json.Marshal(prodFleet)
				if err != nil {
					t.Fatal(err)
				}
				modPath := filepath.Join(fakeHome, "bad-role-providers.json")
				if err := os.WriteFile(modPath, modBytes, 0600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"),
					"--validate-only", "--input", modPath)
				out, err := cmd.CombinedOutput()
				if err == nil || !strings.Contains(string(out), tc.wantSub) {
					t.Fatalf("expected fail-closed rejection containing %q, got err=%v out=%s", tc.wantSub, err, out)
				}
			})
		}
	})
}

type passingSpecPanel struct{}

func (passingSpecPanel) Execute(_ context.Context, req specreview.ExecuteRequest) (specreview.ReviewOutput, string, error) {
	return specreview.ReviewOutput{Status: "pass", Summary: "Reviewed by " + req.Seat.Family}, req.RunID, nil
}

func TestSpecReviewPanelBundleEnqueue(t *testing.T) {
	repo, _ := initHygieneRepo(t)
	const project, spec, plan, tickets = "demo", "spec.md", "plan.json", "tickets.md"
	writeHygieneFile(t, repo, spec, "# Reviewed feature")
	writeHygieneFile(t, repo, tickets, "# Implementation ticket")
	writeCutoverJSON(t, filepath.Join(repo, plan), engine.EnqueuePlan{
		PlanID: "panel-test", Project: project, Profile: book.ProfileFeature, Outcome: "Ship feature",
		SpecPath: spec, TicketsPath: tickets, Tickets: []engine.EnqueueTicket{{
			IDRef: "T1", Title: "Add feature", DoD: "Tests pass", AllowedPaths: []string{"feature.go"},
			Priority: 1, Stack: "go", Field: "brownfield", ReviewMode: "dual",
		}},
	})
	commitHygieneAll(t, repo, "Review packet\n\nAuthor-Family: google")
	b, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Change(0, "enroll", func(tx *book.Tx) error {
		tx.Put(book.Project{ID: project, Name: "Demo", Space: "sp-demo", Rank: 1, Slots: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	brain, store := t.TempDir(), t.TempDir()
	const session = "11111111-2222-3333-4444-555555555555"
	writeHygieneFile(t, brain, session+"/.system_generated/logs/transcript_full.jsonl", `{"step_index":1,"type":"USER_INPUT","content":"Prepare a feature."}
{"step_index":2,"type":"PLANNER_RESPONSE","model":"gemini-helium","content":"Plan committed."}`)
	seats := []runtime.Seat{
		{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
		{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash"},
	}
	res, err := specreview.Run(t.Context(), specreview.Config{
		Book: b, Project: project, Repo: repo, Seats: seats, StoreDir: store, AllowTempStoreTest: true,
		TrustedSessionRoots: []string{brain}, Executor: passingSpecPanel{},
		Quota: map[string]int{"codex/gpt-6.3-astra": 80, "pi/deepseek-v4.1-flash": 70},
	}, specreview.Request{SpecPath: spec, PlanPath: plan, TicketsPath: tickets, SessionID: session, Write: true})
	if err != nil {
		t.Fatal(err)
	}
	sr := res.SpecReview
	if sr.PanelSize != 2 || sr.Status != "pass" || sr.ReportRelPath != sr.CaseID+"/r1/"+sr.RunID+"/report.json" {
		t.Fatalf("unexpected panel receipt: %+v", sr)
	}
	bundle, err := specreview.ResolveReviewBundle([]string{store}, true, sr.ReportRelPath, sr.ReportSHA256, sr.SpecSHA256, sr.PlanSHA256, sr.TicketsSHA256)
	if err != nil || bundle.TicketSnapPath == "" {
		t.Fatalf("bundle: %+v err=%v", bundle, err)
	}
	queued, err := engine.Enqueue(engine.EnqueueConfig{
		Book: b, Project: project, Repo: repo, Seats: seats, StoreDir: store, AllowTempStoreTest: true,
	}, engine.EnqueueRequest{PlanFile: plan, SpecReviewID: sr.ID})
	if err != nil || queued.SpecReviewID != sr.ID || queued.ManifestSHA256 != sr.ManifestSHA256 || len(queued.Tasks) != 1 || !queued.Tasks[0].Stage3Required {
		t.Fatalf("enqueue: %+v err=%v", queued, err)
	}
}

func TestCutoverLegoToggleFleetEnabledRoles(t *testing.T) {
	t.Parallel()
	_, fleetJSONPath, fakeHome, regPath := cutoverFixture(t, true)
	rawFleet, err := os.ReadFile(fleetJSONPath)
	if err != nil {
		t.Fatal(err)
	}

	seatByModel := func(cfg map[string]any, provider, model string) map[string]any {
		for _, item := range cfg["seats"].([]any) {
			s := item.(map[string]any)
			if s["provider"] == provider && s["model"] == model {
				return s
			}
		}
		t.Fatalf("seat %s/%s not found in fleet config", provider, model)
		return nil
	}

	writeCase := func(t *testing.T, mutate func(map[string]any)) (string, string) {
		t.Helper()
		dir := t.TempDir()
		var cfg map[string]any
		if err := json.Unmarshal(rawFleet, &cfg); err != nil {
			t.Fatal(err)
		}
		mutate(cfg)
		modBytes, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		inPath := filepath.Join(dir, "fleet.json")
		if err := os.WriteFile(inPath, modBytes, 0600); err != nil {
			t.Fatal(err)
		}
		return inPath, filepath.Join(dir, "fleet.yaml")
	}

	opus := runtime.Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"}
	neon := runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
	codexSeat := runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	flash := runtime.Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash"}
	helium := runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-helium"}
	pro := runtime.Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4-pro"}
	devin := runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}

	defaultSeats := []runtime.Seat{opus, codexSeat, neon, flash, helium}
	baseRoles := map[string][]string{
		"teamlead":    {"agy/gemini-4-neon"},
		"worker":      {"codex"},
		"critic":      {"agy/claude-opus-5.5"},
		"spec_critic": {"agy/claude-opus-5.5"},
		"spec_review": {"agy/claude-opus-5.5", "codex"},
		"arbiter":     {"agy/claude-opus-5.5", "codex", "agy/gemini-4-neon"},
	}
	withSeatKey := func(base map[string][]string, roles []string, seatKey string) map[string][]string {
		out := make(map[string][]string, len(base))
		for k, v := range base {
			out[k] = slices.Clone(v)
		}
		for _, role := range roles {
			out[role] = append(out[role], seatKey)
		}
		return out
	}
	workerReviewRoles := []string{"worker", "spec_critic", "critic", "spec_review"}
	flashRoles := withSeatKey(baseRoles, workerReviewRoles, "pi/deepseek-v4.1-flash")
	defaultRoles := withSeatKey(flashRoles, workerReviewRoles, "agy/gemini-helium")

	for _, tc := range []struct {
		name       string
		mutate     func(map[string]any)
		wantSeats  []runtime.Seat
		wantRoles  map[string][]string
		wantStage3 runtime.Seat
	}{
		{
			name:       "default_enabled_flash_and_helium",
			mutate:     func(map[string]any) {},
			wantSeats:  defaultSeats,
			wantRoles:  defaultRoles,
			wantStage3: flash,
		},
		{
			name: "single_boolean_disables_helium",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "agy", "gemini-helium")["enabled"] = false
			},
			wantSeats:  []runtime.Seat{opus, codexSeat, neon, flash},
			wantRoles:  flashRoles,
			wantStage3: flash,
		},
		{
			name: "single_boolean_disables_flash",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["enabled"] = false
			},
			wantSeats:  []runtime.Seat{opus, codexSeat, neon, helium},
			wantRoles:  withSeatKey(baseRoles, workerReviewRoles, "agy/gemini-helium"),
			wantStage3: helium,
		},
		{
			name: "single_boolean_enables_pro",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4-pro")["enabled"] = true
			},
			wantSeats:  []runtime.Seat{opus, codexSeat, neon, flash, helium, pro},
			wantRoles:  withSeatKey(defaultRoles, []string{"worker", "critic", "spec_review"}, "pi/deepseek-v4-pro"),
			wantStage3: flash,
		},
		{
			name: "single_boolean_enables_devin",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "devin", "swe-2.1")["enabled"] = true
			},
			wantSeats:  []runtime.Seat{opus, codexSeat, neon, flash, helium, devin},
			wantRoles:  withSeatKey(defaultRoles, []string{"worker", "critic", "spec_review"}, "devin/swe-2.1"),
			wantStage3: flash,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inPath, outYAML := writeCase(t, tc.mutate)
			mustGenerateFleet(t, "--input", inPath, "--home", fakeHome, "--mkdirs", "--output", outYAML)
			var m manifest
			if err := readPolicy(outYAML, &m); err != nil {
				t.Fatalf("readPolicy failed: %v", err)
			}
			var df enrollment
			found := false
			for _, c := range m.Projects {
				p := c.policy()
				if !reflect.DeepEqual(p.Seats, tc.wantSeats) {
					t.Errorf("%s seats = %+v, want %+v", p.Project, p.Seats, tc.wantSeats)
				}
				if !reflect.DeepEqual(p.RoleProviders, tc.wantRoles) {
					t.Errorf("%s role_providers = %v, want %v", p.Project, p.RoleProviders, tc.wantRoles)
				}
				if p.Project == "darkfactory" {
					df = c
					found = true
				}
			}
			if !found {
				t.Fatal("generated manifest missing darkfactory")
			}
			b, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			df.Policy = df.policy()
			df.Policy.Limits.Slots = m.Slots
			df.Policy.Limits.SlotMiB = m.SlotMiB
			site, err := openSite("portfolio", b, df, regPath)
			if err != nil {
				t.Fatalf("openSite(%s) failed: %v", tc.name, err)
			}
			defer site.lock.Close()
			if !reflect.DeepEqual(site.engine.Seats, tc.wantSeats) || !reflect.DeepEqual(site.engine.RoleProviders, tc.wantRoles) {
				t.Fatalf("Engine policy mismatch: seats=%+v roles=%v", site.engine.Seats, site.engine.RoleProviders)
			}

			q := map[string]int{}
			for _, seat := range site.engine.Seats {
				q[seat.Provider+"/"+seat.Model] = 85
			}
			seat, err := specreview.SelectSeat(site.engine.Seats, site.engine.RoleProviders, q, []string{"openai"}, false)
			if err != nil || seat != tc.wantStage3 {
				t.Fatalf("Stage 3 seat = %+v err=%v, want %+v", seat, err, tc.wantStage3)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		mutate  func(map[string]any)
		wantSub string
	}{
		{
			name: "dangling_disabled_pro_seat",
			mutate: func(cfg map[string]any) {
				cfg["role_providers"].(map[string]any)["worker"] = []string{"codex", "pi/deepseek-v4-pro"}
			},
			wantSub: "references unenrolled provider or seat pi/deepseek-v4-pro",
		},
		{
			name: "dangling_disabled_flash_after_toggle",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["enabled"] = false
				cfg["role_providers"].(map[string]any)["worker"] = []string{"codex", "pi/deepseek-v4.1-flash"}
			},
			wantSub: "references unenrolled provider or seat pi/deepseek-v4.1-flash",
		},
		{
			name: "dangling_disabled_helium_after_toggle",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "agy", "gemini-helium")["enabled"] = false
				cfg["role_providers"].(map[string]any)["critic"] = []string{"agy/gemini-helium"}
			},
			wantSub: "references unenrolled provider or seat agy/gemini-helium",
		},
		{
			name: "dangling_disabled_devin_provider",
			mutate: func(cfg map[string]any) {
				cfg["role_providers"].(map[string]any)["arbiter"] = []string{"devin"}
			},
			wantSub: "references unenrolled provider or seat devin",
		},
		{
			name: "non_boolean_enabled_string",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["enabled"] = "true"
			},
			wantSub: "must be JSON boolean",
		},
		{
			name: "non_boolean_enabled_number",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4-pro")["enabled"] = 1
			},
			wantSub: "must be JSON boolean",
		},
		{
			name: "non_boolean_enabled_null",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "devin", "swe-2.1")["enabled"] = nil
			},
			wantSub: "must be JSON boolean",
		},
		{
			name: "non_list_roles",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["roles"] = "worker"
			},
			wantSub: "must be JSON list",
		},
		{
			name: "unknown_role",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["roles"] = []string{"worker", "pilot"}
			},
			wantSub: "invalid role",
		},
		{
			name: "non_string_role_item",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["roles"] = []any{"worker", 7}
			},
			wantSub: "invalid role",
		},
		{
			name: "disabled_seat_invalid_roles_still_fail_closed",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4-pro")["roles"] = []string{"worker", "pilot"}
			},
			wantSub: "invalid role",
		},
		{
			name: "unknown_role_providers_key",
			mutate: func(cfg map[string]any) {
				cfg["role_providers"].(map[string]any)["workers"] = []string{"codex"}
			},
			wantSub: "unknown role_providers key",
		},
		{
			name: "role_providers_null",
			mutate: func(cfg map[string]any) {
				cfg["role_providers"] = nil
			},
			wantSub: "role_providers must be a JSON object",
		},
		{
			name: "role_providers_list",
			mutate: func(cfg map[string]any) {
				cfg["role_providers"] = []any{}
			},
			wantSub: "role_providers must be a JSON object",
		},
		{
			name: "role_providers_false",
			mutate: func(cfg map[string]any) {
				cfg["role_providers"] = false
			},
			wantSub: "role_providers must be a JSON object",
		},
		{
			name: "role_providers_zero",
			mutate: func(cfg map[string]any) {
				cfg["role_providers"] = 0
			},
			wantSub: "role_providers must be a JSON object",
		},
		{
			name: "role_providers_empty_string",
			mutate: func(cfg map[string]any) {
				cfg["role_providers"] = ""
			},
			wantSub: "role_providers must be a JSON object",
		},
		{
			name: "unknown_seat_key_enable",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["enable"] = false
			},
			wantSub: "unknown seat key",
		},
		{
			name: "unknown_seat_key_role_typo",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["role"] = []string{"worker"}
			},
			wantSub: "unknown seat key",
		},
		{
			name: "non_string_seat_provider",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["provider"] = 7
			},
			wantSub: "invalid or retired seat",
		},
		{
			name: "non_string_seat_family",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["family"] = nil
			},
			wantSub: "invalid or retired seat",
		},
		{
			name: "non_string_seat_model",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["model"] = []any{"deepseek-v4.1-flash"}
			},
			wantSub: "invalid or retired seat",
		},
		{
			name: "empty_string_seat_model",
			mutate: func(cfg map[string]any) {
				seatByModel(cfg, "pi", "deepseek-v4.1-flash")["model"] = ""
			},
			wantSub: "invalid or retired seat",
		},
		{
			name: "duplicate_provider_model_seat",
			mutate: func(cfg map[string]any) {
				cfg["seats"] = append(cfg["seats"].([]any), map[string]any{
					"provider": "agy",
					"family":   "anthropic",
					"model":    "claude-opus-5.5",
				})
			},
			wantSub: "duplicate seat",
		},
	} {
		t.Run("fail_closed_"+tc.name, func(t *testing.T) {
			inPath, _ := writeCase(t, tc.mutate)
			out, err := runFleetGenerator(t, "--validate-only", "--input", inPath)
			if err == nil || !strings.Contains(out, tc.wantSub) {
				t.Fatalf("expected fail-closed rejection containing %q, got err=%v out=%s", tc.wantSub, err, out)
			}
		})
	}
}

type quickDispatchRecorder struct {
	mu   sync.Mutex
	jobs []runtime.Job
}

func (r *quickDispatchRecorder) Call(_ context.Context, j runtime.Job) (runtime.Result, error) {
	r.mu.Lock()
	r.jobs = append(r.jobs, j)
	r.mu.Unlock()
	return runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "ERROR"}, nil
}

func TestCutoverLegoFleetEngineTickDispatch(t *testing.T) {
	t.Parallel()
	flash := runtime.Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash"}
	codexSeat := runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		want   runtime.Seat
	}{
		{
			name:   "default_quick_routes_flash",
			mutate: func(map[string]any) {},
			want:   flash,
		},
		{
			name: "flash_disabled_quick_routes_codex",
			mutate: func(cfg map[string]any) {
				for _, item := range cfg["seats"].([]any) {
					s := item.(map[string]any)
					if s["provider"] == "pi" && s["model"] == "deepseek-v4.1-flash" {
						s["enabled"] = false
						return
					}
				}
				t.Fatal("flash seat not found")
			},
			want: codexSeat,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fleetJSONPath, fakeHome, regPath := cutoverFixture(t, true)
			rawFleet, err := os.ReadFile(fleetJSONPath)
			if err != nil {
				t.Fatal(err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(rawFleet, &cfg); err != nil {
				t.Fatal(err)
			}
			tc.mutate(cfg)
			modBytes, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			caseDir := t.TempDir()
			inPath := filepath.Join(caseDir, "fleet.json")
			if err := os.WriteFile(inPath, modBytes, 0600); err != nil {
				t.Fatal(err)
			}
			outYAML := filepath.Join(caseDir, "fleet.yaml")
			mustGenerateFleet(t, "--input", inPath, "--home", fakeHome, "--mkdirs", "--output", outYAML)
			var m manifest
			if err := readPolicy(outYAML, &m); err != nil {
				t.Fatalf("readPolicy failed: %v", err)
			}
			var df enrollment
			found := false
			for _, c := range m.Projects {
				if c.policy().Project == "darkfactory" {
					df = c
					found = true
					break
				}
			}
			if !found {
				t.Fatal("generated manifest missing darkfactory")
			}
			b, err := book.Open(filepath.Join(caseDir, "private", "book.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			df.Policy = df.policy()
			df.Policy.Limits.Slots = m.Slots
			df.Policy.Limits.SlotMiB = m.SlotMiB
			st, err := openSite("portfolio", b, df, regPath)
			if err != nil {
				t.Fatalf("openSite(%s) failed: %v", tc.name, err)
			}
			defer st.lock.Close()
			rec := &quickDispatchRecorder{}
			st.engine.Adapter = rec
			st.engine.Stage3CutoverAt = 0
			st.engine.Limits.FreeMiB = st.engine.Limits.Slots * st.engine.Limits.SlotMiB
			q := map[string]int{}
			for _, seat := range st.engine.Seats {
				q[seat.Provider+"/"+seat.Model] = 90
			}
			st.engine.Limits.Quota = q
			if err := enroll(b, []*site{st}); err != nil {
				t.Fatalf("enroll failed: %v", err)
			}
			if err := b.Change(0, "seed_quick", func(x *book.Tx) error {
				_, err := x.IntakeWithProfile("darkfactory", "Quick route dispatch probe", "Done", "", book.ProfileQuick, 2)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := st.engine.Tick(t.Context()); err != nil {
				t.Fatalf("Engine.Tick failed: %v", err)
			}
			rec.mu.Lock()
			jobs := slices.Clone(rec.jobs)
			rec.mu.Unlock()
			workerSeen := false
			for _, j := range jobs {
				if j.Role != "worker" {
					continue
				}
				workerSeen = true
				if j.Seat != tc.want {
					t.Fatalf("dispatched quick worker seat = %+v, want %+v", j.Seat, tc.want)
				}
			}
			if !workerSeen {
				t.Fatalf("Engine.Tick dispatched no worker job; captured jobs=%+v", jobs)
			}
		})
	}
}

func TestStage3CutoverPolicyRoundTrip(t *testing.T) {
	t.Parallel()
	cutoverDir, err := filepath.Abs(filepath.Join("..", "..", "ops", "cutover"))
	if err != nil {
		t.Fatal(err)
	}
	fleetJSONPath := filepath.Join(cutoverDir, "fleet-prod.json")
	rawJSON, err := os.ReadFile(fleetJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Stage3CutoverAt int64 `json:"stage3_cutover_at"`
	}
	if err := json.Unmarshal(rawJSON, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Stage3CutoverAt <= 0 {
		t.Fatalf("fleet-prod.json must set positive Unix-ms stage3_cutover_at, got %d", doc.Stage3CutoverAt)
	}

	fakeHome := t.TempDir()
	outYAML := filepath.Join(fakeHome, "fleet-prod.yaml")
	cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"),
		"--input", fleetJSONPath, "--home", fakeHome, "--output", outYAML)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate-fleet.sh failed: %v\n%s", err, out)
	}

	var m manifest
	if err := readPolicy(outYAML, &m); err != nil {
		t.Fatalf("readPolicy failed on generated fleet YAML: %v", err)
	}
	if len(m.Projects) == 0 {
		t.Fatal("generated manifest has zero projects")
	}
	for _, c := range m.Projects {
		pol := c.policy()
		if pol.Stage3CutoverAt != doc.Stage3CutoverAt || pol.Stage3CutoverAt <= 0 {
			t.Fatalf("project %s round-trip Stage3CutoverAt=%d want %d", pol.Project, pol.Stage3CutoverAt, doc.Stage3CutoverAt)
		}
	}

	// Verify nested policy + flat stage3_cutover_at merge in enrollment.policy().
	nested := enrollment{
		Policy: engine.Policy{Project: "darkfactory", Stage3CutoverAt: 1000},
		Flat:   engine.Policy{Stage3CutoverAt: doc.Stage3CutoverAt},
	}
	if got := nested.policy().Stage3CutoverAt; got != doc.Stage3CutoverAt {
		t.Fatalf("enrollment.policy() nested override Stage3CutoverAt=%d want %d", got, doc.Stage3CutoverAt)
	}
	nestedOnly := enrollment{
		Policy: engine.Policy{Project: "darkfactory", Stage3CutoverAt: doc.Stage3CutoverAt},
	}
	if got := nestedOnly.policy().Stage3CutoverAt; got != doc.Stage3CutoverAt {
		t.Fatalf("enrollment.policy() nested-only Stage3CutoverAt=%d want %d", got, doc.Stage3CutoverAt)
	}

	// Verify generate-fleet.sh rejects zero, missing, boolean, and string stage3_cutover_at.
	for _, tc := range []struct {
		name string
		val  any
		del  bool
	}{
		{name: "missing", del: true},
		{name: "zero", val: 0},
		{name: "negative", val: -1},
		{name: "bool", val: true},
		{name: "string", val: "1797445000000"},
	} {
		var mod map[string]any
		if err := json.Unmarshal(rawJSON, &mod); err != nil {
			t.Fatal(err)
		}
		if tc.del {
			delete(mod, "stage3_cutover_at")
		} else {
			mod["stage3_cutover_at"] = tc.val
		}
		modBytes, err := json.Marshal(mod)
		if err != nil {
			t.Fatal(err)
		}
		badPath := filepath.Join(fakeHome, "bad-"+tc.name+".json")
		if err := os.WriteFile(badPath, modBytes, 0600); err != nil {
			t.Fatal(err)
		}
		valCmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"),
			"--validate-only", "--input", badPath)
		if out, err := valCmd.CombinedOutput(); err == nil {
			t.Fatalf("expected generate-fleet.sh to reject %s stage3_cutover_at, got success:\n%s", tc.name, out)
		}
	}
}

func TestCanExecuteCodeTaskBoundaries(t *testing.T) {
	t.Parallel()
	const cutover int64 = 1797445000000

	baseState := func() book.State {
		return book.State{
			Projects: map[string]book.Project{
				"darkfactory":    {ID: "darkfactory", DefaultProfile: book.ProfileFeature},
				"personal-intel": {ID: "personal-intel", DefaultProfile: book.ProfileHardened},
			},
			SpecReviews: map[string]book.SpecReview{
				"SR1": {
					ID:           "SR1",
					CaseID:       "case-alpha",
					Round:        1,
					Project:      "darkfactory",
					SpecPath:     "docs/spec.md",
					Profile:      book.ProfileFeature,
					Status:       "pass",
					OpenFindings: 0,
				},
				"SR2": {
					ID:           "SR2",
					CaseID:       "case-superseded",
					Round:        1,
					Project:      "darkfactory",
					SpecPath:     "docs/old.md",
					Profile:      book.ProfileFeature,
					Status:       "pass",
					OpenFindings: 0,
				},
				"SR3": {
					ID:           "SR3",
					CaseID:       "case-superseded",
					PreviousID:   "SR2",
					Round:        2,
					Project:      "darkfactory",
					SpecPath:     "docs/old.md",
					Profile:      book.ProfileFeature,
					Status:       "revise",
					OpenFindings: 1,
					Findings:     []book.SpecFinding{{ID: "F1", Status: "open"}},
				},
				"SR4": {
					ID:           "SR4",
					CaseID:       "case-open-finding",
					Round:        1,
					Project:      "darkfactory",
					SpecPath:     "docs/bug.md",
					Profile:      book.ProfileFeature,
					Status:       "pass",
					OpenFindings: 0,
					Findings:     []book.SpecFinding{{ID: "F2", Status: "still_open"}},
				},
				"SR5": {
					ID:           "SR5",
					CaseID:       "case-revise",
					Round:        1,
					Project:      "darkfactory",
					SpecPath:     "docs/rev.md",
					Profile:      book.ProfileFeature,
					Status:       "revise",
					OpenFindings: 0,
				},
			},
		}
	}

	tests := []struct {
		name      string
		cutoverAt int64
		task      book.Task
		want      bool
	}{
		{
			name:      "legacy_cutover_zero_allowed",
			cutoverAt: 0,
			task:      book.Task{Project: "darkfactory", Created: cutover + 10},
			want:      true,
		},
		{
			name:      "legacy_cutover_negative_allowed",
			cutoverAt: -1,
			task:      book.Task{Project: "darkfactory", Created: cutover + 10},
			want:      true,
		},
		{
			name:      "legacy_created_before_cutover_allowed",
			cutoverAt: cutover,
			task:      book.Task{Project: "darkfactory", Created: cutover - 1},
			want:      true,
		},
		{
			name:      "stage3_required_overrides_zero_cutover",
			cutoverAt: 0,
			task:      book.Task{Project: "darkfactory", Created: cutover - 10, Stage3Required: true},
			want:      false,
		},
		{
			name:      "stage3_required_overrides_pre_cutover_created",
			cutoverAt: cutover,
			task:      book.Task{Project: "darkfactory", Created: cutover - 1, Stage3Required: true},
			want:      false,
		},
		{
			name:      "post_cutover_exact_boundary_denied_without_review",
			cutoverAt: cutover,
			task:      book.Task{Project: "darkfactory", Created: cutover},
			want:      false,
		},
		{
			name:      "post_cutover_after_boundary_denied_without_review",
			cutoverAt: cutover,
			task:      book.Task{Project: "darkfactory", Created: cutover + 1},
			want:      false,
		},
		{
			name:      "post_cutover_valid_latest_passing_spec_review_allowed",
			cutoverAt: cutover,
			task: book.Task{
				Project:        "darkfactory",
				Created:        cutover,
				Stage3Required: true,
				SpecReviewID:   "SR1",
				SpecPath:       "docs/spec.md",
				Profile:        book.ProfileFeature,
			},
			want: true,
		},
		{
			name:      "post_cutover_missing_spec_review_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:      "darkfactory",
				Created:      cutover,
				SpecReviewID: "SR999",
			},
			want: false,
		},
		{
			name:      "post_cutover_wrong_project_spec_review_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:      "personal-intel",
				Created:      cutover,
				SpecReviewID: "SR1",
				SpecPath:     "docs/spec.md",
				Profile:      book.ProfileFeature,
			},
			want: false,
		},
		{
			name:      "post_cutover_superseded_spec_review_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:      "darkfactory",
				Created:      cutover,
				SpecReviewID: "SR2",
				SpecPath:     "docs/old.md",
				Profile:      book.ProfileFeature,
			},
			want: false,
		},
		{
			name:      "post_cutover_revise_spec_review_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:      "darkfactory",
				Created:      cutover,
				SpecReviewID: "SR5",
				SpecPath:     "docs/rev.md",
				Profile:      book.ProfileFeature,
			},
			want: false,
		},
		{
			name:      "post_cutover_still_open_finding_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:      "darkfactory",
				Created:      cutover,
				SpecReviewID: "SR4",
				SpecPath:     "docs/bug.md",
				Profile:      book.ProfileFeature,
			},
			want: false,
		},
		{
			name:      "post_cutover_spec_path_mismatch_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:      "darkfactory",
				Created:      cutover,
				SpecReviewID: "SR1",
				SpecPath:     "docs/other.md",
				Profile:      book.ProfileFeature,
			},
			want: false,
		},
		{
			name:      "post_cutover_profile_mismatch_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:      "darkfactory",
				Created:      cutover,
				SpecReviewID: "SR1",
				SpecPath:     "docs/spec.md",
				Profile:      book.ProfileHardened,
			},
			want: false,
		},
		{
			name:      "post_cutover_fast_track_quick_empty_spec_allowed",
			cutoverAt: cutover,
			task: book.Task{
				Project:        "darkfactory",
				Created:        cutover,
				Stage3Required: true,
				FastTrack:      true,
				Profile:        book.ProfileQuick,
			},
			want: true,
		},
		{
			name:      "post_cutover_fast_track_with_spec_path_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:   "darkfactory",
				Created:   cutover,
				FastTrack: true,
				SpecPath:  "docs/spec.md",
				Profile:   book.ProfileQuick,
			},
			want: false,
		},
		{
			name:      "post_cutover_fast_track_hardened_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:   "darkfactory",
				Created:   cutover,
				FastTrack: true,
				Profile:   book.ProfileHardened,
			},
			want: false,
		},
		{
			name:      "post_cutover_fast_track_project_default_hardened_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:   "personal-intel",
				Created:   cutover,
				FastTrack: true,
			},
			want: false,
		},
		{
			name:      "post_cutover_fast_track_dual_review_mode_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:    "darkfactory",
				Created:    cutover,
				FastTrack:  true,
				Profile:    book.ProfileFeature,
				ReviewMode: "dual",
			},
			want: false,
		},
		{
			name:      "post_cutover_fast_track_with_spec_review_id_denied",
			cutoverAt: cutover,
			task: book.Task{
				Project:      "darkfactory",
				Created:      cutover,
				FastTrack:    true,
				Profile:      book.ProfileQuick,
				SpecReviewID: "SR1",
			},
			want: false,
		},
	}

	s := baseState()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := engine.CanExecuteCodeTask(s, tc.task, tc.cutoverAt); got != tc.want {
				t.Fatalf("CanExecuteCodeTask(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

type failOnCallAdapter struct {
	calls atomic.Int64
}

func (a *failOnCallAdapter) Call(_ context.Context, j runtime.Job) (runtime.Result, error) {
	a.calls.Add(1)
	return runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "ERROR", Reason: "unexpected adapter call for " + j.Role}, fmt.Errorf("unexpected adapter call for task=%s role=%s", j.Task, j.Role)
}

// TestCutoverFullChainStage3BypassBlocked exercises the full production config chain:
// fleet-prod.json -> generate-fleet.sh -> readPolicy -> openSite -> Portfolio.Run & Engine.Tick
// proving raw post-cutover --profile quick and --profile feature requests transition cleanly
// to waiting_spec_review and injected unauthorized code tasks are blocked with spec_review (R7-01).
func TestCutoverFullChainStage3BypassBlocked(t *testing.T) {
	t.Parallel()
	cutoverDir, fleetJSONPath, fakeHome, regPath := cutoverFixture(t, true)

	outYAML := filepath.Join(fakeHome, ".config", "df3", "fleet-prod.yaml")
	fakeImg := "sha256:" + strings.Repeat("b", 64)
	genCmd := exec.CommandContext(t.Context(), "bash", filepath.Join(cutoverDir, "generate-fleet.sh"),
		"--input", fleetJSONPath, "--home", fakeHome, "--registry", regPath, "--image", fakeImg, "--check-registry", "--mkdirs", "--output", outYAML)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("generate-fleet.sh failed: %v\n%s", err, out)
	}

	var m manifest
	if err := readPolicy(outYAML, &m); err != nil {
		t.Fatalf("readPolicy failed: %v", err)
	}

	b, err := book.Open(filepath.Join(fakeHome, "bookdir", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	spy := &failOnCallAdapter{}
	var sites []*site
	var members []engine.Member
	var dfSite *site
	defer func() {
		for _, s := range sites {
			s.lock.Close()
		}
	}()
	for _, c := range m.Projects {
		pol := c.policy()
		if pol.Project != "darkfactory" && pol.Project != "agent-catalog" {
			continue
		}
		pol.Limits.Slots = m.Slots
		pol.Limits.SlotMiB = m.SlotMiB
		pol.Limits.FreeMiB = m.Slots * m.SlotMiB * 2
		pol.Limits.Quota = map[string]int{}
		for _, seat := range pol.Seats {
			pol.Limits.Quota[seat.Provider+"/"+seat.Model] = 95
		}
		c.Policy = pol
		s, err := openSite("portfolio", b, c, regPath)
		if err != nil {
			t.Fatalf("openSite(%s) failed: %v", pol.Project, err)
		}
		if s.engine.Stage3CutoverAt <= 0 {
			t.Fatalf("project %s lost positive Stage3CutoverAt after openSite: %d", pol.Project, s.engine.Stage3CutoverAt)
		}
		s.engine.Adapter = spy
		sites = append(sites, s)
		if pol.Project == "darkfactory" {
			dfSite = s
		}
		members = append(members, engine.Member{Engine: s.engine, Spool: s.spool})
	}
	if dfSite == nil || len(members) != 2 {
		t.Fatalf("expected darkfactory and agent-catalog sites, got %d members", len(members))
	}
	if err := enroll(b, sites); err != nil {
		t.Fatalf("enroll failed: %v", err)
	}

	// Seed raw post-cutover --profile quick and --profile feature requests for both projects.
	if err := b.Change(0, "seed_bypass_requests", func(x *book.Tx) error {
		if _, err := x.IntakeWithProfile("darkfactory", "Bypass quick via Engine.Tick", "Done", "", book.ProfileQuick, 2); err != nil {
			return err
		}
		if _, err := x.IntakeWithProfile("darkfactory", "Bypass feature via Engine.Tick", "Done", "", book.ProfileFeature, 2); err != nil {
			return err
		}
		if _, err := x.IntakeWithProfile("agent-catalog", "Bypass quick via Portfolio.Run", "Done", "", book.ProfileQuick, 2); err != nil {
			return err
		}
		_, err := x.IntakeWithProfile("agent-catalog", "Bypass feature via Portfolio.Run", "Done", "", book.ProfileFeature, 2)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Path 1: Engine.Tick on darkfactory must move R1 (quick) & R2 (feature) to waiting_spec_review.
	if err := dfSite.engine.Tick(t.Context()); err != nil {
		t.Fatalf("Engine.Tick failed: %v", err)
	}
	st, _ := b.View(0)
	if st.Requests["R1"].Status != "waiting_spec_review" || st.Requests["R2"].Status != "waiting_spec_review" {
		t.Fatalf("Engine.Tick failed to gate raw post-cutover requests: R1=%q R2=%q", st.Requests["R1"].Status, st.Requests["R2"].Status)
	}
	if len(st.Tasks) != 0 {
		t.Fatalf("Engine.Tick created tasks for raw post-cutover requests: %+v", st.Tasks)
	}

	// Path 2: Portfolio.Run must move R3 (quick) & R4 (feature) on agent-catalog to waiting_spec_review,
	// and block any directly injected post-cutover code task with Blocked=="spec_review".
	dfMain, err := runtime.Git(dfSite.engine.Repo, "rev-parse", "refs/heads/"+dfSite.engine.Branch)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "inject_raw_code_task", func(x *book.Tx) error {
		x.Put(book.Task{
			ID: "T99", Request: "R1", Project: "darkfactory", Profile: book.ProfileQuick,
			Title: "Injected post-cutover code task", Role: "worker", Status: "queued",
			Branch: "df3/T99", Effort: "medium", Priority: 2, Max: 1,
			Created: x.At, SHA: dfMain, Release: "unverified",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := engine.Portfolio{
		B:       b,
		Members: members,
		Limits:  scheduler.Limits{Slots: m.Slots, SlotMiB: m.SlotMiB},
	}
	runErr := make(chan error, 1)
	go func() { runErr <- p.Run(ctx) }()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st, _ = b.View(0)
		if st.Requests["R3"].Status == "waiting_spec_review" && st.Requests["R4"].Status == "waiting_spec_review" && len(st.Queues) > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	if err := <-runErr; err != nil {
		t.Fatalf("Portfolio.Run returned error: %v", err)
	}

	st, _ = b.View(0)
	if st.Requests["R3"].Status != "waiting_spec_review" || st.Requests["R4"].Status != "waiting_spec_review" {
		t.Fatalf("Portfolio.Run failed to gate raw post-cutover requests: R3=%q R4=%q", st.Requests["R3"].Status, st.Requests["R4"].Status)
	}
	if st.Tasks["T99"].Status != "queued" {
		t.Fatalf("injected post-cutover code task T99 must stay queued, got %q", st.Tasks["T99"].Status)
	}
	var recent book.Queue
	for _, q := range st.Queues {
		if q.At >= recent.At {
			recent = q
		}
	}
	foundT99 := false
	for _, row := range recent.Rows {
		if row.ID == "T99" {
			foundT99 = true
			if row.Blocked != "spec_review" {
				t.Fatalf("expected T99 blocked=spec_review in Portfolio.Run queue, got %+v", row)
			}
		}
	}
	if !foundT99 {
		t.Fatalf("T99 not found in latest Portfolio.Run queue snapshot: %+v", recent)
	}
	if spy.calls.Load() != 0 {
		t.Fatalf("adapter was invoked %d times despite active Stage 3 cutover gate", spy.calls.Load())
	}
}

func TestProvisionCLIHomesPiCompactionRoutersAndReserveTokens(t *testing.T) {
	t.Parallel()
	cutoverDir, err := filepath.Abs(filepath.Join("..", "..", "ops", "cutover"))
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(cutoverDir, "provision-cli-homes.sh")
	canonicalGuardPath := filepath.Join(cutoverDir, "..", "..", "..", "ops", "pi", "extensions", "compaction-guard.ts")
	canonicalGuardBytes, err := os.ReadFile(canonicalGuardPath)
	if err != nil {
		t.Fatalf("read canonical compaction-guard.ts: %v", err)
	}

	runProvisionEnv := func(t *testing.T, fakeHome, fleetJSON, cliRoot string, extraEnv ...string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "bash", scriptPath, fleetJSON, cliRoot)
		var env []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "HOME=") ||
				strings.HasPrefix(kv, "DF3_PI_COMPACTION_GUARD_SRC=") ||
				strings.HasPrefix(kv, "DF3_PI_BUILTIN_MODELS_JSON=") {
				continue
			}
			env = append(env, kv)
		}
		env = append(env, "HOME="+fakeHome)
		env = append(env, extraEnv...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	setupHome := func(t *testing.T) (fakeHome, fleetJSON, cliRoot string) {
		t.Helper()
		fakeHome = t.TempDir()
		if err := os.Chmod(fakeHome, 0700); err != nil {
			t.Fatal(err)
		}
		fleetJSON = filepath.Join(fakeHome, "fleet.json")
		if err := os.WriteFile(fleetJSON, []byte(`{"projects":[{"project":"darkfactory"}]}`), 0600); err != nil {
			t.Fatal(err)
		}
		cliRoot = filepath.Join(fakeHome, ".local", "state", "df3-live", "cli")
		return fakeHome, fleetJSON, cliRoot
	}

	readSettings := func(t *testing.T, path string) map[string]any {
		t.Helper()
		st, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("lstat %s: %v", path, err)
		}
		if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
			t.Fatalf("expected regular 0600 %s, got mode %v", path, st.Mode())
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse %s: %v\n%s", path, err, raw)
		}
		return doc
	}

	overrideReserve := func(t *testing.T, doc map[string]any, modelKey string) int {
		t.Helper()
		comp, ok := doc["compaction"].(map[string]any)
		if !ok {
			t.Fatalf("missing compaction object in settings: %+v", doc)
		}
		ovs, ok := comp["modelOverrides"].(map[string]any)
		if !ok {
			t.Fatalf("missing compaction.modelOverrides in settings: %+v", doc)
		}
		entry, ok := ovs[modelKey].(map[string]any)
		if !ok {
			t.Fatalf("missing compaction.modelOverrides[%q] in settings: %+v", modelKey, ovs)
		}
		val, ok := entry["reserveTokens"].(float64)
		if !ok {
			t.Fatalf("missing numeric reserveTokens for %q: %+v", modelKey, entry)
		}
		return int(val)
	}

	t.Run("PiCompactionGuardProvisionAndDrift", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)

		guardDst := filepath.Join(cliRoot, "darkfactory", ".pi", "agent", "extensions", "compaction-guard.ts")
		provisionAndCheckGuard := func() {
			t.Helper()
			if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
				t.Fatalf("provision guard failed: %v\n%s", err, out)
			}
			st, err := os.Lstat(guardDst)
			if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
				t.Fatalf("expected regular 0600 compaction-guard.ts, got st=%v err=%v", st, err)
			}
			gotBytes, err := os.ReadFile(guardDst)
			if err != nil || string(gotBytes) != string(canonicalGuardBytes) {
				t.Fatalf("provisioned compaction-guard.ts bytes mismatch (err=%v)", err)
			}
		}
		provisionAndCheckGuard()
		if err := os.WriteFile(guardDst, []byte("// stale guard\n"), 0600); err != nil {
			t.Fatal(err)
		}
		provisionAndCheckGuard()
		// Mode-only drift must be repaired even when the SHA-256 still matches.
		if err := os.Chmod(guardDst, 0644); err != nil {
			t.Fatal(err)
		}
		provisionAndCheckGuard()

		// Fail closed on missing, symlinked, or oversized compaction-guard source.
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot, "DF3_PI_COMPACTION_GUARD_SRC="+filepath.Join(fakeHome, "missing.ts")); err == nil {
			t.Fatalf("expected fail-closed on missing guard src, got:\n%s", out)
		}
		symSrc := filepath.Join(fakeHome, "sym-guard.ts")
		if err := os.Symlink(canonicalGuardPath, symSrc); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot, "DF3_PI_COMPACTION_GUARD_SRC="+symSrc); err == nil {
			t.Fatalf("expected fail-closed on symlinked guard src, got:\n%s", out)
		}
		bigSrc := filepath.Join(fakeHome, "big-guard.ts")
		if err := os.WriteFile(bigSrc, []byte(strings.Repeat("x", 256*1024+1)), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot, "DF3_PI_COMPACTION_GUARD_SRC="+bigSrc); err == nil {
			t.Fatalf("expected fail-closed on oversized guard src, got:\n%s", out)
		}
	})

	for _, tc := range []struct{ path, env, data string }{
		{"guard.ts", "DF3_PI_COMPACTION_GUARD_SRC", "// guard\n"},
		{"builtin.json", "DF3_PI_BUILTIN_MODELS_JSON", `{"example/small":8192}`},
		{".pi/agent/models.json", "", `{"providers":{}}`},
	} {
		t.Run("PiSourceTrust/"+filepath.Base(tc.path), func(t *testing.T) {
			t.Parallel()
			fakeHome, fleetJSON, cliRoot := setupHome(t)
			src := filepath.Join(fakeHome, tc.path)
			if err := os.MkdirAll(filepath.Dir(src), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(src, []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			var env []string
			if tc.env != "" {
				env = []string{tc.env + "=" + src}
			}
			if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot, env...); err != nil {
				t.Fatalf("valid source failed: %v\n%s", err, out)
			}
			if tc.env != "" {
				if err := os.Symlink(cliRoot, filepath.Join(fakeHome, "symlink")); err != nil {
					t.Fatal(err)
				}
				for _, component := range []string{"missing", "symlink"} {
					// Do not use filepath.Join: cleaning this path would hide the detour.
					path := fakeHome + "/" + component + "/../" + tc.path
					out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot, tc.env+"="+path)
					if err == nil || strings.TrimSpace(out) != "FATAL: invalid source path "+path {
						t.Errorf("expected rejection of %s, got err=%v output=%s", path, err, out)
					}
				}
			}
			if err := os.Chmod(src, 0666); err != nil {
				t.Fatal(err)
			}
			out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot, env...)
			if err == nil || strings.TrimSpace(out) != "FATAL: untrusted source file "+src {
				t.Fatalf("expected rejection of 0666 source, got err=%v output=%s", err, out)
			}
		})
	}

	t.Run("AgentCatalogRouterSymlinksAndUnverifiedCleanup", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)
		sha1 := strings.Repeat("a", 40)
		sha2 := strings.Repeat("b", 40)

		mkReleaseRouter := func(sha, router string) string {
			dir := filepath.Join(fakeHome, ".local", "share", "agent-catalog", "releases", sha, "active", router)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+router+"\n---\n"), 0600); err != nil {
				t.Fatal(err)
			}
			return dir
		}

		catDir := mkReleaseRouter(sha1, "catalog-router")
		sdlcDir1 := mkReleaseRouter(sha1, "sdlc-router")
		sdlcDir2 := mkReleaseRouter(sha2, "sdlc-router")
		// Non-40-hex release dir for design-router must be ignored.
		badDesignDir := mkReleaseRouter("latest", "design-router")

		hostSkills := filepath.Join(fakeHome, ".agents", "skills")
		if err := os.MkdirAll(hostSkills, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(catDir, filepath.Join(hostSkills, "catalog-router")); err != nil {
			t.Fatal(err)
		}
		// Relative host symlink for sdlc-router resolves into canonical release path.
		relSdlc := filepath.Join("..", "..", ".local", "share", "agent-catalog", "releases", sha1, "active", "sdlc-router")
		if err := os.Symlink(relSdlc, filepath.Join(hostSkills, "sdlc-router")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(badDesignDir, filepath.Join(hostSkills, "design-router")); err != nil {
			t.Fatal(err)
		}

		// Pre-seed a stale worker design-router symlink pointing completely OUTSIDE agent-catalog releases!
		workerSkills := filepath.Join(cliRoot, "darkfactory", ".agents", "skills")
		if err := os.MkdirAll(workerSkills, 0700); err != nil {
			t.Fatal(err)
		}
		outsideDir := filepath.Join(fakeHome, "outside-evil-router")
		if err := os.MkdirAll(outsideDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(workerSkills, "design-router")); err != nil {
			t.Fatal(err)
		}

		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision routers failed: %v\n%s", err, out)
		}

		if got, err := os.Readlink(filepath.Join(workerSkills, "catalog-router")); err != nil || got != catDir {
			t.Fatalf("catalog-router link=%q err=%v, want %q", got, err, catDir)
		}
		if got, err := os.Readlink(filepath.Join(workerSkills, "sdlc-router")); err != nil || got != sdlcDir1 {
			t.Fatalf("sdlc-router link=%q err=%v, want %q", got, err, sdlcDir1)
		}
		if _, err := os.Lstat(filepath.Join(workerSkills, "design-router")); !os.IsNotExist(err) {
			t.Fatalf("expected unverified pre-existing design-router symlink to be unlinked, got err=%v", err)
		}

		// Replace the invalid host design-router with a verified release.
		designDir := mkReleaseRouter(sha2, "design-router")
		if err := os.Remove(filepath.Join(hostSkills, "design-router")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(designDir, filepath.Join(hostSkills, "design-router")); err != nil {
			t.Fatal(err)
		}
		// Refresh sdlc-router to sha2 and remove host catalog-router (while seeding an arbitrary outside symlink in worker).
		if err := os.Remove(filepath.Join(hostSkills, "sdlc-router")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(sdlcDir2, filepath.Join(hostSkills, "sdlc-router")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(hostSkills, "catalog-router")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(workerSkills, "catalog-router")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/tmp/arbitrary-unverified-target", filepath.Join(workerSkills, "catalog-router")); err != nil {
			t.Fatal(err)
		}

		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("re-provision routers failed: %v\n%s", err, out)
		}
		if got, err := os.Readlink(filepath.Join(workerSkills, "design-router")); err != nil || got != designDir {
			t.Fatalf("design-router link=%q err=%v, want %q", got, err, designDir)
		}
		if got, err := os.Readlink(filepath.Join(workerSkills, "sdlc-router")); err != nil || got != sdlcDir2 {
			t.Fatalf("sdlc-router refresh link=%q err=%v, want %q", got, err, sdlcDir2)
		}
		if _, err := os.Lstat(filepath.Join(workerSkills, "catalog-router")); !os.IsNotExist(err) {
			t.Fatalf("expected stale arbitrary catalog-router symlink to be unlinked when host absent, got err=%v", err)
		}

		// Regression: noncanonical detours (including dangling $HOME/missing/../.local/share/agent-catalog/releases/<40hex>/active/catalog-router)
		// MUST be rejected and MUST remove any pre-existing worker symlink rather than activating an unverified release.
		hostCatLink := filepath.Join(hostSkills, "catalog-router")
		workerCatLink := filepath.Join(workerSkills, "catalog-router")
		detourCases := []struct {
			name         string
			target       string
			wantDangling bool
		}{
			{
				name:         "dangling_abs_missing_dotdot",
				target:       fakeHome + "/missing/../.local/share/agent-catalog/releases/" + sha1 + "/active/catalog-router",
				wantDangling: true,
			},
			{
				name:         "dangling_rel_after_leading_dotdot",
				target:       "../../missing/../.local/share/agent-catalog/releases/" + sha1 + "/active/catalog-router",
				wantDangling: true,
			},
			{
				name:         "dangling_rel_mid_dotdot",
				target:       "../missing/../../.local/share/agent-catalog/releases/" + sha1 + "/active/catalog-router",
				wantDangling: true,
			},
			{
				name:         "rel_escape_above_home",
				target:       "../../../" + filepath.Base(fakeHome) + "/.local/share/agent-catalog/releases/" + sha1 + "/active/catalog-router",
				wantDangling: false,
			},
		}
		for _, tc := range detourCases {
			_ = os.Remove(hostCatLink)
			_ = os.Remove(workerCatLink)
			if err := os.Symlink(tc.target, hostCatLink); err != nil {
				t.Fatalf("%s: symlink host: %v", tc.name, err)
			}
			if tc.wantDangling {
				if _, err := os.Stat(hostCatLink); !os.IsNotExist(err) {
					t.Fatalf("%s: expected dangling host symlink, got err=%v", tc.name, err)
				}
			}
			if err := os.Symlink(catDir, workerCatLink); err != nil {
				t.Fatalf("%s: seed worker link: %v", tc.name, err)
			}
			if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
				t.Fatalf("%s: provision failed: %v\n%s", tc.name, err, out)
			}
			if _, err := os.Lstat(workerCatLink); !os.IsNotExist(err) {
				t.Fatalf("%s: expected worker catalog-router symlink to be removed for noncanonical host target %q, got err=%v", tc.name, tc.target, err)
			}
		}
		// Normal leading ../../ relative link must still work after detour rejections.
		if got, err := os.Readlink(filepath.Join(workerSkills, "sdlc-router")); err != nil || got != sdlcDir2 {
			t.Fatalf("sdlc-router link after detour checks=%q err=%v, want %q", got, err, sdlcDir2)
		}
	})

	t.Run("ModelsJSONValidationAndRetainedWorkerModels", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)
		hostPiDir := filepath.Join(fakeHome, ".pi", "agent")
		if err := os.MkdirAll(hostPiDir, 0700); err != nil {
			t.Fatal(err)
		}
		hostModels := filepath.Join(hostPiDir, "models.json")
		hostSettings := filepath.Join(hostPiDir, "settings.json")
		workerPiDir := filepath.Join(cliRoot, "darkfactory", ".pi", "agent")
		workerModels := filepath.Join(workerPiDir, "models.json")
		workerSettings := filepath.Join(workerPiDir, "settings.json")

		// 1. Valid host models.json is copied atomically as 0600 regular file.
		validModels := `{"providers":{"example":{"models":[{"id":"small","contextWindow":8192}]}}}` + "\n"
		if err := os.WriteFile(hostModels, []byte(validModels), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision valid models.json failed: %v\n%s", err, out)
		}
		st, err := os.Lstat(workerModels)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
			t.Fatalf("expected regular 0600 worker models.json, got st=%v err=%v", st, err)
		}
		gotModels, err := os.ReadFile(workerModels)
		if err != nil || string(gotModels) != validModels {
			t.Fatalf("worker models.json mismatch: got %q want %q", string(gotModels), validModels)
		}

		// 2. Host models.json disappears -> retained worker models.json MUST still govern settings.json!
		// settings.json contextWindow=128000 MUST NOT supersede retained worker models.json 8192.
		if err := os.Remove(hostModels); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hostSettings, []byte(`{
  "compaction": {
    "modelOverrides": {
      "example/small": {"contextWindow": 128000, "reserveTokens": 400000}
    }
  }
}`), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision with retained worker models.json failed: %v\n%s", err, out)
		}
		doc := readSettings(t, workerSettings)
		if got := overrideReserve(t, doc, "example/small"); got != 2048 {
			t.Fatalf("retained worker models.json must clamp example/small to 2048, got %d", got)
		}

		// 3. Symlinked host models.json fails closed.
		realModels := filepath.Join(fakeHome, "real-models.json")
		if err := os.WriteFile(realModels, []byte(validModels), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realModels, hostModels); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err == nil {
			t.Fatalf("expected symlinked host models.json to fail closed, got:\n%s", out)
		}
	})

	for _, tc := range []struct{ source, window, repr string }{
		{"host", "4096", "4096"},
		{"host", "true", "True"},
		{"worker", "4096", "4096"},
		{"worker", "true", "True"},
	} {
		t.Run("InvalidContextWindow/"+tc.source+"/"+tc.window, func(t *testing.T) {
			t.Parallel()
			fakeHome, fleetJSON, cliRoot := setupHome(t)
			models := filepath.Join(fakeHome, ".pi", "agent", "models.json")
			label := "host pi models.json " + models
			if tc.source == "worker" {
				models = filepath.Join(cliRoot, "darkfactory", ".pi", "agent", "models.json")
				label = "retained worker .pi/agent/models.json"
			}
			if err := os.MkdirAll(filepath.Dir(models), 0700); err != nil {
				t.Fatal(err)
			}
			raw := fmt.Sprintf(`{"providers":{"example":{"models":[{"id":"tiny","contextWindow":%s}]}}}`, tc.window)
			if err := os.WriteFile(models, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("FATAL: %s model 'example/tiny' has invalid contextWindow %s (must be int >= 8192)", label, tc.repr)
			if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err == nil || strings.TrimSpace(out) != want {
				t.Fatalf("want %q, got err=%v output=%q", want, err, out)
			}
		})
	}

	t.Run("PiPersistentPackageRewriteAndAstraPersistent", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)
		hostPiDir := filepath.Join(fakeHome, ".pi", "agent")
		if err := os.MkdirAll(hostPiDir, 0700); err != nil {
			t.Fatal(err)
		}
		piPersistentDir := filepath.Join(fakeHome, "projects", "pi-persistent")
		if err := os.MkdirAll(piPersistentDir, 0700); err != nil {
			t.Fatal(err)
		}
		hostSettings := filepath.Join(hostPiDir, "settings.json")
		if err := os.WriteFile(hostSettings, []byte(fmt.Sprintf(`{
  "enabledModels": ["openai/gpt-6.3-astra"],
  "packages": [
    "../../projects/pi-persistent",
    "~/projects/pi-persistent",
    "npm:pi-persistent",
    "git:github.com/amidrent/pi-persistent",
    "npm:evil-package",
    "../../projects/other-pkg",
    %q,
    "../../missing/../projects/pi-persistent",
    "~/missing/../projects/pi-persistent",
    {"source": "npm:pi-persistent", "extensions": []},
    {"source": "npm:pi-persistent", "Extensions": []},
    {"source": "npm:pi-persistent", "metadata": [{"mCpSeRvErS": {}}]},
    {"source": "../../projects/pi-persistent", "skills": ["a"]}
  ]
}`, fakeHome+"/missing/../projects/pi-persistent")), 0600); err != nil {
			t.Fatal(err)
		}

		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision pi-persistent packages failed: %v\n%s", err, out)
		}
		workerSettings := filepath.Join(cliRoot, "darkfactory", ".pi", "agent", "settings.json")
		doc := readSettings(t, workerSettings)
		pkgs, ok := doc["packages"].([]any)
		if !ok {
			t.Fatalf("expected trusted packages list, got %+v", doc["packages"])
		}
		wantPkgs := []any{
			piPersistentDir,
			piPersistentDir,
			"npm:pi-persistent",
			"git:github.com/amidrent/pi-persistent",
			map[string]any{"source": piPersistentDir, "skills": []any{"a"}},
		}
		if !reflect.DeepEqual(pkgs, wantPkgs) {
			t.Fatalf("sanitized packages=%#v, want %#v", pkgs, wantPkgs)
		}
		em, ok := doc["enabledModels"].([]any)
		if !ok || !reflect.DeepEqual(em, []any{"openai/gpt-6.3-astra", "openai/gpt-6.3-astra-persistent"}) {
			t.Fatalf("unexpected enabledModels=%#v", doc["enabledModels"])
		}

		// Symlinked $HOME/projects/pi-persistent MUST NOT be trusted.
		if err := os.RemoveAll(piPersistentDir); err != nil {
			t.Fatal(err)
		}
		realElsewhere := filepath.Join(fakeHome, "elsewhere-persistent")
		if err := os.MkdirAll(realElsewhere, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realElsewhere, piPersistentDir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hostSettings, []byte(`{
  "enabledModels": ["openai/gpt-6.3-astra"],
  "packages": ["../../projects/pi-persistent"]
}`), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision with symlinked pi-persistent failed: %v\n%s", err, out)
		}
		doc2 := readSettings(t, workerSettings)
		if _, hasPkgs := doc2["packages"]; hasPkgs {
			t.Fatalf("symlinked $HOME/projects/pi-persistent must be dropped, got %+v", doc2["packages"])
		}
		if !reflect.DeepEqual(doc2["enabledModels"], []any{"openai/gpt-6.3-astra"}) {
			t.Fatalf("astra-persistent must not be appended when pi-persistent is not provisioned: %+v", doc2["enabledModels"])
		}
	})

	t.Run("WindowSafeReserveTokensCoreAndInheritance", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)
		hostPiDir := filepath.Join(fakeHome, ".pi", "agent")
		if err := os.MkdirAll(hostPiDir, 0700); err != nil {
			t.Fatal(err)
		}
		hostModels := filepath.Join(hostPiDir, "models.json")
		hostSettings := filepath.Join(hostPiDir, "settings.json")

		if err := os.WriteFile(hostModels, []byte(`{
  "providers": {
    "example": {
      "models": [
        {"id": "custom"},
        {"id": "small", "contextWindow": 8192},
        {"id": "mid32k", "contextWindow": 32768},
        {"id": "foo/bar", "contextWindow": 8192},
        {"id": "preserved", "contextWindow": 8192},
        {"id": "lowered", "contextWindow": 128000}
      ],
      "modelOverrides": {
        "small": {"name": "Small"}
      }
    },
    "openai": {
      "models": [
        {"id": "gpt-6.3-astra", "contextWindow": 1000000}
      ]
    }
  }
}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hostSettings, []byte(`{
  "compaction": {
    "enabled": true,
    "reserveTokens": 400000,
    "modelOverrides": {
      "example/custom": {"reserveTokens": 100000},
      "example/mid32k": {"reserveTokens": 32768},
      "example/preserved": {"reserveTokens": 1024},
      "example/lowered": {"contextWindow": 16384, "reserveTokens": 32000},
      "openai/gpt-6.3-astra-persistent": {"reserveTokens": 32768}
    }
  }
}`), 0600); err != nil {
			t.Fatal(err)
		}

		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision reserveTokens failed: %v\n%s", err, out)
		}
		workerSettings := filepath.Join(cliRoot, "darkfactory", ".pi", "agent", "settings.json")
		doc := readSettings(t, workerSettings)
		comp := doc["compaction"].(map[string]any)
		if got := int(comp["reserveTokens"].(float64)); got != 32000 {
			t.Fatalf("top-level compaction.reserveTokens=%d, want 32000", got)
		}
		want := map[string]int{
			"example/custom":                  32000, // Pi 1.10.0 default 128000 -> safe_fallback(128000)
			"example/small":                   2048,  // name-only modelOverrides inherits 8192 from models[]
			"example/mid32k":                  8192,  // 32768 window -> safe_fallback(32768)
			"example/foo/bar":                 2048,  // slash-containing model ID honored
			"example/preserved":               1024,  // valid positive sub-half (0 < 1024 < 4096) preserved
			"example/lowered":                 4096,  // settings contextWindow lowers authoritative 128000 -> 16384
			"openai/gpt-6.3-astra-persistent": 32768, // virtual -persistent inherits 1000000 window
		}
		for k, wantRT := range want {
			if got := overrideReserve(t, doc, k); got != wantRT {
				t.Fatalf("model %q reserveTokens=%d, want %d (doc=%+v)", k, got, wantRT, doc)
			}
		}
	})

	t.Run("BuiltinLookupViaEnvAllThreeModesAndFailClosed", func(t *testing.T) {
		t.Parallel()
		builtinFile := filepath.Join(t.TempDir(), "builtin-models.json")
		if err := os.WriteFile(builtinFile, []byte(`{
  "openrouter/rekaai/reka-edge": 16384,
  "mistral/voxtral-small-latest": 32768
}`), 0600); err != nil {
			t.Fatal(err)
		}

		// Case (i): Missing settings.json + name-only built-in overrides in models.json.
		fakeHome1, fleet1, cli1 := setupHome(t)
		hostPi1 := filepath.Join(fakeHome1, ".pi", "agent")
		if err := os.MkdirAll(hostPi1, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hostPi1, "models.json"), []byte(`{
  "providers": {
    "openrouter": {"modelOverrides": {"rekaai/reka-edge": {"name": "Reka Edge"}}},
    "mistral": {"modelOverrides": {"voxtral-small-latest": {"name": "Voxtral Small"}}}
  }
}`), 0600); err != nil {
			t.Fatal(err)
		}
		// Without DF3_PI_BUILTIN_MODELS_JSON -> MUST fail closed!
		if out, err := runProvisionEnv(t, fakeHome1, fleet1, cli1); err == nil {
			t.Fatalf("expected fail-closed on unresolved name-only built-in models.json override, got:\n%s", out)
		}
		// With DF3_PI_BUILTIN_MODELS_JSON -> synthesizes 4096 and 8192 cleanly!
		if out, err := runProvisionEnv(t, fakeHome1, fleet1, cli1, "DF3_PI_BUILTIN_MODELS_JSON="+builtinFile); err != nil {
			t.Fatalf("provision with DF3_PI_BUILTIN_MODELS_JSON failed: %v\n%s", err, out)
		}
		doc1 := readSettings(t, filepath.Join(cli1, "darkfactory", ".pi", "agent", "settings.json"))
		if got := overrideReserve(t, doc1, "openrouter/rekaai/reka-edge"); got != 4096 {
			t.Fatalf("openrouter/rekaai/reka-edge reserveTokens=%d, want 4096", got)
		}
		if got := overrideReserve(t, doc1, "mistral/voxtral-small-latest"); got != 8192 {
			t.Fatalf("mistral/voxtral-small-latest reserveTokens=%d, want 8192", got)
		}

		// Case (ii): Settings-only compaction.modelOverrides without models.json (W15A-R13-01 & W15A-R14-01).
		fakeHome2, fleet2, cli2 := setupHome(t)
		hostPi2 := filepath.Join(fakeHome2, ".pi", "agent")
		if err := os.MkdirAll(hostPi2, 0700); err != nil {
			t.Fatal(err)
		}
		hostSettings2 := filepath.Join(hostPi2, "settings.json")
		if err := os.WriteFile(hostSettings2, []byte(`{
  "compaction": {
    "modelOverrides": {
      "openrouter/rekaai/reka-edge": {"reserveTokens": 400000}
    }
  }
}`), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome2, fleet2, cli2, "DF3_PI_BUILTIN_MODELS_JSON="+builtinFile); err != nil {
			t.Fatalf("provision settings-only override via builtin lookup failed: %v\n%s", err, out)
		}
		doc2 := readSettings(t, filepath.Join(cli2, "darkfactory", ".pi", "agent", "settings.json"))
		if got := overrideReserve(t, doc2, "openrouter/rekaai/reka-edge"); got != 4096 {
			t.Fatalf("settings-only openrouter/rekaai/reka-edge reserveTokens=%d, want 4096", got)
		}
		// W15A-R14-01: settings-only entry.contextWindow=128000 WITHOUT authoritative lookup MUST fail closed!
		if err := os.WriteFile(hostSettings2, []byte(`{
  "compaction": {
    "modelOverrides": {
      "openrouter/rekaai/reka-edge": {"contextWindow": 128000, "reserveTokens": 400000}
    }
  }
}`), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome2, fleet2, cli2); err == nil {
			t.Fatalf("expected fail-closed when settings-only modelOverride has contextWindow=128000 without authoritative lookup, got:\n%s", out)
		}

		// Case (iii): enabledModels + defaultProvider/defaultModel with global reserveTokens=400000 and NO models.json/override (W15A-R14-02).
		fakeHome3, fleet3, cli3 := setupHome(t)
		hostPi3 := filepath.Join(fakeHome3, ".pi", "agent")
		if err := os.MkdirAll(hostPi3, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hostPi3, "settings.json"), []byte(`{
  "defaultProvider": "mistral",
  "defaultModel": "voxtral-small-latest",
  "enabledModels": ["openrouter/rekaai/reka-edge", "uncatalogued/custom-model"],
  "compaction": {"reserveTokens": 400000}
}`), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome3, fleet3, cli3, "DF3_PI_BUILTIN_MODELS_JSON="+builtinFile); err != nil {
			t.Fatalf("provision enabledModels/defaultModel synthesis failed: %v\n%s", err, out)
		}
		doc3 := readSettings(t, filepath.Join(cli3, "darkfactory", ".pi", "agent", "settings.json"))
		if got := int(doc3["compaction"].(map[string]any)["reserveTokens"].(float64)); got != 32000 {
			t.Fatalf("global reserveTokens=%d, want 32000", got)
		}
		if got := overrideReserve(t, doc3, "openrouter/rekaai/reka-edge"); got != 4096 {
			t.Fatalf("enabledModels openrouter/rekaai/reka-edge reserveTokens=%d, want 4096", got)
		}
		if got := overrideReserve(t, doc3, "mistral/voxtral-small-latest"); got != 8192 {
			t.Fatalf("defaultProvider/defaultModel mistral/voxtral-small-latest reserveTokens=%d, want 8192", got)
		}

		// DF3_PI_BUILTIN_MODELS_JSON symlink or <8192 value fails closed.
		badBuiltin := filepath.Join(fakeHome3, "bad-builtin.json")
		if err := os.WriteFile(badBuiltin, []byte(`{"openrouter/rekaai/reka-edge": 4096}`), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome3, fleet3, cli3, "DF3_PI_BUILTIN_MODELS_JSON="+badBuiltin); err == nil {
			t.Fatalf("expected <8192 DF3_PI_BUILTIN_MODELS_JSON to fail closed, got:\n%s", out)
		}
		symBuiltin := filepath.Join(fakeHome3, "sym-builtin.json")
		if err := os.Symlink(builtinFile, symBuiltin); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome3, fleet3, cli3, "DF3_PI_BUILTIN_MODELS_JSON="+symBuiltin); err == nil {
			t.Fatalf("expected symlinked DF3_PI_BUILTIN_MODELS_JSON to fail closed, got:\n%s", out)
		}
	})

	t.Run("BoundedSynthesizedSettings", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)
		hostSettings := filepath.Join(fakeHome, ".pi", "agent", "settings.json")
		workerSettings := filepath.Join(cliRoot, "darkfactory", ".pi", "agent", "settings.json")
		if err := os.MkdirAll(filepath.Dir(hostSettings), 0700); err != nil {
			t.Fatal(err)
		}
		// Multibyte IDs exercise the byte limit, not a character count. Both inputs fit.
		enabled := make([]string, 5000)
		windows := make(map[string]int, len(enabled))
		for i := range enabled {
			enabled[i] = fmt.Sprintf("p/模型-%04d", i)
			windows[enabled[i]] = 8192
		}
		lookup := filepath.Join(fakeHome, "builtin.json")
		writeCutoverJSON(t, lookup, windows)
		env := "DF3_PI_BUILTIN_MODELS_JSON=" + lookup

		// 3200 overrides exceed 256 KiB when indented, but fit as compact JSON.
		const count = 3200
		writeCutoverJSON(t, hostSettings, map[string]any{"enabledModels": enabled[:count]})
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot, env); err != nil {
			t.Fatalf("provision compact settings: %v\n%s", err, out)
		}
		doc := readSettings(t, workerSettings)
		compaction, _ := doc["compaction"].(map[string]any)
		overrides, _ := compaction["modelOverrides"].(map[string]any)
		if got := len(overrides); got != count {
			t.Fatalf("got %d overrides, want %d", got, count)
		}
		if got := overrideReserve(t, doc, enabled[count-1]); got != 2048 {
			t.Fatalf("last synthesized reserveTokens=%d, want 2048", got)
		}
		before, err := os.ReadFile(workerSettings)
		if err != nil || len(before) > 256*1024 {
			t.Fatalf("expected bounded settings, got %d bytes, err=%v", len(before), err)
		}
		original, err := os.Lstat(workerSettings)
		if err != nil {
			t.Fatal(err)
		}
		checkUnchanged := func() {
			t.Helper()
			if current, err := os.Lstat(workerSettings); err != nil || !os.SameFile(original, current) {
				t.Fatalf("worker settings unexpectedly replaced or missing: %v", err)
			}
			after, err := os.ReadFile(workerSettings)
			if err != nil || string(after) != string(before) {
				t.Fatalf("worker settings changed: %d -> %d bytes, err=%v", len(before), len(after), err)
			}
		}
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot, env); err != nil {
			t.Fatalf("re-provision compact settings: %v\n%s", err, out)
		}
		checkUnchanged()

		// Even compact JSON with 5000 overrides is too large. Preserve the last good file.
		writeCutoverJSON(t, hostSettings, map[string]any{"enabledModels": enabled})
		out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot, env)
		if err == nil || strings.TrimSpace(out) != "FATAL: synthesized pi settings.json exceeds 256 KiB limit" {
			t.Fatalf("expected rejection of oversized settings, got err=%v output=%q", err, out)
		}
		checkUnchanged()
	})

	t.Run("MissingHostAndWorkerSettingsSynthesisAndDanglingLink", func(t *testing.T) {
		t.Parallel()
		fakeHome, fleetJSON, cliRoot := setupHome(t)
		hostPiDir := filepath.Join(fakeHome, ".pi", "agent")
		if err := os.MkdirAll(hostPiDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hostPiDir, "models.json"), []byte(`{
  "providers": {
    "example": {
      "models": [{"id": "small", "contextWindow": 8192}]
    }
  }
}`), 0600); err != nil {
			t.Fatal(err)
		}
		workerSettings := filepath.Join(cliRoot, "darkfactory", ".pi", "agent", "settings.json")

		// 1. Both host and worker settings.json missing -> synthesize 0600 settings.json for example/small (2048).
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision synthesizing missing settings.json failed: %v\n%s", err, out)
		}
		doc1 := readSettings(t, workerSettings)
		if got := overrideReserve(t, doc1, "example/small"); got != 2048 {
			t.Fatalf("synthesized example/small reserveTokens=%d, want 2048", got)
		}

		// 2. Worker settings.json is a dangling symlink pointing to absent host settings.json -> unlink & still synthesize!
		if err := os.Remove(workerSettings); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(hostPiDir, "settings.json"), workerSettings); err != nil {
			t.Fatal(err)
		}
		if out, err := runProvisionEnv(t, fakeHome, fleetJSON, cliRoot); err != nil {
			t.Fatalf("provision after dangling settings.json link failed: %v\n%s", err, out)
		}
		doc2 := readSettings(t, workerSettings)
		if got := overrideReserve(t, doc2, "example/small"); got != 2048 {
			t.Fatalf("synthesized after dangling link example/small reserveTokens=%d, want 2048", got)
		}
	})
}
