package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/engine"
	"df3/internal/fault"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/strict"
	"df3/internal/telegram"
	"df3/internal/telemetry"
	"encoding/json"
	"errors"
	"fmt"
	"gopkg.in/yaml.v3"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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
	remoteAPI                              http.RoundTripper // never supplied by YAML
}

var (
	errBinding     = fault.New("RELEASE_BINDING", "Check the service-owned release binding, baseline, isolated Core and pinned tools")
	releaseStages  = []string{"ci", "deploy", "smoke", "rollback"}
	observeTimeout = 15 * time.Second
)

// This manifest is independent of both enrollment YAML and checkout config.
// Only the allowlisted project selects a directory; the opaque ID is compared
// as data. Never mount this directory into a worker or the L1 tools sandbox.
type releaseBinding struct {
	ID, Project, Repo, Owner, Remote, Visibility, Branch, Machine, TerminalMachine, LastVerified string
	SHA256, Artifacts                                                                            map[string]string
}

type hooks struct {
	dir, action string
	timeout     time.Duration
	binding     releaseBinding
	manifest    [sha256.Size]byte
	api         http.RoundTripper
}

func releasePath(path string, mode os.FileMode) bool {
	st, err := os.Lstat(path)
	if err != nil || st.Mode() != mode {
		return false
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	real, err := filepath.EvalSymlinks(path)
	return ok && stat.Uid == uint32(os.Geteuid()) && (st.IsDir() || stat.Nlink == 1) &&
		err == nil && filepath.IsAbs(path) && real == path
}

func fileDigestMatches(path, digest string) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return err == nil && fmt.Sprintf("%x", h.Sum(nil)) == digest
}

func (h hooks) readManifest(name string) ([]byte, error) {
	path := filepath.Join(h.dir, name)
	root := filepath.Dir(h.dir)
	for _, parent := range []string{filepath.Dir(root), filepath.Dir(filepath.Dir(root))} {
		st, err := os.Lstat(parent)
		if err != nil || !st.IsDir() || st.Mode().Perm()&0022 != 0 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			return nil, errBinding
		}
	}
	if !releasePath(root, os.ModeDir|0700) || !releasePath(h.dir, os.ModeDir|0700) || !releasePath(path, 0600) {
		return nil, errBinding
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errBinding
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || len(data) > 65536 {
		return nil, errBinding
	}
	return data, nil
}

func (h hooks) pinned() bool {
	data, err := h.readManifest("binding.json")
	if err != nil || sha256.Sum256(data) != h.manifest {
		return false
	}
	for name, digest := range h.binding.SHA256 {
		path := filepath.Join(h.dir, name)
		if !releasePath(path, 0700) || !fileDigestMatches(path, digest) {
			return false
		}
	}
	return true
}

func under(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// pathOutsideReleaseBindings rejects literal and resolved paths that overlap
// the private release-bindings root. A not-yet-created path is checked through
// its deepest existing ancestor so a symlinked parent cannot redirect a later
// MkdirAll into the service pins.
func pathOutsideReleaseBindings(path, root string) bool {
	if path == "" {
		return true
	}
	if !filepath.IsAbs(path) {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == ".." {
			return false
		}
	}
	clean := filepath.Clean(path)
	if under(clean, root) || under(root, clean) {
		return false
	}
	ancestor := clean
	for {
		if _, err := os.Lstat(ancestor); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return false
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return false
		}
		ancestor = parent
	}
	resolved, err := filepath.EvalSymlinks(ancestor)
	if err != nil || resolved != ancestor {
		return false
	}
	rel, err := filepath.Rel(ancestor, clean)
	if err != nil {
		return false
	}
	full := filepath.Join(resolved, rel)
	return !under(full, root) && !under(root, full)
}

