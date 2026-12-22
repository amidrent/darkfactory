package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	baseSHA      = strings.Repeat("b", 40)
	candidateSHA = strings.Repeat("a", 40)
	revertSHA    = strings.Repeat("c", 40)
)

// Re-exec the test binary as an offline site adapter. No scripts, network,
// host credentials, real installations or production services are involved.
func TestMain(m *testing.M) {
	switch os.Args[0] {
	case "observe", "cabinet-read":
		os.Exit(fixtureTool(os.Args[0], os.Args[1:]))
	case "fixture-supervisor":
		os.Exit(fixtureSupervisor())
	case "fixture-service":
		io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fixtureTool(name string, args []string) int {
	if len(os.Environ()) != 0 || len(args) == 0 {
		return 1
	}
	switch args[0] {
	case "overflow":
		os.Stdout.Write(bytes.Repeat([]byte{'x'}, limit+1))
	case "diagnostics":
		os.Stderr.Write(bytes.Repeat([]byte{'x'}, limit+1))
	case "wait":
		time.Sleep(time.Minute)
	case "failed":
		io.WriteString(os.Stdout, candidateSHA)
		return 1
	default:
		if name == "observe" && len(args) == 1 && validDigest(args[0]) {
			json.NewEncoder(os.Stdout).Encode(fields{
				"nonce": args[0], "clone_url": "https://github.com/example/bsu-cabinet-skill.git",
				"full_name": "example/bsu-cabinet-skill", "ref": "refs/heads/main", "sha": candidateSHA,
				"visibility": "public", "private": false, "redirects": 0,
			})
		} else if name == "cabinet-read" && slices.Equal(args, []string{"load", "--read-only", "--non-personal"}) {
			data, err := os.ReadFile("fixture-reply")
			if err != nil {
				return 1
			}
			os.Stdout.Write(data)
		} else {
			return 1
		}
	}
	return 0
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	must(t, err)
	return data
}

func write(t *testing.T, path string, data []byte, mode os.FileMode) string {
	t.Helper()
	must(t, os.WriteFile(path, data, mode))
	return digest(data)
}

type fixture struct {
	home, dir, other string
	b                binding
	m                manifest
	primary          []byte
	signer           ed25519.PrivateKey
}

func newFixture(t *testing.T, project string) *fixture {
	t.Helper()
	// Keep Unix socket paths short even under deeply nested subtest names.
	home, err := os.MkdirTemp("", "rh-")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(home) })
	dir := filepath.Join(home, ".config", "df", "release-bindings", project)
	repo := filepath.Join(home, "repo")
	must(t, os.MkdirAll(dir, 0700))
	must(t, os.Mkdir(repo, 0700))
	pub, signer, err := ed25519.GenerateKey(nil)
	must(t, err)
	f := &fixture{home: home, dir: dir, signer: signer, other: filepath.Join(home, "secondary"), primary: []byte("installed candidate")}
	f.b = binding{
		ID: "site-1", Project: project, Repo: repo, Owner: "example", Remote: "https://github.com/example/" + project + ".git",
		Branch: "main", Visibility: "public", Machine: "controller", TerminalMachine: "isolated-core", LastVerified: baseSHA,
		SHA256: map[string]string{},
	}
	f.m = manifest{
		Task: "T01", Attempt: "A1", Candidate: candidateSHA, ActivationKey: hex.EncodeToString(pub), L1SHA256: digest([]byte("passed")),
		Revision: filepath.Join(home, "revision"), Primary: filepath.Join(home, "primary"), Tools: map[string]string{}, Probe: map[string]string{},
	}
	switch project {
	case "music-restoration":
		f.b.Branch = "master"
		f.m.Probe["reference"] = write(t, filepath.Join(dir, "reference.pcm"), make([]byte, 32000), 0600)
		fallthrough
	case "autoresearcher":
		f.m.Probe["baseline"], f.m.Probe["candidate"] = digest([]byte("old result")), digest([]byte("result"))
	case "lh-interview-coach":
		f.m.Probe["listener"] = digest([]byte("unchanged listener"))
	case "armwrestling-world-model":
		f.b.Visibility = "private"
	case "darkfactory":
		f.primary, err = os.ReadFile("/proc/self/exe")
		must(t, err)
	}
	for _, name := range []string{"ci", "deploy", "rollback", "smoke", "askpass"} {
		f.b.SHA256[name] = write(t, filepath.Join(dir, name), []byte(name), 0700)
	}
	for _, name := range []string{"observe", "checks", registry[project].name} {
		f.m.Tools[name] = write(t, filepath.Join(dir, name), []byte(name), 0700)
	}
	f.b.Artifacts = f.install(t, baseSHA)
	f.m.Artifacts = f.install(t, candidateSHA)
	f.save(t)
	return f
}

