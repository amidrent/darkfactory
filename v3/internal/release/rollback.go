package release

import (
	"bytes"
	"context"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/runtime"
	"df3/internal/strict"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// B is an installation, R is a commit. Only the durable compensate result
// supplies R to the later stages. Neither a caller nor the hook chooses it.
type compensation struct {
	base   Target
	commit string
	scope  []string
}

// Called only by execute, immediately after BeginIntent commits. Any missing
// observation (including cancellation after a successful send) freezes the
// project. In particular a failed compensation never enters the forward loop.
func (p Pipeline) rollbackStep(parent context.Context, rb compensation) {
	op := p.effect
	v, base := op.intent, op.target.Base
	if v.Role != "release" || v.Outcome != book.ReleaseIntent || v.ID != v.StageKey(v.Stage) ||
		v.Project != p.Project || !op.target.matches(p, v.SHA) || v.TargetManifestSHA256 != op.target.ManifestSHA256 || op.result.Outcome != "" {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Minute)
	defer cancel()
	op.result = book.ReleaseEvidence{Outcome: book.ReleaseUncertain, FailureCode: "RELEASE_UNCERTAIN"}
	var outputDigest string
	defer func() { op.seal(outputDigest) }()
	before, err := p.heads(ctx, v.Expected.Local)
	op.result.Observed = before
	if err != nil || before != v.Expected {
		return
	}
	want := before
	var revert string
	switch v.Stage {
	case book.ReleaseReset:
		// The only incoming edge is this execution's successful FF followed
		// by a definitely unsent push. Never reset on a transport error alone.
		if before != (book.ReleaseHeads{Local: v.SHA, Remote: base, Deployed: base}) || !p.canMove(ctx, v.SHA, base) {
			return
		}
		want.Local = base
		_, err = runtime.Git(p.Repo, "reset", "--keep", base)
	case book.ReleaseCompensate:
		if before.Local != v.SHA || before.Remote != v.SHA || before.Deployed != base && before.Deployed != v.SHA {
			return
		}
		revert, outputDigest, err = p.reviewRevert(ctx, rb)
	case book.ReleaseRevertFF:
		if before.Local != v.SHA || before.Remote != v.SHA || !exactRevert(p.Repo, base, v.SHA, rb.commit) || !p.canMove(ctx, v.SHA, rb.commit) {
			return
		}
		want.Local = rb.commit
		_, err = runtime.Git(p.Repo, "merge", "--ff-only", "--no-overwrite-ignore", rb.commit)
	case book.ReleaseRevertPush:
		if before.Local != rb.commit || before.Remote != v.SHA || !exactRevert(p.Repo, base, v.SHA, rb.commit) {
			return
		}
		want.Remote = rb.commit
		outputDigest, err = p.sendPush(ctx)
	case book.ReleaseRestore, book.ReleaseProbe:
		if before.Local != rb.commit || before.Remote != rb.commit || rb.base.SHA != base || !exactRevert(p.Repo, base, v.SHA, rb.commit) {
			return
		}
		want.Deployed = base
		outputDigest, err = p.restoreOrProbe(ctx, rb)
	default:
		return
	}
	after, readErr := p.heads(ctx, want.Local)
	op.result.Observed = after
	if readErr != nil || after != want || ctx.Err() != nil {
		return
	}
	if err != nil {
		// A rejected mechanical check cannot have published anything. A
		// missing hook acknowledgement, on the other hand, is not a rejection.
		if v.Stage == book.ReleaseCompensate && err == book.ErrDenied {
			op.result.Outcome, op.result.FailureCode = book.ReleaseFailed, "RELEASE_COMPENSATE"
			op.result.FailureDigest = digest([]byte(op.result.FailureCode + outputDigest))
		}
		return
	}
	op.result.Outcome, op.result.FailureCode = book.ReleaseOK, ""
	op.result.RollbackCommit, op.result.TreeEqual = revert, revert != ""
}

// The integration lock is held by Execute's caller. Check the expected old
// branch tip again after all potentially blocking reads. Do not clear another
// operation's state or trust a clean status with hidden index changes.
func (p Pipeline) canMove(ctx context.Context, old, next string) bool {
	dir, err := runtime.Git(p.Repo, "rev-parse", "--absolute-git-dir")
	if err != nil || !filepath.IsAbs(dir) {
		return false
	}
	for _, name := range []string{"MERGE_HEAD", "REVERT_HEAD", "CHERRY_PICK_HEAD", "BISECT_LOG", "rebase-apply", "rebase-merge", "sequencer"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			return false
		}
	}
	files, err := runtime.Git(p.Repo, "ls-files", "-v", "-z")
	if err != nil {
		return false
	}
	for file := range strings.SplitSeq(files, "\x00") {
		if file != "" && !strings.HasPrefix(file, "H ") {
			return false
		}
	}
	if !p.effect.guard(ctx, old) || !noIgnoredCollision(p.Repo, old, next) {
		return false
	}
	head, err := runtime.Git(p.Repo, "rev-parse", "--verify", "refs/heads/"+p.Branch)
	return err == nil && head == old && ctx.Err() == nil
}