func (c enrollment) pipeline(p engine.Policy) (release.Pipeline, error) {
	var denied release.Pipeline
	if !p.Publish || p.ValidatePublication() != nil || c.ExternalIsolation || c.Native == nil || !p.IsolatedCore(c.TerminalMachine) {
		return denied, errBinding
	}
	for provider, machine := range c.TerminalMachines {
		if machine != c.TerminalMachine || !slices.ContainsFunc(p.Seats, func(s runtime.Seat) bool { return s.Provider == provider }) {
			return denied, errBinding
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return denied, errBinding
	}
	root := filepath.Join(home, ".config", "df", "release-bindings")
	paths := []string{p.Repo, p.Root, p.Home, p.Artifacts, c.Tools, c.Spool, c.TerminalRoot}
	if c.TerminalRoot == "" && c.Spool != "" {
		paths = append(paths, c.Spool+".ports")
	}
	for _, path := range paths {
		if !pathOutsideReleaseBindings(path, root) {
			return denied, errBinding
		}
	}
	h := hooks{dir: filepath.Join(root, p.Project), action: p.SmokeCmd, timeout: time.Duration(p.SmokeTimeoutSeconds) * time.Second, api: c.remoteAPI}
	data, err := h.readManifest("binding.json")
	if err != nil {
		return denied, errBinding
	}
	keys := []string{"id", "project", "repo", "owner", "remote", "visibility", "branch", "machine", "terminalmachine", "lastverified", "sha256", "artifacts"}
	obj, ok := strict.Object(data)
	if !ok || len(obj) != len(keys) || slices.ContainsFunc(keys, func(k string) bool { return obj[k] == nil }) || json.Unmarshal(data, &h.binding) != nil {
		return denied, errBinding
	}
	b := h.binding
	h.manifest = sha256.Sum256(data)
	if b.ID != p.ReleaseBinding || b.Project != p.Project || b.Repo != p.Repo || b.Branch != p.Branch ||
		b.Machine != p.Machine || b.TerminalMachine != c.TerminalMachine || b.LastVerified != p.LastVerified ||
		b.Remote != "https://github.com/"+b.Owner+"/"+p.Project+".git" || len(b.Artifacts) == 0 ||
		*c.Native != (release.Native{Remote: b.Remote, AskPass: filepath.Join(h.dir, "askpass")}) ||
		len(c.Hooks) != len(releaseStages) || len(b.SHA256) != len(releaseStages)+1 || b.SHA256["askpass"] == "" {
		return denied, errBinding
	}
	for _, stage := range releaseStages {
		if c.Hooks[stage] != filepath.Join(h.dir, stage) || b.SHA256[stage] == "" {
			return denied, errBinding
		}
	}
	pipeline := release.Pipeline{Branch: p.Branch, Native: *c.Native, Project: p.Project, Repo: p.Repo, Runner: h,
		Binding: release.RemoteBinding{Remote: b.Remote, Visibility: b.Visibility}, ObserveRemote: h.observe}
	if !pipeline.Valid() || !h.pinned() {
		return denied, errBinding
	}
	for path, digest := range b.Artifacts {
		real, err := filepath.EvalSymlinks(path)
		if err != nil || !filepath.IsAbs(path) || real != path || under(p.Repo, path) || under(root, path) || !fileDigestMatches(path, digest) {
			return denied, errBinding
		}
	}
	return pipeline, nil
}

func (h hooks) probe(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, filepath.Join(h.dir, name), args...)
	cmd.Dir, cmd.Env = h.dir, []string{"PATH=/usr/bin:/bin"}
	out, err := release.BoundedOutput(ctx, cmd)
	return strings.TrimSuffix(string(out), "\n"), err
}

// The baseline pins in binding.json are not a prediction of what a new
// build will install. A service-owned target-<S>.json, approved before the
// first intent, binds the exact same paths to S and the current enrollment.
func (h hooks) target(sha string) (release.Target, map[string]string, error) {
	if !release.SHA.MatchString(sha) || !h.pinned() {
		return release.Target{}, nil, errBinding
	}
	b := h.binding
	t := release.Target{Project: b.Project, Repo: b.Repo, Branch: b.Branch, Base: b.LastVerified, SHA: sha,
		Remote: b.Remote, AskPass: filepath.Join(h.dir, "askpass"), ManifestSHA256: fmt.Sprintf("%x", h.manifest),
		SmokeAction: h.action, SmokeTimeout: h.timeout}
	if sha == b.LastVerified {
		return t, b.Artifacts, nil
	}
	data, err := h.readManifest("target-" + sha + ".json")
	if err != nil {
		return release.Target{}, nil, errBinding
	}
	artifacts, err := release.ParseTarget(data, sha, t.ManifestSHA256, b.Artifacts)
	if err != nil {
		return release.Target{}, nil, errBinding
	}
	t.ManifestSHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	return t, artifacts, nil
}

