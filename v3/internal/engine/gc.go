package engine

import (
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const WorktreeGCInterval = 10 * time.Minute

type registeredWorktree struct {
	head, branch string
	bare, locked bool
}

func worktreeRegistry(repo string) (map[string]registeredWorktree, string, error) {
	list, err := runtime.Git(repo, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, "", err
	}
	raw, err := runtime.Git(repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, "", err
	}
	common, err := filepath.EvalSymlinks(raw)
	if err != nil || !filepath.IsAbs(common) {
		return nil, "", fault.New("GIT_WORKTREE", "Cannot resolve the common Git directory")
	}
	registry := make(map[string]registeredWorktree)
	for record := range strings.SplitSeq(strings.TrimSuffix(list, "\n"), "\n\n") {
		first, fields, _ := strings.Cut(record, "\n")
		path, ok := strings.CutPrefix(first, "worktree ")
		if _, duplicate := registry[path]; !ok || !filepath.IsAbs(path) || duplicate {
			return nil, "", fault.New("GIT_WORKTREE", "Invalid or ambiguous worktree registration")
		}
		var w registeredWorktree
		for line := range strings.SplitSeq(fields, "\n") {
			key, value, _ := strings.Cut(line, " ")
			switch key {
			case "HEAD":
				w.head = value
			case "branch":
				w.branch = value
			case "bare":
				w.bare = true
			case "locked":
				w.locked = true
			}
		}
		registry[path] = w
	}
	return registry, common, nil
}

// Git stores both ends of a linked checkout as path files. Resolve relative
// paths from the file's parent without collapsing symlink/.. before traversal.
func gitPointer(file, prefix string) string {
	st, err := os.Lstat(file)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 4096 {
		return ""
	}
	data, err := os.ReadFile(file)
	path, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), prefix)
	if err != nil || !ok || path == "" || strings.ContainsAny(path, "\r\n\x00") {
		return ""
	}
	if !filepath.IsAbs(path) {
		path = filepath.Dir(file) + string(filepath.Separator) + path
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	return real
}

func ownsWorktree(dir, common string) bool {
	dotGit := filepath.Join(dir, ".git")
	gd := gitPointer(dotGit, "gitdir: ")
	return filepath.Dir(gd) == filepath.Join(common, "worktrees") &&
		gitPointer(filepath.Join(gd, "gitdir"), "") == dotGit &&
		gitPointer(filepath.Join(gd, "commondir"), "") == common
}

// PruneWorktrees removes only positively identified, disposable task checkouts.
// Registration and removal share a lock; Git retains the branches and reviewed refs.
func (e *Engine) PruneWorktrees(s book.State) (int, error) {
	e.register.Lock()
	defer e.register.Unlock()

	registry, common, err := worktreeRegistry(e.Repo)
	if err != nil {
		return 0, err
	}
	root, repo := filepath.Clean(e.Root), filepath.Clean(e.Repo)
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	open := make(map[string]bool)
	for _, q := range s.Questions {
		if q.Status == "open" {
			open[q.Task] = true
		}
	}
	removed := 0
	var failures []error
	for _, entry := range entries {
		id := entry.Name()
		t, ok := s.Tasks[id]
		if !ok || t.ID != id || t.Project != e.Project || t.Worktree == "" ||
			(t.Status != "done" && t.Status != "stopped") || s.Leases[id].Token != "" || open[id] {
			continue
		}
		dir := filepath.Clean(t.Worktree)
		if dir != filepath.Join(root, id) || filepath.Dir(dir) != root || dir == repo {
			continue
		}
		w, registered := registry[dir]
		if !registered || w.bare || w.locked || w.head != t.SHA || w.branch == "" ||
			(t.Branch != "" && w.branch != "refs/heads/"+t.Branch) {
			continue
		}
		st, err := os.Lstat(dir)
		if err != nil || !st.IsDir() || !ownsWorktree(dir, common) {
			continue
		}
		// Ordinary clean status and even non-forced removal overlook ignored files.
		status, err := runtime.Git(dir, "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching")
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if status != "" || !runtime.Clean(dir, t.SHA) {
			continue
		}
		if _, err := runtime.Git(e.Repo, "worktree", "remove", dir); err != nil {
			failures = append(failures, err)
			continue
		}
		removed++
	}
	if removed > 0 {
		if _, err := runtime.Git(e.Repo, "worktree", "prune"); err != nil {
			failures = append(failures, err)
		}
		if e.B != nil {
			_ = e.B.Change(0, "worktree_gc", func(x *book.Tx) error {
				x.Put(book.Signal{ID: "worktree_gc:" + e.Project, Kind: "worktree_gc", Ref: fmt.Sprintf("removed=%d", removed), At: x.At})
				return nil
			})
		}
	}
	return removed, errors.Join(failures...)
}
