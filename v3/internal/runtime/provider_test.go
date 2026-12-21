package runtime

import (
	"bytes"
	"context"
	"df3/internal/book"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestLegacySignedResultUsageWire(t *testing.T) {
	const legacy = `{"QuotaKnown":false,"TokensKnown":true,"CostKnown":true,"Evidence":"checked","Warning":"","Reason":"","ID":"old","SHA":"base","Verdict":"DONE","Finding":"","Patch":"","Nonce":"binding","Steps":null,"TokensIn":17,"TokensOut":3,"CostMicro":23,"Remaining":0,"Output":"","Exit":0,"CPU":0,"MiB":0}`
	var original, replay bytes.Buffer
	challenge := []byte("challenge")
	if err := sign(&original, "fixture", "reply", challenge, json.RawMessage(legacy)); err != nil {
		t.Fatal(err)
	}
	var r Result
	if err := verifyMessage(bytes.NewReader(original.Bytes()), "fixture", "reply", challenge, &r); err != nil {
		t.Fatal(err)
	}
	if err := sign(&replay, "fixture", "reply", challenge, r); err != nil || !bytes.Equal(replay.Bytes(), original.Bytes()) {
		t.Fatalf("legacy signed result changed: %v", err)
	}
	path := filepath.Join(t.TempDir(), "old")
	if err := saveTicket(path, ticket{Job: Job{ID: "old"}, Nonce: "binding"}); err != nil {
		t.Fatal(err)
	}
	if err := Atomic(path+".result", []byte(legacy)); err != nil {
		t.Fatal(err)
	}
	got, err := Receipt(path)
	if raw, marshalErr := json.Marshal(got); err != nil || marshalErr != nil || string(raw) != legacy {
		t.Fatalf("legacy receipt changed: %s, %v / %v", raw, err, marshalErr)
	}
}

func TestNativeDriver(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if e := os.WriteFile("module", []byte("test"), 0600); e != nil {
		t.Fatal(e)
	}
	socket := filepath.Join(dir, "provider")
	l, e := net.Listen("unix", socket)
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	j := Job{
		ID: "r", SHA: strings.Repeat("a", 40), Role: "critic", Seat: pool[1], Scope: []string{"module"}, ReadOnly: true,
		Feedback:           "PRIOR_WORKER_FEEDBACK_CANARY",
		Pool:               []Seat{pool[0], pool[1]},
		AgyMode:            AgyModeInteractivePersist,
		VerifyCmd:          "go test ./...",
		Deliverables:       []string{"report.md"},
		WaveTimeoutSeconds: 1800,
		MaxWaves:           8,
		WallBudgetSeconds:  7200,
		MaxContinuations:   5,
	}
	encoded := commandData(j)
	for _, leak := range []string{"PRIOR_WORKER_FEEDBACK_CANARY", pool[0].Model, pool[1].Model, AgyModeInteractivePersist, "report.md"} {
		if strings.Contains(string(encoded), leak) {
			t.Fatalf("commandData leaked %q into batch review payload: %s", leak, encoded)
		}
	}
	var sentBody string
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-DF3-Max-Cost-Micro") != "0" || r.Header.Get("X-DF3-Provider") != "agy" {
			http.Error(w, "", http.StatusForbidden)
			return
		}
		var reqObj struct {
			Model    string              `json:"model"`
			Messages []map[string]string `json:"messages"`
		}
		if json.NewDecoder(r.Body).Decode(&reqObj) == nil && len(reqObj.Messages) > 0 {
			sentBody = reqObj.Messages[len(reqObj.Messages)-1]["content"]
		}
		w.Header().Set("X-Codex-Secondary-Used-Percent", "98")
		payload, _ := json.Marshal(Result{ID: j.ID, SHA: j.SHA, Verdict: "APPROVE"})
		fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"content":%q}}]}`, j.Seat.Model, string(payload))
	})}
	go srv.Serve(l)
	defer srv.Close()
	var out bytes.Buffer
	if e = DriverWithSeat(context.Background(), j.Seat, bytes.NewReader(encoded), &out, socket); e != nil {
		t.Fatal(e)
	}
	for _, leak := range []string{"PRIOR_WORKER_FEEDBACK_CANARY", pool[0].Model, AgyModeInteractivePersist, "report.md"} {
		if strings.Contains(sentBody, leak) {
			t.Fatalf("driver leaked %q into review LLM prompt: %s", leak, sentBody)
		}
	}
	var r Result
	if json.Unmarshal(out.Bytes(), &r) != nil || !r.QuotaKnown || r.Remaining != 2 || r.Verdict != "APPROVE" {
		t.Fatal("driver")
	}
	if _, ok := QuotaHeader(map[string]string{"minutes": "2"}); ok {
		t.Fatal("VM usage not quota")
	}
	if _, e = source(Job{Scope: []string{"../bad"}}); e != book.ErrDenied {
		t.Fatal("scope")
	}
}

func TestGatewayMeasurements(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("module", []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	// Even ill-typed fields in message content are not measurements. Exercise
	// both missing metadata and overriding with trusted zeros and nonzeros.
	const content = `{"ID":"r","SHA":"base","Verdict":"REQUEST_CHANGES","Finding":"fix","Evidence":"checked",
		"TokensKnown":true,"TokensIn":-1,"TokensOut":900,"CachedTokens":"fake","CacheKnown":true,
		"CostKnown":true,"CostMicro":99,"ChargeKnown":true,"ChargeMicro":0,
		"UsageSource":"tariff","RateVersion":"forged","TariffDigest":"forged",
		"QuotaKnown":true,"Remaining":100,"CPU":55,"MiB":66,"Exit":7,"Nonce":"forged"}`
	const zero = `{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}`
	const measured = `{"prompt_tokens":11,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":7},"completion_tokens_details":{"reasoning_tokens":3}}`
	overflow := strconv.FormatUint(uint64(math.MaxInt)+1, 10)
	for _, tc := range []struct {
		name, usage string
		costs       []string
		cap         int
		want        Result
		deny        bool
	}{
		{name: "no metadata"},
		{name: "empty usage", usage: `{}`},
		{name: "null usage", usage: `null`},
		{name: "input only", usage: `{"prompt_tokens":6}`},
		{name: "output only", usage: `{"completion_tokens":0}`},
		{name: "null dimension", usage: `{"prompt_tokens":null,"completion_tokens":1}`},
		{name: "cost only", costs: []string{"3"}, cap: 3,
			want: Result{UsageSource: "provider", CostKnown: true, CostMicro: 3, ChargeKnown: true, ChargeMicro: 3}},
		{name: "no cache or cost", usage: `{"prompt_tokens":4,"completion_tokens":0}`,
			want: Result{TokensKnown: true, TokensIn: 4, UsageSource: "unknown"}},
		{name: "null cache", usage: `{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":null}}`,
			want: Result{TokensKnown: true, UsageSource: "unknown"}},
		{name: "known zero", usage: zero, costs: []string{"0"},
			want: Result{TokensKnown: true, CacheKnown: true, CostKnown: true, ChargeKnown: true, UsageSource: "provider"}},
		{name: "inclusive counts", usage: measured, costs: []string{"8"}, cap: 10,
			want: Result{TokensKnown: true, TokensIn: 11, TokensOut: 4, CachedTokens: 7, CacheKnown: true,
				CostKnown: true, CostMicro: 8, ChargeKnown: true, ChargeMicro: 8, UsageSource: "provider"}},
		{name: "all cached", usage: `{"prompt_tokens":6,"completion_tokens":2,"cached_tokens":6}`,
			want: Result{TokensKnown: true, TokensIn: 6, TokensOut: 2, CachedTokens: 6, CacheKnown: true, UsageSource: "unknown"}},
		{name: "negative partial", usage: `{"prompt_tokens":-1}`, deny: true},
		{name: "negative output", usage: `{"prompt_tokens":0,"completion_tokens":-2}`, deny: true},
		{name: "negative cached", usage: `{"prompt_tokens":1,"completion_tokens":0,"cached_tokens":-1}`, deny: true},
		{name: "overcached", usage: `{"prompt_tokens":1,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":2}}`, deny: true},
		{name: "ambiguous cache", usage: `{"prompt_tokens":3,"completion_tokens":1,"cached_tokens":1,"prompt_tokens_details":{"cached_tokens":2}}`, deny: true},
		{name: "duplicate", usage: `{"prompt_tokens":1,"PROMPT_TOKENS":2,"completion_tokens":3}`, deny: true},
		{name: "fraction", usage: `{"prompt_tokens":0.5,"completion_tokens":0}`, deny: true},
		{name: "overflow", usage: `{"prompt_tokens":` + overflow + `,"completion_tokens":0}`, deny: true},
		{name: "bad cache type", usage: `{"prompt_tokens":1,"completion_tokens":1,"cached_tokens":"1"}`, deny: true},
		{name: "over cap", usage: measured, costs: []string{"6"}, cap: 5, deny: true},
		{name: "zero cap", usage: measured, costs: []string{"1"}, deny: true},
		{name: "missing paid cost", usage: measured, cap: 5, deny: true},
		{name: "negative cost", usage: measured, costs: []string{"-1"}, deny: true},
		{name: "empty cost", costs: []string{""}, deny: true},
		{name: "ambiguous cost", costs: []string{"0", "0"}, deny: true},
		{name: "overflow cost", costs: []string{overflow}, cap: math.MaxInt, deny: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := Job{ID: "r", SHA: "base", Role: "critic", Seat: pool[1], Scope: []string{"module"}, ReadOnly: true, MaxCostMicro: tc.cap}
			socket := filepath.Join(dir, "gateway.sock")
			l, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, cost := range tc.costs {
					w.Header().Add("X-DF3-Cost-Micro", cost)
				}
				fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"content":%q}}]`, j.Seat.Model, content)
				if tc.usage != "" {
					fmt.Fprintf(w, `,"usage":%s`, tc.usage)
				}
				fmt.Fprint(w, "}")
			})}
			go srv.Serve(l)
			defer srv.Close()
			var out bytes.Buffer
			err = DriverWithSeat(t.Context(), j.Seat, bytes.NewReader(commandData(j)), &out, socket)
			if tc.deny {
				if err != book.ErrDenied || out.Len() != 0 {
					t.Fatalf("accepted malformed metadata: %s, %v", out.Bytes(), err)
				}
				return
			}
			want := tc.want
			want.ID, want.SHA, want.Verdict, want.Finding, want.Evidence = j.ID, j.SHA, "REQUEST_CHANGES", "fix", "checked"
			var got Result
			if err != nil || json.Unmarshal(out.Bytes(), &got) != nil || !reflect.DeepEqual(got, want) || !got.validUsage() {
				t.Fatalf("got %s, %v; want %+v", out.Bytes(), err, want)
			}
		})
	}
}

func TestGatewayContentBinding(t *testing.T) {
	j := Job{ID: "run", SHA: "base"}
	for _, raw := range []string{
		`{"ID":"wrong","SHA":"base"}`, `{"ID":"run","SHA":"wrong"}`,
		`{"ID":"run","id":"run","SHA":"base"}`, `{"ID":"run","SHA":"base"} {}`,
	} {
		if _, err := gatewayContent(j, raw); err != book.ErrDenied {
			t.Fatalf("accepted unbound or ambiguous reply: %s", raw)
		}
	}
}

func TestResultUsageReceipt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r")
	if err := saveTicket(path, ticket{Job: Job{ID: "r"}, Nonce: "binding"}); err != nil {
		t.Fatal(err)
	}
	want := Result{ID: "r", Nonce: "binding", Verdict: "TIMEOUT", TokensKnown: true, TokensIn: 12,
		CacheKnown: true, CachedTokens: 4, CostKnown: true, CostMicro: 12, ChargeKnown: true,
		UsageSource: "tariff", RateVersion: "rates-v1", TariffDigest: strings.Repeat("ab", 32)}
	write := func(r Result) {
		t.Helper()
		p, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := Atomic(path+".result", p); err != nil {
			t.Fatal(err)
		}
	}
	write(want)
	if got, err := Receipt(path); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("lost measured allocation or verified zero charge: %+v, %v", got, err)
	}
	for _, corrupt := range []func(*Result){
		func(r *Result) { r.Nonce = "stale" },
		func(r *Result) { r.CachedTokens = 13 },
		func(r *Result) { r.CacheKnown = false },
		func(r *Result) { r.ChargeMicro = -1 },
		func(r *Result) { r.ChargeKnown, r.ChargeMicro = false, 3 },
		func(r *Result) { r.TariffDigest = "" },
		func(r *Result) { r.RateVersion = "" },
		func(r *Result) { r.UsageSource = "forged" },
	} {
		r := want
		corrupt(&r)
		write(r)
		if _, err := Receipt(path); err != book.ErrDenied {
			t.Fatalf("accepted malformed receipt %+v: %v", r, err)
		}
	}
}
