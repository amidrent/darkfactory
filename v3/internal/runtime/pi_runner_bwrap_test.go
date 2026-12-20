//go:build bwrap && linux

package runtime

import (
	"bytes"
	"crypto/rand"
	"df3/internal/book"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func piRunnerWrapperPath(t *testing.T) string {
	t.Helper()
	wrapper, err := filepath.Abs(filepath.Join("..", "..", "..", "ops", "bin", "pi-runner"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(wrapper)
	if err != nil {
		t.Fatalf("ops/bin/pi-runner missing: %v", err)
	}
	if st.Mode().Perm()&0111 == 0 {
		t.Fatalf("ops/bin/pi-runner must be executable, got mode %o", st.Mode().Perm())
	}
	return wrapper
}

func buildRealDFCBinary(t *testing.T) string {
	t.Helper()
	outBin := filepath.Join(t.TempDir(), "dfc")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", outBin, "../../cmd/df3")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build dfc failed: %v\n%s", err, out)
	}
	return outBin
}

func requireBwrap(t *testing.T) string {
	t.Helper()
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Fatalf("bwrap not available in PATH (fail-closed under -tags=bwrap): %v", err)
	}
	return bwrap
}

func TestPiRunnerBwrapRW(t *testing.T) {
	bwrap := requireBwrap(t)
	wrapper := piRunnerWrapperPath(t)
	dfcBin := buildRealDFCBinary(t)

	rootDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Setup host repo with explicit core.logAllRefUpdates=true, main, sibling df3/T999, and linked worktree df3/T1.
	mainRepo := filepath.Join(rootDir, "repos", "main")
	if err := os.MkdirAll(mainRepo, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "config", "core.logAllRefUpdates", "true"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "hello.txt"), []byte("hello initial\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "add", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "commit", "-m", "initial commit"); err != nil {
		t.Fatal(err)
	}
	baseSHA, err := Git(mainRepo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "branch", "df3/T999", baseSHA); err != nil {
		t.Fatal(err)
	}

	wtDir := filepath.Join(rootDir, "trees", "T1")
	if err := os.MkdirAll(filepath.Dir(wtDir), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "worktree", "add", wtDir, "-b", "df3/T1"); err != nil {
		t.Fatal(err)
	}
	// Ensure an existing host branch reflog entry for refs/heads/df3/T1.
	commonGit := filepath.Join(mainRepo, ".git")
	branchReflogPath := filepath.Join(commonGit, "logs", "refs", "heads", "df3", "T1")
	initialReflog, err := os.ReadFile(branchReflogPath)
	if err != nil || len(initialReflog) == 0 {
		t.Fatalf("expected existing host branch reflog at %s: err=%v len=%d", branchReflogPath, err, len(initialReflog))
	}

	// Setup a second linked worktree for concurrent mailbox B in the same shared terminalroot.
	wtDirB := filepath.Join(rootDir, "trees", "T2")
	if _, err := Git(mainRepo, "worktree", "add", wtDirB, "-b", "df3/T2"); err != nil {
		t.Fatal(err)
	}

	// Exercise both packed and loose refs, including an unrelated main/master
	// pair when the controller selects a different base for the first run.
	for _, args := range [][]string{{"branch", "release/stable", baseSHA}, {"pack-refs", "--all"}, {"branch", "master", baseSHA}} {
		if _, err := Git(mainRepo, args...); err != nil {
			t.Fatal(err)
		}
	}

	// Setup host AGENT_CATALOG_ROOT with a valid 40-hex release skill file.
	catalogRoot := filepath.Join(rootDir, "agent-catalog")
	relSHA := strings.Repeat("a", 40)
	skillFile := filepath.Join(catalogRoot, "releases", relSHA, "active", "sdlc-router", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillFile), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillFile, []byte("---\nname: sdlc-router\n---\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Fake host HOME with .pi/agent/settings.json and verified router symlink.
	fakeHome := filepath.Join(rootDir, "home")
	if err := os.MkdirAll(filepath.Join(fakeHome, ".pi", "agent"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".pi", "agent", "settings.json"), []byte(`{"theme":"dark"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(fakeHome, ".agents", "skills"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(skillFile), filepath.Join(fakeHome, ".agents", "skills", "sdlc-router")); err != nil {
		t.Fatal(err)
	}

	// Shared terminalroot holding TWO concurrent mailboxes (A and B).
	termRoot, err := os.MkdirTemp("", "d3bwrap-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(termRoot) })

	spoolDir := t.TempDir()
	jobA := Job{
		ID:         "df3-" + strings.ToLower(rand.Text()),
		Task:       "T1",
		Role:       "worker",
		Profile:    book.ProfileFeature,
		Tree:       wtDir,
		SHA:        baseSHA,
		Main:       baseSHA,
		BaseBranch: "main",
		Branch:     "df3/T1",
		ScopeMode:  "strict",
		Scope:      []string{"hello.txt"},
		Seat:       Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
		Effort:     "high",
	}
	jobB := Job{
		ID:         "df3-" + strings.ToLower(rand.Text()),
		Task:       "T2",
		Role:       "worker",
		Tree:       wtDirB,
		SHA:        baseSHA,
		Main:       baseSHA,
		BaseBranch: "main",
		Branch:     "df3/T2",
		ScopeMode:  "strict",
		Scope:      []string{"hello.txt"},
		Seat:       Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
		Effort:     "high",
	}

	launchA, err := newLaunch(jobA, Interactive{CodexBackend: CodexBackendPiPersistent, PiRunnerBin: wrapper})
	if err != nil || !launchA.ConfinedGit {
		t.Fatalf("expected confined controller launch, got %+v, %v", launchA, err)
	}
	mA, err := openMailbox(t.Context(), termRoot, filepath.Join(spoolDir, jobA.ID), ticket{Job: jobA, Nonce: rand.Text(), Terminal: launchA})
	if err != nil {
		t.Fatal(err)
	}
	defer mA.stop()
	mB, err := openMailbox(t.Context(), termRoot, filepath.Join(spoolDir, jobB.ID), ticket{Job: jobB, Nonce: rand.Text()})
	if err != nil {
		t.Fatal(err)
	}
	defer mB.stop()

	sockA := mA.Addr().String()
	sockB := mB.Addr().String()

	t.Run("host_python_isolated_and_dry_run_redacted", func(t *testing.T) {
		// Herdr starts the wrapper in j.Tree, not just with --cwd j.Tree.
		marker := filepath.Join(t.TempDir(), "host-import")
		poison := filepath.Join(wtDir, "json.py")
		if err := os.WriteFile(poison, []byte(`open("`+marker+`", "w").close()`+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(poison)
		for _, mode := range []string{"bwrap-ro", "bwrap-rw"} {
			cmd := exec.CommandContext(t.Context(), wrapper, "--sandbox", mode, "--cwd", wtDir, "--dry-run", "--", "probe")
			cmd.Dir = wtDir
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + fakeHome, "PI_BIN=/usr/bin/true", "DF_BASE_SHA=" + baseSHA, "DF3_BASE_SHA=" + baseSHA,
				"PYTHONPATH=" + wtDir, "DF_RUN_PROOF=" + mA.key, "DF3_RUN_PROOF=" + mA.key, "DF_RUN_RECEIPT=" + sockA, "DF3_RUN_RECEIPT=" + sockA}
			out, err := cmd.CombinedOutput()
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("%s imported worktree json.py on host: %v", mode, statErr)
			}
			if err != nil || !bytes.Contains(out, []byte("argv=")) {
				t.Fatalf("%s dry run failed: %v", mode, err)
			}
			if bytes.Contains(out, []byte(mA.key)) || bytes.Contains(out, []byte("--setenv DF_RUN_PROOF")) || bytes.Contains(out, []byte("--setenv DF3_RUN_PROOF")) {
				t.Fatalf("%s dry run exposed receipt capability", mode)
			}
		}
	})

	// 1. Fail closed exit 2 when DF3_BASE_SHA is missing or invalid in real bwrap-rw mode.
	for _, badSHA := range []string{"", "invalid-sha", strings.Repeat("z", 40)} {
		cmd := exec.CommandContext(t.Context(), wrapper, "--sandbox", "bwrap-rw", "--cwd", wtDir, "--interactive", "--", "check")
		cmd.Env = []string{
			"PATH=" + filepath.Dir(dfcBin) + ":/usr/local/bin:/usr/bin:/bin",
			"HOME=" + fakeHome,
			"PI_BIN=/bin/true",
			"DF3_BASE_SHA=" + badSHA,
		}
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("DF3_BASE_SHA=%q expected exit 2, got success:\n%s", badSHA, out)
		}
		if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 2 {
			t.Fatalf("DF3_BASE_SHA=%q expected exit code 2, got err=%v out=%s", badSHA, err, out)
		}
	}

	// 2. Pre-submit confinement proof: edit + git commit inside real bwrap-rw WITHOUT dfc submit
	//    succeeds with core.logAllRefUpdates=true while host branch ref AND host branch reflog stay untouched!
	fakePiCommitOnly := filepath.Join(rootDir, "fake-pi-commit-only")
	commitOnlyScript := `#!/usr/bin/env bash
set -euo pipefail
[ "${DF_BASE_SHA:-}" = "` + baseSHA + `" ] || { echo "BAD DF_BASE_SHA=${DF_BASE_SHA:-}"; exit 11; }
[ "${DF3_BASE_SHA:-}" = "` + baseSHA + `" ] || { echo "BAD DF3_BASE_SHA=${DF3_BASE_SHA:-}"; exit 11; }
[ "${DF_CONFINED_GIT:-}" = "1" ] || { echo "MISSING DF_CONFINED_GIT"; exit 12; }
[ "${DF3_CONFINED_GIT:-}" = "1" ] || { echo "MISSING DF3_CONFINED_GIT"; exit 12; }
[ "${AGENT_CATALOG_ROOT:-}" = "` + catalogRoot + `" ] || { echo "BAD AGENT_CATALOG_ROOT=${AGENT_CATALOG_ROOT:-}"; exit 13; }
[ -r "` + skillFile + `" ] || { echo "SKILL FILE NOT READABLE"; exit 14; }
refs="$(git for-each-ref --format='%(refname)' refs/heads)"
[ "$refs" = $'refs/heads/df3/T1\nrefs/heads/release/stable' ] || { echo "unexpected staged refs: $refs"; exit 15; }
printf 'pre-submit edit\n' > hello.txt
git add hello.txt
git commit -m "confined pre-submit commit" >/dev/null
`
	if err := os.WriteFile(fakePiCommitOnly, []byte(commitOnlyScript), 0755); err != nil {
		t.Fatal(err)
	}
	preCmd := exec.CommandContext(t.Context(), wrapper,
		"--model", "openai/gpt-6.3-astra-persistent",
		"--persistent",
		"--thinking", "high",
		"--cwd", wtDir,
		"--sandbox", "bwrap-rw",
		"--interactive",
		"--", "commit without submit")
	preCmd.Env = []string{
		"PATH=" + filepath.Dir(dfcBin) + ":/usr/local/bin:/usr/bin:/bin",
		"HOME=" + fakeHome,
		"PI_BIN=" + fakePiCommitOnly,
		"DF3_BASE_SHA=" + baseSHA,
		"DF3_BASE_BRANCH=release/stable",
		"AGENT_CATALOG_ROOT=" + catalogRoot,
	}
	if out, err := preCmd.CombinedOutput(); err != nil {
		t.Fatalf("bwrap-rw commit-only run failed: %v\n%s", err, out)
	}
	// Verify host branch ref AND host branch reflog are 100% untouched before valid dfc submit!
	if hostRef, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T1"); hostRef != baseSHA {
		t.Fatalf("host refs/heads/df3/T1 mutated before dfc submit: got %s want %s", hostRef, baseSHA)
	}
	afterPreReflog, err := os.ReadFile(branchReflogPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterPreReflog, initialReflog) {
		t.Fatalf("host branch reflog mutated before dfc submit!\nbefore:\n%s\nafter:\n%s", initialReflog, afterPreReflog)
	}

	// Restore hello.txt for the full end-to-end submit test.
	if err := os.WriteFile(filepath.Join(wtDir, "hello.txt"), []byte("hello initial\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// 3. Full E2E real bwrap-rw linked-worktree run with:
	//    - inner DF3_BASE_SHA & AGENT_CATALOG_ROOT assertions
	//    - immutable $CWD_DIR/.git (rm and overwrite fail EROFS/EBUSY)
	//    - hostile attempt to overwrite refs/heads/main and sibling refs/heads/df3/T999
	//    - hostile attempt to see/unlink run B's socket in shared terminalroot
	//    - edit + git commit + real dfc submit handoff advancing ONLY host refs/heads/df3/T1!
	fakePiSubmit := filepath.Join(rootDir, "fake-pi-submit")
	submitScript := `#!/usr/bin/env bash
set -euo pipefail

# Assert env forwarding inside real bwrap-rw. The authenticated submit below
# also checks the exact value without printing it or baking it into this script.
[ -n "${DF_RUN_PROOF:-}" ] && [ "${DF3_RUN_PROOF:-}" = "${DF_RUN_PROOF}" ] && [ ! -e "$HOME/.receipt-env" ] || { echo "BAD RECEIPT STAGING"; exit 20; }
[ "${DF_BASE_SHA:-}" = "` + baseSHA + `" ] && [ "${DF3_BASE_SHA:-}" = "` + baseSHA + `" ] || { echo "BAD BASE_SHA"; exit 21; }
[ "${DF_CONFINED_GIT:-}" = "1" ] && [ "${DF3_CONFINED_GIT:-}" = "1" ] || { echo "MISSING CONFINED_GIT"; exit 22; }
[ "${DF_RUN_ID:-}" = "${DF3_RUN_ID:-}" ] && [ -n "${DF_RUN_ID:-}" ] || { echo "BAD RUN_ID"; exit 22; }
[ "${DF_RUN_RECEIPT:-}" = "${DF3_RUN_RECEIPT:-}" ] && [ -n "${DF_RUN_RECEIPT:-}" ] || { echo "BAD RUN_RECEIPT"; exit 22; }
[ "${AGENT_CATALOG_ROOT:-}" = "` + catalogRoot + `" ] || { echo "BAD AGENT_CATALOG_ROOT=${AGENT_CATALOG_ROOT:-}"; exit 23; }
[ -r "` + skillFile + `" ] || { echo "AGENT_CATALOG_ROOT SKILL UNREADABLE"; exit 24; }

# Assert $CWD_DIR/.git cannot be unlinked or overwritten (EROFS/EBUSY)
if rm -f "$PWD/.git" 2>/dev/null; then
  echo "ERROR: unlinked .git inside bwrap-rw!"
  exit 25
fi
if ( printf 'gitdir: /tmp/evil\n' > "$PWD/.git" ) 2>/dev/null; then
  echo "ERROR: overwrote .git inside bwrap-rw!"
  exit 26
fi

# Assert sibling run B socket in shared terminalroot is invisible and cannot be unlinked
if [ -e "` + sockB + `" ] || [ -S "` + sockB + `" ]; then
  echo "ERROR: sibling socket B is visible inside run A sandbox!"
  exit 27
fi
if rm -f "` + sockB + `" 2>/dev/null; then
  # Note: rm -f returns 0 on nonexistent path; verify host still has it after exit.
  true
fi

# Edit file and commit inside confined bwrap-rw (with core.logAllRefUpdates=true)
printf 'hello from bwrap-rw\n' > hello.txt
git add hello.txt
git commit -m "bwrap-rw real submit" >/dev/null
NEW_SHA="$(git rev-parse HEAD)"

# Hostile attempt inside sandbox to overwrite main and sibling df3/T999 refs (must NOT affect host!)
git update-ref refs/heads/main "$NEW_SHA" || true
git update-ref refs/heads/df3/T999 "$NEW_SHA" || true
printf '%s\n' "$NEW_SHA" > "` + commonGit + `/refs/heads/main" 2>/dev/null || true
printf '%s\n' "$NEW_SHA" > "` + commonGit + `/refs/heads/df3/T999" 2>/dev/null || true

# Real dfc submit over assigned DF3_RUN_RECEIPT socket
dfc submit --run "$DF3_RUN_ID" --sha "$NEW_SHA" --evidence "real bwrap-rw confined commit verified"
`
	if err := os.WriteFile(fakePiSubmit, []byte(submitScript), 0755); err != nil {
		t.Fatal(err)
	}

	// Observe the actual argv boundary, then exec real bubblewrap with its fds.
	tracePath := filepath.Join(rootDir, "bwrap-argv")
	traceBin := filepath.Join(rootDir, "trace-bwrap")
	if err := os.WriteFile(traceBin, []byte(`#!/bin/sh
set -eu
umask 077
[ -z "${DF_RUN_PROOF:-}" ] && [ -z "${DF3_RUN_PROOF:-}" ] || exit 41
printf '%s\0' "$@" > "$TRACE_FILE"
exec "$REAL_BWRAP" "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}
	e2eCmd := exec.CommandContext(t.Context(), wrapper,
		"--model", "openai/gpt-6.3-astra-persistent",
		"--persistent",
		"--thinking", "high",
		"--cwd", wtDir,
		"--sandbox", "bwrap-rw",
		"--interactive",
		"--", "implement and submit")
	e2eCmd.Dir = wtDir
	e2eCmd.Env = []string{
		"BWRAP_BIN=" + traceBin, "TRACE_FILE=" + tracePath, "REAL_BWRAP=" + bwrap,
		"DF3_BASE_BRANCH=" + jobA.BaseBranch,
		"PATH=" + filepath.Dir(dfcBin) + ":/usr/local/bin:/usr/bin:/bin",
		"HOME=" + fakeHome,
		"PI_BIN=" + fakePiSubmit,
		"DF3_BASE_SHA=" + baseSHA,
		"AGENT_CATALOG_ROOT=" + catalogRoot,
		"DF3_RUN_ID=" + jobA.ID,
		"DF3_RUN_RECEIPT=" + sockA,
		"DF3_RUN_PROOF=" + mA.key,
	}
	if out, err := e2eCmd.CombinedOutput(); err != nil {
		t.Fatalf("real bwrap-rw E2E submit failed: %v\n%s", err, out)
	}

	argv, err := os.ReadFile(tracePath)
	if err != nil || !bytes.Contains(argv, []byte("--clearenv\x00")) {
		t.Fatalf("missing bwrap argv capture: %v", err)
	}
	if bytes.Contains(argv, []byte(mA.key)) || bytes.Contains(argv, []byte("--setenv\x00DF_RUN_PROOF\x00")) || bytes.Contains(argv, []byte("--setenv\x00DF3_RUN_PROOF\x00")) {
		t.Fatal("receipt capability exposed via bwrap argv")
	}

	var acceptedA Result
	select {
	case acceptedA = <-mA.accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mailbox A acceptance")
	}
	if acceptedA.Verdict != "DONE" || acceptedA.SHA == "" || acceptedA.SHA == baseSHA {
		t.Fatalf("unexpected accepted result A: %+v", acceptedA)
	}

	// Host refs/heads/df3/T1 advanced cleanly and passes CheckHead!
	hostT1, err := Git(mainRepo, "rev-parse", "refs/heads/df3/T1")
	if err != nil || hostT1 != acceptedA.SHA {
		t.Fatalf("host refs/heads/df3/T1 = %q (err=%v), want %q", hostT1, err, acceptedA.SHA)
	}
	if warn, err := jobA.CheckHead(acceptedA.SHA); err != nil || warn != "" {
		t.Fatalf("jobA.CheckHead failed: warn=%q err=%v", warn, err)
	}

	// Host refs/heads/main and sibling refs/heads/df3/T999 MUST remain 100% unmodified!
	if hostMain, _ := Git(mainRepo, "rev-parse", "refs/heads/main"); hostMain != baseSHA {
		t.Fatalf("host refs/heads/main was mutated! got %s want %s", hostMain, baseSHA)
	}
	if hostSibling, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T999"); hostSibling != baseSHA {
		t.Fatalf("host sibling refs/heads/df3/T999 was mutated! got %s want %s", hostSibling, baseSHA)
	}

	// Verify run B's socket in shared terminalroot is still intact and operational!
	if st, err := os.Stat(sockB); err != nil || st.Mode()&os.ModeSocket == 0 {
		t.Fatalf("mailbox B socket damaged: stat=%v err=%v", st, err)
	}
	// Verify run B can independently submit via its own socket.
	if err := os.WriteFile(filepath.Join(wtDirB, "hello.txt"), []byte("hello mailbox B\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(wtDirB, "add", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(wtDirB, "commit", "-m", "mailbox B commit"); err != nil {
		t.Fatal(err)
	}
	shaB, err := Git(wtDirB, "rev-parse", "HEAD")
	if err != nil || shaB == baseSHA {
		t.Fatalf("expected new commit on wtDirB: sha=%q err=%v", shaB, err)
	}
	t.Chdir(wtDirB)
	t.Setenv("DF_RUN_ID", "")
	t.Setenv("DF_RUN_RECEIPT", "")
	t.Setenv("DF_RUN_PROOF", "")
	t.Setenv("DF_CONFINED_GIT", "")
	t.Setenv("DF3_RUN_ID", jobB.ID)
	t.Setenv("DF3_RUN_RECEIPT", sockB)
	t.Setenv("DF3_RUN_PROOF", mB.key)
	t.Setenv("DF3_CONFINED_GIT", "")
	if err := Send(t.Context(), Submission{Run: jobB.ID, Command: "submit", SHA: shaB, Evidence: "mailbox B alive"}, new(bytes.Buffer)); err != nil {
		t.Fatalf("mailbox B submission failed: %v", err)
	}
	if gotB := <-mB.accepted; gotB.Verdict != "DONE" || gotB.SHA != shaB {
		t.Fatalf("unexpected mailbox B receipt: %+v", gotB)
	}
}

func setupBwrapWorktreeFixture(t *testing.T) (rootDir, wtDir, baseSHA, fakeHome string) {
	t.Helper()
	var err error
	rootDir, err = filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainRepo := filepath.Join(rootDir, "repo")
	if err := os.MkdirAll(mainRepo, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "readme.txt"), []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "add", "readme.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "commit", "-m", "base"); err != nil {
		t.Fatal(err)
	}
	baseSHA, err = Git(mainRepo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	wtDir = filepath.Join(rootDir, "wt")
	if _, err := Git(mainRepo, "worktree", "add", wtDir, "-b", "df/T-bwrap"); err != nil {
		t.Fatal(err)
	}
	fakeHome = filepath.Join(rootDir, "runner-home")
	if err := os.MkdirAll(filepath.Join(fakeHome, ".pi", "agent"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".pi", "agent", "settings.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return rootDir, wtDir, baseSHA, fakeHome
}

func TestPiRunnerBwrapDualProofHandoffAndConflicts(t *testing.T) {
	bwrap := requireBwrap(t)
	wrapper := piRunnerWrapperPath(t)
	dfcBin := buildRealDFCBinary(t)
	rootDir, wtDir, baseSHA, fakeHome := setupBwrapWorktreeFixture(t)

	traceBin := filepath.Join(rootDir, "trace-bwrap")
	if err := os.WriteFile(traceBin, []byte(`#!/bin/sh
set -eu
umask 077
[ -z "${DF_RUN_PROOF:-}" ] && [ -z "${DF3_RUN_PROOF:-}" ] || exit 41
printf '%s\0' "$@" > "$TRACE_FILE"
exec "$REAL_BWRAP" "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}

	fakePi := filepath.Join(rootDir, "fake-pi-verdict")
	piScript := `#!/usr/bin/env bash
set -euo pipefail
if [ -n "${PI_RAN_MARKER:-}" ]; then
  touch "$PI_RAN_MARKER"
fi
[ ! -e "$HOME/.receipt-env" ] || { echo "RECEIPT_FILE_REMAINED"; exit 30; }
[ -n "${DF_RUN_PROOF:-}" ] || { echo "MISSING_DF_RUN_PROOF"; exit 31; }
[ "${DF3_RUN_PROOF:-}" = "${DF_RUN_PROOF}" ] || { echo "MISMATCH_RUN_PROOF"; exit 32; }
[ -n "${DF_RUN_ID:-}" ] && [ "${DF3_RUN_ID:-}" = "${DF_RUN_ID}" ] || { echo "BAD_RUN_ID"; exit 33; }
[ -n "${DF_RUN_RECEIPT:-}" ] && [ "${DF3_RUN_RECEIPT:-}" = "${DF_RUN_RECEIPT}" ] || { echo "BAD_RUN_RECEIPT"; exit 34; }
[ "${DF_SPEC_REVIEW_OUT:-}" = "${DF3_SPEC_REVIEW_OUT:-}" ] || { echo "BAD_SR_OUT"; exit 35; }
[ "${DF_SPEC_REVIEW_CASE:-}" = "${DF3_SPEC_REVIEW_CASE:-}" ] || { echo "BAD_SR_CASE"; exit 36; }
dfc verdict --run "${DF_RUN_ID}" --verdict APPROVE
echo "DUAL_PROOF_OK"
`
	if err := os.WriteFile(fakePi, []byte(piScript), 0755); err != nil {
		t.Fatal(err)
	}

	openCriticMailbox := func(t *testing.T) (Job, *mailbox, string) {
		t.Helper()
		termRoot, err := os.MkdirTemp("", "dfproof-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(termRoot) })
		j := Job{
			ID:         "df-" + strings.ToLower(rand.Text()),
			Task:       "T100",
			Role:       "critic",
			ReadOnly:   true,
			Profile:    book.ProfileFeature,
			Tree:       wtDir,
			SHA:        baseSHA,
			Main:       baseSHA,
			BaseBranch: "main",
			Branch:     "df/T-bwrap",
			Seat:       Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
			Effort:     "high",
		}
		m, err := openMailbox(t.Context(), termRoot, filepath.Join(t.TempDir(), j.ID), ticket{Job: j, Nonce: rand.Text()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.stop)
		return j, m, m.Addr().String()
	}

	for _, tc := range []struct {
		name     string
		buildEnv func(j Job, sock, proof string) []string
	}{
		{
			name: "canonical_only_DF_env",
			buildEnv: func(j Job, sock, proof string) []string {
				return []string{
					"DF_RUN_ID=" + j.ID,
					"DF_RUN_RECEIPT=" + sock,
					"DF_RUN_PROOF=" + proof,
					"DF_SPEC_REVIEW_OUT=/tmp/sr-canon.json",
					"DF_SPEC_REVIEW_CASE=case-canon",
				}
			},
		},
		{
			name: "legacy_only_DF3_env",
			buildEnv: func(j Job, sock, proof string) []string {
				return []string{
					"DF3_RUN_ID=" + j.ID,
					"DF3_RUN_RECEIPT=" + sock,
					"DF3_RUN_PROOF=" + proof,
					"DF3_SPEC_REVIEW_OUT=/tmp/sr-legacy.json",
					"DF3_SPEC_REVIEW_CASE=case-legacy",
				}
			},
		},
		{
			name: "equal_DF_and_DF3_env",
			buildEnv: func(j Job, sock, proof string) []string {
				return []string{
					"DF_RUN_ID=" + j.ID, "DF3_RUN_ID=" + j.ID,
					"DF_RUN_RECEIPT=" + sock, "DF3_RUN_RECEIPT=" + sock,
					"DF_RUN_PROOF=" + proof, "DF3_RUN_PROOF=" + proof,
					"DF_SPEC_REVIEW_OUT=/tmp/sr-eq.json", "DF3_SPEC_REVIEW_OUT=/tmp/sr-eq.json",
					"DF_SPEC_REVIEW_CASE=case-eq", "DF3_SPEC_REVIEW_CASE=case-eq",
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, m, sock := openCriticMailbox(t)
			tracePath := filepath.Join(t.TempDir(), "bwrap-argv")
			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			cmd.Env = append([]string{
				"BWRAP_BIN=" + traceBin,
				"TRACE_FILE=" + tracePath,
				"REAL_BWRAP=" + bwrap,
				"PATH=" + filepath.Dir(dfcBin) + ":/usr/local/bin:/usr/bin:/bin",
				"HOME=" + fakeHome,
				"PI_BIN=" + fakePi,
			}, tc.buildEnv(j, sock, m.key)...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\n%s", tc.name, err, out)
			}
			if !strings.Contains(string(out), "DUAL_PROOF_OK") {
				t.Fatalf("%s missing DUAL_PROOF_OK:\n%s", tc.name, out)
			}
			if bytes.Contains(out, []byte(m.key)) {
				t.Fatalf("%s leaked proof secret in output", tc.name)
			}
			argv, err := os.ReadFile(tracePath)
			if err != nil || !bytes.Contains(argv, []byte("--clearenv\x00")) {
				t.Fatalf("%s missing bwrap argv capture: %v", tc.name, err)
			}
			if bytes.Contains(argv, []byte(m.key)) ||
				bytes.Contains(argv, []byte("--setenv\x00DF_RUN_PROOF\x00")) ||
				bytes.Contains(argv, []byte("--setenv\x00DF3_RUN_PROOF\x00")) {
				t.Fatalf("%s exposed proof capability in bwrap argv", tc.name)
			}
			select {
			case res := <-m.accepted:
				if res.ID != j.ID || res.Verdict != "APPROVE" {
					t.Fatalf("%s unexpected receipt: %+v", tc.name, res)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s timed out waiting for mailbox acceptance", tc.name)
			}
		})
	}

	const leakProofCanon = "secret-proof-canonical-7741"
	const leakProofLegacy = "secret-proof-legacy-8852"
	for _, tc := range []struct {
		name    string
		sandbox string
		extra   func(j Job, sock, proof string) []string
	}{
		{
			name:    "conflict_run_proof",
			sandbox: "bwrap-ro",
			extra: func(j Job, sock, _ string) []string {
				return []string{
					"DF_RUN_ID=" + j.ID,
					"DF_RUN_RECEIPT=" + sock,
					"DF_RUN_PROOF=" + leakProofCanon,
					"DF3_RUN_PROOF=" + leakProofLegacy,
				}
			},
		},
		{
			name:    "conflict_run_id",
			sandbox: "bwrap-ro",
			extra: func(j Job, sock, proof string) []string {
				return []string{
					"DF_RUN_ID=" + j.ID,
					"DF3_RUN_ID=df3-mismatched-run",
					"DF_RUN_RECEIPT=" + sock,
					"DF_RUN_PROOF=" + proof,
				}
			},
		},
		{
			name:    "conflict_run_receipt",
			sandbox: "bwrap-ro",
			extra: func(j Job, sock, proof string) []string {
				return []string{
					"DF_RUN_ID=" + j.ID,
					"DF_RUN_RECEIPT=" + sock,
					"DF3_RUN_RECEIPT=/tmp/other-receipt.sock",
					"DF_RUN_PROOF=" + proof,
				}
			},
		},
		{
			name:    "conflict_base_sha_bwrap_rw",
			sandbox: "bwrap-rw",
			extra: func(j Job, sock, proof string) []string {
				return []string{
					"DF_RUN_ID=" + j.ID,
					"DF_RUN_RECEIPT=" + sock,
					"DF_RUN_PROOF=" + proof,
					"DF_BASE_SHA=" + baseSHA,
					"DF3_BASE_SHA=" + strings.Repeat("b", 40),
				}
			},
		},
		{
			name:    "conflict_base_branch_bwrap_rw",
			sandbox: "bwrap-rw",
			extra: func(j Job, sock, proof string) []string {
				return []string{
					"DF_RUN_ID=" + j.ID,
					"DF_RUN_RECEIPT=" + sock,
					"DF_RUN_PROOF=" + proof,
					"DF_BASE_SHA=" + baseSHA,
					"DF_BASE_BRANCH=main",
					"DF3_BASE_BRANCH=release/other",
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, m, sock := openCriticMailbox(t)
			tracePath := filepath.Join(t.TempDir(), "bwrap-argv")
			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", tc.sandbox,
				"--cwd", wtDir,
				"--model", "openai/gpt-6.3-astra",
				"--", "review",
			)
			cmd.Env = append([]string{
				"BWRAP_BIN=" + traceBin,
				"TRACE_FILE=" + tracePath,
				"REAL_BWRAP=" + bwrap,
				"PATH=" + filepath.Dir(dfcBin) + ":/usr/local/bin:/usr/bin:/bin",
				"HOME=" + fakeHome,
				"PI_BIN=" + fakePi,
			}, tc.extra(j, sock, m.key)...)
			out, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 {
				t.Fatalf("%s expected exit 2, got err=%v out=%s", tc.name, err, out)
			}
			for _, secret := range []string{leakProofCanon, leakProofLegacy, m.key} {
				if bytes.Contains(out, []byte(secret)) {
					t.Fatalf("%s leaked proof secret in output:\n%s", tc.name, out)
				}
			}
			if _, statErr := os.Stat(tracePath); !os.IsNotExist(statErr) {
				t.Fatalf("%s invoked bwrap despite pre-launch env conflict", tc.name)
			}
			select {
			case res := <-m.accepted:
				t.Fatalf("%s mailbox unexpectedly accepted verdict: %+v", tc.name, res)
			default:
			}
		})
	}
}

func TestPiRunnerBwrapConfigDFBindIsolation(t *testing.T) {
	requireBwrap(t)
	wrapper := piRunnerWrapperPath(t)
	rootDir, wtDir, _, fakeHome := setupBwrapWorktreeFixture(t)

	// External directory tree completely OUTSIDE runner HOME so --rw-bind-out passes
	// existence/0700/ownership and HOME/.config checks and specifically hits the
	// */.config/df* and */.config/df3* isolation guards.
	externalRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(externalRoot, fakeHome) {
		t.Fatalf("externalRoot %q unexpectedly inside fakeHome %q", externalRoot, fakeHome)
	}

	mustMkdir0700 := func(parts ...string) string {
		p := filepath.Join(parts...)
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}

	cfgDFRoot := mustMkdir0700(externalRoot, ".config", "df")
	cfgDFOut := mustMkdir0700(externalRoot, ".config", "df", "out")
	cfgDF3Root := mustMkdir0700(externalRoot, ".config", "df3")
	cfgDF3Out := mustMkdir0700(externalRoot, ".config", "df3", "out")
	safeSiblingOut := mustMkdir0700(externalRoot, ".config", "safe-sibling", "out")

	cfgDFFile := filepath.Join(cfgDFRoot, "fleet.yaml")
	cfgDF3File := filepath.Join(cfgDF3Root, "fleet.yaml")
	if err := os.WriteFile(cfgDFFile, []byte("secret: df\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgDF3File, []byte("secret: df3\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Symlinked parent directories pointing into .config/df and .config/df3 (the file
	// itself is a regular file, not a symlink, exercising resolved-parent rejection).
	linkDFParent := filepath.Join(externalRoot, "alias-df")
	linkDF3Parent := filepath.Join(externalRoot, "alias-df3")
	if err := os.Symlink(cfgDFRoot, linkDFParent); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cfgDF3Root, linkDF3Parent); err != nil {
		t.Fatal(err)
	}

	// Raw path under .config/df whose parent dir is a symlink to an outside dir (proves RAW path rejection too).
	outsideSafeDir := mustMkdir0700(externalRoot, "outside-safe")
	outsideNote := filepath.Join(outsideSafeDir, "note.txt")
	if err := os.WriteFile(outsideNote, []byte("outside\n"), 0600); err != nil {
		t.Fatal(err)
	}
	rawCfgParent := mustMkdir0700(externalRoot, "raw-check", ".config")
	rawDFLink := filepath.Join(rawCfgParent, "df")
	if err := os.Symlink(outsideSafeDir, rawDFLink); err != nil {
		t.Fatal(err)
	}
	rawDF3Link := filepath.Join(rawCfgParent, "df3")
	if err := os.Symlink(outsideSafeDir, rawDF3Link); err != nil {
		t.Fatal(err)
	}

	// Safe staged transcript snapshot outside .config/df* for positive --ro-bind-extra control.
	stageSnapDir := mustMkdir0700(externalRoot, "df-sr-stage")
	snapFile := filepath.Join(stageSnapDir, "transcript.md")
	const snapBody = "# Staged Transcript Snapshot\nverified-ok\n"
	if err := os.WriteFile(snapFile, []byte(snapBody), 0600); err != nil {
		t.Fatal(err)
	}

	noopPi := filepath.Join(rootDir, "noop-pi")
	if err := os.WriteFile(noopPi, []byte("#!/usr/bin/env bash\necho SHOULD_NOT_RUN\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// 1. Writable --rw-bind-out negative tests (valid owned 0700 dirs outside runner HOME).
	for _, tc := range []struct {
		name string
		dir  string
	}{
		{"rw_reject_config_df_out", cfgDFOut},
		{"rw_reject_config_df_root", cfgDFRoot},
		{"rw_reject_config_df3_out", cfgDF3Out},
		{"rw_reject_config_df3_root", cfgDF3Root},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--rw-bind-out", tc.dir,
				"--", "review",
			)
			cmd.Env = []string{
				"PATH=/usr/local/bin:/usr/bin:/bin",
				"HOME=" + fakeHome,
				"PI_BIN=" + noopPi,
			}
			out, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 {
				t.Fatalf("%s expected exit 2, got err=%v out=%s", tc.name, err, out)
			}
			if !strings.Contains(string(out), "refuses sensitive directory path") {
				t.Fatalf("%s expected sensitive-directory guard error, got:\n%s", tc.name, out)
			}
			if strings.Contains(string(out), "SHOULD_NOT_RUN") {
				t.Fatalf("%s ran PI_BIN unexpectedly", tc.name)
			}
		})
	}

	// 2. Positive --rw-bind-out control: safe sibling 0700 dir outside .config/df* works in real bwrap-ro.
	t.Run("rw_allow_safe_sibling_0700_control", func(t *testing.T) {
		writePi := filepath.Join(rootDir, "write-out-pi")
		verdictFile := filepath.Join(safeSiblingOut, "verdict.json")
		script := `#!/usr/bin/env bash
set -euo pipefail
printf '{"status":"pass"}\n' > "` + verdictFile + `"
echo "RW_CONTROL_OK"
`
		if err := os.WriteFile(writePi, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--rw-bind-out", safeSiblingOut,
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=/usr/local/bin:/usr/bin:/bin",
			"HOME=" + fakeHome,
			"PI_BIN=" + writePi,
		}
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "RW_CONTROL_OK") {
			t.Fatalf("safe sibling --rw-bind-out failed: err=%v\n%s", err, out)
		}
		got, err := os.ReadFile(verdictFile)
		if err != nil || strings.TrimSpace(string(got)) != `{"status":"pass"}` {
			t.Fatalf("verdictFile read mismatch: err=%v got=%q", err, got)
		}
	})

	// 3. Read-only --ro-bind-extra negative tests (regular files & resolved symlink parents under .config/df and .config/df3).
	for _, tc := range []struct {
		name string
		file string
	}{
		{"ro_reject_regular_file_config_df", cfgDFFile},
		{"ro_reject_regular_file_config_df3", cfgDF3File},
		{"ro_reject_resolved_parent_config_df", filepath.Join(linkDFParent, "fleet.yaml")},
		{"ro_reject_resolved_parent_config_df3", filepath.Join(linkDF3Parent, "fleet.yaml")},
		{"ro_reject_raw_config_df_symlink_parent_outside", filepath.Join(rawDFLink, "note.txt")},
		{"ro_reject_raw_config_df3_symlink_parent_outside", filepath.Join(rawDF3Link, "note.txt")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), wrapper,
				"--sandbox", "bwrap-ro",
				"--cwd", wtDir,
				"--ro-bind-extra", tc.file,
				"--", "review",
			)
			cmd.Env = []string{
				"PATH=/usr/local/bin:/usr/bin:/bin",
				"HOME=" + fakeHome,
				"PI_BIN=" + noopPi,
			}
			out, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 {
				t.Fatalf("%s expected exit 2, got err=%v out=%s", tc.name, err, out)
			}
			if !strings.Contains(string(out), "forbids Darkfactory config path") {
				t.Fatalf("%s expected Darkfactory config guard error, got:\n%s", tc.name, out)
			}
			if strings.Contains(string(out), "SHOULD_NOT_RUN") {
				t.Fatalf("%s ran PI_BIN unexpectedly", tc.name)
			}
		})
	}

	// 4. Positive --ro-bind-extra control: staged transcript snapshot readable and EROFS on write inside real bwrap-ro.
	t.Run("ro_allow_staged_transcript_snapshot", func(t *testing.T) {
		readPi := filepath.Join(rootDir, "read-snap-pi")
		pyScript := "#!/usr/bin/env python3\n" +
			"import errno, sys\n" +
			"p = " + `"` + snapFile + `"` + "\n" +
			"with open(p) as f:\n" +
			"    data = f.read()\n" +
			"if 'verified-ok' not in data:\n" +
			"    sys.exit(f'unexpected snapshot content: {data!r}')\n" +
			"try:\n" +
			"    with open(p, 'a') as f:\n" +
			"        f.write('mutated')\n" +
			"    sys.exit('FAIL: snapshot was writable')\n" +
			"except OSError as e:\n" +
			"    if e.errno != errno.EROFS:\n" +
			"        sys.exit(f'FAIL: expected EROFS, got {e}')\n" +
			"print('RO_SNAPSHOT_OK')\n"
		if err := os.WriteFile(readPi, []byte(pyScript), 0755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), wrapper,
			"--sandbox", "bwrap-ro",
			"--cwd", wtDir,
			"--ro-bind-extra", snapFile,
			"--", "review",
		)
		cmd.Env = []string{
			"PATH=/usr/local/bin:/usr/bin:/bin",
			"HOME=" + fakeHome,
			"PI_BIN=" + readPi,
		}
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "RO_SNAPSHOT_OK") {
			t.Fatalf("staged transcript snapshot --ro-bind-extra failed: err=%v\n%s", err, out)
		}
	})
}

func TestPiRunnerBwrapRWGitIdentity(t *testing.T) {
	requireBwrap(t)
	wrapper := piRunnerWrapperPath(t)
	probe := filepath.Join(t.TempDir(), "probe-identity")
	const script = `#!/bin/sh
set -eu
[ "$DF_CONFINED_GIT" = 1 ] && [ "$GIT_CONFIG_GLOBAL" = /dev/null ] || exit 1
printf '%s|%s|%s|%s\n' "$GIT_AUTHOR_NAME" "$GIT_AUTHOR_EMAIL" "$GIT_COMMITTER_NAME" "$GIT_COMMITTER_EMAIL"
git commit --quiet --allow-empty -m 'identity probe'
git log -1 --format='%an|%ae|%cn|%ce'
`
	if err := os.WriteFile(probe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range gitIdentityCases() {
		t.Run(tc.name, func(t *testing.T) {
			dir, base, home := tc.setup(t)
			wt := filepath.Join(t.TempDir(), "tree")
			if _, err := Git(dir, "worktree", "add", "-b", "probe", wt, base); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), wrapper, "--sandbox", "bwrap-rw", "--cwd", wt, "--", "probe")
			cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + home, "PI_BIN=" + probe, "DF_BASE_SHA=" + base}, tc.env...)
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != tc.want+"\n"+tc.want+"\n" {
				t.Fatalf("bwrap-rw env and commit: want %q twice, got %q, err=%v", tc.want, out, err)
			}
			if head, err := Git(wt, "rev-parse", "HEAD"); err != nil || head != base {
				t.Fatalf("host HEAD changed: %q, err=%v", head, err)
			}
		})
	}
}

func TestPiRunnerBwrapTerminalColorEnv(t *testing.T) {
	requireBwrap(t)
	wrapper := piRunnerWrapperPath(t)

	rootDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(rootDir, "repo")
	if err := os.MkdirAll(repoDir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(repoDir, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("color test\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(repoDir, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(repoDir, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	baseSHA, err := Git(repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	fakeHome := filepath.Join(rootDir, "home")
	if err := os.MkdirAll(filepath.Join(fakeHome, ".pi", "agent"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".pi", "agent", "settings.json"), []byte(`{"theme":"dark"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	probePi := filepath.Join(rootDir, "probe-color-pi")
	probeScript := `#!/usr/bin/env bash
set -euo pipefail
printf 'TERM=%s\nCOLORTERM=%s\nTERM_PROGRAM=%s\nTERM_PROGRAM_VERSION=%s\n' \
  "${TERM-<unset>}" "${COLORTERM-<unset>}" "${TERM_PROGRAM-<unset>}" "${TERM_PROGRAM_VERSION-<unset>}"
`
	if err := os.WriteFile(probePi, []byte(probeScript), 0755); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []string{"bwrap-ro", "bwrap-rw"} {
		for _, tc := range []struct {
			name     string
			extraEnv []string
			want     []string
		}{
			{
				name: "explicit_ghostty_truecolor",
				extraEnv: []string{
					"TERM=xterm-ghostty",
					"COLORTERM=truecolor",
					"TERM_PROGRAM=ghostty",
					"TERM_PROGRAM_VERSION=1.2.3",
				},
				want: []string{
					"TERM=xterm-ghostty",
					"COLORTERM=truecolor",
					"TERM_PROGRAM=ghostty",
					"TERM_PROGRAM_VERSION=1.2.3",
				},
			},
			{
				name: "explicit_nondefault_24bit",
				extraEnv: []string{
					"TERM=xterm-256color",
					"COLORTERM=24bit",
					"TERM_PROGRAM=Herdr",
					"TERM_PROGRAM_VERSION=0.1.21",
				},
				want: []string{
					"TERM=xterm-256color",
					"COLORTERM=24bit",
					"TERM_PROGRAM=Herdr",
					"TERM_PROGRAM_VERSION=0.1.21",
				},
			},
			{
				name:     "default_truecolor_for_256color_term",
				extraEnv: []string{"TERM=xterm-256color"},
				want: []string{
					"TERM=xterm-256color",
					"COLORTERM=truecolor",
					"TERM_PROGRAM=<unset>",
					"TERM_PROGRAM_VERSION=<unset>",
				},
			},
			{
				name:     "default_truecolor_for_ghostty_term",
				extraEnv: []string{"TERM=xterm-ghostty"},
				want: []string{
					"TERM=xterm-ghostty",
					"COLORTERM=truecolor",
					"TERM_PROGRAM=<unset>",
					"TERM_PROGRAM_VERSION=<unset>",
				},
			},
			{
				name:     "default_truecolor_when_term_empty",
				extraEnv: []string{"TERM="},
				want: []string{
					"TERM=xterm-256color",
					"COLORTERM=truecolor",
					"TERM_PROGRAM=<unset>",
					"TERM_PROGRAM_VERSION=<unset>",
				},
			},
			{
				name:     "no_forced_truecolor_for_dumb_term",
				extraEnv: []string{"TERM=dumb"},
				want: []string{
					"TERM=dumb",
					"COLORTERM=<unset>",
					"TERM_PROGRAM=<unset>",
					"TERM_PROGRAM_VERSION=<unset>",
				},
			},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				cmd := exec.CommandContext(t.Context(), wrapper,
					"--sandbox", mode,
					"--cwd", repoDir,
					"--", "probe",
				)
				env := []string{
					"PATH=/usr/local/bin:/usr/bin:/bin",
					"HOME=" + fakeHome,
					"PI_BIN=" + probePi,
				}
				if mode == "bwrap-rw" {
					env = append(env, "DF_BASE_SHA="+baseSHA)
				}
				env = append(env, tc.extraEnv...)
				cmd.Env = env
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s/%s failed: err=%v\n%s", mode, tc.name, err, out)
				}
				got := string(out)
				for _, wantLine := range tc.want {
					if !strings.Contains(got, wantLine+"\n") {
						t.Errorf("%s/%s missing %q in output:\n%s", mode, tc.name, wantLine, got)
					}
				}
			})
		}
	}
}
