package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"
)

// Only the external observations are simulated. The binding, all installed
// artifacts (including the running executable), digests and receipts are real.
type observations struct {
	*hook
	head, revision string
	calls          [][]string
	change         func(string, fields)
}

func observeFixture(t *testing.T, f *fixture) *observations {
	o := &observations{hook: f.load(t), head: candidateSHA, revision: candidateSHA}
	o.run = o.reply
	return o
}

func (o *observations) reply(_ context.Context, name string, args ...string) ([]byte, error) {
	o.calls = append(o.calls, append([]string{name}, args...))
	primary := o.artifacts(o.revision)[o.site.Primary]
	pin := o.site.Probe["candidate"]
	if o.revision == baseSHA {
		pin = o.site.Probe["baseline"]
	}
	var v fields
	switch name {
	case "observe":
		v = fields{"nonce": args[0], "full_name": "example/" + o.base.Project, "clone_url": o.base.Remote,
			"visibility": o.base.Visibility, "private": o.base.Visibility == "private", "redirects": 0, "ref": "refs/heads/" + o.base.Branch, "sha": o.head}
	case "checks":
		v = fields{"clone_url": o.base.Remote, "ref": "refs/heads/" + o.base.Branch, "l1_sha": candidateSHA,
			"l1_sha256": o.site.L1SHA256, "l1_passed": true, "checks_sha": candidateSHA, "checks_passed": true}
	case "factory-live":
		if args[0] == "service-health" {
			v = fields{"pid": os.Getpid(), "build_sha": o.revision}
		} else {
			v = fields{"authenticated": true, "resource": args[0], "mode": "live"}
		}
	case "catalog-read":
		v = fields{"entry": "team-lead-contract", "found": true}
		if args[0] == "show" {
			v = fields{"entry": "team-lead-contract", "entry_sha256": primary}
		}
	case "cabinet-read":
		v = fields{"skill_sha256": primary, "loaded": true, "personal": false, "submissions": 0}
	case "coach-read":
		v = fields{"listener_sha256": o.site.Probe["listener"], "https": true, "redirects": 0, "owner_status": 200, "anonymous_denied": true}
	case "hilbert-read":
		v = fields{"version": o.revision, "connected": true, "read_only": true}
	case "audio-read":
		v = fields{"input_sha256": o.site.Probe["reference"], "output_sha256": pin, "frames": 16000, "uploads": 0}
	case "research-read":
		v = fields{"plan_sha256": pin, "offline": true, "jobs": 0}
	case "model-read":
		v = fields{"metadata_sha256": primary, "local_only": true, "transfers": 0}
	default:
		return nil, os.ErrInvalid
	}
	if name != "observe" && name != "checks" {
		v["sha"], v["healthy"] = o.revision, true
	}
	if o.change != nil {
		o.change(name, v)
	}
	return json.Marshal(v)
}