func (f *fixture) install(t *testing.T, sha string) map[string]string {
	t.Helper()
	data := f.primary
	if sha == baseSHA {
		data = []byte("previous release")
	}
	return map[string]string{
		f.m.Revision: write(t, f.m.Revision, []byte(sha+"\n"), 0600),
		f.m.Primary:  write(t, f.m.Primary, data, 0600),
		f.other:      write(t, f.other, []byte("asset-"+sha), 0600),
	}
}

func (f *fixture) save(t *testing.T) {
	t.Helper()
	f.m.BindingSHA256 = write(t, filepath.Join(f.dir, "binding.json"), encode(t, f.b), 0600)
	write(t, filepath.Join(f.dir, "site.json"), encode(t, f.m), 0600)
}

func (f *fixture) load(t *testing.T) *hook {
	t.Helper()
	h, err := load(f.home, f.dir)
	must(t, err)
	return h
}

func TestControllerCLIAndPinnedExec(t *testing.T) {
	f := newFixture(t, "bsu-cabinet-skill")
	exe, err := os.ReadFile("/proc/self/exe")
	must(t, err)
	for _, name := range []string{"observe", "cabinet-read"} {
		f.m.Tools[name] = write(t, filepath.Join(f.dir, name), exe, 0700)
	}
	f.save(t)
	t.Setenv("PARENT_ONLY", "not-for-probes")
	t.Setenv("PATH", f.b.Repo)
	reply := fields{"sha": candidateSHA, "healthy": true, "loaded": true, "personal": false, "submissions": 0, "skill_sha256": f.m.Artifacts[f.m.Primary]}
	write(t, filepath.Join(f.dir, "fixture-reply"), encode(t, reply), 0600)
	invoke := func(want bool, stage string, args ...string) {
		t.Helper()
		var out bytes.Buffer
		ok := serve(t.Context(), f.home, filepath.Join(f.dir, stage), args, &out)
		if ok != want || ok && out.String() != candidateSHA+"\n" || !ok && out.Len() != 0 {
			t.Fatalf("stage %q: success=%v stdout bytes=%d", stage, ok, out.Len())
		}
	}
	invoke(true, "smoke", "cabinet-read", candidateSHA)
	invoke(false, "smoke", "cabinet-read")
	invoke(false, "smoke", "cabinet-read", candidateSHA, "extra")
	invoke(false, "smoke", "cabinet-read; exit", candidateSHA)
	invoke(false, "smoke", "catalog-read", candidateSHA)
	invoke(false, "smoke", "cabinet-read", strings.ToUpper(candidateSHA))
	invoke(false, "smoke", "cabinet-read", strings.Repeat("0", 40))
	invoke(false, "smoke", "cabinet-read", candidateSHA+"\n")
	invoke(false, "ci", "cabinet-read", candidateSHA)
	invoke(false, "deploy", "deploy", baseSHA)
	invoke(false, "rollback", "rollback", candidateSHA)
	invoke(false, "push", "push", candidateSHA)
	write(t, filepath.Join(f.dir, "fixture-reply"), []byte(candidateSHA), 0600)
	invoke(false, "smoke", "cabinet-read", candidateSHA)

	h := f.load(t)
	for _, op := range []string{"failed", "overflow", "diagnostics", "wait"} {
		timeout := 5 * time.Second
		if op == "wait" {
			timeout = 50 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		data, err := h.command(ctx, "observe", op)
		cancel()
		if err == nil || data != nil {
			t.Errorf("accepted helper %s", op)
		}
	}
	replacement := filepath.Join(f.dir, "replacement")
	write(t, replacement, []byte("changed"), 0700)
	must(t, os.Rename(replacement, filepath.Join(f.dir, "observe")))
	if _, err := h.command(t.Context(), "observe", nonce()); err == nil {
		t.Error("changed executable accepted after loading")
	}
}

func TestClosedBindingAndTargetManifest(t *testing.T) {
	for name, change := range map[string]func(*fixture){
		"wrong project":     func(f *fixture) { f.b.Project = "hilbert-agent" },
		"wrong visibility":  func(f *fixture) { f.b.Visibility = "private" },
		"wrong branch":      func(f *fixture) { f.b.Branch = "master" },
		"remote alias":      func(f *fixture) { f.b.Remote = "origin" },
		"owner":             func(f *fixture) { f.b.Owner = "Other" },
		"same core":         func(f *fixture) { f.b.TerminalMachine = strings.ToUpper(f.b.Machine) },
		"local core":        func(f *fixture) { f.b.TerminalMachine = "localhost" },
		"bad id":            func(f *fixture) { f.b.ID = "../binding" },
		"bad task":          func(f *fixture) { f.m.Task = "-flag" },
		"repo overlap":      func(f *fixture) { f.b.Repo = f.home },
		"no baseline":       func(f *fixture) { f.b.LastVerified = "" },
		"same candidate":    func(f *fixture) { f.m.Candidate = f.b.LastVerified },
		"no L1":             func(f *fixture) { f.m.L1SHA256 = strings.Repeat("0", 64) },
		"unapproved helper": func(f *fixture) { f.m.Tools["../extra"] = f.m.Tools["observe"] },
		"unpinned helper":   func(f *fixture) { delete(f.m.Tools, "checks") },
		"bad hook digest":   func(f *fixture) { f.b.SHA256["ci"] = f.b.SHA256["deploy"] },
		"wrong pins":        func(f *fixture) { f.m.Probe["command"] = "not a command" },
		"missing artifact":  func(f *fixture) { delete(f.m.Artifacts, f.other) },
		"stale marker":      func(f *fixture) { f.m.Artifacts[f.m.Revision] = f.b.Artifacts[f.m.Revision] },
		"marker alone":      func(f *fixture) { f.m.Primary = f.m.Revision },
		"checkout target": func(f *fixture) {
			path := filepath.Join(f.b.Repo, "source")
			f.b.Artifacts[path], f.m.Artifacts[path] = f.b.Artifacts[f.other], f.m.Artifacts[f.other]
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "agent-catalog")
			change(f)
			f.save(t)
			if _, err := load(f.home, f.dir); err == nil {
				t.Fatal("accepted invalid service configuration")
			}
		})
	}
	for _, project := range []string{"personal-intel", "optimization", "moml-course", "lab", "Darkfactory"} {
		if _, err := load(t.TempDir(), project); err == nil {
			t.Fatalf("accepted %s", project)
		}
	}
}

