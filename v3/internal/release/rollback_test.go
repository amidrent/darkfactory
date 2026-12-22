package release

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/runtime"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestResetRequiresProofOfNoSend(t *testing.T) {
	for _, tc := range []string{"not sent", "timeout", "nonzero exit", "lost acknowledgement", "dirty", "hidden changes", "remote moved", "changed branch"} {
		t.Run(tc, func(t *testing.T) {
			f := newPublication(t)
			base, sha := f.proof.Base, f.proof.SHA
			path := filepath.Join(f.Repo, "feature")
			f.spy.observeHook = func() {
				v := f.view(t).LastReleaseStep(f.Project)
				if v.Stage != book.ReleaseReset || v.Outcome != book.ReleaseIntent {
					return
				}
				f.spy.observeHook = nil
				switch tc {
				case "dirty", "hidden changes":
					if tc == "hidden changes" {
						localGit(t, f.Repo, "update-index", "--assume-unchanged", "feature")
					}
					writeRollbackFile(t, path, "foreign", 0600)
				case "remote moved":
					f.spy.remote = strings.Repeat("a", 40)
				case "changed branch":
					localGit(t, f.Repo, "switch", "-c", "elsewhere")
				}
			}
			sends := 0
			transport := func(args ...string) ([]byte, error) {
				if args[0] != "push" {
					return f.spy.git(args...)
				}
				sends++
				switch tc {
				case "lost acknowledgement":
					f.spy.remote = sha
					return nil, context.DeadlineExceeded
				case "timeout":
					return nil, context.DeadlineExceeded
				case "nonzero exit":
					return nil, book.ErrDenied
				}
				return nil, errPushNotSent
			}
			got, err := f.execute(t.Context(), f.s, f.proof, allow, transport)
			s := f.view(t)
			last := s.LastReleaseStep(f.Project)
			push := s.ReleaseSteps[last.ResultKey(book.ReleasePush)]
			if sends != 1 || got.Rollback != "" || got.RollbackCommit != "" || s.ReleaseSteps[last.StageKey(book.ReleaseCompensate)].ID != "" {
				t.Fatal("unexpected compensation or send")
			}
			switch tc {
			case "not sent":
				if err != nil || got.Failed != book.ReleasePush || got.Merge != sha || got.Push != "" || !validDigest(got.FailureDigest) ||
					push.FailureCode != "RELEASE_NOT_PUSHED" || push.Observed != push.Expected || !cleanBranch(f.Repo, f.Branch, base) || f.spy.remote != base ||
					last.Stage != book.ReleaseReset || last.Outcome != book.ReleaseOK || last.Observed != (book.ReleaseHeads{Local: base, Remote: base, Deployed: base}) {
					t.Fatalf("failed to prove clean local repair: %v %s/%s", err, last.Stage, last.Outcome)
				}
				if err := f.Journal.Change(0, "release", func(x *book.Tx) error { return Record(x, got) }); err != nil {
					t.Fatal(err)
				}
				s = f.view(t)
				if len(s.Tasks) != 1 || s.Questions["Q1"].Kind != "red_stop" {
					t.Fatal("not-pushed release scheduled recovery")
				}
			case "lost acknowledgement":
				if err != nil || got.Push != sha || got.Smoke != sha || !cleanBranch(f.Repo, f.Branch, sha) || last.StateName() != "verified" {
					t.Fatal("ignored independent observation of S", err)
				}
			default:
				if !errors.Is(err, ErrUncertain) || got != f.proof || last.Outcome != book.ReleaseUncertain ||
					localGit(t, f.Repo, "rev-parse", "refs/heads/main") != sha || len(f.spy.actions) != 0 {
					t.Fatal("ambiguous push or changed checkout was reset", err)
				}
				if (tc == "timeout" || tc == "nonzero exit") != (last.Stage == book.ReleasePush) {
					t.Fatal("uncertain send permitted a reset intent")
				}
				if (tc == "dirty" || tc == "hidden changes") && readRollbackFile(t, path) != "foreign" {
					t.Fatal("overwrote foreign changes")
				}
			}
		})
	}
}

func writeRollbackFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func readRollbackFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRevertReplaysOnlyProvenFirstParentChain(t *testing.T) {
	p, spy := testPipeline(t, publishingProject, "main", "public")
	git := func(args ...string) string { return localGit(t, p.Repo, args...) }
	git("init", "-b", p.Branch)
	change := func(file, content string) string {
		writeRollbackFile(t, filepath.Join(p.Repo, file), content+"\n", 0600)
		git("add", file)
		git("commit", "-m", content)
		return git("rev-parse", "HEAD")
	}
	base := change("one", "baseline")
	git("switch", "-c", "side")
	side := change("two", "side")
	git("switch", p.Branch)
	change("one", "mainline")
	git("merge", "--no-ff", "-m", "combine", "side")
	sha := change("one", "latest")
	for _, tc := range []string{"second parent", "scope", "valid"} {
		t.Run(tc, func(t *testing.T) {
			plan, _ := spy.Plan(sha)
			plan.Base = base
			scope := []string{"one", "two"}
			if tc == "second parent" {
				plan.Base = side
			} else if tc == "scope" {
				scope = []string{"one"}
			}
			op := pushOperation(spy, sha)
			op.target = plan
			p.effect = op
			dir := t.TempDir()
			if !rollbackCheckout(p.Repo, dir, sha) {
				t.Fatal("cannot isolate rollback checkout")
			}
			r, err := p.replay(t.Context(), dir, scope)
			if tc == "valid" {
				if err != nil || !exactRevert(p.Repo, base, sha, r) || !runtime.Clean(dir, r) || git("rev-list", "--count", sha+".."+r) != "1" ||
					readRollbackFile(t, filepath.Join(dir, "one")) != "baseline\n" {
					t.Fatal("wrong first-parent revert", err)
				}
			} else if err == nil || r != "" {
				t.Fatal("accepted unreviewed inverse")
			}
			if !cleanBranch(p.Repo, p.Branch, sha) {
				t.Fatal("isolated replay changed the release branch")
			}
		})
	}
}

// The service fixture really changes the installed bytes. A successful hook
// exit cannot substitute for a matching digest or supervisor observation.
type rollbackSite struct {
	*publicationSpy
	artifact, dir string
	probes        int
	denyProbe     bool
}

func (s *rollbackSite) Plan(sha string) (Target, error) {
	t, err := s.publicationSpy.Plan(sha)
	if sha == t.Base {
		t.ManifestSHA256 = digest([]byte("baseline enrollment"))
	}
	return t, err
}

func (s *rollbackSite) Installed(ctx context.Context, stage string, target Target) (string, error) {
	if target.SHA == target.Base && stage == book.ReleaseSmoke {
		s.probes++
		if s.denyProbe {
			return "", book.ErrDenied
		}
	}
	return ObserveInstallation(ctx, target, map[string]string{s.artifact: digest([]byte(target.Base))},
		map[string]string{s.artifact: digest([]byte(target.SHA))})
}

func (s *rollbackSite) Activation(ctx context.Context) ([]byte, error) {
	if data, err := os.ReadFile(filepath.Join(s.dir, "restored")); err == nil {
		return data, nil
	}
	return s.publicationSpy.Activation(ctx)
}

func (f *publicationFixture) enableRollbackL1(t *testing.T) {
	t.Helper()
	called := false
	f.RollbackL1 = func(ctx context.Context, dir, base, r string) ([]byte, error) {
		v := f.view(t).LastReleaseStep(f.Project)
		if called || ctx.Err() != nil || v.Stage != book.ReleaseCompensate || v.Outcome != book.ReleaseIntent ||
			base != f.proof.Base || dir == f.Repo || !runtime.Clean(dir, r) || !exactRevert(dir, base, f.proof.SHA, r) ||
			!cleanBranch(f.Repo, f.Branch, f.proof.SHA) || len(f.spy.checks) != 2 || !slices.Equal(f.spy.checks[1], []string{f.Repo, base, r}) {
			t.Fatal("rollback L1 missing intent, isolated inverse or prior hygiene")
		}
		called = true
		// The candidate added feature; the baseline must not contain it.
		if _, err := os.Lstat(filepath.Join(dir, "feature")); !os.IsNotExist(err) {
			return nil, book.ErrDenied
		}
		return []byte("checked " + r), nil
	}
}

func expectedPermit(v book.ReleaseStep, r string) string {
	return fmt.Sprintf(`{"manifest":%q,"key":%q,"commit":%q,"tree_equal":true}`, v.TargetManifestSHA256, v.StageKey(book.ReleaseRestore), r)
}