func TestAllEightInstalledActions(t *testing.T) {
	cases := []struct {
		project, action, required string
		commands                  [][]string
	}{
		{"darkfactory", "factory-live", "authenticated", [][]string{{"factory-live", "service-health"}, {"factory-live", "state"}, {"factory-live", "scorecard"}}},
		{"agent-catalog", "catalog-read", "entry_sha256", [][]string{{"catalog-read", "search", "team-lead-contract"}, {"catalog-read", "show", "team-lead-contract"}}},
		{"bsu-cabinet-skill", "cabinet-read", "submissions", [][]string{{"cabinet-read", "load", "--read-only", "--non-personal"}}},
		{"lh-interview-coach", "coach-read", "anonymous_denied", [][]string{{"coach-read", "owner-health"}}},
		{"hilbert-agent", "hilbert-read", "connected", [][]string{{"hilbert-read", "factory-status", "--read-only"}}},
		{"music-restoration", "audio-read", "uploads", [][]string{{"audio-read", "reference", "--offline", "--frames", "16000"}}},
		{"autoresearcher", "research-read", "jobs", [][]string{{"research-read", "plan", "--offline", "--dry-run"}, {"research-read", "plan", "--offline", "--dry-run"}}},
		{"armwrestling-world-model", "model-read", "transfers", [][]string{{"model-read", "metadata", "--local-only"}}},
	}
	if len(registry) != len(cases) {
		t.Fatalf("unexpected registry size %d", len(registry))
	}
	for _, tc := range cases {
		t.Run(tc.action, func(t *testing.T) {
			f := newFixture(t, tc.project)
			o := observeFixture(t, f)
			smoke := func(sha string) bool { return o.execute(t.Context(), "smoke", tc.action, sha) }
			if !smoke(candidateSHA) || len(o.calls) != len(tc.commands)+2 || !reflect.DeepEqual(o.calls[1:len(o.calls)-1], tc.commands) {
				t.Fatal("installed candidate did not run the exact probe sequence")
			}
			first, last := o.calls[0], o.calls[len(o.calls)-1]
			if first[0] != "observe" || last[0] != "observe" || len(first) != 2 || len(last) != 2 || !validDigest(first[1]) || first[1] == last[1] {
				t.Fatal("expected independent, challenged remote reads around smoke")
			}
			t.Run("wrong-SHA", func(t *testing.T) {
				o.calls = nil
				if smoke(revertSHA) || smoke(baseSHA) || len(o.calls) != 0 {
					t.Fatal("unapproved SHA reached an adapter")
				}
				o.revision = baseSHA
				if smoke(candidateSHA) {
					t.Fatal("accepted a different observed SHA")
				}
				o.revision = candidateSHA
			})
			t.Run("stale-install", func(t *testing.T) {
				f.install(t, baseSHA)
				write(t, f.m.Revision, []byte(candidateSHA+"\n"), 0600)
				if smoke(candidateSHA) {
					t.Fatal("fresh marker hid the old deployment")
				}
				f.install(t, candidateSHA)
				for _, path := range []string{f.m.Primary, f.other, f.m.Revision} {
					write(t, path, []byte(baseSHA+"\n"), 0600)
					o.calls = nil
					if smoke(candidateSHA) || len(o.calls) > 1 {
						t.Fatal("stale installed target reached a probe despite a healthy adapter")
					}
					f.install(t, candidateSHA)
				}
			})
			t.Run("wrong-expected-digest", func(t *testing.T) {
				want := f.m.Artifacts[f.other]
				f.m.Artifacts[f.other] = f.b.Artifacts[f.other]
				f.save(t)
				bad := observeFixture(t, f)
				if bad.execute(t.Context(), "smoke", tc.action, candidateSHA) || len(bad.calls) > 1 {
					t.Fatal("accepted wrong approved digest for this installation")
				}
				f.m.Artifacts[f.other] = want
				f.save(t)
			})
			t.Run("bad-evidence", func(t *testing.T) {
				for _, key := range []string{"healthy", tc.required} {
					o.change = func(name string, v fields) {
						if name == tc.action {
							delete(v, key)
						}
					}
					if smoke(candidateSHA) {
						t.Fatalf("accepted missing %s", key)
					}
				}
			})
		})
	}
}

func TestPrivateModelAndLiveRemote(t *testing.T) {
	f := newFixture(t, "armwrestling-world-model")
	for key, bad := range (fields{"full_name": "example/other", "clone_url": "origin", "ref": "refs/heads/master", "sha": baseSHA,
		"private": false, "visibility": "public", "nonce": "replayed", "redirects": 1}) {
		t.Run(key, func(t *testing.T) {
			o := observeFixture(t, f)
			o.change = func(name string, v fields) {
				if name == "observe" {
					v[key] = bad
				}
			}
			if o.execute(t.Context(), "smoke", "model-read", candidateSHA) || len(o.calls) != 1 {
				t.Fatal("unverified remote reached local model")
			}
		})
	}
	o := observeFixture(t, f)
	o.change = func(name string, v fields) {
		if name == "model-read" {
			o.head = revertSHA
		}
	}
	if o.execute(t.Context(), "smoke", "model-read", candidateSHA) {
		t.Fatal("ignored remote movement during smoke")
	}
	f.b.Visibility = "public"
	f.save(t)
	if _, err := load(f.home, f.dir); err == nil {
		t.Fatal("public model binding accepted")
	}
}

