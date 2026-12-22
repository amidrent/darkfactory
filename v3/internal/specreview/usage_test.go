package specreview

import (
	"bytes"
	"context"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/runtime"
	"df3/internal/usage"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func panelMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Exercise the actual sealed descriptor, credential-checked pipe, producer
// attestations and durable private sidecars. No CLI log is a producer.
func panelTestHost(t *testing.T, mutate func(*panelPacket, *[]byte)) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_CATALOG_ROOT", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	dir, err := os.MkdirTemp("", "df-panel-")
	panelMust(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	fd, err := unix.MemfdCreate("panel-test", unix.MFD_ALLOW_SEALING|unix.MFD_CLOEXEC)
	panelMust(t, err)
	var keys [64]byte
	_, err = rand.Read(keys[:])
	panelMust(t, err)
	_, err = unix.Write(fd, keys[:])
	panelMust(t, err)
	_, err = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, unix.F_SEAL_WRITE|unix.F_SEAL_SHRINK|unix.F_SEAL_GROW)
	panelMust(t, err)
	t.Setenv("DF_SPEC_REVIEW_USAGE_KEYS_FD", strconv.Itoa(fd))
	t.Setenv("DF_USAGE_DIR", dir)
	prev := panelEnrollment
	panelEnrollment = readPanelEnrollment()
	t.Cleanup(func() { panelEnrollment = prev })
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) || !panelEnrollment.valid() {
		t.Fatal("enrollment failed or left its key descriptor open")
	}
	key, err := usage.NewSigner("interactive-producer-v1", keys[:32])
	panelMust(t, err)
	clear(keys[:])
	path := filepath.Join(dir, "producer.sock")
	listener, err := net.Listen("unix", path)
	panelMust(t, err)
	panelMust(t, os.Chmod(path, 0600))
	done := make(chan struct{})
	t.Cleanup(func() { listener.Close(); <-done })
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
				var p panelPacket
				if json.NewDecoder(conn).Decode(&p) != nil {
					return
				}
				var data []byte
				if p.Op == "open" {
					p.Scope.Session = "private-" + p.Scope.RunID
					p.PrefixSHA256, p.Billing = sha256Hex(nil), usage.BillingSubscription
					p.Version = map[string]string{"pi": "3", "codex": usage.CodexCLIVersionV178, "agy": usage.AGYVersion, "opencode": usage.OpenCodeVersion}[p.Scope.Backend]
				} else {
					data = panelNativeData(t, &p, key)
				}
				if mutate != nil {
					mutate(&p, &data)
				}
				p.Size = int64(len(data))
				manifest := p.manifest(data)
				r, err := key.SignRecord(manifest.ID, p.Scope, manifest.Accounting)
				if err != nil {
					t.Error(err)
					return
				}
				if p.Proof == (usage.Attestation{}) {
					p.Proof = r.Attestation
				}
				if json.NewEncoder(conn).Encode(p) == nil {
					_, _ = conn.Write(data)
				}
			}()
		}
	}()
	return dir
}