func exactRevert(repo, base, candidate, revert string) bool {
	if !SHA.MatchString(revert) || revert == base || revert == candidate {
		return false
	}
	tree, err := runtime.Git(repo, "rev-parse", base+"^{tree}")
	line, showErr := runtime.Git(repo, "show", "--no-patch", "--format=%P %T", revert, "--")
	return err == nil && showErr == nil && SHA.MatchString(tree) && line == candidate+" "+tree
}

// Use a private index, HEAD, config and worktree. Only the immutable object
// store is shared, so R is available to the fenced FF and disposable publisher
// without fetching, writing a temporary branch or touching the worker tree.
func rollbackCheckout(repo, dir, sha string) bool {
	objects, err := runtime.Git(repo, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	real, resolveErr := filepath.EvalSymlinks(objects)
	if err != nil || resolveErr != nil || !filepath.IsAbs(objects) || real != objects ||
		os.Mkdir(filepath.Join(dir, ".git"), 0700) != nil || os.Symlink(objects, filepath.Join(dir, ".git", "objects")) != nil {
		return false
	}
	if _, err := runtime.Git(dir, "init", "--template="); err != nil {
		return false
	}
	_, err = runtime.Git(dir, "checkout", "--detach", sha)
	return err == nil && runtime.Clean(dir, sha)
}

// Prove the entire first-parent chain before reverting any commit. General
// ancestry is insufficient: B might have arrived via a merge's second parent.
func (p Pipeline) replay(ctx context.Context, dir string, scope []string) (string, error) {
	op := p.effect
	sha, base := op.intent.SHA, op.target.Base
	chain, err := runtime.Git(dir, "rev-list", "--first-parent", "--parents", base+".."+sha, "--")
	if err != nil || len(scope) == 0 {
		return "", book.ErrDenied
	}
	var commits [][]string
	current := sha
	for line := range strings.SplitSeq(chain, "\n") {
		ids := strings.Fields(line)
		if len(ids) < 2 || ids[0] != current || !SHA.MatchString(ids[1]) {
			return "", book.ErrDenied
		}
		current = ids[1]
		commits = append(commits, ids)
	}
	if current != base {
		return "", book.ErrDenied
	}
	for _, ids := range commits {
		args := []string{"revert", "--no-commit"}
		if len(ids) > 2 {
			args = append(args, "-m", "1")
		}
		if !runtime.WithinScope(dir, ids[1], ids[0], scope) || !op.guard(ctx, sha) {
			return "", book.ErrDenied
		}
		if _, err := runtime.Git(dir, append(args, ids[0])...); err != nil {
			return "", book.ErrDenied
		}
	}
	tree, err := runtime.Git(dir, "write-tree")
	want, treeErr := runtime.Git(dir, "rev-parse", base+"^{tree}")
	if err != nil || treeErr != nil || !SHA.MatchString(tree) || tree != want || !op.guard(ctx, sha) {
		return "", book.ErrDenied
	}
	if _, err := runtime.Git(dir, "commit", "-m", "Revert failed release "+sha); err != nil {
		return "", book.ErrDenied
	}
	r, err := runtime.Git(dir, "rev-parse", "HEAD")
	if err != nil || !exactRevert(dir, base, sha, r) || !runtime.WithinScope(dir, sha, r, scope) || runtime.Inspect(dir, sha, r) != nil {
		return "", book.ErrDenied
	}
	return r, nil
}

// Only the service can supply rollback L1. Bind its output digest to the
// compensation intent and R without journaling private checkout paths or logs.
func (p Pipeline) reviewRevert(ctx context.Context, rb compensation) (string, string, error) {
	op := p.effect
	v := op.intent
	if p.RollbackL1 == nil {
		return "", "", book.ErrDenied
	}
	dir, err := os.MkdirTemp("", "df3-revert-*")
	if err != nil {
		return "", "", book.ErrDenied
	}
	defer os.RemoveAll(dir)
	if !rollbackCheckout(p.Repo, dir, v.SHA) {
		return "", "", book.ErrDenied
	}
	r, err := p.replay(ctx, dir, rb.scope)
	if err != nil {
		return "", "", err
	}
	inverse, err := runtime.DiffDigest(dir, v.SHA, rb.base.SHA)
	diff, diffErr := runtime.DiffDigest(dir, v.SHA, r)
	if err != nil || diffErr != nil || diff != inverse || !op.guard(ctx, v.SHA) || p.Runner.Hygiene(ctx, p.Repo, rb.base.SHA, r) != nil || !runtime.Clean(dir, r) {
		return "", "", book.ErrDenied
	}
	heads, err := p.heads(ctx, v.SHA)
	if err != nil || heads != v.Expected || !op.claimed.CompareAndSwap(false, true) {
		return "", "", ErrUncertain
	}
	raw, err := p.RollbackL1(ctx, dir, rb.base.SHA, r)
	out := digest(raw)
	if err != nil || !runtime.Clean(dir, r) || !exactRevert(p.Repo, rb.base.SHA, v.SHA, r) {
		return "", out, book.ErrDenied
	}
	return r, out, nil
}

func privateRollbackFile(st os.FileInfo, mode os.FileMode) bool {
	stat := st.Sys().(*syscall.Stat_t)
	return st.Mode() == mode && stat.Uid == uint32(os.Geteuid()) && stat.Nlink == 1
}

// Publish once, relative to a pinned private directory. RENAME_NOREPLACE
// protects even a permit that appeared during the write. On reconciliation
// accept only a private, single-link regular file with byte-identical content.
func writeRestorePermit(dir string, v book.ReleaseStep, commit string) bool {
	data, err := json.Marshal(struct {
		Manifest  string `json:"manifest"`
		Key       string `json:"key"`
		Commit    string `json:"commit"`
		TreeEqual bool   `json:"tree_equal"`
	}{v.TargetManifestSHA256, v.StageKey(book.ReleaseRestore), commit, true})
	if err != nil {
		return false
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode != unix.S_IFDIR|0700 || st.Uid != uint32(os.Geteuid()) {
		return false
	}
	const name = "restore.json"
	tmp := ".restore-" + rand.Text()
	n, err := unix.Openat(fd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return false
	}
	defer unix.Unlinkat(fd, tmp, 0)
	f := os.NewFile(uintptr(n), tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return false
	}
	if err := unix.Renameat2(fd, tmp, fd, name, unix.RENAME_NOREPLACE); err != nil && err != unix.EEXIST {
		return false
	}
	if unix.Fsync(fd) != nil {
		return false
	}
	n, err = unix.Openat(fd, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return false
	}
	permit := os.NewFile(uintptr(n), name)
	defer permit.Close()
	info, err := permit.Stat()
	if err != nil || !privateRollbackFile(info, 0600) {
		return false
	}
	got, err := io.ReadAll(io.LimitReader(permit, int64(len(data)+1)))
	return err == nil && bytes.Equal(got, data)
}

// Keep the same executable across the final Plan pin checks and exec. The
// rollback CLI carries B; its only authority for the later Git head R is the
// restore permit, never stdin or an argument supplied by the checkout.
func (p Pipeline) rollbackTool(parent context.Context, rb compensation) ([]byte, error) {
	op := p.effect
	v, sha := op.intent, rb.base.SHA
	if v.Stage != book.ReleaseRestore || sha != op.target.Base {
		return nil, book.ErrDenied
	}
	dir := filepath.Dir(op.target.AskPass)
	path := filepath.Join(dir, "rollback")
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path || !SHA.MatchString(sha) || strings.HasPrefix(path, p.Repo+"/") {
		return nil, book.ErrDenied
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, book.ErrDenied
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !privateRollbackFile(opened, 0700) {
		return nil, book.ErrDenied
	}
	heads, err := p.heads(parent, rb.commit)
	if err != nil || heads != v.Expected || heads.Remote != rb.commit || !exactRevert(p.Repo, sha, v.SHA, rb.commit) ||
		!op.guard(parent, rb.commit) || !op.claimed.CompareAndSwap(false, true) {
		return nil, book.ErrDenied
	}
	if !writeRestorePermit(dir, v, rb.commit) || !op.guard(parent, rb.commit) {
		return nil, book.ErrDenied
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(opened, current) {
		return nil, book.ErrDenied
	}
	ctx, cancel := context.WithTimeout(parent, op.target.SmokeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/proc/self/fd/3", "rollback", sha)
	cmd.Args[0], cmd.ExtraFiles = path, []*os.File{file}
	cmd.Dir, cmd.Env = dir, []string{"PATH=/usr/bin:/bin"}
	return BoundedOutput(ctx, cmd)
}

func (p Pipeline) restoreOrProbe(parent context.Context, rb compensation) (string, error) {
	op := p.effect
	v := op.intent
	base := rb.base.SHA
	var output string
	if v.Stage == book.ReleaseRestore {
		raw, err := p.rollbackTool(parent, rb)
		output = digest(raw)
		if err != nil || string(raw) != base+"\n" {
			return output, ErrUncertain
		}
	}
	ctx, cancel := context.WithTimeout(parent, rb.base.SmokeTimeout)
	defer cancel()
	if !op.guard(ctx, rb.commit) {
		return output, ErrUncertain
	}
	if v.Stage == book.ReleaseProbe {
		// Installed(smoke, Plan(B)) runs the independent baseline smoke and
		// hashes every enrolled file. heads also checks the candidate plan.
		got, err := p.Runner.Installed(ctx, book.ReleaseSmoke, rb.base)
		if err != nil || got != base || !op.guard(ctx, rb.commit) {
			return output, ErrUncertain
		}
	}
	active, err := p.Runner.Activation(ctx)
	fields, ok := strict.Object(active)
	if err != nil || !ok || len(fields) != 3 || string(fields["active_sha"]) != `"`+base+`"` ||
		string(fields["deployment_key"]) != `"`+v.StageKey(book.ReleaseRestore)+`"` ||
		string(fields["manifest_sha256"]) != `"`+v.TargetManifestSHA256+`"` || ctx.Err() != nil {
		return output, ErrUncertain
	}
	return digest(append(active, output...)), nil
}
