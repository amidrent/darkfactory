package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The selected merge survivor isn't first. Keep its whitespace and the gaps
// between logical entries byte-for-byte, even across mixed line endings.
const (
	heading  = "# Lessons\n\n> unchanged\n"
	old      = "- obsolete\n  with context"
	winner   = "- survivor  \r\n\tcontinuation"
	detail   = "- specific\n  more detail"
	rest     = "\n### Notes\n- [OWNER] stay\n- four\n- five\n- six"
	original = heading + old + "\n" + winner + "\n" + detail + "\n" + rest
	post     = heading + winner + "\n" + rest
	noOps    = `{"ops":[]}`
	topic    = "memory/build-1.md"
)

func sha(s string) string        { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
func id(i int, s string) string  { return fmt.Sprintf("E%d#%s", i, sha(s)[:6]) }
func batch(ops ...string) string { return `{"ops":[` + strings.Join(ops, ",") + `]}` }
func retire(entry string) string {
	return fmt.Sprintf(`{"op":"retire","entry":%q,"reason":"done"}`, entry)
}
func merge(first, second, selected string) string {
	return fmt.Sprintf(`{"op":"merge","entries":[%q,%q],"keep":%q}`, first, second, selected)
}
func demote(ids ...string) string {
	return `{"op":"demote","entries":["` + strings.Join(ids, `","`) + `"],"topic":"build-1"}`
}

var edits = batch(merge(id(1, old), id(2, winner), id(2, winner)), demote(id(3, detail)))

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func put(t *testing.T, path, data string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0700))
	must(t, os.WriteFile(path, []byte(data), 0600))
}

func contents(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	return string(b)
}

func absent(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected %s absent, lstat: %v", path, err)
		}
	}
}

func sibling(target, name string) string { return filepath.Join(filepath.Dir(target), name) }
func journalPath(r result) string        { return sibling(r.Target, ".tidy-tx-"+r.RunID+".json") }
func backupPath(r result) string         { return sibling(r.Target, ".tidy-backups/LESSONS."+r.RunID+".bak") }

// Include directory metadata to detect create-then-delete, and ctime to catch
// even a chmod or same-byte rewrite. Reads may legitimately change atime.
type stamp struct {
	mode         fs.FileMode
	ino, links   uint64
	mtime, ctime int64
	data         string
}

func tree(t *testing.T, root string) map[string]stamp {
	t.Helper()
	got := make(map[string]stamp)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		s := info.Sys().(*syscall.Stat_t)
		v := stamp{info.Mode(), s.Ino, s.Nlink, s.Mtim.Nano(), s.Ctim.Nano(), ""}
		switch {
		case info.Mode().IsRegular():
			v.data = contents(t, path)
		case info.Mode()&fs.ModeSymlink != 0:
			v.data, err = os.Readlink(path)
		}
		got[path] = v
		return err
	})
	must(t, err)
	return got
}