func newRollbackSite(t *testing.T, failed string) (publicationFixture, *rollbackSite) {
	t.Helper()
	f := newPublication(t)
	f.enableRollbackL1(t)
	dir := filepath.Dir(f.AskPass)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	site := &rollbackSite{publicationSpy: f.spy, dir: dir, artifact: filepath.Join(t.TempDir(), "component")}
	f.Runner = site
	base, sha := f.proof.Base, f.proof.SHA
	writeRollbackFile(t, site.artifact, base, 0600)
	site.run = func(ctx context.Context, a Action) ([]byte, error) {
		if a.Stage == book.ReleaseDeploy && failed != book.ReleaseDeploy {
			site.installed = a.SHA
			writeRollbackFile(t, site.artifact, a.SHA, 0600)
		}
		return receipt(a, a.Stage != failed), nil
	}
	b := book.ReleaseBinding{Task: f.proof.Task, AttemptID: f.proof.AttemptID, Project: f.Project, SHA: sha}
	active, _ := json.Marshal(map[string]string{"active_sha": base, "manifest_sha256": targetDigest, "deployment_key": b.StageKey(book.ReleaseRestore)})
	writeRollbackFile(t, filepath.Join(dir, "rollback"), `#!/bin/sh
set -eu
[ "$#" = 2 ] && [ "$1" = rollback ] && [ "$2" = `+base+` ] || exit 1
[ ! -e restored ] || exit 2
[ -z "$(/usr/bin/head -c 1)" ] || exit 3
grep -Fq '"key":"`+b.StageKey(book.ReleaseRestore)+`"' restore.json
printf '%s' "$2" > '`+site.artifact+`'
printf '%s' '`+string(active)+`' > restored
printf '%s\n' "$2"
`, 0700)
	return f, site
}

// The only transport substitution is the URL of a fresh file-only remote.
// Check every argument and committed intent before Git sees a push.
func rollbackRemote(t *testing.T, f publicationFixture) (string, remoteGit, *[]string) {
	t.Helper()
	remote := t.TempDir()
	ref := "refs/heads/" + f.Branch
	localGit(t, remote, "init", "--bare", "-b", f.Branch)
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(t.Context(), "/usr/bin/git", args...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_ALLOW_PROTOCOL=file", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		cmd.Dir = f.Repo
		return cmd.Output()
	}
	if _, err := git("push", remote, f.proof.Base+":"+ref); err != nil {
		t.Fatal(err)
	}
	var sends []string
	return remote, func(args ...string) ([]byte, error) {
		switch args[0] {
		case "push":
			v := f.view(t).LastReleaseStep(f.Project)
			if v.Outcome != book.ReleaseIntent || v.Stage != book.ReleasePush && v.Stage != book.ReleaseRevertPush ||
				!slices.Equal(args, []string{"push", "--no-follow-tags", "--recurse-submodules=no", f.Remote, v.Expected.Local + ":" + ref}) ||
				!cleanBranch(f.Repo, f.Branch, v.Expected.Local) || localGit(t, remote, "rev-parse", ref) != v.Expected.Remote {
				t.Fatal("unsafe push or missing durable intent")
			}
			sends = append(sends, v.Expected.Local)
			args[3] = remote
		case "ls-remote":
			if !slices.Equal(args, []string{"ls-remote", "--exit-code", f.Remote, ref}) {
				t.Fatal("unexpected ref observation")
			}
			args[2] = remote
		default:
			t.Fatal("unexpected transport")
		}
		return git(args...)
	}, &sends
}