func (h hooks) Plan(sha string) (release.Target, error) {
	t, _, err := h.target(sha)
	return t, err
}

func (h hooks) Installed(ctx context.Context, stage string, t release.Target) (string, error) {
	current, artifacts, err := h.target(t.SHA)
	if err != nil || current != t {
		return "", errBinding
	}
	// The read-only enrollment smoke checks the already verified baseline.
	// It never activates a revision, creates evidence or authorizes a send.
	if t.SHA == t.Base && (stage == book.ReleaseSmoke || stage == "health") {
		probe, cancel := context.WithTimeout(ctx, t.SmokeTimeout)
		defer cancel()
		got, err := h.probe(probe, book.ReleaseSmoke, t.SmokeAction, t.Base)
		if err != nil || got != t.Base || probe.Err() != nil || !h.pinned() {
			return "", errBinding
		}
	}
	return release.ObserveInstallation(ctx, t, h.binding.Artifacts, artifacts)
}

// Only the activation supervisor owns this live receipt. Do not derive it
// from the requested version, staged artifacts or the deploy tool's output.
func (h hooks) Activation(ctx context.Context) ([]byte, error) {
	if ctx.Err() != nil || !h.pinned() {
		return nil, errBinding
	}
	return h.readManifest("active.json")
}

func (h hooks) Hygiene(ctx context.Context, repo, base, sha string) error {
	if repo != h.binding.Repo || base != h.binding.LastVerified || !release.SHA.MatchString(sha) || !h.pinned() {
		return errBinding
	}
	// The controller's own dfc hygiene-check implementation, not a command
	// resolved through PATH, a checkout executable or a candidate-supplied flag.
	return runHygieneCheck(ctx, []string{"--repo", repo, "--range", base + ".." + sha}, io.Discard)
}

func (h hooks) Run(ctx context.Context, a release.Invocation) ([]byte, error) {
	t, err := h.Plan(a.SHA)
	if err != nil {
		return nil, errBinding
	}
	out, err := a.Execute(ctx, t)
	if err != nil || !h.pinned() || ctx.Err() != nil {
		return nil, book.ErrDenied
	}
	return out, nil
}

