//go:build herdr

package runtime

import (
	"bufio"
	"bytes"
	"context"
	"df3/internal/strict"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The opt-in test runs the real Core with four credential-free PTY peers.
// Each peer must be directly addressable and receive an actual keyboard turn.
func TestMain(m *testing.M) {
	bin := filepath.Base(os.Args[0])
	if slices.Contains([]string{"codex", "pi", "pi-runner", "agy", "devin"}, bin) {
		id := os.Getenv("DF3_RUN_ID")
		if !strings.HasPrefix(id, "df3-") || os.Getenv("DF3_TEST_PRIVATE") != "" || os.Getenv("GIT_ASKPASS") != "" || os.Getenv("GIT_TERMINAL_PROMPT") != "0" || os.Getenv("DF3_RUN_PROOF") == "" || strings.Contains(strings.Join(os.Args, "\n"), os.Getenv("DF3_RUN_PROOF")) {
			os.Exit(31)
		}
		fmt.Println("READY", id)
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			if strings.TrimSpace(in.Text()) == "ping" {
				fmt.Println("ACK", "T11")
			}
			if strings.TrimSpace(in.Text()) == "finish" {
				if err := submitLivePeer(id, bin == "pi-runner"); err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(34)
				}
			}
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func submitLivePeer(id string, confined bool) error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	var gitDir string
	if confined {
		// Model bwrap-rw: share files and base objects, never the host index or refs.
		scratch, err := os.MkdirTemp(os.Getenv("HOME"), "peer-git-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(scratch)
		if _, err := Git(scratch, "init"); err != nil {
			return err
		}
		gitDir = filepath.Join(scratch, ".git")
		objects := filepath.Join(dir, ".git", "objects")
		if err := os.WriteFile(filepath.Join(gitDir, "objects", "info", "alternates"), []byte(objects+"\n"), 0600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(os.Getenv("DF3_BASE_SHA")+"\n"), 0600); err != nil {
			return err
		}
		if _, err := GitPinned(gitDir, dir, "read-tree", "HEAD"); err != nil {
			return err
		}
		for key, value := range map[string]string{"DF3_CONFINED_GIT": "1", "GIT_DIR": gitDir, "GIT_WORK_TREE": dir} {
			if err := os.Setenv(key, value); err != nil {
				return err
			}
		}
	}
	if err := os.WriteFile("new.txt", []byte("native interaction\n"), 0600); err != nil {
		return err
	}
	for _, args := range [][]string{{"add", "new.txt"}, {"commit", "-m", "file handoff"}} {
		if _, err := gitOrPinned(gitDir, dir, args...); err != nil {
			return err
		}
	}
	sha, err := gitOrPinned(gitDir, dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if confined && !atHead(dir, os.Getenv("DF3_BASE_SHA")) {
		return fmt.Errorf("confined commit changed host HEAD")
	}
	return Send(context.Background(), Submission{Command: "submit", Run: id, SHA: sha, Evidence: "native"}, os.Stdout)
}

// Exercise the pi-runner peer and the real bundle handoff even without a live Core.
func TestPiRunnerPeerBundle(t *testing.T) {
	g, j := cliJob(t, Seat{"pi", "deepseek", "deepseek-v4.1-flash"}, "worker")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	g.Interactive.PiRunnerBin = filepath.Join(t.TempDir(), "pi-runner")
	if err := os.Symlink(exe, g.Interactive.PiRunnerBin); err != nil {
		t.Fatal(err)
	}
	l, err := newLaunch(j, *g.Interactive)
	if err != nil || !l.ConfinedGit {
		t.Fatalf("expected confined Pi launch: %+v, %v", l, err)
	}
	m, err := openMailbox(t.Context(), g.Interactive.Root, filepath.Join(g.Dir, j.ID), ticket{Job: j, Terminal: l})
	if err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.Argv[0], l.Argv[1:]...)
	cmd.Dir, cmd.Stdin = j.Tree, strings.NewReader("finish\n")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + g.Interactive.Home, "GIT_TERMINAL_PROMPT=0",
		"DF3_RUN_ID=" + j.ID, "DF3_RUN_RECEIPT=" + m.Addr().String(), "DF3_RUN_PROOF=" + m.key, "DF3_BASE_SHA=" + j.SHA}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("peer handoff: %v\n%s", err, out)
	}
	select {
	case r := <-m.accepted:
		if r.SHA == j.SHA || !Clean(j.Tree, r.SHA) {
			t.Fatal("bundle did not advance the clean host worktree")
		}
	case <-ctx.Done():
		t.Fatal("missing peer receipt")
	}
}