func TestOneForwardCompensationPerFailedRoot(t *testing.T) {
	for _, failed := range []string{book.ReleaseSmoke, book.ReleaseDeploy} {
		t.Run(failed, func(t *testing.T) {
			f, site := newRollbackSite(t, failed)
			remote, git, sends := rollbackRemote(t, f)
			got, err := f.execute(t.Context(), f.s, f.proof, allow, git)
			s := f.view(t)
			last := s.LastReleaseStep(f.Project)
			base, sha, r := f.proof.Base, f.proof.SHA, got.RollbackCommit
			if err != nil || got.Failed != failed || got.Push != sha || got.Rollback != base || !validDigest(got.FailureDigest) || Verified(s, got) ||
				last.StateName() != "restored" || len(s.Proofs) != 0 || !slices.Equal(*sends, []string{sha, r}) || site.probes != 1 {
				t.Fatalf("compensation: %v, last=%s/%s, pushes=%d, probes=%d", err, last.Stage, last.Outcome, len(*sends), site.probes)
			}
			if !cleanBranch(f.Repo, f.Branch, r) || !exactRevert(remote, base, sha, r) || readRollbackFile(t, site.artifact) != base ||
				localGit(t, remote, "for-each-ref", "--format=%(refname) %(objectname)") != "refs/heads/main "+r ||
				!runtime.Clean(f.s.Tasks[f.proof.Task].Worktree, sha) || last.Observed != (book.ReleaseHeads{Local: r, Remote: r, Deployed: base}) {
				t.Fatal("lost S, rewrote refs, or confused R with installed B")
			}
			failure := s.ReleaseSteps[last.ResultKey(failed)]
			comp := s.ReleaseSteps[last.ResultKey(book.ReleaseCompensate)]
			if failure.FailureDigest != got.FailureDigest || !validDigest(failure.LogSHA256) || !comp.TreeEqual || comp.RollbackCommit != r ||
				len(site.checks) != 2 || !slices.Equal(site.checks[1], []string{f.Repo, base, r}) {
				t.Fatal("missing failure, hygiene or tree evidence")
			}
			check := operation{intent: s.ReleaseSteps[last.StageKey(book.ReleaseCompensate)], result: comp.ReleaseEvidence}
			check.result.EvidenceSHA256 = ""
			check.seal(digest([]byte("checked " + r)))
			if check.result.EvidenceSHA256 != comp.EvidenceSHA256 || readRollbackFile(t, filepath.Join(site.dir, "restore.json")) != expectedPermit(last, r) {
				t.Fatal("missing rollback L1 digest or incorrect restore permit")
			}
			prior := failure.At
			for _, stage := range []string{book.ReleaseCompensate, book.ReleaseRevertFF, book.ReleaseRevertPush, book.ReleaseRestore, book.ReleaseProbe} {
				intent, result := s.ReleaseSteps[last.StageKey(stage)], s.ReleaseSteps[last.ResultKey(stage)]
				if intent.At <= prior || intent.Outcome != book.ReleaseIntent || result.Outcome != book.ReleaseOK || result.At <= intent.At || !validDigest(result.EvidenceSHA256) {
					t.Fatal("missing durable stage", stage)
				}
				prior = result.At
			}
			if err := f.Journal.Change(0, "release_step", func(x *book.Tx) error {
				_, err := BeginIntent(x, last.ReleaseBinding, book.ReleaseCompensate)
				return err
			}); err == nil {
				t.Fatal("second compensation accepted")
			}
			if err := f.Journal.Change(0, "release", func(x *book.Tx) error { return Record(x, got) }); err != nil {
				t.Fatal(err)
			}
			if failed == book.ReleaseDeploy {
				checkRepeatFailure(t, f, git, r)
				if len(*sends) != 3 || site.probes != 1 {
					t.Fatal("recovery failure performed a second compensation")
				}
			}
			f.Journal.Close()
			verified, err := book.Verify(f.path)
			if err != nil || verified.State.Proofs["P1"].RollbackCommit != r || Verified(verified.State, verified.State.Proofs["P1"]) {
				t.Fatal("replay lost or promoted the failed proof", err)
			}
		})
	}
}