func sameTree(t *testing.T, before, after map[string]stamp) {
	t.Helper()
	for path, want := range before {
		if got, ok := after[path]; !ok || got != want {
			t.Errorf("removed or modified %s", path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Errorf("unexpected creation: %s", path)
		}
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (fn transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

type fixture struct {
	Config
	root, target string
	calls        atomic.Int32
	proposal     string
	onRequest    func(*http.Request)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{root: root, proposal: noOps}
	f.Config = Config{
		Hostname: "cloud-worker", ProjectsRoot: filepath.Join(root, "projects"),
		StateRoot: filepath.Join(root, "state"), HubRoot: filepath.Join(root, "hub"),
		HTTPClient: &http.Client{Transport: transportFunc(f.respond)},
	}
	f.target = f.project(t, "alpha")
	return f
}

func (f *fixture) project(t *testing.T, slug string) string {
	t.Helper()
	must(t, os.MkdirAll(filepath.Join(f.ProjectsRoot, slug), 0700))
	path := filepath.Join(f.StateRoot, slug, sourceName)
	put(t, path, original)
	return path
}

// Intercept the production URL without dialing it. Config.HTTPClient also
// selects the in-memory fixture key, never the operator's provider settings.
func (f *fixture) respond(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	f.calls.Add(1)
	if f.onRequest != nil {
		f.onRequest(r)
	}
	content, err := json.Marshal(f.proposal)
	if err != nil {
		return nil, err
	}
	body := `{"choices":[{"finish_reason":"stop","message":{"content":` + string(content) + `}}]}`
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

type output struct {
	code int
	body string
}

func invoke(c Config, args ...string) output {
	var buf bytes.Buffer
	code := run(c, args, &buf)
	return output{code, buf.String()}
}

func (o output) expect(t *testing.T, code int, status string) result {
	t.Helper()
	var r result
	must(t, json.Unmarshal([]byte(o.body), &r))
	if o.code != code || r.Status != status {
		t.Fatalf("exit %d: %s; want %d %s", o.code, o.body, code, status)
	}
	if strings.Contains(o.body, "fixture") || strings.Contains(o.body, "canary") {
		t.Fatal("sensitive fixture data in CLI output")
	}
	return r
}

func (f *fixture) unchanged(t *testing.T, code int, status string, args ...string) result {
	t.Helper()
	before := tree(t, f.root)
	r := invoke(f.Config, args...).expect(t, code, status)
	sameTree(t, before, tree(t, f.root))
	return r
}

func TestImportBoundary(t *testing.T) {
	// Parse even platform/build-tagged files, including aliased and blank imports.
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".go" {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			name, err := strconv.Unquote(imp.Path.Value)
			must(t, err)
			pkg, err := build.Default.Import(name, "", build.FindOnly)
			if err != nil || !pkg.Goroot || name == "df3/internal/book" || name == "df3/internal/engine" {
				t.Errorf("%s: forbidden non-stdlib import %q", path, name)
			}
		}
		return nil
	})
	must(t, err)
}

func TestHostCannotBeOverridden(t *testing.T) {
	f := newFixture(t)
	hub := filepath.Join(f.HubRoot, sourceName)
	put(t, hub, original)
	t.Setenv("HOSTNAME", "spoofed")
	t.Setenv("DF_TIDY_HOST_ROLE", "worker")
	t.Setenv("DF_TIDY_STATE_ROOT", f.StateRoot)
	t.Setenv("DF_TIDY_HUB_ROOT", f.HubRoot)
	realHost, err := os.Hostname()
	must(t, err)
	production := productionConfig()
	equal(t, production.Hostname, realHost)
	if production.StateRoot == f.StateRoot || production.HubRoot == f.HubRoot {
		t.Fatal("environment redirected the production roots")
	}
	for _, host := range []string{"", "unknown", "worker", "cloud-hub"} {
		f.Hostname = host
		f.unchanged(t, 2, "invalid_arguments", "append", f.target, "--entry", "new")
		f.unchanged(t, 2, "invalid_arguments", "tidy", f.target)
		if host != "cloud-hub" {
			f.unchanged(t, 2, "invalid_arguments", "tidy-all")
		}
	}
	equal(t, f.calls.Load(), 0)
	r := invoke(f.Config, "tidy-all", "--json").expect(t, 0, "noop")
	equal(t, r.Target, hub)
	equal(t, r.HostRole, "hub")
	absent(t, sibling(f.target, targetLock))
	f.Hostname = "cloud-worker"
	t.Setenv("DF_TIDY_HOST_ROLE", "hub")
	f.unchanged(t, 2, "invalid_arguments", "tidy", hub)
	f.unchanged(t, 2, "invalid_arguments", "append", hub, "--entry", "new")
	for _, flag := range []string{"--host-role", "--hub-root", "--state-root", "--receipts", "--endpoint"} {
		f.unchanged(t, 2, "invalid_arguments", "tidy", f.target, flag, "override")
		f.unchanged(t, 2, "invalid_arguments", "append", f.target, "--entry", "new", flag, "override")
		f.unchanged(t, 2, "invalid_arguments", "tidy-all", flag, "override")
	}
	equal(t, f.calls.Load(), 1)
}

func TestCanonicalDiscoveryAndHardExclusions(t *testing.T) {
	f := newFixture(t)
	canonical := f.project(t, "armwrestling-world-model")
	repo := filepath.Join(f.ProjectsRoot, "armwrestling-world-model")
	cmd := exec.Command("/usr/bin/git", "init", "--quiet", "--template=", repo)
	cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	must(t, cmd.Run())
	// An alias with a .git file points to a different canonical common dir.
	alias := f.project(t, "alias")
	put(t, filepath.Join(f.ProjectsRoot, "alias/.git"), "gitdir: "+filepath.Join(repo, ".git")+"\n")
	ghost := filepath.Join(f.StateRoot, "unrelated", sourceName)
	put(t, ghost, original)
	must(t, os.Mkdir(filepath.Join(f.ProjectsRoot, "unenrolled"), 0700))
	bad := []string{alias, ghost, f.project(t, "armwrestling"), f.project(t, "canon"),
		f.project(t, "BadSlug"), filepath.Join(f.root, ".config/darkfactory/canon", sourceName),
		f.StateRoot + "/alpha/../alpha/" + sourceName}
	for _, name := range []string{"book.db", "owner-decisions-active.md", "owner-decisions-history.md", "owner-taste.md", "NORTH_STAR.md"} {
		bad = append(bad, sibling(f.target, name), f.project(t, name))
	}
	before := tree(t, f.root)
	for _, path := range bad {
		invoke(f.Config, "tidy", path).expect(t, 2, "invalid_arguments")
		invoke(f.Config, "append", path, "--entry", "new").expect(t, 2, "invalid_arguments")
	}
	sameTree(t, before, tree(t, f.root))
	equal(t, f.calls.Load(), 0)
	t.Setenv("DF_TIDY_HOST_ROLE", "hub")
	o := invoke(f.Config, "tidy-all", "--json")
	equal(t, o.code, 0)
	var rows []result
	must(t, json.Unmarshal([]byte(o.body), &rows))
	equal(t, len(rows), 2)
	for i, want := range []string{f.target, canonical} {
		r := rows[i]
		equal(t, r.Target, want)
		equal(t, r.Host, "cloud-worker")
		equal(t, r.HostRole, "worker")
		equal(t, r.Status, "noop")
		_, err := time.Parse(time.RFC3339Nano, r.Timestamp)
		must(t, err)
	}
	equal(t, f.calls.Load(), 2)
	for _, path := range bad {
		if filepath.Base(path) == sourceName && filepath.Clean(path) == path {
			absent(t, sibling(path, targetLock))
		}
	}
}

func TestFailClosedModes(t *testing.T) {
	for _, name := range []string{sourceName, ".", archiveName, topic, memoryDir, backupDir, targetLock, receiptName, receiptLock} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			path := sibling(f.target, name)
			switch name {
			case ".", memoryDir, backupDir:
				must(t, os.MkdirAll(path, 0700))
				must(t, os.Chmod(path, 0755))
			default:
				if name == receiptName || name == receiptLock {
					path = sibling(f.receiptPath(), name)
				}
				put(t, path, original)
				must(t, os.Chmod(path, 0644))
			}
			f.unchanged(t, 5, "unsafe_path", "tidy", f.target, "--dry-run")
			f.unchanged(t, 5, "unsafe_path", "tidy", f.target)
			f.unchanged(t, 5, "unsafe_path", "append", f.target, "--entry", "new")
			equal(t, f.calls.Load(), 0)
		})
	}
}

func TestDryRunNeverLocksOrRecovers(t *testing.T) {
	f := newFixture(t)
	f.proposal = edits
	r := f.unchanged(t, 0, "dry_run", "tidy", f.target, "--dry-run")
	equal(t, r.PostSHA, sha(post))
	equal(t, f.calls.Load(), 1)
	pending := f.crash(t, f.target, "after_rename")
	// A dry run must not take even a missing lock or finish a real transaction.
	must(t, os.Remove(sibling(f.target, targetLock)))
	put(t, f.receiptPath(), `{"run_id":"torn`)
	f.unchanged(t, 0, "dry_run_pending_tx", "tidy", f.target, "--dry-run")
	equal(t, f.calls.Load(), 2)
	absent(t, sibling(f.target, targetLock))
	_ = contents(t, journalPath(pending))
}

func TestSecretPreflight(t *testing.T) {
	f := newFixture(t)
	// All synthetic, including a hit outside any logical entry.
	for _, marker := range []string{
		fmt.Sprintf("-----BEGIN %s-----", "PRIVATE KEY"), "Bearer " + "canary", "Basic " + "canary",
		"https://example:canary@invalid/", "password=" + "canary", "key: " + "canary",
		"sk-" + strings.Repeat("x", 12), "ghp_" + strings.Repeat("x", 12),
		"AKIA" + strings.Repeat("A", 16), "eyJdemo.canary.demo", "123456:" + strings.Repeat("x", 22),
	} {
		put(t, f.target, original+"\n> "+marker+"\n")
		f.unchanged(t, 4, "secret_detected", "tidy", f.target)
		f.unchanged(t, 4, "secret_detected", "tidy", f.target, "--dry-run")
		put(t, f.target, original)
		f.unchanged(t, 4, "secret_detected", "append", f.target, "--entry", marker)
	}
	f.unchanged(t, 2, "invalid_arguments", "append", f.target, "--entry", " - ")
	equal(t, f.calls.Load(), 0)
	absent(t, sibling(f.target, targetLock))
}

