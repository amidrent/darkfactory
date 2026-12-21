package runtime

import (
	"df3/internal/book"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// AgyModeInteractivePersist spawns visible interactive `agy -i` inside the
	// project's Herdr Space and instructs Turn 1 to arm `agy-persist:persist_arm`.
	AgyModeInteractivePersist = "interactive_persist"
	// AgyModeHeadlessPersist spawns `agy-persist run` for unattended batch/overnight
	// profiles or automatic wave-rotation fallback on context rot/quota.
	AgyModeHeadlessPersist = "headless_persist"

	// CodexBackendCodex always uses native `codex` CLI + Linux bwrap sandbox.
	CodexBackendCodex = "codex"
	// CodexBackendPi routes eligible non-persistent Codex seats through `pi-codex`
	// while preserving native `codex` + bwrap whenever persistent Codex or strict
	// workspace-write sandboxing is required.
	CodexBackendPi = "pi"
	// CodexBackendAuto automatically routes non-persistent Codex seats through
	// `pi-codex` when available and falls back to native `codex` + bwrap otherwise.
	CodexBackendAuto = "auto"
	// CodexBackendPiPersistent routes persistent-eligible workers through confined
	// `pi-runner --sandbox bwrap-rw --persistent` (or interactive `pi --persistent`
	// under verified ExternalSandbox), while keeping quick workers non-persistent
	// writable and read-only reviews on `bwrap-ro` (non-persistent).
	CodexBackendPiPersistent = "pi-persistent"

	// CodexModePi marks Herdr terminal launches routed through legacy `pi-codex`.
	CodexModePi = "pi-codex"
	// CodexModePiRunner marks non-persistent Herdr terminal launches routed through `pi-runner`.
	CodexModePiRunner = "pi-runner"
	// CodexModePiPersistent marks persistent-eligible worker launches routed through Pi.
	CodexModePiPersistent = "pi-persistent"
)

// ValidCodexBackend reports whether mode is empty or a supported Codex backend policy.
func ValidCodexBackend(mode string) bool {
	return mode == "" || mode == CodexBackendCodex || mode == CodexBackendPi || mode == CodexBackendAuto || mode == CodexBackendPiPersistent
}

// shouldUsePiPersistent is the single unified eligibility rule shared by both
// provider="pi" and provider="codex" (with codex_backend="pi-persistent").
// Quick profile workers and read-only roles ALWAYS return false.
func shouldUsePiPersistent(j Job) bool {
	if !IsWritableRole(j.Role) || j.ReadOnly || j.Profile == book.ProfileQuick {
		return false
	}
	return j.Effort == "persistent" ||
		j.Profile == book.ProfileFeature ||
		j.Profile == book.ProfileResearch ||
		j.Profile == book.ProfileHardened
}

// RequiresNativeCodex reports whether j requires full native `codex` CLI + Linux
// bwrap workspace-write sandboxing instead of single-shot `pi-codex`.
// Without confirmed external isolation (cfg.ExternalSandbox == true), NEVER route
// hardened profile seats OR any workspace-write seat onto `pi-codex`.
func RequiresNativeCodex(j Job, cfg Interactive) bool {
	// Quick is always non-persistent; verified external isolation supplies
	// the writable boundary even for a strict scope.
	if cfg.ExternalSandbox && IsWritableRole(j.Role) && !j.ReadOnly && j.Profile == book.ProfileQuick {
		return false
	}
	if j.Effort == "persistent" {
		return true
	}
	if !cfg.ExternalSandbox {
		if j.Profile == book.ProfileHardened {
			return true
		}
		if !j.ReadOnly || IsWritableRole(j.Role) {
			return true
		}
	}
	if IsWritableRole(j.Role) && (j.ScopeMode == "strict" || j.Profile == book.ProfileHardened || j.Profile == book.ProfileResearch) {
		return true
	}
	return false
}

// IsAutoPiCodexEligible reports whether j is a non-persistent Codex seat eligible
// for automatic routing through `pi-codex` under `codex_backend: "auto"`.
func IsAutoPiCodexEligible(j Job, cfg Interactive) bool {
	if RequiresNativeCodex(j, cfg) {
		return false
	}
	if j.ReadOnly {
		return true
	}
	return cfg.ExternalSandbox && IsWritableRole(j.Role) && j.Profile == book.ProfileQuick
}

func validExecName(bin string) bool {
	return bin == "" || !strings.ContainsAny(bin, "\x00\n\r\t ")
}

func checkExecFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0
}

func resolveExplicitExec(bin string) (string, bool) {
	if filepath.IsAbs(bin) {
		if checkExecFile(bin) {
			return bin, true
		}
		return "", false
	}
	if found, err := exec.LookPath(bin); err == nil {
		return found, true
	}
	return "", false
}

// ResolvePiRunnerBin locates an executable Pi sandbox wrapper, preferring
// primary (PiRunnerBin) -> legacy (PiCodexBin) -> `pi-runner` -> `pi-codex`.
// When primary or legacy is explicitly configured, missing configured binaries
// fail closed rather than silently falling back to ambient PATH entries.
func ResolvePiRunnerBin(primary, legacy string) (string, bool) {
	p := strings.TrimSpace(primary)
	l := strings.TrimSpace(legacy)
	if !validExecName(p) || !validExecName(l) {
		return "", false
	}
	if p != "" || l != "" {
		if p != "" {
			if found, ok := resolveExplicitExec(p); ok {
				return found, true
			}
		}
		if l != "" {
			if found, ok := resolveExplicitExec(l); ok {
				return found, true
			}
		}
		return "", false
	}
	home, _ := os.UserHomeDir()
	for _, name := range []string{"pi-runner", "pi-codex"} {
		if found, err := exec.LookPath(name); err == nil {
			return found, true
		}
		if home != "" {
			cand := filepath.Join(home, ".agents", "bin", name)
			if checkExecFile(cand) {
				return cand, true
			}
		}
	}
	return "", false
}

// The legacy wrapper is compatible with read-only reviews, not bwrap-rw
// or --persistent. Never use the configured legacy slot for a write lease.
func resolveConfinedPiRunner(cfg Interactive) (string, bool) {
	bin, ok := ResolvePiRunnerBin(cfg.PiRunnerBin, "")
	if !ok || filepath.Base(bin) != "pi-runner" {
		return "", false
	}
	real, err := filepath.EvalSymlinks(bin)
	if err != nil || filepath.Base(real) == "pi-codex" {
		return "", false
	}
	return bin, true
}

// ResolvePiCodexBin locates an executable `pi-codex` wrapper binary.
func ResolvePiCodexBin(configured string) (string, bool) {
	bin := strings.TrimSpace(configured)
	if !validExecName(bin) {
		return "", false
	}
	if bin != "" {
		return resolveExplicitExec(bin)
	}
	if found, err := exec.LookPath("pi-codex"); err == nil {
		return found, true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cand := filepath.Join(home, ".agents", "bin", "pi-codex")
		if checkExecFile(cand) {
			return cand, true
		}
	}
	return "", false
}

type codexRouteKind int

const (
	codexRouteNative codexRouteKind = iota
	codexRoutePiWrapper
	codexRoutePiPersistent
	codexRoutePiDirect
)

