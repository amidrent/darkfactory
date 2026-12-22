package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/strict"
	"df3/internal/usage"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func usageMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func usageWrite(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	usageMust(t, err)
	usageMust(t, Atomic(path, b))
}

// Exercise the actual descriptor, Unix pipe, EOF, signing and spool paths.
// The exporter receives its own key, NOT the controller's signing key.
type usageExporter struct {
	dir     string
	seals   atomic.Int32
	produce func(*usagePacket, *usage.Signer) []byte
}

func usageTestHost(t *testing.T, produce func(*usagePacket, *usage.Signer) []byte) *usageExporter {
	t.Helper()
	dir, err := os.MkdirTemp("", "df-usage-")
	usageMust(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	fd, err := unix.MemfdCreate("test-enrollment", unix.MFD_ALLOW_SEALING|unix.MFD_CLOEXEC)
	usageMust(t, err)
	keys := make([]byte, 64)
	_, err = rand.Read(keys)
	usageMust(t, err)
	_, err = unix.Write(fd, keys)
	usageMust(t, err)
	_, err = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, unix.F_SEAL_WRITE|unix.F_SEAL_GROW|unix.F_SEAL_SHRINK)
	usageMust(t, err)
	t.Setenv("DF_USAGE_DIR", dir)
	t.Setenv("DF_USAGE_KEYS_FD", strconv.Itoa(fd))
	previous := controllerUsage
	controllerUsage = readUsageEnrollment()
	t.Cleanup(func() { controllerUsage = previous })
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatal("key descriptor was retained")
	}
	key, err := usage.NewSigner("interactive-producer-v1", keys[:32])
	usageMust(t, err)
	path := filepath.Join(dir, "producer.sock")
	l, err := net.Listen("unix", path)
	usageMust(t, err)
	usageMust(t, os.Chmod(path, 0600))
	e := &usageExporter{dir: dir, produce: produce}
	done := make(chan struct{})
	t.Cleanup(func() { l.Close(); <-done })
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			e.serve(c, key)
		}
	}()
	return e
}

func (e *usageExporter) serve(c net.Conn, key *usage.Signer) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	var p usagePacket
	if json.NewDecoder(c).Decode(&p) != nil {
		return
	}
	if p.Op == "open" {
		p.Scope.Attempt, p.Scope.Session = 7, "isolated-"+p.Scope.RunID
		p.PrefixSHA256 = usageDigest(nil)
		p.Billing = usage.BillingSubscription
		p.Version = map[string]string{"pi": "3", "codex": usage.CodexCLIVersionV178, "agy": usage.AGYVersion, "opencode": usage.OpenCodeVersion}[p.Scope.Backend]
	} else {
		e.seals.Add(1)
	}
	data := e.produce(&p, key)
	if p.Size == -1 { // simulate a producer that never flushes
		_, _ = io.Copy(io.Discard, c)
		return
	}
	if p.Size == 0 {
		p.Size = int64(len(data))
	}
	if p.Proof == (usage.Attestation{}) {
		manifest := p.manifest(data)
		signed, err := key.SignRecord(manifest.ID, p.Scope, manifest.Accounting)
		if err != nil {
			return
		}
		p.Proof = signed.Attestation
	}
	if json.NewEncoder(c).Encode(p) == nil {
		_, _ = c.Write(data)
	}
}

func usageJSONL(p *usagePacket, _ *usage.Signer) []byte {
	if p.Op == "open" {
		return nil
	}
	s := p.Scope
	ts := time.UnixMilli(s.StartMS).UTC().Format(time.RFC3339Nano)
	if s.Backend == "codex" {
		return fmt.Appendf(nil, `{"type":"session_meta","timestamp":%[1]q,"payload":{"id":%[2]q,"cli_version":%[3]q,"timestamp":%[1]q}}
{"type":"event_msg","timestamp":%[1]q,"payload":{"type":"task_started","turn_id":"one"}}
{"type":"turn_context","timestamp":%[1]q,"payload":{"turn_id":"one","model":%[4]q}}
{"type":"event_msg","timestamp":%[1]q,"payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":4,"cached_input_tokens":1,"output_tokens":1}}}}
{"type":"event_msg","timestamp":%[1]q,"payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":15,"cached_input_tokens":3,"output_tokens":5}}}}
{"type":"event_msg","timestamp":%[1]q,"payload":{"type":"task_complete","turn_id":"one"}}
`, ts, s.Session, p.Version, s.Model)
	}
	return fmt.Appendf(nil, `{"type":"session","id":%q,"version":3}
{"type":"message","id":"a","timestamp":%q,"message":{"role":"assistant","provider":%q,"model":%q,"content":"not-for-persistence","usage":{"input":10,"cacheRead":3,"cacheWrite":2,"output":5,"cost":{"total":999}}}}
`, s.Session, ts, p.Provider, s.Model)
}

func usageTicket(t *testing.T, j Job, cfg Interactive) ticket {
	t.Helper()
	return usageTicketAt(t, j, cfg, 0)
}

func usageTicketAt(t *testing.T, j Job, cfg Interactive, startMS int64) ticket {
	t.Helper()
	l, err := newLaunch(j, cfg)
	usageMust(t, err)
	if startMS != 0 {
		l.Created = startMS
	}
	tk := ticket{Job: j, Terminal: l, Space: "sp-qa", Nonce: rand.Text(), Wall: time.Hour, Idle: time.Minute}
	tk.bindInteractive(filepath.Join(j.Tree, ".git"))
	return tk
}

func testPiTicket(t *testing.T) ticket {
	t.Helper()
	j := Job{Seat: Seat{"pi", "openai", "gpt-6.3-astra"}, ID: "r-" + strings.ToLower(rand.Text()), Task: "T9", Role: "worker", Tree: t.TempDir(), Profile: book.ProfileFeature, Effort: "persistent"}
	return usageTicket(t, j, Interactive{Machine: "external", ExternalSandbox: true})
}