// Probe via an independent open file description, not just a hook counter.
func requireLocked(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// A shared probe conflicts only with an exclusive holder.
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		return fmt.Errorf("expected exclusive flock on %s, probe: %v", path, err)
	}
	return nil
}

func TestSecretInjectedAfterLock(t *testing.T) {
	f := newFixture(t)
	lock := sibling(f.target, targetLock)
	absent(t, lock)
	before := tree(t, f.root)
	injected := original + "\n> Basic " + "canary\n"
	f.Hook = func(event, path string) error {
		if event == "after_lock" {
			must(t, requireLocked(lock))
			put(t, path, injected)
		}
		return nil
	}
	invoke(f.Config, "tidy", f.target).expect(t, 4, "secret_detected_post_lock")
	equal(t, f.calls.Load(), 0)
	after := tree(t, f.root)
	equal(t, after[lock].mode, fs.FileMode(0600))
	equal(t, after[lock].data, "")
	equal(t, after[f.target].data, injected)
	// Only our in-place edit, the new lock and its parent timestamps may differ.
	for _, path := range []string{f.target, filepath.Dir(f.target)} {
		want := before[path]
		want.mtime, want.ctime = after[path].mtime, after[path].ctime
		if path == f.target {
			want.data = injected
		}
		before[path] = want
	}
	delete(after, lock)
	sameTree(t, before, after)
}

