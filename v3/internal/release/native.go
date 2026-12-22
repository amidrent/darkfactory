package release

import (
	"context"
	"df3/internal/book"
	"df3/internal/runtime"
	"df3/internal/strict"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Native is never selected by discovery. Legacy cloud and HTTP settings are
// not release runners and cannot be combined with a native publication.
type Native struct {
	Remote, AskPass, CloudProject, Trigger, Probe string
	HealthURL                                     string `yaml:"health_url"`
}

// RemoteBinding comes from trusted per-project enrollment, not the Native
// YAML, checkout config or a claimed visibility flag. Remote is the canonical
// HTTPS clone URL (including .git). The observer must not follow redirects.
type RemoteBinding struct {
	Remote, Visibility string
}

type Pipeline struct {
	Branch string
	Native
	Project, Repo string
	Fallback      Transport                                            `yaml:"-" json:"-"` // legacy configuration only, never dispatched
	Binding       RemoteBinding                                        `yaml:"-" json:"-"`
	ObserveRemote func(context.Context, string) (RemoteBinding, error) `yaml:"-" json:"-"`
	Runner        Runner                                               `yaml:"-" json:"-"`
	Journal       *book.Book                                           `yaml:"-" json:"-"`
	// RollbackL1 checks the isolated inverse before publication. The enrolled
	// CI hook can only attest the already-pushed candidate, never the revert.
	RollbackL1 func(ctx context.Context, dir, base, sha string) ([]byte, error) `yaml:"-" json:"-"`
	effect     *operation
}

type remoteGit func(...string) ([]byte, error)

// Only the transport can prove a push never started. A nonzero exit, even
// followed by a read of B, does not exclude an in-flight server-side update.
var errPushNotSent = errors.New("release push did not start")

// Publication needs the selected immutable objects, never the checkout's
// remotes, URL rewrites, credential helpers or repo-specific Git settings.
// A disposable bare repository shares objects without copying a source tree.
func (p Pipeline) publication(ctx context.Context, dir string) (remoteGit, error) {
	if !p.Valid() || ctx.Err() != nil {
		return nil, errReleaseTarget
	}
	objects, err := runtime.Git(p.Repo, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil || !filepath.IsAbs(objects) {
		return nil, book.ErrDenied
	}
	if real, err := filepath.EvalSymlinks(objects); err != nil || real != objects {
		return nil, book.ErrDenied
	}
	if _, err := runtime.Git(dir, "init", "--bare", "--template="); err != nil {
		return nil, err
	}
	return func(args ...string) ([]byte, error) {
		call, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(call, "/usr/bin/git", append([]string{"--no-replace-objects", "-c", "core.hooksPath=/dev/null", "-c", "http.followRedirects=false", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "credential.helper="}, args...)...)
		cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ASKPASS=" + p.AskPass, "PATH=/usr/bin:/bin", "GIT_OBJECT_DIRECTORY=" + objects}
		cmd.Dir = dir
		out, err := BoundedOutput(call, cmd)
		if err != nil && len(args) > 0 && args[0] == "push" && cmd.Process == nil && call.Err() == nil {
			return nil, errPushNotSent
		}
		return out, err
	}, nil
}

var (
	githubOwner = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	cloudID     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

func (p Pipeline) validDestination() bool {
	rule := publicationPolicy(p.Project)
	if rule.branch == "" || p.Branch != rule.branch || p.Binding.Visibility != rule.visibility || p.ObserveRemote == nil {
		return false
	}
	// Compare bytes, not parsed/cleaned paths. Only a single optional .git
	// suffix is equivalent; never decode, case-fold or trim the supplied URL.
	path, ok := strings.CutPrefix(p.Binding.Remote, "https://github.com/")
	owner, repo, _ := strings.Cut(path, "/")
	return ok && len(owner) <= 39 && githubOwner.MatchString(owner) && repo == p.Project+".git" &&
		(p.Remote == p.Binding.Remote || p.Remote == strings.TrimSuffix(p.Binding.Remote, ".git"))
}

// BindPublication refuses to substitute another valid pipeline for this task.
func (p Pipeline) BindPublication(project, repo, branch string) func(context.Context) bool {
	if p.Project != project || p.Repo != repo || !filepath.IsAbs(repo) || filepath.Clean(repo) != repo || p.Branch != branch || !p.Valid() {
		return nil
	}
	return p.remoteMatches
}

func (p Pipeline) remoteMatches(ctx context.Context) bool {
	if !p.Valid() || ctx.Err() != nil {
		return false
	}
	observed, err := p.ObserveRemote(ctx, p.Binding.Remote)
	return err == nil && observed == p.Binding && ctx.Err() == nil
}

func (p Pipeline) Valid() bool {
	if !p.validDestination() {
		return false
	}
	if (p.CloudProject != "" || p.Trigger != "") && (!cloudID.MatchString(p.CloudProject) || !cloudID.MatchString(p.Trigger)) {
		return false
	}
	if p.HealthURL != "" && p.Probe != "" {
		return false
	}
	target := p.Probe
	if p.HealthURL != "" {
		target = p.HealthURL
	}
	if target == "" {
		return p.Runner != nil || p.Fallback != nil
	}
	v, e := url.Parse(target)
	if e != nil || v.Scheme != "http" || v.Hostname() != "127.0.0.1" || v.User != nil || v.RawQuery != "" || v.Fragment != "" || v.RawPath != "" || v.ForceQuery || strings.Contains(v.Path, "..") || strings.ContainsAny(v.Path, "\\\t\r\n") || p.HealthURL == "" && v.Path != "/version" {
		return false
	}
	port, e := strconv.Atoi(v.Port())
	return e == nil && port > 0 && port <= 65535
}

// The disposable repository has no origin. Refuse ambiguous, abbreviated,
// missing and multi-ref answers, including a matching SHA on a different ref.
func (p Pipeline) remoteHead(git remoteGit) (string, error) {
	ref := "refs/heads/" + p.Branch
	out, err := git("ls-remote", "--exit-code", p.Binding.Remote, ref)
	sha, ok := strings.CutSuffix(string(out), "\t"+ref+"\n")
	if err != nil || !ok || !SHA.MatchString(sha) {
		return "", errReleaseTarget
	}
	return sha, nil
}

// Only Execute creates an operation, on a private copy of the pipeline, after
// the intent transaction commits. Re-reading a journal entry grants no send.
type operation struct {
	intent  book.ReleaseStep
	target  Target
	git     remoteGit
	guard   func(context.Context, string) bool
	claimed atomic.Bool
	result  book.ReleaseEvidence
}

func (op *operation) seal(outputDigest string) {
	v := op.intent
	data, _ := json.Marshal([]any{v.ID, v.CandidateSHA256, v.TargetManifestSHA256, op.result, outputDigest})
	op.result.EvidenceSHA256 = digest(data)
}

// Both sends use the witnessed local head, never a caller-supplied refspec.
// A nil error here allows the caller to check the effect, not to assume it:
// even a clean exit still requires an exact independent remote observation.
func (p Pipeline) sendPush(ctx context.Context) (string, error) {
	op := p.effect
	v := op.intent
	sha := v.Expected.Local
	candidate := v.Stage == book.ReleasePush && sha == v.SHA
	revert := v.Stage == book.ReleaseRevertPush && v.Expected.Remote == v.SHA && sha != v.SHA && sha != op.target.Base
	if !SHA.MatchString(sha) || !candidate && !revert || !op.guard(ctx, sha) || !op.claimed.CompareAndSwap(false, true) {
		return "", ErrUncertain
	}
	_, err := op.git("push", "--no-follow-tags", "--recurse-submodules=no", p.Binding.Remote, sha+":refs/heads/"+p.Branch)
	switch err {
	case nil:
		return "", nil
	case errPushNotSent:
		return digest([]byte("RELEASE_NOT_PUSHED")), errPushNotSent
	default:
		return digest([]byte("push acknowledgement missing")), nil
	}
}

// Observe the installation and the actual branch separately. The final guard
// is essential: a read can outlive the lease, consent or local checkout.
func (p Pipeline) heads(ctx context.Context, local string) (book.ReleaseHeads, error) {
	op := p.effect
	var heads book.ReleaseHeads
	if !op.guard(ctx, local) {
		return heads, errReleaseTarget
	}
	heads.Local = local
	deployed, err := p.Runner.Installed(ctx, op.intent.Stage, op.target)
	if err != nil || !SHA.MatchString(deployed) || !op.guard(ctx, local) {
		return heads, errReleaseTarget
	}
	if deployed == op.target.SHA {
		active, err := p.Runner.Activation(ctx)
		if err != nil || !activeRevision(active, op.intent) || !op.guard(ctx, local) {
			return heads, errReleaseTarget
		}
	}
	heads.Deployed = deployed
	if !p.remoteMatches(ctx) || !op.guard(ctx, local) {
		return heads, errReleaseTarget
	}
	heads.Remote, err = p.remoteHead(op.git)
	if err != nil || !op.guard(ctx, local) {
		return heads, errReleaseTarget
	}
	return heads, nil
}

// Outside Execute the only available check is read-only attestation of the
// enrolled, already installed baseline. It cannot push, activate or restore.
func (p Pipeline) baseline(ctx context.Context, stage, sha string) (string, error) {
	if p.Runner == nil {
		return "", errReleaseTarget
	}
	t, err := p.Runner.Plan(sha)
	if err != nil || !t.matches(p, sha) || t.Base != sha || !p.remoteMatches(ctx) {
		return "", errReleaseTarget
	}
	got, err := p.Runner.Installed(ctx, stage, t)
	if err != nil || got != sha || ctx.Err() != nil {
		return "", errReleaseTarget
	}
	return got, nil
}

func (p Pipeline) Step(parent context.Context, stage, sha string) (string, error) {
	if !Allowed(p.Project) {
		return "", errPrivateRelease
	}
	if !p.Valid() || !SHA.MatchString(sha) || p.Runner == nil ||
		p.Probe != "" || p.HealthURL != "" || p.CloudProject != "" || p.Trigger != "" {
		return "", errReleaseTarget
	}
	op := p.effect
	if op == nil {
		if parent.Err() != nil {
			return "", errReleaseTarget
		}
		switch stage {
		case book.ReleaseCI, book.ReleaseDeploy, book.ReleaseSmoke, "rollback":
			ctx, cancel := context.WithTimeout(parent, 300*time.Second)
			defer cancel()
			return p.baseline(ctx, stage, sha)
		}
		return "", errReleaseTarget
	}
	v := op.intent
	if v.Stage != stage || v.SHA != sha || v.Outcome != book.ReleaseIntent || v.ID != v.StageKey(stage) ||
		v.Project != p.Project || !op.target.matches(p, sha) || v.TargetManifestSHA256 != op.target.ManifestSHA256 || op.result.Outcome != "" {
		return "", errReleaseTarget
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Minute)
	defer cancel()
	op.result = book.ReleaseEvidence{Outcome: book.ReleaseUncertain, FailureCode: "RELEASE_UNCERTAIN"}
	var outputDigest string
	defer func() { op.seal(outputDigest) }()
	before, err := p.heads(ctx, v.Expected.Local)
	if err != nil || before != v.Expected {
		op.result.Observed = before
		return "", ErrUncertain
	}
	want := before
	var passed bool
	var log string
	switch stage {
	case book.ReleaseMerge:
		if !p.canMove(ctx, before.Local, sha) {
			op.result.Observed = before
			return "", ErrUncertain
		}
		want.Local = sha
		_, err = runtime.Git(p.Repo, "merge", "--ff-only", "--no-overwrite-ignore", sha)
		passed = err == nil
	case book.ReleasePush:
		outputDigest, err = p.sendPush(ctx)
		if err == errPushNotSent {
			err = nil // require all three heads unchanged below
		} else {
			want.Remote, passed = sha, true
		}
	case book.ReleaseCI, book.ReleaseDeploy, book.ReleaseSmoke:
		a := Action{v.ID, stage, stage, p.Project, p.Branch, sha, v.TargetManifestSHA256}
		if stage == book.ReleaseSmoke {
			a.Name = op.target.SmokeAction
		}
		if !a.Valid(op.target) {
			return "", ErrUncertain
		}
		call, stop := context.WithTimeout(ctx, op.target.SmokeTimeout)
		raw, runErr := p.Runner.Run(call, Invocation{Action: a, op: op})
		if runErr == nil && op.claimed.Load() && call.Err() == nil {
			passed, log, err = checkReceipt(raw, a)
		} else {
			err = book.ErrDenied
		}
		stop()
		outputDigest = digest(raw)
		if stage == book.ReleaseDeploy && passed {
			want.Deployed = sha
		}
	default:
		return "", ErrUncertain
	}
	after, observedErr := p.heads(ctx, want.Local)
	op.result.Observed = after
	// A definite negative receipt can arrive after activation. Only accept S
	// when heads also verified the independent, attempt-bound activation.
	if stage == book.ReleaseDeploy && !passed && after.Deployed == sha {
		want.Deployed = sha
	}
	if err != nil || observedErr != nil || after != want {
		return "", ErrUncertain
	}
	if !passed {
		op.result.Outcome, op.result.FailureCode = book.ReleaseFailed, "RELEASE_"+strings.ToUpper(stage)
		if stage == book.ReleasePush {
			op.result.FailureCode = "RELEASE_NOT_PUSHED"
		}
		op.result.FailureDigest, op.result.LogSHA256 = outputDigest, log
		return "", book.ErrDenied
	}
	op.result.Outcome, op.result.FailureCode = book.ReleaseOK, ""
	return sha, nil
}

// HTTP probes are diagnostics, not a release stage. Even a healthy endpoint
// without a version must be corroborated by the installed baseline manifest.
func (p Pipeline) probe(ctx context.Context, sha string, transport http.RoundTripper) (string, error) {
	if !p.Valid() || !SHA.MatchString(sha) {
		return "", errReleaseTarget
	}
	target := p.Probe
	if p.HealthURL != "" {
		target = p.HealthURL
	}
	cl := http.Client{Timeout: 10 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return book.ErrDenied }}
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return "", err
	}
	res, err := cl.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", book.ErrDenied
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	if err != nil || len(data) > 4096 {
		return "", book.ErrDenied
	}
	if p.HealthURL != "" && len(data) == 0 {
		return p.baseline(ctx, "health", sha)
	}
	var probe struct {
		SHA     string
		Healthy bool
	}
	if strict.Decode(data, &probe) != nil || !probe.Healthy || probe.SHA != sha {
		return "", book.ErrDenied
	}
	return sha, nil
}