func resolveCodexRoute(j Job, cfg Interactive) (kind codexRouteKind, piBin string, err error) {
	if !ValidCodexBackend(j.CodexBackend) || !ValidCodexBackend(cfg.CodexBackend) || !validExecName(cfg.PiRunnerBin) || !validExecName(cfg.PiCodexBin) {
		return codexRouteNative, "", book.ErrDenied
	}
	policy := cfg.CodexBackend
	explicitJob := false
	if j.CodexBackend != "" {
		policy = j.CodexBackend
		explicitJob = true
	}
	if policy == "" {
		policy = CodexBackendCodex
	}
	// Hardened Pi reviewers cannot use bash to send a verdict. Keep the
	// native read-only Codex sandbox, or deny a forced Pi backend.
	if isSimplifyReview(j.Role) && j.Profile == book.ProfileHardened {
		if explicitJob && (policy == CodexBackendPi || policy == CodexBackendPiPersistent) {
			return codexRouteNative, "", book.ErrDenied
		}
		return codexRouteNative, "", nil
	}
	switch policy {
	case CodexBackendCodex:
		return codexRouteNative, "", nil
	case CodexBackendPi:
		if RequiresNativeCodex(j, cfg) {
			if explicitJob {
				return codexRouteNative, "", book.ErrDenied
			}
			return codexRouteNative, "", nil
		}
		resolved, ok := ResolvePiRunnerBin(cfg.PiRunnerBin, cfg.PiCodexBin)
		if !ok {
			return codexRouteNative, "", book.ErrDenied
		}
		return codexRoutePiWrapper, resolved, nil
	case CodexBackendAuto:
		if !IsAutoPiCodexEligible(j, cfg) {
			return codexRouteNative, "", nil
		}
		resolved, ok := ResolvePiRunnerBin(cfg.PiRunnerBin, cfg.PiCodexBin)
		// Preserve the ordinary single-shot wrapper route when available.
		// Quick workers must not fall through to native danger-full-access.
		if !j.ReadOnly && (!ok || j.Effort == "persistent" || j.ScopeMode == "strict") {
			return codexRoutePiDirect, "pi", nil
		}
		if !ok {
			if isSimplifyReview(j.Role) {
				return codexRouteNative, "", book.ErrDenied
			}
			return codexRouteNative, "", nil
		}
		return codexRoutePiWrapper, resolved, nil
	case CodexBackendPiPersistent:
		// Case 1: Hardened without ExternalSandbox retains native codex (or fails closed if explicit).
		if j.Profile == book.ProfileHardened && !cfg.ExternalSandbox {
			if explicitJob {
				return codexRouteNative, "", book.ErrDenied
			}
			return codexRouteNative, "", nil
		}
		// Case 2: Persistent-eligible worker -> confined pi-runner --sandbox bwrap-rw (or direct pi under ExternalSandbox).
		if shouldUsePiPersistent(j) {
			if cfg.ExternalSandbox {
				return codexRoutePiPersistent, "pi", nil
			}
			resolved, ok := resolveConfinedPiRunner(cfg)
			if !ok {
				return codexRouteNative, "", book.ErrDenied
			}
			return codexRoutePiPersistent, resolved, nil
		}
		// Case 3: Quick/non-persistent writable worker -> native codex locally, non-persistent pi under ExternalSandbox.
		if IsWritableRole(j.Role) && !j.ReadOnly {
			if cfg.ExternalSandbox {
				return codexRoutePiDirect, "pi", nil
			}
			return codexRouteNative, "", nil
		}
		// Case 4: Read-only reviewers -> non-persistent pi-runner (bwrap-ro or hardened read-only).
		resolved, ok := ResolvePiRunnerBin(cfg.PiRunnerBin, cfg.PiCodexBin)
		if !ok {
			return codexRouteNative, "", book.ErrDenied
		}
		return codexRoutePiWrapper, resolved, nil
	default:
		return codexRouteNative, "", book.ErrDenied
	}
}

// ResolveCodexBackend decides whether a Codex-provider job routes through Pi
// or preserves native `codex` CLI + Linux bwrap sandbox, enforcing fail-closed validation.
func ResolveCodexBackend(j Job, cfg Interactive) (usePi bool, piBin string, err error) {
	route, bin, err := resolveCodexRoute(j, cfg)
	if err != nil {
		return false, "", err
	}
	return route != codexRouteNative, bin, nil
}

func piPersistentTarget(j Job, effort string) (targetModel string, persistentFlag bool, thinking string) {
	if j.Seat.Family == "openai" && j.Seat.Model == "gpt-6.3-astra" {
		return "openai/gpt-6.3-astra-persistent", true, "high"
	}
	return PiModelSpec(j.Seat), false, effort
}

func buildPiPersistentArgv(j Job, cfg Interactive, piBin, effort, prompt string) ([]string, error) {
	targetModel, persistentFlag, thinking := piPersistentTarget(j, effort)
	if cfg.ExternalSandbox {
		argv := []string{"pi", "--model", targetModel}
		if persistentFlag {
			argv = append(argv, "--persistent")
		}
		argv = append(argv, "--thinking", thinking, "--", prompt)
		return argv, nil
	}
	if j.Profile == book.ProfileHardened {
		return nil, book.ErrDenied
	}
	if piBin == "" {
		var ok bool
		piBin, ok = resolveConfinedPiRunner(cfg)
		if !ok {
			return nil, book.ErrDenied
		}
	}
	argv := []string{piBin, "--model", targetModel}
	if persistentFlag {
		argv = append(argv, "--persistent")
	}
	argv = append(argv, "--thinking", thinking, "--cwd", j.Tree, "--sandbox", "bwrap-rw", "--interactive", "--", prompt)
	return argv, nil
}

// The session records the two pieces of --model separately, including
// the persistent alias and any provider mapping made by PiModelSpec.
func (l launch) piUsageRoute(seat Seat) (backend, provider, model string) {
	target := PiModelSpec(seat)
	if l.Mode == CodexModePiPersistent {
		target, _, _ = piPersistentTarget(Job{Seat: seat}, "")
	}
	provider, model, ok := strings.Cut(target, "/")
	if l.Argv[1] != "--model" || l.Argv[2] != target || !ok || provider == "" || model == "" {
		return "", "", ""
	}
	return "pi", provider, model
}

