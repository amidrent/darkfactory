package runtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/fault"
	"encoding/hex"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var objectID = regexp.MustCompile("^[0-9a-f]{40}$")

// The added-line marker is not a country code. Review packets must still
// scan removed lines and context, since the reviewer receives both.
func SensitiveDiff(diff string) bool {
	for line := range strings.Lines(diff) {
		if book.Sensitive(strings.TrimPrefix(line, "+")) {
			return true
		}
	}
	return false
}

func validPath(name string) bool {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name || !book.Clean(name) || strings.ContainsAny(name, "\r\n\t\\") {
		return false
	}
	for _, p := range strings.Split(strings.ToLower(name), "/") {
		if p == ".git" || p == ".ssh" || p == ".env" || strings.HasPrefix(p, ".env.") && p != ".env.example" || p == ".netrc" {
			return false
		}
	}
	return true
}

func validScopeEntry(s string) bool {
	return s != "" && s != "." && !strings.HasPrefix(s, "./") && !strings.Contains(s, "//") &&
		validPath(strings.TrimSuffix(s, "/"))
}

func validScope(scope []string) bool {
	for _, s := range scope {
		if !validScopeEntry(s) {
			return false
		}
	}
	return len(scope) > 0
}

// A file and a directory occupying the same path cannot coexist in a Git tree.
func scopeEntriesOverlap(a, b string) bool {
	a, b = strings.TrimSuffix(a, "/"), strings.TrimSuffix(b, "/")
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func disjointEntries(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if scopeEntriesOverlap(x, y) {
				return false
			}
		}
	}
	return true
}

// ScopesDisjoint requires two explicit, valid declarations, not just disjoint edits.
func ScopesDisjoint(scopeA, scopeB []string) bool {
	return validScope(scopeA) && validScope(scopeB) && disjointEntries(scopeA, scopeB)
}

// PathsDisjointFromScope allows an empty delta but never an empty scope.
func PathsDisjointFromScope(changed, scope []string) bool {
	for _, name := range changed {
		if !validPath(name) {
			return false
		}
	}
	return validScope(scope) && disjointEntries(changed, scope)
}

// With --no-renames each ordinary file change has one header and one path.
// Git can abbreviate the object IDs, but not the modes or status.
var rawChangeHeader = regexp.MustCompile(`^:(000000|100644|100755) (000000|100644|100755) [0-9a-f]{4,40} [0-9a-f]{4,40} ([AMD])$`)

func disjointRawDiff(raw string, scope []string) bool {
	var changed []string
	for raw != "" {
		header, rest, ok := strings.Cut(raw, "\x00")
		if !ok {
			return false
		}
		fields := rawChangeHeader.FindStringSubmatch(header)
		if fields == nil || (fields[1] == "000000") != (fields[3] == "A") || (fields[2] == "000000") != (fields[3] == "D") {
			return false
		}
		name, rest, ok := strings.Cut(rest, "\x00")
		if !ok {
			return false
		}
		changed = append(changed, name)
		raw = rest
	}
	return PathsDisjointFromScope(changed, scope)
}

// DisjointBaseAdvance only permits a forward move with a proven disjoint delta.
func DisjointBaseAdvance(gitDir, tree, oldMain, curMain string, scope []string) bool {
	if !objectID.MatchString(oldMain) || !objectID.MatchString(curMain) || !validScope(scope) {
		return false
	}
	if oldMain == curMain {
		return true
	}
	if _, err := gitOrPinned(gitDir, tree, "merge-base", "--is-ancestor", oldMain, curMain); err != nil {
		return false
	}
	raw, err := gitOrPinned(gitDir, tree, "diff", "--raw", "-z", "--no-renames", "--ignore-submodules=none", oldMain, curMain)
	return err == nil && disjointRawDiff(raw, scope)
}