func panelNativeData(t *testing.T, p *panelPacket, key *usage.Signer) []byte {
	s := p.Scope
	ts := time.UnixMilli(s.StartMS).UTC().Format(time.RFC3339Nano)
	switch s.Backend {
	case "pi":
		return fmt.Appendf(nil, `{"type":"session","version":3,"id":%q}
{"type":"message","id":"a","timestamp":%q,"message":{"role":"assistant","model":%q,"provider":%q,"content":"private stream text","usage":{"input":10,"cacheRead":3,"cacheWrite":2,"output":5,"cost":{"total":999}}}}
`, s.Session, ts, s.Model, p.Provider)
	case "codex":
		return fmt.Appendf(nil, `{"type":"session_meta","timestamp":%[1]q,"payload":{"id":%[2]q,"cli_version":%[3]q,"timestamp":%[1]q}}
{"type":"event_msg","timestamp":%[1]q,"payload":{"type":"task_started","turn_id":"turn"}}
{"type":"turn_context","timestamp":%[1]q,"payload":{"turn_id":"turn","model":%[4]q}}
{"type":"event_msg","timestamp":%[1]q,"payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":3,"cached_input_tokens":1,"output_tokens":1}}}}
{"type":"event_msg","timestamp":%[1]q,"payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":15,"cached_input_tokens":3,"output_tokens":5}}}}
{"type":"event_msg","timestamp":%[1]q,"payload":{"type":"task_complete","turn_id":"turn"}}
`, ts, s.Session, p.Version, s.Model)
	}
	var data []byte
	format := usage.AGYGoogle
	switch {
	case s.Backend == "opencode":
		format = usage.OpenCodeAssistant
		data = fmt.Appendf(nil, `{"id":"msg_test","type":"assistant","sessionID":%q,"model":{"providerID":%q,"id":%q},"time":{"created":%d,"completed":%d},"finish":"stop","tokens":{"input":20,"output":6,"reasoning":2,"cache":{"read":4,"write":1}},"cost":999}`, s.Session, p.Provider, s.Model, s.StartMS, s.StartMS)
	case p.Provider == "anthropic":
		format = usage.AGYAnthropic
		data = fmt.Appendf(nil, `{"id":"one","type":"message","role":"assistant","model":%q,"stop_reason":"end_turn","usage":{"input_tokens":20,"output_tokens":8,"cache_read_input_tokens":4,"cache_creation_input_tokens":1}}`, s.Model)
	default:
		data = fmt.Appendf(nil, `{"responseId":"one","modelVersion":%q,"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":25,"cachedContentTokenCount":4,"candidatesTokenCount":6,"thoughtsTokenCount":2}}`, s.Model)
	}
	frame := usage.NativeFrame{AtMS: s.StartMS, Data: data, BilledUSD: "0.000007"}
	binding := usage.NativeBinding{Scope: s, Provider: p.Provider, Format: format, Version: p.Version, BillingMode: p.Billing}
	seal, err := key.SealNative(binding, []usage.NativeFrame{frame, frame})
	if err != nil {
		t.Error(err)
	}
	p.NativeSeal = seal
	line := fmt.Appendf(nil, "{\"AtMS\":%d,\"Data\":%s,\"BilledUSD\":%q}\n", frame.AtMS, frame.Data, frame.BilledUSD)
	return bytes.Repeat(line, 2) // duplicate native completion counts once
}

func panelTestTariff(t *testing.T, dir, provider, model string) string {
	t.Helper()
	rate := usage.Tariff{Version: "v1", Provider: provider, Model: model, BillingMode: usage.BillingSubscription, Currency: "USD", EffectiveFromMS: 1,
		Rates: usage.Rates{UncachedInput: usage.Rate{Num: 1, Den: 1}, CacheRead: usage.Rate{Num: 2, Den: 1}, CacheWrite: usage.Rate{Num: 3, Den: 1}, Output: usage.Rate{Num: 4, Den: 1}}}
	data, err := json.Marshal([]usage.Tariff{rate})
	panelMust(t, err)
	panelMust(t, os.WriteFile(filepath.Join(dir, "tariffs.json"), data, 0600))
	digest, err := rate.Digest()
	panelMust(t, err)
	return digest
}

