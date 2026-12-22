package main

import (
	"bytes"
	"context"
	"df3/internal/book"
	"df3/internal/engine"
	"df3/internal/fault"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/telegram"
	"df3/internal/telemetry"
	"errors"
	"fmt"
	"gopkg.in/yaml.v3"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type enrollment struct {
	Flat                                   engine.Policy     `yaml:",inline"`
	TerminalBin                            string            `yaml:"terminal_bin"`
	TerminalMachines                       map[string]string `yaml:"terminal_machines"`
	AgyPersistBin                          string            `yaml:"agy_persist_bin"`
	PiRunnerBin                            string            `yaml:"pi_runner_bin"`
	PiCodexBin                             string            `yaml:"pi_codex_bin"`
	ExternalSandbox                        bool              `yaml:"external_sandbox"`
	Native                                 *release.Native
	Policy                                 engine.Policy
	Tools, Socket, Image                   string
	TerminalRoot, TerminalMachine          string
	Scope                                  []string
	ExternalIsolation                      bool
	Name, Space, Spool, Runner, Preference string
	Rank, Slots, WallSeconds, IdleSeconds  int
	Hooks                                  map[string]string
	Forum                                  telegram.Config
	ASR                                    string
}
type hooks struct {
	repo     string
	commands map[string]string
}

func (h hooks) Step(ctx context.Context, stage, sha string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, h.commands[stage], stage, sha)
	c.Dir = h.repo
	c.Env = []string{"PATH=/usr/bin:/bin"}
	out, e := c.Output()
	return strings.TrimSpace(string(out)), e
}
func trusted(path string) bool {
	st, e := os.Lstat(path)
	real, resolveErr := filepath.EvalSymlinks(path)
	return e == nil && resolveErr == nil && real == path && filepath.IsAbs(path) && st.Mode().IsRegular() && st.Mode().Perm()&0022 == 0 && st.Mode().Perm()&0100 != 0
}

type site struct {
	engine  *engine.Engine
	project book.Project
	spool   string
	lock    *os.File
}

