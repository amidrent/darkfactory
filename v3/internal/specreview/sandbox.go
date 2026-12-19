package specreview

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/strict"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// TerminalInfo is the subset of `hc get --json` inspected by the Stage 3 controller.
type TerminalInfo struct {
	Address string            `json:"address"`
	Name    string            `json:"name"`
	Cwd     string            `json:"cwd"`
	State   string            `json:"state"`
	PID     int               `json:"pid"`
	Argv    []string          `json:"argv"`
	Labels  map[string]string `json:"labels"`
}

// HerdrRPC abstracts native `hc` RPC calls (never shelling out to `hc-space`).
type HerdrRPC interface {
	RunTerminal(ctx context.Context, params map[string]any) (address string, pid int, err error)
	Inspect(ctx context.Context, target string) (TerminalInfo, error)
	ReadScreen(ctx context.Context, address string) ([]byte, error)
	KeepOff(ctx context.Context, address string) error
	Kill(ctx context.Context, address string) error
}

// NativeHerdrRPC talks directly to Herdr Core via `hc connect` JSON-RPC 2.0 and `hc` CLI.
type NativeHerdrRPC struct {
	HCBin string // defaults to "hc"
}

func (n NativeHerdrRPC) bin() string {
	if strings.TrimSpace(n.HCBin) != "" {
		return n.HCBin
	}
	return "hc"
}

func (n NativeHerdrRPC) hcCmd(ctx context.Context, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, n.bin(), args...)
	for _, k := range []string{"PATH", "HOME", "LANG", "XDG_RUNTIME_DIR", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "HC_SESSION", "HC_SCOPE", "HC_CONTEXT", "HERDR_CONTEXT", "TERM"} {
		if v, ok := os.LookupEnv(k); ok {
			c.Env = append(c.Env, k+"="+v)
		}
	}
	return c
}

// RunTerminal spawns a visible Herdr tab via native `terminal.run` JSON-RPC 2.0.
func (n NativeHerdrRPC) RunTerminal(ctx context.Context, params map[string]any) (string, int, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var in bytes.Buffer
	reqs := []struct {
		method string
		params map[string]any
	}{
		{"hello", map[string]any{"generation": 1}},
		{"terminal.run", params},
	}
	for i, req := range reqs {
		if err := json.NewEncoder(&in).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      i + 1,
			"method":  req.method,
			"params":  req.params,
		}); err != nil {
			return "", 0, err
		}
	}
	c := n.hcCmd(rpcCtx, "connect")
	w, err := c.StdinPipe()
	if err != nil {
		return "", 0, err
	}
	r, err := c.StdoutPipe()
	if err != nil {
		return "", 0, err
	}
	if err := c.Start(); err != nil {
		return "", 0, fault.New("HERDR_CONNECT", "Verify hc is installed and the enrolled Core is available")
	}
	defer func() { _ = w.Close(); cancel(); _ = c.Wait() }()
	if _, err := in.WriteTo(w); err != nil {
		return "", 0, fault.New("HERDR_CONNECT", "Failed to send terminal.run request to Herdr Core")
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 8192), 2<<20)
	for sc.Scan() {
		line := sc.Bytes()
		var resp struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Data struct{ Kind string } }
		}
		if len(line) == 0 || strict.Decode(line, &resp) != nil {
			continue
		}
		if resp.Error != nil {
			return "", 0, fault.New("HERDR_SPAWN", "Herdr Core rejected terminal.run: "+resp.Error.Data.Kind)
		}
		if resp.ID == 2 {
			var b struct {
				Address string `json:"address"`
				PID     int    `json:"pid"`
			}
			if strict.Decode(resp.Result, &b) == nil && b.Address != "" {
				return b.Address, b.PID, nil
			}
		}
	}
	return "", 0, fault.New("HERDR_PROTOCOL", "Missing acknowledgement for terminal.run")
}

func (n NativeHerdrRPC) hcRun(ctx context.Context, timeout time.Duration, args ...string) ([]byte, error) {
	cCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := n.hcCmd(cCtx, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fault.New("HERDR_RPC", "Native hc command failed")
	}
	return out, nil
}

func (n NativeHerdrRPC) Inspect(ctx context.Context, target string) (TerminalInfo, error) {
	raw, err := n.hcRun(ctx, 5*time.Second, "get", "--json", "--", target)
	if err != nil {
		return TerminalInfo{}, err
	}
	var info TerminalInfo
	if strict.Decode(raw, &info) != nil {
		return TerminalInfo{}, fault.New("HERDR_INSPECT", "Invalid JSON from hc get")
	}
	return info, nil
}

func (n NativeHerdrRPC) ReadScreen(ctx context.Context, address string) ([]byte, error) {
	return n.hcRun(ctx, 5*time.Second, "read", "--json", "--lines", "0", "--", address)
}

func (n NativeHerdrRPC) KeepOff(ctx context.Context, address string) error {
	_, err := n.hcRun(ctx, 4*time.Second, "keep", "--off", "--json", "--", address)
	return err
}

func (n NativeHerdrRPC) Kill(ctx context.Context, address string) error {
	_, err := n.hcRun(ctx, 5*time.Second, "kill", "--json", "--", address)
	return err
}

// SandboxSpec holds the paths and adapter configuration for building a read-only
// OS-sandboxed Stage 3 reviewer command.
type SandboxSpec struct {
	Seat              runtime.Seat
	Repo              string
	CaseID            string
	StagedTranscript  string
	StagedPrompt      string
	StagedReviewerDoc string
	TmpHome           string
	TmpOutDir         string
	OutFile           string
	PromptText        string
	PiRunnerBin       string
	PiCodexBin        string
	BwrapBin          string
	SkipBinLookup     bool // for pure unit tests asserting argv structure
}