func TestUsageResolvedRoutesAndExactArgv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_CATALOG_ROOT", "")
	exporter := usageTestHost(t, usageJSONL)
	bin := t.TempDir()
	runner, legacy := filepath.Join(bin, "pi-runner"), filepath.Join(bin, "pi-codex")
	custom := filepath.Join(bin, "custom-wrapper")
	for _, p := range []string{runner, legacy, custom} {
		usageMust(t, os.WriteFile(p, []byte("#!/bin/sh\nexit 1\n"), 0700))
	}
	model := "gpt-6.3-astra"
	codex, pi := Seat{"codex", "openai", model}, Seat{"pi", "openai", model}
	agy := Seat{"agy", "google", "gemini-4-neon"}
	persistent := Interactive{CodexBackend: CodexBackendPiPersistent, PiRunnerBin: runner}
	external := Interactive{CodexBackend: CodexBackendPiPersistent, Machine: "external", ExternalSandbox: true}
	tree := t.TempDir()
	alias := model + "-persistent"
	wrapper := []string{runner, "--model", "openai/" + alias, "--persistent", "--thinking", "high", "--cwd", tree, "--sandbox", "bwrap-rw", "--interactive", "--"}
	for _, tc := range []struct {
		name                                          string
		seat                                          Seat
		cfg                                           Interactive
		profile, role, mode, backend, provider, model string
		prefix                                        []string
	}{
		{"native_fallback", codex, persistent, book.ProfileHardened, "worker", "", "codex", "openai", model,
			[]string{"codex", "--model", model, "--no-daemon", "--sandbox", "workspace-write", "--ask-for-approval", "never", "-c", `model_reasoning_effort="high"`, "-c", "features.hooks=false", "-c", "sandbox_workspace_write.network_access=true", "--"}},
		{"codex_wrapped", codex, persistent, book.ProfileFeature, "worker", CodexModePiPersistent, "pi", "openai", alias, wrapper},
		{"pi_wrapped", pi, persistent, book.ProfileResearch, "worker", CodexModePiPersistent, "pi", "openai", alias, wrapper},
		{"codex_direct", codex, external, book.ProfileFeature, "worker", CodexModePiPersistent, "pi", "openai", alias,
			[]string{"pi", "--model", "openai/" + alias, "--persistent", "--thinking", "high", "--"}},
		{"quick_direct", codex, external, book.ProfileQuick, "worker", "", "pi", "openai", model,
			[]string{"pi", "--model", "openai/" + model, "--thinking", "high", "--"}},
		{"pi_provider", Seat{"pi", "deepseek", "deepseek-v4.1-flash"}, persistent, book.ProfileQuick, "worker", CodexModePiRunner, "pi", "opencode-go", "deepseek-v4.1-flash",
			[]string{runner, "--model", "opencode-go/deepseek-v4.1-flash", "--thinking", "high", "--cwd", tree, "--sandbox", "bwrap-rw", "--interactive", "--"}},
		{"legacy_ro", codex, Interactive{CodexBackend: CodexBackendPi, PiCodexBin: legacy}, book.ProfileQuick, "critic", CodexModePi, "pi", "openai", model,
			[]string{legacy, "--model", "openai/" + model, "--thinking", "high", "--cwd", tree, "--sandbox", "bwrap-ro", "--interactive", "--tools", "read,grep,find,ls,bash", "--"}},
		{"custom_ro", codex, Interactive{CodexBackend: CodexBackendPi, PiCodexBin: custom}, book.ProfileQuick, "critic", CodexModePi, "pi", "openai", model,
			[]string{custom, "--model", "openai/" + model, "--thinking", "high", "--cwd", tree, "--sandbox", "bwrap-ro", "--interactive", "--tools", "read,grep,find,ls,bash", "--"}},
		{"opencode_native", Seat{"opencode", "openai", model}, Interactive{}, book.ProfileFeature, "worker", "", "opencode", "openai", model,
			[]string{"opencode", "--model", "openai/" + model, "--prompt"}},
		{"agy_interactive", agy, Interactive{}, book.ProfileFeature, "worker", AgyModeInteractivePersist, "agy", "google", agy.Model,
			[]string{"agy", "--model", agy.Model, "--effort", "high", "--dangerously-skip-permissions", "--settings", `{"trustedWorkspaces":["` + tree + `"],"useG1Credits":false}`, "-i"}},
		{"custom_agy", agy, Interactive{AgyMode: AgyModeHeadlessPersist, AgyPersistBin: custom}, book.ProfileFeature, "worker", AgyModeHeadlessPersist, "agy", "google", agy.Model,
			[]string{custom, "run", "--name", "T9-custom_agy", "--cwd", tree, "--model", agy.Model, "--effort", "high", "--wave-timeout", "1h0m0s", "--max-waves", "10", "--wall-budget", "4h0m0s", "--max-continuations-per-wave", "5", "--yolo", "--verify", "go test ./...", "--goal"}},
		{"agy_supervised", agy, Interactive{AgyMode: AgyModeHeadlessPersist}, book.ProfileFeature, "worker", AgyModeHeadlessPersist, "agy", "google", agy.Model,
			[]string{"agy-persist", "run", "--name", "T9-agy_supervised", "--cwd", tree, "--model", agy.Model, "--effort", "high", "--wave-timeout", "1h0m0s", "--max-waves", "10", "--wall-budget", "4h0m0s", "--max-continuations-per-wave", "5", "--yolo", "--verify", "go test ./...", "--goal"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := Job{ID: tc.name, Task: "T9", Role: tc.role, Seat: tc.seat, Profile: tc.profile, Tree: tree, ReadOnly: tc.role == "critic", Effort: "high", VerifyCmd: "go test ./..."}
			tk := usageTicket(t, j, tc.cfg)
			before := slices.Clone(tk.Terminal.Argv)
			c, err := startUsage(t.Context(), tk, t.TempDir())
			usageMust(t, err)
			if c == nil || c.dir != exporter.dir || tk.Terminal.Backend != tc.backend || c.open.Scope.Backend != tc.backend || c.open.Provider != tc.provider || c.open.Scope.Model != tc.model || c.open.Mode != tc.mode || c.open.Executable != filepath.Base(tc.prefix[0]) {
				t.Fatal("the authenticated metadata did not match the actual launch")
			}
			args := tk.command(map[string]string{"DF_USAGE_CHANNEL": usageHash(c.open)})["argv"].([]string)
			if !slices.Equal(before, args) || len(args) != len(tc.prefix)+1 || !slices.Equal(args[:len(args)-1], tc.prefix) || !strings.Contains(args[len(args)-1], "dfc context --run "+tc.name+" ") {
				t.Fatalf("unexpected CLI prefix or prompt position: %v", args)
			}
			loaded, err := loadUsage(j.ID, tk.Nonce)
			usageMust(t, err)
			if loaded.open != c.open || c.open.Scope.Attempt != 7 || c.open.Scope.StartMS != tk.Terminal.Created {
				t.Fatal("sidecar did not pin the attempt and launch")
			}
		})
	}
}