func piWrapperMode(piBin string) string {
	if filepath.Base(piBin) == "pi-runner" {
		return CodexModePiRunner
	}
	return CodexModePi
}

func hasSpecReviewsAncestor(cleanAbs string) bool {
	parts := strings.Split(filepath.ToSlash(cleanAbs), "/")
	for i := 1; i < len(parts)-1; i++ {
		if parts[i] == "spec-reviews" {
			rel := strings.Join(parts[i+1:], "/")
			return rel != "" && filepath.IsLocal(filepath.FromSlash(rel))
		}
	}
	return false
}

func validateSpecSnapshotMountPath(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\x00\n\r") {
		return "", book.ErrDenied
	}
	if !filepath.IsAbs(raw) || filepath.Clean(raw) != raw {
		return "", book.ErrDenied
	}
	for _, seg := range strings.Split(filepath.ToSlash(raw), "/") {
		if seg == ".." {
			return "", book.ErrDenied
		}
	}
	if !hasSpecReviewsAncestor(raw) {
		return "", book.ErrDenied
	}
	linfo, err := os.Lstat(raw)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return "", book.ErrDenied
	}
	realPath, err := filepath.EvalSymlinks(raw)
	if err != nil || realPath != raw || !hasSpecReviewsAncestor(realPath) {
		return "", book.ErrDenied
	}
	lcPath := strings.ToLower(filepath.ToSlash(realPath))
	lcBase := strings.ToLower(filepath.Base(realPath))
	if lcPath == "/etc/shadow" || lcPath == "/etc/gshadow" || lcPath == "/etc/hilbert" || strings.HasPrefix(lcPath, "/etc/hilbert/") ||
		strings.Contains(lcPath, "/.ssh/") || strings.HasSuffix(lcPath, "/.ssh") ||
		lcBase == ".env" || strings.HasPrefix(lcBase, ".env.") || strings.HasSuffix(lcBase, ".env") ||
		lcBase == "book.db" || strings.HasPrefix(lcBase, "book.db-") {
		return "", book.ErrDenied
	}
	return realPath, nil
}

func specCriticRoBindExtras(j Job) ([]string, error) {
	var extras []string
	seen := make(map[string]bool, 2)
	for _, raw := range []string{j.SpecSnapshotPath, j.PlanSnapshotPath} {
		if raw == "" {
			continue
		}
		validPath, err := validateSpecSnapshotMountPath(raw)
		if err != nil {
			return nil, err
		}
		if !seen[validPath] {
			seen[validPath] = true
			extras = append(extras, validPath)
		}
	}
	return extras, nil
}

func buildPiCodexArgv(bin string, j Job, effort, prompt string) ([]string, error) {
	argv := []string{
		bin,
		"--model", PiModelSpec(j.Seat),
		"--thinking", effort,
		"--cwd", j.Tree,
	}
	if j.ReadOnly {
		if j.Profile == book.ProfileHardened {
			// Spec §2.2: bwrap-ro is authorized strictly for non-hardened read-only
			// review roles. Hardened read-only jobs (only reachable under ExternalSandbox)
			// remain confined to legacy strict read-only tools with no bash and no interactive TUI.
			argv = append(argv, "--sandbox", "read-only", "--tools", "read,grep,find,ls")
		} else {
			// OS-level Linux bwrap --ro-bind sandbox with native interactive Pi TUI and
			// read-only inspection tools + bash (for git diff and DF3_RUN_RECEIPT exchange;
			// write/edit remain forbidden fail-closed).
			argv = append(argv, "--sandbox", "bwrap-ro", "--interactive", "--tools", "read,grep,find,ls,bash")
			if j.Role == "spec_critic" {
				extras, err := specCriticRoBindExtras(j)
				if err != nil {
					return nil, err
				}
				for _, p := range extras {
					argv = append(argv, "--ro-bind-extra", p)
				}
			}
		}
	}
	argv = append(argv, "--", prompt)
	return argv, nil
}

const (
	defaultWaveTimeoutSeconds = 3600 // 60m
	defaultMaxWaves           = 10
	defaultWallBudgetSeconds  = 14400 // 4h
	defaultMaxContinuations   = 5
)