var nodeModulesPkgRe = regexp.MustCompile(`^(.*/node_modules/(?:@[^/]+/[^/]+|[^/]+))/`)

func validateSandboxPathBasic(p string) error {
	if strings.TrimSpace(p) == "" || !filepath.IsAbs(p) {
		return fault.New("SANDBOX_PATHS", "Sandbox paths must be non-empty absolute paths")
	}
	if strings.ContainsAny(p, "\n\r\x00") {
		return fault.New("SANDBOX_PATHS", "Sandbox path contains forbidden control characters")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return fault.New("SANDBOX_PATHS", "Sandbox path must not contain parent traversal segments")
		}
	}
	return nil
}

func isDarkfactoryProtectedPath(lc string) bool {
	for _, cfg := range []string{"/.config/df", "/.config/df3"} {
		if strings.Contains(lc, cfg+"/") || strings.HasSuffix(lc, cfg) {
			return true
		}
	}
	for _, stateRoot := range []string{"/.local/state/df-live", "/.local/state/df3-live"} {
		if strings.HasSuffix(lc, stateRoot) {
			return true
		}
		needle := stateRoot + "/"
		for off := 0; off < len(lc); {
			idx := strings.Index(lc[off:], needle)
			if idx < 0 {
				break
			}
			rest := lc[off+idx+len(needle):]
			if !strings.HasPrefix(rest, "trees/") {
				return true
			}
			off += idx + len(needle)
		}
	}
	return false
}

func isSensitiveHostPath(p string) bool {
	c := filepath.Clean(p)
	lc := strings.ToLower(c)
	base := strings.ToLower(filepath.Base(c))
	if lc == "/etc/shadow" || lc == "/etc/gshadow" || lc == "/etc/hilbert" || strings.HasPrefix(lc, "/etc/hilbert/") {
		return true
	}
	if lc == "/.ssh" || strings.Contains(lc, "/.ssh/") || strings.HasSuffix(lc, "/.ssh") {
		return true
	}
	if base == ".env" || strings.HasSuffix(base, ".env") || strings.HasPrefix(base, ".env.") {
		return true
	}
	if strings.Contains(lc, "token") {
		return true
	}
	if base == "book.db" || strings.HasPrefix(base, "book.db-") {
		return true
	}
	if isDarkfactoryProtectedPath(lc) {
		return true
	}
	return false
}

func validateExtraROFile(p string) error {
	if err := validateSandboxPathBasic(p); err != nil {
		return err
	}
	if isSensitiveHostPath(p) {
		return fault.New("SANDBOX_PATHS", "Refused sensitive host path in read-only sandbox mount")
	}
	if fi, err := os.Lstat(p); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fault.New("SANDBOX_PATHS", "Refused symlink in staged read-only sandbox mount")
		}
		if fi.IsDir() {
			return fault.New("SANDBOX_PATHS", "Staged read-only sandbox mount must be a regular file")
		}
		if realP, err := filepath.EvalSymlinks(p); err == nil && isSensitiveHostPath(realP) {
			return fault.New("SANDBOX_PATHS", "Refused sensitive resolved host path in read-only sandbox mount")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if realDir, dErr := filepath.EvalSymlinks(filepath.Dir(p)); dErr == nil && isSensitiveHostPath(filepath.Join(realDir, filepath.Base(p))) {
			return fault.New("SANDBOX_PATHS", "Refused sensitive resolved host path in read-only sandbox mount")
		}
	}
	return nil
}

const reviewerDocRelPath = "library/ops/spec-review/vendor/skills/engineering/spec-review/references/reviewer.md"

func validReviewerDoc(p string) bool {
	if validateSandboxPathBasic(p) != nil || isSensitiveHostPath(p) {
		return false
	}
	// Require the canonical path even when called directly by BuildSandboxArgv.
	real, err := filepath.EvalSymlinks(p)
	if err != nil || real != p {
		return false
	}
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	return f.Close() == nil
}

// ResolveCatalogReviewerDoc pins the checklist to a specific catalog release,
// so a later switch of the current symlink cannot redirect the sandbox mount.
func ResolveCatalogReviewerDoc(catalogRoot string) (canonicalRoot, canonicalDoc string, err error) {
	invalid := fault.New("SPEC_REVIEW_SKILL_INVALID", "Expected a real catalog root, current symlink into releases/ and a readable Stage 3 reviewer.md in that release")
	if validateSandboxPathBasic(catalogRoot) != nil {
		return "", "", invalid
	}
	root := filepath.Clean(catalogRoot)
	if st, err := os.Lstat(root); err != nil || !st.IsDir() {
		return "", "", invalid
	}
	canonicalRoot, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", invalid
	}
	current := filepath.Join(canonicalRoot, "current")
	if st, err := os.Lstat(current); err != nil || st.Mode()&os.ModeSymlink == 0 {
		return "", "", invalid
	}
	release, err := filepath.EvalSymlinks(current)
	if err != nil || !isInsideRoot(release, filepath.Join(canonicalRoot, "releases")) {
		return "", "", invalid
	}
	canonicalDoc, err = filepath.EvalSymlinks(filepath.Join(release, reviewerDocRelPath))
	if err != nil || !isInsideRoot(canonicalDoc, release) || !validReviewerDoc(canonicalDoc) {
		return "", "", invalid
	}
	return canonicalRoot, canonicalDoc, nil
}