// Run a second reviewed candidate on top of R against the same disposable
// remote. A definite negative deployment now ends at deploy, not compensate.
func checkRepeatFailure(t *testing.T, f publicationFixture, git remoteGit, r string) {
	t.Helper()
	child := f.view(t).Tasks["T02"]
	if child.Role != "recovery" || child.Parent != f.proof.Task {
		t.Fatal("missing recovery fixture")
	}
	child.Worktree, child.PinnedMain, child.Status = t.TempDir(), r, "releasing"
	localGit(t, f.Repo, "worktree", "add", "-b", child.Branch, child.Worktree, r)
	writeRollbackFile(t, filepath.Join(child.Worktree, "feature"), "repaired\n", 0600)
	localGit(t, child.Worktree, "add", "feature")
	localGit(t, child.Worktree, "commit", "-m", "repair")
	child.SHA = localGit(t, child.Worktree, "rev-parse", "HEAD")
	p := f.proof
	p.Task, p.Main, p.AttemptID, p.SHA, p.Hygiene = child.ID, r, "recovery-attempt", child.SHA, child.SHA
	if err := f.Journal.Change(0, "recovery", func(x *book.Tx) error {
		x.Put(child)
		x.Put(book.Lease{ID: child.ID, Branch: child.Branch, Project: f.Project, Token: rand.Text(), Until: x.At + time.Hour.Milliseconds()})
		for _, id := range []*string{&p.Worker, &p.L1, &p.L2, &p.L2Spec} {
			run := x.Runs[*id]
			*id += "-recovery"
			run.ID, run.Task, run.AttemptID, run.SHA = *id, child.ID, p.AttemptID, child.SHA
			x.Put(run)
		}
		x.Put(book.Check{ID: p.L1, Run: p.L1, Path: "l1_cmd", SHA: child.SHA, Passed: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.spy.plan.ManifestSHA256 = digest([]byte("approved repair"))
	got, err := f.execute(t.Context(), f.view(t), p, allow, git)
	s := f.view(t)
	last := s.LastReleaseStep(f.Project)
	if err != nil || last.Stage != book.ReleaseDeploy || last.Role != "recovery" || last.Outcome != book.ReleaseFailed || got.Failed != book.ReleaseDeploy ||
		got.Rollback != "" || got.RollbackCommit != "" || s.ReleaseSteps[last.StageKey(book.ReleaseCompensate)].ID != "" {
		t.Fatal("second failure opened another compensation branch", err)
	}
}

// The installed hook dispatches only pinned ELF adapters with no environment.
// Re-exec this test binary to observe the disposable remote and installed entry,
// never the expected commit from the controller or its permit.
func TestMain(m *testing.M) {
	switch os.Args[0] {
	case "observe", "catalog-read":
		if len(os.Environ()) != 0 || !rollbackAdapter(os.Args[0], os.Args[1:]) {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func rollbackAdapter(name string, args []string) bool {
	out := json.NewEncoder(os.Stdout)
	if name == "observe" {
		path, err := os.ReadFile("remote.path")
		if err != nil || len(args) != 1 || !validDigest(args[0]) {
			return false
		}
		head, err := runtime.Git(string(path), "rev-parse", "refs/heads/main")
		return err == nil && out.Encode(map[string]any{
			"nonce": args[0], "full_name": "example/agent-catalog", "clone_url": "https://github.com/example/agent-catalog.git",
			"visibility": "public", "private": false, "redirects": 0, "ref": "refs/heads/main", "sha": head,
		}) == nil
	}
	revision, err := os.ReadFile("/tmp/revision")
	entry, readErr := os.ReadFile("/tmp/entry")
	if err != nil || readErr != nil || len(args) != 2 || args[1] != "team-lead-contract" {
		return false
	}
	result := map[string]any{"sha": strings.TrimSuffix(string(revision), "\n"), "healthy": true, "entry": args[1]}
	switch args[0] {
	case "search":
		result["found"] = len(entry) != 0
	case "show":
		result["entry_sha256"] = digest(entry)
	default:
		return false
	}
	return out.Encode(result) == nil
}

type installedRollbackSite struct {
	*publicationSpy
	dir, bindingDigest string
	probes             int
}

func (s *installedRollbackSite) Plan(sha string) (Target, error) {
	plan, err := s.publicationSpy.Plan(sha)
	if sha == plan.Base {
		plan.ManifestSHA256 = s.bindingDigest
	}
	return plan, err
}

func hookArtifacts(sha string) map[string]string {
	return map[string]string{"/tmp/entry": digest([]byte("entry " + sha)), "/tmp/revision": digest([]byte(sha + "\n"))}
}

func (s *installedRollbackSite) install(sha, key, manifest string) error {
	active, err := json.Marshal(map[string]string{"active_sha": sha, "deployment_key": key, "manifest_sha256": manifest})
	if err != nil || os.WriteFile("/tmp/entry", []byte("entry "+sha), 0600) != nil || os.WriteFile("/tmp/revision", []byte(sha+"\n"), 0600) != nil {
		return book.ErrDenied
	}
	return os.WriteFile(filepath.Join(s.dir, "active.json"), active, 0600)
}

func (s *installedRollbackSite) Activation(context.Context) ([]byte, error) {
	return os.ReadFile(filepath.Join(s.dir, "active.json"))
}

func (s *installedRollbackSite) Installed(ctx context.Context, stage string, plan Target) (string, error) {
	if stage == book.ReleaseSmoke && plan.SHA == plan.Base {
		cmd := exec.CommandContext(ctx, filepath.Join(s.dir, "smoke"), plan.SmokeAction, plan.Base)
		cmd.Dir, cmd.Env = s.dir, []string{"PATH=/usr/bin:/bin"}
		raw, err := BoundedOutput(ctx, cmd)
		if err != nil || string(raw) != plan.Base+"\n" {
			return "", book.ErrDenied
		}
		s.probes++
	}
	return ObserveInstallation(ctx, plan, hookArtifacts(plan.Base), hookArtifacts(plan.SHA))
}

// Only the separate activation service writes the installation and signs the
// real hook's challenge. It must see the committed restore intent for R first.
func (s *installedRollbackSite) serveRestore(t *testing.T, f publicationFixture, signer ed25519.PrivateKey) {
	t.Helper()
	path := filepath.Join(s.dir, "activate.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { listener.Close(); <-done })
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			t.Error("no restore activation", err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		line, err := io.ReadAll(io.LimitReader(conn, 64<<10))
		var req struct {
			Stage, Key, Manifest, SHA, Head, Nonce string
			Previous                               int
		}
		state, viewErr := f.Journal.View(0)
		v := state.LastReleaseStep(f.Project)
		if err != nil || viewErr != nil || json.Unmarshal(line, &req) != nil || v.Stage != book.ReleaseRestore || v.Outcome != book.ReleaseIntent ||
			req.Stage != v.Stage || req.Key != v.ID || req.Manifest != v.TargetManifestSHA256 || req.SHA != f.proof.Base || !validDigest(req.Nonce) ||
			req.Previous != 0 || req.Head != v.Expected.Remote || req.Head != v.Expected.Local || !exactRevert(f.Repo, req.SHA, f.proof.SHA, req.Head) ||
			s.install(req.SHA, req.Key, req.Manifest) != nil {
			t.Error("invalid or uncommitted restore request")
			return
		}
		sig := ed25519.Sign(signer, append(line, "active\n0\n"...))
		if err := json.NewEncoder(conn).Encode(map[string]any{
			"key": req.Key, "sha": req.SHA, "state": "active", "pid": 0, "signature": hex.EncodeToString(sig),
		}); err != nil {
			t.Error(err)
		}
	}()
}

func TestNativeReleaseHookCompensation(t *testing.T) {
	// main uses user.Current(), not HOME. Give the unmodified binary a private
	// account database and tmpfs; no host enrollment or network is accessible.
	if os.Args[0] != "/release.test" {
		dir := t.TempDir()
		hook := filepath.Join(dir, "release-hook")
		build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-o", hook, "../../ops/cutover/release-hook")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build release-hook: %v: %s", err, out)
		}
		passwd := filepath.Join(dir, "passwd")
		writeRollbackFile(t, passwd, fmt.Sprintf("service:x:%d:%d::/tmp/service:/bin/false\n", os.Geteuid(), os.Getegid()), 0600)
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "/usr/bin/bwrap", "--die-with-parent", "--unshare-user", "--unshare-pid", "--unshare-net",
			"--clearenv", "--setenv", "PATH", "/usr/bin:/bin", "--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin",
			"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64", "--dev", "/dev", "--proc", "/proc",
			"--tmpfs", "/tmp", "--chdir", "/tmp", "--ro-bind", passwd, "/etc/passwd", "--ro-bind", hook, "/release-hook",
			"--ro-bind", exe, "/release.test", "/release.test", "-test.run=^TestNativeReleaseHookCompensation$")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated release: %v: %s", err, out)
		}
		return
	}
	f := newPublication(t)
	f.enableRollbackL1(t)
	remote, git, sends := rollbackRemote(t, f)
	dir := filepath.Join("/tmp/service/.config/df/release-bindings", f.Project)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	site := &installedRollbackSite{publicationSpy: f.spy, dir: dir}
	f.Runner = site
	f.AskPass = filepath.Join(dir, "askpass")
	site.plan.AskPass = f.AskPass
	writeRollbackFile(t, filepath.Join(dir, "remote.path"), remote, 0600)
	copyTools := func(source string, names ...string) map[string]string {
		t.Helper()
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		pins := make(map[string]string)
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0700); err != nil {
				t.Fatal(err)
			}
			pins[name] = digest(data)
		}
		return pins
	}
	manifest := func(name string, fields map[string]any) string {
		t.Helper()
		data, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		writeRollbackFile(t, filepath.Join(dir, name), string(data), 0600)
		return digest(data)
	}
	base, sha := f.proof.Base, f.proof.SHA
	site.bindingDigest = manifest("binding.json", map[string]any{
		"id": "site", "project": f.Project, "repo": f.Repo, "owner": "example", "remote": f.Remote, "visibility": "public",
		"branch": f.Branch, "machine": "controller", "terminalmachine": "isolated", "lastverified": base, "artifacts": hookArtifacts(base),
		"sha256": copyTools("/release-hook", "askpass", "ci", "deploy", "rollback", "smoke"),
	})
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	site.plan.ManifestSHA256 = manifest("site.json", map[string]any{
		"binding_sha256": site.bindingDigest, "task": f.proof.Task, "attempt": f.proof.AttemptID, "candidate": sha,
		"l1_sha256": digest([]byte(f.proof.L1)), "artifacts": hookArtifacts(sha), "revision": "/tmp/revision", "primary": "/tmp/entry",
		"tools": copyTools("/release.test", "observe", "checks", "catalog-read"), "probe": map[string]string{}, "activation_key": hex.EncodeToString(pub),
	})
	if err := site.install(base, "", site.bindingDigest); err != nil {
		t.Fatal(err)
	}
	// Supply a definite negative candidate smoke receipt. From that point on
	// both rollback B and the independent smoke B use the installed binary.
	site.run = func(ctx context.Context, a Action) ([]byte, error) {
		if a.Stage == book.ReleaseDeploy {
			if err := site.install(sha, a.Key, a.ManifestSHA256); err != nil {
				return nil, err
			}
		}
		return receipt(a, a.Stage != book.ReleaseSmoke), nil
	}
	site.serveRestore(t, f, key)
	got, err := f.execute(t.Context(), f.s, f.proof, allow, git)
	state := f.view(t)
	last := state.LastReleaseStep(f.Project)
	r := got.RollbackCommit
	if err != nil || last.StateName() != "restored" || got.Failed != book.ReleaseSmoke || got.Rollback != base || Verified(state, got) ||
		!slices.Equal(*sends, []string{sha, r}) || !exactRevert(remote, base, sha, r) || site.probes != 1 ||
		last.Observed != (book.ReleaseHeads{Local: r, Remote: r, Deployed: base}) || readRollbackFile(t, "/tmp/entry") != "entry "+base {
		t.Fatalf("native compensation: %v, last=%s/%s, probes=%d, pushes=%d", err, last.Stage, last.Outcome, site.probes, len(*sends))
	}
	path := filepath.Join(dir, "restore.json")
	st, err := os.Lstat(path)
	intent := state.ReleaseSteps[last.StageKey(book.ReleaseRestore)]
	if err != nil || st.Mode() != 0600 || readRollbackFile(t, path) != expectedPermit(last, r) || !writeRestorePermit(dir, intent, r) {
		t.Fatal("missing, malformed or unreconcilable permit")
	}
	if again, err := os.Lstat(path); err != nil || !os.SameFile(st, again) {
		t.Fatal("replaced identical restore permit")
	}
}

func TestCompensationStopsWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name, stage string
		outcome     string
	}{
		{"dirty", book.ReleaseCompensate, book.ReleaseUncertain},
		{"hygiene", book.ReleaseCompensate, book.ReleaseFailed},
		{"nil rollback L1", book.ReleaseCompensate, book.ReleaseFailed},
		{"failed rollback L1", book.ReleaseCompensate, book.ReleaseFailed},
		{"dirty after rollback L1", book.ReleaseCompensate, book.ReleaseFailed},
		{"moved remote", book.ReleaseRevertPush, book.ReleaseUncertain},
		{"lost fence", book.ReleaseRevertFF, book.ReleaseUncertain},
		{"revert timeout", book.ReleaseRevertPush, book.ReleaseUncertain},
		{"changed after push", book.ReleaseRevertPush, book.ReleaseUncertain},
		{"remote moved before restore", book.ReleaseRestore, book.ReleaseUncertain},
		{"lost restore fence", book.ReleaseRestore, book.ReleaseUncertain},
		{"mismatched permit", book.ReleaseRestore, book.ReleaseUncertain},
		{"symlink permit", book.ReleaseRestore, book.ReleaseUncertain},
		{"hardlink permit", book.ReleaseRestore, book.ReleaseUncertain},
		{"public permit", book.ReleaseRestore, book.ReleaseUncertain},
		{"rollback timeout", book.ReleaseRestore, book.ReleaseUncertain},
		{"echo only", book.ReleaseRestore, book.ReleaseUncertain},
		{"wrong bytes", book.ReleaseRestore, book.ReleaseUncertain},
		{"wrong activation", book.ReleaseRestore, book.ReleaseUncertain},
		{"probe failed", book.ReleaseProbe, book.ReleaseUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, site := newRollbackSite(t, book.ReleaseSmoke)
			fenced := true
			fence := func() error {
				if !fenced {
					return book.ErrDenied
				}
				return nil
			}
			permit := filepath.Join(site.dir, "restore.json")
			var existing os.FileInfo
			switch tc.name {
			case "nil rollback L1":
				f.RollbackL1 = nil
			case "failed rollback L1":
				f.RollbackL1 = func(context.Context, string, string, string) ([]byte, error) {
					return []byte("failed"), errors.New("rollback L1 failed")
				}
			case "dirty after rollback L1":
				f.RollbackL1 = func(_ context.Context, dir, base, r string) ([]byte, error) {
					writeRollbackFile(t, filepath.Join(dir, "feature"), "not reviewed", 0600)
					return []byte("checked " + r), nil
				}
			case "rollback timeout":
				site.plan.SmokeTimeout = time.Second
				writeRollbackFile(t, filepath.Join(site.dir, "rollback"), "#!/bin/sh\nexec /usr/bin/sleep 10\n", 0700)
			case "echo only":
				writeRollbackFile(t, filepath.Join(site.dir, "rollback"), "#!/bin/sh\nprintf '%s\\n' \"$2\"\n", 0700)
			case "wrong bytes", "wrong activation":
				path := filepath.Join(site.dir, "rollback")
				script := readRollbackFile(t, path)
				if tc.name == "wrong bytes" {
					script = strings.Replace(script, `printf '%s' "$2" >`, `printf '%s' partial >`, 1)
				} else {
					script = strings.Replace(script, `"deployment_key":"`, `"deployment_key":"wrong`, 1)
				}
				writeRollbackFile(t, path, script, 0700)
			case "probe failed":
				site.denyProbe = true
			}
			f.spy.observeHook = func() {
				v := f.view(t).LastReleaseStep(f.Project)
				if v.Stage != tc.stage || v.Outcome != book.ReleaseIntent {
					return
				}
				f.spy.observeHook = nil
				switch tc.name {
				case "dirty":
					writeRollbackFile(t, filepath.Join(f.Repo, "feature"), "foreign", 0600)
				case "hygiene":
					f.spy.hygiene = book.ErrDenied
				case "lost fence", "lost restore fence":
					fenced = false
				case "moved remote", "remote moved before restore":
					site.remote = strings.Repeat("d", 40)
				case "mismatched permit", "symlink permit", "hardlink permit", "public permit":
					if _, err := os.Lstat(permit); !os.IsNotExist(err) {
						t.Fatal("permit issued before observing R under the restore intent")
					}
					data := expectedPermit(v, v.Expected.Local)
					switch tc.name {
					case "mismatched permit":
						writeRollbackFile(t, permit, data+"\n", 0600)
					case "public permit":
						writeRollbackFile(t, permit, data, 0644)
						if err := os.Chmod(permit, 0644); err != nil {
							t.Fatal(err)
						}
					default:
						link := os.Symlink
						if tc.name == "hardlink permit" {
							link = os.Link
						}
						writeRollbackFile(t, permit+".other", data, 0600)
						if err := link(permit+".other", permit); err != nil {
							t.Fatal(err)
						}
					}
					var err error
					existing, err = os.Lstat(permit)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			sends := 0
			transport := func(args ...string) ([]byte, error) {
				if args[0] == "push" {
					sends++
					if sends == 2 && tc.name == "revert timeout" {
						return nil, context.DeadlineExceeded
					}
				}
				out, err := site.git(args...)
				if sends == 2 && tc.name == "changed after push" {
					site.remote = strings.Repeat("e", 40)
				}
				return out, err
			}
			got, err := f.execute(t.Context(), f.s, f.proof, fence, transport)
			s := f.view(t)
			last := s.LastReleaseStep(f.Project)
			if last.Stage != tc.stage || last.Outcome != tc.outcome || !validDigest(last.EvidenceSHA256) || got.Rollback != "" || got.RollbackCommit != "" ||
				Verified(s, got) || len(s.Tasks) != 1 || (tc.outcome == book.ReleaseUncertain) != errors.Is(err, ErrUncertain) {
				t.Fatalf("unsafe settlement: %s/%s, err=%v", last.Stage, last.Outcome, err)
			}
			if tc.outcome == book.ReleaseFailed && (err != nil || !validDigest(last.FailureDigest) || got.Failed != book.ReleaseSmoke) {
				t.Fatal("lost definite failure receipt")
			}
			want := 1
			if tc.stage == book.ReleaseRestore || tc.stage == book.ReleaseProbe || tc.name == "revert timeout" || tc.name == "changed after push" {
				want = 2
			}
			if sends != want || tc.stage != book.ReleaseProbe && site.probes != 0 {
				t.Fatal("unexpected effect after failure")
			}
			info, permitErr := os.Lstat(permit)
			if existing != nil {
				if permitErr != nil || !os.SameFile(existing, info) || readRollbackFile(t, site.artifact) != f.proof.SHA {
					t.Fatal("replaced invalid permit or ran rollback")
				}
			} else if tc.stage != book.ReleaseRestore && tc.stage != book.ReleaseProbe || tc.name == "remote moved before restore" || tc.name == "lost restore fence" {
				if !os.IsNotExist(permitErr) {
					t.Fatal("restore permit without a verified revert push and fence")
				}
			}
			f.Journal.Close()
			f.Journal, err = book.OpenExisting(f.path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Journal.Close()
			if _, err := f.execute(t.Context(), f.s, f.proof, allow, transport); err == nil || f.view(t).LastReleaseStep(f.Project) != last || sends != want {
				t.Fatal("retry after ambiguous or failed compensation")
			}
		})
	}
}
