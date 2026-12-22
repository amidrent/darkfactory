#!/bin/bash -p
# One fresh, networkless release lane. There is deliberately no option for a
# Book, fleet, project, remote, hook, checkout, target or existing generation.
set -euo pipefail
umask 077
refuse() { printf 'RELEASE_DRILL: %s\n' "$1" >&2; exit 1; }
[[ ( $# == 3 || $# == 5 ) && $1 == --disposable && $2 =~ ^/tmp/dfc-drill\.[A-Za-z0-9]{10}$ &&
   ( $3 == recovery || $3 == repeat ) ]] || refuse ARGUMENTS
if (( $# == 5 )); then
    [[ $4 == --installed-sha256 && $5 =~ ^[a-f0-9]{64}$ ]] || refuse ARGUMENTS
fi
compiler=$(type -P go)
export PATH=/usr/bin:/bin
unset CDPATH
module=$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
cd -P -- "$2" 2>/dev/null || refuse DIRECTORY
[[ $PWD == "$2" && -O . && $(stat -c %a .) == 700 ]] || refuse DIRECTORY
shopt -s nullglob dotglob
contents=(*)
(( ${#contents[@]} == 0 )) || refuse NOT_EMPTY
# Never reopen a caller-supplied destination when making the writable mount.
mkdir -m 700 run || refuse CLAIM
exec 3<run
cd -- "$module"
stage=$(mktemp -d /tmp/dfc-drill-build.XXXXXXXXXX)
trap 'rm -rf -- "$stage"' EXIT
build() {
    env -i PATH="$PATH" HOME="$HOME" GOENV=off GOWORK=off GOPROXY=off GOTOOLCHAIN=local \
        "$compiler" build -mod=readonly -buildvcs=false -trimpath -o "$stage/$1" "${@:2}"
}
if (( $# == 5 )); then
    installed=$HOME/.local/bin/dfc
    [[ -f $installed && ! -L $installed && -O $installed && -x $installed ]] || refuse CONTROLLER
    install -m 700 -- "$installed" "$stage/dfc"
    [[ $(sha256sum "$stage/dfc") == "$5  $stage/dfc" ]] || refuse CONTROLLER_PIN
else
    build dfc ./cmd/df3
fi
build release-hook ./ops/cutover/release-hook
printf 'drill:x:%d:%d::/drill/service:/bin/false\n' "$UID" "$(id -g)" > "$stage/passwd"

# The native Pipeline requires canonical HTTPS spelling. As in the engine's
# isolatedPublisher, only the private mount namespace sees this pack adapter.
# No insteadOf, origin edits, credentials, network or host Git configuration.
cat > "$stage/transport" <<'SH'
#!/bin/sh
set -eu
[ "$#" = 2 ] && [ "$2" = https://github.com/example/agent-catalog.git ] || exit 1
exec /usr/lib/git-core/git-remote-ext "$1" '/pack %S'
SH
cat > "$stage/pack" <<'SH'
#!/bin/sh
set -eu
case "$1" in
    git-upload-pack) ;;
    git-receive-pack) mktemp /drill/sends/XXXXXXXXXX >/dev/null ;;
    *) exit 1 ;;
esac
unset GIT_DIR GIT_OBJECT_DIRECTORY GIT_WORK_TREE GIT_ALTERNATE_OBJECT_DIRECTORIES
exec /usr/bin/git -c core.hooksPath=/dev/null "${1#git-}" /drill/remote.git
SH
chmod 700 "$stage/transport" "$stage/pack"

# Build against this module's actual controller packages. Do not reimplement
# compensation, manufacture final proofs, or enable testing.Testing() paths.
cat > "$stage/drill.go" <<'GO'
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/engine"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/strict"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	project  = "agent-catalog"
	remote   = "https://github.com/example/agent-catalog.git"
	ref      = "refs/heads/main"
	repo     = "/drill/repo"
	bare     = "/drill/remote.git"
	db       = "/drill/private/book.db"
	dir      = "/drill/service/.config/df/release-bindings/" + project
	archive  = "/drill/root-release"
	entry    = "team-lead-contract"
	primary  = "/drill/installed/" + entry
	revision = "/drill/installed/revision"
	baseline = entry + " v1 available\n"
	action   = "catalog-read"
)

type object = map[string]any
type pins = map[string]string

func require(ok bool, code string) {
	if !ok {
		fmt.Fprintln(os.Stderr, "RELEASE_DRILL:", code)
		os.Exit(1) // No retry, cleanup of evidence, or fallback outside the namespace.
	}
}

func must[T any](v T, err error) T {
	require(err == nil, "IO")
	return v
}

func encode(v any) []byte                    { return must(json.Marshal(v)) }
func sum(b []byte) string                    { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func git(path string, args ...string) string { return must(runtime.Git(path, args...)) }
func absent(path string) bool                { _, err := os.Lstat(path); return os.IsNotExist(err) }
func view(b *book.Book) book.State           { return must(b.View(0)) }

func create(path string, data []byte, mode os.FileMode) {
	f := must(os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode))
	n, err := f.Write(data)
	require(err == nil && n == len(data) && f.Sync() == nil && f.Close() == nil, "WRITE")
}

func private(path string, mode uint32) (*os.File, unix.Stat_t) {
	fd := must(unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK, Resolve: unix.RESOLVE_NO_SYMLINKS,
	}))
	var st unix.Stat_t
	require(unix.Fstat(fd, &st) == nil && st.Mode == unix.S_IFREG|mode && st.Nlink == 1 && st.Uid == uint32(os.Geteuid()), "PRIVATE_FILE")
	return os.NewFile(uintptr(fd), path), st
}

func read(path string) []byte {
	f, st := private(path, 0600)
	defer f.Close()
	data := must(io.ReadAll(io.LimitReader(f, (64<<10)+1)))
	require(len(data) <= 64<<10 && int64(len(data)) == st.Size, "SIZE")
	return data
}

func command(ctx context.Context, binary string, args ...string) []byte {
	call, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(call, binary, args...)
	cmd.Dir, cmd.Env = repo, []string{"PATH=/usr/bin:/bin", "HOME=/drill/service", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ALLOW_PROTOCOL=file"}
	raw, err := release.BoundedOutput(call, cmd)
	require(err == nil, "CONTROLLER_OR_SEED")
	return raw
}

func files(sha, body string) pins {
	return pins{revision: sum([]byte(sha + "\n")), primary: sum([]byte(body))}
}

func exactHead(path, sha string) bool {
	return git(path, "rev-parse", ref) == sha && git(path, "symbolic-ref", "HEAD") == ref
}

func remoteAt(sha string) bool {
	return exactHead(bare, sha) && git(bare, "for-each-ref", "--format=%(refname) %(objectname)") == ref+" "+sha
}

func inverse(path, base, failed, r string) bool {
	return release.SHA.MatchString(r) && r != base && r != failed &&
		git(path, "show", "--no-patch", "--format=%P %T", r, "--") == failed+" "+git(path, "rev-parse", base+"^{tree}")
}

// The L1 format check and bare-remote check deliberately do not test live
// availability. Only the installed catalog probe reads that field.
func validEntry(body string) bool {
	return body == baseline || body == entry+" v2 unavailable\n" || body == entry+" v3 available\n" || body == entry+" v3 unavailable\n"
}

func search(sha, body string) object {
	return object{"sha": sha, "entry": entry, "found": validEntry(body), "healthy": strings.HasSuffix(body, " available\n")}
}

// Native ELF adapters, invoked by release-hook via checked descriptors with
// empty environment. Observe and catalog-read never receive an expected SHA.
func adapter(name string, args []string) {
	require(len(os.Environ()) == 0, "ADAPTER_ENV")
	var result object
	switch name {
	case "observe":
		require(len(args) == 1 && len(args[0]) == 64, "OBSERVE")
		result = object{"nonce": args[0], "full_name": "example/" + project, "clone_url": remote, "visibility": "public",
			"private": false, "redirects": 0, "ref": ref, "sha": git(bare, "rev-parse", ref)}
	case "checks":
		raw := read(dir + "/l1.json")
		var l1 book.Check
		require(len(args) == 1 && strict.Decode(raw, &l1) == nil && l1.SHA == args[0] && l1.Passed == 1 && l1.Failed == 0 && l1.Exit == 0 && remoteAt(l1.SHA), "CHECKS")
		result = object{"clone_url": remote, "ref": ref, "l1_sha": l1.SHA, "l1_sha256": sum(raw), "l1_passed": true,
			"checks_sha": l1.SHA, "checks_passed": validEntry(git(bare, "show", ref+":"+entry) + "\n")}
	case action:
		require(len(args) == 2 && args[1] == entry, "PROBE")
		sha := strings.TrimSuffix(string(read(revision)), "\n")
		body := string(read(primary))
		require(release.SHA.MatchString(sha) && validEntry(body), "INSTALLATION")
		switch args[0] {
		case "search":
			result = search(sha, body)
		case "show":
			result = object{"sha": sha, "entry": entry, "entry_sha256": sum([]byte(body)), "healthy": true}
		default:
			require(false, "VERB")
		}
		// One private observation per read. A timeout or missing acknowledgement
		// without an actual negative observation is never a smoke rejection.
		create(dir+"/"+args[0]+"-"+sha, encode(result), 0600)
	}
	require(json.NewEncoder(os.Stdout).Encode(result) == nil, "ADAPTER_OUTPUT")
}

type site struct {
	journal               *book.Book
	plan                  release.Target
	binding, manifest, l1 []byte
	before, after         pins
	tools                 map[string]unix.Stat_t
	body                  string
	sealed                pins
	signer                ed25519.PrivateKey
}

func (s *site) copyTools(src string, names ...string) pins {
	raw := must(os.ReadFile(src))
	digest := sum(raw)
	result := pins{}
	for _, name := range names {
		path := dir + "/" + name
		create(path, raw, 0700)
		f, st := private(path, 0700)
		require(sum(must(io.ReadAll(f))) == digest, "TOOL_PIN")
		f.Close()
		s.tools[path], result[name] = st, digest
	}
	return result
}

func stage(b *book.Book, p book.Proof, body string, sealed pins) *site {
	require(os.MkdirAll(dir, 0700) == nil && len(must(os.ReadDir(dir))) == 0, "GENERATION")
	pub, key, err := ed25519.GenerateKey(nil)
	require(err == nil, "KEY")
	s := &site{journal: b, signer: key, before: files(p.Base, baseline), after: files(p.SHA, body), body: body, sealed: sealed,
		l1: encode(view(b).Checks[p.L1]), tools: map[string]unix.Stat_t{}}
	hooks := s.copyTools("/release-hook", "ci", "deploy", "rollback", "smoke")
	maps.Copy(hooks, s.copyTools("/usr/bin/false", "askpass"))
	s.binding = encode(object{"id": "disposable", "project": project, "repo": repo, "owner": "example", "remote": remote,
		"visibility": "public", "branch": "main", "machine": "drill", "terminalmachine": "isolated",
		"lastverified": p.Base, "artifacts": s.before, "sha256": hooks})
	s.manifest = encode(object{"binding_sha256": sum(s.binding), "task": p.Task, "attempt": p.AttemptID, "candidate": p.SHA,
		"l1_sha256": sum(s.l1), "artifacts": s.after, "revision": revision, "primary": primary,
		"tools": s.copyTools("/driver", "observe", "checks", action), "probe": pins{}, "activation_key": hex.EncodeToString(pub)})
	create(dir+"/binding.json", s.binding, 0600)
	create(dir+"/site.json", s.manifest, 0600)
	create(dir+"/l1.json", s.l1, 0600)
	s.plan = release.Target{Project: project, Repo: repo, Branch: "main", Base: p.Base, SHA: p.SHA, Remote: remote,
		AskPass: dir + "/askpass", ManifestSHA256: sum(s.manifest), SmokeAction: action, SmokeTimeout: 30 * time.Second}
	return s
}

func (s *site) fence() error {
	if !absent("/drill/STOP") {
		return book.ErrDenied
	}
	for path := dir; path != "/"; path = filepath.Dir(path) {
		var st unix.Stat_t
		if unix.Lstat(path, &st) != nil || st.Mode != unix.S_IFDIR|0700 || st.Uid != uint32(os.Geteuid()) {
			return book.ErrDenied
		}
	}
	// A new attempt cannot silently change either repository's authority
	// or the failed attempt's binding, target manifest or restore permit.
	for path, digest := range s.sealed {
		if sum(read(path)) != digest {
			return book.ErrDenied
		}
	}
	return nil
}

func (s *site) Plan(sha string) (release.Target, error) {
	// Require byte equality with the generated closed schemas, not a pin
	// supplied alongside mutable JSON. Also apply the controller's parser.
	raw := read(dir + "/site.json")
	require(bytes.Equal(read(dir+"/binding.json"), s.binding), "BINDING")
	require(bytes.Equal(raw, s.manifest) && sum(raw) == s.plan.ManifestSHA256 && bytes.Equal(read(dir+"/l1.json"), s.l1), "MANIFEST")
	artifacts, err := release.ParseTarget(project, raw, s.plan.SHA, sum(s.binding), s.before)
	require(err == nil && maps.Equal(artifacts, s.after), "SITE_SCHEMA")
	for path, pin := range s.tools {
		f, st := private(path, 0700)
		f.Close()
		require(pin.Dev == st.Dev && pin.Ino == st.Ino && pin.Ctim == st.Ctim, "TOOL_CHANGED")
	}
	t := s.plan
	if sha == t.Base {
		t.SHA, t.ManifestSHA256 = sha, sum(s.binding)
	}
	if sha != t.SHA {
		return release.Target{}, book.ErrDenied
	}
	return t, nil
}

func (s *site) Hygiene(ctx context.Context, path, base, sha string) error {
	require(path == repo && base == s.plan.Base && release.SHA.MatchString(sha), "RANGE")
	raw := command(ctx, "/dfc", "hygiene-check", "--repo", repo, "--range", base+".."+sha, "--json")
	var report struct {
		OK    bool
		Hits  *int
		Range string
	}
	require(json.Unmarshal(raw, &report) == nil && report.OK && report.Hits != nil && *report.Hits == 0 && report.Range == base+".."+sha, "HYGIENE")
	return nil
}

func (s *site) Installed(ctx context.Context, stage string, t release.Target) (string, error) {
	require(must(s.Plan(t.SHA)) == t, "TARGET")
	if stage == book.ReleaseSmoke && t.SHA == t.Base {
		cmd := exec.CommandContext(ctx, dir+"/smoke", action, t.Base)
		cmd.Dir, cmd.Env = dir, []string{"PATH=/usr/bin:/bin"}
		out, err := release.BoundedOutput(ctx, cmd)
		require(err == nil && string(out) == t.Base+"\n", "BASELINE_PROBE")
	}
	return release.ObserveInstallation(ctx, t, s.before, s.after)
}

func (s *site) Activation(context.Context) ([]byte, error) { return read(dir + "/active.json"), nil }

func (s *site) Run(ctx context.Context, inv release.Invocation) ([]byte, error) {
	v := view(s.journal).LastReleaseStep(project)
	require(v.Outcome == book.ReleaseIntent && v.ID == inv.Key && v.Stage == inv.Stage && v.TargetManifestSHA256 == inv.ManifestSHA256, "INTENT")
	log := dir + "/search-" + inv.SHA
	require(absent(log), "REPLAY")
	raw, err := inv.Execute(ctx, must(s.Plan(inv.SHA)))
	var reply object
	require(json.Unmarshal(encode(inv.Action), &reply) == nil && ctx.Err() == nil, "ACTION")
	// Adapt the native SHA+LF contract to the typed Pipeline receipt. Never
	// translate an arbitrary non-zero exit into authority to compensate.
	if err != nil {
		require(inv.Stage == book.ReleaseSmoke && len(raw) == 0 && strings.HasSuffix(s.body, " unavailable\n"), "HOOK")
		negative := read(log)
		require(bytes.Equal(negative, encode(search(inv.SHA, s.body))) && absent(dir+"/show-"+inv.SHA), "NEGATIVE_PROBE")
		reply["healthy"], reply["log_sha256"] = false, sum(negative)
	} else {
		require(string(raw) == inv.SHA+"\n", "HOOK_OUTPUT")
		switch inv.Stage {
		case book.ReleaseCI:
			reply["l1"], reply["remote_checks"] = true, true
		case book.ReleaseDeploy:
			reply["activated"] = true
		case book.ReleaseSmoke:
			reply["healthy"] = true
		}
	}
	return encode(reply), nil
}

func (s *site) install(c net.Conn) {
	defer c.Close()
	require(c.SetDeadline(time.Now().Add(15*time.Second)) == nil, "TIMEOUT")
	raw := must(io.ReadAll(io.LimitReader(c, (64<<10)+1)))
	var req struct {
		Stage, Key, Manifest, SHA, Head, Nonce string
		Previous                               int
	}
	v := view(s.journal).LastReleaseStep(project)
	target := must(s.Plan(v.SHA))
	require(len(raw) <= 64<<10 && strict.Decode(raw, &req) == nil && v.Outcome == book.ReleaseIntent && req.Key == v.ID &&
		req.Stage == v.Stage && req.Manifest == target.ManifestSHA256 && req.Manifest == v.TargetManifestSHA256 &&
		req.Previous == 0 && len(req.Nonce) == 64 && req.Head == v.Expected.Remote && v.Expected.Local == req.Head &&
		exactHead(repo, req.Head) && remoteAt(req.Head) && s.fence() == nil, "ACTIVATION_INTENT")
	before := must(release.ObserveInstallation(context.Background(), target, s.before, s.after))
	require(before == v.Expected.Deployed, "DEPLOYED_HEAD")
	if v.Stage == book.ReleaseRestore {
		require(req.SHA == target.Base && inverse(bare, target.Base, target.SHA, req.Head), "RESTORE")
	} else {
		require(v.Stage == book.ReleaseDeploy && req.SHA == target.SHA && req.Head == target.SHA, "DEPLOY")
	}
	path := dir + "/activation-" + v.ID
	create(path+".intent", raw, 0600)
	body := git(bare, "show", req.SHA+":"+entry) + "\n"
	require(validEntry(body) && s.fence() == nil && remoteAt(req.Head), "ACTIVATION_FENCE")
	for name, data := range map[string]string{primary: body, revision: req.SHA + "\n"} {
		create(name+".new", []byte(data), 0600)
		require(os.Rename(name+".new", name) == nil, "INSTALL")
	}
	require(must(release.ObserveInstallation(context.Background(), target, s.before, s.after)) == req.SHA, "ARTIFACTS")
	create(dir+"/active.new", encode(pins{"active_sha": req.SHA, "deployment_key": v.ID, "manifest_sha256": req.Manifest}), 0600)
	require(os.Rename(dir+"/active.new", dir+"/active.json") == nil, "ACTIVE")
	sig := ed25519.Sign(s.signer, append(bytes.Clone(raw), "active\n0\n"...))
	ack := encode(object{"key": v.ID, "sha": req.SHA, "state": "active", "pid": 0, "signature": hex.EncodeToString(sig)})
	create(path+".jsonl", append(raw, ack...), 0600)
	n, err := c.Write(ack)
	require(err == nil && n == len(ack), "ACK")
}

func (s *site) publish(ctx context.Context, p book.Proof) {
	listener := must(net.Listen("unix", dir+"/activate.sock"))
	require(os.Chmod(dir+"/activate.sock", 0600) == nil, "SOCKET")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			s.install(c)
		}
	}()
	binding := release.RemoteBinding{Remote: remote, Visibility: "public"}
	pl := release.Pipeline{Branch: "main", Project: project, Repo: repo, Journal: s.journal, Runner: s,
		Native: release.Native{Remote: remote, AskPass: s.plan.AskPass}, Binding: binding,
		ObserveRemote: func(ctx context.Context, url string) (release.RemoteBinding, error) {
			require(ctx.Err() == nil && url == remote && s.fence() == nil && git(bare, "rev-parse", "--is-bare-repository") == "true" &&
				git(bare, "for-each-ref", "--format=%(refname)") == ref, "REMOTE")
			return binding, nil
		},
		RollbackL1: func(ctx context.Context, tree, base, r string) ([]byte, error) {
			require(ctx.Err() == nil && base == p.Base && inverse(tree, base, p.SHA, r) && runtime.Clean(tree, r) &&
				string(must(os.ReadFile(tree+"/"+entry))) == baseline, "ROLLBACK_L1")
			return encode(files(r, baseline)), nil
		},
	}
	state := view(s.journal)
	result, err := release.Execute(ctx, state, repo, p, pl, s.fence)
	listener.Close()
	<-done
	require(err == nil && s.fence() == nil, "PUBLICATION_FROZEN")
	last := view(s.journal).LastReleaseStep(project)
	require(last.StateName() == "restored" || last.Stage == book.ReleaseSmoke, "INCOMPLETE")
	// Probe the real transition guard while the task still has its release
	// lease and consent. Both the root and the child must reject this edge.
	err = s.journal.Change(0, "release_step", func(x *book.Tx) error {
		_, e := release.BeginIntent(x, last.ReleaseBinding, book.ReleaseCompensate)
		return e
	})
	require(errors.Is(err, book.ErrDenied) && view(s.journal).LastReleaseStep(project) == last, "SECOND_COMPENSATION")
	require(s.journal.Change(0, "release", func(x *book.Tx) error {
		if err := scheduler.Renew(x, state.Leases[p.Task], true); err != nil {
			return err
		}
		return release.Record(x, result)
	}) == nil, "RECORD")
	// A lost final acknowledgement may redeliver the receipt, never the effect.
	seq := view(s.journal).Seq
	require(s.journal.Change(0, "release", func(x *book.Tx) error { return release.Record(x, result) }) == nil &&
		view(s.journal).Seq == seq, "DUPLICATE_DISPOSITION")
}

func seed(b *book.Book, base string) {
	require(b.Change(0, "drill_intake", func(x *book.Tx) error {
		x.Put(book.Project{ID: project, Name: "Disposable drill", Push: true, Base: "main", Slots: 1, DefaultProfile: book.ProfileHardened})
		x.Put(book.Request{ID: "R1", Project: project, Status: "active", Profile: book.ProfileHardened, Created: x.At})
		sr, err := x.RecordSpecReview(book.SpecReview{Project: project, Round: 1, Profile: book.ProfileHardened, Status: "pass",
			SpecPath: "drill.md", PlanPath: "plan.md", ManifestSHA256: sum(encode([]string{"disposable", base, entry}))})
		if err != nil {
			return err
		}
		x.Put(book.Task{ID: "T01", Project: project, Request: "R1", Title: "Disposable catalog", Role: "release", Profile: sr.Profile,
			Created: x.At, Branch: "df/T01", PinnedMain: base, SHA: base, Status: "queued", Release: "unverified", Max: 1,
			Stage3Required: true, RequireSpecReview: true, SpecReviewID: sr.ID, SpecPath: sr.SpecPath, PlanPath: sr.PlanPath,
			ReviewMode: "dual", AllowedPaths: []string{entry}, DoD: "Read installed entry"})
		return nil
	}) == nil, "INTAKE")
}

// Synthetic review inputs belong only to this new drill Book. The L1 reads
// a real clean worktree. Both attempts must independently pass Green.
func prepare(b *book.Book, t book.Task, base, body string) book.Proof {
	state := view(b)
	require(t.Status == "queued" && engine.CanExecuteCodeTask(state, t, 1) && slices.Equal(t.AllowedPaths, []string{entry}) &&
		exactHead(repo, t.PinnedMain) && remoteAt(t.PinnedMain), "SCOPE_OR_HEAD")
	if t.Role == "recovery" {
		require(scheduler.Proven(state, t) && release.RecoveryCheckout(state, t, repo, "main"), "RECOVERY_CHECKOUT")
	}
	t.Worktree = "/drill/" + t.ID
	git(repo, "worktree", "add", "-b", t.Branch, t.Worktree, t.PinnedMain)
	require(runtime.Clean(t.Worktree, t.PinnedMain), "START")
	create(t.Worktree+"/entry.new", []byte(body), 0600)
	require(os.Rename(t.Worktree+"/entry.new", t.Worktree+"/"+entry) == nil, "EDIT")
	git(t.Worktree, "commit", "-am", "Disposable catalog "+t.ID)
	t.SHA = git(t.Worktree, "rev-parse", "HEAD")
	require(runtime.Inspect(t.Worktree, t.PinnedMain, t.SHA) == nil && runtime.WithinScope(t.Worktree, t.PinnedMain, t.SHA, t.AllowedPaths) &&
		git(t.Worktree, "show", "HEAD:"+entry)+"\n" == body && validEntry(body), "L1")
	p := book.Proof{Task: t.ID, Branch: "main", SHA: t.SHA, Main: t.PinnedMain, Base: base, AttemptID: "drill-" + rand.Text(),
		Worker: "W" + t.ID, L1: "C" + t.ID, L2: "B" + t.ID, L2Spec: "A" + t.ID, Files: 1, Hygiene: t.SHA, ManifestSHA256: state.SpecReviews[t.SpecReviewID].ManifestSHA256}
	require(b.Change(0, "drill_review", func(x *book.Tx) error {
		x.Put(t)
		run := func(id, role, provider, family, model, verdict string) {
			x.Put(book.Run{ID: id, Task: t.ID, SHA: t.SHA, AttemptID: p.AttemptID, ManifestSHA256: p.ManifestSHA256,
				Start: x.At, End: x.At, Status: "ok", Role: role, Provider: provider, Family: family, Model: model, Verdict: verdict})
		}
		run(p.Worker, "worker", "agy", "google", "gemini-4-neon", "DONE")
		run(p.L1, "check", "local", "", "go", "DONE")
		x.Put(book.Check{ID: p.L1, Run: p.L1, SHA: p.SHA, Passed: 1, Path: entry})
		run(p.L2, "critic", "codex", "openai", "gpt-6.3-astra", "APPROVE")
		run(p.L2Spec, "spec_critic", "agy", "anthropic", "claude-opus-5.5", "APPROVE")
		return x.Ask(t, "release_confirm", "Disposable release only", false)
	}) == nil && release.Green(view(b), p), "GREEN")
	return p
}

func (s *site) confirm(input *bufio.Reader, p book.Proof) {
	fmt.Fprintln(os.Stderr, "approve", p.Task, p.SHA, s.plan.ManifestSHA256)
	line, err := input.ReadSlice('\n')
	require(err == nil && string(line) == s.plan.ManifestSHA256+"\n", "APPROVAL")
	require(must(s.Plan(p.SHA)) == s.plan && s.fence() == nil && absent(dir+"/restore.json") && remoteAt(p.Main), "PREFLIGHT")
	require(s.journal.Change(0, "drill_consent", func(x *book.Tx) error {
		for id, q := range x.Questions {
			if q.Task != p.Task || q.Kind != "release_confirm" || q.Status != "open" {
				continue
			}
			if err := x.Answer(id, p.SHA, 0, "Disposable manifest "+s.plan.ManifestSHA256, false); err != nil {
				return err
			}
			t := x.Tasks[p.Task]
			t.Status = "releasing"
			x.Put(t)
			x.Put(book.Lease{ID: t.ID, Token: rand.Text(), Project: project, Branch: t.Branch, Until: x.At + time.Minute.Milliseconds()})
			return nil
		}
		return book.ErrDenied
	}) == nil, "CONSENT")
}

func drill(scenario string) {
	require((scenario == "recovery" || scenario == "repeat") && len(must(os.ReadDir("/drill"))) == 0, "DISPOSABLE_ONLY")
	for _, role := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		require(os.Setenv(role+"_NAME", "Drill") == nil && os.Setenv(role+"_EMAIL", "drill@localhost") == nil, "IDENTITY")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	for _, path := range []string{repo, bare, "/drill/installed", "/drill/private", "/drill/sends"} {
		require(os.Mkdir(path, 0700) == nil, "NEW_ONLY")
	}
	git(repo, "init", "--template=", "-b", "main")
	create(repo+"/"+entry, []byte(baseline), 0600)
	git(repo, "add", entry)
	git(repo, "commit", "-m", "Disposable baseline")
	base := git(repo, "rev-parse", "HEAD")
	git(bare, "init", "--template=", "--bare", "-b", "main")
	for _, key := range []string{"receive.denyNonFastForwards", "receive.denyDeletes", "core.logAllRefUpdates"} {
		git(bare, "config", key, "true")
	}
	sealed := pins{bare + "/config": sum(read(bare + "/config")), repo + "/.git/config": sum(read(repo + "/.git/config"))}
	command(ctx, "/usr/bin/git", "-c", "core.hooksPath=/dev/null", "push", "--no-follow-tags", "--recurse-submodules=no", bare, base+":"+ref)
	create(primary, []byte(baseline), 0600)
	create(revision, []byte(base+"\n"), 0600)
	require(absent(db), "NEW_BOOK_ONLY")
	b := must(book.Open(db))
	seed(b, base)
	input := bufio.NewReaderSize(os.Stdin, 128)
	publish := func(task book.Task, body string) *site {
		p := prepare(b, task, base, body)
		site := stage(b, p, body, sealed)
		site.confirm(input, p)
		site.publish(ctx, p)
		return site
	}
	root := publish(view(b).Tasks["T01"], entry+" v2 unavailable\n")
	state := view(b)
	first, child := state.Proofs["P1"], state.Tasks["T02"]
	r := first.RollbackCommit
	last := state.LastReleaseStep(project)
	parent, ok := release.PendingRecovery(state, child)
	require(ok && parent == first && len(state.Proofs) == 1 && len(state.Tasks) == 2 && first.Failed == book.ReleaseSmoke &&
		first.Rollback == base && !release.Verified(state, first) && last.StateName() == "restored" && child.SHA == r &&
		child.PinnedMain == r && last.TargetManifestSHA256 == root.plan.ManifestSHA256 && exactHead(repo, r) && remoteAt(r) &&
		inverse(bare, base, first.SHA, r) && string(read(primary)) == baseline && string(read(revision)) == base+"\n", "RESTORATION")
	permit := read(dir + "/restore.json")
	var receipt object
	require(strict.Decode(permit, &receipt) == nil && maps.Equal(receipt, object{"manifest": root.plan.ManifestSHA256,
		"key": last.StageKey(book.ReleaseRestore), "commit": r, "tree_equal": true}), "PERMIT")
	require(unix.Renameat2(unix.AT_FDCWD, dir, unix.AT_FDCWD, archive, unix.RENAME_NOREPLACE) == nil, "ARCHIVE")
	sealed[archive+"/binding.json"] = sum(root.binding)
	sealed[archive+"/site.json"] = sum(root.manifest)
	sealed[archive+"/restore.json"] = sum(permit)
	body := entry + " v3 available\n"
	if scenario == "repeat" {
		body = entry + " v3 unavailable\n"
	}
	repair := publish(child, body)
	b.Close()
	verified := must(book.Verify(db))
	state = verified.State
	final, child := state.Proofs["P2"], state.Tasks[child.ID]
	_, pending := release.PendingRecovery(state, child)
	require(repair.fence() == nil && must(repair.Plan(final.SHA)) == repair.plan, "EVIDENCE_DRIFT")
	// Two accepted records, two five-stage attempts and five compensation
	// stages, each with a distinct intent and result. No extra stage slots.
	require(!pending && len(state.Tasks) == 2 && len(state.Proofs) == 2 && len(state.ReleaseSteps) == 2+2*(5+5+5) && len(state.Decisions) == 3 &&
		state.Proofs[first.ID] == first && release.Green(state, first) && release.Green(state, final) && final.Task == child.ID &&
		final.Base == base && final.Main == r && final.Rollback == "" && final.RollbackCommit == "" && final.Deploy == final.SHA &&
		git(bare, "rev-parse", final.SHA+"^") == r && remoteAt(final.SHA) && runtime.Clean(repo, final.SHA) &&
		len(must(os.ReadDir("/drill/sends"))) == 3 && git(bare, "reflog", "show", "--format=%H", ref) == strings.Join([]string{final.SHA, r, first.SHA, base}, "\n") &&
		absent(dir+"/restore.json") && string(read(primary)) == body && string(read(revision)) == final.SHA+"\n", "FINAL_CHAIN")
	stop := ""
	for _, q := range state.Questions {
		if q.Kind == "red_stop" {
			require(stop == "" && q.Task == child.ID && q.SHA == final.SHA && q.Status == "open", "RED_STOP")
			stop = q.ID
		}
	}
	if scenario == "repeat" {
		require(stop != "" && child.Status == "waiting_owner" && final.Failed == book.ReleaseSmoke && !release.Verified(state, final), "NOT_FROZEN")
	} else {
		require(stop == "" && child.Status == "done" && release.Verified(state, final), "NOT_VERIFIED")
	}
	var cli book.VerifyResult
	raw := command(ctx, "/dfc", "book", "verify", "--book", db, "--json")
	require(json.Unmarshal(raw, &cli) == nil && cli.OK && cli.Proofs == 2 && cli.GreenProofs == 2 && cli.Seq == verified.Seq &&
		cli.HeadSHA256 == verified.HeadSHA256 && cli.StateSHA256 == verified.StateSHA256 && repair.fence() == nil, "BOOK_VERIFY")
	out := encode(pins{"scenario": scenario, "B": base, "S": first.SHA, "R": r, "root_proof": first.ID, "child_id": child.ID,
		"child_proof": final.ID, "child_sha": final.SHA, "red_stop_id": stop, "failure_sha256": first.FailureDigest,
		"child_failure_sha256": final.FailureDigest, "head_sha256": cli.HeadSHA256, "manifest_sha256": root.plan.ManifestSHA256,
		"child_manifest_sha256": repair.plan.ManifestSHA256, "permit_sha256": sum(permit), "probe_sha256": last.EvidenceSHA256,
		"controller_sha256": sum(must(os.ReadFile("/dfc"))), "hook_sha256": sum(must(os.ReadFile("/release-hook")))})
	create("/drill/receipt.new", append(out, '\n'), 0600)
	require(unix.Renameat2(unix.AT_FDCWD, "/drill/receipt.new", unix.AT_FDCWD, "/drill/receipt.json", unix.RENAME_NOREPLACE) == nil, "RECEIPT")
	fmt.Println(string(out))
}

func main() {
	unix.Umask(0077)
	switch os.Args[0] {
	case "observe", "checks", action:
		adapter(os.Args[0], os.Args[1:])
	case "/driver":
		require(len(os.Args) == 2 && must(os.Executable()) == "/driver" && must(os.Hostname()) == "drill" && must(os.Getwd()) == "/drill", "ISOLATION")
		drill(os.Args[1])
	default:
		require(false, "ENTRY")
	}
}
GO
# A virtual package keeps internal imports inside df3 without writing to Git.
printf '{"Replace":{"ops/cutover/drill/main.go":"%s/drill.go"}}\n' "$stage" > "$stage/overlay.json"
build driver -overlay="$stage/overlay.json" ./ops/cutover/drill
/usr/bin/timeout --foreground --kill-after=5s 600s /usr/bin/bwrap \
    --die-with-parent --new-session --unshare-user --unshare-net --unshare-ipc --unshare-pid --unshare-uts --hostname drill \
    --cap-drop ALL --clearenv --setenv PATH /usr/bin:/bin --setenv HOME /drill/service --setenv GOMAXPROCS 2 \
    --ro-bind /usr/bin /usr/bin --ro-bind /usr/lib /usr/lib --ro-bind /usr/lib64 /usr/lib64 \
    --symlink usr/bin /bin --symlink usr/lib /lib --symlink usr/lib64 /lib64 --dev /dev --proc /proc --tmpfs /tmp \
    --ro-bind "$stage/passwd" /etc/passwd --ro-bind "$stage/transport" /usr/lib/git-core/git-remote-http \
    --ro-bind "$stage/pack" /pack --ro-bind "$stage/dfc" /dfc --ro-bind "$stage/release-hook" /release-hook \
    --ro-bind "$stage/driver" /driver --bind-fd 3 /drill --chdir /drill /driver "$3"
