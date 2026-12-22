package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/strict"
	"encoding/json"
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

// Both Git and service tools can have descendants. Bound each stream, kill
// the process group on cancellation and never expose stderr or partial output.
type limitedOutput struct{ data bytes.Buffer }

func (out *limitedOutput) Write(p []byte) (int, error) {
	if out.data.Len()+len(p) > 64<<10 {
		return 0, book.ErrDenied
	}
	return out.data.Write(p)
}

// BoundedOutput is only for commands already constructed by the pinned Git
// transport or service runner, with an explicit environment and deadline.
func BoundedOutput(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || cmd.Cancel == nil || cmd.Env == nil || !filepath.IsAbs(cmd.Path) {
		return nil, book.ErrDenied
	}
	var stdout, stderr limitedOutput
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &stdout, &stderr, time.Second
	if cmd.Run() != nil || ctx.Err() != nil {
		return nil, book.ErrDenied
	}
	return stdout.data.Bytes(), nil
}

// Target is the service's immutable plan, not an assertion made by the
// candidate. The approved manifest covers every installed artifact and the
// digest of the enrollment (including its executable and baseline pins).
type Target struct {
	Project, Repo, Branch, Base, SHA, ManifestSHA256, SmokeAction string
	Remote, AskPass                                               string
	SmokeTimeout                                                  time.Duration
}

// Runner is supplied by the service, never decoded from fleet YAML. Run must
// execute a pinned tool directly; Installed is a separate read of the target,
// not a value copied from that tool's stdout. Plan must recheck the pins.
type Runner interface {
	Plan(sha string) (Target, error)
	Hygiene(context.Context, string, string, string) error
	Installed(context.Context, string, Target) (string, error)
	Activation(context.Context) ([]byte, error)
	Run(context.Context, Invocation) ([]byte, error)
}

func smokeAction(project string) string { return publicationPolicy(project).smoke }

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func validDigest(d string) bool { return diffSHA256.MatchString(d) && strings.Trim(d, "0") != "" }

func (t Target) matches(p Pipeline, sha string) bool {
	return t.Project == p.Project && t.Repo == p.Repo && t.Branch == p.Branch && t.SHA == sha && t.valid() &&
		t.Remote == p.Binding.Remote && t.AskPass == p.AskPass && filepath.IsAbs(t.AskPass) && filepath.Clean(t.AskPass) == t.AskPass &&
		!strings.HasPrefix(t.AskPass, p.Repo+"/")
}

func (t Target) valid() bool {
	return SHA.MatchString(t.Base) && SHA.MatchString(t.SHA) && validDigest(t.ManifestSHA256) &&
		t.Branch == publicationPolicy(t.Project).branch &&
		t.SmokeAction != "" && t.SmokeAction == smokeAction(t.Project) &&
		t.SmokeTimeout >= time.Second && t.SmokeTimeout <= 300*time.Second && t.SmokeTimeout%time.Second == 0
}

var siteID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func exactPins(pins map[string]string, names ...string) bool {
	if len(pins) != len(names) {
		return false
	}
	for _, name := range names {
		if !validDigest(pins[name]) {
			return false
		}
	}
	return true
}

// Mirror the native release-hook registry; new projects need an explicit schema.
func validProbePins(project string, probe map[string]string) bool {
	switch project {
	case "darkfactory", "agent-catalog", "bsu-cabinet-skill", "hilbert-agent", "armwrestling-world-model":
		return len(probe) == 0
	case "lh-interview-coach":
		return exactPins(probe, "listener")
	case "music-restoration":
		return exactPins(probe, "reference", "baseline", "candidate")
	case "autoresearcher":
		return exactPins(probe, "baseline", "candidate")
	default:
		return false
	}
}