func TestUnsafeInstalledTargets(t *testing.T) {
	for _, kind := range []string{"symlink", "ancestor", "hardlink", "writable", "directory"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, "agent-catalog")
			path := f.other
			if kind == "ancestor" {
				parent := filepath.Join(f.home, "installed")
				must(t, os.Mkdir(parent, 0700))
				path = filepath.Join(parent, "asset")
				must(t, os.Rename(f.other, path))
				for _, pins := range []map[string]string{f.b.Artifacts, f.m.Artifacts} {
					pins[path] = pins[f.other]
					delete(pins, f.other)
				}
				f.save(t)
			}
			h := f.load(t)
			switch kind {
			case "symlink":
				must(t, os.Rename(path, path+".other"))
				must(t, os.Symlink(path+".other", path))
			case "ancestor":
				parent := filepath.Dir(path)
				must(t, os.Rename(parent, parent+".other"))
				must(t, os.Symlink(parent+".other", parent))
			case "hardlink":
				must(t, os.Link(path, path+".other"))
			case "writable":
				must(t, os.Chmod(path, 0666))
			case "directory":
				must(t, os.Rename(path, path+".other"))
				must(t, os.Mkdir(path, 0700))
			}
			if _, err := load(f.home, f.dir); err == nil || h.safeTargets() || h.installed(candidateSHA) {
				t.Fatal("unsafe target accepted at enrollment or after drift")
			}
		})
	}
}

func TestAmbiguousOrUnprotectedInputs(t *testing.T) {
	for _, name := range []string{"binding.json", "site.json"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "music-restoration")
			path := filepath.Join(f.dir, name)
			raw := string(privateJSON(f.dir, name))
			for _, bad := range []string{
				raw + "{}", raw + strings.Repeat(" ", limit), `{"unknown":true,` + raw[1:],
				`{"artifacts":{},` + raw[1:], strings.Replace(raw, `"artifacts":{`, `"artifacts":{"x":"1","X":"2",`, 1),
				strings.Replace(raw, `"artifacts"`, `"Artifacts"`, 1), strings.Replace(raw, `"artifacts"`, `"other"`, 1),
			} {
				pin := write(t, path, []byte(bad), 0600)
				if name == "binding.json" {
					f.m.BindingSHA256 = pin
					write(t, filepath.Join(f.dir, "site.json"), encode(t, f.m), 0600)
				}
				if _, err := load(f.home, f.dir); err == nil {
					t.Fatal("accepted malformed or ambiguous JSON")
				}
			}
		})
	}
	for _, name := range []string{"site.json", "binding.json", "observe", "smoke", "askpass", "catalog-read"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "agent-catalog")
			path := filepath.Join(f.dir, name)
			deny := func() {
				t.Helper()
				if _, err := load(f.home, f.dir); err == nil {
					t.Fatal("accepted unsafe path")
				}
			}
			st, err := os.Stat(path)
			must(t, err)
			must(t, os.Chmod(path, 0777))
			deny()
			must(t, os.Chmod(path, st.Mode()))
			must(t, os.Link(path, path+".link"))
			deny()
			must(t, os.Remove(path))
			must(t, os.Symlink(path+".link", path))
			deny()
		})
	}
	f := newFixture(t, "agent-catalog")
	write(t, filepath.Join(f.dir, "binding.json"), append(encode(t, f.b), '\n'), 0600)
	if _, err := load(f.home, f.dir); err == nil {
		t.Fatal("site.json did not bind the exact enrollment bytes")
	}
	f.save(t)
	must(t, os.Chmod(filepath.Dir(f.dir), 0755))
	if _, err := load(f.home, f.dir); err == nil {
		t.Fatal("public root accepted")
	}
}
