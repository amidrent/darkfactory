package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"df3/internal/book"
	"df3/internal/engine"
	"df3/internal/fault"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/telemetry"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestStatusReadOnly(t *testing.T) {
	file := filepath.Join(t.TempDir(), "private", "book?data.db")
	var out bytes.Buffer
	if status(t.Context(), file, &out) == nil {
		t.Fatal("missing Book")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("status created a Book")
	}
	b, err := book.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	err = b.Change(1, "initial", func(x *book.Tx) error {
		x.Put(book.Project{ID: "sample", Slots: 1, Rank: 1})
		x.Put(book.Queue{ID: "Q", At: x.At, Slots: 2, Free: 200, Quota: map[string]int{"p": 38}})
		x.Put(book.Word{ID: "W1", Text: "private words never return"})
		x.Put(book.Lease{ID: "T1", Token: "private lease"})
		x.Put(book.Task{ID: "T1", Project: "sample", Status: "queued", Worktree: "private path", Title: "visible title"})
		x.Put(book.Run{ID: "run", Task: "T1", Role: "worker", Status: "running", Error: "private" + "@" + "example.invalid"})
		x.Put(book.Signal{ID: "probe:agy", Kind: "probe", At: x.At, Ref: "observed"})
		x.Put(book.Sample{ID: "S1", At: x.At, Machine: "private machine"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = run(t.Context(), []string{"request", "--write", "--project", "sample", "--text", "Request", "--outcome", "Tests pass", "--book", file}); err != nil {
		t.Fatal(err)
	}
	if err = status(t.Context(), file, &out); err != nil {
		t.Fatal(err)
	}
	var summary struct {
		Head                            string
		Seq, Slots                      int
		Quota                           map[string]int
		Projects, Requests, Tasks, Runs []json.RawMessage
	}
	if err = json.Unmarshal(out.Bytes(), &summary); err != nil || len(summary.Head) != 64 || summary.Seq != 2 || summary.Slots != 2 || summary.Quota["p"] != 38 || len(summary.Projects) != 1 || len(summary.Tasks) != 1 || len(summary.Runs) != 1 || len(summary.Requests) != 1 || strings.Contains(out.String(), "private") || !strings.Contains(out.String(), "visible title") {
		t.Fatalf("status projection %v", err)
	}
	if n, err := b.Count(); err != nil || n != summary.Seq {
		t.Fatal("write during status")
	}
	b.Close()
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err = status(t.Context(), file, &out); err != nil {
		t.Fatal(err)
	}
	later, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(original, later) {
		t.Fatal("read changed ledger")
	}
	// A corrupted copy must fail validation before emitting any output.
	copyPath := filepath.Join(filepath.Dir(file), "damaged.db")
	if err = os.WriteFile(copyPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("DROP TRIGGER immutable; UPDATE book_events SET sha256='bad' WHERE seq=1"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	out.Reset()
	if err = status(t.Context(), copyPath, &out); err == nil || !strings.Contains(err.Error(), "STATUS_CHAIN") || out.Len() != 0 {
		t.Fatal("accepted tampering", err)
	}
}

func TestManifestForms(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fleet")
	yaml := "slots: 3\nmemory_per_slot_mib: 1024\nprojects:\n  - project: one\n    repo: /repo\n    l1_cmd: npm test\n    scope_mode: warn\n  - policy:\n      project: two\n      repo: /repo2\n    l1_cmd: go test ./...\n    l3_cmd: make preview\n    check_timeout_seconds: 90\n    role_providers:\n      worker: [codex]\n    scope: [feature/]\n"
	write := func(data string) {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(yaml)
	var m manifest
	if err := readPolicy(file, &m); err != nil {
		t.Fatal(err)
	}
	a, b := m.Projects[0].policy(), m.Projects[1].policy()
	if m.Slots != 3 || m.SlotMiB != 1024 || a.Project != "one" || a.ScopeMode != "warn" || a.L1Cmd != "npm test" || b.Project != "two" || b.L1Cmd != "go test ./..." || b.L3Cmd != "make preview" || b.CheckSeconds != 90 || len(b.RoleProviders["worker"]) != 1 || b.Scope[0] != "feature/" {
		t.Fatal("lost enrollment settings")
	}
	for _, bad := range []string{yaml + "---\nslots: 9\n", yaml + "bogus: true\n", yaml + "slots: 2\n"} {
		write(bad)
		if readPolicy(file, new(manifest)) == nil {
			t.Fatal("invalid policy accepted")
		}
	}
	write(yaml)
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if readPolicy(file, new(manifest)) == nil {
		t.Fatal("shared policy")
	}
}

// The controller constructs the actual HTTPS request. No test dials a remote.
type stagedAPI struct {
	t     *testing.T
	calls int
	fail  string
}

func (a *stagedAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	a.t.Helper()
	a.calls++
	id := strings.TrimPrefix(req.URL.Path, "/repos/example/")
	private := id == "armwrestling-world-model"
	if req.Method != "GET" || req.URL.String() != "https://api.github.com/repos/example/"+id || stagedActions[id] == "" || (req.Header.Get("Authorization") != "") != private {
		a.t.Fatal("unexpected repository metadata request")
	}
	name, visibility := "example/"+id, "public"
	if private {
		visibility = "private"
	}
	remote := "https://github.com/" + name + ".git"
	res := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
	switch a.fail {
	case "visibility":
		visibility, private = "public", false
	case "identity":
		name = "other/" + id
	case "inconsistent":
		private = !private
	case "remote":
		remote = "https://github.com/other/" + id + ".git"
	case "redirect":
		res.StatusCode = http.StatusMovedPermanently
		res.Header.Set("Location", "https://example.invalid/")
	case "outage":
		return nil, book.ErrDenied
	}
	body := fmt.Sprintf(`{"full_name":%q,"clone_url":%q,"visibility":%q,"private":%t}`, name, remote, visibility, private)
	if a.fail == "duplicate" {
		body = `{"visibility":"public",` + body[1:]
	}
	res.Body = io.NopCloser(strings.NewReader(body))
	return res, nil
}

func (f stagedFleet) load(t *testing.T, api *stagedAPI) map[string]enrollment {
	t.Helper()
	var m manifest
	if err := readPolicy(f.output, &m); err != nil {
		t.Fatal(err)
	}
	result := map[string]enrollment{}
	for _, c := range m.Projects {
		c.Flat.Limits.Slots, c.Flat.Limits.SlotMiB = m.Slots, m.SlotMiB
		c.remoteAPI = api
		result[c.Flat.Project] = c
	}
	if len(result) != 10 {
		t.Fatalf("got %d projects", len(result))
	}
	return result
}

func TestPublicationFleetOpenSiteAndEnroll(t *testing.T) {
	f := stagePublicationFleet(t)
	t.Setenv("PARENT_ONLY", "not-for-hooks")
	api := &stagedAPI{t: t}
	projects := f.load(t, api)
	b, err := book.Open(filepath.Join(f.home, "book", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var sites []*site
	for id, c := range projects {
		action, publishing := stagedActions[id]
		c.Policy = c.policy() // portfolio's effective policy, including fleet limits
		s, err := openSite("portfolio", b, c, f.registry)
		if err != nil {
			t.Fatalf("openSite(%s): %v", id, err)
		}
		defer s.lock.Close()
		sites = append(sites, s)
		e := s.engine
		if s.project.Push != publishing || e.Publish != publishing || e.LocalMerge || e.PublishLocked == publishing || e.ScopeMode != "strict" {
			t.Fatalf("wrong effective policy for %s", id)
		}
		if !publishing {
			if e.Transport != nil || !e.PrivateOnly() || e.ReleaseBinding != "" || c.Native != nil || c.Hooks != nil {
				t.Fatal("local-only enrollment gained a release path")
			}
			continue
		}
		timeout := 60
		if id == "darkfactory" {
			timeout = 1
		} else if id == "music-restoration" {
			timeout = 300
		}
		base, err := runtime.Git(e.Repo, "rev-parse", "HEAD")
		pipeline, ok := e.Transport.(release.Pipeline)
		if err != nil || !ok || !pipeline.Valid() || pipeline.Binding.Remote != "https://github.com/example/"+id+".git" ||
			e.LastVerified != base || e.SmokeCmd != action || e.SmokeTimeoutSeconds != timeout || !e.VerifyRemote ||
			e.Adapter.(runtime.Gateway).Interactive.Machine != "isolated-core" || len(c.Hooks) != 4 || c.Hooks["push"] != "" {
			t.Fatalf("missing native bindings for %s", id)
		}
		if _, err := openSite("portfolio", b, c, f.registry); err == nil || !strings.HasPrefix(fault.Text(err, ""), "PROJECT_LOCK · ") {
			t.Fatalf("second owner for %s: %v", id, err)
		}
	}
	if api.calls != 8 {
		t.Fatalf("remote preflights=%d, want only the eight publishers", api.calls)
	}
	if err := enroll(b, sites); err != nil {
		t.Fatal(err)
	}
	state, err := b.View(0)
	if err != nil || state.Seq != 1 || len(state.Projects) != 10 {
		t.Fatal("initial enrollment was not atomic", err)
	}
	for _, s := range sites {
		if state.Projects[s.project.ID] != s.project {
			t.Fatal("project lost on enrollment")
		}
		if !s.project.Push {
			continue
		}
		sha := s.engine.LastVerified
		for _, stage := range []string{"ci", "deploy", "smoke", "rollback"} {
			if got, err := s.engine.Transport.Step(t.Context(), stage, sha); err != nil || got != sha {
				t.Fatalf("%s %s: %v", s.project.ID, stage, err)
			}
		}
	}
	if api.calls != 8*5 {
		t.Fatal("release stages did not re-observe visibility")
	}
	if err := b.Change(0, "prior", func(x *book.Tx) error {
		v := x.Projects[sites[0].project.ID]
		v.Channel, v.Base = "prior", "main"
		x.Put(v)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := enroll(b, sites); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := b.Count(); err != nil || n != 2 {
		t.Fatal("unchanged enrollment grew Book", n, err)
	}
	sites[0].project.Slots++
	if err := enroll(b, sites); err != nil {
		t.Fatal(err)
	}
	state, err = b.View(0)
	v := state.Projects[sites[0].project.ID]
	if err != nil || state.Seq != 3 || v.Channel != "prior" || v.Base != "main" || v.Slots != sites[0].project.Slots {
		t.Fatal("changed project or existing metadata lost", err)
	}
	sites[0].project.Space = "changed"
	if err := enroll(b, sites); err == nil {
		t.Fatal("space drift suppressed as identical")
	}
}

func TestPublicationOpenSiteRejectsOverrides(t *testing.T) {
	f := stagePublicationFleet(t)
	api := &stagedAPI{t: t}
	projects := f.load(t, api)
	base := projects["darkfactory"]
	for name, mutate := range map[string]func(*enrollment){
		"missing native":     func(c *enrollment) { c.Native = nil },
		"external isolation": func(c *enrollment) { c.ExternalIsolation = true },
		"custom runner":      func(c *enrollment) { c.Runner = "/usr/bin/true" },
		"missing terminal":   func(c *enrollment) { c.TerminalMachine = "" },
		"wrong terminal":     func(c *enrollment) { c.TerminalMachine = "other" },
		"local terminal":     func(c *enrollment) { c.TerminalMachine = c.Flat.Machine },
		"empty seat":         func(c *enrollment) { c.TerminalMachines = map[string]string{"pi": ""} },
		"wrong seat":         func(c *enrollment) { c.TerminalMachines = map[string]string{"agy": "other"} },
		"wrong machine":      func(c *enrollment) { c.Flat.Machine = "other" },
		"alternate owner":    func(c *enrollment) { c.Native.Remote = "https://github.com/other/darkfactory.git" },
		"unbound askpass":    func(c *enrollment) { c.Native.AskPass = "/usr/bin/true" },
		"repo hook":          func(c *enrollment) { c.Hooks["deploy"] = filepath.Join(c.Flat.Repo, "deploy") },
		"push hook":          func(c *enrollment) { c.Hooks["push"] = c.Hooks["ci"] },
		"missing hook":       func(c *enrollment) { delete(c.Hooks, "rollback") },
		"swapped hooks":      func(c *enrollment) { c.Hooks["ci"] = c.Hooks["smoke"] },
		"health fallback":    func(c *enrollment) { c.Native.HealthURL = "http://localhost/" },
		"cloud fallback":     func(c *enrollment) { c.Native.CloudProject, c.Native.Trigger = "cloud", "trigger" },
		"changed baseline":   func(c *enrollment) { c.Flat.LastVerified = strings.Repeat("b", 40) },
		"warn":               func(c *enrollment) { c.Flat.ScopeMode = "warn" },
		"locked":             func(c *enrollment) { c.Flat.PublishLocked = true },
		"locked shadow":      func(c *enrollment) { c.Policy = c.Flat; c.Flat.PublishLocked = true },
		"local merge":        func(c *enrollment) { c.Flat.LocalMerge = true },
		"unlisted":           func(c *enrollment) { c.Flat.Project = "demo" },
		"unverified":         func(c *enrollment) { c.Flat.VerifyRemote = false },
		"tool mount":         func(c *enrollment) { c.Tools = f.dir(c.Flat.Project) },
		"private native":     func(c *enrollment) { *c = projects["personal-intel"]; c.Native = base.Native },
		"private hooks":      func(c *enrollment) { *c = projects["optimization"]; c.Hooks = base.Hooks },
		"private unlock":     func(c *enrollment) { *c = projects["optimization"]; c.Flat.PublishLocked = false },
	} {
		t.Run(name, func(t *testing.T) {
			c, native := base, *base.Native
			c.Native, c.Hooks = &native, maps.Clone(base.Hooks)
			mutate(&c)
			if s, err := openSite("portfolio", nil, c, f.registry); s != nil || err == nil || api.calls != 0 {
				t.Fatalf("static denial reached work: %v calls=%d", err, api.calls)
			}
		})
	}
	model := projects["armwrestling-world-model"]
	for _, reason := range []string{"visibility", "identity", "inconsistent", "remote", "redirect", "duplicate", "outage"} {
		t.Run(reason, func(t *testing.T) {
			api.calls, api.fail = 0, reason
			_, err := openSite("portfolio", nil, model, f.registry)
			if err == nil || !strings.HasPrefix(fault.Text(err, ""), "RELEASE_REMOTE · ") || api.calls != 1 {
				t.Fatalf("expected one failed observation, got %v calls=%d", err, api.calls)
			}
		})
	}
	api.fail = ""
	s, err := openSite("portfolio", nil, model, f.registry)
	if err != nil {
		t.Fatal(err)
	}
	defer s.lock.Close()
	api.fail = "visibility"
	if _, err := s.engine.Transport.Step(t.Context(), "rollback", s.engine.LastVerified); err == nil {
		t.Fatal("stale private visibility authorized rollback")
	}
	api.fail, api.calls = "", 0
	if err := os.WriteFile(model.Hooks["smoke"], []byte("#!/bin/sh\necho \"$2\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.engine.Transport.Step(t.Context(), "smoke", s.engine.LastVerified); err == nil || api.calls != 0 {
		t.Fatal("tool drift reached transport")
	}
}

func TestPublicationPipelineRejectsSymlinkedAncestors(t *testing.T) {
	f := stagePublicationFleet(t)
	api := &stagedAPI{t: t}
	projects := f.load(t, api)
	link := filepath.Join(f.home, "release-link")
	if err := os.Symlink(f.dir("darkfactory"), link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		mutate    func(*enrollment) string
		skipCheck bool
	}{
		{"non-existent spool", func(c *enrollment) string {
			target := filepath.Join(link, "not-created-spool")
			c.Spool = target
			return target
		}, false},
		{"non-existent artifacts", func(c *enrollment) string {
			target := filepath.Join(link, "not-created-artifacts")
			c.Flat.Artifacts = target
			return target
		}, false},
		{"defaulted terminalroot", func(c *enrollment) string {
			target := c.Spool + ".ports"
			if err := os.Symlink(f.dir("darkfactory"), target); err != nil {
				t.Fatal(err)
			}
			c.TerminalRoot = ""
			return target
		}, true},
		{"raw traversal spool", func(c *enrollment) string {
			target := link + "/../not-created-traversal-spool"
			c.Spool = target
			return target
		}, true},
		{"raw traversal artifacts", func(c *enrollment) string {
			target := link + "/../not-created-traversal-artifacts"
			c.Flat.Artifacts = target
			return target
		}, true},
		{"raw traversal defaulted terminalroot", func(c *enrollment) string {
			c.Spool = link + "/../not-created-traversal-ports"
			c.TerminalRoot = ""
			return c.Spool + ".ports"
		}, true},
		{"raw traversal parent spool", func(c *enrollment) string {
			target := link + "/.."
			c.Spool = target
			return target
		}, true},
		{"relative spool", func(c *enrollment) string {
			target := "relative-not-created-spool"
			c.Spool = target
			return target
		}, false},
		{"relative artifacts", func(c *enrollment) string {
			target := "relative-not-created-artifacts"
			c.Flat.Artifacts = target
			return target
		}, false},
		{"relative terminalroot", func(c *enrollment) string {
			target := "relative-not-created-terminalroot"
			c.TerminalRoot = target
			return target
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := projects["darkfactory"]
			path := tc.mutate(&c)
			s, err := openSite("portfolio", nil, c, f.registry)
			if s != nil || err != errBinding || api.calls != 0 {
				t.Fatalf("symlinked ancestor accepted: %v calls=%d", err, api.calls)
			}
			if !tc.skipCheck {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("denied path was created or changed: %v", err)
				}
			}
		})
	}
}

type stalledObservationAPI struct{}

func (stalledObservationAPI) RoundTrip(*http.Request) (*http.Response, error) {
	time.Sleep(3 * time.Second)
	return nil, book.ErrDenied
}

func TestPublicationObserveTimeoutBounded(t *testing.T) {
	f := stagePublicationFleet(t)
	previous := observeTimeout
	observeTimeout = 150 * time.Millisecond
	defer func() { observeTimeout = previous }()
	api := &stagedAPI{t: t}
	t.Run("stalled observation", func(t *testing.T) {
		c := f.load(t, api)["darkfactory"]
		c.remoteAPI = stalledObservationAPI{}
		start := time.Now()
		s, err := openSite("portfolio", nil, c, f.registry)
		elapsed := time.Since(start)
		if s != nil || err == nil || !strings.HasPrefix(fault.Text(err, ""), "RELEASE_REMOTE · ") || elapsed > 2*time.Second || api.calls != 0 {
			t.Fatalf("stalled observation not bounded: err=%v elapsed=%v calls=%d", err, elapsed, api.calls)
		}
	})
	t.Run("hanging askpass", func(t *testing.T) {
		c := f.load(t, api)["armwrestling-world-model"]
		path := filepath.Join(f.dir("armwrestling-world-model"), "binding.json")
		pin := readCutoverFleet(t, path)
		body := []byte("#!/bin/sh\nexec sleep 8\n")
		if err := os.WriteFile(c.Native.AskPass, body, 0700); err != nil {
			t.Fatal(err)
		}
		pin["sha256"].(map[string]any)["askpass"] = fmt.Sprintf("%x", sha256.Sum256(body))
		writeCutoverJSON(t, path, pin)
		start := time.Now()
		s, err := openSite("portfolio", nil, c, f.registry)
		elapsed := time.Since(start)
		if s != nil || err == nil || !strings.HasPrefix(fault.Text(err, ""), "RELEASE_REMOTE · ") || elapsed > 2*time.Second || api.calls != 0 {
			t.Fatalf("hanging askpass not bounded: err=%v elapsed=%v calls=%d", err, elapsed, api.calls)
		}
	})
}

func TestPublicationYAMLKnownFields(t *testing.T) {
	f := stagePublicationFleet(t)
	original := readCutoverFile(t, f.output)
	parse := func(raw string) (manifest, error) {
		t.Helper()
		if err := os.WriteFile(f.output, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		var m manifest
		err := readPolicy(f.output, &m)
		return m, err
	}
	for _, tc := range [][2]string{
		{"smoke_timeout_seconds: 1\n", "smoke_timeout_seconds: 1.2\n"},
		{"smoke_timeout_seconds: 1\n", "smoke_timeout_seconds: 0\n"},
		{"smoke_timeout_seconds: 1\n", "smoke_timeout_seconds: null\n"},
		{"verify_remote: true", "verify_remote: yes"},
		{"verify_remote: true", "verify_remote: true\n    verify_remote: false"},
		{"verify_remote: true", "observe_remote: true"},
		{"publish_locked: false", "publish_locked: true"},
		{"publish_locked: true", "publish_locked: false"},
		{"local_merge: false", ""},
		{`scope_mode: "strict"`, `scope_mode: "warn"`},
		{`"factory-live"`, `"factory-live; echo"`},
		{`"stage-2"`, `"stage-0"`},
		{`"askpass":`, `"health_url": "", "askpass":`},
		{`"deploy":`, `"push":`},
		{`"rollback":`, `"rollback": "x", "rollback":`},
		{`"remote":`, `"visibility": "private", "remote":`},
		{"publish: true", "publish: true\n    policy: {project: darkfactory, publish_locked: true}"},
		{"publish: true", "<<: {publish: true}"},
	} {
		bad := strings.Replace(original, tc[0], tc[1], 1)
		if _, err := parse(bad); bad == original || err == nil {
			t.Errorf("ambiguous or incomplete YAML accepted: %q → %q", tc[0], tc[1])
		}
	}
	m, err := parse(strings.Replace(original, "    smoke_timeout_seconds: 1\n", "", 1))
	if err != nil || m.Projects[0].policy().SmokeTimeoutSeconds != 60 {
		t.Fatal("missing timeout must default to 60", err)
	}
	m, err = parse("projects:\n  - project: optimization\n    scope_mode: warn\n    publish: false\n  - policy: {project: legacy, scope_mode: warn}\n")
	if err != nil || !m.Projects[0].policy().PublishLocked || m.Projects[0].policy().ScopeMode != "strict" || m.Projects[1].policy().ScopeMode != "warn" {
		t.Fatal("legacy non-publishing enrollment not preserved", err)
	}
}

func TestOpenSiteBillingModes(t *testing.T) {
	// Interactive enrollment validates the test executable itself. As in
	// cutoverFixture, do not rely on the build host's umask being 0022.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(exe, 0755); err != nil {
		t.Fatal(err)
	}
	d := t.TempDir()
	repo := filepath.Join(d, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(d, "registry")
	if err := os.WriteFile(registry, fmt.Appendf(nil, `{"herdr-app":{"value":{"spaces":[{"id":"space","name":"demo","folder":%q}]}}}`, repo), 0600); err != nil {
		t.Fatal(err)
	}
	const paid = "pi/deepseek-v4.1-flash"
	const free = "pi/deepseek-v4.1-flash-free"
	file := filepath.Join(d, "fleet")
	config := fmt.Sprintf(`project: demo
repo: %s
home: %s
root: %s
machine: lab
spool: %s
rank: 1
l1_cmd: go test ./...
limits: {slots: 1, slotmib: 16}
seats:
  - {provider: pi, family: deepseek, model: deepseek-v4.1-flash}
  - {provider: pi, family: deepseek, model: deepseek-v4.1-flash-free}
billing_modes:
  %s: subscription
  %s: free
`, repo, d, t.TempDir(), filepath.Join(d, "spool"), paid, free)
	if err := os.WriteFile(file, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var base enrollment
	if err := readPolicy(file, &base); err != nil {
		t.Fatal(err)
	}
	conflict := base
	conflict.Policy = base.Flat
	conflict.Policy.BillingModes = map[string]string{paid: "metered"}
	if _, err := openSite("portfolio", nil, conflict, registry); !strings.HasPrefix(fault.Text(err, "DENIED"), "BILLING_MODE · ") {
		t.Fatalf("ambiguous flat and nested billing policies: %v", err)
	}
	for _, tc := range []struct {
		name, seat, mode, code string
		bound, capMicro        int
		interactive            bool
	}{
		{"prepaid", paid, "subscription", "", 0, 0, true},
		{"legacy", paid, "", "", 3, 3, false},
		{"metered", paid, "metered", "", 3, 3, false},
		{"invalid", paid, "other", "BILLING_MODE", 0, 0, true},
		{"unenrolled", "pi/other", "subscription", "BILLING_MODE", 0, 0, true},
		{"paid_as_free", paid, "free", "BILLING_MODE", 0, 0, true},
		{"missing_bound", paid, "metered", "COST_CAP", 0, 3, false},
		{"interactive_metered", paid, "metered", "COST_CAP", 0, 0, true},
		{"interactive_per_call", paid, "subscription", "COST_CAP", 1, 1, true},
		{"over_cap", paid, "metered", "COST_CAP", 4, 3, false},
		{"negative_bound", paid, "metered", "COST_CAP", -1, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			if !tc.interactive {
				c.Runner = "/usr/bin/true"
			}
			if tc.name != "prepaid" {
				c.Flat.BillingModes = map[string]string{tc.seat: tc.mode, free: "free"}
			}
			c.Flat.CapMicro, c.Flat.CallCosts = tc.capMicro, map[string]int{paid: tc.bound}
			if tc.name == "metered" {
				// Fleet limits can be nested while billing_modes is flat.
				c.Policy, c.Flat = c.Flat, engine.Policy{BillingModes: c.Flat.BillingModes}
				c.Policy.BillingModes = nil
			}
			s, err := openSite("portfolio", nil, c, registry)
			if s != nil {
				defer s.lock.Close()
			}
			if tc.code != "" {
				if s != nil || !strings.HasPrefix(fault.Text(err, "DENIED"), tc.code+" · ") {
					t.Fatalf("want %s before transport, got %v", tc.code, err)
				}
				return
			}
			if err != nil || s.engine.BillingModes[paid] != tc.mode || s.engine.BillingModes[free] != "free" ||
				s.engine.CallCosts[paid] != tc.bound || s.engine.CapMicro != tc.capMicro {
				t.Fatal("trusted billing policy lost or changed", err)
			}
		})
	}
}

func TestOperatorDiagnostics(t *testing.T) {
	for _, tc := range []struct{ cmd, code string }{
		{"run --portfolio", "FLEET_FLAGS"},
		{"run --portfolio --fleet data --book DB --dry-run", "CLI_MODE"},
		{"status --book missing --json --write", "STATUS_FLAGS"},
		{"status --book missing --json", "STATUS_BOOK"},
		{"request", "BOOK_REQUIRED"},
		{"run --nonexistent=private" + "@" + "example.invalid", "CLI_FLAGS"},
		{"submit --run unrelated --sha wrong", "RUN_ENV"},
		{"status --book missing --json --profile quick", "CLI_MODE"},
		{"unknown", "CLI_COMMAND"},
	} {
		err := run(t.Context(), strings.Fields(tc.cmd))
		detail := fault.Text(err, "DENIED")
		if err == nil || !strings.HasPrefix(detail, tc.code+" · ") || book.Sensitive(detail) {
			t.Error(tc.code, detail)
		}
	}
}

func TestRequestProfilesCLI(t *testing.T) {
	file := filepath.Join(t.TempDir(), "private", "book.db")
	b, err := book.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(1, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "sample", Name: "Sample", Rank: 1, Slots: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Close()

	// Invalid profile fails closed.
	err = run(t.Context(), []string{"request", "--write", "--book", file, "--project", "sample", "--text", "Bad", "--outcome", "Ok", "--profile", "turbo"})
	if err == nil || !strings.HasPrefix(fault.Text(err, "DENIED"), "REQUEST_PROFILE · ") {
		t.Fatalf("invalid profile err=%v", err)
	}

	// All 4 declarative profiles succeed and appear in status --json.
	for _, prof := range []string{"quick", "feature", "hardened", "research"} {
		if err := run(t.Context(), []string{"request", "--write", "--book", file, "--project", "sample", "--text", "Task " + prof, "--outcome", "Green", "--profile", prof}); err != nil {
			t.Fatalf("profile %s failed: %v", prof, err)
		}
	}
	var out bytes.Buffer
	if err := status(t.Context(), file, &out); err != nil {
		t.Fatal(err)
	}
	var summary struct {
		Requests []struct {
			ID      string `json:"id"`
			Profile string `json:"profile"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil || len(summary.Requests) != 4 {
		t.Fatalf("unexpected requests: err=%v body=%s", err, out.String())
	}
	want := []string{"quick", "feature", "hardened", "research"}
	for i, r := range summary.Requests {
		if r.Profile != want[i] {
			t.Errorf("request %s profile=%q want %q", r.ID, r.Profile, want[i])
		}
	}
}

func TestRequestOmittedProfileResolvesProjectDefaultCLI(t *testing.T) {
	file := filepath.Join(t.TempDir(), "private", "book.db")
	b, err := book.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(1, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "hilbert-agent", Name: "Hilbert", DefaultProfile: book.ProfileHardened, Rank: 1, Slots: 2})
		x.Put(book.Project{ID: "personal-intel", Name: "Personal Intel", DefaultProfile: book.ProfileHardened, Rank: 2, Slots: 1})
		x.Put(book.Project{ID: "legacy-proj", Name: "Legacy", Rank: 3, Slots: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Close()

	// Omitting --profile MUST resolve to project DefaultProfile (hardened for hilbert-agent & personal-intel; feature for legacy).
	for _, tc := range []struct{ project, want string }{
		{"hilbert-agent", book.ProfileHardened},
		{"personal-intel", book.ProfileHardened},
		{"legacy-proj", book.ProfileFeature},
	} {
		if err := run(t.Context(), []string{"request", "--write", "--book", file, "--project", tc.project, "--text", "Default profile for " + tc.project, "--outcome", "Green"}); err != nil {
			t.Fatalf("omitted profile request for %s failed: %v", tc.project, err)
		}
	}
	// Explicit --profile still overrides project default.
	if err := run(t.Context(), []string{"request", "--write", "--book", file, "--project", "hilbert-agent", "--text", "Explicit override", "--outcome", "Green", "--profile", "quick"}); err != nil {
		t.Fatalf("explicit profile override failed: %v", err)
	}

	b2, err := book.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	st, err := b2.View(0)
	if err != nil {
		t.Fatal(err)
	}
	wantByID := map[string]string{
		"R1": book.ProfileHardened,
		"R2": book.ProfileHardened,
		"R3": book.ProfileFeature,
		"R4": book.ProfileQuick,
	}
	for id, want := range wantByID {
		if got := st.Requests[id].Profile; got != want {
			t.Errorf("request %s (%s) profile=%q, want %q", id, st.Requests[id].Project, got, want)
		}
	}
}

func TestDarkfactoryFleetPiPersistentConfigAndHardenedGuard(t *testing.T) {
	cutoverDir, err := filepath.Abs(filepath.Join("..", "..", "ops", "cutover"))
	if err != nil {
		t.Fatal(err)
	}
	fleetJSONPath := filepath.Join(cutoverDir, "fleet-prod.json")
	genScript := filepath.Join(cutoverDir, "generate-fleet.sh")

	fakeHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outYAML := filepath.Join(fakeHome, ".config", "df3", "fleet-prod.yaml")
	genCmd := exec.CommandContext(t.Context(), "bash", genScript,
		"--input", fleetJSONPath, "--home", fakeHome, "--mkdirs", "--output", outYAML)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("generate-fleet.sh failed: %v\n%s", err, out)
	}

	var m manifest
	if err := readPolicy(outYAML, &m); err != nil {
		t.Fatalf("readPolicy failed on generated fleet-prod.yaml: %v", err)
	}
	wantSeats := []runtime.Seat{
		{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"},
		{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
		{Provider: "agy", Family: "google", Model: "gemini-4-neon"},
		{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash"},
		{Provider: "agy", Family: "google", Model: "gemini-helium"},
	}
	wantProviders := map[string][]string{
		"teamlead":    {"agy/gemini-4-neon"},
		"worker":      {"codex", "pi/deepseek-v4.1-flash", "agy/gemini-helium"},
		"critic":      {"agy/claude-opus-5.5", "pi/deepseek-v4.1-flash", "agy/gemini-helium"},
		"spec_critic": {"agy/claude-opus-5.5", "pi/deepseek-v4.1-flash", "agy/gemini-helium"},
		"spec_review": {"agy/claude-opus-5.5", "codex", "pi/deepseek-v4.1-flash", "agy/gemini-helium"},
		"arbiter":     {"agy/claude-opus-5.5", "codex", "agy/gemini-4-neon"},
	}
	wantAgy := filepath.Join(fakeHome, ".local", "bin", "agy-persistent")
	byID := map[string]enrollment{}
	for _, c := range m.Projects {
		p := c.policy()
		byID[p.Project] = c
		if !reflect.DeepEqual(p.Seats, wantSeats) {
			t.Errorf("%s seats = %+v, want %+v", p.Project, p.Seats, wantSeats)
		}
		if !reflect.DeepEqual(p.RoleProviders, wantProviders) {
			t.Errorf("%s active pools = %v, want %v", p.Project, p.RoleProviders, wantProviders)
		}
		if c.AgyPersistBin != wantAgy {
			t.Errorf("%s agy_persist_bin = %q, want %q", p.Project, c.AgyPersistBin, wantAgy)
		}
		// Quick jobs opt out at runtime, not via a fleet override.
		if p.DefaultProfile != book.ProfileHardened && p.CodexBackend != runtime.CodexBackendPiPersistent {
			t.Errorf("%s codex_backend = %q, want %q", p.Project, p.CodexBackend, runtime.CodexBackendPiPersistent)
		}
	}

	df, ok := byID["darkfactory"]
	if !ok {
		t.Fatal("generated fleet missing darkfactory")
	}
	if df.policy().DefaultProfile != book.ProfileFeature {
		t.Fatalf("darkfactory default_profile = %q, want feature", df.policy().DefaultProfile)
	}
	if !strings.HasSuffix(df.TerminalBin, filepath.Join(".local", "bin", "dfc")) {
		t.Fatalf("darkfactory terminal_bin = %q, want suffix .local/bin/dfc", df.TerminalBin)
	}
	if !strings.HasSuffix(df.PiRunnerBin, filepath.Join(".agents", "bin", "pi-runner")) {
		t.Fatalf("darkfactory pi_runner_bin = %q, want suffix .agents/bin/pi-runner", df.PiRunnerBin)
	}
	if !strings.HasSuffix(df.PiCodexBin, filepath.Join(".agents", "bin", "pi-codex")) {
		t.Fatalf("darkfactory pi_codex_bin = %q, want suffix .agents/bin/pi-codex", df.PiCodexBin)
	}
	for _, hardenedProj := range []string{"hilbert-agent", "personal-intel"} {
		hp, ok := byID[hardenedProj]
		if !ok {
			t.Fatalf("generated fleet missing %s", hardenedProj)
		}
		if p := hp.policy(); p.DefaultProfile != book.ProfileHardened || p.CodexBackend != runtime.CodexBackendCodex {
			t.Fatalf("%s profile/backend = %s/%s, want hardened/codex", hardenedProj, p.DefaultProfile, p.CodexBackend)
		}
	}

	// Verify generate-fleet.sh rejects hardened project with codex_backend="pi-persistent" when external_sandbox=false.
	rawFleet, err := os.ReadFile(fleetJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rawFleet, &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc["default_codex_backend"]; got != runtime.CodexBackendPiPersistent {
		t.Fatalf("default_codex_backend = %v, want %q", got, runtime.CodexBackendPiPersistent)
	}
	for _, item := range doc["projects"].([]any) {
		pm := item.(map[string]any)
		if pm["project"] == "hilbert-agent" {
			pm["codex_backend"] = "pi-persistent"
		}
	}
	badFleetBytes, _ := json.Marshal(doc)
	badFleetPath := filepath.Join(fakeHome, "bad-hardened-fleet.json")
	if err := os.WriteFile(badFleetPath, badFleetBytes, 0600); err != nil {
		t.Fatal(err)
	}
	badCmd := exec.CommandContext(t.Context(), "bash", genScript, "--validate-only", "--input", badFleetPath)
	if out, err := badCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "hardened project hilbert-agent") {
		t.Fatalf("expected generate-fleet.sh to reject hardened pi-persistent without external_sandbox, got err=%v out=%s", err, out)
	}
}

func TestPortfolioDaemonManifestOpenCodeQuotaCollectorRefresh(t *testing.T) {
	dir := t.TempDir()
	feedPath := filepath.Join(dir, "opencode-usage.json")
	manifestPath := filepath.Join(dir, "fleet-prod.yaml")
	yamlBody := fmt.Sprintf("slots: 1\nmemory_per_slot_mib: 256\nquota:\n  opencode:\n    file: %s\nprojects: []\n", feedPath)
	if err := os.WriteFile(manifestPath, []byte(yamlBody), 0600); err != nil {
		t.Fatal(err)
	}

	var m manifest
	if err := readPolicy(manifestPath, &m); err != nil {
		t.Fatalf("readPolicy failed: %v", err)
	}
	probe, ok := m.Quota["opencode"]
	if !ok || probe.File != feedPath {
		t.Fatalf("manifest quota.opencode probe = %+v, want file %q", m.Quota, feedPath)
	}

	b, err := book.Open(filepath.Join(dir, "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	seats := []runtime.Seat{
		{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash"},
		{Provider: "pi", Family: "deepseek", Model: "deepseek-v4-pro"},
	}
	c := engine.Collector{Book: b, Probes: m.Quota, Seats: seats}

	writeFeed := func(body string, modTime time.Time) {
		t.Helper()
		if err := os.WriteFile(feedPath, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if !modTime.IsZero() {
			if err := os.Chtimes(feedPath, modTime, modTime); err != nil {
				t.Fatal(err)
			}
		}
	}
	completeBody := func(at time.Time) string {
		return fmt.Sprintf(`{"at":%d,"usage":{"rolling":{"percent":12},"weekly":{"percent":28},"monthly":{"percent":40}}}`, at.UnixMilli())
	}
	checkQuota := func(t *testing.T, available bool) {
		t.Helper()
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatalf("Refresh failed: %v", err)
		}
		st, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		path, err := telemetry.BookStorePath(b)
		if err != nil {
			t.Fatal(err)
		}
		verified, err := telemetry.VerifiedSubscriptions(t.Context(), path, "", seats, time.Now().UnixMilli(), 900_000)
		if err != nil {
			t.Fatal(err)
		}
		for _, seat := range seats {
			id := seat.Provider + "/" + seat.Model
			if _, exists := st.Signals["subscription:"+id]; exists {
				t.Fatalf("recurring subscription in Book for %s", id)
			}
			v, ok := verified[id]
			if ok != available || ok && (v.Remaining == nil || *v.Remaining != 60) {
				t.Fatalf("%s verified=%t want available=%t with 60%%", id, ok, available)
			}
		}
	}

	// Complete non-100% three-window feed: min(100-12, 100-28, 100-40) = 60.
	writeFeed(completeBody(time.Now()), time.Time{})
	checkQuota(t, true)

	// Each partial/stale/corrupt feed must invalidate both paid seats.
	for _, tc := range []struct {
		name  string
		write func()
	}{
		{"partial_rolling_only", func() {
			writeFeed(fmt.Sprintf(`{"at":%d,"usage":{"rolling":{"percent":12}}}`, time.Now().UnixMilli()), time.Time{})
		}},
		{"stale_body", func() {
			writeFeed(completeBody(time.Now().Add(-10*time.Minute)), time.Time{})
		}},
		{"stale_mtime", func() {
			old := time.Now().Add(-10 * time.Minute)
			writeFeed(completeBody(time.Now()), old)
		}},
		{"corrupt_json", func() {
			writeFeed(`{"at":`, time.Time{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFeed(completeBody(time.Now()), time.Now())
			checkQuota(t, true)
			tc.write()
			checkQuota(t, false)
		})
	}
}