// ParseTarget accepts only the service-approved D-116 site.json for this
// candidate. Never let a deploy response choose which files to hash.
func ParseTarget(project string, raw []byte, sha, bindingDigest string, baseline map[string]string) (map[string]string, error) {
	var binding, task, attempt, candidate, l1, revision, primary, activationKey string
	var artifacts, tools, probe map[string]string
	required := map[string]any{
		"binding_sha256": &binding, "task": &task, "attempt": &attempt, "candidate": &candidate,
		"l1_sha256": &l1, "artifacts": &artifacts, "revision": &revision, "primary": &primary,
		"tools": &tools, "probe": &probe, "activation_key": &activationKey,
	}
	fields, ok := strict.Object(raw)
	if !ok || len(fields) != len(required) {
		return nil, book.ErrDenied
	}
	for name, dst := range required {
		value := fields[name]
		if value == nil || string(value) == "null" || json.Unmarshal(value, dst) != nil {
			return nil, book.ErrDenied
		}
	}
	if !SHA.MatchString(sha) || candidate != sha || !validDigest(bindingDigest) || binding != bindingDigest ||
		!siteID.MatchString(task) || !siteID.MatchString(attempt) || !validDigest(l1) || !validDigest(activationKey) ||
		len(artifacts) != len(baseline) || revision == primary || artifacts[revision] != digest([]byte(sha+"\n")) || artifacts[primary] == "" {
		return nil, book.ErrDenied
	}
	action := smokeAction(project)
	if action == "" || !exactPins(tools, "observe", "checks", action) || !validProbePins(project, probe) {
		return nil, book.ErrDenied
	}
	changed := false
	for path, old := range baseline {
		next := artifacts[path]
		if !validDigest(old) || !validDigest(next) || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\r\n\t") {
			return nil, book.ErrDenied
		}
		changed = changed || old != next
	}
	if !changed { // indistinguishable installations cannot attest a new SHA
		return nil, book.ErrDenied
	}
	return artifacts, nil
}

// ObserveInstallation reads all enrolled paths and requires one complete
// manifest. A mixed, stale, replaced or partially activated set is not S.
func ObserveInstallation(ctx context.Context, t Target, baseline, target map[string]string) (string, error) {
	if len(baseline) == 0 || len(baseline) != len(target) || !SHA.MatchString(t.Base) || !SHA.MatchString(t.SHA) {
		return "", book.ErrDenied
	}
	base, next := true, true
	for path, old := range baseline {
		real, err := filepath.EvalSymlinks(path)
		if err != nil || real != path || !filepath.IsAbs(path) || ctx.Err() != nil || !validDigest(old) || !validDigest(target[path]) {
			return "", book.ErrDenied
		}
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() {
			return "", book.ErrDenied
		}
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return "", book.ErrDenied
		}
		opened, err := f.Stat()
		if err != nil || !os.SameFile(st, opened) {
			f.Close()
			return "", book.ErrDenied
		}
		h := sha256.New()
		n, err := io.CopyN(h, f, st.Size())
		f.Close()
		after, pathErr := os.Lstat(path)
		if err != nil || pathErr != nil || !os.SameFile(st, after) || after.Size() != n || after.ModTime() != st.ModTime() || ctx.Err() != nil {
			return "", book.ErrDenied
		}
		got := fmt.Sprintf("%x", h.Sum(nil))
		base, next = base && got == old, next && got == target[path]
	}
	switch {
	case base && (!next || t.Base == t.SHA):
		return t.Base, nil
	case next && !base && t.Base != t.SHA:
		return t.SHA, nil
	default:
		return "", book.ErrDenied
	}
}

// The activation supervisor reports the running revision separately from the
// deploy process. A matching file set alone might still be inactive, and an
// old activation of the same commit cannot acknowledge a different attempt.
func activeRevision(raw []byte, v book.ReleaseStep) bool {
	var observed struct {
		SHA      string `json:"active_sha"`
		Key      string `json:"deployment_key"`
		Manifest string `json:"manifest_sha256"`
	}
	fields, ok := strict.Object(raw)
	return ok && len(fields) == 3 && fields["active_sha"] != nil && fields["deployment_key"] != nil && fields["manifest_sha256"] != nil &&
		json.Unmarshal(raw, &observed) == nil && observed.SHA == v.SHA && observed.Key == v.StageKey(book.ReleaseDeploy) &&
		observed.Manifest == v.TargetManifestSHA256
}

// Action travels on stdin for idempotency and receipt binding. Only Name and
// SHA are argv data. Stage selects one of three fixed executable paths.
type Action struct {
	Key            string `json:"key"`
	Stage          string `json:"stage"`
	Name           string `json:"action"`
	Project        string `json:"project"`
	Branch         string `json:"branch"`
	SHA            string `json:"sha"`
	ManifestSHA256 string `json:"manifest_sha256"`
}