func TestPanelUsageExactSandboxArgv(t *testing.T) {
	dir := panelTestHost(t, nil)
	for _, tc := range []struct {
		name                           string
		seat                           runtime.Seat
		backend, provider, model, mode string
		inner                          []string
	}{
		{"codex_pi", testSeats()[0], "pi", "openai", "gpt-6.3-astra", runtime.CodexModePiRunner, nil},
		{"opencode_pi", runtime.Seat{Provider: "opencode", Family: "openai", Model: "gpt-6.3-astra"}, "pi", "openai", "gpt-6.3-astra", runtime.CodexModePiRunner, nil},
		{"paid_pi", testSeats()[4], "pi", "opencode-go", "deepseek-v4.1-flash", runtime.CodexModePiRunner, nil},
		{"pi_print", runtime.Seat{Provider: "pi", Family: "google", Model: "gemini-4-neon"}, "pi", "google", "gemini-4-neon", "print", []string{"pi", "--no-session", "--print", "--mode", "text", "--model", "google/gemini-4-neon", "--thinking", "high", "--tools", "read,grep,find,ls", "--"}},
		{"google", testSeats()[2], "agy", "google", "gemini-4-neon", "print", []string{"agy", "--model", "gemini-4-neon", "--effort", "high", "--dangerously-skip-permissions", "-p"}},
		{"anthropic", runtime.Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"}, "agy", "anthropic", "claude-opus-5-5", "print", []string{"agy", "--model", "claude-opus-5-5", "--effort", "high", "--dangerously-skip-permissions", "-p"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var meter panelMeasurement
			req := ExecuteRequest{Project: "df", SpaceID: "sp-test", CaseID: "case", Round: 2, RunID: "sr-" + tc.name, Seat: tc.seat, Repo: t.TempDir(), Prompt: "review --model ignored", meter: &meter}
			rpc := &mockHerdrRPC{writeFile: true, verdictOut: ReviewOutput{Status: "pass", Summary: "ok"}}
			rpc.onRun = func(params map[string]any) {
				argv, env := params["argv"].([]string), params["env"].(map[string]string)
				c := meter.capture
				if c == nil || !c.bound() || c.dir != dir || env["DF_USAGE_CHANNEL"] != panelHash(c.open) || c.open.Scope.RunID != req.RunID || c.open.Scope.Attempt != 2 ||
					c.open.Scope.Backend != tc.backend || c.open.Scope.Model != tc.model || c.open.Provider != tc.provider || c.open.Mode != tc.mode || c.open.Scope.LaunchNonce == "" {
					t.Fatal("missing or misrouted private binding before terminal.run")
				}
				stage := filepath.Dir(env["HOME"])
				out := env["DF_SPEC_REVIEW_OUT"]
				transcript, promptPath := filepath.Join(stage, "transcript_full.jsonl"), filepath.Join(stage, "prompt.txt")
				prompt, err := os.ReadFile(promptPath)
				panelMust(t, err)
				wantPrompt := fmt.Sprintf("%s\n\nStaged read-only session transcript path: %s\nWrite your final JSON verdict object to %s (and print it as the final JSON object on stdout).\n", req.Prompt, transcript, out)
				want, err := BuildSandboxArgv(SandboxSpec{Seat: req.Seat, Repo: req.Repo, CaseID: req.CaseID, StagedTranscript: transcript, StagedPrompt: promptPath, TmpHome: env["HOME"], TmpOutDir: filepath.Dir(out), OutFile: out, PromptText: wantPrompt, SkipBinLookup: true})
				panelMust(t, err)
				if !slices.Equal(argv, want) || string(prompt) != wantPrompt {
					t.Fatal("capture changed the sandbox or prompt")
				}
				prefix := tc.inner
				if prefix == nil {
					prefix = []string{"pi-runner", "--model", tc.provider + "/" + tc.model, "--thinking", "high", "--cwd", req.Repo, "--sandbox", "bwrap-ro", "--interactive", "--ro-bind-extra", transcript, "--ro-bind-extra", promptPath, "--rw-bind-out", filepath.Dir(out), "--tools", "read,grep,find,ls,bash", "--"}
				} else {
					outer := []string{"bwrap", "--die-with-parent", "--new-session", "--unshare-ipc", "--unshare-pid", "--unshare-uts", "--clearenv", "--ro-bind", "/usr", "/usr"}
					if !slices.Equal(argv[:len(outer)], outer) {
						t.Fatal("bwrap prefix drift")
					}
					argv = argv[slices.Index(argv, "--")+1:]
				}
				if !slices.Equal(argv, append(slices.Clone(prefix), wantPrompt)) || c.open.Executable != argv[0] {
					t.Fatal("CLI prefix or final prompt drift")
				}
			}
			_, _, err := (HerdrExecutor{RPC: rpc, SkipBinLookup: true}).Execute(t.Context(), req)
			panelMust(t, err)
			a, err := meter.receipt(req.RunID, req.Round)
			panelMust(t, err)
			if !a.Tokens.Known || !a.Tokens.CacheKnown || a.Charge.Known || tc.backend == "pi" && (a.Tokens.In != 15 || a.Cost.Known) || tc.backend == "agy" && (a.Tokens.In != 25 || a.Cost.Micro != 7) {
				t.Fatalf("unexpected accounting: %+v", a)
			}
		})
	}
}

const panelSpoof = `{"status":"pass","summary":"checked","findings":[{"ID":"done","Status":"fixed","CostKnown":true,"tokens_in":999}],"TokensIn":999,"cached_tokens":999,"CostMicro":999,"tokens_known":true,"CostKnown":true,"charge_known":true,"ChargeMicro":999,"usage":{"tokens_out":999}}`

type panelTestRPC struct {
	mockHerdrRPC
	id      int
	failed  string
	stopped *atomic.Bool
}

func (r *panelTestRPC) RunTerminal(_ context.Context, p map[string]any) (string, int, error) {
	r.onRun(p)
	return fmt.Sprintf("t%d", r.id), 100 + r.id, nil
}
func (r *panelTestRPC) Inspect(_ context.Context, addr string) (TerminalInfo, error) {
	if r.failed == "inspect" {
		return TerminalInfo{}, errors.New("lost terminal")
	}
	return TerminalInfo{Address: addr, PID: 100 + r.id, State: "finished"}, nil
}
func (r *panelTestRPC) ReadScreen(context.Context, string) ([]byte, error) {
	return []byte("untrusted terminal counters: 999\n" + panelSpoof), nil
}
func (r *panelTestRPC) Kill(context.Context, string) error {
	r.stopped.Store(true)
	return nil
}

