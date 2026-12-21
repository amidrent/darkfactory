package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/strict"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

func gitPinnedCommand(ctx context.Context, gitDir, workTree string, args ...string) *exec.Cmd {
	pinned := make([]string, 0, len(args)+4)
	pinned = append(pinned, "--git-dir", gitDir, "--work-tree", workTree)
	pinned = append(pinned, args...)
	return gitCommand(ctx, workTree, pinned...)
}

func gitCmdOrPinned(ctx context.Context, gitDir, workTree string, args ...string) *exec.Cmd {
	if gitDir != "" {
		return gitPinnedCommand(ctx, gitDir, workTree, args...)
	}
	return gitCommand(ctx, workTree, args...)
}

func gitFaultForArgs(args []string, e error) error {
	if _, ok := e.(*fault.Fault); ok {
		return e
	}
	code, detail := "GIT_FAILED", "Verify repository and working tree state"
	if len(args) > 0 {
		switch args[0] {
		case "merge", "merge-tree":
			code, detail = "GIT_CONFLICT", "Merge the current base and resolve conflicts before submitting"
		case "worktree":
			code, detail = "GIT_WORKTREE", "Check branch ownership, worktree registration and free disk space"
		case "rev-parse":
			code, detail = "GIT_REF", "Check the configured repository and base branch"
		case "merge-base":
			code, detail = "GIT_ANCESTRY", "The candidate must descend from the assigned commit"
		}
	}
	return fault.New(code, detail)
}