// DiffDigest hashes the exact binary patch, including its final newline, without
// collecting the patch in memory or letting Git invoke external diff helpers.
func DiffDigest(tree, base, sha string) (string, error) {
	if !objectID.MatchString(base) || !objectID.MatchString(sha) {
		return "", fault.New("INVALID_BASE", "Pin valid base and candidate commits")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := []string{"diff", "--binary", "--no-ext-diff", "--no-textconv", "--no-renames", "--ignore-submodules=none", base, sha}
	cmd := gitCommand(ctx, tree, args...)
	digest := sha256.New()
	cmd.Stdout = digest
	err := startGit(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	if err != nil {
		return "", gitFaultForArgs(args, err)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// Scan added lines, including commits later reverted. Deleting a previously
// unsafe line is allowed. Neither a diff nor a repository is buffered here.
func Inspect(tree, base, sha string) error {
	return inspectPinned("", tree, base, sha)
}

func inspectPinned(gitDir, tree, base, sha string) error {
	if !objectID.MatchString(base) || !objectID.MatchString(sha) || !CleanPinned(gitDir, tree, sha) {
		return fault.New("DIRTY_TREE", "Commit intended changes, move scratch files outside the worktree and supply git rev-parse HEAD")
	}
	if !WithinScopePinned(gitDir, tree, base, sha, nil) {
		return fault.New("UNSAFE_PATH", "Remove special files, symlinks or private paths from the delta")
	}
	if base == sha {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	span := base + ".." + sha
	if err := scanMessagesPinned(ctx, gitDir, tree, span); err != nil {
		return err
	}
	// Diff output is a distinct stream. Never infer message boundaries
	// from arbitrary text such as a header-looking line in a commit.
	cmd := gitCmdOrPinned(ctx, gitDir, tree, "log", "--format=", "--no-color", "--no-show-signature",
		"--no-ext-diff", "--no-textconv", "--no-renames", "--diff-merges=first-parent",
		"--output-indicator-new=+", "-p", "-U0", span, "--")
	return scanGit(cmd, cancel, func(out *bufio.Reader) error {
		return scanLines(out, true)
	})
}

func scanGit(cmd *exec.Cmd, cancel context.CancelFunc, read func(*bufio.Reader) error) error {
	out, err := cmd.StdoutPipe()
	if err != nil || startGit(cmd) != nil {
		return fault.New("HYGIENE_GIT", "Cannot inspect the candidate history")
	}
	err = read(bufio.NewReader(out))
	if err != nil {
		cancel()
	}
	wait := cmd.Wait()
	if err != nil {
		return err
	}
	if wait != nil {
		return fault.New("HYGIENE_INCOMPLETE", "Git history scan failed or timed out")
	}
	return nil
}

// cat-file --batch returns the original object bytes. A pretty-printed
// log can silently transcode a message using local or per-commit encodings.
// Only object IDs are buffered. Check the type, length and record separator
// of every object before advancing to the next one.
func scanMessagesPinned(parent context.Context, gitDir, tree, span string) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	invalid := fault.New("HYGIENE_COMMIT", "Cannot read complete Git commit objects for the candidate range")
	ids, err := gitOutput(gitCmdOrPinned(ctx, gitDir, tree, "rev-list", span, "--"))
	if err != nil || len(ids) == 0 {
		return invalid
	}
	cmd := gitCmdOrPinned(ctx, gitDir, tree, "cat-file", "--batch")
	cmd.Stdin = bytes.NewReader(ids)
	return scanGit(cmd, cancel, func(out *bufio.Reader) error {
		for raw := range bytes.Lines(ids) {
			id := strings.TrimSuffix(string(raw), "\n")
			line, err := out.ReadString('\n')
			size, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), id+" commit ")
			n, parse := strconv.ParseInt(size, 10, 64)
			if !objectID.MatchString(id) || err != nil || !ok || parse != nil || n <= 0 {
				return invalid
			}
			obj := &io.LimitedReader{R: out, N: n}
			if err := scanLines(obj, false); err != nil {
				return err
			}
			if sep, e := out.ReadByte(); obj.N != 0 || e != nil || sep != '\n' {
				return invalid
			}
		}
		if _, err := out.ReadByte(); err != io.EOF {
			return invalid
		}
		return nil
	})
}

func scanLines(out io.Reader, patch bool) error {
	scan := bufio.NewScanner(out)
	scan.Buffer(make([]byte, 64<<10), 64<<20)
	header, unsupported := !patch, false
	for scan.Scan() {
		s := scan.Text()
		if header {
			if encoding, ok := strings.CutPrefix(s, "encoding "); ok && !strings.EqualFold(encoding, "UTF-8") && !strings.EqualFold(encoding, "UTF8") {
				unsupported = true
			}
			header = s != ""
			continue
		}
		if patch && strings.HasPrefix(s, "Binary files ") {
			return fault.New("HYGIENE_BINARY", "Move binary artifacts outside Git or enroll an audited artifact hook")
		}
		if patch {
			var added bool
			if s, added = strings.CutPrefix(s, "+"); !added {
				continue
			}
		}
		if book.Sensitive(s) {
			return fault.New("HYGIENE_PRIVATE", "Remove credentials or personal data from committed changes before submitting")
		}
		if retiredModel.MatchString(s) {
			return fault.New("HYGIENE_MODEL", "Remove references to retired model families")
		}
		if !patch && (!utf8.ValidString(s) || strings.ContainsRune(s, 0)) {
			unsupported = true
		}
	}
	if header || scan.Err() != nil {
		return fault.New("HYGIENE_INCOMPLETE", "Git history scan failed or timed out")
	}
	if unsupported {
		return fault.New("HYGIENE_ENCODING", "Use plain UTF-8 for new Git commit messages")
	}
	return nil
}

func (j Job) CheckHead(sha string) (string, error) {
	return j.checkHeadPinned(sha, false, "")
}

func (j Job) checkReceipt(r Result) (string, error) {
	return j.checkReceiptPinned(r, "")
}

func (j Job) checkReceiptPinned(r Result, gitDir string) (string, error) {
	// A rate limit acknowledges no candidate. Keep the assigned HEAD,
	// branch and base bound even if the worker left edits in progress.
	partial := r.Verdict == "LIMIT" && j.Role == "worker" && !j.ReadOnly && r.SHA == j.SHA
	return j.checkHeadPinned(r.SHA, partial, gitDir)
}

func (j Job) checkHead(sha string, partial bool) (string, error) {
	return j.checkHeadPinned(sha, partial, "")
}

func (j Job) checkHeadPinned(sha string, partial bool, gitDir string) (string, error) {
	if !objectID.MatchString(sha) || !objectID.MatchString(j.SHA) || !atHeadPinned(gitDir, j.Tree, sha) || !partial && !cleanStatusPinned(gitDir, j.Tree) {
		return "", fault.New("DIRTY_TREE", "Use git status --short, commit intended changes, remove scratch files and submit the full current HEAD")
	}
	if j.ReadOnly && sha != j.SHA {
		return "", fault.New("READ_ONLY", "Restore the original HEAD and keep a clean checkout")
	}
	if j.Branch != "" {
		ref, err := gitOrPinned(gitDir, j.Tree, "symbolic-ref", "--quiet", "HEAD")
		if err != nil || ref != "refs/heads/"+j.Branch {
			return "", fault.New("BRANCH_CHANGED", "Return to the assigned df3 task branch")
		}
	}
	if j.Main != "" && j.BaseBranch != "" {
		main, err := gitOrPinned(gitDir, j.Tree, "rev-parse", "refs/heads/"+j.BaseBranch)
		// Project scope alone must never opt an unscoped task into rebasing.
		eligible := j.DisjointRebaseEligible && len(j.Scope) > 0
		if err != nil || main != j.Main && (!eligible || !DisjointBaseAdvance(gitDir, j.Tree, j.Main, main, j.Scope)) {
			return "", fault.New("BASE_MOVED", "Base branch advanced during this run. Refresh the task before retrying")
		}
	}
	if j.ReadOnly || partial {
		return "", nil
	}
	if _, err := gitOrPinned(gitDir, j.Tree, "merge-base", "--is-ancestor", j.SHA, sha); err != nil {
		return "", err
	}
	base := j.Main
	if base == "" {
		base = j.SHA
	}
	if !objectID.MatchString(base) {
		return "", fault.New("INVALID_BASE", "Pin a valid base commit")
	}
	merged, err := gitOrPinned(gitDir, j.Tree, "merge-tree", "--write-tree", base, sha)
	if err != nil {
		return "", err
	}
	tree, err := gitOrPinned(gitDir, j.Tree, "rev-parse", sha+"^{tree}")
	if err != nil || tree != merged {
		return "", fault.New("BASE_NOT_MERGED", "Merge the assigned base, run the checks and submit again")
	}
	scopeBase := j.BaseAfterDeps
	if scopeBase == "" {
		scopeBase = j.SHA
	}
	if !objectID.MatchString(scopeBase) {
		return "", fault.New("INVALID_BASE", "Pin a valid base commit")
	}
	if scopeBase != j.SHA {
		if _, err := gitOrPinned(gitDir, j.Tree, "merge-base", "--is-ancestor", scopeBase, sha); err != nil {
			return "", err
		}
	}
	if j.FastTrack {
		if err := checkFastTrackPinned(gitDir, j.Tree, scopeBase, sha, j.UrgentIncident); err != nil {
			return "", err
		}
	}
	if err := inspectPinned(gitDir, j.Tree, base, sha); err != nil {
		return "", err
	}
	if !WithinScopePinned(gitDir, j.Tree, scopeBase, sha, j.Scope) {
		if j.ScopeMode == "warn" {
			return "SCOPE_WARNING · Edits outside the preferred paths", nil
		}
		return "", fault.New("SCOPE_STRICT", "Move out-of-scope changes out of the candidate. Run df3 context for the allowed paths")
	}
	return "", nil
}

// CheckFastTrack enforces fast-track diff boundaries on base..sha:
// at most 1 changed file, at most 20 added+deleted lines (unless urgentIncident
// is true), and zero binary, rename, copy, typechange, or mode-only changes.
func CheckFastTrack(tree, base, sha string, urgentIncident bool) error {
	return checkFastTrackPinned("", tree, base, sha, urgentIncident)
}

func checkFastTrackPinned(gitDir, tree, base, sha string, urgentIncident bool) error {
	if !objectID.MatchString(base) || !objectID.MatchString(sha) {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track requires valid base and candidate commit SHAs")
	}
	if base == sha {
		return nil
	}
	rawRename, err := gitOrPinned(gitDir, tree, "diff", "--raw", "-z", "-M", "--no-ext-diff", "--no-textconv", base, sha)
	if err != nil {
		return fault.New("FAST_TRACK_EXCEEDED", "Cannot inspect fast-track diff")
	}
	if rawRename == "" {
		return nil
	}
	if hasRenameOrTypeChange([]byte(rawRename)) {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track forbids file renames, copies, and type changes")
	}
	raw, err := gitOrPinned(gitDir, tree, "diff", "--raw", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", base, sha)
	if err != nil {
		return fault.New("FAST_TRACK_EXCEEDED", "Cannot inspect fast-track diff")
	}
	if raw == "" {
		return nil
	}
	parts := bytes.Split([]byte(raw), []byte{0})
	if len(parts) < 3 || len(parts)%2 == 0 || len(parts[len(parts)-1]) != 0 {
		return fault.New("FAST_TRACK_EXCEEDED", "Malformed fast-track diff metadata")
	}
	if (len(parts)-1)/2 > 1 {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track allows at most 1 changed file")
	}
	f := strings.Fields(string(parts[0]))
	if len(f) != 5 || !strings.HasPrefix(f[0], ":") {
		return fault.New("FAST_TRACK_EXCEEDED", "Malformed fast-track diff entry")
	}
	oldMode := strings.TrimPrefix(f[0], ":")
	newMode := f[1]
	oldBlob := f[2]
	newBlob := f[3]
	status := f[4]
	if status != "A" && status != "M" && status != "D" {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track forbids file renames, copies, and type changes")
	}
	if status == "M" && oldBlob == newBlob {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track forbids mode-only changes")
	}
	if (status == "A" || status == "M") && newMode != "100644" && newMode != "100755" {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track requires a regular file")
	}
	if status == "D" && oldMode != "100644" && oldMode != "100755" {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track requires a regular file")
	}

	numstat, err := gitOrPinned(gitDir, tree, "diff", "--numstat", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", base, sha)
	if err != nil {
		return fault.New("FAST_TRACK_EXCEEDED", "Cannot inspect fast-track line count")
	}
	nparts := bytes.Split([]byte(numstat), []byte{0})
	if len(nparts) != 2 || len(nparts[1]) != 0 {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track allows at most 1 changed file")
	}
	cols := strings.SplitN(string(nparts[0]), "\t", 3)
	if len(cols) != 3 {
		return fault.New("FAST_TRACK_EXCEEDED", "Malformed fast-track line count")
	}
	if cols[0] == "-" || cols[1] == "-" {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track forbids binary file changes")
	}
	added, errA := strconv.Atoi(cols[0])
	deleted, errD := strconv.Atoi(cols[1])
	if errA != nil || errD != nil || added < 0 || deleted < 0 {
		return fault.New("FAST_TRACK_EXCEEDED", "Malformed fast-track line count")
	}
	if status == "M" && added == 0 && deleted == 0 {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track forbids mode-only or empty modifications")
	}
	if !urgentIncident && added+deleted > 20 {
		return fault.New("FAST_TRACK_EXCEEDED", "Fast-track allows at most 20 added+deleted lines without urgent approval")
	}
	return nil
}

func hasRenameOrTypeChange(raw []byte) bool {
	parts := bytes.Split(raw, []byte{0})
	for i := 0; i < len(parts)-1; {
		f := strings.Fields(string(parts[i]))
		if len(f) != 5 || !strings.HasPrefix(f[0], ":") {
			return true
		}
		status := f[4]
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") || strings.HasPrefix(status, "T") {
			return true
		}
		i += 2
	}
	return false
}

// TrivialDocsOrConfigOnly reports whether every changed file in base..sha is a
// strictly regular non-executable (Git mode 100644) inert documentation/prose
// file eligible for optional L2 skip under the quick profile (never for
// published releases, executables, symlinks, submodules, CI, scripts, or
// executable/build configs).
func TrivialDocsOrConfigOnly(tree, base, sha string) bool {
	if !objectID.MatchString(base) || !objectID.MatchString(sha) {
		return false
	}
	if base == sha {
		return true
	}
	raw, err := Git(tree, "diff", "--raw", "-z", "--no-renames", base, sha)
	if err != nil || raw == "" {
		return false
	}
	parts := bytes.Split([]byte(raw), []byte{0})
	if len(parts) < 3 || len(parts)%2 == 0 || len(parts[len(parts)-1]) != 0 {
		return false
	}
	for i := 0; i < len(parts)-1; i += 2 {
		f := strings.Fields(string(parts[i]))
		name := string(parts[i+1])
		if len(f) != 5 || !strings.HasPrefix(f[0], ":") {
			return false
		}
		oldMode := strings.TrimPrefix(f[0], ":")
		newMode := f[1]
		status := f[4]
		// Strictly require plain regular non-executable files (100644).
		// Reject executables (100755), symlinks (120000), submodules (160000),
		// typechanges (T), and any mode transitions involving non-100644 modes.
		modeOK := (status == "A" && oldMode == "000000" && newMode == "100644") ||
			(status == "M" && oldMode == "100644" && newMode == "100644") ||
			(status == "D" && oldMode == "100644" && newMode == "000000")
		if !modeOK || !isTrivialDocOrConfigPath(name) {
			return false
		}
	}
	return true
}

func isTrivialDocOrConfigPath(name string) bool {
	if !validPath(name) {
		return false
	}
	segments := strings.Split(strings.ToLower(name), "/")
	for i, seg := range segments {
		// Reject all dotfiles and dot-directories (.github, .gitlab-ci.yml,
		// .circleci, .husky, .agents, .claude, .gemini, .vscode, .pre-commit-config.yaml, etc.).
		if seg == "" || strings.HasPrefix(seg, ".") {
			return false
		}
		if i < len(segments)-1 {
			switch seg {
			case "ops", "deploy", "systemd", "scripts", "ci", "bin", "hooks", "workflows",
				"requirements", "constraints":
				return false
			}
		}
	}
	base := segments[len(segments)-1]
	ext := strings.ToLower(filepath.Ext(base))
	stem := strings.TrimSuffix(base, ext)
	// Reject agent instruction / prompt / skill files anywhere in the tree.
	switch stem {
	case "agents", "agents.override", "agents.local",
		"claude", "claude.override", "claude.local",
		"gemini", "gemini.override", "gemini.local",
		"codex", "skill", "copilot-instructions":
		return false
	}
	// Reject dependency/build/container/CI files even if they end in .txt or have no extension.
	if base == "cmakelists.txt" ||
		ext == ".txt" && (strings.Contains(base, "requirements") || strings.Contains(base, "constraints")) ||
		strings.HasPrefix(base, "dockerfile") ||
		strings.HasPrefix(base, "makefile") ||
		strings.HasPrefix(base, "jenkinsfile") ||
		strings.HasPrefix(base, "vagrantfile") ||
		strings.HasPrefix(base, "procfile") ||
		strings.HasPrefix(base, "justfile") {
		return false
	}
	// Strict allowlist of genuinely inert extensionless prose/documentation files.
	switch base {
	case "readme", "changelog", "changes", "license", "copying", "notice", "authors", "contributing", "security", "code_of_conduct", "citation":
		return true
	}
	// Strict allowlist of genuinely inert prose/documentation extensions ONLY.
	// Arbitrary .yaml/.yml/.json/.toml/.ini/.cfg/.conf/code/script files never skip L2.
	switch ext {
	case ".md", ".markdown", ".txt", ".rst", ".adoc":
		return true
	default:
		return false
	}
}