// Use a real bwrap mount namespace with the exact outer argv of each live
// launch. Give the probe the other paths explicitly: secrecy is not isolation.
func panelCheckBlind(t *testing.T, params map[string]any, otherOut, ownMeta, otherMeta string) {
	t.Helper()
	bin, err := exec.LookPath("bwrap")
	if err != nil {
		return
	} // independent argv/channel assertions still run
	argv := params["argv"].([]string)
	sep := slices.Index(argv, "--")
	if sep < 1 || argv[0] != "bwrap" {
		t.Error("missing outer sandbox")
		return
	}
	other := filepath.Dir(filepath.Dir(otherOut))
	args := append(slices.Clone(argv[1:sep+1]), "/bin/sh", "-ec", `test -w "$(dirname "$DF_SPEC_REVIEW_OUT")"
for path do
  test ! -e "$path"
  if (printf bad > "$path") 2>/dev/null; then exit 1; fi
done`, "probe", otherOut, filepath.Join(other, "prompt.txt"), filepath.Join(other, "transcript_full.jsonl"), ownMeta, otherMeta)
	if out, err := exec.CommandContext(t.Context(), bin, args...).CombinedOutput(); err != nil {
		t.Errorf("panel isolation: %v: %s", err, out)
	}
}

func TestPanelUsageParallel(t *testing.T) {
	for _, kind := range []string{"success", "invalid", "inspect", "cross-member", "degraded"} {
		t.Run(kind, func(t *testing.T) {
			var stopped [2]atomic.Bool
			dir := panelTestHost(t, func(p *panelPacket, _ *[]byte) {
				if p.Op == "seal" {
					i := 0
					if p.Scope.Backend == "agy" {
						i = 1
					}
					if !stopped[i].Load() || p.Terminal.PID != 100+i {
						t.Error("producer sealed before the right terminal was fenced")
					}
				}
			})
			pi := runtime.Seat{Provider: "pi", Family: "google", Model: "gemini-4-neon"}
			agy := runtime.Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"}
			digest := panelTestTariff(t, dir, pi.Family, pi.Model)
			f := setupFixture(t, `{"profile":"hardened"}`, "", "")
			log, err := os.ReadFile(f.logPath)
			panelMust(t, err)
			panelMust(t, os.WriteFile(f.logPath, bytes.ReplaceAll(log, []byte("gemini-4-neon"), []byte("gpt-6.3-astra")), 0600))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			degraded := kind == "degraded"
			arrived := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
			probed := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
			var lanes [2]struct {
				out, tag string
				c        *panelCapture
			}
			secondDone := make(chan struct{})
			executor := &stubExecutor{fn: func(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
				i := 0
				if req.Seat == agy {
					i = 1
					defer close(secondDone)
				}
				rpc := &panelTestRPC{id: i, stopped: &stopped[i]}
				if i == 0 {
					rpc.failed = kind
				}
				rpc.onRun = func(params map[string]any) {
					env := params["env"].(map[string]string)
					lane, peer := &lanes[i], &lanes[1-i]
					lane.out, lane.tag, lane.c = env["DF_SPEC_REVIEW_OUT"], env["DF_USAGE_CHANNEL"], req.meter.capture
					if i == 0 || kind == "success" {
						verdict := panelSpoof
						if kind == "invalid" {
							verdict = `{"status":"pass","summary":"missing evidence","bogus":true}`
						}
						if err := os.WriteFile(lane.out, []byte(verdict), 0600); err != nil {
							t.Error(err)
						}
					}
					close(arrived[i])
					if degraded {
						return
					}
					select {
					case <-arrived[1-i]:
					case <-ctx.Done():
						t.Error("sequential panel")
						return
					}
					if lane.c == nil || peer.c == nil {
						t.Error("missing capture")
						return
					}
					raw, _ := json.Marshal(params)
					for _, s := range []string{dir, peer.tag, filepath.Dir(filepath.Dir(peer.out)), peer.c.open.Scope.RunID, peer.c.open.Scope.LaunchNonce, lane.c.open.Scope.LaunchNonce} {
						if bytes.Contains(raw, []byte(s)) {
							t.Error("private or sibling channel exposed")
						}
					}
					if lane.tag == peer.tag || lane.tag != panelHash(lane.c.open) || lane.c.open.Scope.LaunchNonce == peer.c.open.Scope.LaunchNonce || lane.c.meta.path == peer.c.meta.path || lane.out == peer.out || env["DF_USAGE_DIR"] != "" || env["DF_SPEC_REVIEW_USAGE_KEYS_FD"] != "" {
						t.Error("shared member state")
					}
					if kind == "success" {
						panelCheckBlind(t, params, peer.out, lane.c.meta.path, peer.c.meta.path)
						close(probed[i])
						select {
						case <-probed[1-i]: // both output files still exist during both probes
						case <-ctx.Done():
							t.Error("sibling did not check blindness")
						}
					}
					// Return a failing verdict only after the successful sibling
					// has completed. Cancellation may not discard either receipt.
					if i == 0 {
						select {
						case <-secondDone:
						case <-ctx.Done():
							t.Error("sibling did not finish")
						}
					}
				}
				out, tab, err := (HerdrExecutor{RPC: rpc, SkipBinLookup: true}).Execute(ctx, req)
				if kind == "cross-member" && i == 0 && lanes[0].c != nil && lanes[1].c != nil {
					// Substitute an authentic, correctly signed sibling receipt.
					lanes[0].c.result = lanes[1].c.result
				}
				return out, tab, err
			}}
			cfg := f.baseConfig(executor)
			cfg.Seats = []runtime.Seat{pi, agy}
			cfg.Quota = map[string]int{"pi/" + pi.Model: 90, "agy/" + agy.Model: 80}
			cfg.Now = nil
			if degraded {
				cfg.Seats = cfg.Seats[:1]
			}
			res, err := Run(ctx, cfg, f.reviewRequest("panel"))
			failure := kind == "inspect" || kind == "invalid"
			if failure {
				assertFaultCode(t, err, map[string]string{"invalid": "SPEC_REVIEW_OUTPUT", "inspect": "HERDR_INSPECT"}[kind])
			} else {
				panelMust(t, err)
			}
			state, err := f.book.View(0)
			panelMust(t, err)
			if len(state.Runs) != len(cfg.Seats) || len(res.Runs) != len(cfg.Seats) || res.Run == nil || *res.Run != res.Runs[0] || res.PanelDegraded != degraded || state.Seq != 2 || (len(state.SpecReviews) == 0) != failure {
				t.Fatalf("wrong panel or accounting commit: %+v", res)
			}
			for i, r := range res.Runs {
				if state.Runs[r.ID] != r || r.Attempt != 1 || r.End < r.Start || r.ChargeKnown || r.ChargeMicro != 0 || (r.Status == "fail") != (i == 0 && failure) {
					t.Fatalf("wrong member status: %+v", r)
				}
				if kind == "cross-member" && i == 0 {
					assertPanelUntrusted(t, r)
					continue
				}
				if !r.TokensKnown || !r.CacheKnown || !r.CostKnown || (r.Error != "") != (i == 0 && failure) || lanes[i].c.open.Scope.RunID != r.ID || lanes[i].c.endMS > r.End || lanes[i].c.open.Scope.StartMS < r.Start {
					t.Fatalf("lost membership or accounting: %+v", r)
				}
				if i == 0 && (r.TokensIn != 15 || r.TokensOut != 5 || r.CachedTokens != 3 || r.CostMicro != 42 || r.UsageSource != "tariff" || r.RateVersion != "v1" || r.TariffDigest != digest) ||
					i == 1 && (r.TokensIn != 25 || r.TokensOut != 8 || r.CachedTokens != 4 || r.CostMicro != 7 || r.UsageSource != "provider" || r.RateVersion != "" || r.TariffDigest != "") {
					t.Fatalf("wrong provider accounting: %+v", r)
				}
			}
			if !failure {
				report, err := os.ReadFile(filepath.Join(f.store, res.SpecReview.ReportRelPath))
				panelMust(t, err)
				result, _ := json.Marshal(res)
				for _, s := range []string{`:999,`, `:999}`, dir, "private stream text", "private-sr-", "panel1:"} {
					if bytes.Contains(report, []byte(s)) || bytes.Contains(result, []byte(s)) {
						t.Errorf("untrusted counters or private data persisted: %s", s)
					}
				}
			}
		})
	}
}

