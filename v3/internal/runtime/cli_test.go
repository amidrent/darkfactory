package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"df3/internal/book"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fourAgents() []Seat {
	return []Seat{{"codex", "openai", "gpt-6.3-astra"}, {"devin", "devin", "swe-2.1"}, {"pi", "openai", "gpt-6.3-astra"}, {"agy", "google", "gemini-4-neon"}}
}
func cliJob(t *testing.T, seat Seat, role string) (Gateway, Job) {
	t.Helper()
	tree, sha := repo(t)
	if _, err := Git(tree, "switch", "-c", "df3/T11"); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	root, err := os.MkdirTemp("", "d3rcpt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	g := Gateway{Interactive: &Interactive{Root: root, Home: home}, Dir: t.TempDir(), Runner: "/usr/bin/false", Space: "sp-qa", Scope: []string{"unit.cjs", "new.txt"}, Wall: 25 * time.Second, Idle: 15 * time.Second}
	// Quick workers use their native PTY or, for local Pi, the confined runner.
	j := Job{Seat: seat, Pool: fourAgents(), Role: role, Task: "T11", Profile: book.ProfileQuick, Effort: "persistent", ID: "df3-" + strings.ToLower(rand.Text()), Tree: tree, SHA: sha, Main: sha, BaseBranch: "main", Branch: "df3/T11", ReadOnly: role != "worker", Scope: g.Scope, DataOnly: "Private intake text"}
	return g, j
}

var stage5TestDocs = []string{
	"review/SKILL.md",
	"review/vendor/skills/engineering/review/references/behavior.md",
	"review/vendor/skills/engineering/review/references/tests-and-standards.md",
	"code-quality/SKILL.md",
}

func writeCatalogFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func makeStage5Catalog(t *testing.T, root string) string {
	t.Helper()
	target := filepath.Join("releases", strings.Repeat("a", 40))
	release := filepath.Join(root, target)
	for _, rel := range stage5TestDocs {
		writeCatalogFile(t, filepath.Join(release, "library/ops", rel), rel)
	}
	if err := os.Symlink(target, filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	return release
}

func TestStage5ReviewPrompts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_CATALOG_ROOT", "")
	root := t.TempDir()
	release := makeStage5Catalog(t, root)
	runner := filepath.Join(t.TempDir(), "pi-runner")
	if err := os.WriteFile(runner, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	j := Job{Task: "T5", Tree: t.TempDir(), ReadOnly: true, Effort: "high", Seat: pool[1]}
	const rule = "P2 nits NEVER block APPROVE"
	for _, role := range []string{"spec_critic", "critic", "arbiter"} {
		j.Role = role
		l, err := newLaunch(j, Interactive{})
		if err != nil {
			t.Fatal(err)
		}
		prompt := l.Argv[len(l.Argv)-1]
		if !strings.Contains(prompt, rule) || strings.Contains(prompt, ".md") || strings.Contains(prompt, "AGENT_CATALOG_ROOT") {
			t.Fatalf("%s without catalog: %s", role, prompt)
		}
	}

	t.Setenv("AGENT_CATALOG_ROOT", root)
	pi := Seat{"pi", "openai", "gpt-6.3-astra"}
	for _, tc := range []struct {
		name     string
		seat     Seat
		cfg      Interactive
		confined bool
	}{
		{"agy", pool[1], Interactive{}, false},
		{"native_codex", pool[0], Interactive{}, false},
		{"pi", pi, Interactive{PiRunnerBin: runner}, true},
		{"codex_via_pi", pool[0], Interactive{CodexBackend: CodexBackendPi, PiRunnerBin: runner}, true},
		{"external_read_only", pi, Interactive{Machine: "remote", ExternalSandbox: true, PiRunnerBin: runner}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := j
			job.Seat = tc.seat
			if tc.cfg.ExternalSandbox {
				job.Profile = book.ProfileHardened
			}
			base := filepath.Join(release, "library/ops")
			if tc.confined {
				base = "~/.agents/skills"
			}
			for _, role := range []string{"spec_critic", "critic", "arbiter"} {
				job.Role = role
				l, err := newLaunch(job, tc.cfg)
				if err != nil {
					t.Fatal(err)
				}
				prompt := l.Argv[len(l.Argv)-1]
				if hasArgSeq(l.Argv, "--sandbox", "bwrap-ro") != tc.confined || !strings.Contains(prompt, rule) ||
					strings.Contains(prompt, "AGENT_CATALOG_ROOT") || strings.Contains(prompt, "/current/") || (tc.confined && strings.Contains(prompt, root)) {
					t.Fatalf("%s: unexpected review launch: %v", role, l.Argv)
				}
				for i, rel := range stage5TestDocs {
					path := filepath.Join(base, rel)
					want := (role == "spec_critic") == (i < 2)
					if strings.Contains(prompt, path) != want {
						t.Fatalf("%s: expected %q present=%v in %s", role, path, want, prompt)
					}
					if want && !tc.confined {
						if data, err := os.ReadFile(path); err != nil || string(data) != rel {
							t.Fatalf("%s: read %s: %q, %v", role, path, data, err)
						}
					}
				}
			}
		})
	}
}

func TestResolveVerifiedCatalogRejectsInvalid(t *testing.T) {
	invalid := []string{"missing_current", "directory_current", "releases_itself", "escape_current", "escape_skill", "escape_file", "directory_file"}
	for _, kind := range append(invalid, stage5TestDocs...) {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("AGENT_CATALOG_ROOT", root)
			release := makeStage5Catalog(t, root)
			current := filepath.Join(root, "current")
			ops := filepath.Join(release, "library/ops")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "missing_current":
				must(os.Remove(current))
			case "directory_current":
				must(os.Remove(current))
				must(os.Rename(release, current))
			case "releases_itself":
				must(os.Remove(current))
				must(os.Rename(filepath.Join(release, "library"), filepath.Join(root, "releases/library")))
				must(os.Symlink("releases", current))
			case "escape_current":
				must(os.Remove(current))
				must(os.Rename(release, filepath.Join(root, "releases-other")))
				must(os.Symlink("releases-other", current))
			case "escape_skill":
				// The file resolves back into ops, but its parent cannot be mirrored.
				skill := filepath.Join(ops, "code-quality")
				must(os.Rename(skill, ops+"-other"))
				must(os.Symlink(ops+"-other", skill))
				doc := filepath.Join(skill, "SKILL.md")
				must(os.Rename(doc, filepath.Join(ops, "quality.md")))
				must(os.Symlink(filepath.Join(ops, "quality.md"), doc))
			case "escape_file":
				doc := filepath.Join(ops, stage5TestDocs[1])
				must(os.Rename(doc, ops+"-other"))
				must(os.Symlink(ops+"-other", doc))
			case "directory_file":
				doc := filepath.Join(ops, stage5TestDocs[2])
				must(os.Remove(doc))
				must(os.Mkdir(doc, 0700))
			default:
				must(os.Remove(filepath.Join(ops, kind)))
			}
			gotRoot, gotRelease, configured, err := ResolveVerifiedCatalog()
			if !configured || gotRoot != "" || gotRelease != "" || err == nil || !strings.HasPrefix(err.Error(), "CATALOG_SKILL_INVALID · ") {
				t.Fatalf("invalid catalog returned (%q, %q, %t, %v)", gotRoot, gotRelease, configured, err)
			}
		})
	}
}