func configuredReviewerDoc() (string, string, error) {
	if root := os.Getenv("AGENT_CATALOG_ROOT"); root != "" {
		return ResolveCatalogReviewerDoc(root)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", "", nil
	}
	root := filepath.Join(home, ".local", "share", "agent-catalog")
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	return ResolveCatalogReviewerDoc(root)
}

func hostHomePaths() (string, string) {
	h, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(h) == "" {
		return "", ""
	}
	cleanH := filepath.Clean(h)
	realH := cleanH
	if r, err := filepath.EvalSymlinks(cleanH); err == nil {
		realH = r
	}
	return cleanH, realH
}

func isHostRootOrHome(p, hostHome, hostHomeReal string) bool {
	c := filepath.Clean(p)
	if c == "/" {
		return true
	}
	if hostHome != "" && c == hostHome {
		return true
	}
	if hostHomeReal != "" && c == hostHomeReal {
		return true
	}
	return false
}

func mountGitWorktreeRO(repoReal, hostHome, hostHomeReal string, addRO func(string, string)) {
	dotGit := filepath.Join(repoReal, ".git")
	fi, err := os.Lstat(dotGit)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() {
		return
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return
	}
	line := strings.TrimSpace(strings.SplitN(string(raw), "\n", 2)[0])
	if !strings.HasPrefix(line, "gitdir: ") {
		return
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir: "))
	if gitDir == "" {
		return
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoReal, gitDir)
	}
	gitDirReal, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		return
	}
	if st, err := os.Stat(gitDirReal); err != nil || !st.IsDir() || isHostRootOrHome(gitDirReal, hostHome, hostHomeReal) || isSensitiveHostPath(gitDirReal) {
		return
	}
	addRO(gitDirReal, gitDirReal)

	commonRaw, err := os.ReadFile(filepath.Join(gitDirReal, "commondir"))
	if err != nil {
		return
	}
	commonDir := strings.TrimSpace(strings.SplitN(string(commonRaw), "\n", 2)[0])
	if commonDir == "" {
		return
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(gitDirReal, commonDir)
	}
	commonReal, err := filepath.EvalSymlinks(commonDir)
	if err != nil {
		return
	}
	if st, err := os.Stat(commonReal); err != nil || !st.IsDir() || isHostRootOrHome(commonReal, hostHome, hostHomeReal) || isSensitiveHostPath(commonReal) {
		return
	}
	addRO(commonReal, commonReal)
}

func mountBinaryRO(binPath, hostHome, hostHomeReal string, addRO func(string, string), addSymlink func(string, string)) string {
	binClean := filepath.Clean(binPath)
	binReal := binClean
	if r, err := filepath.EvalSymlinks(binClean); err == nil {
		binReal = r
	}
	pkgDir := ""
	if !strings.HasPrefix(binReal, "/usr/") {
		if m := nodeModulesPkgRe.FindStringSubmatch(binReal); len(m) == 2 {
			cand := filepath.Clean(m[1])
			if st, err := os.Stat(cand); err == nil && st.IsDir() && !isHostRootOrHome(cand, hostHome, hostHomeReal) && !isSensitiveHostPath(cand) {
				pkgDir = cand
				addRO(pkgDir, pkgDir)
			}
		}
		if pkgDir == "" && !isHostRootOrHome(binReal, hostHome, hostHomeReal) && !isSensitiveHostPath(binReal) {
			addRO(binReal, binReal)
		}
	}
	if filepath.IsAbs(binClean) && !strings.HasPrefix(binClean, "/usr/") && binClean != binReal {
		if pkgDir == "" || !strings.HasPrefix(binClean, pkgDir+"/") {
			addSymlink(binReal, binClean)
		}
	}
	return binReal
}

func isForbiddenAuthTarget(p, hostHome, hostHomeReal string) bool {
	c := filepath.Clean(p)
	if isHostRootOrHome(c, hostHome, hostHomeReal) {
		return true
	}
	lc := strings.ToLower(c)
	base := strings.ToLower(filepath.Base(c))
	if lc == "/etc/shadow" || lc == "/etc/gshadow" || lc == "/etc/hilbert" || strings.HasPrefix(lc, "/etc/hilbert/") {
		return true
	}
	if lc == "/.ssh" || strings.Contains(lc, "/.ssh/") || strings.HasSuffix(lc, "/.ssh") {
		return true
	}
	if base == "book.db" || strings.HasPrefix(base, "book.db-") {
		return true
	}
	if isDarkfactoryProtectedPath(lc) {
		return true
	}
	return false
}

func resolveRegularAuthFile(src, hostHome, hostHomeReal string) (string, bool) {
	if strings.TrimSpace(src) == "" || !filepath.IsAbs(src) {
		return "", false
	}
	realP, err := filepath.EvalSymlinks(src)
	if err != nil {
		return "", false
	}
	st, err := os.Stat(realP)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	if isForbiddenAuthTarget(src, hostHome, hostHomeReal) || isForbiddenAuthTarget(realP, hostHome, hostHomeReal) {
		return "", false
	}
	return realP, true
}

