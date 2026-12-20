package runtime

import (
	"crypto/sha256"
	"df3/internal/strict"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoScratch(t *testing.T) {
	for _, j := range []Job{{Role: "worker", Args: []string{"go"}}, {Role: "check"}, {Role: "check", Args: []string{"node"}}, {Role: "check", Args: []string{"playwright"}}} {
		if checkScratch(j) != nil {
			t.Fatal("executable tmpfs granted")
		}
	}
	if got := strings.Join(checkScratch(Job{Role: "check", Args: []string{"go", "test"}}), " "); got != "--tmpfs /run/df3-go:rw,nosuid,nodev,exec,size=2048m -e GOTMPDIR=/run/df3-go" {
		t.Fatal(got)
	}
}
func TestDriverBoundaries(t *testing.T) {
	for _, raw := range []string{`{"Verdict":"DONE","verdict":"APPROVE"}`, `{"Verdict":"DONE"} {}`, `{"Steps":[{"Model":{"Family":"google","FAMILY":"openai"}}]}`, `{"choices":[{"message":{"content":"a","content":"b"}}]}`} {
		var r Result
		if strict.Decode([]byte(raw), &r) == nil {
			t.Fatal("ambiguous driver data")
		}
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if e := os.Symlink(t.TempDir(), filepath.Join(dir, "link")); e != nil {
		t.Fatal(e)
	}
	if _, e := source(Job{Scope: []string{"link/module"}}); e == nil {
		t.Fatal("symlink parent")
	}
}
func TestCommittedScope(t *testing.T) {
	d, base := repo(t)
	if e := os.WriteFile(filepath.Join(d, "module"), []byte("data"), 0600); e != nil {
		t.Fatal(e)
	}
	git := func(a ...string) string {
		v, e := Git(d, a...)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	git("add", "module")
	git("commit", "-m", "module")
	sha := git("rev-parse", "HEAD")
	if WithinScope(d, base, sha, []string{"other"}) || !WithinScope(d, base, sha, []string{"module"}) {
		t.Fatal("fence")
	}
	git("mv", "module", "renamed")
	git("commit", "-m", "rename")
	if !Hygiene(d, sha, git("rev-parse", "HEAD")) || WithinScope(d, sha, git("rev-parse", "HEAD"), []string{"module"}) {
		t.Fatal("a rename must cover both sides of the fence")
	}
	if ModelsAllowed(strings.Join([]string{"claude", "sonnet", "unapproved"}, "-")) {
		t.Fatal("retired")
	}
}

func TestScopesDisjoint(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"src/", "src/b", false}, {"src/a/", "src/b/", true},
		{"src/a", "src/a", false}, {"src/a/", "src/a/", false},
		{"src/a", "src/a/", false}, {"src/a", "src/a/b", false},
		{"src/a", "src/a/b/", false}, {"src/a/", "src/ab", true},
	} {
		a, b := []string{"first", tc.a}, []string{"second", tc.b}
		if ScopesDisjoint(a, b) != tc.want || ScopesDisjoint(b, a) != tc.want {
			t.Errorf("disjoint(%q, %q) in both directions should be %v", tc.a, tc.b, tc.want)
		}
	}
	good := []string{"other/"}
	for _, bad := range []string{"", ".", "./", "./src", "../src", "/src", "src//", "a//b", "a/../b", "a\\b", "a\nb", "a\tb", "a\rb", ".git/config"} {
		scope := []string{"src/", bad}
		if ScopesDisjoint(scope, good) || ScopesDisjoint(good, scope) || PathsDisjointFromScope(nil, scope) {
			t.Errorf("accepted invalid scope %q", bad)
		}
	}
	if ScopesDisjoint(nil, good) || ScopesDisjoint(good, nil) || PathsDisjointFromScope(nil, nil) || !PathsDisjointFromScope(nil, good) {
		t.Error("only the actual delta may be empty")
	}
	for _, path := range []string{"other", "other/file", "invalid/", "../invalid", ".git/config", ""} {
		if PathsDisjointFromScope([]string{"first", path}, good) {
			t.Errorf("accepted colliding or invalid path %q", path)
		}
	}
}

func TestDisjointRawDiffFraming(t *testing.T) {
	const header = ":100644 100644 abc1234 abc5678 M\x00"
	const record = header + "src/a\x00"
	scope := []string{"src/b"}
	if !disjointRawDiff(record, scope) {
		t.Fatal("rejected valid change")
	}
	for _, tail := range []string{
		"\x00", header, header + "src/c", header + "\x00", header + "src/b\x00",
		"invalid\x00src/c\x00", ":000000 100644 0000000 abc5678 M\x00src/c\x00",
		":100644 100644 abc1234 abc5678 R100\x00a\x00b\x00",
	} {
		if disjointRawDiff(record+tail, scope) {
			t.Errorf("accepted malformed or overlapping tail %q", tail)
		}
	}
}

func boundaryGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := Git(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func commitDelta(t *testing.T, dir, name, data string) string {
	t.Helper()
	file := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	boundaryGit(t, dir, "add", "--", name)
	boundaryGit(t, dir, "commit", "-m", "change "+name)
	return boundaryGit(t, dir, "rev-parse", "HEAD")
}

func TestDisjointBaseAdvance(t *testing.T) {
	_, j, main, gitDir, base := makeLinkedWorktreeJob(t, "df/disjoint")
	j.Scope = []string{"src/b"}
	candidate := commitDelta(t, j.Tree, "src/b", "worker\n")
	boundaryGit(t, main, "mv", "unit.cjs", "moved.cjs")
	advanced := commitDelta(t, main, "src/a", "sibling\n")
	if !DisjointBaseAdvance("", main, base, base, j.Scope) || !DisjointBaseAdvance(gitDir, j.Tree, base, advanced, j.Scope) {
		t.Fatal("unchanged or disjoint main rejected")
	}
	for _, scope := range [][]string{nil, {"../invalid"}, {"unit.cjs"}, {"moved.cjs"}, {"src/"}, {"src"}, {"src/a/child"}} {
		if DisjointBaseAdvance("", main, base, advanced, scope) {
			t.Errorf("accepted scope %v despite invalid entry, rename or file/directory collision", scope)
		}
	}
	if DisjointBaseAdvance("", main, advanced, base, j.Scope) || DisjointBaseAdvance("", main, candidate, advanced, []string{"unrelated"}) {
		t.Fatal("rewound or divergent branch accepted")
	}
	if DisjointBaseAdvance("", main, "HEAD", "HEAD", j.Scope) || DisjointBaseAdvance("", main, base, base, nil) || DisjointBaseAdvance("", main, base, base, []string{"./bad"}) {
		t.Fatal("equal revisions bypassed input validation")
	}
	boundaryGit(t, main, "commit", "--allow-empty", "-m", "empty delta")
	if !DisjointBaseAdvance("", main, advanced, boundaryGit(t, main, "rev-parse", "HEAD"), j.Scope) {
		t.Fatal("empty delta should be disjoint")
	}
}

func TestIgnoredSubmoduleAdvance(t *testing.T) {
	module, first := repo(t)
	second := commitDelta(t, module, "file", "updated\n")
	dir, _ := repo(t)
	commitGitlink := func(target string) string {
		t.Helper()
		boundaryGit(t, dir, "update-index", "--add", "--cacheinfo", "160000", target, "module")
		boundaryGit(t, dir, "commit", "-m", "pin module")
		return boundaryGit(t, dir, "rev-parse", "HEAD")
	}
	base := commitGitlink(first)
	advanced := commitGitlink(second)
	boundaryGit(t, dir, "config", "diff.ignoreSubmodules", "all")

	if DisjointBaseAdvance("", dir, base, advanced, []string{"unrelated"}) {
		t.Error("accepted a hidden gitlink advance as disjoint")
	}
	before, err := DiffDigest(dir, base, base)
	if err != nil {
		t.Fatal(err)
	}
	if after, err := DiffDigest(dir, base, advanced); err != nil || after == before {
		t.Fatalf("gitlink advance did not change digest: %q, %v", after, err)
	}
}

func TestCheckHeadRequiresExplicitDisjointEligibility(t *testing.T) {
	_, j, main, gitDir, base := makeLinkedWorktreeJob(t, "df/worker")
	j.Scope = []string{"src/b"}
	candidate := commitDelta(t, j.Tree, "src/b", "worker\n")
	boundaryGit(t, main, "branch", "earlier", base)
	advanced := commitDelta(t, main, "src/a", "sibling\n")
	assertMoved := func(job Job) {
		t.Helper()
		if _, err := job.checkHeadPinned(candidate, false, gitDir); err == nil || !strings.HasPrefix(err.Error(), "BASE_MOVED") {
			t.Fatalf("expected BASE_MOVED, got %v", err)
		}
	}
	assertMoved(j) // Project scope alone is insufficient.
	j.DisjointRebaseEligible = true
	if warning, err := j.checkHeadPinned(candidate, false, gitDir); err != nil || warning != "" {
		t.Fatalf("worker rejected on disjoint advance: %s %v", warning, err)
	}
	j.ReadOnly, j.Role, j.SHA = true, "critic", candidate
	if _, err := j.CheckHead(candidate); err != nil {
		t.Fatalf("review rejected on disjoint advance: %v", err)
	}
	for _, scope := range [][]string{nil, {"./invalid"}, {"src/a"}, {"src/"}} {
		bad := j
		bad.Scope = scope
		assertMoved(bad)
	}
	j.BaseBranch, j.Main = "earlier", advanced
	assertMoved(j)
	j.BaseBranch = "missing"
	assertMoved(j)
	if !Clean(j.Tree, candidate) || !Clean(main, advanced) {
		t.Fatal("receipt validation mutated a checkout")
	}
}

func TestDiffDigest(t *testing.T) {
	dir, base := repo(t)
	const data = "binary\x00content\n"
	sha := commitDelta(t, dir, "payload", data)
	raw, err := gitOutput(gitCommand(t.Context(), dir, "diff", "--binary", "--no-ext-diff", "--no-textconv", base, sha))
	if err != nil || len(raw) == 0 {
		t.Fatal("could not read reference patch", err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(raw))
	for range 2 {
		if got, err := DiffDigest(dir, base, sha); err != nil || got != want {
			t.Fatalf("digest = %q, %v; want %q", got, err, want)
		}
	}
	boundaryGit(t, dir, "switch", "-c", "sibling", base)
	advanced := commitDelta(t, dir, "sibling", "unrelated\n")
	replayed := commitDelta(t, dir, "payload", data)
	if got, err := DiffDigest(dir, advanced, replayed); err != nil || got != want {
		t.Fatalf("same binary patch on new base: %q, %v", got, err)
	}
	if got, err := DiffDigest(dir, base, replayed); err != nil || got == want {
		t.Fatalf("different delta did not change digest: %q, %v", got, err)
	}
	for _, pair := range [][2]string{{"HEAD", sha}, {base, "HEAD"}, {base, strings.Repeat("0", 40)}} {
		if got, err := DiffDigest(dir, pair[0], pair[1]); err == nil || got != "" {
			t.Error("unresolved or unpinned revision returned a digest")
		}
	}
}

func TestSandboxToolsMountArgs(t *testing.T) {
	d, sha := repo(t)
	toolsDir := t.TempDir()
	for _, sub := range []string{"bin", "go/bin", "node/bin", "gomodcache", "python"} {
		if err := os.MkdirAll(filepath.Join(toolsDir, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	tk := ticket{
		Tools: toolsDir,
		Job: Job{
			ID:       "chk1",
			Role:     "check",
			Tree:     d,
			SHA:      sha,
			ReadOnly: true,
			Seat:     pool[0],
			Args:     []string{"command", "go version && node --version && pytest --version"},
		},
	}
	cmd, err := sandbox(t.Context(), tk)
	if err != nil {
		t.Fatalf("sandbox with tools failed: %v", err)
	}
	joined := strings.Join(cmd.Args, " ")
	for _, want := range []string{
		"--ro-bind " + toolsDir + " /tools",
		"/tools/bin:/tools/go/bin:/tools/node/bin:/usr/local/bin:/usr/bin:/bin",
		"--setenv GOROOT /tools/go",
		"--setenv GOMODCACHE /tools/gomodcache",
		"--setenv PYTHONPATH /tools/python",
		"--setenv GOTMPDIR /tmp/go-tmp",
		"--setenv GOCACHE /tmp/go-cache",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("bwrap args missing %q:\n%s", want, joined)
		}
	}
	// Missing tools dir must fail closed.
	tk.Tools = filepath.Join(toolsDir, "missing")
	if _, err := sandbox(t.Context(), tk); err == nil {
		t.Fatal("sandbox accepted nonexistent tools dir")
	}
}