func TestPinnedToollessRequest(t *testing.T) {
	f := newFixture(t)
	t.Setenv("DF_TIDY_ENDPOINT", "https://disallowed.invalid/")
	for _, name := range []string{"deepseek-v4-pro", "other"} {
		f.unchanged(t, 2, "invalid_arguments", "tidy", f.target, "--model", name)
	}
	for _, dest := range []string{"https://disallowed.invalid/", "http://user@127.0.0.1", "file:///tmp/mock"} {
		f.TestEndpoint = dest
		f.unchanged(t, 2, "invalid_arguments", "tidy", f.target)
	}
	equal(t, f.calls.Load(), 0)
	f.TestEndpoint = ""
	var lastNonce, lastSession string
	var started time.Time
	f.onRequest = func(r *http.Request) {
		equal(t, r.Method, "POST")
		equal(t, r.URL.String(), "https://opencode.ai/inference/go/openai/v1/chat/completions")
		equal(t, r.Header.Get("Content-Type"), "application/json")
		if r.Header.Get("Authorization") != "Bearer "+"fixture" {
			t.Fatal("expected synthetic authentication")
		}
		session := r.Header.Get("x-opencode-session")
		matched, err := regexp.MatchString(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`, session)
		must(t, err)
		deadline, ok := r.Context().Deadline()
		if !matched || session == lastSession {
			t.Fatal("missing or reused session UUID")
		}
		if !ok || deadline.Before(started.Add(45*time.Second)) || deadline.After(time.Now().Add(45*time.Second)) {
			t.Fatal("expected a 45-second client timeout")
		}
		lastSession = session
		nonce := checkRequestBody(t, r.Body)
		if lastNonce == nonce {
			t.Fatal("reused data fence")
		}
		lastNonce = nonce
	}
	for range 2 {
		started = time.Now()
		f.unchanged(t, 0, "dry_run", "tidy", f.target, "--model", "deepseek-v4.1-flash", "--dry-run")
	}
	equal(t, f.calls.Load(), 2)
}

func checkRequestBody(t *testing.T, payload io.Reader) string {
	t.Helper()
	var body struct {
		Model    string
		Tools    json.RawMessage
		Format   struct{ Type string } `json:"response_format"`
		Max      int                   `json:"max_tokens"`
		Messages []struct{ Role, Content string }
	}
	must(t, json.NewDecoder(payload).Decode(&body))
	equal(t, body.Model, "deepseek-v4.1-flash")
	equal(t, string(body.Tools), "[]")
	equal(t, body.Format.Type, "json_object")
	equal(t, body.Max, 2048)
	equal(t, len(body.Messages), 2)
	equal(t, body.Messages[0].Role, "system")
	equal(t, body.Messages[1].Role, "user")
	parts := regexp.MustCompile(`(?s)^<<<DATA_ONLY_([a-f0-9]{32})>>>\n(.*)\n<<<END_DATA_ONLY_([a-f0-9]{32})>>>$`).FindStringSubmatch(body.Messages[1].Content)
	if len(parts) != 4 || parts[1] != parts[3] {
		t.Fatal("invalid data fence")
	}
	var entries []entry
	must(t, json.Unmarshal([]byte(parts[2]), &entries))
	equal(t, len(entries), 7)
	for i, text := range []string{old, winner, detail, "- [OWNER] stay"} {
		equal(t, entries[i].ID, id(i+1, text))
		equal(t, entries[i].Text, text)
		equal(t, entries[i].Protected, i == 3)
	}
	return parts[1]
}

func TestNoProviderRedirects(t *testing.T) {
	f := newFixture(t)
	var leaked, sent atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Add(1) }))
	defer sink.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+"fixture" {
			t.Error("expected only synthetic authentication at the fixture origin")
		}
		sent.Add(1)
		code, err := strconv.Atoi(r.URL.Path[1:])
		if err != nil {
			t.Error(err)
		}
		http.Redirect(w, r, sink.URL, code)
	}))
	defer origin.Close()
	f.HTTPClient = origin.Client()
	put(t, sibling(f.target, targetLock), "")
	for _, code := range []int{301, 302, 303, 307, 308} {
		f.TestEndpoint = origin.URL + "/" + strconv.Itoa(code)
		f.unchanged(t, 3, "proposal_rejected", "tidy", f.target)
	}
	equal(t, sent.Load(), 5)
	equal(t, leaked.Load(), 0)
}

func TestProviderFailuresDoNotCommitOrEchoBody(t *testing.T) {
	f := newFixture(t)
	put(t, sibling(f.target, targetLock), "")
	for _, response := range []struct {
		code int
		body string
	}{
		{0, ""}, {503, "canary"}, {200, "{canary"}, {200, `{"choices":[]}`},
		{200, `{"choices":[{"finish_reason":"length","message":{"content":"{\"ops\":[]}"}}]}`},
	} {
		f.HTTPClient.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			if response.code == 0 {
				return nil, context.DeadlineExceeded
			}
			return &http.Response{StatusCode: response.code, Body: io.NopCloser(strings.NewReader(response.body))}, nil
		})
		f.unchanged(t, 3, "proposal_rejected", "tidy", f.target)
	}
}

func TestClosedOperationSchema(t *testing.T) {
	f := newFixture(t)
	put(t, sibling(f.target, targetLock), "")
	a, b, c := id(1, old), id(2, winner), id(3, detail)
	for _, bad := range []string{
		`{`, `{"ops":null}`, `{"ops":[],"ops":[]}`, `{"ops":[],"extra":true}`,
		strings.Replace(batch(retire(a)), "retire", "add", 1),
		strings.Replace(batch(retire(a)), "retire", "reword", 1),
		strings.Replace(batch(retire(a)), "done", "bad", 1),
		strings.Replace(batch(retire(a)), `"done"`, `"done","topic":"x"`, 1),
		strings.Replace(batch(demote(a)), "build-1", "../bad", 1),
		batch(retire(id(1, "wrong hash"))), batch(retire(id(100, old))),
		batch(merge(a, b, c)), batch(merge(a, a, a)), batch(demote(a, a)),
		batch(merge(a, b, b), retire(b)), batch(merge(a, b, b), demote(a)),
		batch(retire(c), demote(c)), batch(retire(a), retire(a)),
	} {
		f.proposal = bad
		f.unchanged(t, 3, "proposal_rejected", "tidy", f.target)
	}
}

func TestProtectedEntriesAndOverflow(t *testing.T) {
	f := newFixture(t)
	for _, marker := range []string{"D-42", "Hard Red Stop", "NEVER", "ALWAYS", "[OWNER]", "[PINNED]"} {
		text := "- note\n  " + marker
		put(t, f.target, strings.Replace(original, old, text, 1))
		a, b := id(1, text), id(2, winner)
		for _, op := range []string{merge(a, b, a), merge(a, b, b), retire(a), demote(a)} {
			f.proposal = batch(op)
			f.unchanged(t, 3, "proposal_rejected", "tidy", f.target, "--dry-run")
		}
	}
	for _, ordinary := range []string{"AD-12", "D-7x", "NEVERMORE", "always", "OWNER", "PINNED"} {
		equal(t, keep(ordinary), false)
	}
	f.proposal = noOps
	put(t, sibling(f.target, targetLock), "")
	for _, lines := range []int{80, 81} {
		protectedText := "- [PINNED] note\n" + strings.Repeat("  continuation\n", lines-1)
		put(t, f.target, protectedText+"- ordinary\n")
		r := f.unchanged(t, 0, "noop", "tidy", f.target)
		equal(t, r.TotalEntries, 2)
		equal(t, r.ProtectedOverflow, lines == 81)
	}
	// A real commit may move unprotected entries but must retain all 81
	// protected lines (the original owner entry plus 80 pinned bullets).
	pinned := strings.Repeat("\n- [PINNED] stay", 80)
	put(t, f.target, original+pinned)
	f.proposal = edits
	r := invoke(f.Config, "tidy", f.target).expect(t, 0, "ok")
	equal(t, r.ProtectedOverflow, true)
	equal(t, contents(t, f.target), post+pinned)
}

func TestExactCaps(t *testing.T) {
	for _, limit := range []struct{ n, removed, demoted int }{
		{1, 0, 0}, {5, 0, 0}, {6, 2, 2}, {11, 2, 2}, {12, 2, 3}, {19, 2, 4},
		{20, 3, 5}, {26, 3, 6}, {27, 4, 6}, {40, 6, 10}, {100, 15, 25},
	} {
		t.Run(strconv.Itoa(limit.n), func(t *testing.T) {
			f := newFixture(t)
			var ids []string
			var data strings.Builder
			for i := 1; i <= limit.n; i++ {
				text := fmt.Sprintf("- lesson %d\n  continuation", i)
				ids = append(ids, id(i, text))
				data.WriteString(text + "\n")
			}
			put(t, f.target, data.String())
			for _, delta := range [][2]int{{0, 0}, {1, 0}, {0, 1}} {
				removed, demoted := limit.removed+delta[0], limit.demoted+delta[1]
				var ops []string
				for _, entry := range ids[:removed] {
					ops = append(ops, retire(entry))
				}
				if demoted > 0 {
					ops = append(ops, demote(ids[removed:removed+demoted]...))
				}
				f.proposal = batch(ops...)
				if delta != [2]int{} {
					f.unchanged(t, 3, "proposal_rejected", "tidy", f.target, "--dry-run")
					continue
				}
				r := f.unchanged(t, 0, "dry_run", "tidy", f.target, "--dry-run")
				equal(t, r.TotalEntries, limit.n)
				equal(t, r.TotalRemoved, removed)
				equal(t, r.TotalDemoted, demoted)
			}
		})
	}
}

func expectedFrame(runID, data string) string {
	return fmt.Sprintf("<!-- tidy-run:%s:begin -->\n%s\n<!-- tidy-run:%s:end sha256=%s -->\n", runID, data, runID, sha(data))
}

func checkFrames(t *testing.T, r result) {
	t.Helper()
	equal(t, contents(t, sibling(r.Target, archiveName)), expectedFrame(r.RunID, old))
	equal(t, contents(t, sibling(r.Target, topic)), expectedFrame(r.RunID, detail))
	equal(t, contents(t, backupPath(r)), original)
}

func expectedFiles(receipts string) receiptFiles {
	return receiptFiles{ReceiptPath: receipts, ArchiveFile: "LESSONS.archive.md", ArchiveBlockSHA: sha(old),
		DemoteTargets: []frameRef{{File: topic, BlockSHA: sha(detail)}}}
}

func checkSummary(t *testing.T, r result) {
	t.Helper()
	equal(t, r.Host, "cloud-worker")
	equal(t, r.HostRole, "worker")
	equal(t, r.Timestamp, r.StartedUTC)
	_, err := time.Parse(time.RFC3339Nano, r.Timestamp)
	must(t, err)
	equal(t, len(r.RunID), 32)
	equal(t, r.PreSHA, sha(original))
	equal(t, r.PostSHA, sha(post))
	equal(t, r.TotalEntries, 7)
	equal(t, r.TotalRemoved, 1)
	equal(t, r.TotalDemoted, 1)
	equal(t, r.ProtectedOverflow, false)
}

func (f *fixture) checkReceipts(t *testing.T, prior string, runs ...result) {
	t.Helper()
	log := contents(t, f.receiptPath())
	if !strings.HasPrefix(log, prior) || !strings.HasSuffix(log, "\n") {
		t.Fatal("damaged previous receipt bytes or incomplete JSONL tail")
	}
	want := make(map[string]result)
	for _, r := range runs {
		checkSummary(t, r)
		r.Status = "ok"
		want[r.RunID] = r
	}
	equal(t, len(want), len(runs))
	for line := range strings.Lines(log[len(prior):]) {
		var row struct {
			result
			receiptFiles
		}
		must(t, json.Unmarshal([]byte(line), &row))
		expected, ok := want[row.RunID]
		if !ok || row.result != expected || !reflect.DeepEqual(row.receiptFiles, expectedFiles(f.receiptPath())) {
			t.Fatalf("unexpected, inaccurate or duplicate receipt: %s", line)
		}
		delete(want, row.RunID)
	}
	equal(t, len(want), 0)
}

// Stop at an actual protocol hook, then restart through run() with fresh fds.
// Never synthesize successful journal contents or call recovery directly.
func (f *fixture) crash(t *testing.T, target, boundary string) result {
	t.Helper()
	f.proposal = edits
	defer func() { f.proposal = noOps }()
	c := f.Config
	stopped := false
	c.Hook = func(event, path string) error {
		if event == boundary && path == target {
			stopped = true
			return syscall.EIO
		}
		return nil
	}
	r := invoke(c, "tidy", target).expect(t, 5, "unsafe_path")
	equal(t, stopped, true)
	equal(t, r.Target, target)
	checkSummary(t, r)
	var tx transaction
	must(t, json.Unmarshal([]byte(contents(t, journalPath(r))), &tx))
	equal(t, tx.summary, r.summary)
	if !reflect.DeepEqual(tx.receiptFiles, expectedFiles(f.receiptPath())) {
		t.Fatalf("bad transaction destinations: %+v", tx.receiptFiles)
	}
	equal(t, contents(t, backupPath(r)), original)
	return r
}

func TestMergeAndDurabilityFences(t *testing.T) {
	f := newFixture(t)
	f.proposal = edits
	var trace []string
	f.Hook = func(event, path string) error {
		rel, err := filepath.Rel(f.StateRoot, path)
		must(t, err)
		if event == "fsync" {
			info, err := os.Stat(path)
			must(t, err)
			if info.IsDir() {
				equal(t, info.Mode().Perm(), fs.FileMode(0700))
			} else {
				equal(t, info.Mode(), fs.FileMode(0600))
			}
			if path == f.receiptPath() {
				must(t, requireLocked(sibling(path, receiptLock)))
			}
		}
		trace = append(trace, event+" "+rel)
		return nil
	}
	r := invoke(f.Config, "tidy", f.target, "--json").expect(t, 0, "ok")
	equal(t, r.Target, f.target)
	equal(t, contents(t, f.target), post)
	checkFrames(t, r)
	f.checkReceipts(t, "", r)
	absent(t, journalPath(r), f.target+".tmp."+r.RunID)
	tx := "alpha/.tidy-tx-" + r.RunID + ".json"
	want := []string{
		"before_lock alpha/LESSONS.md", "fsync alpha", "after_lock alpha/LESSONS.md",
		"fsync alpha", "fsync alpha/.tidy-backups/LESSONS." + r.RunID + ".bak", "fsync alpha/.tidy-backups", "after_backup alpha/LESSONS.md",
		"fsync " + tx + ".tmp." + r.RunID, "before_rename " + tx, "fsync alpha", "after_journal alpha/LESSONS.md",
		"fsync alpha/LESSONS.archive.md", "fsync alpha", "fsync alpha", "fsync alpha/" + topic, "fsync alpha/memory", "after_frames alpha/LESSONS.md",
		"fsync alpha/LESSONS.md.tmp." + r.RunID, "before_rename alpha/LESSONS.md", "fsync alpha", "after_rename alpha/LESSONS.md",
		"fsync .", "fsync darkfactory", "fsync darkfactory/tidy-up-receipts.jsonl", "fsync darkfactory", "after_receipt alpha/LESSONS.md", "fsync alpha",
	}
	if !slices.Equal(trace, want) {
		t.Fatalf("durability order:\n%s\nwant:\n%s", strings.Join(trace, "\n"), strings.Join(want, "\n"))
	}
	for path, s := range tree(t, f.StateRoot) {
		if s.mode != 0600 && s.mode != fs.ModeDir|0700 {
			t.Errorf("unsafe mode %s: %v", path, s.mode)
		}
	}
}

func TestEarlyAndLateCAS(t *testing.T) {
	for _, phase := range []string{"early", "late"} {
		for _, change := range []string{"hash-only", "inode-only", "mtime-only", "manual-entry"} {
			t.Run(phase+"/"+change, func(t *testing.T) {
				f := newFixture(t)
				f.proposal = edits
				var atEdit map[string]stamp
				edit := func() {
					changeSource(t, f.target, change)
					atEdit = tree(t, f.root)
				}
				if phase == "early" {
					f.onRequest = func(*http.Request) { edit() }
				} else {
					f.Hook = func(event, path string) error {
						if event == "before_rename" && path == f.target {
							edit()
						}
						return nil
					}
				}
				r := invoke(f.Config, "tidy", f.target).expect(t, 6, "aborted_concurrent_edit")
				after := tree(t, f.root)
				equal(t, after[f.target], atEdit[f.target])
				absent(t, f.receiptPath(), f.target+".tmp."+r.RunID)
				if phase == "early" {
					sameTree(t, atEdit, after)
					absent(t, sibling(f.target, backupDir), journalPath(r), sibling(f.target, archiveName), sibling(f.target, memoryDir))
				} else {
					checkFrames(t, r)
					equal(t, after[journalPath(r)], atEdit[journalPath(r)])
					_ = contents(t, journalPath(r))
				}
			})
		}
	}
}

func changeSource(t *testing.T, target, change string) {
	t.Helper()
	info, err := os.Stat(target)
	must(t, err)
	mtime := info.ModTime()
	switch change {
	case "hash-only":
		put(t, target, strings.Replace(original, "obsolete", "manually", 1))
	case "inode-only":
		put(t, target+".new", original)
		must(t, os.Rename(target+".new", target))
	case "mtime-only":
		mtime = mtime.Add(time.Second)
	case "manual-entry":
		put(t, target, original+"\n- manual edit\n")
	}
	must(t, os.Chtimes(target, mtime, mtime))
}

func TestFailedDirectorySyncStopsCommit(t *testing.T) {
	for _, dir := range []string{backupDir, memoryDir} {
		t.Run(dir, func(t *testing.T) {
			f := newFixture(t)
			f.proposal = edits
			failed := false
			f.Hook = func(event, path string) error {
				if event == "fsync" && path == sibling(f.target, dir) {
					failed = true
					return syscall.EIO
				}
				return nil
			}
			r := invoke(f.Config, "tidy", f.target).expect(t, 5, "unsafe_path")
			equal(t, failed, true)
			equal(t, contents(t, f.target), original)
			equal(t, contents(t, backupPath(r)), original)
			absent(t, f.receiptPath())
			if dir == backupDir {
				absent(t, journalPath(r), sibling(f.target, archiveName), sibling(f.target, topic))
			} else {
				_ = contents(t, journalPath(r))
				checkFrames(t, r)
			}
		})
	}
}

func TestCrashImmediatelyAfterJournalHasDurableBackup(t *testing.T) {
	f := newFixture(t)
	r := f.crash(t, f.target, "after_journal")
	equal(t, contents(t, f.target), original)
	absent(t, sibling(f.target, archiveName), sibling(f.target, memoryDir), f.receiptPath())
	invoke(f.Config, "tidy", f.target).expect(t, 0, "noop")
	absent(t, journalPath(r), f.receiptPath())
	equal(t, contents(t, backupPath(r)), original)
}

func TestFrameReadBackBeforeSwap(t *testing.T) {
	for _, dest := range []string{archiveName, topic} {
		t.Run(dest, func(t *testing.T) {
			f := newFixture(t)
			f.proposal = edits
			f.Hook = func(event, path string) error {
				if event == "after_frames" {
					file := sibling(path, dest)
					data := contents(t, file)
					i := strings.IndexByte(data, '\n') + 1
					put(t, file, data[:i]+"!"+data[i+1:])
				}
				return nil
			}
			r := invoke(f.Config, "tidy", f.target).expect(t, 5, "unsafe_path")
			equal(t, contents(t, f.target), original)
			equal(t, contents(t, backupPath(r)), original)
			_ = contents(t, journalPath(r))
			absent(t, f.receiptPath())
		})
	}
}

func TestBoundary1Rollback(t *testing.T) {
	for _, cut := range []int{0, 7, 75} {
		t.Run(strconv.Itoa(cut), func(t *testing.T) {
			f := newFixture(t)
			prefixes := map[string]string{archiveName: "prior archive\n", topic: "prior topic without final newline"}
			for name, prefix := range prefixes {
				put(t, sibling(f.target, name), prefix)
			}
			r := f.crash(t, f.target, "after_frames")
			for name, prefix := range prefixes {
				file := sibling(f.target, name)
				payload := map[string]string{archiveName: old, topic: detail}[name]
				equal(t, contents(t, file), prefix+expectedFrame(r.RunID, payload))
				if cut > 0 {
					must(t, os.Truncate(file, int64(len(prefix)+cut)))
				}
			}
			for range 2 {
				invoke(f.Config, "tidy", f.target).expect(t, 0, "noop")
				for name, prefix := range prefixes {
					equal(t, contents(t, sibling(f.target, name)), prefix)
				}
				equal(t, contents(t, f.target), original)
				equal(t, contents(t, backupPath(r)), original)
				absent(t, journalPath(r), f.receiptPath())
			}
		})
	}
}

func TestBoundary2AppendRecoversBeforeWriting(t *testing.T) {
	f := newFixture(t)
	r := f.crash(t, f.target, "after_rename")
	equal(t, contents(t, f.target), post)
	absent(t, f.receiptPath())
	f.Hook = func(event, path string) error {
		if event == "before_rename" && path == f.target {
			absent(t, journalPath(r))
			f.checkReceipts(t, "", r)
			return requireLocked(sibling(path, targetLock))
		}
		return nil
	}
	want := post + "\n"
	for _, text := range []string{"new", "another"} {
		invoke(f.Config, "append", f.target, "--entry", "- "+text+"\r\ncontinued").expect(t, 0, "ok")
		want += "- " + text + "\n  continued\n"
		equal(t, contents(t, f.target), want)
		checkFrames(t, r)
		f.checkReceipts(t, "", r)
	}
	equal(t, f.calls.Load(), 1)
}

func TestDivergedRecoveryNeverLosesCommittedFramesOrEdits(t *testing.T) {
	f := newFixture(t)
	r := f.crash(t, f.target, "after_rename")
	manual := post + "\n- manual lesson\n"
	put(t, f.target, manual)
	put(t, sibling(f.receiptPath(), receiptLock), "")
	for range 2 {
		f.unchanged(t, 6, "recovery_diverged", "append", f.target, "--entry", "blocked")
		f.unchanged(t, 6, "recovery_diverged", "tidy", f.target)
		checkFrames(t, r)
		equal(t, contents(t, f.target), manual)
		_ = contents(t, journalPath(r))
		absent(t, f.receiptPath())
	}
	equal(t, f.calls.Load(), 1)
}

func TestBoundary3ReceiptWinsOverLaterEdits(t *testing.T) {
	f := newFixture(t)
	r := f.crash(t, f.target, "after_receipt")
	manual := post + "\n- manual lesson\n"
	put(t, f.target, manual)
	for range 2 {
		invoke(f.Config, "tidy", f.target).expect(t, 0, "noop")
		absent(t, journalPath(r))
		equal(t, contents(t, f.target), manual)
		checkFrames(t, r)
		f.checkReceipts(t, "", r)
	}
}

func TestBoundary3UnsyncedReceipt(t *testing.T) {
	f := newFixture(t)
	f.proposal = edits
	log := f.receiptPath()
	dir := filepath.Dir(log)
	failAt := log
	var syncs []string
	// Config.sync invokes the hook BEFORE File.Sync. This first failure leaves
	// a complete, visible line whose durability has never been established.
	f.Hook = func(event, path string) error {
		if event == "fsync" {
			syncs = append(syncs, path)
			if path == failAt {
				must(t, requireLocked(sibling(log, receiptLock)))
				return syscall.EIO
			}
		}
		return nil
	}
	r := invoke(f.Config, "tidy", f.target).expect(t, 5, "unsafe_path")
	f.checkReceipts(t, "", r)
	f.proposal = noOps
	for _, fault := range []string{log, dir} {
		failAt, syncs = fault, nil
		f.unchanged(t, 5, "unsafe_path", "tidy", f.target)
		want := []string{log}
		if fault == dir {
			want = append(want, dir)
		}
		if !slices.Equal(syncs, want) {
			t.Fatalf("syncs on recovery failure: got %v, want %v", syncs, want)
		}
		_ = contents(t, journalPath(r))
		f.checkReceipts(t, "", r)
	}
	failAt, syncs = "", nil
	invoke(f.Config, "tidy", f.target).expect(t, 0, "noop")
	if !slices.Equal(syncs, []string{log, dir, filepath.Dir(f.target)}) {
		t.Fatalf("expected file + receipt directory sync before journal cleanup, got %v", syncs)
	}
	absent(t, journalPath(r))
	checkFrames(t, r)
	f.checkReceipts(t, "", r)
}

func async(c Config, args ...string) <-chan output {
	done := make(chan output, 1)
	go func() { done <- invoke(c, args...) }()
	return done
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for concurrent invocation")
		var zero T
		return zero
	}
}

const priorLines = "{\"run_id\":\"prior-a\",\"count\":1}\n{\"run_id\":\"prior-b\",\"count\":2}\n"

func TestSequentialReceiptRestarts(t *testing.T) {
	for i, tail := range []string{`{"run_id":"partial`, "{bad json}\n", `{"run_id":"no-newline"}`} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			f := newFixture(t)
			a := f.crash(t, f.target, "after_rename")
			b := f.crash(t, f.project(t, "beta"), "after_rename")
			put(t, f.receiptPath(), priorLines+tail)
			for _, r := range []result{b, a, b, a} {
				invoke(f.Config, "tidy", r.Target).expect(t, 0, "noop")
				absent(t, journalPath(r))
				checkFrames(t, r)
				equal(t, contents(t, r.Target), post)
			}
			f.checkReceipts(t, priorLines, a, b)
		})
	}
}

func TestOverlappingReceiptRepair(t *testing.T) {
	for _, second := range []string{"restart", "normal"} {
		t.Run(second, func(t *testing.T) {
			f := newFixture(t)
			a := f.crash(t, f.target, "after_rename")
			beta := f.project(t, "beta")
			var b result
			if second == "restart" {
				b = f.crash(t, beta, "after_rename")
			}
			put(t, f.receiptPath(), priorLines+`{"run_id":"torn`)
			f.proposal = edits
			out := f.overlap(t, beta, second)
			if second == "normal" {
				b = out
			}
			equal(t, contents(t, a.Target), post+"\n- writer a\n")
			want := post
			if second == "restart" {
				want += "\n- writer b\n"
			}
			equal(t, contents(t, beta), want)
			for _, r := range []result{a, b} {
				absent(t, journalPath(r))
				checkFrames(t, r)
			}
			f.checkReceipts(t, priorLines, a, b)
		})
	}
}

// Hold A inside tail repair until B owns a different target lock and is about
// to enter reconciliation. Probe the shared lock during repair and both writes.
func (f *fixture) overlap(t *testing.T, beta, second string) result {
	t.Helper()
	log := f.receiptPath()
	lock := sibling(log, receiptLock)
	repairing, ready, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	a, b := f.Config, f.Config
	var writes atomic.Int32
	probe := func(event, path string) error {
		if event == "fsync" && path == log {
			writes.Add(1)
			return requireLocked(lock)
		}
		return nil
	}
	a.Hook = func(event, path string) error {
		if event == "before_rename" && path == log {
			close(repairing)
			<-release
			return requireLocked(lock)
		}
		return probe(event, path)
	}
	doneA := async(a, "append", f.target, "--entry", "writer a")
	await(t, repairing)
	must(t, requireLocked(lock))
	barrier, args := "after_lock", []string{"append", beta, "--entry", "writer b"}
	if second == "normal" {
		barrier, args = "after_rename", []string{"tidy", beta}
	}
	b.Hook = func(event, path string) error {
		if event == barrier && path == beta {
			close(ready)
		}
		return probe(event, path)
	}
	doneB := async(b, args...)
	await(t, ready)
	must(t, requireLocked(lock))
	unblock()
	await(t, doneA).expect(t, 0, "ok")
	out := await(t, doneB).expect(t, 0, "ok")
	equal(t, writes.Load(), 2)
	return out
}

func TestFirstHubAppend(t *testing.T) {
	f := newFixture(t)
	f.Hostname = "cloud-hub"
	target := filepath.Join(f.HubRoot, sourceName)
	var syncs []string
	f.Hook = func(event, path string) error {
		if event == "fsync" {
			syncs = append(syncs, path)
		}
		return nil
	}
	r := invoke(f.Config, "append", target, "--entry", " first ").expect(t, 0, "ok")
	equal(t, r.HostRole, "hub")
	equal(t, f.calls.Load(), 0)
	want := []string{f.root, f.HubRoot, target + ".tmp." + r.RunID, f.HubRoot}
	if !slices.Equal(syncs, want) {
		t.Fatalf("syncs on first append: got %v, want %v", syncs, want)
	}
	files := tree(t, f.HubRoot)
	equal(t, len(files), 3)
	equal(t, files[f.HubRoot].mode, fs.ModeDir|0700)
	equal(t, files[sibling(target, targetLock)].mode, fs.FileMode(0600))
	equal(t, files[target].mode, fs.FileMode(0600))
	equal(t, files[target].data, "- first\n")
}

func TestAppendSerialization(t *testing.T) {
	f := newFixture(t)
	const writers = 8
	ready, start := make(chan struct{}, writers), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(start) })
	defer unblock()
	f.Hook = func(event, path string) error {
		switch event {
		case "before_lock":
			ready <- struct{}{}
			<-start
		case "after_lock", "before_rename":
			return requireLocked(sibling(path, targetLock))
		}
		return nil
	}
	var jobs []<-chan output
	var want []string
	for i := range writers {
		text := fmt.Sprintf("writer %d", i)
		want = append(want, "- "+text)
		jobs = append(jobs, async(f.Config, "append", f.target, "--entry", text))
	}
	for range writers {
		await(t, ready)
	}
	unblock()
	for _, done := range jobs {
		await(t, done).expect(t, 0, "ok")
	}
	data := contents(t, f.target)
	added, ok := strings.CutPrefix(data, original+"\n")
	equal(t, ok, true)
	lines := strings.Split(strings.TrimSuffix(added, "\n"), "\n")
	slices.Sort(lines)
	if !slices.Equal(lines, want) {
		t.Fatalf("lost or interleaved writes: %q", lines)
	}
	equal(t, f.calls.Load(), 0)
}