// mountCLIAuthRO stages ONLY the minimal read-only CLI auth/config files needed
// for provider into ephemeral /tmp/sandbox-home inside bwrap. It NEVER mounts
// hostHome or unrelated host directories; session/cache writes stay in tmpfs.
func mountCLIAuthRO(provider, hostHome, hostHomeReal string, addDir func(string), addRO func(string, string)) {
	type authEntry struct {
		hostRel    string
		sandboxDst string
	}
	var dirs []string
	var files []authEntry
	switch provider {
	case "devin":
		dirs = []string{
			"/tmp/sandbox-home/.local/share",
			"/tmp/sandbox-home/.local/share/devin",
			"/tmp/sandbox-home/.local/share/devin/cli",
			"/tmp/sandbox-home/.config/devin",
		}
		files = []authEntry{
			{
				hostRel:    filepath.Join(".local", "share", "devin", "credentials.toml"),
				sandboxDst: "/tmp/sandbox-home/.local/share/devin/credentials.toml",
			},
			{
				hostRel:    filepath.Join(".config", "devin", "config.json"),
				sandboxDst: "/tmp/sandbox-home/.config/devin/config.json",
			},
		}
	case "agy":
		dirs = []string{
			"/tmp/sandbox-home/.gemini",
			"/tmp/sandbox-home/.gemini/antigravity-cli",
		}
		const agySandboxDir = "/tmp/sandbox-home/.gemini/antigravity-cli"
		for _, name := range []string{"antigravity-oauth-token", "installation_id", "jetski_state.pbtxt"} {
			files = append(files, authEntry{
				hostRel:    filepath.Join(".gemini", "antigravity-cli", name),
				sandboxDst: agySandboxDir + "/" + name,
			})
		}
	default:
		return
	}

	for _, d := range dirs {
		addDir(d)
	}
	if strings.TrimSpace(hostHome) == "" {
		return
	}
	for _, f := range files {
		src := filepath.Join(hostHome, f.hostRel)
		if realP, ok := resolveRegularAuthFile(src, hostHome, hostHomeReal); ok {
			addRO(realP, f.sandboxDst)
		}
	}
}

// Keep the wrapper route and the trusted agent-dir handoff in sync.
func usesPiReviewRunner(s runtime.Seat) bool {
	return s.Family == "openai" || (s.Provider == "pi" && s.Family == "deepseek")
}

