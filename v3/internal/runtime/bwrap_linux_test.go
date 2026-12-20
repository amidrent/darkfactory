//go:build bwrap

package runtime

import (
	"crypto/rand"
	"crypto/sha256"
	"df3/internal/book"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func piCodexWrapperPath(t *testing.T) string {
	t.Helper()
	wrapper, err := filepath.Abs(filepath.Join("..", "..", "..", "ops", "bin", "pi-codex"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wrapper); err != nil {
		t.Fatalf("ops/bin/pi-codex missing: %v", err)
	}
	return wrapper
}

// setupRealWorktree creates a real git repo and `git worktree add` checkout under rootDir.
func setupRealWorktree(t *testing.T, rootDir string) (wtDir, wtGitDir, commonDir, headSHA string) {
	t.Helper()
	mainRepo := filepath.Join(rootDir, "repos", "main")
	if err := os.MkdirAll(mainRepo, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "config", "user.email", "df3-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "config", "user.name", "Test User"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "hello.txt"), []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "add", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	wtDir = filepath.Join(rootDir, "projects", "wt")
	if err := os.MkdirAll(filepath.Dir(wtDir), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "worktree", "add", wtDir, "-b", "feat-bwrap"); err != nil {
		t.Fatal(err)
	}
	headSHA, err := Git(wtDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	headSHA = strings.TrimSpace(headSHA)

	// Parse .git file to get exact worktree gitdir and commondir.
	gitFileRaw, err := os.ReadFile(filepath.Join(wtDir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(gitFileRaw))
	if !strings.HasPrefix(line, "gitdir: ") {
		t.Fatalf("expected gitdir: file in worktree, got %q", line)
	}
	wtGitDir = strings.TrimPrefix(line, "gitdir: ")
	if !filepath.IsAbs(wtGitDir) {
		wtGitDir = filepath.Join(wtDir, wtGitDir)
	}
	wtGitDir, err = filepath.EvalSymlinks(wtGitDir)
	if err != nil {
		t.Fatal(err)
	}
	commonRaw, err := os.ReadFile(filepath.Join(wtGitDir, "commondir"))
	if err != nil {
		t.Fatal(err)
	}
	commonRel := strings.TrimSpace(string(commonRaw))
	commonDir = commonRel
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(wtGitDir, commonRel)
	}
	commonDir, err = filepath.EvalSymlinks(commonDir)
	if err != nil {
		t.Fatal(err)
	}
	wtDir, err = filepath.EvalSymlinks(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	return wtDir, wtGitDir, commonDir, headSHA
}

func sha256File(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestBwrapRoWorktreeAndGitEROFSAndHomeIsolation(t *testing.T) {
	wrapper := piCodexWrapperPath(t)
	fakeHome := t.TempDir()
	fakeHome, err := filepath.EvalSymlinks(fakeHome)
	if err != nil {
		t.Fatal(err)
	}
	wtDir, wtGitDir, commonDir, _ := setupRealWorktree(t, fakeHome)

	// Populate private host files inside fakeHome that MUST NOT be visible in sandbox.
	for rel, content := range map[string]string{
		".ssh/id_ed25519":               "ssh-fixture-data\n",
		".bashrc":                       "export BASHRC_FIXTURE=1\n",
		".config/df3/fleet-prod.yaml":   "projects: []\n",
		".local/state/df3-live/book.db": "sqlite-fixture\n",
	} {
		full := filepath.Join(fakeHome, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// Stub PI_BIN outside fakeHome that verifies EROFS, ENOENT, structural listing, git, and clearenv.
	stubDir := t.TempDir()
	fakePi := filepath.Join(stubDir, "fake-pi")
	script := `#!/usr/bin/env python3
import errno, json, os, subprocess, sys

wt = ` + jsonString(wtDir) + `
wt_git = ` + jsonString(wtGitDir) + `
common_git = ` + jsonString(commonDir) + `
real_home = ` + jsonString(fakeHome) + `

def assert_erofs(path):
    try:
        with open(path, "w") as f:
            f.write("mutated")
        sys.exit(f"FAIL: write succeeded unexpectedly on {path}")
    except OSError as e:
        if e.errno != errno.EROFS:
            sys.exit(f"FAIL: expected EROFS on {path}, got {e.errno} ({e})")

# 1. Worktree, worktree gitdir, and commondir MUST return EROFS on write.
assert_erofs(os.path.join(wt, "write-probe.txt"))
assert_erofs(os.path.join(wt_git, "gitdir-probe.txt"))
assert_erofs(os.path.join(common_git, "commondir-probe.txt"))

# Git read-only commands MUST succeed inside worktree.
out = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=wt, text=True).strip()
if len(out) != 40:
    sys.exit(f"FAIL: unexpected git HEAD {out!r}")
subprocess.check_call(["git", "status", "--short"], cwd=wt)

# 2. Private host objects MUST return ENOENT.
for priv in [
    os.path.join(real_home, ".ssh"),
    os.path.join(real_home, ".bashrc"),
    os.path.join(real_home, ".config", "df3"),
    os.path.join(real_home, ".local", "state", "df3-live", "book.db"),
    "/etc/shadow",
    "/etc/hilbert",
]:
    try:
        os.stat(priv)
        sys.exit(f"FAIL: private path visible in sandbox: {priv}")
    except FileNotFoundError:
        pass

# Listing $REAL_HOME inside sandbox MUST show ONLY structural mount path prefixes.
entries = sorted(os.listdir(real_home))
if entries != ["projects", "repos"]:
    sys.exit(f"FAIL: unexpected entries in REAL_HOME: {entries!r}")

# 3. Verify --clearenv stripped non-allowlisted host vars and set required sandbox/git env.
for forbidden_env in ["UNLISTED_ENV_A", "UNLISTED_ENV_B", "HOST_ONLY_VAR"]:
    if forbidden_env in os.environ:
        sys.exit(f"FAIL: leaked host env var {forbidden_env}")

expected_env = {
    "HOME": "/tmp/sandbox-home",
    "XDG_CACHE_HOME": "/tmp/sandbox-home/.cache",
    "PI_CODING_AGENT_DIR": "/tmp/pi-agent",
    "GOCACHE": "/tmp/go-cache",
    "GOTMPDIR": "/tmp/go-tmp",
    "PYTHONDONTWRITEBYTECODE": "1",
    "GIT_TERMINAL_PROMPT": "0",
    "GIT_ASKPASS": "",
    "GIT_CONFIG_NOSYSTEM": "1",
    "GIT_CONFIG_GLOBAL": "/dev/null",
    "GIT_NO_REPLACE_OBJECTS": "1",
}
for k, want in expected_env.items():
    got = os.environ.get(k)
    if got != want:
        sys.exit(f"FAIL: env {k}={got!r}, want {want!r}")

print("BWRAP_RO_ISOLATION_OK")
`
	if err := os.WriteFile(fakePi, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), wrapper,
		"--sandbox", "bwrap-ro",
		"--cwd", wtDir,
		"--model", "openai/gpt-6.3-astra",
		"--tools", "read,grep,find,ls,bash",
		"--", "inspect worktree",
	)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + fakeHome,
		"PI_BIN=" + fakePi,
		"UNLISTED_ENV_A=stripped-a",
		"UNLISTED_ENV_B=stripped-b",
		"HOST_ONLY_VAR=stripped-value",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bwrap-ro isolation test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "BWRAP_RO_ISOLATION_OK") {
		t.Fatalf("missing success marker:\n%s", out)
	}
}

func TestPiRunnerSessionDryRun(t *testing.T) {
	wrapper := piRunnerWrapperPath(t)
	home, cwd := t.TempDir(), t.TempDir()
	for _, tc := range []struct {
		seat      Seat
		wantModel string
		noSession bool
	}{
		{Seat{"pi", "deepseek", "deepseek-v4.1-flash"}, "opencode-go/deepseek-v4.1-flash", false},
		{Seat{"pi", "deepseek", "deepseek-v4-pro"}, "deepseek/deepseek-v4-pro", true},
		{Seat{"pi", "deepseek", "deepseek-v4.1-flash-free"}, "opencode-zen/deepseek-v4.1-flash-free", true},
		{Seat{"pi", "openai", "gpt-6.3-astra"}, "openai/gpt-6.3-astra", true},
	} {
		for _, mode := range []string{"direct", "bwrap-ro"} {
			t.Run(tc.seat.Model+"/"+mode, func(t *testing.T) {
				args := []string{"--dry-run", "--cwd", cwd, "--model", PiModelSpec(tc.seat)}
				if mode != "direct" {
					args = append(args, "--sandbox", mode)
				}
				cmd := exec.CommandContext(t.Context(), wrapper, args...)
				cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "PI_BIN=/bin/false"}
				out, err := cmd.CombinedOutput()
				argv := strings.Fields(string(out))
				if err != nil || !hasArgSeq(argv, "--model", tc.wantModel) ||
					slices.Contains(argv, "--persistent") || slices.Contains(argv, "--no-session") != tc.noSession {
					t.Fatalf("expected model %q, no-session=%t: %v\n%s", tc.wantModel, tc.noSession, err, out)
				}
			})
		}
	}
}

func TestPiRunnerBwrapOpenCodeGoSession(t *testing.T) {
	wrapper := piRunnerWrapperPath(t)
	home := t.TempDir()
	wt, _, _, base := setupRealWorktree(t, home)
	agent := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(agent, 0700); err != nil {
		t.Fatal(err)
	}
	const fixture = `{"opencode-go":{"mode":"paid"},"opencode-zen":{"mode":"free"},"openai":{"mode":"other"}}`
	if err := os.WriteFile(filepath.Join(agent, "auth.json"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	fakePi := filepath.Join(t.TempDir(), "pi")
	const probe = `#!/usr/bin/python3
import json, os, sys
agent = os.environ["PI_CODING_AGENT_DIR"]
assert agent == "/tmp/pi-agent"
assert sys.argv[sys.argv.index("--model") + 1] == "opencode-go/deepseek-v4.1-flash"
assert "--no-session" not in sys.argv and "--persistent" not in sys.argv
with open(os.path.join(agent, "auth.json")) as f:
    assert json.load(f) == {"opencode-go": {"mode": "paid"}}
os.mkdir(os.path.join(agent, "sessions"))
print("SESSION_OK")
`
	if err := os.WriteFile(fakePi, []byte(probe), 0700); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"bwrap-ro", "bwrap-rw"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), wrapper, "--sandbox", mode, "--cwd", wt,
				"--model", "opencode-go/deepseek-v4.1-flash", "--interactive", "--", "probe")
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "PI_BIN=" + fakePi, "DF_BASE_SHA=" + base}
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "SESSION_OK") {
				t.Fatalf("OpenCode Go session probe: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(agent, "sessions")); !os.IsNotExist(err) {
				t.Fatal("sandbox session directory escaped to host")
			}
		})
	}
}

func TestPiRunnerCatalogMounts(t *testing.T) {
	wrapper := piRunnerWrapperPath(t)
	setupLaunchEnvHC(t)
	for _, mode := range []string{"bwrap-ro", "bwrap-rw"} {
		t.Run(mode, func(t *testing.T) {
			home, root := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("AGENT_CATALOG_ROOT", root)
			wt, _, _, sha := setupRealWorktree(t, home)
			release := makeStage5Catalog(t, root)
			current := filepath.Join(root, "current")
			ops := filepath.Join(release, "library/ops")
			const specDoc = "spec-review/vendor/skills/engineering/spec-review/references/reviewer.md"
			writeCatalogFile(t, filepath.Join(ops, specDoc), specDoc)
			writeCatalogFile(t, filepath.Join(root, "private"), "not part of the release")
			older := filepath.Join(root, "releases", strings.Repeat("b", 40))
			writeCatalogFile(t, filepath.Join(older, "private"), "not part of the router")
			links := filepath.Join(home, ".agents/skills")
			if err := os.MkdirAll(links, 0700); err != nil {
				t.Fatal(err)
			}
			for _, router := range []string{"catalog-router", "design-router", "sdlc-router"} {
				target := filepath.Join(older, "active", router)
				switch router {
				case "catalog-router":
					target = filepath.Join(release, "active", router)
				case "design-router":
					target = filepath.Join(root, "releases-decoy", router)
				}
				writeCatalogFile(t, filepath.Join(target, "SKILL.md"), router)
				if err := os.Symlink(target, filepath.Join(links, router)); err != nil {
					t.Fatal(err)
				}
			}

			// Only Pi is replaced: the real runner, mounts and kernel errno are exercised.
			fakePi := filepath.Join(t.TempDir(), "probe")
			docs, err := json.Marshal(append(slices.Clone(stage5TestDocs), specDoc))
			if err != nil {
				t.Fatal(err)
			}
			probe := `#!/usr/bin/python3
import errno, os, sys
from pathlib import Path
root = Path(os.environ["AGENT_CATALOG_ROOT"])
release = Path(` + jsonString(release) + `)
older = Path(` + jsonString(older) + `)
skills = Path.home() / ".agents/skills"
assert skills == Path("/tmp/sandbox-home/.agents/skills")
assert root == release.parent.parent

def hidden(path):
    assert not path.is_symlink(), path
    try:
        path.read_bytes()
    except FileNotFoundError:
        return
    raise AssertionError(f"unexpectedly readable: {path}")

def check(path, target, body):
    assert path.resolve(strict=True) == target, path
    assert path.read_text() == body, path
    try:
        path.open("a").close()
    except OSError as e:
        assert e.errno == errno.EROFS, (path, e)
    else:
        raise AssertionError(f"writable: {path}")

hidden(root / "private")
hidden(older / "private")
hidden(root / "releases-decoy/design-router/SKILL.md")
assert not os.path.lexists(skills / "design-router")
for router, parent in (("catalog-router", release), ("sdlc-router", older)):
    if parent == release and sys.argv[-1] == "invalid-current":
        assert not os.path.lexists(skills / router)
        continue
    assert (skills / router).is_symlink()
    check(skills / router / "SKILL.md", parent / "active" / router / "SKILL.md", router)

assert not os.path.lexists(root / "current")
for rel in ` + string(docs) + `:
    skill = skills / Path(rel).parts[0]
    target = release / "library/ops" / rel
    hidden(root / "current/library/ops" / rel)
    if sys.argv[-1] == "invalid-current":
        assert not os.path.lexists(skill), skill
        hidden(skills / rel)
        hidden(target)
        hidden(root / "releases-other/library/ops" / rel)
    elif sys.argv[-1] == "escaped-skill" and rel.startswith("spec-review/"):
        assert not os.path.lexists(skill), skill
    else:
        assert skill.is_symlink(), skill
        check(skills / rel, target, rel)
print("CATALOG_OK")
`
			if err := os.WriteFile(fakePi, []byte(probe), 0700); err != nil {
				t.Fatal(err)
			}
			cfg := Interactive{Home: home, PiRunnerBin: wrapper}
			j := Job{Task: "T5", Seat: Seat{"pi", "openai", "gpt-6.3-astra"}, Tree: wt, SHA: sha, Role: "worker", Profile: book.ProfileQuick, Effort: "high"}
			if mode == "bwrap-ro" {
				j.Role, j.ReadOnly = "critic", true
			}
			l, err := newLaunch(j, cfg)
			if err != nil || !hasArgSeq(l.Argv, "--sandbox", mode) {
				t.Fatalf("newLaunch: %+v, %v", l, err)
			}
			env, err := launchEnv(t.Context(), cfg, j, "")
			if err != nil {
				t.Fatal(err)
			}
			params := (ticket{Job: j, Terminal: l}).command(env)
			cmd := exec.CommandContext(t.Context(), l.Argv[0], l.Argv[1:]...)
			cmd.Env = []string{"PI_BIN=" + fakePi}
			for key, value := range params["env"].(map[string]string) {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "CATALOG_OK") {
				t.Fatalf("verified launch: %v\n%s", err, out)
			}

			// A writable Stage 3 output bind must not overlay the release mount.
			if mode == "bwrap-ro" {
				overlap := exec.CommandContext(t.Context(), wrapper, "--sandbox", mode, "--cwd", wt, "--rw-bind-out", ops, "--", "probe")
				overlap.Env = cmd.Env
				if out, err := overlap.CombinedOutput(); err == nil || !strings.Contains(string(out), "must not overlap the read-only catalog") {
					t.Fatalf("catalog overlay not rejected: %v\n%s", err, out)
				}
			}

			// Probe invalid inputs directly: the controller would reject them before spawn.
			run := func(kind string) {
				t.Helper()
				c := exec.CommandContext(t.Context(), wrapper, "--sandbox", mode, "--cwd", wt, "--", kind)
				c.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "PI_BIN=" + fakePi, "DF_BASE_SHA=" + sha, "AGENT_CATALOG_ROOT=" + root}
				if out, err := c.CombinedOutput(); err != nil || !strings.Contains(string(out), "CATALOG_OK") {
					t.Fatalf("%s: %v\n%s", kind, err, out)
				}
			}
			spec := filepath.Join(ops, "spec-review")
			if err := os.Rename(spec, ops+"-other"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(ops+"-other", spec); err != nil {
				t.Fatal(err)
			}
			run("escaped-skill")
			if err := os.Remove(spec); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(ops+"-other", spec); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(current); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(release, current); err != nil {
				t.Fatal(err)
			}
			for _, rel := range stage5TestDocs {
				if data, err := os.ReadFile(filepath.Join(current, "library/ops", rel)); err != nil || string(data) != rel {
					t.Fatalf("non-symlink current fixture %q: %v", rel, err)
				}
			}
			run("invalid-current")
			if err := os.Rename(current, filepath.Join(root, "releases-other")); err != nil {
				t.Fatal(err)
			}
			run("invalid-current") // missing
			if err := os.Symlink("releases-other", current); err != nil {
				t.Fatal(err)
			}
			run("invalid-current") // escapes releases/
			if mode == "bwrap-ro" {
				if err := os.Remove(current); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(older, current); err != nil {
					t.Fatal(err)
				}
				changed := exec.CommandContext(t.Context(), l.Argv[0], l.Argv[1:]...)
				changed.Env = cmd.Env
				if out, err := changed.CombinedOutput(); err == nil || !strings.Contains(string(out), "CATALOG_SKILL_INVALID") {
					t.Fatalf("release switch after newLaunch was not rejected: %v\n%s", err, out)
				}
			}
		})
	}
}

func TestBwrapRoAgentDirStagingValidationAndExtras(t *testing.T) {
	wrapper := piCodexWrapperPath(t)
	rootDir := t.TempDir()
	wtDir, _, _, _ := setupRealWorktree(t, rootDir)

	// Prepare host agent-dir with settings.json, models-store.json, symlinked models.json, and multi-provider auth.json.
	hostAgentDir := filepath.Join(rootDir, "host-agent")
	if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
		t.Fatal(err)
	}
	symlinkTarget := filepath.Join(rootDir, "models-real.json")
	if err := os.WriteFile(symlinkTarget, []byte(`{"custom":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symlinkTarget, filepath.Join(hostAgentDir, "models.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostAgentDir, "settings.json"), []byte(`{"theme":"dark"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostAgentDir, "models-store.json"), []byte(`{"default":"openai/gpt-6.3-astra"}`), 0600); err != nil {
		t.Fatal(err)
	}
	authPayload := `{"openai":{"mode":"fixture-openai"},"anthropic":{"mode":"fixture-anthropic"},"google":{"mode":"fixture-google"}}`
	if err := os.WriteFile(filepath.Join(hostAgentDir, "auth.json"), []byte(authPayload), 0600); err != nil {
		t.Fatal(err)
	}

	// Valid --ro-bind-extra regular file.
	extraFile := filepath.Join(rootDir, "spec-snapshot.md")
	if err := os.WriteFile(extraFile, []byte("# Spec Snapshot\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Record host agent-dir digests & mtimes before execution.
	tracked := []string{"settings.json", "models-store.json", "models.json", "auth.json"}
	beforeHash := map[string]string{}
	beforeMtime := map[string]time.Time{}
	for _, name := range tracked {
		p := filepath.Join(hostAgentDir, name)
		beforeHash[name] = sha256File(t, p)
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		beforeMtime[name] = st.ModTime()
	}

	stubDir := t.TempDir()
	fakePi := filepath.Join(stubDir, "fake-pi")
	script := `#!/usr/bin/env python3
import errno, json, os, sys

agent = os.environ["PI_CODING_AGENT_DIR"]
assert agent == "/tmp/pi-agent", f"unexpected PI_CODING_AGENT_DIR={agent}"

# Verify auth.json strictly filtered to target provider (openai) ONLY.
with open(os.path.join(agent, "auth.json")) as f:
    auth = json.load(f)
if list(auth.keys()) != ["openai"]:
    sys.exit(f"FAIL: auth.json leaked providers: {list(auth.keys())}")

# Verify symlinked models.json was dereferenced to a regular file.
models_p = os.path.join(agent, "models.json")
if os.path.islink(models_p):
    sys.exit("FAIL: staged models.json is still a symlink")
with open(models_p) as f:
    assert json.load(f) == {"custom": True}

# Writable /tmp/pi-agent inside tmpfs succeeds, while /tmp/pi-agent-ro is EROFS.
with open(os.path.join(agent, "settings.json"), "w") as f:
    f.write('{"mutated":true}\n')
with open(os.path.join(agent, "new-state.json"), "w") as f:
    f.write('{"ephemeral":true}\n')
try:
    with open("/tmp/pi-agent-ro/settings.json", "w") as f:
        f.write("bad")
    sys.exit("FAIL: /tmp/pi-agent-ro was writable")
except OSError as e:
    if e.errno != errno.EROFS:
        sys.exit(f"FAIL: expected EROFS on /tmp/pi-agent-ro, got {e}")

# Verify --ro-bind-extra file is readable and EROFS on write.
extra = ` + jsonString(extraFile) + `
with open(extra) as f:
    assert "Spec Snapshot" in f.read()
try:
    with open(extra, "a") as f:
        f.write("mut")
    sys.exit("FAIL: --ro-bind-extra was writable")
except OSError as e:
    if e.errno != errno.EROFS:
        sys.exit(f"FAIL: expected EROFS on --ro-bind-extra, got {e}")

print("STAGING_OK")
`
	if err := os.WriteFile(fakePi, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), wrapper,
		"--sandbox", "bwrap-ro",
		"--cwd", wtDir,
		"--agent-dir", hostAgentDir,
		"--ro-bind-extra", extraFile,
		"--model", "openai/gpt-6.3-astra",
		"--", "review",
	)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + rootDir,
		"PI_BIN=" + fakePi,
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("agent-dir staging test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "STAGING_OK") {
		t.Fatalf("missing STAGING_OK:\n%s", out)
	}

	// Verify ZERO host writeback: identical SHA-256 and mtime, and no new-state.json.
	for _, name := range tracked {
		p := filepath.Join(hostAgentDir, name)
		if got := sha256File(t, p); got != beforeHash[name] {
			t.Fatalf("host %s modified: hash %s != %s", name, got, beforeHash[name])
		}
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !st.ModTime().Equal(beforeMtime[name]) {
			t.Fatalf("host %s mtime changed: %v != %v", name, st.ModTime(), beforeMtime[name])
		}
	}
	if _, err := os.Stat(filepath.Join(hostAgentDir, "new-state.json")); !os.IsNotExist(err) {
		t.Fatalf("ephemeral file leaked to host agent dir: err=%v", err)
	}

	// Negative staging tests: forbidden keys, oversized config, malformed auth.json.
	for _, tc := range []struct {
		name     string
		fileName string
		content  string
	}{
		{"hooks_key", "settings.json", `{"hooks":{"pre":"id"}}`},
		{"mcpServers_nested", "settings.json", `{"nested":{"mcpServers":{"x":{}}}}`},
		{"command_key", "settings.json", `{"command":"sh"}`},
		{"shell_key", "models-store.json", `{"shell":"/bin/sh"}`},
		{"extensions_key", "models.json", `{"extensions":["evil.js"]}`},
		{"preload_key", "settings.json", `{"preload":"evil.js"}`},
		{"oversized_settings", "settings.json", `{"pad":"` + strings.Repeat("a", 262200) + `"}`},
		{"malformed_auth", "auth.json", `{not-valid-json`},
		{"oversized_auth", "auth.json", `{"openai":"` + strings.Repeat("b", 262200) + `"}`},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			badDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(badDir, tc.fileName), []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			c := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--agent-dir", badDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			c.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + rootDir, "PI_BIN=" + fakePi}
			if bOut, err := c.CombinedOutput(); err == nil {
				t.Fatalf("%s: expected fail-closed rejection, got exit 0:\n%s", tc.name, bOut)
			}
		})
	}

	// Negative tool, cwd, and --ro-bind-extra rejections.
	badSym := filepath.Join(rootDir, "extra-link.md")
	if err := os.Symlink(extraFile, badSym); err != nil {
		t.Fatal(err)
	}
	badEnv := filepath.Join(rootDir, "prod.env")
	if err := os.WriteFile(badEnv, []byte("K=V\n"), 0600); err != nil {
		t.Fatal(err)
	}
	badTokFile := filepath.Join(rootDir, "my_token_file.txt")
	if err := os.WriteFile(badTokFile, []byte("tok\n"), 0600); err != nil {
		t.Fatal(err)
	}
	badBook := filepath.Join(rootDir, "book.db")
	if err := os.WriteFile(badBook, []byte("db\n"), 0600); err != nil {
		t.Fatal(err)
	}
	badSSHDir := filepath.Join(rootDir, ".ssh")
	if err := os.MkdirAll(badSSHDir, 0700); err != nil {
		t.Fatal(err)
	}
	badSSHFile := filepath.Join(badSSHDir, "id_rsa")
	if err := os.WriteFile(badSSHFile, []byte("key\n"), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"forbid_write_tool", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--tools", "read,write", "--", "hi"}},
		{"forbid_edit_tool", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--tools", "edit", "--", "hi"}},
		{"missing_cwd", []string{"--sandbox", "bwrap-ro", "--", "hi"}},
		{"root_cwd", []string{"--sandbox", "bwrap-ro", "--cwd", "/", "--", "hi"}},
		{"home_cwd", []string{"--sandbox", "bwrap-ro", "--cwd", rootDir, "--", "hi"}},
		{"extra_dir", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--ro-bind-extra", rootDir, "--", "hi"}},
		{"extra_symlink", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--ro-bind-extra", badSym, "--", "hi"}},
		{"extra_shadow", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--ro-bind-extra", "/etc/shadow", "--", "hi"}},
		{"extra_ssh", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--ro-bind-extra", badSSHFile, "--", "hi"}},
		{"extra_env", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--ro-bind-extra", badEnv, "--", "hi"}},
		{"extra_token", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--ro-bind-extra", badTokFile, "--", "hi"}},
		{"extra_bookdb", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--ro-bind-extra", badBook, "--", "hi"}},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			c := exec.CommandContext(t.Context(), wrapper, tc.args...)
			c.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + rootDir, "PI_BIN=" + fakePi}
			if bOut, err := c.CombinedOutput(); err == nil {
				t.Fatalf("%s: expected fail-closed rejection, got exit 0:\n%s", tc.name, bOut)
			}
		})
	}
}

func TestBwrapRoReceiptSocketContextAndVerdict(t *testing.T) {
	wrapper := piCodexWrapperPath(t)
	rootDir := t.TempDir()
	wtDir, _, _, headSHA := setupRealWorktree(t, rootDir)

	// Build real df3 binary into a temp bin dir so `df3 context` and `df3 verdict`
	// execute genuine runtime.Send over DF3_RUN_RECEIPT inside the bwrap sandbox.
	binDir := t.TempDir()
	df3Bin := filepath.Join(binDir, "df3")
	v3Dir, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	buildCmd := exec.CommandContext(t.Context(), "go", "build", "-o", df3Bin, "./cmd/df3")
	buildCmd.Dir = v3Dir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build df3 helper: %v\n%s", err, out)
	}

	// Open real runtime mailbox for a critic job pinned to wtDir.
	g, j := cliJob(t, Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}, "critic")
	j.Tree = wtDir
	j.Branch = "feat-bwrap"
	j.SHA = headSHA
	j.Main = headSHA
	m, err := openMailbox(t.Context(), g.Interactive.Root, filepath.Join(g.Dir, j.ID), ticket{Job: j, Nonce: rand.Text()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.stop()

	stubDir := t.TempDir()
	fakePi := filepath.Join(stubDir, "fake-pi")
	piScript := `#!/usr/bin/env bash
set -euo pipefail
ctx="$(df3 context --run "${DF3_RUN_ID}")"
printf '%s\n' "${ctx}" | grep -q "\"ID\": \"${DF3_RUN_ID}\""
df3 verdict --run "${DF3_RUN_ID}" --verdict APPROVE
echo "RECEIPT_OK"
`
	if err := os.WriteFile(fakePi, []byte(piScript), 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), wrapper,
		"--sandbox", "bwrap-ro",
		"--cwd", wtDir,
		"--model", "openai/gpt-6.3-astra",
		"--", "review",
	)
	cmd.Env = []string{
		"PATH=" + binDir + ":/usr/bin:/bin",
		"HOME=" + rootDir,
		"PI_BIN=" + fakePi,
		"DF3_RUN_ID=" + j.ID,
		"DF3_RUN_RECEIPT=" + m.Addr().String(),
		"DF3_RUN_PROOF=" + m.key,
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bwrap-ro receipt exchange failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "RECEIPT_OK") {
		t.Fatalf("missing RECEIPT_OK:\n%s", out)
	}
	select {
	case res := <-m.accepted:
		if res.ID != j.ID || res.Verdict != "APPROVE" {
			t.Fatalf("unexpected receipt result: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for accepted verdict receipt")
	}

	// Negative: wrong DF3_RUN_PROOF and wrong DF3_RUN_ID MUST fail closed!
	m2, err := openMailbox(t.Context(), g.Interactive.Root, filepath.Join(g.Dir, j.ID+"-neg"), ticket{Job: j, Nonce: rand.Text()})
	if err != nil {
		t.Fatal(err)
	}
	defer m2.stop()

	for _, tc := range []struct {
		name  string
		runID string
		proof string
	}{
		{"wrong_proof", j.ID, "tampered-proof-key"},
		{"wrong_run_id", "df3-wrong-id", m2.key},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			c.Env = []string{
				"PATH=" + binDir + ":/usr/bin:/bin",
				"HOME=" + rootDir,
				"PI_BIN=" + fakePi,
				"DF3_RUN_ID=" + tc.runID,
				"DF3_RUN_RECEIPT=" + m2.Addr().String(),
				"DF3_RUN_PROOF=" + tc.proof,
			}
			if bOut, err := c.CombinedOutput(); err == nil {
				t.Fatalf("%s: expected receipt auth rejection, got exit 0:\n%s", tc.name, bOut)
			}
			select {
			case res := <-m2.accepted:
				t.Fatalf("%s: mailbox accepted unauthorized verdict: %+v", tc.name, res)
			default:
			}
		})
	}
}

func TestBwrapRoTempCleanupOnExitAndSIGTERM(t *testing.T) {
	wrapper := piCodexWrapperPath(t)
	rootDir := t.TempDir()
	wtDir, _, _, _ := setupRealWorktree(t, rootDir)

	stageParent := t.TempDir()
	stubDir := t.TempDir()

	// 1. Normal exit cleanup.
	fastPi := filepath.Join(stubDir, "fast-pi")
	if err := os.WriteFile(fastPi, []byte("#!/usr/bin/env bash\necho DONE\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), wrapper,
		"--sandbox", "bwrap-ro",
		"--cwd", wtDir,
		"--model", "openai/gpt-6.3-astra",
		"--", "hi",
	)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + rootDir,
		"TMPDIR=" + stageParent,
		"PI_BIN=" + fastPi,
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("normal exit test failed: %v\n%s", err, out)
	}
	leftovers, err := filepath.Glob(filepath.Join(stageParent, "pi-codex-stage.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("staging dirs left behind after normal exit: %v", leftovers)
	}

	// 2. SIGTERM cleanup.
	slowPi := filepath.Join(stubDir, "slow-pi")
	if err := os.WriteFile(slowPi, []byte("#!/usr/bin/env bash\nsleep 30\n"), 0755); err != nil {
		t.Fatal(err)
	}
	sigCmd := exec.CommandContext(t.Context(), wrapper,
		"--sandbox", "bwrap-ro",
		"--cwd", wtDir,
		"--model", "openai/gpt-6.3-astra",
		"--", "hi",
	)
	sigCmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + rootDir,
		"TMPDIR=" + stageParent,
		"PI_BIN=" + slowPi,
	}
	if err := sigCmd.Start(); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	foundStage := false
	for time.Now().Before(deadline) {
		matches, _ := filepath.Glob(filepath.Join(stageParent, "pi-codex-stage.*"))
		if len(matches) > 0 {
			foundStage = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !foundStage {
		_ = sigCmd.Process.Kill()
		_ = sigCmd.Wait()
		t.Fatal("never observed ephemeral staging dir before SIGTERM")
	}

	if err := sigCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("failed to send SIGTERM: %v", err)
	}
	_ = sigCmd.Wait()

	leftovers, err = filepath.Glob(filepath.Join(stageParent, "pi-codex-stage.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("staging dirs left behind after SIGTERM: %v", leftovers)
	}
}

func TestBwrapRoMissingBwrapFailClosedAndInteractiveFlag(t *testing.T) {
	wrapper := piCodexWrapperPath(t)
	rootDir := t.TempDir()
	wtDir, _, _, _ := setupRealWorktree(t, rootDir)

	stubDir := t.TempDir()
	echoPi := filepath.Join(stubDir, "echo-pi")
	if err := os.WriteFile(echoPi, []byte("#!/usr/bin/env bash\nprintf 'ARG=%s\\n' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// 1. Missing bwrap MUST fail closed (both via BWRAP_BIN and via bwrap-less PATH).
	emptyBin := t.TempDir()
	// Provide basic coreutils symlinks except bwrap so bash reaches resolve_bwrap cleanly.
	for _, tool := range []string{"bash", "realpath", "basename", "dirname", "mktemp", "chmod", "rm"} {
		if p, err := exec.LookPath(tool); err == nil {
			_ = os.Symlink(p, filepath.Join(emptyBin, tool))
		}
	}
	noBwrapCmd := exec.CommandContext(t.Context(), wrapper,
		"--sandbox", "bwrap-ro",
		"--cwd", wtDir,
		"--model", "openai/gpt-6.3-astra",
		"--", "hi",
	)
	noBwrapCmd.Env = []string{
		"PATH=" + emptyBin,
		"HOME=" + rootDir,
		"PI_BIN=" + echoPi,
	}
	if out, err := noBwrapCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "bwrap") {
		t.Fatalf("expected missing bwrap fail-closed error, got err=%v out=%s", err, out)
	}

	// 2. --interactive omits --print and --mode in launched pi argv inside bwrap-ro.
	interCmd := exec.CommandContext(t.Context(), wrapper,
		"--sandbox", "bwrap-ro",
		"--interactive",
		"--cwd", wtDir,
		"--model", "openai/gpt-6.3-astra",
		"--tools", "read,grep,find,ls,bash",
		"--", "review interactively",
	)
	interCmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + rootDir,
		"PI_BIN=" + echoPi,
	}
	interOut, err := interCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bwrap-ro --interactive failed: %v\n%s", err, interOut)
	}
	interLines := strings.Split(strings.TrimSpace(string(interOut)), "\n")
	for _, want := range []string{
		"ARG=--no-session",
		"ARG=--model",
		"ARG=openai/gpt-6.3-astra",
		"ARG=--tools",
		"ARG=read,grep,find,ls,bash",
		"ARG=review interactively",
	} {
		if !slices.Contains(interLines, want) {
			t.Errorf("--interactive pi argv missing %q:\n%s", want, interOut)
		}
	}
	for _, forbidden := range []string{"ARG=--print", "ARG=--mode"} {
		if slices.Contains(interLines, forbidden) {
			t.Errorf("--interactive pi argv must omit %q:\n%s", forbidden, interOut)
		}
	}

	// 3. Without --interactive, --print and --mode remain present.
	printCmd := exec.CommandContext(t.Context(), wrapper,
		"--sandbox", "bwrap-ro",
		"--cwd", wtDir,
		"--model", "openai/gpt-6.3-astra",
		"--", "review batch",
	)
	printCmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + rootDir,
		"PI_BIN=" + echoPi,
	}
	printOut, err := printCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bwrap-ro non-interactive failed: %v\n%s", err, printOut)
	}
	printLines := strings.Split(strings.TrimSpace(string(printOut)), "\n")
	if !slices.Contains(printLines, "ARG=--print") || !slices.Contains(printLines, "ARG=--mode") {
		t.Fatalf("non-interactive pi argv must keep --print and --mode:\n%s", printOut)
	}
}

func TestBwrapRoSymlinkedNodePiAndProductionChain(t *testing.T) {
	wrapper := piCodexWrapperPath(t)
	rootDir := t.TempDir()
	wtDir, _, _, _ := setupRealWorktree(t, rootDir)

	// 1. Fake Node ESM package with relative imports behind a multi-hop symlink chain:
	//    <stub>/local-bin/pi -> <stub>/npm-global/bin/pi -> ../lib/node_modules/@fake-scope/pi-agent/dist/cli.mjs
	stubRoot := t.TempDir()
	stubRoot, err := filepath.EvalSymlinks(stubRoot)
	if err != nil {
		t.Fatal(err)
	}
	pkgDist := filepath.Join(stubRoot, "npm-global", "lib", "node_modules", "@fake-scope", "pi-agent", "dist")
	if err := os.MkdirAll(pkgDist, 0755); err != nil {
		t.Fatal(err)
	}
	helperJS := filepath.Join(pkgDist, "helper.mjs")
	if err := os.WriteFile(helperJS, []byte("export const MARKER = 'FAKE_PI_MODULE_OK';\n"), 0644); err != nil {
		t.Fatal(err)
	}
	npmBinDir := filepath.Join(stubRoot, "npm-global", "bin")
	if err := os.MkdirAll(npmBinDir, 0755); err != nil {
		t.Fatal(err)
	}
	npmBinPi := filepath.Join(npmBinDir, "pi")
	if err := os.Symlink("../lib/node_modules/@fake-scope/pi-agent/dist/cli.mjs", npmBinPi); err != nil {
		t.Fatal(err)
	}
	localBinDir := filepath.Join(stubRoot, "local-bin")
	if err := os.MkdirAll(localBinDir, 0755); err != nil {
		t.Fatal(err)
	}
	localBinPi := filepath.Join(localBinDir, "pi")
	if err := os.Symlink(npmBinPi, localBinPi); err != nil {
		t.Fatal(err)
	}
	cliJS := filepath.Join(pkgDist, "cli.mjs")
	cliSrc := `#!/usr/bin/env node
import fs from 'node:fs';
import { MARKER } from './helper.mjs';
const linkPath = ` + jsonString(localBinPi) + `;
const expectedReal = ` + jsonString(cliJS) + `;
if (!fs.lstatSync(linkPath).isSymbolicLink()) {
  console.error('FAIL: link path was flattened to non-symlink:', linkPath);
  process.exit(1);
}
if (fs.realpathSync(linkPath) !== expectedReal) {
  console.error('FAIL: link realpath mismatch:', fs.realpathSync(linkPath));
  process.exit(1);
}
console.log(MARKER);
`
	if err := os.WriteFile(cliJS, []byte(cliSrc), 0755); err != nil {
		t.Fatal(err)
	}

	// Subtest 1a: PI_BIN points to the outer symlink.
	t.Run("fake_node_pi_bin_symlink", func(t *testing.T) {
		c := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		c.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + localBinPi,
		}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("symlinked Node PI_BIN failed inside bwrap-ro: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "FAKE_PI_MODULE_OK") {
			t.Fatalf("missing FAKE_PI_MODULE_OK:\n%s", out)
		}
	})

	// Subtest 1b: PI_BIN unset, resolved via PATH pointing to outer symlink.
	t.Run("fake_node_path_symlink", func(t *testing.T) {
		c := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		c.Env = []string{
			"PATH=" + localBinDir + ":/usr/bin:/bin",
			"HOME=" + rootDir,
		}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("symlinked Node PATH pi failed inside bwrap-ro: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "FAKE_PI_MODULE_OK") {
			t.Fatalf("missing FAKE_PI_MODULE_OK:\n%s", out)
		}
	})

	// 2. Regression coverage for the actual host /usr/local/bin/pi symlink chain.
	t.Run("production_usr_local_bin_pi_chain", func(t *testing.T) {
		const prodPi = "/usr/local/bin/pi"
		realPi, err := filepath.EvalSymlinks(prodPi)
		if err != nil {
			t.Fatalf("expected production %s to exist and resolve: %v", prodPi, err)
		}
		// Dry-run must invoke the resolved canonical realpath, not the dangling symlink.
		dry := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--dry-run",
			"--cwd", wtDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		dry.Env = []string{
			"PATH=/usr/local/bin:/usr/bin:/bin",
			"HOME=" + rootDir,
		}
		dryOut, err := dry.CombinedOutput()
		if err != nil {
			t.Fatalf("dry-run with %s failed: %v\n%s", prodPi, err, dryOut)
		}
		if !strings.Contains(string(dryOut), realPi) {
			t.Fatalf("dry-run argv missing canonical realpath %s:\n%s", realPi, dryOut)
		}

		// Live execution with --offline and empty agent-dir must launch Node & pi cleanly
		// inside bwrap-ro (reaching pi's own "No API key" error, never ENOENT / ERR_MODULE_NOT_FOUND).
		live := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--offline",
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		live.Env = []string{
			"PATH=/usr/local/bin:/usr/bin:/bin",
			"HOME=" + rootDir,
		}
		liveOut, _ := live.CombinedOutput()
		outStr := string(liveOut)
		for _, broken := range []string{"ENOENT", "No such file or directory", "ERR_MODULE_NOT_FOUND", "not found"} {
			if strings.Contains(outStr, broken) {
				t.Fatalf("production %s failed to start inside bwrap-ro (%s):\n%s", prodPi, broken, outStr)
			}
		}
		if !strings.Contains(outStr, "No API key") {
			t.Fatalf("expected production %s to start and report missing API key in clean sandbox, got:\n%s", prodPi, outStr)
		}
	})
}

func TestBwrapRoSpecCriticSnapshotMountsAnd5BSeparation(t *testing.T) {
	wrapper := piCodexWrapperPath(t)
	rootDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wtDir, _, _, headSHA := setupRealWorktree(t, rootDir)

	// Create real spec-reviews store snapshots + private unmounted files under rootDir.
	stateDir := filepath.Join(rootDir, ".local", "state", "df3-live")
	roundDir := filepath.Join(stateDir, "spec-reviews", "darkfactory", "SR-5A", "round-1")
	if err := os.MkdirAll(roundDir, 0700); err != nil {
		t.Fatal(err)
	}
	specSnap := filepath.Join(roundDir, "spec.snapshot")
	planSnap := filepath.Join(roundDir, "plan.snapshot")
	unmountedReport := filepath.Join(roundDir, "report.json")
	unmountedBook := filepath.Join(stateDir, "book.db")
	const specBody = "# Approved Wave 1 Spec\nREQ-5A-SNAPSHOT: must be readable under bwrap-ro\n"
	const planBody = "{\"plan_id\":\"w1-03\",\"tickets\":[\"W1-03-roles-sandbox\"]}\n"
	if err := os.WriteFile(specSnap, []byte(specBody), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planSnap, []byte(planBody), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unmountedReport, []byte(`{"status":"pass"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unmountedBook, []byte("private-book-db\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Build real df3 binary into a temp bin dir for genuine df3 context / df3 verdict over DF3_RUN_RECEIPT.
	binDir := t.TempDir()
	df3Bin := filepath.Join(binDir, "df3")
	v3Dir, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	buildCmd := exec.CommandContext(t.Context(), "go", "build", "-o", df3Bin, "./cmd/df3")
	buildCmd.Dir = v3Dir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build df3 helper: %v\n%s", err, out)
	}

	codexSeat := Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}

	// Subtest 1: 5A spec_critic reads mounted snapshots cleanly under real bwrap-ro,
	// writes to worktree and snapshots fail with EROFS, unmounted private files return ENOENT.
	t.Run("spec_critic_reads_mounted_snapshots_and_blocks_writes", func(t *testing.T) {
		g, j := cliJob(t, codexSeat, "spec_critic")
		j.Tree = wtDir
		j.Branch = "feat-bwrap"
		j.SHA = headSHA
		j.Main = headSHA
		j.Effort = "high"
		j.Profile = book.ProfileFeature
		j.Feedback = "must-be-stripped-5a"
		j.SpecSnapshotPath = specSnap
		j.PlanSnapshotPath = planSnap
		j.TaskDoD = "Prove 5A reads mounted snapshots under real bwrap-ro"
		j.WorkerEvidence = "go test -race -tags=bwrap ./internal/runtime/..."
		g.Interactive.CodexBackend = CodexBackendPi
		g.Interactive.PiCodexBin = wrapper

		l, err := newLaunch(j, *g.Interactive)
		if err != nil {
			t.Fatalf("newLaunch(spec_critic) failed: %v", err)
		}
		if l.Mode != CodexModePi || l.Argv[0] != wrapper {
			t.Fatalf("expected pi-codex wrapper launch, got mode=%q argv=%v", l.Mode, l.Argv)
		}

		m, err := openMailbox(t.Context(), g.Interactive.Root, filepath.Join(g.Dir, j.ID), ticket{Job: j, Nonce: rand.Text()})
		if err != nil {
			t.Fatal(err)
		}
		defer m.stop()

		stubDir := t.TempDir()
		fakePi := filepath.Join(stubDir, "fake-pi-5a")
		script := `#!/usr/bin/env python3
import errno, json, os, subprocess, sys

wt = ` + jsonString(wtDir) + `
want_spec = ` + jsonString(specSnap) + `
want_plan = ` + jsonString(planSnap) + `
want_spec_body = ` + jsonString(specBody) + `
want_plan_body = ` + jsonString(planBody) + `
unmounted_report = ` + jsonString(unmountedReport) + `
unmounted_book = ` + jsonString(unmountedBook) + `
run_id = os.environ["DF3_RUN_ID"]

# 1. Fetch context over real DF3_RUN_RECEIPT and verify 5A fields + sanitization.
ctx_raw = subprocess.check_output(["df3", "context", "--run", run_id], text=True)
ctx = json.loads(ctx_raw)
if ctx.get("Role") != "spec_critic":
    sys.exit(f"FAIL: expected Role=spec_critic, got {ctx.get('Role')!r}")
if ctx.get("SpecSnapshotPath") != want_spec or ctx.get("PlanSnapshotPath") != want_plan:
    sys.exit(f"FAIL: snapshot paths mismatch: {ctx.get('SpecSnapshotPath')!r}, {ctx.get('PlanSnapshotPath')!r}")
if ctx.get("TaskDoD") != ` + jsonString(j.TaskDoD) + ` or ctx.get("WorkerEvidence") != ` + jsonString(j.WorkerEvidence) + `:
    sys.exit(f"FAIL: TaskDoD/WorkerEvidence mismatch: {ctx.get('TaskDoD')!r}, {ctx.get('WorkerEvidence')!r}")
if ctx.get("Feedback") not in ("", None) or ctx.get("CodexBackend") not in ("", None):
    sys.exit(f"FAIL: leaked sanitized fields: Feedback={ctx.get('Feedback')!r} CodexBackend={ctx.get('CodexBackend')!r}")

# 2. Read mounted snapshots cleanly.
with open(want_spec) as f:
    got_spec = f.read()
if got_spec != want_spec_body:
    sys.exit(f"FAIL: spec snapshot content mismatch: {got_spec!r}")
with open(want_plan) as f:
    got_plan = f.read()
if got_plan != want_plan_body:
    sys.exit(f"FAIL: plan snapshot content mismatch: {got_plan!r}")

# 3. Writes to worktree and both mounted snapshots MUST fail with EROFS.
for ro_target in [os.path.join(wt, "wt-write-probe.txt"), want_spec, want_plan]:
    try:
        with open(ro_target, "a") as f:
            f.write("mutated")
        sys.exit(f"FAIL: write succeeded unexpectedly on {ro_target}")
    except OSError as e:
        if e.errno != errno.EROFS:
            sys.exit(f"FAIL: expected EROFS on {ro_target}, got {e.errno} ({e})")

# 4. Unmounted sibling report.json and book.db MUST return ENOENT.
for hidden in [unmounted_report, unmounted_book]:
    try:
        os.stat(hidden)
        sys.exit(f"FAIL: unmounted private path visible inside 5A sandbox: {hidden}")
    except FileNotFoundError:
        pass

# 5. Submit verdict over real DF3_RUN_RECEIPT.
subprocess.check_call(["df3", "verdict", "--run", run_id, "--verdict", "APPROVE"])
print("BWRAP_5A_SNAPSHOTS_OK")
`
		if err := os.WriteFile(fakePi, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}

		cmd := exec.CommandContext(t.Context(), l.Argv[0], l.Argv[1:]...)
		cmd.Env = []string{
			"PATH=" + binDir + ":/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + fakePi,
			"DF3_RUN_ID=" + j.ID,
			"DF3_RUN_RECEIPT=" + m.Addr().String(),
			"DF3_RUN_PROOF=" + m.key,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("5A bwrap-ro snapshot test failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "BWRAP_5A_SNAPSHOTS_OK") {
			t.Fatalf("missing BWRAP_5A_SNAPSHOTS_OK:\n%s", out)
		}
		select {
		case res := <-m.accepted:
			if res.ID != j.ID || res.Verdict != "APPROVE" {
				t.Fatalf("unexpected 5A receipt result: %+v", res)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for 5A accepted verdict")
		}
	})

	// Subtest 2: 5B critic NEVER mounts or receives 5A snapshots inside real bwrap-ro.
	t.Run("critic_5b_never_mounts_or_receives_5a_snapshots", func(t *testing.T) {
		g, j := cliJob(t, codexSeat, "critic")
		j.Tree = wtDir
		j.Branch = "feat-bwrap"
		j.SHA = headSHA
		j.Main = headSHA
		j.Effort = "high"
		j.Profile = book.ProfileFeature
		j.SpecSnapshotPath = specSnap
		j.PlanSnapshotPath = planSnap
		j.TaskDoD = "5A-only DoD"
		j.WorkerEvidence = "5A-only evidence"
		g.Interactive.CodexBackend = CodexBackendPi
		g.Interactive.PiCodexBin = wrapper

		l, err := newLaunch(j, *g.Interactive)
		if err != nil {
			t.Fatalf("newLaunch(critic) failed: %v", err)
		}
		if slices.Contains(l.Argv, "--ro-bind-extra") {
			t.Fatalf("5B critic argv must not contain --ro-bind-extra: %v", l.Argv)
		}

		m, err := openMailbox(t.Context(), g.Interactive.Root, filepath.Join(g.Dir, j.ID), ticket{Job: j, Nonce: rand.Text()})
		if err != nil {
			t.Fatal(err)
		}
		defer m.stop()

		stubDir := t.TempDir()
		fakePi := filepath.Join(stubDir, "fake-pi-5b")
		script := `#!/usr/bin/env python3
import json, os, subprocess, sys

spec_p = ` + jsonString(specSnap) + `
plan_p = ` + jsonString(planSnap) + `
run_id = os.environ["DF3_RUN_ID"]

ctx = json.loads(subprocess.check_output(["df3", "context", "--run", run_id], text=True))
for field in ("SpecSnapshotPath", "PlanSnapshotPath", "TaskDoD", "WorkerEvidence"):
    if ctx.get(field) not in ("", None):
        sys.exit(f"FAIL: 5B context leaked {field}={ctx.get(field)!r}")

for hidden in (spec_p, plan_p):
    try:
        os.stat(hidden)
        sys.exit(f"FAIL: 5A snapshot visible inside 5B sandbox: {hidden}")
    except FileNotFoundError:
        pass

subprocess.check_call(["df3", "verdict", "--run", run_id, "--verdict", "APPROVE"])
print("BWRAP_5B_ISOLATED_OK")
`
		if err := os.WriteFile(fakePi, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}

		cmd := exec.CommandContext(t.Context(), l.Argv[0], l.Argv[1:]...)
		cmd.Env = []string{
			"PATH=" + binDir + ":/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + fakePi,
			"DF3_RUN_ID=" + j.ID,
			"DF3_RUN_RECEIPT=" + m.Addr().String(),
			"DF3_RUN_PROOF=" + m.key,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("5B bwrap-ro isolation test failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "BWRAP_5B_ISOLATED_OK") {
			t.Fatalf("missing BWRAP_5B_ISOLATED_OK:\n%s", out)
		}
		select {
		case res := <-m.accepted:
			if res.ID != j.ID || res.Verdict != "APPROVE" {
				t.Fatalf("unexpected 5B receipt result: %+v", res)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for 5B accepted verdict")
		}
	})
}

func TestBwrapRoHardeningAuthRefreshStripTrustSeedAndGoModCache(t *testing.T) {
	wrapper := piCodexWrapperPath(t)
	rootDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wtDir, _, _, _ := setupRealWorktree(t, rootDir)

	// 1. OAuth refresh/refresh_token recursive stripping + trust.json (0600) seeding with --agent-dir.
	t.Run("auth_refresh_strip_and_trust_seed_with_agent_dir", func(t *testing.T) {
		hostAgentDir := filepath.Join(rootDir, "oauth-agent")
		if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
			t.Fatal(err)
		}
		accessTokKey := "access" + "_token"
		refreshTokKey := "refresh" + "_token"
		authObj := map[string]any{
			"openai": map[string]any{
				"type":        "oauth",
				"access":      "acc-val",
				accessTokKey:  "acc-tok-val",
				"expires":     1999999999,
				"accountId":   "acct-123",
				"refresh":     "must-strip-top-refresh",
				refreshTokKey: "must-strip-top-refresh-val",
				"nested": map[string]any{
					"keep":        "yes",
					"refresh":     "must-strip-nested-refresh",
					refreshTokKey: "must-strip-nested-refresh-val",
					"items": []any{
						map[string]any{"refresh": "must-strip-list-refresh", refreshTokKey: "must-strip-list-rt", "ok": 1},
					},
				},
			},
			"anthropic": map[string]any{
				refreshTokKey: "other-provider-rt",
			},
		}
		authPayload, err := json.MarshalIndent(authObj, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		authPath := filepath.Join(hostAgentDir, "auth.json")
		if err := os.WriteFile(authPath, authPayload, 0600); err != nil {
			t.Fatal(err)
		}
		beforeHash := sha256File(t, authPath)

		stubDir := t.TempDir()
		fakePi := filepath.Join(stubDir, "fake-pi-oauth")
		script := `#!/usr/bin/env python3
import json, os, stat, sys

wt = ` + jsonString(wtDir) + `
agent = os.environ["PI_CODING_AGENT_DIR"]

# Verify auth.json stripped refresh/refresh_token recursively while preserving access/expires/accountId/type.
with open(os.path.join(agent, "auth.json")) as f:
    auth = json.load(f)
if list(auth.keys()) != ["openai"]:
    sys.exit(f"FAIL: unexpected providers: {list(auth.keys())}")
oa = auth["openai"]
for k, want in [("type", "oauth"), ("access", "acc-val"), ("access_token", "acc-tok-val"), ("expires", 1999999999), ("accountId", "acct-123")]:
    if oa.get(k) != want:
        sys.exit(f"FAIL: preserved key {k}={oa.get(k)!r}, want {want!r}")
def assert_no_refresh(obj):
    if isinstance(obj, dict):
        for k, v in obj.items():
            if k.lower() in ("refresh", "refresh_token"):
                sys.exit(f"FAIL: leaked refresh key {k!r}")
            assert_no_refresh(v)
    elif isinstance(obj, list):
        for item in obj:
            assert_no_refresh(item)
assert_no_refresh(auth)
if oa["nested"].get("keep") != "yes" or oa["nested"]["items"] != [{"ok": 1}]:
    sys.exit(f"FAIL: nested non-refresh keys corrupted: {oa['nested']!r}")

# Verify trust.json seeded in both /tmp/pi-agent-ro and /tmp/pi-agent with mode 0600 and {CWD_REAL: False}.
for p in ("/tmp/pi-agent-ro/trust.json", os.path.join(agent, "trust.json")):
    st = os.stat(p)
    if stat.S_IMODE(st.st_mode) != 0o600:
        sys.exit(f"FAIL: {p} mode={oct(stat.S_IMODE(st.st_mode))}, want 0o600")
    with open(p) as f:
        trust = json.load(f)
    if trust != {wt: False}:
        sys.exit(f"FAIL: {p} content={trust!r}, want {{{wt!r}: False}}")

print("AUTH_TRUST_OK")
`
		if err := os.WriteFile(fakePi, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--agent-dir", hostAgentDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + fakePi,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("oauth/trust bwrap-ro test failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "AUTH_TRUST_OK") {
			t.Fatalf("missing AUTH_TRUST_OK:\n%s", out)
		}
		if got := sha256File(t, authPath); got != beforeHash {
			t.Fatalf("host auth.json was modified: %s != %s", got, beforeHash)
		}
	})

	// 2. trust.json (0600) is still seeded even when no host agent-dir exists.
	t.Run("trust_seed_without_agent_dir", func(t *testing.T) {
		stubDir := t.TempDir()
		fakePi := filepath.Join(stubDir, "fake-pi-trust-only")
		script := `#!/usr/bin/env python3
import json, os, stat, sys
wt = ` + jsonString(wtDir) + `
p = os.path.join(os.environ["PI_CODING_AGENT_DIR"], "trust.json")
st = os.stat(p)
if stat.S_IMODE(st.st_mode) != 0o600:
    sys.exit(f"FAIL: mode={oct(stat.S_IMODE(st.st_mode))}")
with open(p) as f:
    if json.load(f) != {wt: False}:
        sys.exit("FAIL: unexpected trust.json content")
print("TRUST_ONLY_OK")
`
		if err := os.WriteFile(fakePi, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + fakePi,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("trust-only bwrap-ro test failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "TRUST_ONLY_OK") {
			t.Fatalf("missing TRUST_ONLY_OK:\n%s", out)
		}
	})

	// 3. GOMODCACHE RO mount via GOMODCACHE env, via `go env GOMODCACHE` fallback, and refusal of / and HOME_REAL.
	t.Run("gomodcache_env_ro_mount_and_goproxy_off", func(t *testing.T) {
		modCache := filepath.Join(rootDir, "custom-modcache")
		modFile := filepath.Join(modCache, "cache", "download", "example.mod")
		if err := os.MkdirAll(filepath.Dir(modFile), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(modFile, []byte("module example.com/demo\n"), 0644); err != nil {
			t.Fatal(err)
		}
		stubDir := t.TempDir()
		fakePi := filepath.Join(stubDir, "fake-pi-modcache")
		script := `#!/usr/bin/env python3
import errno, os, sys

if os.environ.get("GOMODCACHE") != "/tmp/go-modcache":
    sys.exit(f"FAIL: GOMODCACHE={os.environ.get('GOMODCACHE')!r}")
if os.environ.get("GOPROXY") != "off":
    sys.exit(f"FAIL: GOPROXY={os.environ.get('GOPROXY')!r}")
with open("/tmp/go-modcache/cache/download/example.mod") as f:
    if "example.com/demo" not in f.read():
        sys.exit("FAIL: modcache file content mismatch")
try:
    with open("/tmp/go-modcache/write-probe", "w") as f:
        f.write("mut")
    sys.exit("FAIL: /tmp/go-modcache was writable")
except OSError as e:
    if e.errno != errno.EROFS:
        sys.exit(f"FAIL: expected EROFS on /tmp/go-modcache, got {e}")
print("GOMODCACHE_ENV_OK")
`
		if err := os.WriteFile(fakePi, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + rootDir,
			"GOMODCACHE=" + modCache,
			"PI_BIN=" + fakePi,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("GOMODCACHE env test failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "GOMODCACHE_ENV_OK") {
			t.Fatalf("missing GOMODCACHE_ENV_OK:\n%s", out)
		}
	})

	t.Run("gomodcache_from_go_env_fallback", func(t *testing.T) {
		modCache := filepath.Join(rootDir, "go-env-modcache")
		if err := os.MkdirAll(modCache, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modCache, "marker.txt"), []byte("FROM_GO_ENV\n"), 0644); err != nil {
			t.Fatal(err)
		}
		fakeBinDir := t.TempDir()
		fakeGo := filepath.Join(fakeBinDir, "go")
		if err := os.WriteFile(fakeGo, []byte("#!/usr/bin/env bash\nif [ \"$1\" = \"env\" ] && [ \"$2\" = \"GOMODCACHE\" ]; then printf '%s\\n' "+jsonString(modCache)+"; exit 0; fi\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
		fakePi := filepath.Join(fakeBinDir, "fake-pi-goenv")
		script := `#!/usr/bin/env python3
import errno, os, sys
if os.environ.get("GOMODCACHE") != "/tmp/go-modcache" or os.environ.get("GOPROXY") != "off":
    sys.exit("FAIL: missing GOMODCACHE/GOPROXY env")
with open("/tmp/go-modcache/marker.txt") as f:
    if f.read().strip() != "FROM_GO_ENV":
        sys.exit("FAIL: marker mismatch")
try:
    with open("/tmp/go-modcache/ro-probe", "w") as f:
        f.write("x")
    sys.exit("FAIL: writable /tmp/go-modcache")
except OSError as e:
    if e.errno != errno.EROFS:
        sys.exit(f"FAIL: expected EROFS, got {e}")
print("GOMODCACHE_GOENV_OK")
`
		if err := os.WriteFile(fakePi, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=" + fakeBinDir + ":/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + fakePi,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go env GOMODCACHE fallback test failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "GOMODCACHE_GOENV_OK") {
			t.Fatalf("missing GOMODCACHE_GOENV_OK:\n%s", out)
		}
	})

	t.Run("gomodcache_refuses_root_and_home", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(rootDir, "home-private-marker.txt"), []byte("private\n"), 0600); err != nil {
			t.Fatal(err)
		}
		stubDir := t.TempDir()
		fakePi := filepath.Join(stubDir, "fake-pi-unsafe-modcache")
		script := `#!/usr/bin/env python3
import os, sys
for forbidden in ("/tmp/go-modcache/etc", "/tmp/go-modcache/home-private-marker.txt"):
    if os.path.exists(forbidden):
        sys.exit(f"FAIL: unsafe GOMODCACHE mounted: {forbidden}")
print("UNSAFE_GOMODCACHE_BLOCKED_OK")
`
		if err := os.WriteFile(fakePi, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		for _, unsafeVal := range []string{"/", rootDir} {
			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			cmd.Env = []string{
				"PATH=/usr/bin:/bin",
				"HOME=" + rootDir,
				"GOMODCACHE=" + unsafeVal,
				"PI_BIN=" + fakePi,
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("unsafe GOMODCACHE=%q test failed: %v\n%s", unsafeVal, err, out)
			}
			if !strings.Contains(string(out), "UNSAFE_GOMODCACHE_BLOCKED_OK") {
				t.Fatalf("unsafe GOMODCACHE=%q missing marker:\n%s", unsafeVal, out)
			}
		}
	})
}

func TestBwrapRoRwBindOutValidationAndIsolation(t *testing.T) {
	wrapper := piCodexWrapperPath(t)
	fakeHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fakeHome, 0700); err != nil {
		t.Fatal(err)
	}
	wtDir, wtGitDir, commonDir, _ := setupRealWorktree(t, fakeHome)

	// Private host file under fakeHome that must stay invisible.
	if err := os.MkdirAll(filepath.Join(fakeHome, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".ssh", "id_ed25519"), []byte("ssh-fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Valid 0700 Stage 3 output directory outside repo and fakeHome.
	stageParent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(stageParent, "stage-out")
	if err := os.MkdirAll(outDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outDir, 0700); err != nil {
		t.Fatal(err)
	}
	verdictPath := filepath.Join(outDir, "verdict.json")

	// 1. Positive test: --rw-bind-out allows writing verdict.json inside outDir, forwards
	//    DF3_SPEC_REVIEW_OUT + DF3_SPEC_REVIEW_CASE through --clearenv, strips unlisted vars,
	//    and keeps $CWD_REAL, worktree gitdir, and commondir strictly EROFS.
	stubDir := t.TempDir()
	fakePi := filepath.Join(stubDir, "fake-pi-rw-out")
	script := `#!/usr/bin/env python3
import errno, json, os, sys

wt = ` + jsonString(wtDir) + `
wt_git = ` + jsonString(wtGitDir) + `
common_git = ` + jsonString(commonDir) + `
fake_home = ` + jsonString(fakeHome) + `
want_out = ` + jsonString(verdictPath) + `

if os.environ.get("DF3_SPEC_REVIEW_OUT") != want_out:
    sys.exit(f"FAIL: DF3_SPEC_REVIEW_OUT={os.environ.get('DF3_SPEC_REVIEW_OUT')!r}, want {want_out!r}")
if os.environ.get("DF3_SPEC_REVIEW_CASE") != "case-stage3-test":
    sys.exit(f"FAIL: DF3_SPEC_REVIEW_CASE={os.environ.get('DF3_SPEC_REVIEW_CASE')!r}")
if "UNLISTED_STAGE3_VAR" in os.environ:
    sys.exit("FAIL: UNLISTED_STAGE3_VAR leaked through --clearenv")

# Writing inside validated 0700 outDir MUST succeed.
payload = {"status": "pass", "summary": "bwrap rw-bind-out ok"}
with open(want_out, "w") as f:
    json.dump(payload, f)

# Writing to $CWD_REAL, gitdir, and commondir MUST fail with EROFS.
for ro_probe in (
    os.path.join(wt, "write-probe.txt"),
    os.path.join(wt_git, "git-probe.txt"),
    os.path.join(common_git, "common-probe.txt"),
):
    try:
        with open(ro_probe, "w") as f:
            f.write("mutated")
        sys.exit(f"FAIL: write succeeded unexpectedly on {ro_probe}")
    except OSError as e:
        if e.errno != errno.EROFS:
            sys.exit(f"FAIL: expected EROFS on {ro_probe}, got {e.errno} ({e})")

# Host private .ssh MUST stay ENOENT.
try:
    os.stat(os.path.join(fake_home, ".ssh"))
    sys.exit("FAIL: host .ssh visible inside sandbox")
except FileNotFoundError:
    pass

print("RW_BIND_OUT_OK")
`
	if err := os.WriteFile(fakePi, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	for _, flagForm := range [][]string{
		{"--rw-bind-out", outDir},
		{"--rw-bind-out=" + outDir},
	} {
		_ = os.Remove(verdictPath)
		args := []string{
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--model", "openai/gpt-6.3-astra",
		}
		args = append(args, flagForm...)
		args = append(args, "--", "stage 3 blind review")
		cmd := exec.CommandContext(t.Context(), wrapper, args...)
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + fakeHome,
			"PI_BIN=" + fakePi,
			"DF3_SPEC_REVIEW_OUT=" + verdictPath,
			"DF3_SPEC_REVIEW_CASE=case-stage3-test",
			"UNLISTED_STAGE3_VAR=must-be-stripped",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("rw-bind-out (%v) failed: %v\n%s", flagForm, err, out)
		}
		if !strings.Contains(string(out), "RW_BIND_OUT_OK") {
			t.Fatalf("rw-bind-out (%v) missing marker:\n%s", flagForm, out)
		}
		gotBytes, err := os.ReadFile(verdictPath)
		if err != nil || !strings.Contains(string(gotBytes), "bwrap rw-bind-out ok") {
			t.Fatalf("verdict.json not written cleanly to host outDir: err=%v body=%q", err, string(gotBytes))
		}
	}

	// 2. Negative fail-closed tests: unsafe paths, overlaps, symlinks, non-0700, duplicates, wrong mode.
	noopPi := filepath.Join(stubDir, "noop-pi")
	if err := os.WriteFile(noopPi, []byte("#!/usr/bin/env bash\necho SHOULD_NOT_RUN\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// Prepare mode-0700 unsafe fixtures so every path rule is tested independently of mode checks.
	subInWt := filepath.Join(wtDir, "sub-0700")
	if err := os.MkdirAll(subInWt, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(subInWt, 0700); err != nil {
		t.Fatal(err)
	}
	wtAncestor := filepath.Dir(wtDir)
	if err := os.Chmod(wtAncestor, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wtDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wtGitDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(commonDir, 0700); err != nil {
		t.Fatal(err)
	}

	// Sensitive user dirs under fakeHome (all mode 0700).
	sensitiveHomeDirs := []string{
		".ssh",
		".config",
		filepath.Join(".config", "devin"),
		".codex",
		".pi",
		".gemini",
		".local",
		filepath.Join(".local", "share"),
		filepath.Join(".local", "share", "devin"),
	}
	for _, rel := range sensitiveHomeDirs {
		d := filepath.Join(fakeHome, rel)
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0700); err != nil {
			t.Fatal(err)
		}
	}

	// Symlink fixtures.
	directSym := filepath.Join(stageParent, "out-sym")
	if err := os.Symlink(outDir, directSym); err != nil {
		t.Fatal(err)
	}
	parentSym := filepath.Join(stageParent, "parent-sym")
	if err := os.Symlink(stageParent, parentSym); err != nil {
		t.Fatal(err)
	}
	viaParentSym := filepath.Join(parentSym, "stage-out")

	// Regular file fixture.
	regularFile := filepath.Join(stageParent, "not-a-dir")
	if err := os.WriteFile(regularFile, []byte("file\n"), 0700); err != nil {
		t.Fatal(err)
	}

	// Non-0700 directory fixtures.
	badModeDirs := map[string]os.FileMode{
		"mode_0755": 0755,
		"mode_0750": 0750,
		"mode_0711": 0711,
		"mode_0777": 0777,
		"mode_0500": 0500,
	}
	badModePaths := map[string]string{}
	for name, perm := range badModeDirs {
		d := filepath.Join(stageParent, name)
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, perm); err != nil {
			t.Fatal(err)
		}
		badModePaths[name] = d
	}

	// Parent of --ro-bind-extra file (mode 0700).
	extraParent := filepath.Join(stageParent, "extra-parent")
	if err := os.MkdirAll(extraParent, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(extraParent, 0700); err != nil {
		t.Fatal(err)
	}
	extraFile := filepath.Join(extraParent, "transcript.jsonl")
	if err := os.WriteFile(extraFile, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}

	outDir2 := filepath.Join(stageParent, "stage-out-2")
	if err := os.MkdirAll(outDir2, 0700); err != nil {
		t.Fatal(err)
	}

	negCases := []struct {
		name string
		args []string
	}{
		{"duplicate_flag", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", outDir, "--rw-bind-out", outDir2, "--", "hi"}},
		{"duplicate_eq_flag", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", outDir, "--rw-bind-out=" + outDir2, "--", "hi"}},
		{"without_bwrap_ro", []string{"--sandbox", "read-only", "--cwd", wtDir, "--rw-bind-out", outDir, "--", "hi"}},
		{"empty_path", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out=", "--", "hi"}},
		{"relative_path", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", "relative/out", "--", "hi"}},
		{"missing_dir", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", filepath.Join(stageParent, "does-not-exist"), "--", "hi"}},
		{"regular_file", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", regularFile, "--", "hi"}},
		{"direct_symlink", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", directSym, "--", "hi"}},
		{"symlink_parent", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", viaParentSym, "--", "hi"}},
		{"root_dir", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", "/", "--", "hi"}},
		{"tmp_dir", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", "/tmp", "--", "hi"}},
		{"etc_dir", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", "/etc", "--", "hi"}},
		{"usr_dir", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", "/usr", "--", "hi"}},
		{"home_dir", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", fakeHome, "--", "hi"}},
		{"cwd_exact", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", wtDir, "--", "hi"}},
		{"cwd_child", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", subInWt, "--", "hi"}},
		{"cwd_ancestor", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", wtAncestor, "--", "hi"}},
		{"gitdir_overlap", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", wtGitDir, "--", "hi"}},
		{"commondir_overlap", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", commonDir, "--", "hi"}},
		{"ro_bind_extra_ancestor", []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--ro-bind-extra", extraFile, "--rw-bind-out", extraParent, "--", "hi"}},
	}
	for _, rel := range sensitiveHomeDirs {
		negCases = append(negCases, struct {
			name string
			args []string
		}{
			name: "home_" + strings.NewReplacer("/", "_", ".", "dot_").Replace(rel),
			args: []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", filepath.Join(fakeHome, rel), "--", "hi"},
		})
	}
	for name, p := range badModePaths {
		negCases = append(negCases, struct {
			name string
			args []string
		}{
			name: name,
			args: []string{"--sandbox", "bwrap-ro", "--cwd", wtDir, "--rw-bind-out", p, "--", "hi"},
		})
	}

	for _, tc := range negCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			c := exec.CommandContext(t.Context(), wrapper, tc.args...)
			c.Env = []string{
				"PATH=/usr/bin:/bin",
				"HOME=" + fakeHome,
				"PI_BIN=" + noopPi,
			}
			out, err := c.CombinedOutput()
			if err == nil || strings.Contains(string(out), "SHOULD_NOT_RUN") {
				t.Fatalf("%s: expected fail-closed rejection, got err=%v out=%s", tc.name, err, out)
			}
		})
	}
}

func TestBwrapRoOpenAIOAuthPreRefresh(t *testing.T) {
	wrapper := piCodexWrapperPath(t)
	rootDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wtDir, _, _, _ := setupRealWorktree(t, rootDir)

	accessTokKey := "access" + "_token"
	refreshTokKey := "refresh" + "_token"
	const (
		oauthScopeStr   = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
		clientIDVal     = "client-id-fixture-001"
		oldAccessVal    = "oa-access-expired-fixture-111"
		oldRefreshVal   = "oa-refresh-expired-fixture-222"
		freshAccessVal  = "oa-access-refreshed-fixture-333"
		freshRefreshVal = "oa-refresh-refreshed-fixture-444"
		canaryBodyVal   = "canary-do-not-leak-in-stderr-999"
	)

	stubDir := t.TempDir()
	inspectPi := filepath.Join(stubDir, "fake-pi-inspect-oauth")
	inspectScript := `#!/usr/bin/env python3
import json, os, sys

if "PI_CODEX_OAUTH_TOKEN_URL" in os.environ:
    sys.exit("FAIL: PI_CODEX_OAUTH_TOKEN_URL leaked into sandbox env")
if "PI_CODEX_OAUTH_LOCK_TIMEOUT_SEC" in os.environ:
    sys.exit("FAIL: PI_CODEX_OAUTH_LOCK_TIMEOUT_SEC leaked into sandbox env")

agent = os.environ["PI_CODING_AGENT_DIR"]
auth_path = os.path.join(agent, "auth.json")
with open(auth_path, "r", encoding="utf-8") as f:
    raw = f.read()
auth = json.loads(raw)

def assert_no_refresh(obj):
    if isinstance(obj, dict):
        for k, v in obj.items():
            if isinstance(k, str) and k.lower() in ("refresh", "refresh_token"):
                sys.exit(f"FAIL: leaked refresh key {k!r} in staged auth.json")
            assert_no_refresh(v)
    elif isinstance(obj, list):
        for item in obj:
            assert_no_refresh(item)

assert_no_refresh(auth)
print("STAGED_AUTH=" + json.dumps(auth, sort_keys=True))
`
	if err := os.WriteFile(inspectPi, []byte(inspectScript), 0755); err != nil {
		t.Fatal(err)
	}

	noopPi := filepath.Join(stubDir, "noop-pi-oauth")
	if err := os.WriteFile(noopPi, []byte("#!/usr/bin/env bash\necho SHOULD_NOT_RUN\n"), 0755); err != nil {
		t.Fatal(err)
	}

	parseStagedAuth := func(t *testing.T, out []byte) map[string]any {
		t.Helper()
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "STAGED_AUTH=") {
				var parsed map[string]any
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "STAGED_AUTH=")), &parsed); err != nil {
					t.Fatalf("failed to parse STAGED_AUTH: %v\nraw=%s", err, line)
				}
				return parsed
			}
		}
		t.Fatalf("missing STAGED_AUTH marker in output:\n%s", out)
		return nil
	}

	writeAuthJSON := func(t *testing.T, path string, obj map[string]any) {
		t.Helper()
		b, err := json.MarshalIndent(obj, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}

	assertExitCode := func(t *testing.T, err error, want int, out []byte) {
		t.Helper()
		if err == nil {
			t.Fatalf("expected exit %d, got exit 0:\n%s", want, out)
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != want {
			t.Fatalf("expected exit %d, got err=%v:\n%s", want, err, out)
		}
	}

	// 1. Expired openai oauth token triggers host refresh, atomically updates host auth.json (0600,
	//    preserving other providers), and stages fresh access into bwrap-ro with refresh stripped.
	t.Run("expired_token_refreshes_host_and_stages_stripped", func(t *testing.T) {
		var hits atomic.Int32
		var formErr atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Method != http.MethodPost {
				formErr.Store("unexpected method: " + r.Method)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if !strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") {
				formErr.Store("missing Accept: application/json")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/x-www-form-urlencoded") {
				formErr.Store("missing x-www-form-urlencoded Content-Type")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := r.ParseForm(); err != nil {
				formErr.Store("ParseForm failed: " + err.Error())
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.PostForm.Get("grant_type") != refreshTokKey ||
				r.PostForm.Get("client_id") != clientIDVal ||
				r.PostForm.Get(refreshTokKey) != oldRefreshVal ||
				r.PostForm.Get("resource") != "https://api.openai.com/v1" {
				formErr.Store("unexpected form payload: " + r.PostForm.Encode())
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				accessTokKey:  freshAccessVal,
				refreshTokKey: freshRefreshVal,
				"scope":       oauthScopeStr,
				"expires_in":  3600,
			})
		}))
		defer srv.Close()

		hostAgentDir := filepath.Join(rootDir, "oauth-expired-agent")
		if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
			t.Fatal(err)
		}
		authPath := filepath.Join(hostAgentDir, "auth.json")
		writeAuthJSON(t, authPath, map[string]any{
			"openai": map[string]any{
				"type":        "oauth",
				"access":      oldAccessVal,
				"refresh":     oldRefreshVal,
				refreshTokKey: "legacy-dup-refresh-must-strip",
				"clientId":    clientIDVal,
				"expires":     time.Now().Add(-10 * time.Minute).UnixMilli(),
				"scopes":      []string{"openid"},
				"accountId":   "acct-keep-01",
			},
			"anthropic": map[string]any{
				"type": "api_key",
				"key":  "anth-keep-val",
			},
			"google": map[string]any{
				"type": "api_key",
				"key":  "goog-keep-val",
			},
		})

		beforeMs := time.Now().UnixMilli()
		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--agent-dir", hostAgentDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + inspectPi,
			"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/oauth/token",
		}
		out, err := cmd.CombinedOutput()
		afterMs := time.Now().UnixMilli()
		if err != nil {
			t.Fatalf("expired oauth refresh run failed: %v\n%s", err, out)
		}
		if v := formErr.Load(); v != nil {
			t.Fatalf("mock oauth server validation failed: %v", v)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("expected exactly 1 refresh HTTP request, got %d", got)
		}
		if strings.Contains(string(out), oldRefreshVal) || strings.Contains(string(out), freshRefreshVal) {
			t.Fatalf("refresh value leaked into sandbox output:\n%s", out)
		}

		// Verify staged auth.json inside bwrap-ro.
		staged := parseStagedAuth(t, out)
		if len(staged) != 1 {
			t.Fatalf("staged auth.json leaked extra providers: %+v", staged)
		}
		stagedOA, ok := staged["openai"].(map[string]any)
		if !ok {
			t.Fatalf("staged openai missing or non-object: %+v", staged)
		}
		if stagedOA["access"] != freshAccessVal || stagedOA["type"] != "oauth" || stagedOA["clientId"] != clientIDVal {
			t.Fatalf("staged openai fields mismatch: %+v", stagedOA)
		}
		if _, hasRef := stagedOA["refresh"]; hasRef {
			t.Fatalf("staged openai leaked refresh key: %+v", stagedOA)
		}
		if _, hasRT := stagedOA[refreshTokKey]; hasRT {
			t.Fatalf("staged openai leaked refresh_token key: %+v", stagedOA)
		}
		stagedExp, ok := stagedOA["expires"].(float64)
		wantMinExp := float64(beforeMs + 3600*1000 - 180_000 - 2000)
		wantMaxExp := float64(afterMs + 3600*1000 - 180_000 + 2000)
		if !ok || stagedExp < wantMinExp || stagedExp > wantMaxExp {
			t.Fatalf("staged expires=%v outside expected [%v, %v]", stagedOA["expires"], wantMinExp, wantMaxExp)
		}

		// Verify host auth.json updated atomically with mode 0600 and all other providers preserved.
		st, err := os.Stat(authPath)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0600 {
			t.Fatalf("host auth.json mode=%#o, want 0600", st.Mode().Perm())
		}
		rawHost, err := os.ReadFile(authPath)
		if err != nil {
			t.Fatal(err)
		}
		var hostAuth map[string]any
		if err := json.Unmarshal(rawHost, &hostAuth); err != nil {
			t.Fatalf("host auth.json invalid JSON after refresh: %v", err)
		}
		hostOA := hostAuth["openai"].(map[string]any)
		if hostOA["access"] != freshAccessVal || hostOA["refresh"] != freshRefreshVal || hostOA["clientId"] != clientIDVal || hostOA["accountId"] != "acct-keep-01" {
			t.Fatalf("host openai fields mismatch after refresh: %+v", hostOA)
		}
		hostScopes, ok := hostOA["scopes"].([]any)
		if !ok || len(hostScopes) != 6 || hostScopes[5] != "chatgpt.tokens.use.direct" {
			t.Fatalf("host openai scopes mismatch: %+v", hostOA["scopes"])
		}
		anth, ok := hostAuth["anthropic"].(map[string]any)
		if !ok || anth["key"] != "anth-keep-val" {
			t.Fatalf("host anthropic provider corrupted: %+v", hostAuth["anthropic"])
		}
		goog, ok := hostAuth["google"].(map[string]any)
		if !ok || goog["key"] != "goog-keep-val" {
			t.Fatalf("host google provider corrupted: %+v", hostAuth["google"])
		}
		lockSt, err := os.Stat(filepath.Join(hostAgentDir, ".auth.lock"))
		if err != nil {
			t.Fatalf("expected .auth.lock next to host auth.json: %v", err)
		}
		if lockSt.Mode().Perm() != 0600 {
			t.Fatalf(".auth.lock mode=%#o, want 0600", lockSt.Mode().Perm())
		}
		if _, err := os.Stat(authPath + ".lock"); !os.IsNotExist(err) {
			t.Fatalf("expected auth.json.lock to be cleaned up after refresh, got err=%v", err)
		}
		leftoverTmps, _ := filepath.Glob(filepath.Join(hostAgentDir, ".auth.json.tmp.*"))
		if len(leftoverTmps) != 0 {
			t.Fatalf("leftover auth temp files found: %v", leftoverTmps)
		}
	})

	// 2. Expiring within 5m behind a symlink resolves realpath for lock & atomic replace (symlink preserved).
	t.Run("expiring_within_5m_symlinked_auth_uses_canonical_lock_and_target", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				accessTokKey:  freshAccessVal,
				refreshTokKey: freshRefreshVal,
				"scope":       oauthScopeStr,
				"expires_in":  3600,
			})
		}))
		defer srv.Close()

		realDir := filepath.Join(rootDir, "oauth-real-dir")
		linkDir := filepath.Join(rootDir, "oauth-link-dir")
		if err := os.MkdirAll(realDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(linkDir, 0700); err != nil {
			t.Fatal(err)
		}
		realAuth := filepath.Join(realDir, "auth.json")
		linkAuth := filepath.Join(linkDir, "auth.json")
		writeAuthJSON(t, realAuth, map[string]any{
			"openai": map[string]any{
				"type":     "oauth",
				"access":   oldAccessVal,
				"refresh":  oldRefreshVal,
				"clientId": clientIDVal,
				"expires":  time.Now().Add(2 * time.Minute).UnixMilli(),
			},
		})
		if err := os.Symlink(realAuth, linkAuth); err != nil {
			t.Fatal(err)
		}

		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--agent-dir", linkDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + inspectPi,
			"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/token",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("symlinked auth refresh failed: %v\n%s", err, out)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 HTTP refresh hit, got %d", hits.Load())
		}
		lst, err := os.Lstat(linkAuth)
		if err != nil || lst.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected symlink %s to remain a symlink after refresh: err=%v mode=%v", linkAuth, err, lst)
		}
		if _, err := os.Stat(filepath.Join(realDir, ".auth.lock")); err != nil {
			t.Fatalf("expected canonical .auth.lock in %s: %v", realDir, err)
		}
		if _, err := os.Stat(filepath.Join(linkDir, ".auth.lock")); !os.IsNotExist(err) {
			t.Fatalf("unexpected .auth.lock created in symlink dir %s: err=%v", linkDir, err)
		}
		if _, err := os.Stat(realAuth + ".lock"); !os.IsNotExist(err) {
			t.Fatalf("expected canonical auth.json.lock cleaned up in %s: err=%v", realDir, err)
		}
		if _, err := os.Stat(linkAuth + ".lock"); !os.IsNotExist(err) {
			t.Fatalf("unexpected auth.json.lock in symlink dir %s: err=%v", linkDir, err)
		}
		staged := parseStagedAuth(t, out)
		if staged["openai"].(map[string]any)["access"] != freshAccessVal {
			t.Fatalf("staged access mismatch: %+v", staged)
		}
	})

	// 3. Concurrent pi-codex processes serialize on flock and double-check expires (only 1 HTTP refresh).
	t.Run("concurrent_flock_double_check_refreshes_once", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			time.Sleep(150 * time.Millisecond)
			if n > 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				accessTokKey:  freshAccessVal,
				refreshTokKey: freshRefreshVal,
				"scope":       oauthScopeStr,
				"expires_in":  3600,
			})
		}))
		defer srv.Close()

		hostAgentDir := filepath.Join(rootDir, "oauth-concurrent-agent")
		if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
			t.Fatal(err)
		}
		writeAuthJSON(t, filepath.Join(hostAgentDir, "auth.json"), map[string]any{
			"openai": map[string]any{
				"type":     "oauth",
				"access":   oldAccessVal,
				"refresh":  oldRefreshVal,
				"clientId": clientIDVal,
				"expires":  time.Now().Add(-5 * time.Minute).UnixMilli(),
			},
		})

		const workers = 3
		type procRes struct {
			out []byte
			err error
		}
		results := make([]procRes, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				c := exec.CommandContext(t.Context(), wrapper,
					"--sandbox", "bwrap-ro",
					"--cwd", wtDir,
					"--agent-dir", hostAgentDir,
					"--model", "openai/gpt-6.3-astra",
					"--", "review",
				)
				c.Env = []string{
					"PATH=/usr/bin:/bin",
					"HOME=" + rootDir,
					"PI_BIN=" + inspectPi,
					"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/token",
				}
				results[idx].out, results[idx].err = c.CombinedOutput()
			}(i)
		}
		wg.Wait()

		if got := hits.Load(); got != 1 {
			t.Fatalf("expected exactly 1 HTTP refresh across %d concurrent processes, got %d", workers, got)
		}
		for i, res := range results {
			if res.err != nil {
				t.Fatalf("concurrent worker %d failed: %v\n%s", i, res.err, res.out)
			}
			staged := parseStagedAuth(t, res.out)
			if staged["openai"].(map[string]any)["access"] != freshAccessVal {
				t.Fatalf("concurrent worker %d did not receive refreshed access: %+v", i, staged)
			}
		}
		if _, err := os.Stat(filepath.Join(hostAgentDir, "auth.json.lock")); !os.IsNotExist(err) {
			t.Fatalf("expected auth.json.lock cleaned up after concurrent refresh: err=%v", err)
		}
	})

	// 4. Non-expired openai oauth token (>5m remaining) makes ZERO HTTP requests and does not modify host auth.json.
	t.Run("non_expired_token_makes_zero_http_requests", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		hostAgentDir := filepath.Join(rootDir, "oauth-fresh-agent")
		if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
			t.Fatal(err)
		}
		authPath := filepath.Join(hostAgentDir, "auth.json")
		futureExp := time.Now().Add(15 * time.Minute).UnixMilli()
		writeAuthJSON(t, authPath, map[string]any{
			"openai": map[string]any{
				"type":     "oauth",
				"access":   oldAccessVal,
				"refresh":  oldRefreshVal,
				"clientId": clientIDVal,
				"expires":  futureExp,
			},
		})
		beforeHash := sha256File(t, authPath)
		beforeSt, err := os.Stat(authPath)
		if err != nil {
			t.Fatal(err)
		}

		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--agent-dir", hostAgentDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + inspectPi,
			"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/token",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("non-expired oauth run failed: %v\n%s", err, out)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("expected 0 HTTP requests for non-expired token, got %d", got)
		}
		staged := parseStagedAuth(t, out)
		if staged["openai"].(map[string]any)["access"] != oldAccessVal {
			t.Fatalf("expected original access staged, got: %+v", staged)
		}
		if got := sha256File(t, authPath); got != beforeHash {
			t.Fatalf("host auth.json hash modified for non-expired token: %s != %s", got, beforeHash)
		}
		afterSt, err := os.Stat(authPath)
		if err != nil {
			t.Fatal(err)
		}
		if !afterSt.ModTime().Equal(beforeSt.ModTime()) {
			t.Fatalf("host auth.json mtime changed for non-expired token: %v != %v", afterSt.ModTime(), beforeSt.ModTime())
		}
	})

	// 5. Non-loopback PI_CODEX_OAUTH_TOKEN_URL fails closed (exit 2) without making any HTTP request.
	t.Run("non_loopback_token_url_fails_closed", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}

		hostAgentDir := filepath.Join(rootDir, "oauth-badurl-agent")
		if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
			t.Fatal(err)
		}
		authPath := filepath.Join(hostAgentDir, "auth.json")
		writeAuthJSON(t, authPath, map[string]any{
			"openai": map[string]any{
				"type":     "oauth",
				"access":   oldAccessVal,
				"refresh":  oldRefreshVal,
				"clientId": clientIDVal,
				"expires":  time.Now().Add(-10 * time.Minute).UnixMilli(),
			},
		})
		beforeHash := sha256File(t, authPath)

		badURLs := []struct {
			name string
			url  string
		}{
			{"external_https", "https://evil.example.invalid/oauth/token"},
			{"localhost_name", "http://localhost:" + port + "/oauth/token"},
			{"default_openai_domain_override", "https://auth.openai.com/api/accounts/oauth/token"},
			{"userinfo_spoof", "http://127.0.0.1" + "@" + "evil.example.invalid/oauth/token"},
			{"userinfo_on_loopback", "http://u:p@127.0.0.1:" + port + "/oauth/token"},
			{"file_scheme", "file:///etc/passwd"},
			{"suffix_domain", "http://127.0.0.1.evil.invalid/oauth/token"},
			{"non_127_0_0_1", "http://127.0.0.2:" + port + "/oauth/token"},
			{"fragment_url", "http://127.0.0.1:" + port + "/oauth/token#frag"},
			{"control_char", "http://127.0.0.1:" + port + "/oauth/token\nX: 1"},
			{"malformed_ipv6_url", "http://[::1"},
			{"invalid_port_url", "http://127.0.0.1:99999/oauth/token"},
		}
		for _, tc := range badURLs {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.CommandContext(t.Context(), wrapper,
					"--sandbox", "bwrap-ro",
					"--cwd", wtDir,
					"--agent-dir", hostAgentDir,
					"--model", "openai/gpt-6.3-astra",
					"--", "review",
				)
				cmd.Env = []string{
					"PATH=/usr/bin:/bin",
					"HOME=" + rootDir,
					"PI_BIN=" + noopPi,
					"PI_CODEX_OAUTH_TOKEN_URL=" + tc.url,
				}
				out, err := cmd.CombinedOutput()
				assertExitCode(t, err, 2, out)
				if strings.Contains(string(out), "Traceback") {
					t.Fatalf("%s: Python traceback leaked in stderr:\n%s", tc.name, out)
				}
				if strings.Contains(string(out), "SHOULD_NOT_RUN") {
					t.Fatalf("%s: pi ran despite rejected URL:\n%s", tc.name, out)
				}
				if strings.Contains(string(out), oldRefreshVal) || strings.Contains(string(out), oldAccessVal) {
					t.Fatalf("%s: credential leaked in stderr:\n%s", tc.name, out)
				}
			})
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("expected 0 HTTP requests for rejected non-loopback URLs, got %d", got)
		}
		if got := sha256File(t, authPath); got != beforeHash {
			t.Fatalf("host auth.json modified on rejected URL: %s != %s", got, beforeHash)
		}
	})

	// 6. Literal IPv6 loopback (::1) override is allowed when IPv6 loopback is available.
	t.Run("ipv6_literal_loopback_allowed", func(t *testing.T) {
		ln, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable on host: %v", err)
		}
		var hits atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				accessTokKey:  freshAccessVal,
				refreshTokKey: freshRefreshVal,
				"scope":       oauthScopeStr,
				"expires_in":  3600,
			})
		}))
		srv.Listener = ln
		srv.Start()
		defer srv.Close()

		hostAgentDir := filepath.Join(rootDir, "oauth-ipv6-agent")
		if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
			t.Fatal(err)
		}
		writeAuthJSON(t, filepath.Join(hostAgentDir, "auth.json"), map[string]any{
			"openai": map[string]any{
				"type":     "oauth",
				"access":   oldAccessVal,
				"refresh":  oldRefreshVal,
				"clientId": clientIDVal,
				"expires":  time.Now().Add(-5 * time.Minute).UnixMilli(),
			},
		})

		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--agent-dir", hostAgentDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + inspectPi,
			"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/token",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("IPv6 loopback refresh failed: %v\n%s", err, out)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 IPv6 refresh hit, got %d", hits.Load())
		}
		staged := parseStagedAuth(t, out)
		if staged["openai"].(map[string]any)["access"] != freshAccessVal {
			t.Fatalf("IPv6 staged access mismatch: %+v", staged)
		}
	})

	// 7. HTTP 3xx redirect, HTTP 400 error, and invalid JSON/fields fail closed (exit 2) with
	//    sanitized stderr (zero token or response body leakage) and intact host auth.json.
	t.Run("redirect_400_and_invalid_responses_fail_closed_sanitized", func(t *testing.T) {
		var redirectTargetHits atomic.Int32
		redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectTargetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer redirectTarget.Close()

		cases := []struct {
			name        string
			handler     http.HandlerFunc
			wantStderr  string
			forbidWords []string
		}{
			{
				name: "http_302_redirect",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Location", redirectTarget.URL+"/steal?v="+oldRefreshVal+"&c="+canaryBodyVal)
					w.WriteHeader(http.StatusFound)
					_, _ = w.Write([]byte("redirecting " + oldRefreshVal + " " + canaryBodyVal))
				},
				wantStderr:  "redirect (302)",
				forbidWords: []string{oldRefreshVal, oldAccessVal, canaryBodyVal, redirectTarget.URL},
			},
			{
				name: "http_307_redirect",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Location", redirectTarget.URL+"/steal307?c="+canaryBodyVal)
					w.WriteHeader(http.StatusTemporaryRedirect)
					_, _ = w.Write([]byte("temp redirect " + canaryBodyVal))
				},
				wantStderr:  "redirect (307)",
				forbidWords: []string{oldRefreshVal, oldAccessVal, canaryBodyVal, redirectTarget.URL},
			},
			{
				name: "http_400_invalid_grant",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"rejected ` + oldRefreshVal + ` ` + canaryBodyVal + `"}`))
				},
				wantStderr:  "HTTP 400",
				forbidWords: []string{oldRefreshVal, oldAccessVal, canaryBodyVal, "invalid_grant"},
			},
			{
				name: "malformed_json_200",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("not-json-" + canaryBodyVal + "-" + oldRefreshVal))
				},
				wantStderr:  "invalid JSON",
				forbidWords: []string{oldRefreshVal, oldAccessVal, canaryBodyVal},
			},
			{
				name: "missing_scope_200",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						accessTokKey:  freshAccessVal,
						refreshTokKey: freshRefreshVal,
						"expires_in":  3600,
					})
				},
				wantStderr:  "missing valid scope",
				forbidWords: []string{oldRefreshVal, oldAccessVal, freshAccessVal, freshRefreshVal},
			},
			{
				name: "missing_direct_token_scope_200",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						accessTokKey:  freshAccessVal,
						refreshTokKey: freshRefreshVal,
						"scope":       "openid profile email offline_access resource.invoke",
						"expires_in":  3600,
					})
				},
				wantStderr:  "missing required scope chatgpt.tokens.use.direct",
				forbidWords: []string{oldRefreshVal, oldAccessVal, freshAccessVal, freshRefreshVal},
			},
			{
				name: "spoofed_direct_token_scope_prefix_200",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						accessTokKey:  freshAccessVal,
						refreshTokKey: freshRefreshVal,
						"scope":       "openid chatgpt.tokens.use.direct.extra",
						"expires_in":  3600,
					})
				},
				wantStderr:  "missing required scope chatgpt.tokens.use.direct",
				forbidWords: []string{oldRefreshVal, oldAccessVal, freshAccessVal, freshRefreshVal},
			},
			{
				name: "non_positive_expires_in_200",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						accessTokKey:  freshAccessVal,
						refreshTokKey: freshRefreshVal,
						"scope":       oauthScopeStr,
						"expires_in":  0,
					})
				},
				wantStderr:  "missing valid expires_in",
				forbidWords: []string{oldRefreshVal, oldAccessVal, freshAccessVal, freshRefreshVal},
			},
			{
				name: "bool_expires_in_200",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						accessTokKey:  freshAccessVal,
						refreshTokKey: freshRefreshVal,
						"scope":       oauthScopeStr,
						"expires_in":  true,
					})
				},
				wantStderr:  "missing valid expires_in",
				forbidWords: []string{oldRefreshVal, oldAccessVal, freshAccessVal, freshRefreshVal},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(tc.handler)
				defer srv.Close()

				hostAgentDir := filepath.Join(rootDir, "oauth-fail-"+tc.name)
				if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
					t.Fatal(err)
				}
				authPath := filepath.Join(hostAgentDir, "auth.json")
				writeAuthJSON(t, authPath, map[string]any{
					"openai": map[string]any{
						"type":     "oauth",
						"access":   oldAccessVal,
						"refresh":  oldRefreshVal,
						"clientId": clientIDVal,
						"expires":  time.Now().Add(-10 * time.Minute).UnixMilli(),
					},
					"anthropic": map[string]any{
						"type": "api_key",
						"key":  "anth-untouched",
					},
				})
				beforeHash := sha256File(t, authPath)

				cmd := exec.CommandContext(t.Context(), wrapper,
					"--sandbox", "bwrap-ro",
					"--cwd", wtDir,
					"--agent-dir", hostAgentDir,
					"--model", "openai/gpt-6.3-astra",
					"--", "review",
				)
				cmd.Env = []string{
					"PATH=/usr/bin:/bin",
					"HOME=" + rootDir,
					"PI_BIN=" + noopPi,
					"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/token",
				}
				out, err := cmd.CombinedOutput()
				assertExitCode(t, err, 2, out)
				outStr := string(out)
				if strings.Contains(outStr, "SHOULD_NOT_RUN") {
					t.Fatalf("%s: pi ran despite refresh failure:\n%s", tc.name, outStr)
				}
				if strings.Contains(outStr, "Traceback") {
					t.Fatalf("%s: Python traceback leaked in stderr:\n%s", tc.name, outStr)
				}
				if !strings.Contains(outStr, tc.wantStderr) {
					t.Fatalf("%s: stderr missing %q:\n%s", tc.name, tc.wantStderr, outStr)
				}
				for _, forbidden := range tc.forbidWords {
					if strings.Contains(outStr, forbidden) {
						t.Fatalf("%s: stderr leaked forbidden value %q:\n%s", tc.name, forbidden, outStr)
					}
				}
				if got := sha256File(t, authPath); got != beforeHash {
					t.Fatalf("%s: host auth.json corrupted after failure: %s != %s", tc.name, got, beforeHash)
				}
				if _, err := os.Stat(authPath + ".lock"); !os.IsNotExist(err) {
					t.Fatalf("%s: auth.json.lock left behind after failure: err=%v", tc.name, err)
				}
			})
		}

		if got := redirectTargetHits.Load(); got != 0 {
			t.Fatalf("redirect target was contacted %d times (redirects must be refused)", got)
		}
	})

	// 8. Interoperates with Pi's real proper-lockfile directory lock (<real_auth_p>.lock):
	//    waits for active auth.json.lock, re-reads updated auth.json, and makes 0 duplicate HTTP requests.
	t.Run("proper_lockfile_waits_for_host_pi_and_avoids_duplicate_refresh", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		hostAgentDir := filepath.Join(rootDir, "oauth-proper-lock-wait")
		if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
			t.Fatal(err)
		}
		authPath := filepath.Join(hostAgentDir, "auth.json")
		lockDir := authPath + ".lock"
		flockPath := filepath.Join(hostAgentDir, ".auth.lock")

		writeAuthJSON(t, authPath, map[string]any{
			"openai": map[string]any{
				"type":     "oauth",
				"access":   oldAccessVal,
				"refresh":  oldRefreshVal,
				"clientId": clientIDVal,
				"expires":  time.Now().Add(-10 * time.Minute).UnixMilli(),
			},
			"anthropic": map[string]any{
				"type": "api_key",
				"key":  "anth-pi-lock-keep",
			},
		})
		// Simulate active host Pi holding proper-lockfile on auth.json.lock.
		if err := os.Mkdir(lockDir, 0700); err != nil {
			t.Fatal(err)
		}

		type procRes struct {
			out []byte
			err error
		}
		doneCh := make(chan procRes, 1)
		go func() {
			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--agent-dir", hostAgentDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			cmd.Env = []string{
				"PATH=/usr/bin:/bin",
				"HOME=" + rootDir,
				"PI_BIN=" + inspectPi,
				"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/oauth/token",
			}
			out, err := cmd.CombinedOutput()
			doneCh <- procRes{out: out, err: err}
		}()

		// Wait until pi-codex enters the refresh critical section (.auth.lock created) so we know
		// it already read the expired token and is genuinely waiting on auth.json.lock.
		waitDeadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(flockPath); err == nil {
				break
			}
			select {
			case res := <-doneCh:
				t.Fatalf("pi-codex exited prematurely while auth.json.lock was held: err=%v\n%s", res.err, res.out)
			default:
			}
			if time.Now().After(waitDeadline) {
				t.Fatal("timed out waiting for pi-codex to enter refresh lock wait")
			}
			time.Sleep(10 * time.Millisecond)
		}

		holdStart := time.Now()
		time.Sleep(300 * time.Millisecond)
		select {
		case res := <-doneCh:
			t.Fatalf("pi-codex did not wait for auth.json.lock release: err=%v\n%s", res.err, res.out)
		default:
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("expected 0 HTTP requests while host pi held auth.json.lock, got %d", got)
		}

		// Host Pi updates auth.json atomically and then releases auth.json.lock.
		tmpAuth := filepath.Join(hostAgentDir, ".host-pi-update.tmp")
		writeAuthJSON(t, tmpAuth, map[string]any{
			"openai": map[string]any{
				"type":     "oauth",
				"access":   freshAccessVal,
				"refresh":  freshRefreshVal,
				"clientId": clientIDVal,
				"expires":  time.Now().Add(60 * time.Minute).UnixMilli(),
				"scopes":   strings.Fields(oauthScopeStr),
			},
			"anthropic": map[string]any{
				"type": "api_key",
				"key":  "anth-pi-lock-keep",
			},
		})
		if err := os.Rename(tmpAuth, authPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(lockDir); err != nil {
			t.Fatal(err)
		}

		res := <-doneCh
		waited := time.Since(holdStart)
		if res.err != nil {
			t.Fatalf("pi-codex failed after auth.json.lock release: %v\n%s", res.err, res.out)
		}
		if waited < 280*time.Millisecond {
			t.Fatalf("pi-codex returned too quickly (%v) to have waited for auth.json.lock", waited)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("expected 0 duplicate HTTP refresh requests after host pi updated auth.json, got %d", got)
		}
		staged := parseStagedAuth(t, res.out)
		stagedOA := staged["openai"].(map[string]any)
		if stagedOA["access"] != freshAccessVal {
			t.Fatalf("expected staged access=%q from host pi update, got %+v", freshAccessVal, stagedOA)
		}
		if _, hasRef := stagedOA["refresh"]; hasRef {
			t.Fatalf("staged auth leaked refresh key: %+v", stagedOA)
		}
		if _, err := os.Stat(lockDir); !os.IsNotExist(err) {
			t.Fatalf("expected auth.json.lock cleaned up after run, got err=%v", err)
		}
	})

	// 9. Active unreleased proper-lockfile fails closed on timeout without stealing the lock;
	//    stale (>30s) abandoned lock is safely verified, recovered, and cleaned up;
	//    non-directory lock path and invalid timeout env fail closed.
	t.Run("proper_lockfile_timeout_stale_recovery_and_validation", func(t *testing.T) {
		t.Run("active_lock_timeout_fails_closed_without_stealing", func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			hostAgentDir := filepath.Join(rootDir, "oauth-proper-lock-timeout")
			if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
				t.Fatal(err)
			}
			authPath := filepath.Join(hostAgentDir, "auth.json")
			lockDir := authPath + ".lock"
			writeAuthJSON(t, authPath, map[string]any{
				"openai": map[string]any{
					"type":     "oauth",
					"access":   oldAccessVal,
					"refresh":  oldRefreshVal,
					"clientId": clientIDVal,
					"expires":  time.Now().Add(-10 * time.Minute).UnixMilli(),
				},
			})
			beforeHash := sha256File(t, authPath)
			if err := os.Mkdir(lockDir, 0700); err != nil {
				t.Fatal(err)
			}
			beforeLockInfo, err := os.Lstat(lockDir)
			if err != nil {
				t.Fatal(err)
			}
			beforeLockSys := beforeLockInfo.Sys().(*syscall.Stat_t)

			start := time.Now()
			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--agent-dir", hostAgentDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			cmd.Env = []string{
				"PATH=/usr/bin:/bin",
				"HOME=" + rootDir,
				"PI_BIN=" + noopPi,
				"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/oauth/token",
				"PI_CODEX_OAUTH_LOCK_TIMEOUT_SEC=0.45",
			}
			out, err := cmd.CombinedOutput()
			elapsed := time.Since(start)
			assertExitCode(t, err, 2, out)

			outStr := string(out)
			if elapsed < 400*time.Millisecond {
				t.Fatalf("expected bounded retry wait >=400ms before timeout, got %v:\n%s", elapsed, outStr)
			}
			if !strings.Contains(outStr, "timed out waiting for auth.json.lock") {
				t.Fatalf("expected timeout error on stderr, got:\n%s", outStr)
			}
			if strings.Contains(outStr, "Traceback") || strings.Contains(outStr, "SHOULD_NOT_RUN") {
				t.Fatalf("unexpected traceback or pi launch on lock timeout:\n%s", outStr)
			}
			if strings.Contains(outStr, oldRefreshVal) || strings.Contains(outStr, oldAccessVal) {
				t.Fatalf("token leaked in timeout stderr:\n%s", outStr)
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("expected 0 HTTP requests on lock timeout, got %d", got)
			}
			afterLockInfo, err := os.Lstat(lockDir)
			if err != nil {
				t.Fatalf("active auth.json.lock was stolen/removed on timeout: %v", err)
			}
			afterLockSys := afterLockInfo.Sys().(*syscall.Stat_t)
			if afterLockSys.Dev != beforeLockSys.Dev || afterLockSys.Ino != beforeLockSys.Ino {
				t.Fatalf("active auth.json.lock inode replaced on timeout: (%d,%d) != (%d,%d)",
					afterLockSys.Dev, afterLockSys.Ino, beforeLockSys.Dev, beforeLockSys.Ino)
			}
			if got := sha256File(t, authPath); got != beforeHash {
				t.Fatalf("host auth.json modified on lock timeout: %s != %s", got, beforeHash)
			}
		})

		t.Run("stale_lock_over_30s_recovered_and_cleaned", func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					accessTokKey:  freshAccessVal,
					refreshTokKey: freshRefreshVal,
					"scope":       oauthScopeStr,
					"expires_in":  3600,
				})
			}))
			defer srv.Close()

			hostAgentDir := filepath.Join(rootDir, "oauth-proper-lock-stale")
			if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
				t.Fatal(err)
			}
			authPath := filepath.Join(hostAgentDir, "auth.json")
			lockDir := authPath + ".lock"
			writeAuthJSON(t, authPath, map[string]any{
				"openai": map[string]any{
					"type":     "oauth",
					"access":   oldAccessVal,
					"refresh":  oldRefreshVal,
					"clientId": clientIDVal,
					"expires":  time.Now().Add(-10 * time.Minute).UnixMilli(),
				},
			})
			if err := os.Mkdir(lockDir, 0700); err != nil {
				t.Fatal(err)
			}
			staleTime := time.Now().Add(-60 * time.Second)
			if err := os.Chtimes(lockDir, staleTime, staleTime); err != nil {
				t.Fatal(err)
			}

			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--agent-dir", hostAgentDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			cmd.Env = []string{
				"PATH=/usr/bin:/bin",
				"HOME=" + rootDir,
				"PI_BIN=" + inspectPi,
				"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/oauth/token",
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("stale lock recovery failed: %v\n%s", err, out)
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("expected 1 HTTP refresh after stale lock recovery, got %d", got)
			}
			staged := parseStagedAuth(t, out)
			if staged["openai"].(map[string]any)["access"] != freshAccessVal {
				t.Fatalf("expected refreshed access after stale lock recovery: %+v", staged)
			}
			if _, err := os.Stat(lockDir); !os.IsNotExist(err) {
				t.Fatalf("expected auth.json.lock cleaned up after stale recovery, got err=%v", err)
			}
		})

		t.Run("non_directory_lock_path_fails_closed", func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			hostAgentDir := filepath.Join(rootDir, "oauth-proper-lock-nondir")
			if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
				t.Fatal(err)
			}
			authPath := filepath.Join(hostAgentDir, "auth.json")
			lockFile := authPath + ".lock"
			writeAuthJSON(t, authPath, map[string]any{
				"openai": map[string]any{
					"type":     "oauth",
					"access":   oldAccessVal,
					"refresh":  oldRefreshVal,
					"clientId": clientIDVal,
					"expires":  time.Now().Add(-10 * time.Minute).UnixMilli(),
				},
			})
			beforeHash := sha256File(t, authPath)
			if err := os.WriteFile(lockFile, []byte("not-a-dir\n"), 0600); err != nil {
				t.Fatal(err)
			}

			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--agent-dir", hostAgentDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			cmd.Env = []string{
				"PATH=/usr/bin:/bin",
				"HOME=" + rootDir,
				"PI_BIN=" + noopPi,
				"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/oauth/token",
			}
			out, err := cmd.CombinedOutput()
			assertExitCode(t, err, 2, out)
			if !strings.Contains(string(out), "not a directory") || strings.Contains(string(out), "Traceback") {
				t.Fatalf("expected clean not-a-directory rejection, got:\n%s", out)
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("expected 0 HTTP requests for non-directory lock path, got %d", got)
			}
			if _, err := os.Lstat(lockFile); err != nil {
				t.Fatalf("non-directory lock file must not be removed: %v", err)
			}
			if got := sha256File(t, authPath); got != beforeHash {
				t.Fatalf("host auth.json modified on non-directory lock path: %s != %s", got, beforeHash)
			}
		})

		t.Run("invalid_lock_timeout_env_fails_closed", func(t *testing.T) {
			hostAgentDir := filepath.Join(rootDir, "oauth-bad-lock-timeout")
			if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
				t.Fatal(err)
			}
			writeAuthJSON(t, filepath.Join(hostAgentDir, "auth.json"), map[string]any{
				"openai": map[string]any{
					"type":     "oauth",
					"access":   oldAccessVal,
					"refresh":  oldRefreshVal,
					"clientId": clientIDVal,
					"expires":  time.Now().Add(15 * time.Minute).UnixMilli(),
				},
			})
			for _, badVal := range []string{"0", "-1", "16", "nan", "inf", "abc"} {
				cmd := exec.CommandContext(t.Context(), wrapper,
					"--sandbox", "bwrap-ro",
					"--cwd", wtDir,
					"--agent-dir", hostAgentDir,
					"--model", "openai/gpt-6.3-astra",
					"--", "review",
				)
				cmd.Env = []string{
					"PATH=/usr/bin:/bin",
					"HOME=" + rootDir,
					"PI_BIN=" + noopPi,
					"PI_CODEX_OAUTH_LOCK_TIMEOUT_SEC=" + badVal,
				}
				out, err := cmd.CombinedOutput()
				assertExitCode(t, err, 2, out)
				if strings.Contains(string(out), "Traceback") || strings.Contains(string(out), "SHOULD_NOT_RUN") {
					t.Fatalf("bad timeout %q: unexpected traceback or pi launch:\n%s", badVal, out)
				}
			}
		})
	})

	// 10. Unconditional ProxyHandler({}): HTTPS_PROXY/HTTP_PROXY/ALL_PROXY never intercept OAuth refresh
	//     calls on EITHER loopback override URLs OR the default https://auth.openai.com/... URL.
	t.Run("proxy_env_never_intercepts_oauth_refresh", func(t *testing.T) {
		trapLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var trapHits atomic.Int32
		go func() {
			for {
				conn, err := trapLn.Accept()
				if err != nil {
					return
				}
				trapHits.Add(1)
				_ = conn.Close()
			}
		}()
		defer trapLn.Close()
		trapProxyURL := "http://" + trapLn.Addr().String()

		var tlsHits atomic.Int32
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tlsHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				accessTokKey:  freshAccessVal,
				refreshTokKey: freshRefreshVal,
				"scope":       oauthScopeStr,
				"expires_in":  3600,
			})
		}))
		defer tlsSrv.Close()

		caPEM := pem.EncodeToMemory(&pem.Block{
			Type:  "CERTIFICATE",
			Bytes: tlsSrv.Certificate().Raw,
		})
		caFile := filepath.Join(rootDir, "oauth-test-tls-ca.pem")
		if err := os.WriteFile(caFile, caPEM, 0600); err != nil {
			t.Fatal(err)
		}
		emptyCertDir := filepath.Join(rootDir, "oauth-empty-cert-dir")
		if err := os.MkdirAll(emptyCertDir, 0700); err != nil {
			t.Fatal(err)
		}

		// 10a. HTTPS loopback override with HTTPS_PROXY/HTTP_PROXY/ALL_PROXY set -> bypasses trap proxy.
		t.Run("https_loopback_ignores_proxy_env", func(t *testing.T) {
			hostAgentDir := filepath.Join(rootDir, "oauth-proxy-loopback")
			if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
				t.Fatal(err)
			}
			authPath := filepath.Join(hostAgentDir, "auth.json")
			writeAuthJSON(t, authPath, map[string]any{
				"openai": map[string]any{
					"type":     "oauth",
					"access":   oldAccessVal,
					"refresh":  oldRefreshVal,
					"clientId": clientIDVal,
					"expires":  time.Now().Add(-10 * time.Minute).UnixMilli(),
				},
			})

			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--agent-dir", hostAgentDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			cmd.Env = []string{
				"PATH=/usr/bin:/bin",
				"HOME=" + rootDir,
				"PI_BIN=" + inspectPi,
				"PI_CODEX_OAUTH_TOKEN_URL=" + tlsSrv.URL + "/oauth/token",
				"SSL_CERT_FILE=" + caFile,
				"SSL_CERT_DIR=" + emptyCertDir,
				"HTTPS_PROXY=" + trapProxyURL,
				"https_proxy=" + trapProxyURL,
				"HTTP_PROXY=" + trapProxyURL,
				"http_proxy=" + trapProxyURL,
				"ALL_PROXY=" + trapProxyURL,
				"all_proxy=" + trapProxyURL,
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("https loopback refresh with HTTPS_PROXY set failed: %v\n%s", err, out)
			}
			if got := tlsHits.Load(); got != 1 {
				t.Fatalf("expected 1 TLS loopback refresh hit, got %d", got)
			}
			if got := trapHits.Load(); got != 0 {
				t.Fatalf("trap proxy intercepted %d request(s) on loopback HTTPS refresh", got)
			}
			staged := parseStagedAuth(t, out)
			if staged["openai"].(map[string]any)["access"] != freshAccessVal {
				t.Fatalf("staged access mismatch: %+v", staged)
			}
			if _, err := os.Stat(authPath + ".lock"); !os.IsNotExist(err) {
				t.Fatalf("auth.json.lock left behind after TLS refresh: err=%v", err)
			}
		})

		// 10b. Default https://auth.openai.com/... (no URL override!) with HTTPS_PROXY set ->
		//      trap proxy MUST receive 0 connections; untrusted CA fails TLS before any HTTP bytes are sent.
		t.Run("default_openai_url_ignores_https_proxy", func(t *testing.T) {
			hostAgentDir := filepath.Join(rootDir, "oauth-proxy-default")
			if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
				t.Fatal(err)
			}
			authPath := filepath.Join(hostAgentDir, "auth.json")
			writeAuthJSON(t, authPath, map[string]any{
				"openai": map[string]any{
					"type":     "oauth",
					"access":   oldAccessVal,
					"refresh":  oldRefreshVal,
					"clientId": clientIDVal,
					"expires":  time.Now().Add(-10 * time.Minute).UnixMilli(),
				},
			})
			beforeHash := sha256File(t, authPath)

			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--agent-dir", hostAgentDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			cmd.Env = []string{
				"PATH=/usr/bin:/bin",
				"HOME=" + rootDir,
				"PI_BIN=" + noopPi,
				"SSL_CERT_FILE=" + caFile,
				"SSL_CERT_DIR=" + emptyCertDir,
				"HTTPS_PROXY=" + trapProxyURL,
				"https_proxy=" + trapProxyURL,
				"HTTP_PROXY=" + trapProxyURL,
				"http_proxy=" + trapProxyURL,
				"ALL_PROXY=" + trapProxyURL,
				"all_proxy=" + trapProxyURL,
			}
			out, err := cmd.CombinedOutput()
			assertExitCode(t, err, 2, out)
			outStr := string(out)
			if got := trapHits.Load(); got != 0 {
				t.Fatalf("trap proxy intercepted %d request(s) on default OpenAI OAuth URL (HTTPS_PROXY leaked!)", got)
			}
			if !strings.Contains(outStr, "pi-codex: openai oauth refresh network error (") &&
				!strings.Contains(outStr, "pi-codex: openai oauth refresh failed (") {
				t.Fatalf("expected OAuth refresh network/TLS failure proving opener.open ran, got:\n%s", outStr)
			}
			if strings.Contains(outStr, "Traceback") || strings.Contains(outStr, "SHOULD_NOT_RUN") {
				t.Fatalf("unexpected traceback or pi launch:\n%s", outStr)
			}
			if strings.Contains(outStr, oldRefreshVal) || strings.Contains(outStr, oldAccessVal) {
				t.Fatalf("token leaked in stderr:\n%s", outStr)
			}
			if got := sha256File(t, authPath); got != beforeHash {
				t.Fatalf("host auth.json modified on failed default URL refresh: %s != %s", got, beforeHash)
			}
			if _, err := os.Stat(authPath + ".lock"); !os.IsNotExist(err) {
				t.Fatalf("auth.json.lock left behind after default URL failure: err=%v", err)
			}
		})
	})

	// 11. Replacement of auth.json.lock (rmdir + mkdir) during the HTTP refresh callback is
	//     detected via the open O_DIRECTORY fd (inode pinned while open, fstat.st_nlink drops to 0);
	//     pi-codex fails closed (exit 2) without writing host auth.json and without removing or
	//     touching the replacement auth.json.lock.
	t.Run("proper_lockfile_replaced_during_refresh_fails_closed_without_clobber", func(t *testing.T) {
		hostAgentDir := filepath.Join(rootDir, "oauth-proper-lock-replaced")
		if err := os.MkdirAll(hostAgentDir, 0700); err != nil {
			t.Fatal(err)
		}
		authPath := filepath.Join(hostAgentDir, "auth.json")
		lockDir := authPath + ".lock"
		writeAuthJSON(t, authPath, map[string]any{
			"openai": map[string]any{
				"type":     "oauth",
				"access":   oldAccessVal,
				"refresh":  oldRefreshVal,
				"clientId": clientIDVal,
				"expires":  time.Now().Add(-10 * time.Minute).UnixMilli(),
			},
			"anthropic": map[string]any{
				"type": "api_key",
				"key":  "anth-keep-on-lock-loss",
			},
		})
		beforeHash := sha256File(t, authPath)

		var (
			hits       atomic.Int32
			mu         sync.Mutex
			handlerErr string
			origSys    *syscall.Stat_t
			replSys    *syscall.Stat_t
			replMtime  time.Time
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			mu.Lock()
			defer mu.Unlock()

			origInfo, err := os.Lstat(lockDir)
			if err != nil {
				handlerErr = "expected auth.json.lock during refresh callback: " + err.Error()
			} else if !origInfo.IsDir() {
				handlerErr = "expected auth.json.lock to be a directory during refresh callback"
			} else {
				origSys = origInfo.Sys().(*syscall.Stat_t)

				// Simulate another proper-lockfile holder removing & recreating auth.json.lock.
				if err := os.Remove(lockDir); err != nil {
					handlerErr = "failed to remove auth.json.lock in callback: " + err.Error()
				} else if err := os.Mkdir(lockDir, 0700); err != nil {
					handlerErr = "failed to recreate auth.json.lock in callback: " + err.Error()
				} else {
					sentinelTime := time.Now().Add(-2 * time.Second).Truncate(time.Second)
					if err := os.Chtimes(lockDir, sentinelTime, sentinelTime); err != nil {
						handlerErr = "failed to set sentinel mtime on replacement lock: " + err.Error()
					} else if replInfo, err := os.Lstat(lockDir); err != nil {
						handlerErr = "failed to lstat replacement auth.json.lock: " + err.Error()
					} else {
						replSys = replInfo.Sys().(*syscall.Stat_t)
						replMtime = replInfo.ModTime()
					}
				}
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				accessTokKey:  freshAccessVal,
				refreshTokKey: freshRefreshVal,
				"scope":       oauthScopeStr,
				"expires_in":  3600,
			})
		}))
		defer srv.Close()

		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--agent-dir", hostAgentDir,
			"--model", "openai/gpt-6.3-astra",
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + rootDir,
			"PI_BIN=" + noopPi,
			"PI_CODEX_OAUTH_TOKEN_URL=" + srv.URL + "/oauth/token",
		}
		out, err := cmd.CombinedOutput()
		assertExitCode(t, err, 2, out)

		mu.Lock()
		hErr := handlerErr
		oSys := origSys
		rSys := replSys
		rMtime := replMtime
		mu.Unlock()

		if hErr != "" {
			t.Fatalf("callback lock replacement setup failed: %s", hErr)
		}
		if oSys == nil || rSys == nil {
			t.Fatalf("callback did not capture original and replacement lock stat info")
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("expected 1 HTTP refresh callback hit, got %d", got)
		}
		if rSys.Dev == oSys.Dev && rSys.Ino == oSys.Ino {
			t.Fatalf("replacement auth.json.lock reused pinned inode (%d,%d) while lock_dir_fd should stay open", rSys.Dev, rSys.Ino)
		}

		outStr := string(out)
		if !strings.Contains(outStr, "lost auth.json.lock ownership before persist") {
			t.Fatalf("expected lost-ownership error on stderr, got:\n%s", outStr)
		}
		if strings.Contains(outStr, "Traceback") || strings.Contains(outStr, "SHOULD_NOT_RUN") {
			t.Fatalf("unexpected traceback or pi launch on lock replacement:\n%s", outStr)
		}
		for _, forbidden := range []string{oldRefreshVal, oldAccessVal, freshAccessVal, freshRefreshVal} {
			if strings.Contains(outStr, forbidden) {
				t.Fatalf("stderr leaked credential %q:\n%s", forbidden, outStr)
			}
		}

		// Host auth.json MUST remain untouched (no clobber after losing lock).
		if got := sha256File(t, authPath); got != beforeHash {
			t.Fatalf("host auth.json was written despite lost lock ownership: %s != %s", got, beforeHash)
		}

		// Replacement auth.json.lock MUST still exist with identical (dev, ino) and untouched mtime.
		afterLockInfo, err := os.Lstat(lockDir)
		if err != nil {
			t.Fatalf("replacement auth.json.lock was removed by finally cleanup: %v", err)
		}
		if !afterLockInfo.IsDir() {
			t.Fatalf("replacement auth.json.lock is no longer a directory: mode=%v", afterLockInfo.Mode())
		}
		afterSys := afterLockInfo.Sys().(*syscall.Stat_t)
		if afterSys.Dev != rSys.Dev || afterSys.Ino != rSys.Ino {
			t.Fatalf("replacement auth.json.lock identity changed: got (%d,%d), want (%d,%d)",
				afterSys.Dev, afterSys.Ino, rSys.Dev, rSys.Ino)
		}
		if !afterLockInfo.ModTime().Equal(rMtime) {
			t.Fatalf("replacement auth.json.lock mtime was mutated: got %v, want %v",
				afterLockInfo.ModTime(), rMtime)
		}
		leftoverTmps, _ := filepath.Glob(filepath.Join(hostAgentDir, ".auth.json.tmp.*"))
		if len(leftoverTmps) != 0 {
			t.Fatalf("leftover auth temp files found after lost-lock abort: %v", leftoverTmps)
		}
	})
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