func TestConfinedInputs(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "fifo"} {
		for _, file := range []string{sourceName, archiveName, topic, targetLock, receiptLock, receiptName, ".tidy-tx-old.json"} {
			t.Run(kind+"/"+file, func(t *testing.T) {
				f := newFixture(t)
				path := sibling(f.target, file)
				if file == receiptName || file == receiptLock {
					path = sibling(f.receiptPath(), file)
				}
				if file == ".tidy-tx-old.json" {
					put(t, sibling(f.target, targetLock), "")
				}
				must(t, os.MkdirAll(filepath.Dir(path), 0700))
				substitute(t, path, kind)
				f.unchanged(t, 5, "unsafe_path", "tidy", f.target)
				f.unchanged(t, 5, "unsafe_path", "tidy", f.target, "--dry-run")
				equal(t, f.calls.Load(), 0)
			})
		}
	}
}

func TestNoSymlinkDirectoryTraversal(t *testing.T) {
	for _, name := range []string{"state", "state/alpha", "state/alpha/memory", "state/alpha/.tidy-backups", "state/darkfactory"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			path := filepath.Join(f.root, name)
			must(t, os.MkdirAll(path, 0700))
			must(t, os.Rename(path, path+".real"))
			must(t, os.Symlink(path+".real", path))
			f.unchanged(t, 5, "unsafe_path", "tidy", f.target)
			f.unchanged(t, 5, "unsafe_path", "append", f.target, "--entry", "new")
			equal(t, f.calls.Load(), 0)
		})
	}
}