func Git(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := gitCommand(ctx, dir, args...)
	b, e := gitOutput(c)
	if e != nil {
		return "", gitFaultForArgs(args, e)
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

// GitPinned executes system Git bound strictly to explicit --git-dir and
// --work-tree paths without re-discovering <workTree>/.git.
func GitPinned(gitDir, workTree string, args ...string) (string, error) {
	if gitDir == "" || !filepath.IsAbs(gitDir) || workTree == "" || !filepath.IsAbs(workTree) {
		return "", fault.New("GITDIR_TAMPERED", "Pinned Git requires absolute gitDir and workTree paths")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := gitPinnedCommand(ctx, gitDir, workTree, args...)
	b, e := gitOutput(c)
	if e != nil {
		return "", gitFaultForArgs(args, e)
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

func gitOrPinned(gitDir, workTree string, args ...string) (string, error) {
	if gitDir != "" {
		return GitPinned(gitDir, workTree, args...)
	}
	return Git(workTree, args...)
}

func Clean(tree, sha string) bool {
	return CleanPinned("", tree, sha)
}
func CleanPinned(gitDir, tree, sha string) bool {
	return atHeadPinned(gitDir, tree, sha) && cleanStatusPinned(gitDir, tree)
}
func atHead(tree, sha string) bool {
	return atHeadPinned("", tree, sha)
}
func atHeadPinned(gitDir, tree, sha string) bool {
	top, e := gitOrPinned(gitDir, tree, "rev-parse", "--show-toplevel")
	if e != nil || top != tree {
		return false
	}
	head, e := gitOrPinned(gitDir, tree, "rev-parse", "HEAD")
	return e == nil && head == sha
}
func cleanStatus(tree string) bool {
	return cleanStatusPinned("", tree)
}
func cleanStatusPinned(gitDir, tree string) bool {
	status, e := gitOrPinned(gitDir, tree, "status", "--porcelain=v1", "--untracked-files=all")
	return e == nil && status == ""
}

// WithinScope checks committed changes as well as proposed patches, so an
// enrolled site driver cannot bypass the controller's path and mode rules.
func WithinScope(tree, base, sha string, scope []string) bool {
	return WithinScopePinned("", tree, base, sha, scope)
}

func WithinScopePinned(gitDir, tree, base, sha string, scope []string) bool {
	raw, e := gitOrPinned(gitDir, tree, "diff", "--raw", "-z", "--no-renames", base, sha)
	if e != nil {
		return false
	}
	if raw == "" {
		return true
	}
	return safeNames([]byte(raw), scope)
}

// IntersectScope computes the effective scope from taskScope and projectScope.
// If both inputs are empty, it returns nil (unrestricted). If only one input is
// non-empty, it returns a clone of that input. If both inputs are non-empty and
// their intersection is empty, it fails closed with SCOPE_EMPTY and never
// returns unrestricted nil.
func IntersectScope(taskScope, projectScope []string) ([]string, error) {
	return intersectScope(taskScope, projectScope)
}

func intersectScope(a, b []string) ([]string, error) {
	if len(a) == 0 && len(b) == 0 {
		return nil, nil
	}
	if len(a) == 0 {
		return slices.Clone(b), nil
	}
	if len(b) == 0 {
		return slices.Clone(a), nil
	}
	var out []string
	seen := make(map[string]bool)
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range a {
		if p == "" {
			continue
		}
		pDir := strings.HasSuffix(p, "/")
		for _, q := range b {
			if q == "" {
				continue
			}
			qDir := strings.HasSuffix(q, "/")
			switch {
			case !pDir && !qDir:
				if p == q {
					add(p)
				}
			case !pDir && qDir:
				if strings.HasPrefix(p, q) {
					add(p)
				}
			case pDir && !qDir:
				if strings.HasPrefix(q, p) {
					add(q)
				}
			default:
				if strings.HasPrefix(p, q) {
					add(p)
				} else if strings.HasPrefix(q, p) {
					add(q)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil, fault.New("SCOPE_EMPTY", "Task allowed_paths and project scope have an empty intersection")
	}
	return out, nil
}
func Hygiene(tree, base, sha string) bool { return Inspect(tree, base, sha) == nil }

// Historical references are valid in repository content. Model selection
// and plan fields still require the enrolled pool below.
var retiredModel = regexp.MustCompile(`(?i)(?:gemini[-_]4[-_]argon|gpt[-_]6\.2[-_](?:astra|sol)|claude[-_]sonnet)(?:\b|_)`)

// RetiredModel reports whether text mentions a retired model family.
// Historical prose references to other non-pool models remain allowed here;
// use ModelsAllowed strictly for model-selection and fleet-config files.
func RetiredModel(text string) bool {
	return retiredModel.MatchString(text)
}

func ModelsAllowed(text string) bool {
	for _, line := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789.-", r) }) {
		line = strings.TrimRight(line, ".")
		if strings.HasPrefix(line, "gpt-") || strings.HasPrefix(line, "claude-") || strings.HasPrefix(line, "gemini-") {
			valid := false
			for _, s := range pool {
				if s.Model == line {
					valid = true
				}
			}
			if !valid {
				return false
			}
		}
	}
	return true
}

type Step struct {
	Title, Field, Stack, Exception string
	NewService                     bool `json:"new_service"`
	Model                          Seat
	Priority                       int
	Deps                           []int
}
type Job struct {
	CheckTimeout                                          int
	Artifacts                                             string
	MaxCostMicro                                          int
	Main, BaseBranch, Branch, ScopeMode, Project          string
	Scope                                                 []string
	Pool                                                  []Seat
	Diff                                                  string
	Checks                                                []book.Check
	ID, Task, Role, Tree, SHA, Effort, DataOnly, Feedback string
	Space                                                 string   `json:",omitempty"`
	Profile                                               string   `json:",omitempty"`
	AgyMode                                               string   `json:",omitempty"`
	CodexBackend                                          string   `json:",omitempty"`
	VerifyCmd                                             string   `json:",omitempty"`
	Deliverables                                          []string `json:",omitempty"`
	WaveTimeoutSeconds                                    int      `json:",omitempty"`
	MaxWaves                                              int      `json:",omitempty"`
	WallBudgetSeconds                                     int      `json:",omitempty"`
	MaxContinuations                                      int      `json:",omitempty"`
	BaseAfterDeps                                         string   `json:",omitempty"`
	CompareBaseSHA                                        string   `json:",omitempty"`
	DisjointRebaseEligible                                bool     `json:",omitempty"`
	FastTrack                                             bool     `json:",omitempty"`
	UrgentIncident                                        bool     `json:",omitempty"`
	SpecSnapshotPath                                      string   `json:",omitempty"`
	PlanSnapshotPath                                      string   `json:",omitempty"`
	TaskDoD                                               string   `json:",omitempty"`
	WorkerEvidence                                        string   `json:",omitempty"`
	Seat                                                  Seat
	ReadOnly                                              bool
	Args                                                  []string
}
type Result struct {
	QuotaKnown                                bool
	TokensKnown                               bool `json:",omitempty"`
	CostKnown                                 bool `json:",omitempty"`
	NoChanges                                 bool `json:",omitempty"`
	Evidence, Warning, Reason                 string
	ID, SHA, Verdict, Finding, Patch, Nonce   string
	Steps                                     []Step
	TokensIn, TokensOut, CostMicro, Remaining int
	Output                                    string
	Exit                                      int
	CPU, MiB                                  int64
	// Host measurements only. Cache reads are already included in TokensIn;
	// incremental charge is independent of the measured allocation CostMicro.
	CachedTokens, ChargeMicro              int    `json:",omitempty"`
	CacheKnown, ChargeKnown                bool   `json:",omitempty"`
	UsageSource, RateVersion, TariffDigest string `json:",omitempty"`
}

func (r Result) validUsage() bool {
	return (book.Run{
		TokensKnown: r.TokensKnown, TokensIn: r.TokensIn, TokensOut: r.TokensOut,
		CacheKnown: r.CacheKnown, CachedTokens: r.CachedTokens,
		CostKnown: r.CostKnown, CostMicro: r.CostMicro,
		ChargeKnown: r.ChargeKnown, ChargeMicro: r.ChargeMicro,
		UsageSource: r.UsageSource, RateVersion: r.RateVersion, TariffDigest: r.TariffDigest,
	}).ValidUsage()
}

type Adapter interface {
	Call(context.Context, Job) (Result, error)
}

// Gateway selects the enrolled transport. Only interactive CLIs own Herdr
// terminals. Checks and batch calls run directly in their isolation boundary.
type Gateway struct {
	Dir, Space, Runner, Tools, Socket, Image string
	Interactive                              *Interactive
	Scope                                    []string
	ExternalIsolation                        bool
	Idle, Wall                               time.Duration
}
type ticket struct {
	Job                                        Job
	Terminal                                   *launch
	Runner, Space, Nonce, Tools, Socket, Image string
	Scope                                      []string
	ExternalIsolation                          bool
	Idle, Wall                                 time.Duration
}

func (g Gateway) Call(ctx context.Context, j Job) (Result, error) {
	if ctx.Err() != nil || !j.Seat.eligibleFor(j) || !filepath.IsAbs(g.Runner) || !regexp.MustCompile(`^[a-z0-9_-]{1,32}$`).MatchString(j.ID) || g.Idle <= 0 || g.Wall < g.Idle || g.Wall > 24*time.Hour {
		return Result{}, book.ErrDenied
	}
	if j.Space != "" && g.Space != "" && j.Space != g.Space {
		return Result{}, fault.New("HERDR_SPACE_MISMATCH", "Job Herdr Space ID does not match enrolled project Space")
	}
	effectiveScope, err := intersectScope(j.Scope, g.Scope)
	if err != nil {
		return Result{}, err
	}
	path := filepath.Join(g.Dir, j.ID)
	j.Scope = effectiveScope
	t := ticket{Job: j, Runner: g.Runner, Idle: g.Idle, Wall: g.Wall, Space: g.Space, Nonce: rand.Text(), Scope: effectiveScope, Tools: g.Tools, Socket: g.Socket, Image: g.Image, ExternalIsolation: g.ExternalIsolation}
	if j.Role == "check" && j.CheckTimeout > 0 {
		t.Wall = time.Duration(j.CheckTimeout) * time.Second
		t.Idle = t.Wall
	}
	if g.Interactive != nil && j.Role != "check" {
		return g.interact(ctx, t, path)
	}
	if err := saveTicket(path, t); err != nil {
		return Result{}, err
	}
	if err := Batch(ctx, path); err != nil {
		return Result{}, err
	}
	return Receipt(path)
}

func saveTicket(path string, t ticket) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.Write(b); err != nil {
		return err
	}
	return f.Sync()
}
func Receipt(path string) (r Result, e error) {
	b, e := os.ReadFile(path + ".result")
	if e != nil {
		return r, e
	}
	e = strict.Decode(b, &r)
	if e == nil && !r.validUsage() {
		return Result{}, book.ErrDenied
	}
	var t ticket
	raw, err := os.ReadFile(path)
	if e == nil && (err != nil || strict.Decode(raw, &t) != nil || t.Nonce == "" || r.Nonce != t.Nonce || t.Job.ID != r.ID || r.ID != filepath.Base(path)) {
		e = book.ErrDenied
	}
	return
}

type activity struct {
	start time.Time
	last  atomic.Int64
}

func (a *activity) Write(p []byte) (int, error) {
	if len(p) > 0 {
		a.last.Store(int64(time.Since(a.start)))
	}
	return len(p), nil
}

func Batch(parent context.Context, path string) error {
	var t ticket
	b, e := os.ReadFile(path)
	if e != nil || strict.Decode(b, &t) != nil || t.Terminal != nil || !t.Job.Seat.eligibleFor(t.Job) ||
		filepath.Base(path) != t.Job.ID || t.Nonce == "" || t.Wall <= 0 || t.Idle <= 0 || t.Idle > t.Wall ||
		!regexp.MustCompile(`^[a-z0-9_-]{1,32}$`).MatchString(t.Job.ID) ||
		!regexp.MustCompile(`^(teamlead|worker|check|critic|spec_critic|arbiter|simplify_finder|simplify_apply|simplify_check)$`).MatchString(t.Job.Role) ||
		t.Job.Role != "check" && t.Job.ReadOnly == IsWritableRole(t.Job.Role) {
		return book.ErrDenied
	}
	claim, e := os.OpenFile(path+".claimed", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	claim.Close()
	j := t.Job
	ctx, cancel := context.WithTimeout(parent, t.Wall)
	defer cancel()
	var cmd *exec.Cmd
	var report *os.File
	if t.ExternalIsolation {
		input, _ := json.Marshal(SanitizeReviewJob(j))
		cmd = exec.CommandContext(ctx, t.Runner)
		cmd.Dir = j.Tree
		cmd.Stdin = bytes.NewReader(input)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")}
	} else {
		cmd, e = sandbox(ctx, t)
		if e != nil {
			return fault.Wrap("SANDBOX_SETUP", "Check the selected sandbox, tools and clean input SHA", e)
		}
		if j.Role != "check" {
			cmd.Stdin = bytes.NewReader(commandData(j))
		} else if t.Image == "" && j.Args[0] == "pytest" {
			report, e = os.CreateTemp(filepath.Dir(path), ".report")
			if e != nil {
				return e
			}
			defer os.Remove(report.Name())
			defer report.Close()
			cmd.ExtraFiles = []*os.File{report}
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error {
		if t.Image != "" && containerPID(t) != "" {
			stop, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			_ = dockerCommand(stop, "stop", "--time=1", "df-"+t.Nonce).Run()
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	var out capBuffer
	progress := &activity{start: time.Now()}
	cmd.Stdout = io.MultiWriter(progress, &out)
	cmd.Stderr = progress
	if t.Image == "" && !t.ExternalIsolation && j.Role == "check" && j.Args[0] == "command" {
		cmd.Stderr = cmd.Stdout
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if e = cmd.Start(); e != nil {
		return fault.Wrap("RUNNER_START", "Check runner, sandbox installation and executable permissions", e)
	}
	attached := t.Image == ""
	if attached {
		if e = Atomic(path+".pid", []byte(fmt.Sprint(cmd.Process.Pid))); e != nil {
			cancel()
		}
	}
	defer os.Remove(path + ".pid")
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	idle := false
	for {
		select {
		case <-ticker.C:
			if !attached {
				if pid := containerPID(t); pid != "" {
					if e = Atomic(path+".pid", []byte(pid)); e != nil {
						cancel()
					}
					attached = true
				}
			}
			if time.Since(progress.start)-time.Duration(progress.last.Load()) > t.Idle {
				idle = true
				cancel()
			}
		case err := <-done:
			var r Result
			if ctx.Err() != nil || idle {
				r = Result{ID: j.ID, SHA: j.SHA, Verdict: "TIMEOUT", Reason: "RUN_TIMEOUT · Check the project timeout and last tool output"}
			} else if t.Image == "" && !t.ExternalIsolation && j.Role == "check" && out.Len() <= 8<<20 {
				data := out.Bytes()
				if report != nil {
					report.Seek(0, 0)
					data, e = io.ReadAll(io.LimitReader(report, 8<<20+1))
					if e != nil || len(data) > 8<<20 {
						return book.ErrDenied
					}
				}
				r = Result{ID: j.ID, SHA: j.SHA, Output: string(data), Exit: cmd.ProcessState.ExitCode(), Verdict: "DONE"}
			} else if err == nil && out.Len() <= 8<<20 {
				if t.ExternalIsolation {
					e = strict.Decode(out.Bytes(), &r)
				} else {
					r, e = result(j, out.Bytes(), t.Scope)
				}
				if e != nil || r.ID != j.ID || r.SHA == "" {
					r = Result{ID: j.ID, SHA: j.SHA, Verdict: "ERROR", Reason: "RUNNER_REPLY · Expected one result with matching ID, SHA and verdict"}
				}
			} else {
				exit := cmd.ProcessState.ExitCode()
				reason := fmt.Sprintf("RUNNER_EXIT · exit %d. Check runner, sandbox image and installed tools", exit)
				if t.Image != "" && exit == 125 {
					reason = "DOCKER_RUN · Check the local image ID, mount permissions and rootless daemon"
				}
				if t.Image != "" && exit == 124 {
					reason = "RUN_TIMEOUT · Sandbox command exceeded its configured timeout"
				}
				r = Result{ID: j.ID, SHA: j.SHA, Verdict: "ERROR", Exit: exit, Reason: reason}
				if t.Image != "" && exit == 124 {
					r.Verdict = "TIMEOUT"
				}
			}
			if j.Role == "check" && t.Image == "" {
				u := cmd.ProcessState
				r.CPU = (u.SystemTime() + u.UserTime()).Milliseconds()
				r.MiB = u.SysUsage().(*syscall.Rusage).Maxrss / 1024
			}
			if j.Role == "check" && len(j.Args) > 0 && j.Args[0] == "command" && book.Sensitive(r.Output) {
				r.Output = "[private output withheld]"
			}
			r.Nonce = t.Nonce
			data, _ := json.Marshal(r)
			return Atomic(path+".result", data)
		}
	}
}