func readPolicy(path string, to any) error {
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return fault.New("POLICY_MODE", "Use a regular 0600 fleet or project file")
	}
	data, e := os.ReadFile(path)
	if e != nil {
		return fault.New("POLICY_READ", "Check the enrollment path and permissions")
	}
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if e = d.Decode(to); e != nil || d.Decode(new(any)) != io.EOF {
		return fault.New("POLICY_YAML", "Expected one YAML document with known keys and correct types. Check the cutover example")
	}
	return nil
}
func (c enrollment) policy() engine.Policy {
	p := c.Policy
	if p.Project == "" {
		p = c.Flat
	} else {
		if c.Flat.RoleProviders != nil {
			p.RoleProviders = c.Flat.RoleProviders
		}
		if p.BillingModes == nil {
			p.BillingModes = c.Flat.BillingModes
		}
		if c.Flat.L1Cmd != "" {
			p.L1Cmd = c.Flat.L1Cmd
		}
		if c.Flat.L3Cmd != "" {
			p.L3Cmd = c.Flat.L3Cmd
		}
		if c.Flat.Files != nil {
			p.Files = c.Flat.Files
		}
		if c.Flat.CheckSeconds != 0 {
			p.CheckSeconds = c.Flat.CheckSeconds
		}
		if c.Flat.ScopeMode != "" {
			p.ScopeMode = c.Flat.ScopeMode
		}
		if c.Flat.Artifacts != "" {
			p.Artifacts = c.Flat.Artifacts
		}
		if c.Flat.PreviewBase != "" {
			p.PreviewBase = c.Flat.PreviewBase
		}
		if c.Flat.AgyMode != "" {
			p.AgyMode = c.Flat.AgyMode
		}
		if c.Flat.AgyFallback {
			p.AgyFallback = true
		}
		if c.Flat.CodexBackend != "" {
			p.CodexBackend = c.Flat.CodexBackend
		}
		if c.Flat.DefaultProfile != "" {
			p.DefaultProfile = c.Flat.DefaultProfile
		}
		if c.Flat.Stage3CutoverAt != 0 {
			p.Stage3CutoverAt = c.Flat.Stage3CutoverAt
		}
	}
	p.Scope = c.Scope
	return p
}
func openSite(mode string, b *book.Book, c enrollment, docs string) (*site, error) {
	p := c.policy()
	if p.Project == "" || p.Repo == "" || p.Root == "" || p.Home == "" || p.Machine == "" || c.Spool == "" {
		return nil, fault.New("PROJECT_REQUIRED", "Set project, repo, root, home, machine and spool")
	}
	if len(p.Seats) == 0 {
		return nil, fault.New("PROJECT_SEATS", "Configure at least one worker and an independent reviewer")
	}
	if c.Flat.BillingModes != nil && !maps.Equal(c.Flat.BillingModes, p.BillingModes) ||
		c.Policy.BillingModes != nil && !maps.Equal(c.Policy.BillingModes, p.BillingModes) {
		return nil, fault.New("BILLING_MODE", "Use one unambiguous billing_modes map per project")
	}
	if p.CapMicro < 0 || c.Flat.CapMicro != 0 && c.Flat.CapMicro != p.CapMicro ||
		c.Policy.CapMicro != 0 && c.Policy.CapMicro != p.CapMicro ||
		c.Flat.CallCosts != nil && !maps.Equal(c.Flat.CallCosts, p.CallCosts) ||
		c.Policy.CallCosts != nil && !maps.Equal(c.Policy.CallCosts, p.CallCosts) {
		return nil, fault.New("COST_CAP", "Keep one consistent callcosts and capmicro policy per project")
	}
	for id, bound := range p.CallCosts {
		if bound < 0 || bound > p.CapMicro || !slices.ContainsFunc(p.Seats, func(s runtime.Seat) bool { return s.Provider+"/"+s.Model == id }) {
			return nil, fault.New("COST_CAP", "Use exact enrolled seat IDs and nonnegative callcosts within capmicro")
		}
	}
	if p.Publish && !release.Allowed(p.Project) {
		return nil, fault.New("PRIVATE_RELEASE", "Publication is permanently disabled for this project")
	}
	if c.Name == "" {
		c.Name = p.Project
	}
	if c.Slots == 0 {
		c.Slots = 1
	}
	if c.WallSeconds == 0 {
		c.WallSeconds = 3600
	}
	if c.IdleSeconds == 0 {
		c.IdleSeconds = min(600, c.WallSeconds)
	}
	if p.KillFile == "" {
		p.KillFile = filepath.Join(c.Spool, "STOP")
	}
	if p.Artifacts != "" {
		if err := os.MkdirAll(p.Artifacts, 0700); err != nil {
			return nil, fault.New("L3_OUTPUT", "Cannot create the private artifact directory")
		}
	}
	var retained bool
	var e error
	if mode == "portfolio" && c.Runner == "" {
		c.Runner = "interactive"
	}
	interactive := c.Runner == "interactive"
	if !interactive && (c.TerminalRoot != "" || c.TerminalMachine != "") {
		return nil, fault.New("CLI_MODE", "Terminal paths and machines require runner interactive")
	}
	if c.Runner == "builtin" || interactive {
		if c.ExternalIsolation || !interactive && c.Socket == "" || interactive && c.Socket != "" {
			return nil, fault.New("RUNNER_MODE", "Use a socket only for the builtin gateway. Disable external isolation for native runners")
		}
		c.Runner, e = os.Executable()
		if e != nil {
			return nil, e
		}
	}
	space, e := runtime.Space(docs, p.Repo, p.Project, c.Name, c.Space)
	if e != nil {
		if errors.Is(e, runtime.ErrSpaceAbsent) {
			return nil, fault.New("HERDR_SPACE_MISSING", fmt.Sprintf("Project %s has no registered Herdr Space in %s; refusing to fall back to another Space", p.Project, filepath.Base(docs)))
		}
		return nil, fault.New("HERDR_SPACE", "Match exactly one project name, absolute repository and registered space")
	}
	p.Space = space
	if !trusted(c.Runner) {
		return nil, fault.New("RUNNER_PATH", "Use interactive, builtin or a trusted absolute executable")
	}
	if c.Rank < 1 || c.Slots < 1 || c.IdleSeconds < 1 || c.WallSeconds < c.IdleSeconds || c.WallSeconds > 86400 {
		return nil, fault.New("PROJECT_LIMITS", "Set positive rank and slots, and idle and wall timeouts in seconds")
	}

	if (p.Publish || c.Image != "") && c.ExternalIsolation || strings.HasPrefix(c.Runner, p.Repo+"/") {
		return nil, fault.New("RUNNER_TRUST", "Keep the runner outside the repo and use a trusted sandbox for publication")
	}
	for _, item := range c.Scope {
		if !filepath.IsLocal(item) || filepath.Clean(item) == "." || filepath.Clean(item) != strings.TrimSuffix(item, "/") || item == ".git" || strings.HasPrefix(item, ".git/") {
			return nil, fault.New("SCOPE_PATH", "Use clean repository-relative file names or directories with a trailing slash")
		}
	}
	if c.Tools != "" && !filepath.IsAbs(c.Tools) {
		return nil, fault.New("TOOLS_PATH", "Set an absolute tools path")
	}
	if c.Socket != "" {
		st, e := os.Lstat(c.Socket)
		if e != nil || !filepath.IsAbs(c.Socket) || st.Mode()&os.ModeSocket == 0 {
			return nil, fault.New("BROKER_SOCKET", "Point socket to an existing absolute Unix socket")
		}
	}
	var transport release.Transport = hooks{p.Repo, c.Hooks}
	if p.Publish {
		stages := []string{"push", "ci", "deploy", "smoke", "rollback"}
		if c.Native != nil {
			pipeline := release.Pipeline{Branch: p.Branch, Native: *c.Native, Project: p.Project, Repo: p.Repo, Fallback: transport}
			if !pipeline.Valid() || !trusted(pipeline.AskPass) || strings.HasPrefix(pipeline.AskPass, p.Repo+"/") {
				return nil, fault.New("NATIVE_RELEASE", "Check the explicit remote URL, independent askpass helper, CI and health target")
			}
			transport = pipeline
			stages = []string{"deploy", "rollback"}
			if pipeline.Probe == "" && pipeline.HealthURL == "" {
				stages = append(stages, "smoke")
			}
			if pipeline.CloudProject == "" {
				stages = append(stages, "ci")
			}
		}
		for _, step := range stages {
			if !trusted(c.Hooks[step]) || strings.HasPrefix(c.Hooks[step], p.Repo+"/") {
				return nil, fault.New("RELEASE_HOOK", "Set a trusted absolute executable outside the repo for "+step)
			}
		}
	}
	if !filepath.IsAbs(c.Spool) || os.MkdirAll(c.Spool, 0700) != nil {
		return nil, fault.New("SPOOL_DIRECTORY", "Create an absolute private spool outside the repo")
	}
	st, e := os.Lstat(c.Spool)
	if e != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
		return nil, fault.New("SPOOL_MODE", "The private spool must be a real directory with mode 0700")
	}
	lock, e := os.Open(c.Spool)
	if e != nil {
		return nil, e
	}

	if mode != "preference" && syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		lock.Close()
		return nil, fault.New("PROJECT_LOCK", "Another controller owns this spool")
	}
	defer func() {
		if !retained {
			lock.Close()
		}
	}()
	g := runtime.Gateway{Scope: c.Scope, Socket: c.Socket, Image: c.Image, Tools: c.Tools, ExternalIsolation: c.ExternalIsolation, Space: space, Dir: c.Spool, Runner: c.Runner, Idle: time.Duration(c.IdleSeconds) * time.Second, Wall: time.Duration(c.WallSeconds) * time.Second}
	if interactive {
		if c.TerminalRoot == "" {
			c.TerminalRoot = c.Spool + ".ports"
		}
		if os.MkdirAll(c.TerminalRoot, 0700) != nil {
			return nil, fault.New("SOCKET_DIR", "Create terminalroot as a private directory on the shared host")
		}
		bin := c.TerminalBin
		if bin == "" {
			bin = c.Runner
		}
		if !filepath.IsAbs(bin) || strings.ContainsAny(bin, "\n:") {
			return nil, fault.New("CLI_BINARY", "Use the absolute path of df3 on the CLI host")
		}
		g.Interactive = &runtime.Interactive{Root: c.TerminalRoot, Machine: c.TerminalMachine, Machines: c.TerminalMachines, Bin: bin, Home: p.Home, AgyMode: p.AgyMode, AgyPersistBin: c.AgyPersistBin, CodexBackend: p.CodexBackend, PiRunnerBin: c.PiRunnerBin, PiCodexBin: c.PiCodexBin, AgyFallback: p.AgyFallback, ExternalSandbox: c.ExternalSandbox}
		for _, s := range p.Seats {
			cfg := *g.Interactive
			if m, ok := c.TerminalMachines[s.Provider]; ok {
				cfg.Machine = m
			}
			if p.Publish && cfg.Machine == "" || !cfg.Valid(p.Repo, p.Root, c.Spool) {
				return nil, fault.New("CLI_BOUNDARY", "Check private terminalroot, home and enrolled isolated Core for publication or external sandboxing")
			}
		}
		for _, seat := range p.Seats {
			id := seat.Provider + "/" + seat.Model
			if !seat.Interactive() {
				return nil, fault.New("CLI_SEAT", "Interactive seats require a native client")
			}
			if p.CallCosts[id] != 0 || p.BillingModes[id] == "metered" {
				return nil, fault.New("COST_CAP", "Interactive seats cannot authorize metered or per-call spend")
			}
		}
	}
	eng := &engine.Engine{Policy: p, B: b, Adapter: g, Transport: transport}
	if e = eng.Validate(); e != nil {
		return nil, e
	}

	retained = true
	return &site{eng, book.Project{ID: p.Project, Name: c.Name, Space: space, DefaultProfile: p.DefaultProfile, Slots: c.Slots, Rank: c.Rank, Push: p.Publish}, c.Spool, lock}, nil
}
func enroll(b *book.Book, sites []*site) error {
	return b.Change(0, "enroll", func(x *book.Tx) error {
		for _, s := range sites {
			v := s.project
			old := x.Projects[v.ID]
			if old.Space != "" && old.Space != v.Space {
				return fault.New("SPACE_DRIFT", "Enrolled space differs from the current Book")
			}
			v.Channel = old.Channel
			v.Base = old.Base
			x.Put(v)
		}
		return nil
	})
}
func controller(ctx context.Context, mode string, b *book.Book, path, docs string) error {
	var c enrollment
	if err := readPolicy(path, &c); err != nil {
		return err
	}
	if mode == "telegram" {
		p := c.policy()
		if c.Native != nil && c.Native.Remote != "" && c.Forum.Project == p.Project && c.Forum.CommitBases[p.Project] == "" {
			pipeline := release.Pipeline{Branch: p.Branch, Native: *c.Native, Project: p.Project, Fallback: hooks{p.Repo, c.Hooks}}
			if !pipeline.Valid() {
				return fault.New("TELEGRAM_REMOTE", "Use a pinned HTTPS repository or explicit commit_bases")
			}
			if c.Forum.CommitBases == nil {
				c.Forum.CommitBases = map[string]string{}
			}
			base := strings.TrimSuffix(c.Native.Remote, ".git")
			if strings.HasPrefix(base, "https://gitlab.com/") {
				base += "/-"
			}
			c.Forum.CommitBases[p.Project] = base + "/commit"
		}
		if c.ASR != "" && !trusted(c.ASR) {
			return fault.New("TELEGRAM_ASR", "Configure a trusted absolute speech recognizer")
		}
		return telegram.Serve(ctx, telegram.Bridge{Config: c.Forum, B: b}, c.ASR)
	}
	if mode != "run" && mode != "tick" && mode != "preference" {
		return fault.New("COMMAND_UNKNOWN", "Use run, tick, request, serve, snapshot, telegram or status")
	}
	s, err := openSite(mode, b, c, docs)
	if err != nil {
		return err
	}
	defer s.lock.Close()
	eng := s.engine
	if mode == "preference" {
		return b.Change(0, "preference", func(x *book.Tx) error {
			t := x.Tasks[c.Preference]
			if x.Projects[eng.Project].Space != s.project.Space || t.Project != eng.Project || t.Status != "queued" || t.Priority >= 4 || t.Source != "" {
				return fault.New("PREFERENCE_TASK", "Choose a queued local task with priority above 4")
			}
			return x.Ask(t, "timer", "Снизить приоритет до 4?", eng.Defaults)
		})
	}
	if err = enroll(b, []*site{s}); err != nil {
		return err
	}
	if mode == "run" {
		return eng.Run(ctx, s.spool)
	}
	if err = eng.Reconcile(s.spool); err != nil {
		return err
	}
	_, free := telemetry.Memory()
	eng.Limits.FreeMiB = int(free)
	if err = runtime.Atomic(filepath.Join(s.spool, "heartbeat"), []byte(fmt.Sprint(time.Now().UnixMilli()))); err != nil {
		return err
	}
	return eng.Tick(ctx)
}