// ValidAgyMode reports whether mode is empty or a supported AGY execution mode.
func ValidAgyMode(mode string) bool {
	return mode == "" || mode == AgyModeInteractivePersist || mode == AgyModeHeadlessPersist
}

// EffectiveAgyMode resolves the effective AGY worker execution mode with fail-closed validation.
func EffectiveAgyMode(jobMode, cfgMode string) (string, error) {
	if !ValidAgyMode(jobMode) || !ValidAgyMode(cfgMode) {
		return "", book.ErrDenied
	}
	if jobMode != "" {
		return jobMode, nil
	}
	if cfgMode != "" {
		return cfgMode, nil
	}
	return AgyModeInteractivePersist, nil
}

// AgyCLIModel translates canonical catalog model IDs to the model name
// expected by the `agy` CLI (e.g. "claude-opus-5.5" -> "claude-opus-5-5").
func AgyCLIModel(model string) string {
	if model == "claude-opus-5.5" {
		return "claude-opus-5-5"
	}
	return model
}

// AgyCLIEffort normalizes requested effort for the `agy` CLI. Claude Opus 5.5
// supports {low, medium, high}, clamping "xhigh" and "persistent" to "high".
func AgyCLIEffort(model, effort string) string {
	if model == "claude-opus-5.5" && (effort == "xhigh" || effort == "persistent") {
		return "high"
	}
	return effort
}

func buildAgyInteractiveArgv(j Job, effort, prompt string) []string {
	settings, _ := json.Marshal(map[string]any{
		"useG1Credits":      false,
		"trustedWorkspaces": []string{j.Tree},
	})
	return []string{
		"agy",
		"--model", AgyCLIModel(j.Seat.Model),
		"--effort", AgyCLIEffort(j.Seat.Model, effort),
		"--dangerously-skip-permissions",
		"--settings", string(settings),
		"-i", prompt,
	}
}

func buildAgyHeadlessPersistArgv(j Job, cfg Interactive, effort, prompt string) ([]string, error) {
	verifyCmd := strings.TrimSpace(j.VerifyCmd)
	if verifyCmd == "" && len(j.Deliverables) == 0 {
		return nil, book.ErrDenied
	}
	if verifyCmd != "" && !book.Clean(verifyCmd) {
		return nil, book.ErrDenied
	}
	for _, d := range j.Deliverables {
		if !validPath(d) {
			return nil, book.ErrDenied
		}
	}
	bin := strings.TrimSpace(cfg.AgyPersistBin)
	if bin == "" {
		bin = "agy-persist"
	}
	if strings.ContainsAny(bin, "\x00\n\r\t ") {
		return nil, book.ErrDenied
	}
	waveTimeoutSec := j.WaveTimeoutSeconds
	if waveTimeoutSec <= 0 {
		waveTimeoutSec = defaultWaveTimeoutSeconds
	}
	if waveTimeoutSec > 4*3600 {
		return nil, book.ErrDenied
	}
	maxWaves := j.MaxWaves
	if maxWaves <= 0 {
		maxWaves = defaultMaxWaves
	}
	if maxWaves > 50 {
		return nil, book.ErrDenied
	}
	wallBudgetSec := j.WallBudgetSeconds
	if wallBudgetSec <= 0 {
		wallBudgetSec = defaultWallBudgetSeconds
	}
	if wallBudgetSec > 24*3600 {
		return nil, book.ErrDenied
	}
	maxCont := j.MaxContinuations
	if maxCont <= 0 {
		maxCont = defaultMaxContinuations
	}
	if maxCont > 30 {
		return nil, book.ErrDenied
	}

	argv := []string{
		bin, "run",
		"--name", j.Task + "-" + j.ID,
		"--cwd", j.Tree,
		"--model", AgyCLIModel(j.Seat.Model),
		"--effort", AgyCLIEffort(j.Seat.Model, effort),
		"--wave-timeout", (time.Duration(waveTimeoutSec) * time.Second).String(),
		"--max-waves", strconv.Itoa(maxWaves),
		"--wall-budget", (time.Duration(wallBudgetSec) * time.Second).String(),
		"--max-continuations-per-wave", strconv.Itoa(maxCont),
		"--yolo",
	}
	if verifyCmd != "" {
		argv = append(argv, "--verify", verifyCmd)
	}
	for _, d := range j.Deliverables {
		argv = append(argv, "--deliverable", d)
	}
	argv = append(argv, "--goal", prompt)
	return argv, nil
}