func TestSmokeReadsAgainAndFailsClosed(t *testing.T) {
	for _, kind := range []string{"changed files", "changed site", "nondeterministic plan", "cancelled", "unhealthy"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t, "autoresearcher")
			o := observeFixture(t, f)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			o.change = func(name string, v fields) {
				if name != "research-read" || len(o.calls) != 3 {
					return
				}
				switch kind {
				case "changed files":
					write(t, f.other, []byte("drift"), 0600)
				case "changed site":
					f.m.Attempt = "A2"
					f.save(t)
				case "nondeterministic plan":
					v["plan_sha256"] = f.m.Probe["baseline"]
				case "cancelled":
					cancel()
				case "unhealthy":
					v["healthy"] = false
				}
			}
			if o.execute(ctx, "smoke", "research-read", candidateSHA) {
				t.Fatal("accepted changed result")
			}
		})
	}
	f := newFixture(t, "music-restoration")
	o := observeFixture(t, f)
	write(t, filepath.Join(f.dir, "reference.pcm"), make([]byte, 32001), 0600)
	if o.execute(t.Context(), "smoke", "audio-read", candidateSHA) || len(o.calls) != 1 {
		t.Fatal("oversized reference reached processor")
	}
}

func TestCIRequiresBaselineAndBothIndependentChecks(t *testing.T) {
	f := newFixture(t, "agent-catalog")
	f.install(t, baseSHA)
	o := observeFixture(t, f)
	if !o.execute(t.Context(), "ci", "ci", candidateSHA) || !reflect.DeepEqual(o.calls[1], []string{"checks", candidateSHA}) {
		t.Fatal("failed exact CI")
	}
	for key, bad := range (fields{"l1_sha": baseSHA, "l1_sha256": digest(nil), "checks_sha": baseSHA, "checks_passed": false, "l1_passed": false}) {
		o.change = func(name string, v fields) {
			if name == "checks" {
				v[key] = bad
			}
		}
		if o.execute(t.Context(), "ci", "ci", candidateSHA) {
			t.Fatalf("accepted incorrect %s", key)
		}
	}
	o.change = nil
	f.install(t, candidateSHA)
	if o.execute(t.Context(), "ci", "ci", candidateSHA) {
		t.Fatal("accepted a stale baseline")
	}
}

func signedReply(signer ed25519.PrivateKey, raw []byte, req activation, state string, pid int) receipt {
	msg := string(raw) + state + "\n" + strconv.Itoa(pid) + "\n"
	return receipt{req.Key, req.SHA, state, pid, hex.EncodeToString(ed25519.Sign(signer, []byte(msg)))}
}

func TestRestorePermitDoesNotConfuseBWithR(t *testing.T) {
	f := newFixture(t, "agent-catalog")
	o := observeFixture(t, f)
	for key, bad := range (fields{"manifest": digest(nil), "key": o.key("deploy"), "commit": baseSHA, "tree_equal": false}) {
		permit := fields{"manifest": o.digest, "key": o.key("restore"), "commit": revertSHA, "tree_equal": true}
		permit[key] = bad
		write(t, filepath.Join(f.dir, "restore.json"), encode(t, permit), 0600)
		if o.hook.head(baseSHA) != "" || o.hook.head(candidateSHA) != "" {
			t.Fatalf("invalid %s authorized a release or restoration", key)
		}
	}
	f.install(t, baseSHA)
	o.head, o.revision = baseSHA, baseSHA
	write(t, filepath.Join(f.dir, "restore.json"), encode(t, fields{
		"manifest": o.digest, "key": o.key("restore"), "commit": revertSHA, "tree_equal": true,
	}), 0600)
	if o.execute(t.Context(), "smoke", "catalog-read", baseSHA) || len(o.calls) != 1 {
		t.Fatal("restored probe accepted B instead of remote R")
	}
}