// BuildSandboxArgv constructs the OS-level read-only sandboxed argv for any Stage 3 seat:
//   - OpenAI and paid Pi/DeepSeek: `pi-runner --sandbox bwrap-ro` with `--ro-bind-extra` for staged files
//   - devin/anthropic and google (agy): controller minimal-mount `bwrap` wrapper
//     (--clearenv, selective /usr + symlinks + minimal TLS/DNS /etc files, tmpfs /tmp
//     with isolated /tmp/sandbox-home, RO repo, RO staged 0600 transcript/prompt, and
//     writable ONLY the staged out dir — never mounting host root / or host $HOME).
func BuildSandboxArgv(spec SandboxSpec) ([]string, error) {
	if !spec.Seat.Valid() || !spec.Seat.Eligible("spec_review") {
		return nil, fault.New("SANDBOX_SEAT", "Seat is not eligible for spec_review")
	}
	if err := validateSandboxPathBasic(spec.Repo); err != nil {
		return nil, err
	}
	if err := validateExtraROFile(spec.StagedTranscript); err != nil {
		return nil, err
	}
	if spec.StagedPrompt != "" {
		if err := validateExtraROFile(spec.StagedPrompt); err != nil {
			return nil, err
		}
	}
	if spec.StagedReviewerDoc != "" && !validReviewerDoc(spec.StagedReviewerDoc) {
		return nil, fault.New("SPEC_REVIEW_SKILL_INVALID", "Stage 3 checklist mount requires a canonical, readable regular file")
	}
	if err := validateSandboxPathBasic(spec.TmpHome); err != nil {
		return nil, err
	}

	hostHome, hostHomeReal := hostHomePaths()
	repoClean := filepath.Clean(spec.Repo)
	repoReal := repoClean
	if r, err := filepath.EvalSymlinks(repoClean); err == nil {
		repoReal = r
	}
	if isHostRootOrHome(repoClean, hostHome, hostHomeReal) || isHostRootOrHome(repoReal, hostHome, hostHomeReal) || isSensitiveHostPath(repoClean) || isSensitiveHostPath(repoReal) {
		return nil, fault.New("SANDBOX_PATHS", "Refused unsafe sandbox repo path")
	}

	outDirClean := ""
	if spec.TmpOutDir != "" {
		if err := validateSandboxPathBasic(spec.TmpOutDir); err != nil {
			return nil, err
		}
		outDirClean = filepath.Clean(spec.TmpOutDir)
		outDirReal := outDirClean
		if r, err := filepath.EvalSymlinks(outDirClean); err == nil {
			outDirReal = r
		}
		for _, cand := range []string{outDirClean, outDirReal} {
			if isHostRootOrHome(cand, hostHome, hostHomeReal) || cand == "/etc" || cand == "/usr" || isSensitiveHostPath(cand) {
				return nil, fault.New("SANDBOX_PATHS", "Refused unsafe writable sandbox output directory")
			}
			if spec.StagedReviewerDoc != "" && (cand == spec.StagedReviewerDoc || isInsideRoot(spec.StagedReviewerDoc, cand)) {
				return nil, fault.New("SANDBOX_PATHS", "Writable sandbox output directory must not overlap the Stage 3 checklist")
			}
			if cand == repoClean || cand == repoReal ||
				strings.HasPrefix(cand, repoClean+"/") || strings.HasPrefix(cand, repoReal+"/") ||
				strings.HasPrefix(repoClean, cand+"/") || strings.HasPrefix(repoReal, cand+"/") {
				return nil, fault.New("SANDBOX_PATHS", "Writable sandbox output directory must not overlap read-only repo")
			}
		}
	}

	if usesPiReviewRunner(spec.Seat) {
		var piBin string
		if spec.SkipBinLookup {
			piBin = cmp.Or(strings.TrimSpace(spec.PiRunnerBin), strings.TrimSpace(spec.PiCodexBin), "pi-runner")
		} else {
			var ok bool
			piBin, ok = runtime.ResolvePiRunnerBin(spec.PiRunnerBin, spec.PiCodexBin)
			if !ok {
				return nil, fault.New("SANDBOX_UNAVAILABLE", "pi-runner or legacy pi-codex is required for Stage 3 bwrap-ro sandboxing")
			}
		}
		argv := []string{
			piBin,
			"--model", runtime.PiModelSpec(spec.Seat),
			"--thinking", "high",
			"--cwd", spec.Repo,
			"--sandbox", "bwrap-ro",
			"--interactive",
			"--ro-bind-extra", spec.StagedTranscript,
		}
		if spec.StagedPrompt != "" {
			argv = append(argv, "--ro-bind-extra", spec.StagedPrompt)
		}
		if spec.StagedReviewerDoc != "" {
			argv = append(argv, "--ro-bind-extra", spec.StagedReviewerDoc)
		}
		if outDirClean != "" {
			argv = append(argv, "--rw-bind-out", outDirClean)
		}
		argv = append(argv, "--tools", "read,grep,find,ls,bash", "--", spec.PromptText)
		return argv, nil
	}

	// All other adapters MUST run under controller minimal-mount bwrap.
	bwrap := strings.TrimSpace(spec.BwrapBin)
	if !spec.SkipBinLookup {
		if bwrap == "" {
			found, err := exec.LookPath("bwrap")
			if err != nil {
				return nil, fault.New("SANDBOX_UNAVAILABLE", "Linux bubblewrap (bwrap) is required for read-only Stage 3 sandboxing")
			}
			bwrap = found
		} else if _, err := os.Stat(bwrap); err != nil {
			return nil, fault.New("SANDBOX_UNAVAILABLE", "Configured bwrap binary is missing")
		}
	} else if bwrap == "" {
		bwrap = "bwrap"
	}

	var inner []string
	switch spec.Seat.Provider {
	case "devin":
		base := map[string]string{
			"swe-2.1":         "swe-2-1",
			"claude-opus-5.5": "claude-opus-5-5",
		}[spec.Seat.Model]
		if base == "" {
			return nil, fault.New("SANDBOX_UNSUPPORTED", "Unsupported devin model for Stage 3")
		}
		inner = []string{
			"devin",
			"--model", base + "-high",
			"--process-model", "in-process",
			"--permission-mode", "dangerous",
			"--respect-workspace-trust", "false",
			"--", spec.PromptText,
		}
	case "agy":
		inner = []string{
			"agy",
			"--model", runtime.AgyCLIModel(spec.Seat.Model),
			"--effort", runtime.AgyCLIEffort(spec.Seat.Model, "high"),
			"--dangerously-skip-permissions",
			"-p", spec.PromptText,
		}
	case "pi":
		model := runtime.PiModelSpec(spec.Seat)
		inner = []string{"pi"}
		if !strings.HasPrefix(model, "opencode-go/") {
			inner = append(inner, "--no-session")
		}
		inner = append(inner,
			"--print",
			"--mode", "text",
			"--model", model,
			"--thinking", "high",
			"--tools", "read,grep,find,ls",
			"--", spec.PromptText,
		)
	default:
		return nil, fault.New("SANDBOX_UNSUPPORTED", "Adapter cannot enforce read-only Stage 3 execution")
	}

	argv := []string{
		bwrap,
		"--die-with-parent",
		"--new-session",
		"--unshare-ipc",
		"--unshare-pid",
		"--unshare-uts",
		"--clearenv",
		"--ro-bind", "/usr", "/usr",
		"--symlink", "usr/bin", "/bin",
		"--symlink", "usr/lib", "/lib",
		"--symlink", "usr/lib64", "/lib64",
	}

	mountedRO := map[string]bool{
		"/usr=>/usr": true,
	}
	addRO := func(src, dst string) {
		key := src + "=>" + dst
		if mountedRO[key] {
			return
		}
		mountedRO[key] = true
		argv = append(argv, "--ro-bind", src, dst)
	}
	mountedSym := map[string]bool{}
	addSymlink := func(target, linkPath string) {
		if !filepath.IsAbs(linkPath) || linkPath == "/usr" || strings.HasPrefix(linkPath, "/usr/") {
			return
		}
		if linkPath == repoReal || strings.HasPrefix(linkPath, repoReal+"/") {
			return
		}
		if mountedSym[linkPath] {
			return
		}
		mountedSym[linkPath] = true
		argv = append(argv, "--symlink", target, linkPath)
	}

	// Minimal TLS/DNS files ONLY — never full /etc, /etc/shadow, /etc/gshadow, or /etc/hilbert.
	for _, etcPath := range []string{"/etc/ssl", "/etc/ca-certificates", "/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf"} {
		if _, err := os.Stat(etcPath); err == nil {
			addRO(etcPath, etcPath)
		}
	}

	// Ephemeral /proc, /dev, /tmp tmpfs and isolated /tmp/sandbox-home MUST precede any /tmp/* bind mounts.
	argv = append(argv,
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
		"--dir", "/tmp/sandbox-home",
		"--dir", "/tmp/sandbox-home/.cache",
		"--dir", "/tmp/sandbox-home/.config",
		"--dir", "/tmp/sandbox-home/.local",
		"--dir", "/tmp/sandbox-home/.local/share",
		"--dir", "/tmp/sandbox-home/.local/state",
	)
	mountedDir := map[string]bool{
		"/tmp/sandbox-home":              true,
		"/tmp/sandbox-home/.cache":       true,
		"/tmp/sandbox-home/.config":      true,
		"/tmp/sandbox-home/.local":       true,
		"/tmp/sandbox-home/.local/share": true,
		"/tmp/sandbox-home/.local/state": true,
	}
	addDir := func(d string) {
		if mountedDir[d] {
			return
		}
		mountedDir[d] = true
		argv = append(argv, "--dir", d)
	}

	// Mount RO repository (+ RO git worktree metadata if applicable).
	addRO(repoReal, repoReal)
	if repoClean != repoReal {
		addRO(repoClean, repoClean)
	}
	mountGitWorktreeRO(repoReal, hostHome, hostHomeReal, addRO)

	// Mount RO staged 0600 transcript and prompt.
	addRO(spec.StagedTranscript, spec.StagedTranscript)
	if spec.StagedPrompt != "" {
		addRO(spec.StagedPrompt, spec.StagedPrompt)
	}
	if spec.StagedReviewerDoc != "" {
		addRO(spec.StagedReviewerDoc, spec.StagedReviewerDoc)
	}

	// When executing for real, resolve the adapter binary, mount ONLY that binary (or its
	// node_modules package dir) RO if it resides outside /usr, and mount ONLY the exact
	// minimal RO CLI auth file(s) for the provider into /tmp/sandbox-home — never exposing host $HOME.
	if !spec.SkipBinLookup {
		foundBin, err := exec.LookPath(inner[0])
		if err != nil {
			return nil, fault.New("SANDBOX_UNAVAILABLE", "Stage 3 adapter binary is unavailable: "+inner[0])
		}
		inner[0] = mountBinaryRO(foundBin, hostHome, hostHomeReal, addRO, addSymlink)
		mountCLIAuthRO(spec.Seat.Provider, hostHome, hostHomeReal, addDir, addRO)
	}

	// Writable ONLY the staged output directory.
	if outDirClean != "" {
		argv = append(argv, "--bind", outDirClean, outDirClean)
	}

	sandboxPath := "/usr/local/bin:/usr/bin:/bin"
	if filepath.IsAbs(inner[0]) {
		binDir := filepath.Dir(inner[0])
		if binDir != "" && binDir != "/" && binDir != "/usr/local/bin" && binDir != "/usr/bin" && binDir != "/bin" {
			sandboxPath = binDir + ":" + sandboxPath
		}
	}

	argv = append(argv,
		"--chdir", repoClean,
		"--setenv", "HOME", "/tmp/sandbox-home",
		"--setenv", "XDG_CACHE_HOME", "/tmp/sandbox-home/.cache",
		"--setenv", "XDG_CONFIG_HOME", "/tmp/sandbox-home/.config",
		"--setenv", "XDG_DATA_HOME", "/tmp/sandbox-home/.local/share",
		"--setenv", "XDG_STATE_HOME", "/tmp/sandbox-home/.local/state",
		"--setenv", "TMPDIR", "/tmp",
		"--setenv", "PATH", sandboxPath,
		"--setenv", "TERM", "xterm-256color",
		"--setenv", "LANG", "C.UTF-8",
		"--setenv", "GIT_TERMINAL_PROMPT", "0",
		"--setenv", "GIT_ASKPASS", "",
		"--setenv", "GIT_CONFIG_NOSYSTEM", "1",
		"--setenv", "GIT_CONFIG_GLOBAL", "/dev/null",
		"--setenv", "GIT_NO_REPLACE_OBJECTS", "1",
	)
	if spec.OutFile != "" {
		argv = append(argv,
			"--setenv", "DF_SPEC_REVIEW_OUT", spec.OutFile,
			"--setenv", "DF3_SPEC_REVIEW_OUT", spec.OutFile,
		)
	}
	if spec.CaseID != "" {
		argv = append(argv,
			"--setenv", "DF_SPEC_REVIEW_CASE", spec.CaseID,
			"--setenv", "DF3_SPEC_REVIEW_CASE", spec.CaseID,
		)
	}
	argv = append(argv, "--")
	argv = append(argv, inner...)
	return argv, nil
}

var validHerdrNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
var herdrNameSeparatorRe = regexp.MustCompile(`[^a-z0-9]+`)

// Only the terminal name is bounded; df.run and df3.run retain the full Book identity.
func herdrTerminalName(runID string) string {
	if validHerdrNameRe.MatchString(runID) {
		return runID
	}
	hash := sha256Hex([]byte(runID))[:8]
	prefix := strings.TrimPrefix(strings.ToLower(runID), "sr-")
	prefix = strings.Trim(herdrNameSeparatorRe.ReplaceAllString(prefix, "-"), "-")
	maxPrefix := 32 - len("sr-") - 1 - len(hash)
	prefix = strings.TrimSuffix(prefix[:min(len(prefix), maxPrefix)], "-")
	if prefix == "" {
		return "sr-" + hash
	}
	return "sr-" + prefix + "-" + hash
}

// BuildHerdrRunParams constructs the native `hc` RPC `terminal.run` parameters
// implementing the exact Herdr Space visibility contract (herdr.space, space, keep: true).
func BuildHerdrRunParams(spaceID, project, caseID, runID, repo, machine, tabTitle string, argv []string, env map[string]string) (map[string]any, error) {
	if !runtime.ValidSpaceID(spaceID) {
		return nil, fault.New("HERDR_SPACE_MISSING", "Valid enrolled Herdr Space ID is required for Stage 3 visibility")
	}
	if len(argv) == 0 {
		return nil, fault.New("HERDR_ARGV", "Empty sandbox command argv")
	}
	labels := map[string]string{
		"herdr.space": spaceID,
		"space":       spaceID,
		"herdr.tab":   tabTitle,
		"df.role":     "spec_review",
		"df.project":  project,
		"df.case":     caseID,
		"df.run":      runID,
		"df3.role":    "spec_review",
		"df3.project": project,
		"df3.case":    caseID,
		"df3.run":     runID,
	}
	params := map[string]any{
		"cwd":       repo,
		"argv":      argv,
		"env":       env,
		"name":      herdrTerminalName(runID),
		"no_parent": true,
		"no_notify": true,
		"labels":    labels,
		"keep":      true,
	}
	if strings.TrimSpace(machine) != "" {
		params["on"] = strings.TrimSpace(machine)
	}
	return params, nil
}

