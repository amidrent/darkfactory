package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func gcGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runtime.Git(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func gcWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func gcBook(t *testing.T) *book.Book {
	t.Helper()
	b, err := book.Open(filepath.Join(t.TempDir(), "data", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func gcEngine(t *testing.T, b *book.Book, project string) *Engine {
	t.Helper()
	repo := t.TempDir()
	gcGit(t, repo, "init", "-b", "main")
	gcWrite(t, filepath.Join(repo, ".gitignore"), "config/\n")
	gcGit(t, repo, "add", ".gitignore")
	gcGit(t, repo, "commit", "-m", "base")
	root := filepath.Join(t.TempDir(), "work trees")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	return &Engine{B: b, Adapter: make(blocked, 1), Policy: Policy{
		Project: project, Repo: repo, Root: root, Home: t.TempDir(),
		Machine: "lab", L1Cmd: "go test ./...", Seats: []runtime.Seat{agentB}, Limits: scheduler.Limits{Slots: 1, SlotMiB: 1},
	}}
}

func gcTree(t *testing.T, e *Engine, id string) book.Task {
	t.Helper()
	task := book.Task{ID: id, Project: e.Project, Branch: "df/" + id, Worktree: filepath.Join(e.Root, id), Status: "done"}
	gcGit(t, e.Repo, "worktree", "add", "-b", task.Branch, task.Worktree, "main")
	task.SHA = gcGit(t, task.Worktree, "rev-parse", "HEAD")
	return task
}

// Snapshot the actual directory entries, including pointer files and link targets.
func gcSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			files[path] = "directory"
		case d.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			files[path] = "link:" + target
			return err
		default:
			data, err := os.ReadFile(path)
			files[path] = "file:" + string(data)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func gcWantRemoved(t *testing.T, task book.Task) {
	t.Helper()
	if _, err := os.Lstat(task.Worktree); !os.IsNotExist(err) {
		t.Fatalf("%s not reclaimed: %v", task.ID, err)
	}
}

func TestPruneWorktreesPreservesReachability(t *testing.T) {
	e := gcEngine(t, gcBook(t), "lab")
	s := book.State{Tasks: map[string]book.Task{}, Questions: map[string]book.Question{"Q": {Task: "done", Status: "answered"}}}
	for _, status := range []string{"done", "stopped"} {
		task := gcTree(t, e, status)
		task.Status = status
		gcWrite(t, filepath.Join(task.Worktree, "result"), status)
		gcGit(t, task.Worktree, "add", "result")
		gcGit(t, task.Worktree, "commit", "-m", status)
		task.SHA = gcGit(t, task.Worktree, "rev-parse", "HEAD")
		s.Tasks[task.ID] = task
	}
	// Neither reviewed object is on a branch. Only the review refs pin them.
	base := gcGit(t, e.Repo, "commit-tree", "main^{tree}", "-m", "replay base")
	reviewed := gcGit(t, e.Repo, "commit-tree", "df/done^{tree}", "-p", base, "-m", "reviewed")
	gcGit(t, e.Repo, "update-ref", "refs/df-reviewed/done/attempt-base", base)
	gcGit(t, e.Repo, "update-ref", "refs/df-reviewed/done/attempt", reviewed)
	stale := gcTree(t, e, "stale")
	if err := os.Rename(stale.Worktree, filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	refs := gcGit(t, e.Repo, "show-ref")
	if n, err := e.PruneWorktrees(s); err != nil || n != 2 {
		t.Fatalf("removed %d, err %v", n, err)
	}
	for _, task := range s.Tasks {
		gcWantRemoved(t, task)
	}
	if list := gcGit(t, e.Repo, "worktree", "list", "--porcelain"); strings.Contains(list, e.Root) {
		t.Fatal("stale registration not pruned", list)
	}
	gcGit(t, e.Repo, "gc", "--prune=now")
	if gcGit(t, e.Repo, "show-ref") != refs {
		t.Fatal("branch or review ref changed")
	}
	for _, sha := range []string{base, reviewed, s.Tasks["done"].SHA, s.Tasks["stopped"].SHA} {
		gcGit(t, e.Repo, "cat-file", "-e", sha+"^{commit}")
	}
	state, err := e.B.View(0)
	signal := state.Signals["worktree_gc:lab"]
	if err != nil || signal.Kind != "worktree_gc" || signal.Ref != "removed=2" || signal.At == 0 {
		t.Fatal(signal, err)
	}
	if n, err := e.PruneWorktrees(s); n != 0 || err != nil {
		t.Fatal("repeat GC", n, err)
	}
	if state, err = e.B.View(0); err != nil || state.Signals[signal.ID] != signal {
		t.Fatal("empty pass changed the signal", err)
	}
}

func TestPruneWorktreesRequiresTerminalOwnership(t *testing.T) {
	e := gcEngine(t, nil, "lab")
	s := book.State{
		Tasks: map[string]book.Task{}, Leases: map[string]book.Lease{"leased": {Token: "held", Until: 1}},
		Questions: map[string]book.Question{"Q": {Task: "question", Status: "open"}},
	}
	for _, status := range []string{"queued", "waiting_deps", "running", "checking", "reviewing", "arbitrating", "releasing", "merging", "rework", "paused", "waiting_question", "waiting_owner", "failed"} {
		task := gcTree(t, e, status)
		task.Status = status
		s.Tasks[task.ID] = task
	}
	for _, id := range []string{"unknown", "wrong-id", "project", "missing", "mismatch", "leased", "question", "dirty", "untracked", "diverged", "branch", "locked", "self"} {
		task := gcTree(t, e, id)
		switch id {
		case "unknown":
			continue
		case "wrong-id":
			task.ID = "another"
		case "project":
			task.Project = "other"
		case "missing":
			task.Worktree = ""
		case "mismatch":
			task.Worktree = filepath.Join(e.Root, "unknown")
		case "dirty":
			task.Status = "stopped"
			gcWrite(t, filepath.Join(task.Worktree, ".gitignore"), "changed\n")
		case "untracked":
			gcWrite(t, filepath.Join(task.Worktree, "notes"), "unsaved")
		case "diverged":
			gcGit(t, task.Worktree, "commit", "--allow-empty", "-m", "different head")
		case "branch":
			gcGit(t, task.Worktree, "switch", "-c", "different-branch")
		case "locked":
			gcGit(t, e.Repo, "worktree", "lock", task.Worktree)
		case "self":
			e.Repo = task.Worktree // The configured repo can itself be a linked worktree.
		}
		s.Tasks[id] = task
	}
	gcWantUnchanged(t, e, s)
}

func gcWantUnchanged(t *testing.T, e *Engine, s book.State) {
	t.Helper()
	before := gcSnapshot(t, e.Root)
	list := gcGit(t, e.Repo, "worktree", "list", "--porcelain")
	if n, err := e.PruneWorktrees(s); n != 0 || err != nil {
		t.Fatalf("removed %d, err %v", n, err)
	}
	if !maps.Equal(before, gcSnapshot(t, e.Root)) || gcGit(t, e.Repo, "worktree", "list", "--porcelain") != list {
		t.Fatal("GC changed protected files or registrations")
	}
}

func TestPruneWorktreesPreservesRestoredAndReplacedPaths(t *testing.T) {
	e := gcEngine(t, nil, "lab")
	s := book.State{Tasks: map[string]book.Task{}}
	for _, id := range []string{"restored", "replaced", "foreign", "symlink", "git-link"} {
		s.Tasks[id] = gcTree(t, e, id)
	}
	restored := s.Tasks["restored"].Worktree
	pointer, err := os.ReadFile(filepath.Join(restored, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	gcGit(t, e.Repo, "worktree", "remove", restored)
	gcWrite(t, filepath.Join(restored, ".git"), string(pointer))
	gcWrite(t, filepath.Join(restored, ".gitignore"), "config/\n")
	gcWrite(t, filepath.Join(restored, "added"), "restored data")
	for _, id := range []string{"replaced", "foreign", "symlink", "git-link"} {
		task := s.Tasks[id]
		path := task.Worktree
		if id == "git-link" {
			path = filepath.Join(path, ".git")
		}
		moved := filepath.Join(e.Root, "original-"+id)
		if err := os.Rename(path, moved); err != nil {
			t.Fatal(err)
		}
		switch id {
		case "replaced":
			gcWrite(t, filepath.Join(path, "unrelated"), "keep this directory")
		case "foreign":
			// Same path, branch and commit in both registries; only the pointer differs.
			other := t.TempDir()
			gcGit(t, other, "init", "--bare")
			gcWrite(t, filepath.Join(other, "objects/info/alternates"), filepath.Join(e.Repo, ".git/objects")+"\n")
			gcGit(t, other, "worktree", "add", "-b", task.Branch, path, task.SHA)
			if !runtime.Clean(path, task.SHA) {
				t.Fatal("foreign checkout must pass the ordinary cleanliness check")
			}
		default:
			if err := os.Symlink(moved, path); err != nil {
				t.Fatal(err)
			}
		}
	}
	gcWantUnchanged(t, e, s)
}

func TestPruneWorktreesInspectionErrors(t *testing.T) {
	for _, code := range []string{"GIT_WORKTREE", "GIT_FAILED"} {
		t.Run(code, func(t *testing.T) {
			e := gcEngine(t, nil, "lab")
			task := gcTree(t, e, "done")
			if code == "GIT_WORKTREE" {
				e.Repo = t.TempDir() // No registry; the actual checkout remains clean.
			} else {
				index := gcGit(t, task.Worktree, "rev-parse", "--path-format=absolute", "--git-path", "index")
				gcWrite(t, index, "invalid index")
				if _, err := runtime.Git(task.Worktree, "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching"); err == nil {
					t.Fatal("expected real Git status failure")
				}
			}
			before := gcSnapshot(t, e.Root)
			n, err := e.PruneWorktrees(book.State{Tasks: map[string]book.Task{task.ID: task}})
			var f *fault.Fault
			if n != 0 || !errors.As(err, &f) || f.Code != code || !maps.Equal(before, gcSnapshot(t, e.Root)) {
				t.Fatalf("expected %s without changes, got %d, %v", code, n, err)
			}
		})
	}
}

func TestPortfolioWorktreeGC(t *testing.T) {
	if WorktreeGCInterval != 10*time.Minute {
		t.Fatal(WorktreeGCInterval)
	}
	b := gcBook(t)
	e := gcEngine(t, b, "active")
	paused := gcEngine(t, b, "paused")
	paused.Limits.Killed = true
	broken := gcEngine(t, b, "unavailable")
	broken.Repo = t.TempDir() // A repository inspection failure must not abort either pass.
	p := Portfolio{B: b, Limits: e.Limits, Probes: map[string]Probe{"agy": {}}, Members: []Member{
		{Engine: broken, Spool: t.TempDir()}, {Engine: paused, Spool: t.TempDir()}, {Engine: e, Spool: t.TempDir()},
	}}
	startup, periodic := gcTree(t, e, "startup"), gcTree(t, e, "periodic")
	ignored, stopped := gcTree(t, e, "ignored"), gcTree(t, paused, "stopped-project")
	gcWrite(t, filepath.Join(ignored.Worktree, "config/unsaved.txt"), "uncommitted\x00bytes\n")
	if !runtime.Clean(ignored.Worktree, ignored.SHA) {
		t.Fatal("ignored data must be invisible to ordinary status")
	}
	original := gcSnapshot(t, ignored.Worktree)
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		for _, m := range p.Members {
			x.Put(book.Project{ID: m.Engine.Project, Slots: 1})
		}
		x.Put(startup)
		x.Put(ignored)
		x.Put(stopped)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- p.Run(ctx) }()
		check := func(task book.Task) {
			t.Helper()
			select {
			case err := <-done:
				t.Fatalf("portfolio exited during %s pass: %v", task.ID, err)
			default:
			}
			gcWantRemoved(t, task)
			if !maps.Equal(original, gcSnapshot(t, ignored.Worktree)) || !runtime.Clean(stopped.Worktree, stopped.SHA) {
				t.Fatalf("%s pass changed ignored files or a stopped project", task.ID)
			}
		}
		synctest.Wait()
		check(startup)
		if err := b.Change(0, "finished", func(x *book.Tx) error { x.Put(periodic); return nil }); err != nil {
			t.Fatal(err)
		}
		synctest.Sleep(WorktreeGCInterval - time.Nanosecond)
		if !runtime.Clean(periodic.Worktree, periodic.SHA) {
			t.Fatal("premature GC")
		}
		synctest.Sleep(time.Nanosecond)
		check(periodic)
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