// Core fixture exercises the complete Gateway.Call path. It verifies that the
// private sidecar precedes terminal.run, then speaks the real mailbox protocol
// for an unchanged simplify_apply or waits for the controller's timeout.
func usageCore(t *testing.T, dir, state string, timeout bool) {
	t.Helper()
	bin := t.TempDir()
	script := `#!/usr/bin/env python3
import base64, hashlib, hmac, json, os, socket, sys
root, state, timeout = ` + fmt.Sprintf("%q, %q, %d", dir, state, map[bool]int{true: 1}[timeout]) + `
cmd = sys.argv[1]
if cmd == "connect":
    for line in sys.stdin:
        req = json.loads(line)
        result = {}
        if req["method"] == "machine.exec":
            listing = b"DF_USAGE_KEYS_FD\nDF_USAGE_DIR\nDF_USAGE_CHANNEL\n/usr/bin:/bin\n"
            result = dict(code=0, stdout=base64.b64encode(listing).decode(), truncated=False)
        if req["method"] == "terminal.run":
            p = req["params"]
            e = p["env"]
            assert os.path.isfile(os.path.join(root, p["name"]+".usage.meta"))
            assert not e["DF_USAGE_KEYS_FD"] and not e["DF_USAGE_DIR"] and len(e["DF_USAGE_CHANNEL"]) == 64
            assert "DF_USAGE_KEYS_FD" not in os.environ and "DF_USAGE_DIR" not in os.environ
            result = dict(address="t321", pid=4242, state="live", name=p["name"], labels=p["labels"], argv=p["argv"], cwd=p["cwd"], channel=e["DF_USAGE_CHANNEL"])
            with open(state,"w") as f: json.dump(result, f)
            if not timeout:
                with socket.socket(socket.AF_UNIX) as s:
                    s.connect(e["DF_RUN_RECEIPT"])
                    hello = s.recv(64, socket.MSG_WAITALL)
                    work = dict(Run=p["name"], Dir=p["cwd"], Command="submit", SHA=e["DF_BASE_SHA"], Evidence="checked; TokensIn 999", NoChanges=True)
                    body = json.dumps(work).encode()
                    mac = hmac.digest(e["DF_RUN_PROOF"].encode(),b"df3/request/"+hello[:32]+body,hashlib.sha256)
                    enc = lambda v: base64.b64encode(v).decode()
                    s.sendall((json.dumps(dict(Body=enc(body),MAC=enc(mac)))+"\n").encode())
                    assert json.loads(base64.b64decode(json.loads(s.makefile().readline())["Body"]))["OK"]
        print(json.dumps(dict(jsonrpc="2.0", id=req["id"], result=result)), flush=True)
else:
    with open(state) as f: p = json.load(f)
    if cmd == "kill":
        p["state"]="finished"
        with open(state,"w") as f: json.dump(p, f)
    if cmd == "read": p = dict(TokensKnown=True, TokensIn=999, CostMicro=999)
    print(json.dumps(p))
`
	usageMust(t, os.WriteFile(filepath.Join(bin, "hc"), []byte(script), 0700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

func TestUsageExclusiveSessionAndBoundedFlush(t *testing.T) {
	e := usageTestHost(t, func(p *usagePacket, _ *usage.Signer) []byte {
		p.Scope.Session = "one-session"
		if p.Op == "seal" {
			p.Size = -1
		}
		return nil
	})
	var wg sync.WaitGroup
	opened := make(chan *usageCapture, 2)
	for range 2 {
		tk := testPiTicket(t)
		home := t.TempDir()
		wg.Go(func() {
			c, err := startUsage(t.Context(), tk, home)
			if err == nil {
				opened <- c
			} else if !errors.Is(err, usage.ErrUntrusted) {
				t.Errorf("unexpected failure: %v", err)
			}
		})
	}
	wg.Wait()
	if len(opened) != 1 {
		t.Fatalf("accepted %d overlapping sessions", len(opened))
	}
	c := <-opened
	start := time.Now()
	_, err := c.seal(binding{"t9", 9})
	if !errors.Is(err, usage.ErrUntrusted) || e.seals.Load() != 1 || time.Since(start) > usageFlush+time.Second {
		t.Fatal("producer that did not flush was accepted or blocked reconciliation")
	}
}

func TestUsageSessionResume(t *testing.T) {
	var prefix []byte // owned solely by the exporter goroutine
	e := usageTestHost(t, func(p *usagePacket, signer *usage.Signer) []byte {
		p.Scope.Session = "resumed-session"
		if p.Op == "open" {
			if p.Scope.RunID == "rewind" {
				return nil
			}
			p.Scope.StartOffset, p.PrefixSHA256 = int64(len(prefix)), usageDigest(prefix)
			if p.Scope.RunID == "first" {
				first := *p
				first.Op = "seal"
				prefix = usageJSONL(&first, signer)
			}
			return nil
		}
		if p.Scope.RunID != "first" {
			_, msg, _ := bytes.Cut(usageJSONL(p, signer), []byte{'\n'})
			prefix = append(prefix, bytes.Replace(msg, []byte(`"id":"a"`), []byte(`"id":"b"`), 1)...)
		}
		return prefix
	})
	job := testPiTicket(t).Job
	home := t.TempDir()
	open := func(id string, at int64) (*usageCapture, error) {
		j := job
		j.ID = id
		tk := usageTicketAt(t, j, Interactive{Machine: "external", ExternalSandbox: true}, at)
		return startUsage(t.Context(), tk, home)
	}
	reject := func(id string, at int64) {
		t.Helper()
		if c, err := open(id, at); c != nil || !errors.Is(err, usage.ErrUntrusted) {
			t.Fatalf("accepted %s: %v", id, err)
		}
	}
	start := time.Now().Add(-time.Minute).UnixMilli()
	first, err := open("first", start)
	usageMust(t, err)
	reject("still_open", start+1) // a later timestamp and a longer log are not a close
	b := binding{"t7", 70}
	original, err := first.seal(b)
	usageMust(t, err)
	var r usage.Record
	usageMust(t, readPrivate(first.path(), usageSidecarMax, &r))
	end := r.Scope.EndMS
	reject("overlap", end-1)
	reject("touching", end)
	reject("rewind", end+1)
	lease, err := lockInteractive(first.claimPath())
	usageMust(t, err)
	reject("locked", end+1)
	usageMust(t, lease.Close())
	forged := r
	forged.Scope.EndMS--
	usageWrite(t, first.path(), forged)
	reject("forged_close", end+1)
	usageWrite(t, first.path(), r)
	time.Sleep(time.Until(time.UnixMilli(end + 1)))
	second, err := open("second", end+1)
	usageMust(t, err)
	if second.open.Scope.StartOffset <= 0 || second.open.Scope.LaunchNonce == first.open.Scope.LaunchNonce {
		t.Fatal("resume did not advance the cursor and nonce")
	}
	got, err := second.seal(binding{"t8", 80})
	usageMust(t, err)
	if got != original || got.Tokens.In != 15 {
		t.Fatalf("resumed run recounted the prefix: %+v", got)
	}
	old, err := loadUsage("first", first.open.Scope.LaunchNonce)
	usageMust(t, err)
	again, err := old.seal(b)
	usageMust(t, err)
	if again != original || e.seals.Load() != 2 {
		t.Fatal("resume invalidated or re-sealed the earlier receipt")
	}
}

func TestUsageFailedReservationCleansFreshClaim(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		t.Run(fmt.Sprintf("resumed=%t", resumed), func(t *testing.T) {
			opens := map[string]int{}
			prefixes := map[string][]byte{}
			e := usageTestHost(t, func(p *usagePacket, signer *usage.Signer) []byte {
				if p.Op == "open" {
					opens[p.Scope.RunID]++
					switch p.Scope.RunID {
					case "dup":
						if opens["dup"] == 1 {
							p.Scope.Session = "seed-session"
						} else if resumed {
							p.Scope.Session = "reused-session"
						} else {
							p.Scope.Session = "fresh-session"
						}
					default:
						if resumed {
							p.Scope.Session = "reused-session"
						} else {
							p.Scope.Session = "fresh-session"
						}
					}
					prefix := prefixes[p.Scope.Session]
					p.Scope.StartOffset, p.PrefixSHA256 = int64(len(prefix)), usageDigest(prefix)
					return nil
				}
				prefix := prefixes[p.Scope.Session]
				if len(prefix) == 0 {
					data := usageJSONL(p, signer)
					prefixes[p.Scope.Session] = append([]byte(nil), data...)
					return data
				}
				_, line, _ := bytes.Cut(usageJSONL(p, signer), []byte{'\n'})
				line = bytes.Replace(line, []byte(`"id":"a"`), []byte(`"id":"`+p.Scope.RunID+`"`), 1)
				prefixes[p.Scope.Session] = append(prefix, line...)
				return prefixes[p.Scope.Session]
			})
			open := func(id string) (*usageCapture, error) {
				j := Job{Seat: Seat{"pi", "openai", "gpt-6.3-astra"}, ID: id, Task: "T9", Role: "worker", Tree: t.TempDir(), Profile: book.ProfileFeature, Effort: "persistent"}
				tk := usageTicket(t, j, Interactive{Machine: "external", ExternalSandbox: true})
				return startUsage(t.Context(), tk, t.TempDir())
			}
			session := "fresh-session"
			if resumed {
				session = "reused-session"
				base, err := open("base")
				usageMust(t, err)
				if _, err := base.seal(binding{"tbase", 1}); err != nil {
					t.Fatal(err)
				}
				var r usage.Record
				usageMust(t, readPrivate(base.path(), usageSidecarMax, &r))
				time.Sleep(time.Until(time.UnixMilli(r.Scope.EndMS + 2)))
			}
			// Seed an existing .usage.meta under the ID reused below without
			// creating the target session's claim file.
			seed, err := open("dup")
			usageMust(t, err)
			if seed == nil {
				t.Fatal("seed reservation missing")
			}
			claim := filepath.Join(e.dir, "session-"+usageHash([2]string{"pi", session}))
			var before []byte
			if resumed {
				before, err = os.ReadFile(claim)
				usageMust(t, err)
			} else if _, err := os.Stat(claim); !os.IsNotExist(err) {
				t.Fatalf("fresh session claim unexpectedly exists: %v", err)
			}
			if c, err := open("dup"); c != nil || !errors.Is(err, usage.ErrUntrusted) {
				t.Fatalf("reused run ID accepted or failed wrongly: %v, %v", c, err)
			}
			if resumed {
				after, err := os.ReadFile(claim)
				usageMust(t, err)
				if !bytes.Equal(after, before) {
					t.Fatal("failed reservation corrupted existing claim file")
				}
			} else if _, err := os.Stat(claim); !os.IsNotExist(err) {
				t.Fatalf("failed reservation left fresh claim file behind: %v", err)
			}
			valid, err := open("valid")
			usageMust(t, err)
			if valid == nil {
				t.Fatal("subsequent valid reservation missing")
			}
			if _, err := valid.seal(binding{"tvalid", 2}); err != nil {
				t.Fatalf("subsequent valid reservation could not seal: %v", err)
			}
		})
	}
}

func TestUsageFreshClaimInvalidAfterLockIsRemoved(t *testing.T) {
	e := usageTestHost(t, func(p *usagePacket, signer *usage.Signer) []byte {
		if p.Op == "open" {
			p.Scope.Session = "umask-session"
			return nil
		}
		return usageJSONL(p, signer)
	})
	job := testPiTicket(t).Job
	home := t.TempDir()
	open := func(id string) (*usageCapture, error) {
		j := job
		j.ID = id
		tk := usageTicketAt(t, j, Interactive{Machine: "external", ExternalSandbox: true}, 0)
		return startUsage(t.Context(), tk, home)
	}
	claim := filepath.Join(e.dir, "session-"+usageHash([2]string{"pi", "umask-session"}))
	// Process-wide umask: no t.Parallel here. 0277 yields 0400 on O_CREAT,
	// so privateBytes rejects the fresh claim after LOCK_EX succeeds.
	old := syscall.Umask(0o277)
	defer syscall.Umask(old)
	if c, err := open("blocked"); c != nil || !errors.Is(err, usage.ErrUntrusted) {
		syscall.Umask(old)
		t.Fatalf("untrusted fresh claim accepted: %v, %v", c, err)
	}
	if _, err := os.Stat(claim); !os.IsNotExist(err) {
		syscall.Umask(old)
		t.Fatalf("fresh claim survived post-lock validation failure: %v", err)
	}
	syscall.Umask(old)
	valid, err := open("after")
	usageMust(t, err)
	if valid == nil {
		t.Fatal("subsequent reservation missing after invalid claim cleanup")
	}
	if _, err := valid.seal(binding{"tvalid", 1}); err != nil {
		t.Fatalf("subsequent reservation could not seal: %v", err)
	}
}

func TestUsageDiscardFreshKeepsReplacementClaim(t *testing.T) {
	c := usageCapture{usageHost: usageHost{dir: t.TempDir()}}
	c.open.Scope.Backend = "pi"
	c.open.Scope.Session = "replaced-session"
	claims, err := c.lockClaims(true)
	usageMust(t, err)
	defer claims.Close()
	path := c.claimPath()
	replacement := []byte("{\"id\":\"replacement\"}\n")
	usageMust(t, os.Remove(path))
	usageMust(t, os.WriteFile(path, replacement, 0600))
	claims.discardFresh()
	after, err := os.ReadFile(path)
	usageMust(t, err)
	if !bytes.Equal(after, replacement) {
		t.Fatalf("replacement claim deleted or modified: %q", after)
	}
}

func TestUsageUnsupportedRouteRecovery(t *testing.T) {
	e := usageTestHost(t, usageJSONL)
	g, j := cliJob(t, Seat{"devin", "devin", "swe-2.1"}, "worker")
	tk := usageTicket(t, j, *g.Interactive)
	path := filepath.Join(g.Dir, j.ID)
	usageMust(t, saveTicket(path, tk))
	if tk.usageRequest().Op != "" || !tk.recoverInteractive(path, binding{"t4", 42}, true) {
		t.Fatal("could not recover unsupported route")
	}
	r, err := Receipt(path)
	usageMust(t, err)
	if r.Warning != "" || r.TokensKnown || r.CostKnown || e.seals.Load() != 0 {
		t.Fatalf("unsupported route must remain a gap: %+v", r)
	}
}

func TestUsageCaptureDisabled(t *testing.T) {
	tk := testPiTicket(t)
	t.Setenv("DF_USAGE_DIR", "")
	c, err := startUsage(context.Background(), tk, t.TempDir())
	if c != nil || err != nil {
		t.Fatal("disabled capture must be a measurement gap")
	}
}

func TestUsageSubmissionAndPendingNeverAuthorizeMetrics(t *testing.T) {
	for _, field := range []string{"TokensKnown", "TokensIn", "cached_tokens", "CacheKnown", "COSTMICRO", "ChargeMicro", "UsageSource", "RateVersion", "TariffDigest", "QuotaKnown", "Remaining"} {
		var signed bytes.Buffer
		request := map[string]any{"Run": "test", "Command": "verdict", "Verdict": "APPROVE", field: 15}
		key := rand.Text()
		usageMust(t, sign(&signed, key, "request", nil, request))
		if verifyMessage(&signed, key, "request", nil, &Submission{}) == nil {
			t.Errorf("accepted mailbox field %s", field)
		}
	}
	g, j := cliJob(t, pool[0], "critic")
	tk := usageTicket(t, j, *g.Interactive)
	path := filepath.Join(g.Dir, j.ID)
	v := Submission{Run: j.ID, Dir: j.Tree, Command: "verdict", Verdict: "REQUEST_CHANGES", Finding: `P1 {"TokensIn":999,"CostMicro":20}`}
	r, err := j.validatePinned(v, filepath.Join(j.Tree, ".git"))
	usageMust(t, err)
	if !reflect.DeepEqual(r, interactiveWork(r)) || r.Finding == "" {
		t.Fatal("finding supplied usage")
	}
	r.Nonce = "wrong"
	usageWrite(t, path+".pending", r)
	if _, ok := loadPendingReceipt(path, tk); ok {
		t.Fatal("accepted replay of a stale pending receipt")
	}
	bad := Result{ID: j.ID, Nonce: tk.Nonce, Verdict: "DONE", SHA: j.SHA}
	usageWrite(t, path+".pending", bad)
	if _, err := reconcileInteractiveResult(&mailbox{pinnedGitDir: filepath.Join(j.Tree, ".git")}, path, tk, Result{}, context.Canceled); err == nil {
		t.Fatal("pending receipt bypassed the critic role check")
	}
	r.Nonce, r.TokensIn = tk.Nonce, 55
	r.TokensKnown, r.CacheKnown, r.CostKnown, r.ChargeKnown = true, true, true, true
	m := &mailbox{pinnedGitDir: filepath.Join(j.Tree, ".git"), accepted: make(chan Result, 1)}
	m.accepted <- r
	out, err := reconcileInteractiveResult(m, path, tk, Result{}, context.Canceled)
	usageMust(t, err)
	if !reflect.DeepEqual(out, interactiveWork(r)) {
		t.Fatal("accepted mailbox result supplied metrics")
	}
}

func TestUsageRejectsUntrustedStream(t *testing.T) {
	for _, kind := range []string{"same_uid_spoof", "bad_version", "wrong_backend", "forged_seal", "scope_drift", "attempt_drift", "wrong_terminal", "changed_version", "wrong_session", "wrong_model", "wrong_provider", "prefix", "partial", "no_newline", "short", "extra", "record_limit", "run_limit", "disputed", "backwards", "rotation", "socket_link", "unsealed_key"} {
		t.Run(kind, func(t *testing.T) {
			e := usageTestHost(t, func(p *usagePacket, signer *usage.Signer) []byte {
				if p.Op == "open" {
					switch kind {
					case "same_uid_spoof":
						p.Proof.MAC = strings.Repeat("a", 64)
					case "bad_version":
						p.Version = "next"
					case "wrong_backend":
						p.Scope.Backend = "agy"
					case "prefix":
						p.Scope.StartOffset, p.PrefixSHA256 = 2, usageDigest([]byte("xx"))
					}
					return nil
				}
				data := usageJSONL(p, signer)
				switch kind {
				case "forged_seal":
					p.Proof.MAC = strings.Repeat("b", 64)
				case "scope_drift":
					p.Scope.LaunchNonce += "-other"
				case "attempt_drift":
					p.Scope.Attempt++
				case "wrong_terminal":
					p.Terminal.PID++
				case "changed_version":
					p.Version = "4"
				case "wrong_session":
					data = bytes.Replace(data, []byte(p.Scope.Session), []byte("other"), 1)
				case "wrong_model":
					data = bytes.Replace(data, []byte(p.Scope.Model), []byte("other"), 1)
				case "wrong_provider":
					data = bytes.Replace(data, []byte(p.Provider), []byte("other"), 1)
				case "partial":
					data = append(data, `{"type":"message",`...)
				case "no_newline":
					data = data[:len(data)-1]
				case "short":
					p.Size = int64(len(data)) + 1
				case "extra":
					p.Size = int64(len(data)) - 1
				case "record_limit":
					data = append(data, []byte(`{"type":"note","text":"`+strings.Repeat("x", usage.MaxJSONLRecordBytes)+"\"}\n")...)
				case "run_limit":
					p.Size = usage.MaxJSONLSessionBytes + 1
				case "disputed":
					_, entry, _ := bytes.Cut(data, []byte{'\n'})
					data = append(data, bytes.Replace(entry, []byte(`"input":10`), []byte(`"input":11`), 1)...)
				case "backwards":
					data = bytes.Replace(data, []byte(`"input_tokens":15`), []byte(`"input_tokens":3`), 1)
				}
				return data
			})
			tk := testPiTicket(t)
			if kind == "backwards" {
				j := tk.Job
				j.Seat = pool[0]
				tk = usageTicket(t, j, Interactive{})
			}
			if kind == "unsealed_key" {
				fd, err := unix.MemfdCreate("mutable", unix.MFD_CLOEXEC)
				usageMust(t, err)
				usageMust(t, unix.Ftruncate(fd, 64))
				t.Setenv("DF_USAGE_KEYS_FD", strconv.Itoa(fd))
				controllerUsage = readUsageEnrollment()
			}
			// A syntactically valid, newer log in a tool-writable directory
			// must not be used as a fallback for any producer error.
			home := t.TempDir()
			usageMust(t, os.WriteFile(filepath.Join(home, "latest.jsonl"), usageJSONL(&usagePacket{Scope: usage.Scope{Session: "fake", Model: tk.Job.Seat.Model, StartMS: tk.Terminal.Created}, Provider: "openai"}, nil), 0600))
			c, err := startUsage(t.Context(), tk, home)
			switch kind {
			case "same_uid_spoof", "bad_version", "wrong_backend", "unsealed_key":
				if c != nil || !errors.Is(err, usage.ErrUntrusted) {
					t.Fatal("accepted an unauthenticated open")
				}
				return
			}
			usageMust(t, err)
			if kind == "rotation" || kind == "socket_link" {
				path := filepath.Join(e.dir, "producer.sock")
				usageMust(t, os.Rename(path, path+".old"))
				if kind == "rotation" {
					l, err := net.Listen("unix", path)
					usageMust(t, err)
					defer l.Close()
					usageMust(t, os.Chmod(path, 0600))
				} else {
					usageMust(t, os.Symlink(path+".old", path))
				}
			}
			path := filepath.Join(t.TempDir(), tk.Job.ID)
			usageMust(t, saveTicket(path, tk))
			r, err := tk.finalizeInteractive(path, binding{"t4", 44}, nil, Result{}, context.DeadlineExceeded, c, nil)
			usageMust(t, err)
			if r.Verdict != "TIMEOUT" || r.Warning != "USAGE_UNTRUSTED" || !reflect.DeepEqual(r, interactiveWork(r)) {
				t.Fatalf("untrusted stream affected result: %+v", r)
			}
			if _, err := os.Stat(c.path()); !os.IsNotExist(err) {
				t.Fatal("stored an untrusted receipt")
			}
		})
	}
}

func TestUsageResumedAndZero(t *testing.T) {
	usageTestHost(t, func(p *usagePacket, _ *usage.Signer) []byte {
		copy := *p
		copy.Op = "seal"
		prefix := usageJSONL(&copy, nil)
		if p.Op == "open" {
			p.Scope.StartOffset = int64(len(prefix))
			p.PrefixSHA256 = usageDigest(prefix)
			return nil
		}
		_, msg, _ := bytes.Cut(prefix, []byte{'\n'})
		zero := strings.NewReplacer(`"id":"a"`, `"id":"b"`, `"input":10`, `"input":0`, `"output":5`, `"output":0`, `"cacheRead":3`, `"cacheRead":0`, `"cacheWrite":2`, `"cacheWrite":0`).Replace(string(msg))
		return append(prefix, (zero + zero)...)
	})
	tk := testPiTicket(t)
	c, err := startUsage(t.Context(), tk, t.TempDir())
	usageMust(t, err)
	a, err := c.seal(binding{"t5", 55})
	usageMust(t, err)
	if a.Tokens != (usage.Tokens{Known: true, CacheKnown: true}) || a.Cost.Known || a.Charge.Known {
		t.Fatalf("resumed prefix, duplicate or estimated price was counted: %+v", a)
	}
}

func nativeTestFrame(p *usagePacket, id, billed string, at int64) usage.NativeFrame {
	s := p.Scope
	var data []byte
	switch {
	case s.Backend == "opencode":
		data = fmt.Appendf(nil, `{"type":"assistant","id":"msg_%s","sessionID":%q,"model":{"id":%q,"providerID":%q},"time":{"created":%d,"completed":%d},"finish":"stop","cost":999,"tokens":{"input":10,"output":4,"reasoning":1,"cache":{"read":3,"write":2}}}`, id, s.Session, s.Model, p.Provider, at, at)
	case p.Provider == "anthropic":
		data = fmt.Appendf(nil, `{"id":%q,"type":"message","role":"assistant","model":%q,"stop_reason":"end_turn","usage":{"input_tokens":10,"cache_read_input_tokens":3,"cache_creation_input_tokens":2,"output_tokens":5}}`, id, s.Model)
	default:
		data = fmt.Appendf(nil, `{"responseId":%q,"modelVersion":%q,"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":15,"cachedContentTokenCount":3,"candidatesTokenCount":4,"thoughtsTokenCount":1}}`, id, s.Model)
	}
	return usage.NativeFrame{AtMS: at, Data: data, BilledUSD: billed}
}

func nativeTestStream(t *testing.T, p *usagePacket, producer *usage.Signer, format usage.NativeFormat, frames ...usage.NativeFrame) []byte {
	t.Helper()
	b := usage.NativeBinding{Scope: p.Scope, Version: p.Version, Format: format, Provider: p.Provider, BillingMode: p.Billing}
	seal, err := producer.SealNative(b, frames)
	if err != nil {
		t.Error(err)
	}
	p.NativeSeal = seal
	var data []byte
	for _, f := range frames {
		data = fmt.Appendf(data, "{\"AtMS\":%d,\"Data\":%s,\"BilledUSD\":%q}\n", f.AtMS, f.Data, f.BilledUSD)
	}
	return data
}

func TestUsageNativeCompletions(t *testing.T) {
	for _, tc := range []struct {
		seat   Seat
		format usage.NativeFormat
	}{
		{Seat{"agy", "google", "gemini-4-neon"}, usage.AGYGoogle},
		{Seat{"agy", "anthropic", "claude-opus-5.5"}, usage.AGYAnthropic},
		{Seat{"opencode", "google", "gemini-4-neon"}, usage.OpenCodeAssistant},
		{Seat{"opencode", "openai", "gpt-6.3-astra"}, usage.OpenCodeAssistant},
	} {
		t.Run(tc.seat.Provider+"/"+tc.seat.Family, func(t *testing.T) {
			usageTestHost(t, func(p *usagePacket, producer *usage.Signer) []byte {
				if p.Op == "open" {
					return nil
				}
				frame := nativeTestFrame(p, "one", "0.000003", p.Scope.StartMS)
				return nativeTestStream(t, p, producer, tc.format, frame, frame)
			})
			j := Job{Seat: tc.seat, ID: "native", Task: "T5", Tree: t.TempDir(), Role: "worker", Effort: "high"}
			tk := usageTicket(t, j, Interactive{})
			c, err := startUsage(t.Context(), tk, t.TempDir())
			usageMust(t, err)
			a, err := c.seal(binding{"t4", 42})
			usageMust(t, err)
			if c.open.Scope.RunID != j.ID || c.open.Scope.LaunchNonce != tk.Nonce || c.open.Launch != tk.launchDigest() || c.open.Provider != j.Seat.Family || c.open.Scope.Backend != j.Seat.Provider || (j.Seat.Provider == "opencode" && c.open.Version != usage.OpenCodeVersion) {
				t.Fatal("native stream not pinned to the run, nonce and seat")
			}
			if !a.Tokens.Known || !a.Tokens.CacheKnown || a.Tokens.In != 15 || a.Tokens.Cached != 3 || a.Tokens.Out != 5 || a.Cost != (usage.Cost{Known: true, Micro: 3, Source: usage.SourceProvider}) || a.Charge.Known {
				t.Fatalf("native completions not reconciled once: %+v", a)
			}
		})
	}
}

func TestUsageOpenCodeMetadataAndEmptySeal(t *testing.T) {
	for _, kind := range []string{"empty", "unsigned_empty", "version", "format", "nonce", "model", "provider", "session"} {
		t.Run(kind, func(t *testing.T) {
			usageTestHost(t, func(p *usagePacket, producer *usage.Signer) []byte {
				if p.Op == "open" {
					if kind == "version" {
						p.Version = usage.AGYVersion
					}
					return nil
				}
				format := usage.OpenCodeAssistant
				copy := *p
				switch kind {
				case "empty":
					return nativeTestStream(t, p, producer, format)
				case "unsigned_empty":
					return nil
				case "format":
					format = usage.AGYGoogle
				case "nonce":
					copy.Scope.LaunchNonce += "-other"
					data := nativeTestStream(t, &copy, producer, format)
					p.NativeSeal = copy.NativeSeal
					return data
				case "model":
					copy.Scope.Model = "wrong"
				case "provider":
					copy.Provider = "google"
				case "session":
					copy.Scope.Session = "other"
				}
				return nativeTestStream(t, p, producer, format, nativeTestFrame(&copy, "one", "", p.Scope.StartMS))
			})
			j := Job{Seat: Seat{"opencode", "openai", "gpt-6.3-astra"}, ID: kind, Task: "T5", Tree: t.TempDir(), Role: "worker", Effort: "high"}
			tk := usageTicket(t, j, Interactive{})
			c, err := startUsage(t.Context(), tk, t.TempDir())
			if kind == "version" {
				if c != nil || !errors.Is(err, usage.ErrUntrusted) {
					t.Fatal("wrong OpenCode version accepted")
				}
				return
			}
			usageMust(t, err)
			path := filepath.Join(t.TempDir(), j.ID)
			usageMust(t, saveTicket(path, tk))
			r, err := tk.finalizeInteractive(path, binding{"t1", 11}, nil, Result{}, context.DeadlineExceeded, c, nil)
			usageMust(t, err)
			if r.Verdict != "TIMEOUT" || r.TokensKnown || r.CostKnown || r.ChargeKnown {
				t.Fatalf("unexpected native usage: %+v", r)
			}
			if kind == "empty" {
				a, err := c.receipt(nil)
				if err != nil || a != usage.UnknownAccounting() || r.Warning != "" || r.UsageSource != "unknown" {
					t.Fatalf("empty attested stream was not a clean gap: %+v, %v", r, err)
				}
			} else if r.Warning != usage.ErrUntrusted.Error() {
				t.Fatal("untrusted OpenCode metadata was accepted")
			}
		})
	}
}

func testUsageTariff(p usagePacket) usage.Tariff {
	return usage.Tariff{
		Version: "rate-1", Provider: p.Provider, Model: p.Scope.Model, BillingMode: usage.BillingSubscription,
		Currency: "USD", EffectiveFromMS: p.Scope.StartMS,
		Rates: usage.Rates{
			UncachedInput: usage.Rate{Num: 1, Den: 100}, CacheRead: usage.Rate{Num: 2, Den: 100},
			CacheWrite: usage.Rate{Num: 3, Den: 100}, Output: usage.Rate{Num: 4, Den: 100},
		},
	}
}

// Two requests one millisecond apart, with the same normalized counters.
// Codex reports cumulative snapshots; each native frame is also replayed.
func pricedUsageStream(t *testing.T, p *usagePacket, key *usage.Signer, bills [2]string) []byte {
	if p.Op == "open" {
		return nil
	}
	if p.Scope.Backend == "agy" || p.Scope.Backend == "opencode" {
		format := usage.AGYGoogle
		if p.Scope.Backend == "opencode" {
			format = usage.OpenCodeAssistant
		}
		one := nativeTestFrame(p, "one", bills[0], p.Scope.StartMS)
		two := nativeTestFrame(p, "two", bills[1], p.Scope.StartMS+1)
		return nativeTestStream(t, p, key, format, one, two, one, two)
	}
	next := *p
	next.Scope.StartMS++
	_, second, _ := bytes.Cut(usageJSONL(&next, key), []byte{'\n'})
	replace := strings.NewReplacer(`"id":"a"`, `"id":"b"`, `"one"`, `"two"`,
		`"input_tokens":4,"cached_input_tokens":1,"output_tokens":1`, `"input_tokens":19,"cached_input_tokens":4,"output_tokens":6`,
		`"input_tokens":15,"cached_input_tokens":3,"output_tokens":5`, `"input_tokens":30,"cached_input_tokens":6,"output_tokens":10`)
	return append(usageJSONL(p, key), replace.Replace(string(second))...)
}

func TestUsageTrustedPricing(t *testing.T) {
	pi := Seat{"pi", "openai", "gpt-6.3-astra"}
	codex := Seat{"codex", "openai", "gpt-6.3-astra"}
	agy := Seat{"agy", "google", "gemini-4-neon"}
	oc := Seat{"opencode", "openai", "gpt-6.3-astra"}
	for _, tc := range []struct {
		name  string
		seat  Seat
		bills [2]string
		want  usage.Cost
	}{
		// Each request costs 0.42 or 0.38 micro-USD; rounding per request would give zero.
		{"pi", pi, [2]string{}, usage.Cost{Known: true, Source: usage.SourceTariff, Micro: 1, ExactNum: "21", ExactDen: "25"}},
		{"codex", codex, [2]string{}, usage.Cost{Known: true, Source: usage.SourceTariff, Micro: 1, ExactNum: "19", ExactDen: "25"}},
		{"agy", agy, [2]string{}, usage.Cost{Known: true, Source: usage.SourceTariff, Micro: 1, ExactNum: "19", ExactDen: "25"}},
		{"opencode", oc, [2]string{}, usage.Cost{Known: true, Source: usage.SourceTariff, Micro: 1, ExactNum: "21", ExactDen: "25"}},
		{"provider_over_tariff", agy, [2]string{"0.00000025", "0.00000025"}, usage.Cost{Known: true, Source: usage.SourceProvider, Micro: 1, ExactNum: "1", ExactDen: "2"}},
		{"provider_zero", oc, [2]string{"0", "0"}, usage.Cost{Known: true, Source: usage.SourceProvider}},
		{"mixed_sources", oc, [2]string{"0.000003", ""}, usage.Cost{Source: usage.SourceUnknown}},
		{"partial_provider", agy, [2]string{"", "0.000003"}, usage.Cost{Source: usage.SourceUnknown}},
		{"subscription", oc, [2]string{}, usage.Cost{Source: usage.SourceUnknown}},
		{"legacy_no_mode", pi, [2]string{}, usage.Cost{Source: usage.SourceUnknown}},
		{"partial_tariff", codex, [2]string{}, usage.Cost{Source: usage.SourceUnknown}},
		{"changed_rate", pi, [2]string{}, usage.Cost{Source: usage.SourceUnknown}},
		{"expired", pi, [2]string{}, usage.Cost{Source: usage.SourceUnknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := usageTestHost(t, func(p *usagePacket, key *usage.Signer) []byte {
				if p.Op == "open" && tc.name == "legacy_no_mode" {
					p.Billing = ""
				}
				return pricedUsageStream(t, p, key, tc.bills)
			})
			j := Job{ID: tc.name, Seat: tc.seat, Task: "T9", Role: "worker", Tree: t.TempDir(), Effort: "high", Profile: book.ProfileFeature}
			cfg := Interactive{Machine: "external", ExternalSandbox: true}
			start := time.Now().Add(-time.Minute).UnixMilli()
			tk := usageTicketAt(t, j, cfg, start)
			tariff := testUsageTariff(tk.usageRequest())
			var catalog []usage.Tariff
			switch tc.name {
			case "subscription", "partial_provider":
				tariff.BillingMode = usage.BillingMeteredAPI
			case "expired":
				tariff.EffectiveFromMS, tariff.EffectiveToMS = start-1000, start
			case "partial_tariff", "changed_rate":
				tariff.EffectiveToMS = start + 1
				if tc.name == "changed_rate" {
					next := tariff
					next.Version, next.EffectiveFromMS, next.EffectiveToMS = "rate-2", start+1, 0
					catalog = append(catalog, next)
				}
			}
			file := filepath.Join(e.dir, "tariffs.json")
			usageWrite(t, file, append(catalog, tariff))
			c, err := startUsage(t.Context(), tk, t.TempDir())
			usageMust(t, err)
			path := filepath.Join(t.TempDir(), j.ID)
			usageMust(t, saveTicket(path, tk))
			r, err := tk.finalizeInteractive(path, binding{"t3", 33}, nil, Result{}, context.DeadlineExceeded, c, nil)
			usageMust(t, err)
			want := tc.want
			if want.Source == usage.SourceTariff {
				want.RateVersion = tariff.Version
				want.TariffDigest, err = tariff.Digest()
				usageMust(t, err)
			}
			a, err := c.receipt(nil)
			usageMust(t, err)
			if a.Cost != want || a.Charge.Known || a.Validate() != nil || !a.Tokens.Known || a.Tokens.In != 30 || a.Tokens.Out != 10 || a.Tokens.Cached != 6 {
				t.Fatalf("wrong aggregate: %+v, want cost %+v", a, want)
			}
			if r.Warning != "" || r.CostKnown != want.Known || r.CostMicro != int(want.Micro) || r.UsageSource != string(want.Source) || r.RateVersion != want.RateVersion || r.TariffDigest != want.TariffDigest || r.ChargeKnown {
				t.Fatalf("lost cost provenance at receipt boundary: %+v", r)
			}
			// Recovery verifies the signed evidence rather than re-pricing it.
			usageWrite(t, file, []usage.Tariff{})
			again, err := Receipt(path)
			usageMust(t, err)
			if !reflect.DeepEqual(again, r) || e.seals.Load() != 1 {
				t.Fatal("replayed result changed after tariff rotation")
			}
		})
	}
}

func TestUsageRejectsInvalidTariffs(t *testing.T) {
	for _, kind := range []string{"currency", "overlap", "absent_num", "unknown_field", "null", "truncated", "public", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			e := usageTestHost(t, usageJSONL)
			tk := testPiTicket(t)
			tariff := testUsageTariff(tk.usageRequest())
			file := filepath.Join(e.dir, "tariffs.json")
			data, err := json.Marshal([]usage.Tariff{tariff})
			usageMust(t, err)
			switch kind {
			case "currency":
				data = bytes.Replace(data, []byte(`"USD"`), []byte(`"EUR"`), 1)
			case "overlap":
				other := tariff
				other.Version = "rate-2"
				data, err = json.Marshal([]usage.Tariff{tariff, other})
				usageMust(t, err)
			case "absent_num":
				data = bytes.Replace(data, []byte(`"num":1,`), nil, 1)
			case "unknown_field":
				data = bytes.Replace(data, []byte(`"rates":`), []byte(`"extra":1,"rates":`), 1)
			case "null":
				data = []byte(`null`)
			case "truncated":
				data = data[:len(data)-1]
			}
			usageMust(t, os.WriteFile(file, data, 0600))
			if kind == "public" {
				usageMust(t, os.Chmod(file, 0644))
			} else if kind == "symlink" {
				usageMust(t, os.Rename(file, file+".other"))
				usageMust(t, os.Symlink(file+".other", file))
			}
			c, err := startUsage(t.Context(), tk, t.TempDir())
			usageMust(t, err)
			if _, err := c.seal(binding{"t1", 42}); !errors.Is(err, usage.ErrUntrusted) {
				t.Fatal("accepted invalid tariff catalog")
			}
			if _, err := os.Stat(c.path()); !os.IsNotExist(err) {
				t.Fatal("invalid tariff catalog produced a signed receipt")
			}
		})
	}
}