// Observe GitHub directly, never an origin alias, cached assertion or redirect.
// Pipeline calls this again before the merge, push, every hook and rollback.
func (h hooks) observe(parent context.Context, remote string) (release.RemoteBinding, error) {
	var denied release.RemoteBinding
	if remote != h.binding.Remote || parent.Err() != nil || !h.pinned() {
		return denied, errBinding
	}
	ctx, cancel := context.WithTimeout(parent, observeTimeout)
	defer cancel()
	name := h.binding.Owner + "/" + h.binding.Project
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+name, nil)
	if err != nil {
		return denied, errBinding
	}
	if h.binding.Visibility == "private" {
		askCtx, cancelAsk := context.WithTimeout(ctx, observeTimeout)
		password, err := h.probe(askCtx, "askpass", "Password for 'https://github.com': ")
		cancelAsk()
		if err != nil || password == "" || strings.ContainsAny(password, " \t\r\n") {
			return denied, errBinding
		}
		req.Header.Set("Authorization", "Bearer "+password)
	}
	client := http.Client{Timeout: observeTimeout, Transport: h.api, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if client.Transport == nil {
		client.Transport = &http.Transport{DisableKeepAlives: true}
	}
	type observedResponse struct {
		res *http.Response
		err error
	}
	result := make(chan observedResponse)
	go func() {
		res, err := client.Do(req)
		select {
		case result <- observedResponse{res, err}:
		case <-ctx.Done():
			if res != nil && res.Body != nil {
				res.Body.Close()
			}
		}
	}()
	var res *http.Response
	select {
	case out := <-result:
		res, err = out.res, out.err
	case <-ctx.Done():
		return denied, errBinding
	}
	if err != nil {
		if res != nil && res.Body != nil {
			res.Body.Close()
		}
		return denied, errBinding
	}
	defer res.Body.Close()
	var observed struct {
		Name       string `json:"full_name"`
		Remote     string `json:"clone_url"`
		Visibility string `json:"visibility"`
		Private    *bool  `json:"private"`
	}
	if res.StatusCode != http.StatusOK || strict.Read(res.Body, 128<<10, &observed) != nil || observed.Name != name ||
		observed.Remote != remote || observed.Visibility != h.binding.Visibility || observed.Private == nil ||
		*observed.Private != (observed.Visibility == "private") || !h.pinned() {
		return denied, errBinding
	}
	return release.RemoteBinding{Remote: observed.Remote, Visibility: observed.Visibility}, nil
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
	if e = d.Decode(to); e != nil || d.Decode(new(any)) != io.EOF || !publicationFields(data, to) {
		return fault.New("POLICY_YAML", "Expected one YAML document with known keys and correct types. Check the cutover example")
	}
	return nil
}