func substitute(t *testing.T, path, kind string) string {
	t.Helper()
	other := path + ".unrelated"
	put(t, other, "untouched")
	next := path + ".replacement"
	switch kind {
	case "symlink":
		must(t, os.Symlink(other, next))
	case "hardlink":
		must(t, os.Link(other, next))
	case "regular":
		put(t, next, "untouched")
	case "fifo":
		must(t, syscall.Mkfifo(next, 0600))
	}
	must(t, os.Rename(next, path))
	return other
}

func TestExistingFrameFileReplacedDuringProposal(t *testing.T) {
	for _, file := range []string{archiveName, topic} {
		t.Run(file, func(t *testing.T) {
			f := newFixture(t)
			f.proposal = edits
			path := sibling(f.target, file)
			put(t, path, "untouched")
			var swapped map[string]stamp
			f.onRequest = func(*http.Request) {
				info, err := os.Stat(path)
				must(t, err)
				substitute(t, path, "regular")
				must(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
				swapped = tree(t, f.root)
			}
			invoke(f.Config, "tidy", f.target).expect(t, 5, "unsafe_path")
			sameTree(t, swapped, tree(t, f.root))
		})
	}
}

// Use a fixed run ID at the storage boundary to pre-position collisions
// before openat, in addition to the CLI's post-open name swaps below.
func TestExclusiveTempAndBackupCreation(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "regular"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			d, err := f.openDir(filepath.Dir(f.target), false, true)
			must(t, err)
			defer d.Close()
			j := job{directory: d, summary: summary{Target: f.target, RunID: "fixed"}}
			pre, err := d.read(sourceName)
			must(t, err)
			must(t, os.Mkdir(sibling(f.target, backupDir), 0700))
			substitute(t, f.target+".tmp.fixed", kind)
			substitute(t, sibling(f.target, ".tidy-backups/LESSONS.fixed.bak"), kind)
			before := tree(t, f.root)
			if j.backup(pre) == nil || d.replace(sourceName, j.RunID, pre.version, post) == nil {
				t.Fatal("accepted pre-existing backup or source temp")
			}
			sameTree(t, before, tree(t, f.root))
		})
	}
}