func TestUsageRestartAfterPendingAndSeal(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		t.Run(fmt.Sprintf("sealed=%v", sealed), func(t *testing.T) {
			e := usageTestHost(t, usageJSONL)
			g, j := cliJob(t, pool[0], "critic")
			tk := usageTicket(t, j, *g.Interactive)
			path := filepath.Join(g.Dir, j.ID)
			usageMust(t, saveTicket(path, tk))
			b := binding{"t321", 4242}
			usageWrite(t, path+".terminal", b)
			c, err := startUsage(t.Context(), tk, g.Interactive.Home)
			usageMust(t, err)
			// Simulate a crash immediately after the mailbox commit. Even a
			// structurally valid legacy measurement must not cross this gate.
			pending := Result{ID: j.ID, Nonce: tk.Nonce, Verdict: "APPROVE", SHA: j.SHA, TokensKnown: true, TokensIn: 999, CostKnown: true, CostMicro: 99, ChargeKnown: true, ChargeMicro: 42, QuotaKnown: true, Remaining: 90}
			usageWrite(t, path+".pending", pending)
			if r, ok := loadPendingReceipt(path, tk); !ok || !reflect.DeepEqual(r, interactiveWork(pending)) {
				t.Fatal("counter-bearing pending work was not isolated")
			}
			if sealed {
				_, err := c.seal(b)
				usageMust(t, err)
			}
			state := filepath.Join(t.TempDir(), "terminal")
			usageWrite(t, state, terminal{Address: b.Address, PID: 0, State: "finished", Cwd: j.Tree, Name: j.ID, Argv: tk.Terminal.Argv, Labels: tk.labels()})
			usageCore(t, e.dir, state, false)
			lease, err := lockInteractive(path)
			usageMust(t, err)
			if !Live(g.Dir, j.ID) {
				t.Fatal("second controller raced an active writer")
			}
			usageMust(t, lease.Close())
			if !Live(g.Dir, j.ID) || Live(g.Dir, j.ID) {
				t.Fatal("recovered receipt was not made visible on the next pass")
			}
			got, err := Receipt(path)
			usageMust(t, err)
			if e.seals.Load() != 1 || got.Verdict != "APPROVE" || !got.TokensKnown || got.TokensIn != 15 || got.CachedTokens != 3 || got.CostKnown || got.ChargeKnown || got.QuotaKnown || got.Remaining != 0 {
				t.Fatalf("lost work, trusted a pending counter or re-sealed: %+v", got)
			}
			// Reopening a finalized result cannot replace it with later work.
			again, err := tk.finalizeInteractive(path, b, nil, Result{}, context.Canceled, c, nil)
			usageMust(t, err)
			if !reflect.DeepEqual(got, again) || e.seals.Load() != 1 {
				t.Fatal("non-idempotent finalization")
			}
		})
	}
}