// ExecuteRequest carries all inputs needed by an Executor to run a blind Stage 3 review.
type ExecuteRequest struct {
	Project     string
	ProjectHome string
	CaseID      string
	Round       int
	RunID       string
	SpaceID     string
	Repo        string
	Machine     string
	PiRunnerBin string
	PiCodexBin  string
	BwrapBin    string
	Seat        runtime.Seat
	Prompt      string
	SessionRaw  []byte
	WallTimeout time.Duration
}

// Executor runs the sandboxed Stage 3 blind reviewer and returns its parsed output.
type Executor interface {
	Execute(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error)
}

const maxVerdictOutBytes = 1 << 20 // 1 MiB cap on reviewer-written verdict.json

// readVerdictOutFile safely reads the untrusted reviewer-written verdict file
// without following symlinks, blocking on FIFOs/devices, or buffering unbounded data.
func readVerdictOutFile(path string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fault.New("SPEC_REVIEW_OUTPUT", "Empty Stage 3 verdict output path")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fault.New("SPEC_REVIEW_OUTPUT", "Stage 3 verdict output must be a regular file")
	}
	if st.Size() > maxVerdictOutBytes {
		return nil, fault.New("SPEC_REVIEW_OUTPUT", "Stage 3 verdict output exceeds size limit")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxVerdictOutBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxVerdictOutBytes {
		return nil, fault.New("SPEC_REVIEW_OUTPUT", "Stage 3 verdict output exceeds size limit")
	}
	return b, nil
}

// HerdrExecutor executes Stage 3 blind reviews inside a visible native Herdr tab
// with OS-level bwrap read-only sandboxing and strict `keep --off` -> `kill` cleanup.
type HerdrExecutor struct {
	RPC           HerdrRPC
	PollInterval  time.Duration
	SkipBinLookup bool
}

func resolvePiAgentDir(projectHome string) string {
	dirs := []string{strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR"))}
	hostHome, _ := os.UserHomeDir()
	for _, home := range []string{projectHome, hostHome} {
		if home != "" {
			dirs = append(dirs, filepath.Join(home, ".pi", "agent"))
		}
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return dir
		}
	}
	return ""
}