func privateCore(t *testing.T, home string) {
	t.Helper()
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	dir, e := os.MkdirTemp("", "d3hc-")
	if e != nil {
		t.Fatal(e)
	}
	for _, key := range []string{"HC_SCOPE", "HC_CONTEXT", "HERDR_CONTEXT"} {
		t.Setenv(key, "")
	}
	t.Setenv("HC_SESSION", "df3test")
	t.Setenv("DF3_TEST_PRIVATE", "must-not-reach-the-agent")
	for _, key := range []string{"XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
		path := filepath.Join(dir, key)
		if e := os.Mkdir(path, 0700); e != nil {
			t.Fatal(e)
		}
		t.Setenv(key, path)
	}
	t.Setenv("HOME", home)
	core, e := exec.LookPath("hc")
	if e != nil {
		t.Fatal(e)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	for _, name := range []string{"hc", "herdr-core"} {
		if e := os.Symlink(core, filepath.Join(dir, name)); e != nil {
			t.Fatal(e)
		}
	}
	if e := os.Symlink(exe, filepath.Join(dir, "pi-runner")); e != nil {
		t.Fatal(e)
	}
	for _, agent := range fourAgents() {
		if e := os.Symlink(exe, filepath.Join(dir, agent.Provider)); e != nil {
			t.Fatal(e)
		}
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	startPrivateCore(t)
}

func startPrivateCore(t *testing.T) {
	t.Helper()
	reply, e := hc(t.Context(), 10*time.Second, "server", "start", "--json")
	var server struct{ PID int }
	if e != nil || json.Unmarshal(reply, &server) != nil || server.PID <= 1 {
		t.Fatal("private core start", e)
	}
	ours := func() bool {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(server.PID) + "/environ")
		return err == nil && bytes.Contains(b, []byte("XDG_RUNTIME_DIR="+os.Getenv("XDG_RUNTIME_DIR")+"\x00"))
	}
	if !ours() {
		t.Fatal("refusing shared core")
	}
	t.Cleanup(func() {
		if ours() {
			raw, err := hc(context.Background(), 3*time.Second, "server", "status", "--json")
			var observed struct{ PID int }
			if err != nil || json.Unmarshal(raw, &observed) != nil || observed.PID != server.PID {
				t.Error("core identity changed")
				return
			}
			if _, e := hc(context.Background(), 10*time.Second, "server", "stop", "--json"); e != nil {
				t.Error(e)
				return
			}
		}
	})
}

func TestLiveInteractiveCore(t *testing.T) {
	for _, machine := range []string{"", "seat-01"} {
		for _, seat := range fourAgents() {
			t.Run(filepath.Join(machine, seat.Provider), func(t *testing.T) {
				g, j := cliJob(t, seat, "worker")
				privateCore(t, g.Interactive.Home)
				if machine != "" {
					// A second local Core exercises real machine addressing and
					// transport over stdio. Neither Core has provider credentials.
					t.Setenv("HC_SESSION", "df3seat")
					startPrivateCore(t)
					t.Setenv("HC_SESSION", "df3test")
					if _, e := hc(t.Context(), 10*time.Second, "machine", "add", "--temp", "--via", "/bin/sh -c", "--session", "df3seat", "--name", machine, "--json"); e != nil {
						t.Fatal("machine enrollment", e)
					}
					g.Interactive.Machine = machine
				}
				target := g.TerminalName(j)
				ctx, cancel := context.WithTimeout(t.Context(), 18*time.Second)
				defer cancel()
				type response struct {
					r Result
					e error
				}
				done := make(chan response, 1)
				go func() { r, e := g.Call(ctx, j); done <- response{r, e} }()
				waitText := func(needle string) {
					t.Helper()
					for ctx.Err() == nil {
						select {
						case r := <-done:
							t.Fatal("ended before", needle, r.e, r.r.Verdict)
						default:
						}
						txt, e := hc(ctx, 2*time.Second, "read", "--json", target)
						if e == nil && bytes.Contains(txt, []byte(needle)) {
							return
						}
						time.Sleep(75 * time.Millisecond)
					}
					t.Fatal("missing terminal echo", needle)
				}
				waitText("READY " + j.ID)
				var v terminal
				raw, e := hc(ctx, 3*time.Second, "get", "--json", target)
				if e != nil || json.Unmarshal(raw, &v) != nil || len(v.Argv) == 0 || v.Labels["herdr.space"] != g.Space || !strings.Contains(v.Labels["herdr.tab"], j.Task) || v.PID <= 1 || !Live(g.Dir, j.ID) {
					t.Fatal("missing live binding", e)
				}
				if seat.Provider == "pi" {
					if filepath.Base(v.Argv[0]) != "pi-runner" {
						t.Fatalf("expected confined pi-runner, got %q", v.Argv[0])
					}
				} else if v.Argv[0] != seat.Provider {
					t.Fatalf("unexpected provider binary %q", v.Argv[0])
				}
				pidDir := g.Dir
				if machine != "" {
					pidDir = g.Interactive.Root
					if _, err := os.Stat(filepath.Join(g.Dir, j.ID+".pid")); !os.IsNotExist(err) {
						t.Fatal("remote PID recorded locally")
					}
				}
				pidFile := filepath.Join(pidDir, j.ID+".pid")
				if pid, err := os.ReadFile(pidFile); err != nil || string(pid) != strconv.Itoa(v.PID) {
					t.Fatal("incorrect PID attribution")
				}
				for _, s := range []string{"ping", "finish"} {
					if _, e := hc(ctx, 3*time.Second, "send", "--json", "--", v.Address, s); e != nil {
						t.Fatal(e)
					}
					if s == "ping" {
						waitText("ACK " + j.Task)
					}
				}
				out := <-done
				if out.e != nil || out.r.Verdict != "DONE" || out.r.SHA == j.SHA || Live(g.Dir, j.ID) || !Clean(j.Tree, out.r.SHA) {
					t.Fatal(out.e, out.r.Verdict)
				}
				if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
					t.Fatal("stale PID")
				}
				data, e := os.ReadFile(filepath.Join(j.Tree, "new.txt"))
				if e != nil || string(data) != "native interaction\n" {
					t.Fatal("file handoff")
				}
				records, err := hc(ctx, 3*time.Second, "ls", "--all", "--json")
				var listing struct{ Terminals []terminal }
				if err != nil || strict.Decode(records, &listing) != nil || len(listing.Terminals) != 1 ||
					listing.Terminals[0].Address != v.Address || listing.Terminals[0].State != "finished" {
					t.Fatal("unexpected sibling PTY")
				}
			})
		}
	}
}
