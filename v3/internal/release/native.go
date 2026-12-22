package release

import (
	"context"
	"df3/internal/book"
	"df3/internal/runtime"
	"df3/internal/strict"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Native is never selected by discovery. Pin the exact repository and the
// local, version-reporting probe; deploy and rollback remain site hooks.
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
	Fallback      Transport
	Binding       RemoteBinding                                        `yaml:"-" json:"-"`
	ObserveRemote func(context.Context, string) (RemoteBinding, error) `yaml:"-" json:"-"`
}

// Publication needs the selected immutable objects, never the checkout's
// remotes, URL rewrites, credential helpers or repo-specific Git settings.
// A disposable bare repository shares objects without copying a source tree.
func (p Pipeline) publication(ctx context.Context, dir string) (func(...string) ([]byte, error), error) {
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
		cmd := exec.CommandContext(ctx, "/usr/bin/git", append([]string{"--no-replace-objects", "-c", "core.hooksPath=/dev/null", "-c", "http.followRedirects=false", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "credential.helper="}, args...)...)
		cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ASKPASS=" + p.AskPass, "PATH=/usr/bin:/bin", "GIT_OBJECT_DIRECTORY=" + objects}
		cmd.Dir = dir
		return cmd.Output()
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
	// Cloud Build identifiers select an existing observation, not a repo.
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
		return p.Fallback != nil
	}
	v, e := url.Parse(target)
	if e != nil || v.Scheme != "http" || v.Hostname() != "127.0.0.1" || v.User != nil || v.RawQuery != "" || v.Fragment != "" || v.RawPath != "" || v.ForceQuery || strings.Contains(v.Path, "..") || strings.ContainsAny(v.Path, "\\\t\r\n") || p.HealthURL == "" && v.Path != "/version" {
		return false
	}
	port, e := strconv.Atoi(v.Port())
	return e == nil && port > 0 && port <= 65535
}

// The transport never takes a user-supplied refspec, remote alias or options.
func (p Pipeline) push(ctx context.Context, sha string, git func(...string) ([]byte, error)) (string, error) {
	if !SHA.MatchString(sha) || !p.remoteMatches(ctx) {
		return "", errReleaseTarget
	}
	ref := "refs/heads/" + p.Branch
	if _, err := git("push", "--no-follow-tags", "--recurse-submodules=no", p.Binding.Remote, sha+":"+ref); err != nil {
		return "", book.ErrDenied
	}
	b, err := git("ls-remote", "--exit-code", p.Binding.Remote, ref)
	if err != nil || string(b) != sha+"\t"+ref+"\n" {
		return "", book.ErrDenied
	}
	return sha, nil
}

func (p Pipeline) Step(parent context.Context, stage, sha string) (string, error) {
	if !Allowed(p.Project) {
		return "", errPrivateRelease
	}
	if !p.Valid() || !SHA.MatchString(sha) || parent.Err() != nil {
		return "", errReleaseTarget
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Minute)
	defer cancel()
	switch stage {
	case "push":
		if !filepath.IsAbs(p.Repo) || filepath.Clean(p.Repo) != p.Repo {
			return "", errReleaseTarget
		}
		branch, err := runtime.Git(p.Repo, "symbolic-ref", "HEAD")
		if err != nil || branch != "refs/heads/"+p.Branch || !runtime.Clean(p.Repo, sha) {
			return "", book.ErrDenied
		}
		dir, err := os.MkdirTemp("", "df3-publish-*")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(dir)
		git, err := p.publication(ctx, dir)
		if err != nil {
			return "", err
		}
		return p.push(ctx, sha, git)
	case "ci", "deploy", "smoke", "rollback":
		if !p.remoteMatches(ctx) {
			return "", errReleaseTarget
		}
	default:
		return "", errReleaseTarget
	}
	switch stage {
	case "ci":
		if p.CloudProject == "" {
			if p.Fallback == nil {
				return "", book.ErrDenied
			}
			return p.Fallback.Step(ctx, stage, sha)
		}
		for {
			cmd := exec.CommandContext(ctx, "gcloud", "builds", "list", "--project="+p.CloudProject, "--filter=substitutions.COMMIT_SHA="+sha, "--sort-by=~createTime", "--limit=30", "--format=json(status,buildTriggerId,substitutions)")
			out, e := cmd.Output()
			var rows []struct {
				Status, BuildTriggerID string
				Substitutions          map[string]string
			}
			if e != nil || strict.Decode(out, &rows) != nil {
				return "", book.ErrDenied
			}
			for _, v := range rows {
				if v.BuildTriggerID != p.Trigger || v.Substitutions["COMMIT_SHA"] != sha || v.Substitutions["BRANCH_NAME"] != p.Branch {
					continue
				}
				switch v.Status {
				case "SUCCESS":
					return sha, nil
				case "PENDING", "QUEUED", "WORKING":
				default:
					return "", book.ErrDenied
				}
				break
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(10 * time.Second):
			}
		}
	case "smoke":
		if p.Probe == "" && p.HealthURL == "" {
			return p.Fallback.Step(ctx, stage, sha)
		}
		return p.probe(ctx, sha, &http.Transport{DisableKeepAlives: true})
	case "deploy", "rollback":
		if p.Fallback == nil {
			return "", book.ErrDenied
		}
		return p.Fallback.Step(ctx, stage, sha)
	default:
		return "", errReleaseTarget
	}
}

func (p Pipeline) probe(ctx context.Context, sha string, transport http.RoundTripper) (string, error) {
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
	if p.HealthURL != "" {
		return sha, nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	var probe struct {
		SHA     string
		Healthy bool
	}
	if err != nil || len(data) > 4096 || strict.Decode(data, &probe) != nil || !probe.Healthy || probe.SHA != sha {
		return "", book.ErrDenied
	}
	return sha, nil
}