func (e HerdrExecutor) Execute(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
	rpc := e.RPC
	if rpc == nil {
		rpc = NativeHerdrRPC{}
	}
	poll := e.PollInterval
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	wall := req.WallTimeout
	if wall <= 0 {
		wall = 20 * time.Minute
	}

	catalogRoot, reviewerDoc, err := configuredReviewerDoc()
	if err != nil {
		return ReviewOutput{}, "", err
	}

	// Stage 0600 transcript and isolated /tmp home in a private 0700 directory under /tmp.
	stageDir, err := os.MkdirTemp("", "df-sr-stage-*")
	if err != nil {
		return ReviewOutput{}, "", fault.Wrap("STAGE_DIR", "Failed to create private staging dir", err)
	}
	defer os.RemoveAll(stageDir)
	_ = os.Chmod(stageDir, 0700)
	if realStage, rErr := filepath.EvalSymlinks(stageDir); rErr == nil {
		stageDir = realStage
	}

	tmpHome := filepath.Join(stageDir, "home")
	tmpOutDir := filepath.Join(stageDir, "out")
	if err := os.MkdirAll(tmpHome, 0700); err != nil {
		return ReviewOutput{}, "", err
	}
	if err := os.MkdirAll(tmpOutDir, 0700); err != nil {
		return ReviewOutput{}, "", err
	}

	stagedTranscript := filepath.Join(stageDir, "transcript_full.jsonl")
	if err := writeAtomic0600(stagedTranscript, req.SessionRaw); err != nil {
		return ReviewOutput{}, "", fault.Wrap("STAGE_TRANSCRIPT", "Failed to stage 0600 transcript", err)
	}
	outFile := filepath.Join(tmpOutDir, "verdict.json")
	promptWithPaths := fmt.Sprintf("%s\n\nStaged read-only session transcript path: %s\nWrite your final JSON verdict object to %s (and print it as the final JSON object on stdout).\n",
		reviewerChecklistInstruction(reviewerDoc)+req.Prompt, stagedTranscript, outFile)
	stagedPrompt := filepath.Join(stageDir, "prompt.txt")
	if err := writeAtomic0600(stagedPrompt, []byte(promptWithPaths)); err != nil {
		return ReviewOutput{}, "", fault.Wrap("STAGE_PROMPT", "Failed to stage 0600 prompt", err)
	}

	argv, err := BuildSandboxArgv(SandboxSpec{
		Seat:              req.Seat,
		Repo:              req.Repo,
		CaseID:            req.CaseID,
		StagedTranscript:  stagedTranscript,
		StagedPrompt:      stagedPrompt,
		StagedReviewerDoc: reviewerDoc,
		TmpHome:           tmpHome,
		TmpOutDir:         tmpOutDir,
		OutFile:           outFile,
		PromptText:        promptWithPaths,
		PiRunnerBin:       req.PiRunnerBin,
		PiCodexBin:        req.PiCodexBin,
		BwrapBin:          req.BwrapBin,
		SkipBinLookup:     e.SkipBinLookup,
	})
	if err != nil {
		return ReviewOutput{}, "", err
	}

	tabTitle := fmt.Sprintf("SpecReview %s R%d · %s/%s", req.CaseID, req.Round, req.Seat.Provider, req.Seat.Model)
	env := map[string]string{
		"HOME":                 tmpHome,
		"GIT_TERMINAL_PROMPT":  "0",
		"GIT_CONFIG_NOSYSTEM":  "1",
		"GIT_CONFIG_GLOBAL":    "/dev/null",
		"DF_SPEC_REVIEW_OUT":   outFile,
		"DF_SPEC_REVIEW_CASE":  req.CaseID,
		"DF3_SPEC_REVIEW_OUT":  outFile,
		"DF3_SPEC_REVIEW_CASE": req.CaseID,
	}
	if catalogRoot != "" {
		env["AGENT_CATALOG_ROOT"] = catalogRoot
	}
	if usesPiReviewRunner(req.Seat) {
		if agentDir := resolvePiAgentDir(req.ProjectHome); agentDir != "" {
			env["PI_CODING_AGENT_DIR"] = agentDir
		}
	}
	params, err := BuildHerdrRunParams(req.SpaceID, req.Project, req.CaseID, req.RunID, req.Repo, req.Machine, tabTitle, argv, env)
	if err != nil {
		return ReviewOutput{}, "", err
	}

	runCtx, cancel := context.WithTimeout(ctx, wall)
	defer cancel()

	addr, _, err := rpc.RunTerminal(runCtx, params)
	if err != nil {
		return ReviewOutput{}, tabTitle, err
	}

	// Always call hc keep --off BEFORE hc kill on cleanup.
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_ = rpc.KeepOff(cleanCtx, addr)
		_ = rpc.Kill(cleanCtx, addr)
	}()

	tick := time.NewTicker(poll)
	defer tick.Stop()
	var stableOut []byte
	for {
		info, err := rpc.Inspect(runCtx, addr)
		if err != nil {
			return ReviewOutput{}, tabTitle, fault.Wrap("HERDR_INSPECT", "Lost visibility of Stage 3 Herdr terminal", err)
		}
		if info.State == "finished" {
			break
		}
		if outFile != "" {
			if b, rErr := readVerdictOutFile(outFile); rErr == nil && len(bytes.TrimSpace(b)) > 0 {
				if _, pErr := ParseReviewOutput(b); pErr == nil {
					timer := time.NewTimer(250 * time.Millisecond)
					select {
					case <-runCtx.Done():
						timer.Stop()
						return ReviewOutput{}, tabTitle, fault.New("SPEC_REVIEW_TIMEOUT", "Stage 3 blind review timed out")
					case <-timer.C:
					}
					if b2, rErr2 := readVerdictOutFile(outFile); rErr2 == nil && bytes.Equal(b, b2) {
						stableOut = b2
						break
					}
				}
			}
		}
		select {
		case <-runCtx.Done():
			return ReviewOutput{}, tabTitle, fault.New("SPEC_REVIEW_TIMEOUT", "Stage 3 blind review timed out")
		case <-tick.C:
		}
	}

	// Prefer explicit isolated verdict.json written by the reviewer; fall back to Herdr screen JSON
	// only when outFile is absent or empty (never masking a hostile FIFO/symlink/oversize outFile).
	var rawOut []byte
	if len(stableOut) > 0 {
		rawOut = stableOut
	} else if b, rErr := readVerdictOutFile(outFile); rErr == nil && len(bytes.TrimSpace(b)) > 0 {
		rawOut = b
	} else if rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
		return ReviewOutput{}, tabTitle, fault.New("SPEC_REVIEW_OUTPUT", "Stage 3 verdict output file is invalid or unsafe")
	} else {
		screen, err := rpc.ReadScreen(context.Background(), addr)
		if err != nil {
			return ReviewOutput{}, tabTitle, fault.New("SPEC_REVIEW_OUTPUT", "Stage 3 reviewer exited without producing a verdict")
		}
		rawOut = extractJSONObject(screen)
	}

	parsed, err := ParseReviewOutput(rawOut)
	if err != nil {
		return ReviewOutput{}, tabTitle, err
	}
	return parsed, tabTitle, nil
}

// extractJSONObject extracts the last top-level JSON object from terminal output.
func extractJSONObject(raw []byte) []byte {
	s := bytes.TrimSpace(raw)
	// If hc read --json wrapped screen text in JSON, unwrap common "text"/"screen" field.
	var wrapped struct {
		Text   string `json:"text"`
		Screen string `json:"screen"`
		Output string `json:"output"`
	}
	if json.Unmarshal(s, &wrapped) == nil {
		for _, cand := range []string{wrapped.Text, wrapped.Screen, wrapped.Output} {
			if strings.TrimSpace(cand) != "" {
				s = []byte(cand)
				break
			}
		}
	}
	end := bytes.LastIndexByte(s, '}')
	if end < 0 {
		return s
	}
	depth := 0
	inStr := false
	esc := false
	for i := end; i >= 0; i-- {
		c := s[i]
		if esc {
			esc = false
			continue
		}
		if c == '"' {
			inStr = !inStr
			continue
		}
		if inStr {
			if c == '\\' {
				esc = true
			}
			continue
		}
		if c == '}' {
			depth++
		} else if c == '{' {
			depth--
			if depth == 0 {
				return s[i : end+1]
			}
		}
	}
	return s
}