// KnownFields rejects unknown keys but yaml.v3 also accepts legacy booleans,
// merges and float-to-int conversions. Distinguish omissions from explicit
// zero/false at the trust boundary, including old local-only enrollments.
func publicationFields(data []byte, to any) bool {
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil || len(doc.Content) != 1 {
		return false
	}
	fields := func(n *yaml.Node) map[string]*yaml.Node {
		m := map[string]*yaml.Node{}
		if n != nil && n.Kind == yaml.MappingNode {
			for i := 0; i < len(n.Content); i += 2 {
				m[n.Content[i].Value] = n.Content[i+1]
			}
		}
		return m
	}
	fleet, isFleet := to.(*manifest)
	planOnly := isFleet && fleet.Slots == 0 && fleet.SlotMiB == 0
	seenBindings := map[string]bool{}
	check := func(n *yaml.Node, c *enrollment) bool {
		m := fields(n)
		if n.Kind != yaml.MappingNode || m["<<"] != nil {
			return false
		}
		if v := m["native"]; v != nil {
			native := fields(v)
			if len(native) != 2 || native["remote"] == nil || native["askpass"] == nil {
				return false
			}
		}
		if v := m["hooks"]; v != nil {
			if v.Kind != yaml.MappingNode || len(c.Hooks) != len(releaseStages) || fields(v)["<<"] != nil ||
				slices.ContainsFunc(releaseStages, func(stage string) bool { return c.Hooks[stage] == "" }) {
				return false
			}
		}
		p := &c.Flat
		if policy := m["policy"]; policy != nil {
			for _, key := range []string{"project", "publish", "publish_locked", "local_merge", "release_binding", "verify_remote", "smoke_cmd", "smoke_timeout_seconds", "lastverified"} {
				if m[key] != nil {
					return false
				}
			}
			p, m = &c.Policy, fields(policy)
			if policy.Kind != yaml.MappingNode || m["<<"] != nil {
				return false
			}
		}
		for _, key := range []string{"publish", "publish_locked", "local_merge", "verify_remote"} {
			if v := m[key]; v != nil && (v.ShortTag() != "!!bool" || v.Value != "true" && v.Value != "false") {
				return false
			}
		}
		if v := m["smoke_timeout_seconds"]; v != nil {
			if v.ShortTag() != "!!int" || v.Value != strconv.Itoa(p.SmokeTimeoutSeconds) || p.SmokeTimeoutSeconds < 1 || p.SmokeTimeoutSeconds > 300 {
				return false
			}
		} else if p.Publish {
			p.SmokeTimeoutSeconds = 60
		}
		if p.PrivateOnly() && m["publish_locked"] == nil && !p.Publish && !p.LocalMerge {
			p.PublishLocked, p.ScopeMode = true, "strict"
			if c.Flat.ScopeMode == "warn" {
				c.Flat.ScopeMode = "strict"
			}
		}
		bound := m["release_binding"] != nil || m["verify_remote"] != nil || m["smoke_cmd"] != nil ||
			m["smoke_timeout_seconds"] != nil || c.Native != nil || c.Hooks != nil
		if !p.Publish {
			return !bound && c.policy().ValidatePublication() == nil
		}
		// The plan parser also consumes minimal manifests without a site.
		// These have no executable enrollment and cannot pass openSite.
		if planOnly && !bound && !p.PrivateOnly() && m["publish_locked"] == nil && m["local_merge"] == nil && p.Machine == "" && c.Spool == "" {
			return true
		}
		if c.policy().ValidatePublication() != nil || m["local_merge"] == nil || m["release_binding"] == nil ||
			m["release_binding"].ShortTag() != "!!str" || seenBindings[p.ReleaseBinding] || c.Native == nil || c.Hooks == nil {
			return false
		}
		seenBindings[p.ReleaseBinding] = true
		return true
	}
	root := doc.Content[0]
	switch v := to.(type) {
	case *enrollment:
		return check(root, v)
	case *manifest:
		projects := fields(root)["projects"]
		if fields(root)["<<"] != nil || projects == nil || projects.Kind != yaml.SequenceNode || len(projects.Content) != len(v.Projects) {
			return false
		}
		for i, n := range projects.Content {
			if !check(n, &v.Projects[i]) {
				return false
			}
		}
	}
	return true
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
	if err := p.ValidatePublication(); err != nil {
		return nil, err
	}
	if c.Flat.PublishLocked && !p.PublishLocked || c.Flat.Publish && !p.Publish || c.Flat.LocalMerge && !p.LocalMerge ||
		!p.Publish && (c.Native != nil || c.Hooks != nil) {
		return nil, errBinding
	}
	var transport release.Transport
	var observe func(context.Context) bool
	if p.Publish {
		pipeline, err := c.pipeline(p)
		if err != nil {
			return nil, err
		}
		pipeline.Journal = b
		transport = pipeline
		observe = pipeline.BindPublication(p.Project, p.Repo, p.Branch)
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
	if !interactive && (p.Publish || c.TerminalRoot != "" || c.TerminalMachine != "") {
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
			if p.Publish && (cfg.Machine == "" || cfg.Machine != c.TerminalMachine) || !cfg.Valid(p.Repo, p.Root, c.Spool) {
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
	if p.Publish {
		ctx, cancel := context.WithTimeout(context.Background(), observeTimeout)
		observed := observe != nil && observe(ctx)
		cancel()
		if !observed {
			return nil, fault.New("RELEASE_REMOTE", "Verify the enrolled repository and its live visibility before starting work")
		}
	}

	retained = true
	return &site{eng, book.Project{ID: p.Project, Name: c.Name, Space: space, DefaultProfile: p.DefaultProfile, Slots: c.Slots, Rank: c.Rank, Push: p.Publish}, c.Spool, lock}, nil
}
func enroll(b *book.Book, sites []*site) error {
	return b.Change(0, "enroll", func(x *book.Tx) error {
		for _, s := range sites {
			v := s.project
			if v.Push && !release.Allowed(v.ID) {
				return errBinding
			}
			old := x.Projects[v.ID]
			if old.Space != "" && old.Space != v.Space {
				return fault.New("SPACE_DRIFT", "Enrolled space differs from the current Book")
			}
			v.Channel = old.Channel
			v.Base = old.Base
			if v != old {
				x.Put(v)
			}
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
			if _, err := c.pipeline(p); err != nil {
				return fault.New("TELEGRAM_REMOTE", "Use a pinned HTTPS repository or explicit commit_bases")
			}
			if c.Forum.CommitBases == nil {
				c.Forum.CommitBases = map[string]string{}
			}
			base := strings.TrimSuffix(c.Native.Remote, ".git")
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
