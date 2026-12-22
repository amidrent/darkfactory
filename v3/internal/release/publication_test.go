package release

import (
	"context"
	"df3/internal/book"
	"df3/internal/runtime"
	"gopkg.in/yaml.v3"
	"slices"
	"strings"
	"testing"
)

type publicationSpy struct {
	observed        RemoteBinding
	err             error
	lookups, stages []string
	commands        [][]string
}

func (s *publicationSpy) observe(_ context.Context, remote string) (RemoteBinding, error) {
	s.lookups = append(s.lookups, remote)
	return s.observed, s.err
}

func (s *publicationSpy) Step(_ context.Context, stage, sha string) (string, error) {
	s.stages = append(s.stages, stage)
	return sha, nil
}

func (s *publicationSpy) git(args ...string) ([]byte, error) {
	s.commands = append(s.commands, args)
	if args[0] == "ls-remote" && len(s.commands) == 2 && len(s.commands[0]) == 5 {
		return []byte(strings.Replace(s.commands[0][4], ":", "\t", 1) + "\n"), nil
	}
	return nil, nil
}

func testPipeline(t *testing.T, project, branch, visibility string) (Pipeline, *publicationSpy) {
	t.Helper()
	pin := RemoteBinding{Remote: "https://github.com/example/" + project + ".git", Visibility: visibility}
	spy := &publicationSpy{observed: pin}
	return Pipeline{Project: project, Branch: branch, Repo: t.TempDir(), Native: Native{Remote: pin.Remote},
		Binding: pin, ObserveRemote: spy.observe, Fallback: spy}, spy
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
			got, err := p.push(t.Context(), sha, spy.git)
			ref := "refs/heads/" + tc.branch
			if err != nil || got != sha || !slices.Equal(spy.lookups, []string{remote}) || len(spy.commands) != 2 ||
				!slices.Equal(spy.commands[0], []string{"push", "--no-follow-tags", "--recurse-submodules=no", remote, sha + ":" + ref}) ||
				!slices.Equal(spy.commands[1], []string{"ls-remote", "--exit-code", remote, ref}) {
				t.Fatalf("wrong publication: %v %v %v", spy.lookups, spy.commands, err)
			}
			if got, err := p.Step(t.Context(), "rollback", sha); err != nil || got != sha || len(spy.lookups) != 2 || !slices.Equal(spy.stages, []string{"rollback"}) {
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
		if _, err := bad.push(t.Context(), sha, spy.git); err == nil {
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
		if _, err := p.push(t.Context(), sha, spy.git); err != errReleaseTarget {
			t.Fatalf("push: %v", err)
		}
		for _, stage := range []string{"ci", "deploy", "smoke", "rollback"} {
			if _, err := p.Step(t.Context(), stage, sha); err != errReleaseTarget {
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

// Exercise the native binding with real local Git trees but no network-capable
// stage implementation, even if the preflight regresses.
type offlinePublisher struct{ Pipeline }

func (p offlinePublisher) Step(ctx context.Context, stage, sha string) (string, error) {
	return p.Fallback.Step(ctx, stage, sha)
}

func TestExecuteRemoteDriftPrecedesFastForward(t *testing.T) {
	p, spy := testPipeline(t, publishingProject, "main", "public")
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := runtime.Git(dir, args...)
		if err != nil {
			t.Fatal(args, err)
		}
		return out
	}
	git(p.Repo, "init", "-b", "main")
	git(p.Repo, "commit", "--allow-empty", "-m", "base")
	base := git(p.Repo, "rev-parse", "HEAD")
	tree := t.TempDir()
	git(p.Repo, "worktree", "add", "--detach", tree, base)
	git(tree, "commit", "--allow-empty", "-m", "candidate")
	sha := git(tree, "rev-parse", "HEAD")
	s, proof := seedDualState(t)
	s.Requests = map[string]book.Request{"R1": {ID: "R1", Project: publishingProject}}
	proof.Main, proof.Base, proof.SHA, proof.Hygiene = base, base, sha, sha
	task := s.Tasks[proof.Task]
	task.SHA, task.Worktree = sha, tree
	s.Tasks[proof.Task] = task
	for id, run := range s.Runs {
		run.SHA = sha
		s.Runs[id] = run
	}
	check := s.Checks[proof.L1]
	check.SHA = sha
	s.Checks[proof.L1] = check
	spy.observed.Remote = "https://github.com/other/agent-catalog.git"
	got, err := Execute(t.Context(), s, p.Repo, proof, offlinePublisher{p}, func() error { return nil })
	if err != errReleaseTarget || got != proof || !runtime.Clean(p.Repo, base) || len(spy.lookups) != 1 || len(spy.stages) != 0 {
		t.Fatalf("unexpected preflight: %v, proof=%+v, spy=%+v", err, got, spy)
	}
}
