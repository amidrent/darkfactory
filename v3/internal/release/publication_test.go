package release

import (
	"context"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/runtime"
	"encoding/json"
	"errors"
	"gopkg.in/yaml.v3"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type publicationSpy struct {
	observed          RemoteBinding
	err               error
	lookups, stages   []string
	commands          [][]string
	plan              Target
	remote, installed string
	hygiene           error
	checks            [][]string
	actions           []Action
	run               func(context.Context, Action) ([]byte, error)
	observeHook       func()
	activation        []byte
}

func (s *publicationSpy) Plan(sha string) (Target, error) {
	t := s.plan
	t.SHA = sha
	return t, nil
}

func (s *publicationSpy) Hygiene(_ context.Context, repo, base, sha string) error {
	s.checks = append(s.checks, []string{repo, base, sha})
	return s.hygiene
}

func (s *publicationSpy) Installed(_ context.Context, stage string, target Target) (string, error) {
	if target.SHA == target.Base && stage != "health" {
		s.stages = append(s.stages, stage)
	}
	return s.installed, nil
}

func (s *publicationSpy) Activation(context.Context) ([]byte, error) {
	if s.activation != nil {
		return s.activation, nil
	}
	for _, a := range s.actions {
		if a.Stage == book.ReleaseDeploy {
			return json.Marshal(map[string]string{"active_sha": s.installed, "deployment_key": a.Key, "manifest_sha256": a.ManifestSHA256})
		}
	}
	return nil, book.ErrDenied
}

func (s *publicationSpy) Run(ctx context.Context, inv Invocation) ([]byte, error) {
	plan, _ := s.Plan(inv.SHA)
	if !inv.claim(ctx, plan) {
		return nil, book.ErrDenied
	}
	a := inv.Action
	s.actions = append(s.actions, a)
	if s.run != nil {
		return s.run(ctx, a)
	}
	if a.Stage == book.ReleaseDeploy {
		s.installed = a.SHA
	}
	return receipt(a, true), nil
}

func receipt(a Action, ok bool) []byte {
	r := actionReceipt{Action: a}
	switch a.Stage {
	case book.ReleaseCI:
		r.L1, r.RemoteChecks = &ok, &ok
	case book.ReleaseDeploy:
		r.Activated = &ok
	case book.ReleaseSmoke:
		r.Healthy = &ok
	}
	if !ok {
		r.LogSHA256 = digest([]byte("private log"))
	}
	b, _ := json.Marshal(r)
	return b
}

func (s *publicationSpy) observe(_ context.Context, remote string) (RemoteBinding, error) {
	s.lookups = append(s.lookups, remote)
	if s.observeHook != nil {
		s.observeHook()
	}
	return s.observed, s.err
}

func (s *publicationSpy) Step(_ context.Context, stage, sha string) (string, error) {
	panic("generic transport fallback invoked")
}

func (s *publicationSpy) git(args ...string) ([]byte, error) {
	s.commands = append(s.commands, args)
	switch args[0] {
	case "ls-remote":
		return []byte(s.remote + "\t" + args[3] + "\n"), nil
	case "push":
		s.remote, _, _ = strings.Cut(args[4], ":")
		return nil, nil
	}
	return nil, book.ErrDenied
}

func testPipeline(t *testing.T, project, branch, visibility string) (Pipeline, *publicationSpy) {
	t.Helper()
	pin := RemoteBinding{Remote: "https://github.com/example/" + project + ".git", Visibility: visibility}
	repo, base := t.TempDir(), strings.Repeat("b", 40)
	ask := filepath.Join(t.TempDir(), "askpass")
	spy := &publicationSpy{observed: pin, remote: base, installed: base, plan: Target{Project: project, Remote: pin.Remote, AskPass: ask,
		Repo: repo, Branch: branch, Base: base, ManifestSHA256: targetDigest, SmokeAction: smokeAction(project), SmokeTimeout: time.Minute}}
	return Pipeline{Project: project, Branch: branch, Repo: repo, Native: Native{Remote: pin.Remote, AskPass: ask},
		Binding: pin, ObserveRemote: spy.observe, Runner: spy}, spy
}

func pushOperation(spy *publicationSpy, sha string) *operation {
	plan, _ := spy.Plan(sha)
	binding := book.ReleaseBinding{Project: plan.Project, SHA: sha, TargetManifestSHA256: plan.ManifestSHA256}
	prior := book.ReleaseStep{ReleaseBinding: binding, Stage: book.ReleaseMerge, ReleaseEvidence: book.ReleaseEvidence{
		Outcome: book.ReleaseOK, Observed: book.ReleaseHeads{Local: sha, Remote: plan.Base, Deployed: plan.Base}}}
	return &operation{intent: prior.Intent(book.ReleasePush, 1), target: plan, git: spy.git, guard: func(ctx context.Context, local string) bool {
		return ctx.Err() == nil && local == sha
	}}
}

func TestPublicationBindings(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct{ project, branch, visibility string }{
		{"darkfactory", "main", "public"}, {"agent-catalog", "main", "public"},
		{"bsu-cabinet-skill", "main", "public"}, {"lh-interview-coach", "main", "public"},
		{"hilbert-agent", "main", "public"}, {"autoresearcher", "main", "public"},
		{"music-restoration", "master", "public"}, {"armwrestling-world-model", "main", "private"},
	} {
		t.Run(tc.project, func(t *testing.T) {
			p, spy := testPipeline(t, tc.project, tc.branch, tc.visibility)
			if !p.Valid() {
				t.Fatal("canonical binding rejected")
			}
			remote := p.Remote
			p.Remote = strings.TrimSuffix(remote, ".git")
			p.effect = pushOperation(spy, sha)
			got, err := p.Step(t.Context(), "push", sha)
			ref := "refs/heads/" + tc.branch
			read := []string{"ls-remote", "--exit-code", remote, ref}
			if err != nil || got != sha || !slices.Equal(spy.lookups, []string{remote, remote}) || len(spy.commands) != 3 ||
				!slices.Equal(spy.commands[0], read) || !slices.Equal(spy.commands[2], read) ||
				!slices.Equal(spy.commands[1], []string{"push", "--no-follow-tags", "--recurse-submodules=no", remote, sha + ":" + ref}) {
				t.Fatalf("wrong publication: %v %v %v", spy.lookups, spy.commands, err)
			}
			if _, err := p.Step(t.Context(), "push", sha); err == nil || len(spy.commands) != 3 {
				t.Fatal("reused a consumed send capability")
			}
			p.effect = nil
			if got, err := p.Step(t.Context(), "rollback", spy.plan.Base); err != nil || got != spy.plan.Base || len(spy.lookups) != 3 || !slices.Equal(spy.stages, []string{"rollback"}) {
				t.Fatal("rollback did not recheck the destination")
			}
			wrong := p
			wrong.Branch = map[string]string{"main": "master", "master": "main"}[tc.branch]
			if wrong.Valid() {
				t.Fatal("wrong enrolled branch accepted")
			}
			p.Binding.Visibility = map[string]string{"public": "private", "private": "public"}[tc.visibility]
			if p.Valid() {
				t.Fatal("wrong visibility accepted")
			}
		})
	}
}

func TestPublicationUsesOnlyEnrolledRemote(t *testing.T) {
	p, spy := testPipeline(t, publishingProject, "main", "public")
	git := func(args ...string) string {
		t.Helper()
		v, err := runtime.Git(p.Repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	git("init", "-b", "main")
	git("commit", "--allow-empty", "-m", "sample")
	sha := git("rev-parse", "HEAD")
	git("config", "url.https://alternate.invalid/.insteadOf", "https://github.com/")
	git("config", "url.https://alternate.invalid/.pushInsteadOf", "https://github.com/")
	git("config", "remote.origin.url", "https://alternate.invalid/example")
	git("config", "http.followRedirects", "true")
	publish, err := p.publication(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// All checks are local. --get-url resolves Git's rewrite rules without
	// contacting the remote or initiating publication.
	b, err := publish("ls-remote", "--get-url", p.Remote)
	if err != nil || strings.TrimSpace(string(b)) != p.Remote {
		t.Fatal("local URL rewrite")
	}
	if _, err = publish("config", "--get", "remote.origin.url"); err == nil {
		t.Fatal("inherited origin")
	}
	if _, err = publish("cat-file", "-e", sha+"^{commit}"); err != nil {
		t.Fatal("missing source object", err)
	}
	if b, err := publish("config", "--get", "http.followRedirects"); err != nil || strings.TrimSpace(string(b)) != "false" {
		t.Fatal("redirects not disabled")
	}
	if _, err := publish("config", "--get-regexp", `^url\.`); err == nil || len(spy.lookups) != 0 {
		t.Fatal("inherited URL rewrite or nonlocal lookup")
	}
}

func TestNativeYAMLCannotGrantPublication(t *testing.T) {
	p, spy := testPipeline(t, publishingProject, "main", "public")
	for _, extra := range []string{"binding: {}", "visibility: public", "observe_remote: true"} {
		d := yaml.NewDecoder(strings.NewReader("remote: " + p.Remote + "\n" + extra))
		d.KnownFields(true)
		if err := d.Decode(new(Native)); err == nil {
			t.Fatalf("accepted self-asserted native field %q", extra)
		}
	}
	bare := Pipeline{Project: p.Project, Branch: p.Branch, Repo: p.Repo, Native: p.Native, Fallback: spy}
	if bare.Valid() || bare.BindPublication(p.Project, p.Repo, p.Branch) != nil {
		t.Fatal("configuration without independent enrollment granted publication")
	}
}

func TestPublicationDeniesBeforeIO(t *testing.T) {
	p, spy := testPipeline(t, publishingProject, "main", "public")
	sha := strings.Repeat("a", 40)
	deny := func(bad Pipeline, want error) {
		t.Helper()
		if bad.Valid() {
			t.Fatalf("accepted project=%q branch=%q remote=%q pin=%+v", bad.Project, bad.Branch, bad.Remote, bad.Binding)
		}
		for _, stage := range []string{"push", "ci", "deploy", "smoke", "rollback"} {
			if got, err := bad.Step(t.Context(), stage, sha); err != want || got != "" {
				t.Fatalf("%s: got %q, %v; want %v", stage, got, err, want)
			}
		}
		bad.effect = pushOperation(spy, sha)
		if _, err := bad.Step(t.Context(), book.ReleasePush, sha); err == nil {
			t.Fatal("denied target reached push")
		}
	}
	for _, id := range []string{"", "demo", "lab", "index", "personal-intel", "optimization", "moml-course", "unlisted", "Agent-Catalog", "agent-catalog.git"} {
		bad := p
		bad.Project = id
		bad.Remote = "https://github.com/example/" + id + ".git"
		bad.Binding.Remote = bad.Remote
		deny(bad, errPrivateRelease)
	}
	for _, remote := range []string{
		"", "origin", "ssh://github.com/example/agent-catalog.git", "https://github.com/other/agent-catalog.git",
		"HTTPS://github.com/example/agent-catalog.git", "https://@github.com/example/agent-catalog.git",
		"https://gitlab.com/example/agent-catalog.git", "https://github.com.invalid/example/agent-catalog.git",
		"https://github.com:443/example/agent-catalog.git", "https://github.com/Example/agent-catalog.git",
		"https://github.com/example/Agent-Catalog.git", "https://github.com/example/agent%2Dcatalog.git",
		"https://github.com/example/../example/agent-catalog.git", "https://github.com/example/agent-catalog.GIT",
		"https://github.com/example/darkfactory.git", "https://github.com/example/personal-intel.git",
		"https://github.com/example/optimization.git", "https://github.com/example/moml-course.git",
		"https://github.com/example/MOML-course.git", "https://github.com/example/a/b.git",
		" https://github.com/example/agent-catalog.git", p.Remote + "\n", p.Remote + ".git", p.Remote + "/",
		p.Remote + "?", p.Remote + "#", p.Remote + "?branch=main", p.Remote + "#refs/tags/v1", p.Remote + " --force",
	} {
		bad := p
		bad.Remote = remote
		deny(bad, errReleaseTarget)
	}
	for _, branch := range []string{"", "master", "Main", "refs/heads/main", "refs/tags/v1", "--tags", "--force", "+main", "main:other"} {
		bad := p
		bad.Branch = branch
		deny(bad, errReleaseTarget)
	}
	for _, change := range []func(*Pipeline){
		func(p *Pipeline) { p.Binding = RemoteBinding{} },
		func(p *Pipeline) { p.Binding.Visibility = "" },
		func(p *Pipeline) { p.Binding.Visibility = "private" },
		func(p *Pipeline) { p.ObserveRemote = nil },
		func(p *Pipeline) {
			p.Remote = "https://github.com/example/optimization.git"
			p.Binding.Remote = p.Remote
		},
		func(p *Pipeline) {
			p.Remote = "https://github.com/example/agent-catalog.git.git"
			p.Binding.Remote = p.Remote
		},
		func(p *Pipeline) { p.Remote = "https://github.com/../agent-catalog.git"; p.Binding.Remote = p.Remote },
	} {
		bad := p
		change(&bad)
		deny(bad, errReleaseTarget)
	}
	for _, target := range []string{"tag", "force", "push --force", "--force-with-lease", "--tags", "--mirror", "refs/tags/v1", "+" + sha, sha + ":refs/tags/v1", ":refs/heads/main"} {
		if _, err := p.Step(t.Context(), target, sha); err != errReleaseTarget {
			t.Fatalf("unsafe stage %q: %v", target, err)
		}
		if _, err := p.Step(t.Context(), "push", target); err != errReleaseTarget {
			t.Fatalf("unsafe refspec %q: %v", target, err)
		}
	}
	if len(spy.stages)+len(spy.lookups)+len(spy.commands) != 0 {
		t.Fatalf("denial invoked transport: %+v", spy)
	}
}

func TestPublicationChecksActualDestinationAndVisibility(t *testing.T) {
	sha := strings.Repeat("c", 40)
	for _, change := range []func(*publicationSpy){
		func(s *publicationSpy) { s.observed.Visibility = "public" },
		func(s *publicationSpy) { s.observed.Remote = "https://github.com/other/armwrestling-world-model.git" },
		func(s *publicationSpy) { s.err = book.ErrDenied },
	} {
		p, spy := testPipeline(t, "armwrestling-world-model", "main", "private")
		change(spy)
		p.effect = pushOperation(spy, sha)
		if _, err := p.Step(t.Context(), book.ReleasePush, sha); !errors.Is(err, ErrUncertain) {
			t.Fatalf("push: %v", err)
		}
		p.effect = nil
		for _, stage := range []string{"ci", "deploy", "smoke", "rollback"} {
			if _, err := p.Step(t.Context(), stage, spy.plan.Base); err != errReleaseTarget {
				t.Fatalf("%s: %v", stage, err)
			}
		}
		if len(spy.lookups) != 5 || len(spy.commands)+len(spy.stages) != 0 {
			t.Fatalf("invoked transport on drift: %+v", spy)
		}
	}
}

func TestCloudIdentifiersAreNotPublicationAuthority(t *testing.T) {
	p, _ := testPipeline(t, publishingProject, "main", "public")
	p.CloudProject, p.Trigger = "build-project-42", "01job-123"
	if !p.Valid() || Allowed(p.CloudProject) || Allowed(p.Trigger) {
		t.Fatal("cloud and publication namespaces conflated")
	}
	for _, bad := range []string{"", "--force", "a/b", "not an id", "id\n", "id.git"} {
		q := p
		q.Trigger = bad
		if q.Valid() {
			t.Fatalf("invalid trigger %q", bad)
		}
		q = p
		q.CloudProject = bad
		if q.Valid() {
			t.Fatalf("invalid cloud project %q", bad)
		}
	}
}

func TestExecuteRejectsCoercedTargetsBeforeCheckout(t *testing.T) {
	s, proof := seedDualState(t)
	s.Requests = map[string]book.Request{"R1": {ID: "R1", Project: publishingProject}}
	p, spy := testPipeline(t, publishingProject, "main", "public")
	if !authorized(s, s.Tasks[proof.Task], proof.Branch) || !Green(s, proof) || p.BindPublication(p.Project, p.Repo, proof.Branch) == nil {
		t.Fatal("invalid positive control")
	}
	fence := func() error { t.Fatal("unexpected fence call"); return nil }
	deny := func(candidate book.Proof, tr Transport, want error) {
		t.Helper()
		got, err := Execute(t.Context(), s, p.Repo, candidate, tr, fence)
		if err != want || got != candidate {
			t.Fatalf("expected target rejection before checkout: %v, proof=%+v", err, got)
		}
	}
	deny(proof, spy, errReleaseTarget) // a hook without a publication binding
	deny(proof, (*Pipeline)(nil), errReleaseTarget)
	for _, branch := range []string{"", "master", "refs/tags/v1", "--force", "+main"} {
		bad := proof
		bad.Branch = branch
		deny(bad, p, errReleaseTarget)
	}
	for _, ref := range []string{"refs/tags/v1", "+" + proof.SHA, proof.SHA + ":refs/heads/main", "--force"} {
		bad := proof
		bad.SHA = ref
		deny(bad, p, errReleaseTarget)
	}
	s.Requests["R1"] = book.Request{ID: "R1", Project: "personal-intel"}
	deny(proof, p, errReleaseTarget)
	s.Requests["R1"] = book.Request{ID: "R1", Project: publishingProject}
	review := s.SpecReviews["SR1"]
	review.Project = "optimization"
	s.SpecReviews["SR1"] = review
	deny(proof, p, errReleaseTarget)
	review.Project = publishingProject
	s.SpecReviews["SR1"] = review
	other := p
	other.Project = "darkfactory"
	other.Remote = "https://github.com/example/darkfactory.git"
	other.Binding.Remote = other.Remote
	if !other.Valid() {
		t.Fatal("expected a valid, but different enrollment")
	}
	deny(proof, other, errReleaseTarget)
	deny(proof, &other, errReleaseTarget)
	other = p
	other.Repo = t.TempDir()
	deny(proof, other, errReleaseTarget)
	other = p
	other.Remote = "https://github.com/other/agent-catalog.git"
	deny(proof, other, errReleaseTarget)
	for _, id := range []string{"demo", "lab", "index", "personal-intel", "optimization", "moml-course", "unlisted"} {
		task := s.Tasks[proof.Task]
		task.Project = id
		s.Tasks[proof.Task] = task
		s.Projects[id] = book.Project{ID: id, Push: true}
		deny(proof, spy, errPrivateRelease)
	}
	if len(spy.stages)+len(spy.lookups) != 0 {
		t.Fatal("denial invoked transport")
	}
}

type publicationFixture struct {
	Pipeline
	spy   *publicationSpy
	s     book.State
	proof book.Proof
	path  string
}

func localGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	out, err := runtime.Git(repo, args...)
	if err != nil {
		t.Fatal(args, err)
	}
	return out
}

func (f publicationFixture) view(t *testing.T) book.State {
	t.Helper()
	s, err := f.Journal.View(0)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newPublication(t *testing.T) publicationFixture {
	t.Helper()
	p, spy := testPipeline(t, publishingProject, "main", "public")
	localGit(t, p.Repo, "init", "-b", p.Branch)
	localGit(t, p.Repo, "commit", "--allow-empty", "-m", "base")
	base := localGit(t, p.Repo, "rev-parse", "HEAD")
	tree := t.TempDir()
	localGit(t, p.Repo, "worktree", "add", "-b", "candidate", tree, base)
	if err := os.WriteFile(filepath.Join(tree, "feature"), []byte("accepted\n"), 0600); err != nil {
		t.Fatal(err)
	}
	localGit(t, tree, "add", "feature")
	localGit(t, tree, "commit", "-m", "candidate")
	sha := localGit(t, tree, "rev-parse", "HEAD")
	spy.plan.Base, spy.installed, spy.remote = base, base, base
	s, proof := seedDualState(t)
	proof.ID, proof.At = "", 0
	proof.Main, proof.Base, proof.SHA, proof.Hygiene = base, base, sha, sha
	task := s.Tasks[proof.Task]
	task.SHA, task.Worktree, task.Branch, task.PinnedMain = sha, tree, "candidate", base
	task.AllowedPaths = []string{"feature"}
	task.Stage3Required, task.SpecReviewID = false, ""
	path := filepath.Join(t.TempDir(), "private", "book.db")
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	p.Journal = b
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		x.Put(s.Projects[p.Project])
		x.Put(book.Request{ID: task.Request, Project: task.Project})
		x.Put(task)
		x.Put(book.Lease{ID: task.ID, Branch: task.Branch, Project: p.Project, Token: rand.Text(), Until: x.At + time.Hour.Milliseconds()})
		for _, r := range s.Runs {
			r.SHA = sha
			x.Put(r)
		}
		check := s.Checks[proof.L1]
		check.SHA = sha
		x.Put(check)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f := publicationFixture{Pipeline: p, spy: spy, proof: proof, path: path}
	f.s = f.view(t)
	return f
}

func allow() error { return nil }

func TestExecuteRequiresJournalAndTrustedHygiene(t *testing.T) {
	f := newPublication(t)
	f.spy.hygiene = book.ErrDenied
	f.spy.err = book.ErrDenied // no external ref reads even on a gate regression
	for _, bad := range []func(*Pipeline){
		func(p *Pipeline) { p.Journal = nil },
		func(p *Pipeline) { p.Runner = nil },
		func(p *Pipeline) { p.Fallback = f.spy },
		func(p *Pipeline) { p.AskPass = filepath.Join(f.Repo, "askpass") },
	} {
		p := f.Pipeline
		bad(&p)
		if _, err := Execute(t.Context(), f.s, f.Repo, f.proof, p, allow); err == nil || len(f.spy.checks) != 0 {
			t.Fatal("unbound transport reached the gate")
		}
	}
	got, err := Execute(t.Context(), f.s, f.Repo, f.proof, &f.Pipeline, allow)
	if err == nil || got != f.proof || len(f.spy.checks) != 1 || len(f.spy.lookups) != 0 || len(f.view(t).ReleaseSteps) != 0 || !runtime.Clean(f.Repo, f.proof.Base) {
		t.Fatal("hygiene failure reached publication", err)
	}
}

func TestExecuteRemoteDriftPrecedesFastForward(t *testing.T) {
	f := newPublication(t)
	f.spy.observed.Remote = "https://github.com/other/agent-catalog.git"
	got, err := f.execute(t.Context(), f.s, f.proof, allow, f.spy.git)
	if err != errReleaseTarget || got != f.proof || !runtime.Clean(f.Repo, f.proof.Base) || len(f.spy.lookups) != 1 || len(f.spy.commands) != 0 || len(f.view(t).ReleaseSteps) != 0 {
		t.Fatalf("unexpected preflight: %v, proof=%+v", err, got)
	}
}

func TestPublicationDurableNativeSequence(t *testing.T) {
	f := newPublication(t)
	remote := t.TempDir()
	localGit(t, remote, "init", "--bare", "-b", f.Branch)
	// Only this test adapter substitutes a local file destination. The
	// actual arguments emitted by Step must still be the canonical HTTPS ones.
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(t.Context(), "/usr/bin/git", args...)
		cmd.Dir, cmd.Env = f.Repo, []string{"PATH=/usr/bin:/bin", "GIT_ALLOW_PROTOCOL=file", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		return cmd.Output()
	}
	ref := "refs/heads/" + f.Branch
	if _, err := git("push", remote, f.proof.Base+":"+ref); err != nil {
		t.Fatal(err)
	}
	var trace []string
	assertIntent := func(stage string) book.ReleaseStep {
		t.Helper()
		s := f.view(t)
		last := s.LastReleaseStep(f.Project)
		if last.Outcome != book.ReleaseIntent || last.Stage != stage || len(s.Proofs) != 0 || last.SHA != f.proof.SHA || last.TargetManifestSHA256 != targetDigest {
			t.Fatalf("missing durable %s intent: %s", stage, last.StateName())
		}
		trace = append(trace, stage)
		return last
	}
	transport := func(args ...string) ([]byte, error) {
		switch args[0] {
		case "push":
			v := assertIntent(book.ReleasePush)
			if !slices.Equal(args, []string{"push", "--no-follow-tags", "--recurse-submodules=no", f.Remote, v.SHA + ":" + ref}) || !runtime.Clean(f.Repo, v.SHA) {
				t.Fatal("unexpected push target or checkout", args)
			}
			args[3] = remote
		case "ls-remote":
			if !slices.Equal(args, []string{"ls-remote", "--exit-code", f.Remote, ref}) {
				t.Fatal("wrong observation", args)
			}
			args[2] = remote
		default:
			t.Fatal("unexpected transport", args)
		}
		return git(args...)
	}
	f.spy.run = func(ctx context.Context, a Action) ([]byte, error) {
		v := assertIntent(a.Stage)
		deadline, bounded := ctx.Deadline()
		if a.Key != v.ID || a.SHA != v.SHA || a.ManifestSHA256 != targetDigest || !bounded || time.Until(deadline) > f.spy.plan.SmokeTimeout || ctx.Err() != nil {
			t.Fatal("unbound action", a)
		}
		if a.Stage == book.ReleaseDeploy {
			f.spy.installed = a.SHA
		}
		return receipt(a, true), nil
	}
	got, err := f.execute(t.Context(), f.s, f.proof, allow, transport)
	if err != nil || !slices.Equal(trace, []string{"push", "ci", "deploy", "smoke"}) || !runtime.Clean(f.Repo, f.proof.SHA) || localGit(t, remote, "rev-parse", ref) != f.proof.SHA {
		t.Fatalf("sequence: %v, trace=%v, last=%+v", err, trace, f.view(t).LastReleaseStep(f.Project))
	}
	if len(f.spy.checks) != 1 || !slices.Equal(f.spy.checks[0], []string{f.Repo, f.proof.Base, f.proof.SHA}) {
		t.Fatal("wrong trusted hygiene range")
	}
	s := f.view(t)
	last := s.LastReleaseStep(f.Project)
	if len(s.ReleaseSteps) != 11 || last.StateName() != "verified" || len(s.Proofs) != 0 || Verified(s, got) {
		t.Fatal("journal and final proof were conflated")
	}
	for _, stage := range []string{"merge", "push", "ci", "deploy", "smoke"} {
		intent, result := s.ReleaseSteps[last.StageKey(stage)], s.ReleaseSteps[last.ResultKey(stage)]
		if intent.Outcome != book.ReleaseIntent || result.Outcome != book.ReleaseOK || result.At <= intent.At || !validDigest(result.EvidenceSHA256) {
			t.Fatal("missing stage evidence", stage)
		}
	}
	if err := f.Journal.Change(0, "release", func(x *book.Tx) error { return Record(x, got) }); err != nil {
		t.Fatal(err)
	}
	f.Journal.Close()
	verified, err := book.Verify(f.path)
	if err != nil || !Verified(verified.State, verified.State.Proofs["P1"]) {
		t.Fatal("not verified after full replay", err)
	}
	delete(verified.State.ReleaseSteps, last.ResultKey(book.ReleaseCI))
	if Verified(verified.State, verified.State.Proofs["P1"]) {
		t.Fatal("final SHA strings replaced missing CI evidence")
	}
}

func TestPublicationPreflightDeniesBeforeEffects(t *testing.T) {
	f := newPublication(t)
	base := f.proof.Base
	deny := func(t *testing.T, s book.State, p book.Proof, fence func() error) {
		t.Helper()
		if got, err := f.execute(t.Context(), s, p, fence, f.spy.git); err == nil || got != p {
			t.Fatal("preflight unexpectedly passed", err)
		}
		if localGit(t, f.Repo, "rev-parse", "HEAD") != base || len(f.view(t).ReleaseSteps)+len(f.spy.actions) != 0 {
			t.Fatal("denial moved a ref or consumed a slot")
		}
		for _, args := range f.spy.commands {
			if args[0] != "ls-remote" {
				t.Fatal("preflight sent an effect", args)
			}
		}
	}
	for name, mutate := range map[string]func(*book.Proof){
		"base":                func(p *book.Proof) { p.Base = strings.Repeat("a", 40) },
		"other branch":        func(p *book.Proof) { p.Branch = "master" },
		"no hygiene":          func(p *book.Proof) { p.Hygiene = "" },
		"skip reviews":        func(p *book.Proof) { p.L2Skipped = true },
		"different attempt":   func(p *book.Proof) { p.AttemptID = "other" },
		"different spec":      func(p *book.Proof) { p.ManifestSHA256 = targetDigest },
		"missing spec critic": func(p *book.Proof) { p.L2Spec = "" },
		"prior effect":        func(p *book.Proof) { p.Push = p.SHA },
	} {
		t.Run(name, func(t *testing.T) {
			p := f.proof
			mutate(&p)
			deny(t, f.s, p, allow)
		})
	}
	t.Run("lost fence", func(t *testing.T) { deny(t, f.s, f.proof, func() error { return book.ErrDenied }) })
	t.Run("wrong lease", func(t *testing.T) {
		s := f.view(t)
		delete(s.Leases, f.proof.Task)
		deny(t, s, f.proof, allow)
	})
	t.Run("hygiene finding", func(t *testing.T) {
		f.spy.hygiene = book.ErrDenied
		defer func() { f.spy.hygiene = nil }()
		deny(t, f.s, f.proof, allow)
	})
	t.Run("wrong installed baseline", func(t *testing.T) {
		f.spy.installed = strings.Repeat("c", 40)
		defer func() { f.spy.installed = base }()
		deny(t, f.s, f.proof, allow)
	})
	t.Run("remote mismatch", func(t *testing.T) {
		f.spy.remote = f.proof.SHA
		defer func() { f.spy.remote = base }()
		deny(t, f.s, f.proof, allow)
	})
	t.Run("wrong checkout branch", func(t *testing.T) {
		localGit(t, f.Repo, "switch", "-c", "another")
		defer localGit(t, f.Repo, "switch", f.Branch)
		deny(t, f.s, f.proof, allow)
	})
	for _, ignored := range []bool{false, true} {
		name := "dirty"
		if ignored {
			name = "ignored collision"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(f.Repo, "feature")
			if ignored {
				if err := os.WriteFile(filepath.Join(f.Repo, ".git", "info", "exclude"), []byte("feature\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(path, []byte("local"), 0600); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(path)
			if runtime.Clean(f.Repo, base) != ignored {
				t.Fatal("invalid collision fixture")
			}
			deny(t, f.s, f.proof, allow)
			if b, err := os.ReadFile(path); err != nil || string(b) != "local" {
				t.Fatal("overwrote a local file")
			}
		})
	}
}

func TestPublicationPushFenceAndExactRemoteReads(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, tc := range []string{"unrelated before", "absent", "multi-ref", "wrong ref", "expired fence", "changed after", "uncertain send", "lost acknowledgement"} {
		t.Run(tc, func(t *testing.T) {
			p, spy := testPipeline(t, publishingProject, "main", "public")
			p.effect = pushOperation(spy, sha)
			var sends int
			fenced := true
			p.effect.guard = func(context.Context, string) bool { return fenced }
			p.effect.git = func(args ...string) ([]byte, error) {
				if args[0] == "push" {
					sends++
					if tc == "uncertain send" {
						return nil, context.DeadlineExceeded
					}
					_, err := spy.git(args...)
					if tc == "lost acknowledgement" {
						return nil, context.DeadlineExceeded
					}
					return nil, err
				}
				b, err := spy.git(args...)
				switch tc {
				case "unrelated before":
					return []byte(strings.Repeat("c", 40) + "\trefs/heads/main\n"), nil
				case "absent":
					return nil, nil
				case "multi-ref":
					return append(b, b...), nil
				case "wrong ref":
					return []byte(spy.remote + "\trefs/heads/master\n"), nil
				case "expired fence":
					fenced = false
				case "changed after":
					if sends == 1 {
						return []byte(spy.plan.Base + "\trefs/heads/main\n"), nil
					}
				}
				return b, err
			}
			got, err := p.Step(t.Context(), book.ReleasePush, sha)
			if tc == "lost acknowledgement" {
				if got != sha || err != nil || sends != 1 || p.effect.result.Observed.Remote != sha {
					t.Fatal("positive independent observation was lost")
				}
				return
			}
			want := 0
			if tc == "uncertain send" || tc == "changed after" {
				want = 1
			}
			if !errors.Is(err, ErrUncertain) || got != "" || sends != want || p.effect.result.Outcome != book.ReleaseUncertain {
				t.Fatalf("ambiguous push: sends=%d, got=%q err=%v", sends, got, err)
			}
		})
	}
}

func TestPublicationFailureIsBoundToTheFailingStage(t *testing.T) {
	for _, tc := range []struct {
		stage, outcome string
		calls          int
	}{
		{book.ReleaseCI, book.ReleaseFailed, 1},
		{book.ReleaseDeploy, book.ReleaseFailed, 2},
		{book.ReleaseDeploy, book.ReleaseUncertain, 2},
		{book.ReleaseSmoke, book.ReleaseFailed, 3},
	} {
		t.Run(tc.stage+"/"+tc.outcome, func(t *testing.T) {
			t.Parallel()
			f := newPublication(t)
			f.spy.run = func(ctx context.Context, a Action) ([]byte, error) {
				if a.Stage == tc.stage {
					// An activation claim with B still on disk is not a
					// successful deployment or a proven failed no-op.
					return receipt(a, tc.outcome == book.ReleaseUncertain), nil
				}
				if a.Stage == book.ReleaseDeploy {
					f.spy.installed = a.SHA
				}
				return receipt(a, true), nil
			}
			got, err := f.execute(t.Context(), f.s, f.proof, allow, f.spy.git)
			s := f.view(t)
			last := s.LastReleaseStep(f.Project)
			if last.Stage != tc.stage || last.Outcome != tc.outcome || len(f.spy.actions) != tc.calls ||
				!validDigest(last.EvidenceSHA256) || len(s.Proofs) != 0 || got.Rollback != "" || Verified(s, got) {
				t.Fatalf("improper settlement: %s/%s, actions=%d, err=%v", last.Stage, last.Outcome, len(f.spy.actions), err)
			}
			if tc.outcome == book.ReleaseUncertain {
				if !errors.Is(err, ErrUncertain) || last.FailureDigest != "" {
					t.Fatal("uncertain activation authorized compensation", err)
				}
				return
			}
			if !validDigest(last.LogSHA256) || !validDigest(last.FailureDigest) || last.FailureCode != "RELEASE_"+strings.ToUpper(tc.stage) {
				t.Fatal("failure evidence missing")
			}
			if tc.stage != book.ReleaseCI {
				if err == nil || got != f.proof {
					t.Fatal("uncompensated deployment became a final proof")
				}
				return
			}
			if err != nil || got.Failed != book.ReleaseCI || got.CI != "" || got.Push != got.SHA || got.FailureDigest != last.FailureDigest {
				t.Fatal("CI result not reconstructed", err)
			}
			if err := f.Journal.Change(0, "release", func(x *book.Tx) error { return Record(x, got) }); err != nil {
				t.Fatal(err)
			}
			s = f.view(t)
			if len(s.Questions) != 1 || s.Questions["Q1"].Kind != "red_stop" || len(s.Tasks) != 1 {
				t.Fatal("CI failure did not stop the release")
			}
		})
	}
}

func TestPublicationLiveFencesFreezeWithoutResend(t *testing.T) {
	for _, tc := range []string{"new stop", "lease replaced", "manifest drift", "unknown push", "cancelled CI"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			f := newPublication(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sends := 0
			f.spy.observeHook = func() {
				v := f.view(t).LastReleaseStep(f.Project)
				if v.Stage != book.ReleasePush || v.Outcome != book.ReleaseIntent {
					return
				}
				f.spy.observeHook = nil
				switch tc {
				case "manifest drift":
					f.spy.plan.ManifestSHA256 = digest(nil)
				case "new stop", "lease replaced":
					if err := f.Journal.Change(0, "fence", func(x *book.Tx) error {
						if tc == "new stop" {
							x.Put(book.Question{ID: "Q1", Project: f.Project, Kind: "red_stop", Status: "open"})
						} else {
							l := x.Leases[v.Task]
							l.Token = rand.Text()
							x.Put(l)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.spy.run = func(_ context.Context, a Action) ([]byte, error) {
				cancel()
				return receipt(a, true), nil
			}
			git := func(args ...string) ([]byte, error) {
				if args[0] == "push" {
					sends++
					if tc == "unknown push" {
						return nil, context.DeadlineExceeded
					}
				}
				return f.spy.git(args...)
			}
			got, err := f.execute(ctx, f.s, f.proof, allow, git)
			last := f.view(t).LastReleaseStep(f.Project)
			stage, want := book.ReleasePush, 0
			if tc == "unknown push" || tc == "cancelled CI" {
				want = 1
			}
			if tc == "cancelled CI" {
				stage = book.ReleaseCI
			}
			if got != f.proof || !errors.Is(err, ErrUncertain) || sends != want || last.Outcome != book.ReleaseUncertain || last.Stage != stage || !validDigest(last.EvidenceSHA256) {
				t.Fatalf("sends=%d, err=%v, state=%s/%s", sends, err, last.Stage, last.Outcome)
			}
			f.Journal.Close()
			f.Journal, err = book.OpenExisting(f.path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Journal.Close()
			if _, err = f.execute(t.Context(), f.s, f.proof, allow, git); !errors.Is(err, ErrUncertain) || sends != want || f.view(t).LastReleaseStep(f.Project) != last {
				t.Fatal("repeated an unresolved effect on restart", err)
			}
		})
	}
}
