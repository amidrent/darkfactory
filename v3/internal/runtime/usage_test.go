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
		p.Version = map[string]string{"pi": "3", "codex": usage.CodexCLIVersionV178, "agy": usage.AGYVersion}[p.Scope.Backend]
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
	l, err := newLaunch(j, cfg)
	usageMust(t, err)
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
	for _, p := range []string{runner, legacy} {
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
			[]string{"codex", "--model", model, "--no-daemon", "--sandbox", "workspace-write", "--ask-for-approval", "never", "-c", `model_reasoning_effort="high"`, "-c", "sandbox_workspace_write.network_access=true", "--"}},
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
		{"agy_interactive", agy, Interactive{}, book.ProfileFeature, "worker", AgyModeInteractivePersist, "agy", "google", agy.Model,
			[]string{"agy", "--model", agy.Model, "--effort", "high", "--dangerously-skip-permissions", "--settings", `{"trustedWorkspaces":["` + tree + `"],"useG1Credits":false}`, "-i"}},
		{"agy_supervised", agy, Interactive{AgyMode: AgyModeHeadlessPersist}, book.ProfileFeature, "worker", AgyModeHeadlessPersist, "agy", "google", agy.Model,
			[]string{"agy-persist", "run", "--name", "T9-agy_supervised", "--cwd", tree, "--model", agy.Model, "--effort", "high", "--wave-timeout", "1h0m0s", "--max-waves", "10", "--wall-budget", "4h0m0s", "--max-continuations-per-wave", "5", "--yolo", "--verify", "go test ./...", "--goal"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := Job{ID: tc.name, Task: "T9", Role: tc.role, Seat: tc.seat, Profile: tc.profile, Tree: tree, ReadOnly: tc.role == "critic", Effort: "high", VerifyCmd: "go test ./..."}
			tk := usageTicket(t, j, tc.cfg)
			before := slices.Clone(tk.Terminal.Argv)
			c, err := startUsage(t.Context(), tk, t.TempDir())
			usageMust(t, err)
			if c == nil || c.dir != exporter.dir || c.open.Scope.Backend != tc.backend || c.open.Provider != tc.provider || c.open.Scope.Model != tc.model || c.open.Mode != tc.mode || c.open.Executable != filepath.Base(tc.prefix[0]) {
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

func TestUsageNativeCompletions(t *testing.T) {
	for _, seat := range []Seat{{"agy", "google", "gemini-4-neon"}, {"agy", "anthropic", "claude-opus-5.5"}} {
		t.Run(seat.Family, func(t *testing.T) {
			usageTestHost(t, func(p *usagePacket, producer *usage.Signer) []byte {
				if p.Op == "open" {
					return nil
				}
				format := usage.AGYGoogle
				data := fmt.Appendf(nil, `{"responseId":"one","modelVersion":%q,"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":15,"cachedContentTokenCount":3,"candidatesTokenCount":4,"thoughtsTokenCount":1}}`, p.Scope.Model)
				if seat.Family == "anthropic" {
					format = usage.AGYAnthropic
					data = fmt.Appendf(nil, `{"id":"one","type":"message","role":"assistant","model":%q,"stop_reason":"end_turn","usage":{"input_tokens":10,"cache_read_input_tokens":3,"cache_creation_input_tokens":2,"output_tokens":5}}`, p.Scope.Model)
				}
				frame := usage.NativeFrame{AtMS: p.Scope.StartMS, Data: data, BilledUSD: "0.000003"}
				b := usage.NativeBinding{Scope: p.Scope, Version: p.Version, Format: format, Provider: p.Provider, BillingMode: p.Billing}
				seal, err := producer.SealNative(b, []usage.NativeFrame{frame, frame})
				if err != nil {
					t.Error(err)
				}
				p.NativeSeal = seal
				line := fmt.Sprintf("{\"AtMS\":%d,\"Data\":%s,\"BilledUSD\":%q}\n", frame.AtMS, data, frame.BilledUSD)
				return []byte(line + line)
			})
			j := Job{Seat: seat, ID: "agy", Task: "T5", Tree: t.TempDir(), Role: "worker", Effort: "high"}
			tk := usageTicket(t, j, Interactive{})
			c, err := startUsage(t.Context(), tk, t.TempDir())
			usageMust(t, err)
			a, err := c.seal(binding{"t4", 42})
			usageMust(t, err)
			if !a.Tokens.Known || !a.Tokens.CacheKnown || a.Tokens.In != 15 || a.Tokens.Cached != 3 || a.Tokens.Out != 5 || !a.Cost.Known || a.Cost.Micro != 3 || a.Charge.Known {
				t.Fatalf("native completions not reconciled once: %+v", a)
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