func TestSignedDeployAndRestore(t *testing.T) {
	for _, stage := range []string{"deploy", "rollback"} {
		for _, mode := range []string{"success", "stale artifact", "wrong SHA", "wrong key", "invalid signature", "queued"} {
			t.Run(stage+"/"+mode, func(t *testing.T) {
				f := newFixture(t, "agent-catalog")
				o := observeFixture(t, f)
				sha, intent := candidateSHA, "deploy"
				if stage == "rollback" {
					sha, intent, o.head, o.revision = baseSHA, "restore", revertSHA, baseSHA
					if o.execute(t.Context(), stage, stage, sha) || len(o.calls) != 0 {
						t.Fatal("rollback without verified R")
					}
					write(t, filepath.Join(f.dir, "restore.json"), encode(t, fields{
						"manifest": o.digest, "key": o.key(intent), "commit": revertSHA, "tree_equal": true,
					}), 0600)
				} else {
					f.install(t, baseSHA)
				}
				path := filepath.Join(f.dir, "activate.sock")
				l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
				must(t, err)
				defer l.Close()
				must(t, os.Chmod(path, 0600))
				must(t, l.SetDeadline(time.Now().Add(5*time.Second)))
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				done := make(chan bool, 1)
				go func() { done <- o.execute(ctx, stage, stage, sha) }()
				conn, err := l.AcceptUnix()
				must(t, err)
				defer conn.Close()
				raw, err := io.ReadAll(conn)
				must(t, err)
				var req activation
				if !exact(raw, &req) || req.Stage != intent || req.Key != o.key(intent) || req.Manifest != o.digest ||
					req.SHA != sha || req.Head != o.head || !validDigest(req.Nonce) || req.Previous != 0 {
					t.Fatal("bad request binding")
				}
				f.install(t, sha)
				ack := signedReply(f.signer, raw, req, "active", 0)
				switch mode {
				case "stale artifact":
					write(t, f.other, []byte("stale"), 0600)
				case "wrong SHA":
					ack.SHA = revertSHA
				case "wrong key":
					ack.Key = o.key("ci")
				case "invalid signature":
					ack = signedReply(f.signer, []byte("old request\n"), req, "active", 0)
				case "queued":
					ack = signedReply(f.signer, raw, req, "queued", 0)
				}
				must(t, json.NewEncoder(conn).Encode(ack))
				must(t, conn.CloseWrite())
				if ok := <-done; ok != (mode == "success") {
					t.Fatalf("unexpected result: %v", ok)
				}
				if mode == "success" && !o.execute(t.Context(), "smoke", "catalog-read", sha) {
					t.Fatal("independent installed probe failed")
				}
			})
		}
	}
}

// A real, distinct process must own supervisor.sock, not an in-process mock.
func fixtureSupervisor() int {
	key, err := io.ReadAll(os.Stdin)
	if err != nil || len(key) != ed25519.PrivateKeySize {
		return 1
	}
	l, err := net.Listen("unix", "supervisor.sock")
	if err != nil || os.Chmod("supervisor.sock", 0600) != nil {
		return 1
	}
	defer l.Close()
	io.WriteString(os.Stdout, "ready\n")
	conn, err := l.Accept()
	if err != nil {
		return 1
	}
	defer conn.Close()
	raw, err := io.ReadAll(conn)
	var req activation
	if err != nil || !exact(raw, &req) || req.Previous <= 1 || req.Stage != "deploy" {
		return 1
	}
	pid, _ := strconv.Atoi(os.Args[2])
	if os.Args[1] == "old" {
		pid = req.Previous
	}
	ack := signedReply(key, raw, req, "resumed", pid)
	if os.Args[1] == "active" {
		ack = signedReply(key, raw, req, "active", 0)
	}
	if json.NewEncoder(conn).Encode(ack) != nil {
		return 1
	}
	return 0
}

func TestFactoryRequiresSeparateResumedSupervisor(t *testing.T) {
	f := newFixture(t, "darkfactory")
	f.install(t, baseSHA)
	h := f.load(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if h.activate(ctx, "deploy", candidateSHA, candidateSHA) {
		t.Fatal("self-upgrade without a supervisor")
	}
	service := exec.CommandContext(ctx, os.Args[0])
	service.Args[0] = "fixture-service"
	stdin, err := service.StdinPipe()
	must(t, err)
	must(t, service.Start())
	defer func() { stdin.Close(); service.Wait() }()
	for _, state := range []string{"active", "old", "resumed"} {
		peer := exec.CommandContext(ctx, os.Args[0], state, strconv.Itoa(service.Process.Pid))
		peer.Args[0], peer.Dir, peer.Stdin = "fixture-supervisor", f.dir, bytes.NewReader(f.signer)
		out, err := peer.StdoutPipe()
		must(t, err)
		must(t, peer.Start())
		if line, _ := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
			t.Fatal("fixture supervisor failed to start")
		}
		ok := h.activate(ctx, "deploy", candidateSHA, candidateSHA)
		must(t, peer.Wait())
		if ok != (state == "resumed") {
			t.Fatalf("supervisor state %q accepted=%v", state, ok)
		}
	}
}