func assertPanelUntrusted(t *testing.T, r book.Run) {
	t.Helper()
	if r.TokensKnown || r.CacheKnown || r.CostKnown || r.ChargeKnown || r.TokensIn != 0 || r.TokensOut != 0 || r.CachedTokens != 0 || r.CostMicro != 0 || r.ChargeMicro != 0 || r.UsageSource != "unknown" || !strings.Contains(r.Error, usage.ErrUntrusted.Error()) {
		t.Fatalf("untrusted evidence contributed usage: %+v", r)
	}
}

func TestPanelUsageTimeout(t *testing.T) {
	dir := panelTestHost(t, nil)
	panelTestTariff(t, dir, "openai", testSeats()[0].Model)
	f := setupFixture(t, "", "", "")
	cfg := f.baseConfig(&stubExecutor{fn: func(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
		req.WallTimeout = 500 * time.Millisecond
		return (HerdrExecutor{RPC: &liveInteractiveRPC{}, PollInterval: time.Millisecond, SkipBinLookup: true}).Execute(ctx, req)
	}})
	cfg.Seats = cfg.Seats[:1]
	cfg.Now = nil
	res, err := Run(t.Context(), cfg, f.reviewRequest("case with spaces"))
	assertFaultCode(t, err, "SPEC_REVIEW_TIMEOUT")
	s, err := f.book.View(0)
	panelMust(t, err)
	if len(s.SpecReviews) != 0 || len(s.Runs) != 1 || res.Run == nil || *res.Run != s.Runs[res.Run.ID] || res.Run.Status != "timeout" || res.Run.TokensIn != 15 || res.Run.CostMicro != 42 || !res.Run.TokensKnown || !res.Run.CostKnown {
		t.Fatalf("timeout lost usage or committed a round: %+v", res)
	}
}