func (a Action) Valid(t Target) bool {
	if !t.valid() || !validDigest(a.Key) || a.ManifestSHA256 != t.ManifestSHA256 ||
		a.Project != t.Project || a.Branch != t.Branch || a.SHA != t.SHA || a.SHA == t.Base {
		return false
	}
	switch a.Stage {
	case book.ReleaseCI, book.ReleaseDeploy:
		return a.Name == a.Stage
	case book.ReleaseSmoke:
		return a.Name == smokeAction(a.Project) && a.Name == t.SmokeAction
	}
	return false
}

// Invocation cannot be reconstructed from JSON, a durable intent or an old
// receipt. Execute consumes the in-process grant once, after tool resolution and
// immediately before exec. Only the data portion crosses the process boundary.
type Invocation struct {
	Action
	op *operation
}

func (i Invocation) claim(ctx context.Context, t Target) bool {
	deadline, bounded := ctx.Deadline()
	return bounded && time.Until(deadline) <= t.SmokeTimeout && ctx.Err() == nil &&
		i.op != nil && i.op.target == t && i.Valid(t) && i.Key == i.op.intent.ID && i.Stage == i.op.intent.Stage &&
		!i.op.claimed.Load() && i.op.guard(ctx, t.SHA) && i.op.claimed.CompareAndSwap(false, true)
}

// Execute selects a fixed sibling of the pinned service helper. Neither the
// private enrollment path nor credentials are part of the request or env.
func (i Invocation) Execute(ctx context.Context, t Target) ([]byte, error) {
	if !i.claim(ctx, t) {
		return nil, book.ErrDenied
	}
	input, err := json.Marshal(i.Action)
	if err != nil {
		return nil, book.ErrDenied
	}
	dir := filepath.Dir(t.AskPass)
	cmd := exec.CommandContext(ctx, filepath.Join(dir, i.Stage), i.Name, i.SHA)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, []string{"PATH=/usr/bin:/bin"}, bytes.NewReader(input)
	return BoundedOutput(ctx, cmd)
}

// A successful process exit, echoed SHA or HTTP status is not an observation.
// Require a stage-specific assertion for this exact request. Only an explicit
// negative receipt with a private log digest is a definite action failure.
type actionReceipt struct {
	Action
	L1           *bool  `json:"l1,omitempty"`
	RemoteChecks *bool  `json:"remote_checks,omitempty"`
	Activated    *bool  `json:"activated,omitempty"`
	Healthy      *bool  `json:"healthy,omitempty"`
	LogSHA256    string `json:"log_sha256,omitempty"`
}

func checkReceipt(raw []byte, a Action) (passed bool, log string, err error) {
	var r actionReceipt
	if len(raw) > 64<<10 {
		return false, "", book.ErrDenied
	}
	fields, ok := strict.Object(raw)
	if !ok || json.Unmarshal(raw, &r) != nil || r.Action != a {
		return false, "", book.ErrDenied
	}
	for _, k := range []string{"key", "stage", "action", "project", "branch", "sha", "manifest_sha256"} {
		if fields[k] == nil {
			return false, "", book.ErrDenied
		}
		delete(fields, k)
	}
	if r.LogSHA256 != "" {
		delete(fields, "log_sha256")
	}
	switch {
	case a.Stage == book.ReleaseCI && len(fields) == 2 && fields["l1"] != nil && fields["remote_checks"] != nil && r.L1 != nil && r.RemoteChecks != nil:
		passed = *r.L1 && *r.RemoteChecks
	case a.Stage == book.ReleaseDeploy && len(fields) == 1 && fields["activated"] != nil && r.Activated != nil:
		passed = *r.Activated
	case a.Stage == book.ReleaseSmoke && len(fields) == 1 && fields["healthy"] != nil && r.Healthy != nil:
		passed = *r.Healthy
	default:
		return false, "", book.ErrDenied
	}
	if passed && r.LogSHA256 != "" || !passed && !validDigest(r.LogSHA256) {
		return false, "", book.ErrDenied
	}
	return passed, r.LogSHA256, nil
}