func TestOutputSubstitution(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "regular"} {
		for _, swap := range []struct{ name, event, pattern, destination string }{
			{"target", "before_rename", sourceName, ""},
			{"archive", "after_journal", sourceName, archiveName},
			{"topic", "after_journal", sourceName, topic},
			{"temp", "fsync", "LESSONS.md.tmp.*", ""},
			{"backup", "fsync", "LESSONS.*.bak", ""},
			{"receipt", "before_rename", receiptName, ""},
		} {
			t.Run(kind+"/"+swap.name, func(t *testing.T) {
				f := newFixture(t)
				f.proposal = edits
				// Force receipt repair to exercise CAS on an existing regular name.
				put(t, f.receiptPath(), priorLines+"torn")
				var swapped, other string
				f.Hook = func(event, path string) error {
					matched, err := filepath.Match(swap.pattern, filepath.Base(path))
					if event != swap.event || !matched || swapped != "" {
						return err
					}
					swapped = path
					if swap.destination != "" {
						swapped = sibling(path, swap.destination)
					}
					other = substitute(t, swapped, kind)
					return nil
				}
				o := invoke(f.Config, "tidy", f.target)
				if swapped == "" {
					t.Fatal("substitution not reached")
				}
				if swap.name == "target" && kind == "regular" {
					o.expect(t, 6, "aborted_concurrent_edit")
				} else {
					o.expect(t, 5, "unsafe_path")
				}
				equal(t, contents(t, other), "untouched")
				equal(t, contents(t, swapped), "untouched")
				if swap.name == "receipt" {
					equal(t, contents(t, f.target), post)
				} else if swap.name != "target" {
					equal(t, contents(t, f.target), original)
				}
			})
		}
	}
}