func TestPanelUsageRejectsUntrusted(t *testing.T) {
	for _, kind := range []string{"run", "attempt", "nonce", "provider", "version", "session", "prefix", "signature", "truncated", "bad-rate", "metadata", "receipt", "hardlink", "rotated", "wrong-signed-nonce", "wrong-signed-run", "unsealed-key", "mode", "bad-seal", "time", "model"} {
		t.Run(kind, func(t *testing.T) {
			dir := panelTestHost(t, func(p *panelPacket, data *[]byte) {
				if p.Op == "open" {
					switch kind {
					case "version":
						p.Version = "unsupported"
					case "attempt":
						p.Scope.Attempt++
					case "prefix":
						p.Scope.StartOffset = 10
					}
					return
				}
				switch kind {
				case "mode":
					p.Mode = "other"
				case "time":
					p.Scope.EndMS++
				case "model":
					*data = bytes.ReplaceAll(*data, []byte(p.Scope.Model), []byte("other"))
				case "bad-seal":
					p.NativeSeal.MAC = strings.Repeat("0", 64)
				case "run":
					p.Scope.RunID += "-different"
				case "nonce":
					p.Scope.LaunchNonce += "-different"
				case "provider":
					*data = bytes.ReplaceAll(*data, []byte(`"provider":"openai"`), []byte(`"provider":"other"`))
				case "session":
					*data = bytes.ReplaceAll(*data, []byte(p.Scope.Session), []byte("other"))
				case "signature":
					p.Proof.MAC = strings.Repeat("0", 64)
				case "truncated":
					*data = bytes.TrimSuffix(*data, []byte{'\n'})
				}
			})
			panelTestTariff(t, dir, "openai", testSeats()[0].Model)
			if kind == "bad-rate" {
				path := filepath.Join(dir, "tariffs.json")
				raw, err := os.ReadFile(path)
				panelMust(t, err)
				panelMust(t, os.WriteFile(path, bytes.Replace(raw, []byte(`"num":1,`), nil, 1), 0600))
			}
			if kind == "unsealed-key" {
				fd, err := unix.MemfdCreate("unsealed", unix.MFD_ALLOW_SEALING|unix.MFD_CLOEXEC)
				panelMust(t, err)
				_, err = unix.Write(fd, append(bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)...))
				panelMust(t, err)
				t.Setenv("DF_SPEC_REVIEW_USAGE_KEYS_FD", strconv.Itoa(fd))
				panelEnrollment = readPanelEnrollment()
			}
			var meter panelMeasurement
			req := ExecuteRequest{Project: "df", SpaceID: "sp-test", Repo: t.TempDir(), Seat: testSeats()[0], RunID: "sr-test", Round: 1, CaseID: "A", meter: &meter}
			if kind == "bad-seal" {
				req.Seat = testSeats()[2]
			}
			rpc := &finishedMockRPC{screen: []byte(panelSpoof), onStart: func(path string) {
				// Lookalike user-writable receipts must have no effect on either path.
				panelMust(t, os.WriteFile(filepath.Join(filepath.Dir(path), "sr-test.usage"), []byte(panelSpoof), 0600))
				if kind == "metadata" {
					panelMust(t, os.WriteFile(meter.capture.meta.path, []byte(`{}`), 0600))
				}
			}}
			out, _, err := (HerdrExecutor{RPC: rpc, SkipBinLookup: true}).Execute(t.Context(), req)
			panelMust(t, err)
			if out.Status != "pass" {
				t.Fatal("accounting affected the verdict")
			}
			c := meter.capture
			switch kind {
			case "receipt", "hardlink", "rotated", "wrong-signed-nonce", "wrong-signed-run":
				if _, err := meter.receipt(req.RunID, 1); err != nil {
					t.Fatal("valid precondition failed")
				}
				path := c.result.path
				switch kind {
				case "receipt":
					panelMust(t, os.WriteFile(path, []byte(panelSpoof), 0600))
				case "hardlink":
					panelMust(t, os.Link(path, path+".link"))
				case "rotated":
					data, err := os.ReadFile(path)
					panelMust(t, err)
					panelMust(t, os.Rename(path, path+".old"))
					panelMust(t, os.WriteFile(path, data, 0600))
				default:
					var r usage.Record
					panelMust(t, c.result.load(&r))
					if kind == "wrong-signed-nonce" {
						r.Scope.LaunchNonce += "x"
					} else {
						r.Scope.RunID += "x"
					}
					r, err = c.host.SignRecord(r.ID, r.Scope, r.Accounting)
					panelMust(t, err)
					c.result, err = c.save("misbound", r)
					panelMust(t, err)
				}
			}
			r := book.Run{ID: req.RunID, Attempt: 1}
			meter.join(&r)
			assertPanelUntrusted(t, r)
		})
	}
}