func TestUsageRestartRejectsReplayAndUntrustedStorage(t *testing.T) {
	usageTestHost(t, usageJSONL)
	tk := testPiTicket(t)
	path := filepath.Join(t.TempDir(), tk.Job.ID)
	usageMust(t, saveTicket(path, tk))
	c, err := startUsage(t.Context(), tk, t.TempDir())
	usageMust(t, err)
	original, err := tk.finalizeInteractive(path, binding{"t8", 81}, nil, Result{}, context.Canceled, c, nil)
	usageMust(t, err)
	if original.Verdict != "ERROR" || !original.TokensKnown || original.TokensIn != 15 || original.Warning != "" {
		t.Fatal("lost cancellation measurement")
	}
	if _, err := c.seal(binding{"t9", 81}); err == nil {
		t.Fatal("receipt accepted for another terminal")
	}
	var signed usage.Record
	usageMust(t, readPrivate(c.path(), usageSidecarMax, &signed))
	checkGap := func(t *testing.T) {
		t.Helper()
		out, err := Receipt(path)
		usageMust(t, err)
		if !reflect.DeepEqual(out, untrustedUsage(original)) {
			t.Fatalf("forged usage survived or work was lost: %+v", out)
		}
	}
	for name, mutate := range map[string]func(*usage.Scope){
		"attempt": func(s *usage.Scope) { s.Attempt++ },
		"run":     func(s *usage.Scope) { s.RunID += "a" },
		"nonce":   func(s *usage.Scope) { s.LaunchNonce += "b" },
		"session": func(s *usage.Scope) { s.Session += "c" },
		"backend": func(s *usage.Scope) { s.Backend = "codex" },
		"model":   func(s *usage.Scope) { s.Model += "d" },
		"offset":  func(s *usage.Scope) { s.StartOffset++ },
		"start":   func(s *usage.Scope) { s.StartMS-- },
	} {
		t.Run(name, func(t *testing.T) {
			// A valid host signature for another scope must not be enough.
			s := signed.Scope
			mutate(&s)
			other, err := c.host.SignRecord(signed.ID, s, signed.Accounting)
			usageMust(t, err)
			usageWrite(t, c.path(), other)
			checkGap(t)
			usageWrite(t, c.path(), signed)
		})
	}
	t.Run("unverified_end", func(t *testing.T) {
		bad := signed
		bad.Scope.EndMS++
		usageWrite(t, c.path(), bad)
		checkGap(t)
		usageWrite(t, c.path(), signed)
	})
	t.Run("same_id_forged_result", func(t *testing.T) {
		bad := original
		bad.TokensIn++
		usageWrite(t, path+".result", bad)
		checkGap(t)
		usageWrite(t, path+".result", original)
	})
	t.Run("malformed_counter", func(t *testing.T) {
		data, err := json.Marshal(original)
		usageMust(t, err)
		data = bytes.Replace(data, []byte(`"TokensIn":15`), []byte(`"TokensIn":"unverified"`), 1)
		usageMust(t, Atomic(path+".result", data))
		checkGap(t)
		usageWrite(t, path+".result", original)
	})
	t.Run("wrong_host_key", func(t *testing.T) {
		old := controllerUsage.host
		defer func() { controllerUsage.host = old }()
		controllerUsage.host, err = usage.NewSigner(old.KeyID(), []byte(rand.Text()+rand.Text()))
		usageMust(t, err)
		checkGap(t)
	})
	t.Run("stale_ticket", func(t *testing.T) {
		bad := tk
		l := *tk.Terminal
		l.Mode = CodexModePiRunner
		bad.Terminal = &l
		usageWrite(t, path, bad)
		if _, err := Receipt(path); err == nil {
			t.Fatal("accepted changed launch under the same nonce")
		}
		usageWrite(t, path, tk)
	})
	t.Run("changed_backend", func(t *testing.T) {
		bad := tk
		l := *tk.Terminal
		l.Backend = "opencode"
		bad.Terminal = &l
		usageWrite(t, path, bad)
		if _, err := Receipt(path); err == nil {
			t.Fatal("accepted a new client under the original launch nonce")
		}
		usageWrite(t, path, tk)
	})
	t.Run("substituted_metadata", func(t *testing.T) {
		bad := c.open
		bad.Scope.Attempt++
		usageWrite(t, c.path()+".meta", bad)
		checkGap(t)
		usageWrite(t, c.path()+".meta", c.open)
	})
	t.Run("forged_signature", func(t *testing.T) {
		bad := signed
		bad.Attestation.MAC = strings.Repeat("a", 64)
		usageWrite(t, c.path(), bad)
		checkGap(t)
		if _, err := c.seal(binding{"t8", 81}); err == nil {
			t.Fatal("invalid signed evidence was replaced")
		}
		usageWrite(t, c.path(), signed)
	})
	for _, kind := range []string{"hardlink", "symlink", "fifo", "public", "oversize", "missing"} {
		t.Run(kind, func(t *testing.T) {
			file := c.path()
			usageMust(t, os.Rename(file, file+".original"))
			switch kind {
			case "hardlink":
				usageMust(t, os.Link(file+".original", file))
			case "symlink":
				usageMust(t, os.Symlink(file+".original", file))
			case "fifo":
				usageMust(t, unix.Mkfifo(file, 0600))
			case "public":
				usageWrite(t, file, signed)
				usageMust(t, os.Chmod(file, 0644))
			case "oversize":
				usageMust(t, Atomic(file, bytes.Repeat([]byte{' '}, usageSidecarMax+1)))
			}
			checkGap(t)
			if kind != "missing" {
				usageMust(t, os.Remove(file))
			}
			usageMust(t, os.Rename(file+".original", file))
		})
	}
	if got, err := Receipt(path); err != nil || !reflect.DeepEqual(got, original) {
		t.Fatal("restoring identical binding did not reverify")
	}
}