func TestJournalAndReceiptBinding(t *testing.T) {
	f := newFixture(t)
	other := f.project(t, "other")
	f.Receipts = other
	f.unchanged(t, 5, "unsafe_path", "tidy", f.target)
	f.unchanged(t, 5, "unsafe_path", "append", f.target, "--entry", "new")
	equal(t, f.calls.Load(), 0)
	f.Receipts = ""
	r := f.crash(t, f.target, "after_frames")
	file := journalPath(r)
	valid := contents(t, file)
	for _, corrupt := range []func(*transaction){
		func(tx *transaction) { tx.ReceiptPath = other },
		func(tx *transaction) { tx.Target = other },
		func(tx *transaction) { tx.HostRole = "hub" },
		func(tx *transaction) { tx.RunID = "another" },
		func(tx *transaction) { tx.ArchiveFile = sourceName },
		func(tx *transaction) { tx.ArchiveFile = "../other/LESSONS.md" },
		func(tx *transaction) { tx.DemoteTargets[0].File = archiveName },
		func(tx *transaction) { tx.DemoteTargets[0].File = "memory/../LESSONS.md" },
		func(tx *transaction) { tx.DemoteTargets[0].File = "memory/invalid_topic.md" },
	} {
		var tx transaction
		must(t, json.Unmarshal([]byte(valid), &tx))
		corrupt(&tx)
		data, err := json.Marshal(tx)
		must(t, err)
		put(t, file, string(data))
		f.unchanged(t, 5, "unsafe_path", "append", f.target, "--entry", "blocked")
		f.unchanged(t, 5, "unsafe_path", "tidy", f.target)
	}
	equal(t, f.calls.Load(), 1)
}