func TestPanelUsageExclusiveSessionAndStorage(t *testing.T) {
	dir := panelTestHost(t, func(p *panelPacket, _ *[]byte) {
		if p.Op == "open" {
			p.Scope.Session = "same-session"
		}
	})
	req := ExecuteRequest{Project: "df", SpaceID: "sp-test", Repo: t.TempDir(), Seat: testSeats()[0], RunID: "sr-first", Round: 1, CaseID: "A"}
	var first, second panelMeasurement
	req.meter = &first
	good := &mockHerdrRPC{verdictOut: ReviewOutput{Status: "pass", Summary: "ok"}}
	_, _, err := (HerdrExecutor{RPC: good, SkipBinLookup: true}).Execute(t.Context(), req)
	panelMust(t, err)
	_, err = first.receipt(req.RunID, 1)
	panelMust(t, err)
	req.RunID, req.meter = "sr-next", &second
	_, _, err = (HerdrExecutor{RPC: good, SkipBinLookup: true}).Execute(t.Context(), req)
	panelMust(t, err)
	if good.runParams["env"].(map[string]string)["DF_USAGE_CHANNEL"] != "" || second.capture != nil || !second.untrusted {
		t.Fatal("shared or reused native stream")
	}
	panelMust(t, os.WriteFile(filepath.Join(req.Repo, ".git"), []byte("gitdir: "+dir+"\n"), 0600))
	for _, repo := range []string{req.Repo, dir} {
		req.Repo = repo
		rpc := &mockHerdrRPC{}
		_, _, err = (HerdrExecutor{RPC: rpc, SkipBinLookup: true}).Execute(t.Context(), req)
		if !errors.Is(err, usage.ErrUntrusted) || rpc.runParams != nil {
			t.Fatal("mounted controller storage in the sandbox")
		}
	}
}

func TestPanelUsagePinAndExactCost(t *testing.T) {
	panelTestHost(t, nil)
	var meter panelMeasurement
	req := ExecuteRequest{Project: "df", SpaceID: "sp-test", Repo: t.TempDir(), Seat: testSeats()[0], RunID: "sr-1", Round: 1, CaseID: "A", meter: &meter}
	meter.member = req.memberHash()
	req.Seat = testSeats()[2]
	rpc := &mockHerdrRPC{}
	_, _, err := (HerdrExecutor{RPC: rpc, SkipBinLookup: true}).Execute(t.Context(), req)
	if !errors.Is(err, usage.ErrUntrusted) || rpc.runParams != nil {
		t.Fatal("controller seat was rebound before launch")
	}
	if p := panelRoute(req.Seat, []string{"another-client", "--model", req.Seat.Model, "-p", "review"}); p.Scope.Backend != "" {
		t.Fatal("provider label overrode executable")
	}
	usd, err := usage.ParseUSD("0.00000025")
	panelMust(t, err)
	price, err := usage.ProviderCost(usd)
	panelMust(t, err)
	var costs panelCosts
	panelMust(t, costs.add(price))
	panelMust(t, costs.add(price))
	a, err := costs.accounting(usage.UnknownAccounting())
	panelMust(t, err)
	if !a.Cost.Known || a.Cost.Micro != 1 || a.Cost.ExactNum != "1" || a.Cost.ExactDen != "2" || a.Charge.Known {
		t.Fatalf("rounded before the run boundary: %+v", a)
	}
	panelMust(t, costs.add(usage.UnknownAccounting().Cost))
	a, err = costs.accounting(usage.UnknownAccounting())
	panelMust(t, err)
	if a.Cost.Known {
		t.Fatal("partial coverage attributed as a full price")
	}
}