func TestUsageHerdrLifecycle(t *testing.T) {
	for _, backend := range []string{"pi", "codex"} {
		for _, timeout := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/timeout=%t", backend, timeout), func(t *testing.T) {
				g, j := cliJob(t, pool[0], "worker")
				j.Role, j.Profile, j.Effort = "simplify_apply", book.ProfileFeature, "high"
				if timeout {
					g.Idle, g.Wall = 150*time.Millisecond, 6*time.Second
				}
				if backend == "pi" {
					g.Interactive.CodexBackend = CodexBackendPiPersistent
					g.Interactive.PiRunnerBin = filepath.Join(t.TempDir(), "pi-runner")
					usageMust(t, os.WriteFile(g.Interactive.PiRunnerBin, []byte("#!/bin/sh\nexit 1\n"), 0700))
				}
				path, state := filepath.Join(g.Dir, j.ID), filepath.Join(t.TempDir(), "terminal")
				e := usageTestHost(t, func(p *usagePacket, signer *usage.Signer) []byte {
					if p.Op == "seal" {
						var v terminal
						data, err := os.ReadFile(state)
						_, resultErr := os.Stat(path + ".result")
						if err != nil || strict.Decode(data, &v) != nil || v.State != "finished" || !os.IsNotExist(resultErr) || p.Terminal != (binding{"t321", 4242}) {
							t.Error("seal was not fenced between terminal exit and result publication")
						}
					}
					return usageJSONL(p, signer)
				})
				usageCore(t, e.dir, state, timeout)
				want, err := newLaunch(j, *g.Interactive)
				usageMust(t, err)
				got, err := g.Call(t.Context(), j)
				usageMust(t, err)
				verdict := "DONE"
				if timeout {
					verdict = "TIMEOUT"
				}
				if got.Verdict != verdict || !got.TokensKnown || !got.CacheKnown || got.TokensIn != 15 || got.CachedTokens != 3 || got.TokensOut != 5 || got.CostKnown || got.ChargeKnown || got.UsageSource != "unknown" || got.Warning != "" || e.seals.Load() != 1 {
					t.Fatalf("unexpected reconciled result: %+v (seals=%d)", got, e.seals.Load())
				}
				c, err := loadUsage(j.ID, got.Nonce)
				usageMust(t, err)
				var launched struct {
					Channel string
					Argv    []string
				}
				raw, err := os.ReadFile(state)
				usageMust(t, err)
				usageMust(t, json.Unmarshal(raw, &launched))
				if !slices.Equal(launched.Argv, want.Argv) || launched.Channel != usageHash(c.open) || c.open.Scope.Backend != backend {
					t.Fatal("launch not bound to pre-start metadata or argv changed")
				}
				for _, name := range []string{path + ".result", c.path(), c.path() + ".meta"} {
					raw, err := os.ReadFile(name)
					usageMust(t, err)
					for _, forbidden := range []string{j.Tree, e.dir, j.DataOnly, "dfc context", "not-for-persistence"} {
						if bytes.Contains(raw, []byte(forbidden)) {
							t.Fatal("capture retained private content")
						}
					}
					if name == path+".result" && (bytes.Contains(raw, []byte(c.open.Scope.Session)) || bytes.Contains(raw, []byte(c.open.Proof.MAC))) {
						t.Fatal("session or attestation reached result")
					}
				}
				if _, err := os.Stat(path + ".pending"); !os.IsNotExist(err) {
					t.Fatal("stale pending receipt")
				}
				restarted, err := Receipt(path)
				usageMust(t, err)
				if !reflect.DeepEqual(got, restarted) || e.seals.Load() != 1 {
					t.Fatal("restart changed a final result")
				}
			})
		}
	}
}