func TestDirectPTY(t *testing.T) {
	fakeBinDir := t.TempDir()
	fakePiRunner := filepath.Join(fakeBinDir, "pi-runner")
	if err := os.WriteFile(fakePiRunner, []byte("#!/usr/bin/env bash\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, seat := range fourAgents() {
		t.Run(seat.Provider, func(t *testing.T) {
			g, j := cliJob(t, seat, "worker")
			wantBin := seat.Provider
			if seat.Provider == "pi" {
				j.Profile = book.ProfileFeature
				g.Interactive.PiRunnerBin = fakePiRunner
				wantBin = fakePiRunner
			}
			l, err := newLaunch(j, *g.Interactive)
			if err != nil {
				t.Fatal(err)
			}
			v := ticket{Job: j, Terminal: l, Space: g.Space, Nonce: rand.Text()}
			args := v.command(map[string]string{})
			if l.Dir != j.Tree || args["cwd"] != j.Tree || l.Argv[0] != wantBin || g.TerminalName(j) != j.ID || v.labels()["herdr.space"] != g.Space || !strings.Contains(v.labels()["herdr.tab"], j.Task) {
				t.Fatal("missing terminal binding")
			}
			if seat.Provider == "pi" {
				if !l.ConfinedGit || l.Mode != CodexModePiPersistent || !slices.Contains(l.Argv, "bwrap-rw") || !slices.Contains(l.Argv, "--persistent") {
					t.Fatalf("expected confined pi-persistent launch for pi worker, got mode=%q argv=%v", l.Mode, l.Argv)
				}
			}
			for _, arg := range l.Argv {
				if strings.Contains(arg, j.DataOnly) || strings.Contains(arg, v.Nonce) || slices.Contains([]string{"--print", "--headless", "--no-skills", "--no-mcp", "--tools", "--no-context-files", "danger-full-access"}, arg) {
					t.Fatal("wrong CLI parameters")
				}
			}
			if seat.Provider == "codex" && !slices.Contains(l.Argv, "sandbox_workspace_write.network_access=true") {
				t.Fatal("codex workspace-write missing AF_UNIX receipt socket access")
			}
			if seat.Provider == "codex" && !slices.Contains(l.Argv, "features.hooks=false") {
				t.Fatal("codex native launch missing features.hooks=false to prevent interactive hook review modal")
			}
			term := terminal{Address: "t7", Name: j.ID, PID: 42, Cwd: j.Tree, State: "live", Argv: l.Argv, Labels: v.labels()}
			if !v.match(term, binding{"t7", 42}) || v.match(term, binding{"t7", 43}) {
				t.Fatal("PID binding")
			}
			for k := range v.labels() {
				term.Labels = v.labels()
				term.Labels[k] = "wrong"
				if v.match(term, binding{}) {
					t.Fatal("label drift")
				}
			}
			term.Labels = v.labels()
			term.Argv = []string{"df3", "batch"}
			if v.match(term, binding{}) {
				t.Fatal("proxy")
			}
			j.Role = "check"
			if g.TerminalName(j) != "" {
				t.Fatal("fake check PTY")
			}
		})
	}
	// Even a persistent effort hint must not enable persistent Astra on quick jobs.
	g, j := cliJob(t, Seat{Provider: "pi", Family: "openai", Model: "gpt-6.3-astra"}, "worker")
	g.Interactive.PiRunnerBin = fakePiRunner
	l, err := newLaunch(j, *g.Interactive)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{fakePiRunner, "--model", "openai/gpt-6.3-astra", "--thinking", "high", "--cwd", j.Tree, "--sandbox", "bwrap-rw", "--interactive", "--"}
	if !l.ConfinedGit || l.Mode != CodexModePiRunner || !slices.Equal(l.Argv[:len(l.Argv)-1], want) {
		t.Fatalf("expected confined non-persistent quick Pi, got %+v", l)
	}
	g.Interactive.ExternalSandbox, g.Interactive.Machine = true, "oci-worker"
	l, err = newLaunch(j, *g.Interactive)
	want = []string{"pi", "--model", "openai/gpt-6.3-astra", "--thinking", "high", "--"}
	if err != nil || l.ConfinedGit || !slices.Equal(l.Argv[:len(l.Argv)-1], want) {
		t.Fatalf("expected direct external quick Pi, got %+v, %v", l, err)
	}
}
func TestSingleUseSubmission(t *testing.T) {
	g, j := cliJob(t, pool[0], "worker")
	t.Chdir(j.Tree)
	p := filepath.Join(g.Dir, j.ID)
	m, err := openMailbox(t.Context(), g.Interactive.Root, p, ticket{Job: j, Nonce: rand.Text()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
	t.Setenv("DF3_RUN_PROOF", m.key)
	t.Setenv("DF3_RUN_ID", j.ID)
	submit := func(sha string) error {
		return Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: sha, Evidence: "tested"}, io.Discard)
	}
	if Send(t.Context(), Submission{Run: j.ID, Command: "verdict", Verdict: "APPROVE"}, io.Discard) == nil {
		t.Fatal("role escalation")
	}
	if err := os.WriteFile("new.txt", []byte(strings.Repeat("sample\n", 100000)), 0600); err != nil {
		t.Fatal(err)
	}
	if err = submit(j.SHA); err == nil || !strings.Contains(err.Error(), "DIRTY_TREE") {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "new.txt"}, {"commit", "-m", "large source"}} {
		if _, err = Git(j.Tree, args...); err != nil {
			t.Fatal(err)
		}
	}
	sha, _ := Git(j.Tree, "rev-parse", "HEAD")
	if err = submit(sha); err != nil {
		t.Fatal(err)
	}
	if r := <-m.accepted; r.SHA != sha || r.Evidence != "tested" {
		t.Fatal("receipt mismatch")
	}
	if submit(sha) == nil {
		t.Fatal("replay")
	}
}
func TestSubmissionPolicies(t *testing.T) {
	_, j := cliJob(t, pool[0], "teamlead")
	steps, err := ParseSteps([]byte("[{\"title\":\"Notes\",\"priority\":2,\"field\":\"brownfield\",\"stack\":\"LaTeX\",\"notes\":null,\"summary\":\"ok\"}]"))
	if err != nil || j.ValidatePlan(steps) != nil {
		t.Fatal("flexible plan")
	}
	for _, stack := range []string{"Python", "LaTeX", "ML", "HTML", "Markdown", "TS"} {
		steps[0].Stack = stack
		if j.ValidatePlan(steps) != nil {
			t.Fatal(stack)
		}
	}
	steps[0].NewService = true
	if j.ValidatePlan(steps) == nil {
		t.Fatal("service guard")
	}
	j.Role = "critic"
	v := Submission{Command: "verdict", Dir: j.Tree, Run: j.ID, Verdict: "APPROVE"}
	if _, err = j.validate(v); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(j.Tree, "scratch"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = j.validate(v); err == nil {
		t.Fatal("dirty critic")
	}
	j.Role = "worker"
	j.ReadOnly = false
	Git(j.Tree, "add", "scratch")
	Git(j.Tree, "commit", "-m", "scratch")
	sha, _ := Git(j.Tree, "rev-parse", "HEAD")
	if _, err = j.CheckHead(sha); err == nil {
		t.Fatal("strict scope")
	}
	j.ScopeMode = "warn"
	if w, e := j.CheckHead(sha); e != nil || w == "" {
		t.Fatal("scope warning", e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if Send(ctx, v, io.Discard) == nil {
		t.Fatal("no live socket")
	}
}
func TestBlindContext(t *testing.T) {
	g, j := cliJob(t, pool[1], "critic")
	t.Chdir(j.Tree)
	m, err := openMailbox(t.Context(), g.Interactive.Root, filepath.Join(g.Dir, j.ID), ticket{Job: j, Nonce: rand.Text()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
	t.Setenv("DF3_RUN_PROOF", m.key)
	t.Setenv("DF3_RUN_ID", j.ID)
	var out strings.Builder
	if err = Send(t.Context(), Submission{Run: j.ID, Command: "context"}, &out); err != nil {
		t.Fatal(err)
	}
	var brief Job
	if json.Unmarshal([]byte(out.String()), &brief) != nil || brief.Seat != (Seat{}) || len(brief.Pool) > 0 || strings.Contains(out.String(), j.Tree) {
		t.Fatal("critic exposure")
	}
}

func TestPrivateWorkerReceipts(t *testing.T) {
	g, j := cliJob(t, pool[1], "critic")
	t.Chdir(j.Tree)
	path := filepath.Join(g.Dir, j.ID)
	m, err := openMailbox(t.Context(), g.Interactive.Root, path, ticket{Job: j, Nonce: rand.Text()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	socket := m.Addr().String()
	t.Setenv("DF3_RUN_RECEIPT", socket)
	t.Setenv("DF3_RUN_ID", j.ID)
	other := rand.Text() + rand.Text()
	t.Setenv("DF3_RUN_PROOF", other)
	v := Submission{Run: j.ID, Command: "verdict", Verdict: "APPROVE", Dir: j.Tree}
	for _, cmd := range []string{"context", "verdict"} {
		var out bytes.Buffer
		request := v
		request.Command = cmd
		if err := Send(t.Context(), request, &out); err == nil || out.Len() > 0 {
			t.Fatal("a sibling seat received access")
		}
	}
	// Even a client that ignores controller authentication cannot submit a
	// receipt for a known ID and path, or replay an earlier signed exchange.
	for _, mode := range []string{"sibling", "replay", "reflected"} {
		c, err := net.DialTimeout("unix", socket, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(time.Second))
		hello := make([]byte, 2*sha256.Size)
		if _, err := io.ReadFull(c, hello); err != nil {
			t.Fatal(err)
		}
		key, side, nonce := m.key, "request", hello[:sha256.Size]
		switch mode {
		case "sibling":
			key = other
		case "replay":
			nonce = make([]byte, sha256.Size)
		case "reflected":
			side = "reply"
		}
		if sign(c, key, side, nonce, v) != nil {
			t.Fatal("could not exercise authentication")
		}
		b, err := io.ReadAll(c)
		c.Close()
		if err != nil || len(b) != 0 || len(m.accepted) != 0 {
			t.Fatal(mode, "incorrect receipt isolation")
		}
	}
	if _, err := os.Stat(path + ".pending"); !os.IsNotExist(err) {
		t.Fatal("unauthorized submission reached the spool")
	}
	t.Setenv("DF3_RUN_PROOF", m.key)
	if err := Send(t.Context(), v, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := <-m.accepted; got.Verdict != "APPROVE" || got.SHA != j.SHA {
		t.Fatal("real approval lost")
	}
	blob, err := os.ReadFile(path + ".pending")
	if err != nil || bytes.Contains(blob, []byte(m.key)) || strings.Contains(socket, m.key) {
		t.Fatal("capability stored")
	}
}

func makeLinkedWorktreeJob(t *testing.T, branch string) (Gateway, Job, string, string, string) {
	t.Helper()
	baseRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainRepo := filepath.Join(baseRoot, "main-repo")
	if err := os.MkdirAll(mainRepo, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "unit.cjs"), []byte("module.exports = 1;\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "add", "unit.cjs"); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(mainRepo, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	baseSHA, err := Git(mainRepo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// Create a sibling branch to verify sibling refs are never touched.
	if _, err := Git(mainRepo, "branch", "df3/T999", baseSHA); err != nil {
		t.Fatal(err)
	}
	wtDir := filepath.Join(baseRoot, "wt")
	if _, err := Git(mainRepo, "worktree", "add", wtDir, "-b", branch); err != nil {
		t.Fatal(err)
	}
	pinnedGitDir, err := resolveCanonicalGitDir(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(baseRoot, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("", "d3rcpt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	g := Gateway{
		Interactive: &Interactive{Root: root, Home: home},
		Dir:         t.TempDir(),
		Runner:      "/usr/bin/false",
		Space:       "sp-qa",
		Scope:       []string{"unit.cjs", "new.txt"},
		Wall:        25 * time.Second,
		Idle:        15 * time.Second,
	}
	j := Job{
		Seat:       pool[0],
		Pool:       fourAgents(),
		Role:       "worker",
		Task:       "T11",
		Effort:     "persistent",
		ID:         "df3-" + strings.ToLower(rand.Text()),
		Tree:       wtDir,
		SHA:        baseSHA,
		Main:       baseSHA,
		BaseBranch: "main",
		Branch:     branch,
		ReadOnly:   false,
		ScopeMode:  "strict",
		Scope:      g.Scope,
		DataOnly:   "Private intake text",
	}
	return g, j, mainRepo, pinnedGitDir, baseSHA
}

// buildExternalCommitBundle creates a commit descending from baseSHA in a separate
// repository copy, writes the exact same file into wtDir (simulating bwrap-rw),
// and returns (commitSHA, rawBundleBytes). Host repo refs remain untouched.
func buildExternalCommitBundle(t *testing.T, mainRepo, wtDir, baseSHA, relFile, content, msg string) (string, []byte) {
	t.Helper()
	scratch := t.TempDir()
	// Copy mainRepo into scratch without using git clone (protocol.allow=never).
	cloneDir := filepath.Join(scratch, "copy")
	if err := copyDirRecursive(mainRepo, cloneDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(cloneDir, "checkout", "-B", "work", baseSHA); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, relFile), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(cloneDir, "add", relFile); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(cloneDir, "commit", "-m", msg); err != nil {
		t.Fatal(err)
	}
	commitSHA, err := Git(cloneDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(scratch, "handoff.bundle")
	if _, err := Git(cloneDir, "bundle", "create", bundlePath, baseSHA+"..HEAD"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if wtDir != "" {
		if err := os.WriteFile(filepath.Join(wtDir, relFile), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return commitSHA, raw
}

func copyDirRecursive(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}

func padBundleToSize(t *testing.T, raw []byte, targetSize int) []byte {
	t.Helper()
	if len(raw) > targetSize {
		t.Fatalf("bundle already larger than target %d: %d", targetSize, len(raw))
	}
	firstNL := bytes.IndexByte(raw, '\n')
	if firstNL < 0 {
		t.Fatal("malformed bundle header")
	}
	secondNL := bytes.IndexByte(raw[firstNL+1:], '\n')
	if secondNL < 0 {
		t.Fatal("malformed bundle prerequisite line")
	}
	insertAt := firstNL + 1 + secondNL
	padLen := targetSize - len(raw)
	out := make([]byte, 0, targetSize)
	out = append(out, raw[:insertAt]...)
	out = append(out, bytes.Repeat([]byte("x"), padLen)...)
	out = append(out, raw[insertAt:]...)
	if len(out) != targetSize {
		t.Fatalf("padded size = %d, want %d", len(out), targetSize)
	}
	return out
}

func sendRawSubmission(t *testing.T, socket, key string, v Submission) response {
	t.Helper()
	conn, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	hello := make([]byte, 2*sha256.Size)
	if _, err := io.ReadFull(conn, hello); err != nil {
		t.Fatal(err)
	}
	challenge := hello[:sha256.Size]
	if err := sign(conn, key, "request", challenge, v); err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := verifyMessage(io.LimitReader(conn, 12<<20), key, "reply", challenge, &reply); err != nil {
		t.Fatalf("failed reading raw reply: %v", err)
	}
	return reply
}

func confinedTicket(t *testing.T, j Job) ticket {
	t.Helper()
	runner := filepath.Join(t.TempDir(), "pi-runner")
	if err := os.WriteFile(runner, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	l, err := newLaunch(j, Interactive{CodexBackend: CodexBackendPiPersistent, PiRunnerBin: runner})
	if err != nil || !l.ConfinedGit {
		t.Fatalf("expected confined launch, got %+v, %v", l, err)
	}
	return ticket{Job: j, Nonce: rand.Text(), Terminal: l}
}

func TestQuickPiMailboxRequiresBundle(t *testing.T) {
	for _, seat := range []Seat{{"pi", "deepseek", "deepseek-v4.1-flash"}, {"pi", "openai", "gpt-6.3-astra"}} {
		t.Run(seat.Model, func(t *testing.T) {
			g, j := cliJob(t, seat, "worker")
			j.Profile = book.ProfileQuick
			lease := confinedTicket(t, j)
			m, err := openMailbox(t.Context(), g.Interactive.Root, filepath.Join(g.Dir, j.ID), lease)
			if err != nil {
				t.Fatal(err)
			}
			defer m.stop()
			// Bypass the client entirely: the signed request cannot opt out of confinement.
			v := Submission{Run: j.ID, Command: "submit", Dir: j.Tree, SHA: j.SHA, Evidence: "tested"}
			if r := sendRawSubmission(t, m.Addr().String(), m.key, v); r.OK || !strings.Contains(r.Message, "BUNDLE_REQUIRED") {
				t.Fatalf("quick Pi lease did not require a bundle: %+v", r)
			}
		})
	}
}

func TestConfinedBundleBoundsAndBaseValidation(t *testing.T) {
	g, j, mainRepo, _, baseSHA := makeLinkedWorktreeJob(t, "df3/T11")
	t.Chdir(j.Tree)
	p := filepath.Join(g.Dir, j.ID)
	m, err := openMailbox(t.Context(), g.Interactive.Root, p, confinedTicket(t, j))
	if err != nil {
		t.Fatal(err)
	}
	defer m.stop()

	t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
	t.Setenv("DF3_RUN_PROOF", m.key)
	t.Setenv("DF3_RUN_ID", j.ID)

	// 1. Fail closed CONFINED_BASE_MISSING when DF3_CONFINED_GIT=1 and DF3_BASE_SHA is missing or invalid.
	t.Setenv("DF3_CONFINED_GIT", "1")
	for _, badBase := range []string{"", "not-a-sha", strings.Repeat("g", 40), strings.Repeat("a", 39)} {
		t.Setenv("DF3_BASE_SHA", badBase)
		err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: baseSHA, Evidence: "tested"}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "CONFINED_BASE_MISSING") {
			t.Fatalf("DF3_BASE_SHA=%q expected CONFINED_BASE_MISSING, got %v", badBase, err)
		}
	}
	t.Setenv("DF3_BASE_SHA", baseSHA)
	unchanged := Submission{Run: j.ID, Command: "submit", Dir: j.Tree, SHA: baseSHA, Evidence: "tested"}
	if err := Send(t.Context(), unchanged, io.Discard); err == nil || !strings.Contains(err.Error(), "BUNDLE_REQUIRED") {
		t.Fatalf("client allowed unchanged HEAD: %v", err)
	}
	// A signed client can omit its env flag, but cannot change the launch route.
	t.Setenv("DF3_CONFINED_GIT", "")
	if r := sendRawSubmission(t, m.Addr().String(), m.key, unchanged); r.OK || !strings.Contains(r.Message, "BUNDLE_REQUIRED") {
		t.Fatalf("confined lease accepted a direct submission: %+v", r)
	}
	baseBundle := filepath.Join(t.TempDir(), "base.bundle")
	if _, err := Git(j.Tree, "bundle", "create", baseBundle, "HEAD"); err != nil {
		t.Fatal(err)
	}
	unchanged.Bundle, err = os.ReadFile(baseBundle)
	if err != nil {
		t.Fatal(err)
	}
	if r := sendRawSubmission(t, m.Addr().String(), m.key, unchanged); r.OK || !strings.Contains(r.Message, "GIT_ANCESTRY") {
		t.Fatalf("confined lease accepted its base as a descendant: %+v", r)
	}

	commitSHA, smallBundle := buildExternalCommitBundle(t, mainRepo, j.Tree, baseSHA, "new.txt", "confined change\n", "confined commit")
	exact1MiB := padBundleToSize(t, smallBundle, MaxConfinedBundleBytes)
	over1MiB := padBundleToSize(t, smallBundle, MaxConfinedBundleBytes+1)

	// 2. Client Send rejects 1 MiB + 1 with BUNDLE_TOO_LARGE before dialing.
	err = Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "tested", Bundle: over1MiB}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "BUNDLE_TOO_LARGE") {
		t.Fatalf("client Send(1MiB+1) expected BUNDLE_TOO_LARGE, got %v", err)
	}

	// 3. Server mailbox.listen ALSO rejects raw 1 MiB + 1 with BUNDLE_TOO_LARGE (under 4 MiB LimitReader).
	rawReply := sendRawSubmission(t, m.Addr().String(), m.key, Submission{
		Command: "submit", Run: j.ID, Dir: j.Tree, SHA: commitSHA, Evidence: "tested", Bundle: over1MiB,
	})
	if rawReply.OK || !strings.Contains(rawReply.Message, "BUNDLE_TOO_LARGE") {
		t.Fatalf("server mailbox(1MiB+1) expected BUNDLE_TOO_LARGE, got %+v", rawReply)
	}

	// 4. Exact 1 MiB (1,048,576 bytes) bundle is accepted cleanly over the Unix socket!
	if err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "exact 1MiB ok", Bundle: exact1MiB}, io.Discard); err != nil {
		t.Fatalf("Send(exact 1MiB) failed: %v", err)
	}
	got := <-m.accepted
	if got.SHA != commitSHA || got.Verdict != "DONE" {
		t.Fatalf("unexpected accepted result: %+v", got)
	}
	hostBranchSHA, err := Git(mainRepo, "rev-parse", "refs/heads/df3/T11")
	if err != nil || hostBranchSHA != commitSHA {
		t.Fatalf("host branch ref = %q (err=%v), want %q", hostBranchSHA, err, commitSHA)
	}
	// Temp handoff ref must be cleaned up.
	if _, err := Git(mainRepo, "rev-parse", "refs/df3-handoff/"+j.ID); err == nil {
		t.Fatal("temporary handoff ref was not cleaned up")
	}
}

func TestConfinedBundleQuarantine(t *testing.T) {
	g, j, mainRepo, _, base := makeLinkedWorktreeJob(t, "df3/T20")
	path := filepath.Join(g.Dir, j.ID)
	m, err := openMailbox(t.Context(), g.Interactive.Root, path, confinedTicket(t, j))
	if err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	copyRepo := filepath.Join(t.TempDir(), "worker")
	if err := copyDirRecursive(mainRepo, copyRepo); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := Git(copyRepo, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	bundle := func(revs ...string) []byte {
		t.Helper()
		file := filepath.Join(t.TempDir(), "incoming.bundle")
		git(append([]string{"bundle", "create", file}, revs...)...)
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	submit := func(sha string, data []byte) response {
		t.Helper()
		return sendRawSubmission(t, m.Addr().String(), m.key, Submission{
			Run: j.ID, Dir: j.Tree, Command: "submit", SHA: sha, Bundle: data, Evidence: "tested",
		})
	}
	absent := func(ids ...string) {
		t.Helper()
		for _, id := range ids {
			if _, err := Git(mainRepo, "cat-file", "-e", id); err == nil {
				t.Fatalf("unexpected object %s escaped quarantine", id)
			}
		}
	}
	git("switch", "--orphan", "unrelated")
	if err := os.WriteFile(filepath.Join(copyRepo, "extra"), []byte("unrelated content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "extra")
	git("commit", "-m", "unrelated root")
	foreign, blob := git("rev-parse", "HEAD"), git("rev-parse", "HEAD:extra")
	if r := submit(foreign, bundle("HEAD")); r.OK || !strings.Contains(r.Message, "GIT_ANCESTRY") {
		t.Fatalf("non-descendant bundle: %+v", r)
	}
	absent(foreign, blob)

	git("switch", "-c", "candidate", base)
	for _, tree := range []string{copyRepo, j.Tree} {
		if err := os.WriteFile(filepath.Join(tree, "new.txt"), []byte("candidate\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "new.txt")
	git("commit", "-m", "candidate")
	candidate := git("rev-parse", "HEAD")
	multi := bundle("HEAD", "refs/heads/unrelated", "^"+base)
	if r := submit(candidate, multi); r.OK || !strings.Contains(r.Message, "BUNDLE_SHA_MISMATCH") {
		t.Fatalf("extra advertised head: %+v", r)
	}
	absent(candidate, foreign, blob)
	if _, err := os.Stat(path + ".pending"); !os.IsNotExist(err) || len(m.accepted) != 0 {
		t.Fatal("rejected bundle reached the commit point")
	}

	// Hide the second head without removing its objects from the pack. A
	// direct host unbundle or fetch of the supplied bytes would import both.
	one := bytes.Replace(multi, []byte(foreign+" refs/heads/unrelated\n"), nil, 1)
	if len(one) == len(multi) {
		t.Fatal("missing unrelated head in fixture")
	}
	if r := submit(candidate, one); !r.OK {
		t.Fatalf("valid single-HEAD retry: %+v", r)
	}
	if got := <-m.accepted; got.SHA != candidate || !Clean(j.Tree, candidate) {
		t.Fatalf("candidate was not published: %+v", got)
	}
	absent(foreign, blob)
}

func TestVerifyWorktreeGitDirResolvesSymlinkBeforeDotDot(t *testing.T) {
	_, j, _, pinned, _ := makeLinkedWorktreeJob(t, "df3/T26")
	decoy, _ := repo(t)
	for link, dest := range map[string]string{
		filepath.Join(j.Tree, "link"):   filepath.Join(decoy, ".git"),
		filepath.Join(j.Tree, "gitdir"): pinned,
		filepath.Join(decoy, "gitdir"):  filepath.Join(decoy, ".git"),
	} {
		if err := os.Symlink(dest, link); err != nil {
			t.Fatal(err)
		}
	}
	const ptr = "link/../gitdir"
	if got, err := filepath.EvalSymlinks(j.Tree + "/" + ptr); err != nil || got != filepath.Join(decoy, ".git") {
		t.Fatalf("invalid decoy fixture: %q, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(j.Tree, ".git"), []byte("gitdir: "+ptr+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyWorktreeGitDir(j.Tree, pinned); err == nil || !strings.Contains(err.Error(), "GITDIR_TAMPERED") {
		t.Fatalf("relative symlink/.. escaped gitdir pin: %v", err)
	}
}

func TestConfinedBundleRejectionRollbackAndCancellationAtomicity(t *testing.T) {
	t.Run("missing_evidence_and_index_lock_rollback_then_retry", func(t *testing.T) {
		g, j, mainRepo, pinnedGitDir, baseSHA := makeLinkedWorktreeJob(t, "df3/T21")
		t.Chdir(j.Tree)
		commitSHA, bundle := buildExternalCommitBundle(t, mainRepo, j.Tree, baseSHA, "new.txt", "v1\n", "commit v1")
		p := filepath.Join(g.Dir, j.ID)

		var injectLock atomic.Bool
		injectLock.Store(true)
		lockPath := filepath.Join(pinnedGitDir, "index.lock")

		m, err := openMailboxWithHooks(t.Context(), g.Interactive.Root, p, confinedTicket(t, j), mailboxHooks{
			afterCAS: func() {
				if injectLock.Load() {
					_ = os.WriteFile(lockPath, []byte("locked"), 0600)
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer m.stop()
		t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF3_RUN_PROOF", m.key)
		t.Setenv("DF3_RUN_ID", j.ID)

		// (a) Missing evidence rejected before touching any Git ref.
		if err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "", Bundle: bundle}, io.Discard); err == nil || !strings.Contains(err.Error(), "SUBMIT_EVIDENCE") {
			t.Fatalf("expected SUBMIT_EVIDENCE, got %v", err)
		}
		if ref, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T21"); ref != baseSHA {
			t.Fatalf("branch moved on missing evidence: %s", ref)
		}

		// (b) Simulated index.lock post-CAS fails read-tree --reset and rolls back branch to baseSHA.
		if err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "tested", Bundle: bundle}, io.Discard); err == nil {
			t.Fatal("expected failure when index.lock blocks read-tree --reset")
		}
		if ref, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T21"); ref != baseSHA {
			t.Fatalf("rollback failed to restore branch to %s, got %s", baseSHA, ref)
		}
		if sib, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T999"); sib != baseSHA {
			t.Fatalf("sibling ref mutated: %s", sib)
		}

		// Remove lock, disable hook, retry on SAME lease -> succeeds!
		_ = os.Remove(lockPath)
		injectLock.Store(false)
		if err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "tested retry", Bundle: bundle}, io.Discard); err != nil {
			t.Fatalf("same-lease retry failed: %v", err)
		}
		if r := <-m.accepted; r.SHA != commitSHA {
			t.Fatalf("unexpected retry receipt: %+v", r)
		}
	})

	t.Run("pre_submit_and_post_cas_decoy_gitdir_tamper_and_same_lease_retry", func(t *testing.T) {
		g, j, mainRepo, _, baseSHA := makeLinkedWorktreeJob(t, "df3/T22")
		t.Chdir(j.Tree)
		commitSHA, bundle := buildExternalCommitBundle(t, mainRepo, j.Tree, baseSHA, "new.txt", "tamper test\n", "commit tamper")

		// Separate decoy Git repository.
		decoyRepo, decoyHead := repo(t)
		dotGitPath := filepath.Join(j.Tree, ".git")
		origDotGit, err := os.ReadFile(dotGitPath)
		if err != nil {
			t.Fatal(err)
		}

		var swapPostCAS atomic.Bool
		p := filepath.Join(g.Dir, j.ID)
		m, err := openMailboxWithHooks(t.Context(), g.Interactive.Root, p, confinedTicket(t, j), mailboxHooks{
			afterCAS: func() {
				if swapPostCAS.Load() {
					_ = os.WriteFile(dotGitPath, []byte("gitdir: "+filepath.Join(decoyRepo, ".git")+"\n"), 0644)
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer m.stop()
		t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF3_RUN_PROOF", m.key)
		t.Setenv("DF3_RUN_ID", j.ID)

		// Pre-submit .git swap -> rejected immediately with GITDIR_TAMPERED.
		if err := os.WriteFile(dotGitPath, []byte("gitdir: "+filepath.Join(decoyRepo, ".git")+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "tested", Bundle: bundle}, io.Discard); err == nil || !strings.Contains(err.Error(), "GITDIR_TAMPERED") {
			t.Fatalf("pre-submit swap expected GITDIR_TAMPERED, got %v", err)
		}
		if err := os.WriteFile(dotGitPath, origDotGit, 0644); err != nil {
			t.Fatal(err)
		}

		// Post-CAS .git swap -> rejected with GITDIR_TAMPERED, host branch rolled back via pinnedGitDir, decoy untouched!
		swapPostCAS.Store(true)
		if err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "tested", Bundle: bundle}, io.Discard); err == nil || !strings.Contains(err.Error(), "GITDIR_TAMPERED") {
			t.Fatalf("post-CAS swap expected GITDIR_TAMPERED, got %v", err)
		}
		if ref, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T22"); ref != baseSHA {
			t.Fatalf("host branch not rolled back after post-CAS tamper: got %s want %s", ref, baseSHA)
		}
		if gotDecoy, _ := Git(decoyRepo, "rev-parse", "HEAD"); gotDecoy != decoyHead {
			t.Fatalf("decoy repo HEAD was mutated! got %s want %s", gotDecoy, decoyHead)
		}
		if sib, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T999"); sib != baseSHA {
			t.Fatalf("sibling ref mutated: %s", sib)
		}

		// Restore .git and retry on the SAME lease -> succeeds and advances ONLY refs/heads/df3/T22!
		swapPostCAS.Store(false)
		if err := os.WriteFile(dotGitPath, origDotGit, 0644); err != nil {
			t.Fatal(err)
		}
		if err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "restored ok", Bundle: bundle}, io.Discard); err != nil {
			t.Fatalf("retry after restoring .git failed: %v", err)
		}
		if r := <-m.accepted; r.SHA != commitSHA {
			t.Fatalf("unexpected retry result: %+v", r)
		}
		if ref, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T22"); ref != commitSHA {
			t.Fatalf("host branch not advanced: got %s want %s", ref, commitSHA)
		}
		if mainHead, _ := Git(mainRepo, "rev-parse", "refs/heads/main"); mainHead != baseSHA {
			t.Fatalf("main ref moved: %s", mainHead)
		}
		if sib, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T999"); sib != baseSHA {
			t.Fatalf("sibling ref moved: %s", sib)
		}
	})

	t.Run("failed_rollback_cas_preserves_concurrently_advanced_commit", func(t *testing.T) {
		g, j, mainRepo, pinnedGitDir, baseSHA := makeLinkedWorktreeJob(t, "df3/T23")
		t.Chdir(j.Tree)
		commitSHA, bundle := buildExternalCommitBundle(t, mainRepo, j.Tree, baseSHA, "new.txt", "first\n", "commit first")
		// Prepare a second commit directly in mainRepo (not yet on df3/T23).
		concurrentSHA, concurrentBundle := buildExternalCommitBundle(t, mainRepo, "", baseSHA, "unit.cjs", "module.exports = 2;\n", "concurrent commit")
		tmpB := filepath.Join(t.TempDir(), "conc.bundle")
		if err := os.WriteFile(tmpB, concurrentBundle, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := GitPinned(pinnedGitDir, j.Tree, "bundle", "unbundle", tmpB); err != nil {
			t.Fatal(err)
		}

		p := filepath.Join(g.Dir, j.ID)
		m, err := openMailboxWithHooks(t.Context(), g.Interactive.Root, p, confinedTicket(t, j), mailboxHooks{
			afterCAS: func() {
				// Publish the competing writer's ref AND matching index before our sync.
				if _, err := GitPinned(pinnedGitDir, j.Tree, "update-ref", "refs/heads/df3/T23", concurrentSHA, commitSHA); err != nil {
					t.Error(err)
				}
				if _, err := GitPinned(pinnedGitDir, j.Tree, "read-tree", "--reset", concurrentSHA); err != nil {
					t.Error(err)
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer m.stop()
		t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF3_RUN_PROOF", m.key)
		t.Setenv("DF3_RUN_ID", j.ID)

		if err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "tested", Bundle: bundle}, io.Discard); err == nil {
			t.Fatal("expected rejection when ref concurrently advanced")
		}
		if ref, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T23"); ref != concurrentSHA {
			t.Fatalf("failed rollback CAS clobbered concurrent commit! got %s want %s", ref, concurrentSHA)
		}
		want, err := GitPinned(pinnedGitDir, j.Tree, "rev-parse", concurrentSHA+"^{tree}")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := GitPinned(pinnedGitDir, j.Tree, "write-tree"); err != nil || got != want {
			t.Fatalf("concurrent writer's index clobbered: got %q, want %q, err=%v", got, want, err)
		}
	})

	t.Run("cancellation_immediately_before_commit_point_rolls_back", func(t *testing.T) {
		g, j, mainRepo, _, baseSHA := makeLinkedWorktreeJob(t, "df3/T24")
		t.Chdir(j.Tree)
		commitSHA, bundle := buildExternalCommitBundle(t, mainRepo, j.Tree, baseSHA, "new.txt", "before commit\n", "before commit")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := filepath.Join(g.Dir, j.ID)
		tk := confinedTicket(t, j)
		var prepared Result
		m, err := openMailboxWithHooks(ctx, g.Interactive.Root, p, tk, mailboxHooks{
			beforeCommit: func(data []byte) {
				if err := json.Unmarshal(data, &prepared); err != nil {
					t.Error(err)
				}
				cancel()
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer m.stop()
		t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF3_RUN_PROOF", m.key)
		t.Setenv("DF3_RUN_ID", j.ID)

		if err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "tested", Bundle: bundle}, io.Discard); err == nil {
			t.Fatal("expected rejection when cancelled immediately before commit point")
		}
		m.stop()
		if prepared.SHA != commitSHA || prepared.Nonce != tk.Nonce || prepared.Verdict != "DONE" {
			t.Fatalf("did not cancel at the marshaled receipt boundary: %+v", prepared)
		}
		if ref, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T24"); ref != baseSHA {
			t.Fatalf("branch not rolled back on pre-commit cancellation: got %s want %s", ref, baseSHA)
		}
		if _, err := os.Stat(p + ".pending"); !os.IsNotExist(err) {
			t.Fatalf(".pending must not be written on pre-commit cancellation, stat err=%v", err)
		}
		if len(m.accepted) != 0 {
			t.Fatal("m.accepted must remain empty on pre-commit cancellation")
		}
		if _, recErr := reconcileInteractiveResult(m, p, tk, Result{}, context.DeadlineExceeded); recErr == nil {
			t.Fatal("reconcileInteractiveResult must preserve timeout when nothing committed")
		}
	})

	t.Run("cancellation_immediately_after_commit_point_retains_and_reconciles", func(t *testing.T) {
		g, j, mainRepo, _, baseSHA := makeLinkedWorktreeJob(t, "df3/T25")
		t.Chdir(j.Tree)
		commitSHA, bundle := buildExternalCommitBundle(t, mainRepo, j.Tree, baseSHA, "new.txt", "after commit\n", "after commit")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := filepath.Join(g.Dir, j.ID)
		tk := confinedTicket(t, j)
		m, err := openMailboxWithHooks(ctx, g.Interactive.Root, p, tk, mailboxHooks{
			afterCommit: func() { cancel() },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer m.stop()
		t.Setenv("DF3_RUN_RECEIPT", m.Addr().String())
		t.Setenv("DF3_RUN_PROOF", m.key)
		t.Setenv("DF3_RUN_ID", j.ID)

		// Even though ctx cancels immediately after Atomic(.pending), reply.OK MUST be true!
		if err := Send(t.Context(), Submission{Run: j.ID, Command: "submit", SHA: commitSHA, Evidence: "committed ok", Bundle: bundle}, io.Discard); err != nil {
			t.Fatalf("post-commit cancellation must still reply OK, got err=%v", err)
		}
		m.stop()

		// Branch MUST remain at commitSHA (rollback disarmed).
		if ref, _ := Git(mainRepo, "rev-parse", "refs/heads/df3/T25"); ref != commitSHA {
			t.Fatalf("committed branch rolled back unexpectedly: got %s want %s", ref, commitSHA)
		}
		if _, err := os.Stat(p + ".pending"); err != nil {
			t.Fatalf("committed .pending missing: %v", err)
		}

		// Case 1: Require actual channel delivery, without the disk fallback.
		if len(m.accepted) != 1 {
			t.Fatal("committed receipt was not delivered to m.accepted")
		}
		rec1, err := reconcileInteractiveResult(m, "", tk, Result{}, context.DeadlineExceeded)
		if err != nil || rec1.Verdict != "DONE" || rec1.SHA != commitSHA {
			t.Fatalf("reconcile from m.accepted failed: rec=%+v err=%v", rec1, err)
		}

		// Case 2: Reconcile from persisted .pending even when m.accepted is already drained!
		rec2, err := reconcileInteractiveResult(m, p, tk, Result{}, context.DeadlineExceeded)
		if err != nil || rec2.Verdict != "DONE" || rec2.SHA != commitSHA {
			t.Fatalf("reconcile from persisted .pending failed: rec=%+v err=%v", rec2, err)
		}
	})
}