func TestPanelUsageAbsentAndTerminalFence(t *testing.T) {
	t.Setenv("DF_USAGE_DIR", "")
	f := setupFixture(t, "", "", "")
	cfg := f.baseConfig(HerdrExecutor{RPC: &finishedMockRPC{screen: []byte(panelSpoof)}, SkipBinLookup: true})
	cfg.Seats = cfg.Seats[:1]
	res, err := Run(t.Context(), cfg, f.reviewRequest("gap"))
	panelMust(t, err)
	if res.Run.TokensKnown || res.Run.CostKnown || res.Run.ChargeKnown || res.Run.TokensIn != 0 || res.Run.CostMicro != 0 || res.Run.Error != "" {
		t.Fatal("terminal JSON supplied measurements")
	}
	cfg.Seats = testSeats()
	cfg.Executor = &stubExecutor{fn: func(ctx context.Context, req ExecuteRequest) (ReviewOutput, string, error) {
		// Both acknowledgements name the same terminal despite different IDs.
		return (HerdrExecutor{RPC: &finishedMockRPC{screen: []byte(panelSpoof)}, SkipBinLookup: true}).Execute(ctx, req)
	}}
	_, err = Run(t.Context(), cfg, f.reviewRequest("fence"))
	assertFaultCode(t, err, "HERDR_FENCE")
}

// These are the native runtime CLI prefixes, not the similarly named seats
// that BuildSandboxArgv currently resolves to pi-runner. Exercise the same
// terminal boundary without changing Stage 3 sandbox routing to collect usage.
func TestPanelUsageNativeCLIArgv(t *testing.T) {
	panelTestHost(t, nil)
	for _, tc := range []struct {
		seat   runtime.Seat
		prefix []string
	}{
		{testSeats()[0], []string{"codex", "--model", "gpt-6.3-astra", "--no-daemon", "--sandbox", "workspace-write", "--ask-for-approval", "never", "-c", `model_reasoning_effort="high"`, "-c", "sandbox_workspace_write.network_access=true", "--"}},
		{runtime.Seat{Provider: "opencode", Family: "google", Model: "gemini-4-neon"}, []string{"opencode", "--model", "google/gemini-4-neon", "--prompt"}},
	} {
		var meter panelMeasurement
		req := ExecuteRequest{Seat: tc.seat, Project: "df", SpaceID: "sp-test", Repo: t.TempDir(), Round: 1, CaseID: "A", RunID: "sr-" + tc.seat.Provider, Prompt: "blind review", meter: &meter}
		argv := append(slices.Clone(tc.prefix), req.Prompt)
		env := map[string]string{"HOME": filepath.Join(t.TempDir(), "home")}
		params, err := BuildHerdrRunParams(req.SpaceID, req.Project, req.CaseID, req.RunID, req.Repo, "", "tab", argv, env)
		panelMust(t, err)
		rpc := &mockHerdrRPC{verdictOut: ReviewOutput{Status: "pass", Summary: "ok"}, onRun: func(p map[string]any) {
			c := meter.capture
			if c == nil || !c.bound() || c.open.Scope.Backend != tc.seat.Provider || c.open.Mode != "" || c.open.Executable != tc.prefix[0] || env["DF_USAGE_CHANNEL"] != panelHash(c.open) || !slices.Equal(p["argv"].([]string), append(slices.Clone(tc.prefix), req.Prompt)) {
				t.Fatal("native CLI binding or prompt drift")
			}
		}}
		_, _, err = runPanelTerminal(t.Context(), rpc, time.Millisecond, req, params, "tab", filepath.Join(t.TempDir(), "verdict.json"))
		panelMust(t, err)
		a, err := meter.receipt(req.RunID, 1)
		panelMust(t, err)
		if tc.seat.Provider == "codex" && (a.Tokens.In != 15 || a.Tokens.Out != 5 || a.Tokens.Cached != 3 || a.Cost.Known) || tc.seat.Provider == "opencode" && (a.Tokens.In != 25 || a.Tokens.Out != 8 || a.Tokens.Cached != 4 || a.Cost.Micro != 7) {
			t.Fatalf("native accounting: %+v", a)
		}
	}
}
