package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

// Field/type fixtures, not session logs. IDs, timestamps, counters and model
// names are synthetic. AGY 1.6.1: the provider responses, not CLI result. For
// OpenCode 2.6.3 the session belongs to the enclosing export; the assistant's
// TokenUsage.Info total is input + output + reasoning + both cache terms.
const (
	googleCompletion = `{"responseId":"rsp_example","modelVersion":"model-alpha",
		"candidates":[{"finishReason":"STOP","content":{"text":"not-a-counter"}}],
		"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":40,
		"candidatesTokenCount":7,"thoughtsTokenCount":3,"totalTokenCount":110}}`
	anthropicCompletion = `{"type":"message","role":"assistant","id":"msg_example",
		"model":"model-alpha","stop_reason":"tool_use","content":[{"type":"thinking","thinking":"not-a-counter"}],
		"usage":{"input_tokens":50,"cache_read_input_tokens":40,"cache_creation_input_tokens":10,"output_tokens":10}}`
	openCodeCompletion = `{"type":"assistant","id":"msg_example","model":{"id":"model-alpha","providerID":"opencode-go","variant":"default"},
		"time":{"created":1700000000010,"completed":1700000000040},
		"agent":"example","content":[{"type":"text","text":"not-a-counter"}],"finish":"stop","rawFinish":"stop","cost":0,
		"tokens":{"input":50,"output":7,"reasoning":3,"cache":{"read":40,"write":10}}}`
)

func nativeTestAdapter(t *testing.T) NativeAdapter {
	t.Helper()
	producer, err := NewSigner("capture", bytes.Repeat([]byte{0x17}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return NativeAdapter{Producer: producer, Host: testSigner(t)}
}

func nativeBinding(format NativeFormat) NativeBinding {
	b := NativeBinding{Scope: validScope(), Version: "1.6.1", Format: format, Provider: "agy", BillingMode: BillingSubscription}
	b.Scope.Backend = "agy"
	if format == OpenCodeAssistant {
		b.Scope.Backend, b.Version, b.Provider = "opencode", "2.6.3", "opencode-go"
	}
	return b
}

func nativeFrame(data string) NativeFrame {
	return NativeFrame{Data: []byte(data), AtMS: validScope().StartMS + 100}
}

func nativeSeal(t *testing.T, a NativeAdapter, b NativeBinding, frames []NativeFrame) Attestation {
	t.Helper()
	seal, err := a.Producer.SealNative(b, frames)
	if err != nil {
		t.Fatal(err)
	}
	return seal
}

func nativeDecode(t *testing.T, a NativeAdapter, b NativeBinding, frames ...NativeFrame) NativeResult {
	t.Helper()
	got, err := a.Decode(b, frames, nativeSeal(t, a, b, frames))
	if err != nil {
		t.Fatalf("Decode(%s): %v", b.Format, err)
	}
	return got
}

func nativeGap(t *testing.T, got NativeResult) {
	t.Helper()
	if len(got.Records) != 0 || got.Totals != (Totals{}) {
		t.Fatalf("expected no usable measurements: %+v", got)
	}
}

func TestNativePinnedCompletions(t *testing.T) {
	a := nativeTestAdapter(t)
	for _, tc := range []struct {
		format       NativeFormat
		raw, ignored string
		write        int64
	}{
		{AGYGoogle, googleCompletion, `{"candidates":[{}],"usageMetadata":{"promptTokenCount":22}}`, 0},
		{AGYAnthropic, anthropicCompletion, `{"type":"message_delta","id":12,"usage":{"output_tokens":999}}`, 10},
		{OpenCodeAssistant, openCodeCompletion, `{"type":"session.step.ended","data":{"assistantMessageID":"msg_example","tokens":{"input":50,"output":7,"reasoning":3,"cache":{"read":40,"write":10}}}}`, 10},
	} {
		t.Run(string(tc.format), func(t *testing.T) {
			b := nativeBinding(tc.format)
			first := nativeFrame(tc.raw)
			second := nativeFrame(strings.Replace(tc.raw, "_example", "_another", 1))
			got := nativeDecode(t, a, b, first, nativeFrame(tc.ignored), second, first, second)
			want := Totals{Records: 2, KnownTokenRecords: 2, KnownCacheRecords: 2, InputTokens: 200, OutputTokens: 20, CacheReadTokens: 80, CacheWriteTokens: 2 * tc.write}
			if got.Totals != want || len(got.Records) != 2 || got.Records[0].ID == got.Records[1].ID {
				t.Fatalf("wrong unique totals: %+v", got)
			}
			ledger, err := NewLedger(a.Host)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range got.Records {
				if r.Scope != b.Scope || r.Accounting.Cost != (Cost{Source: SourceUnknown}) || r.Accounting.Charge != (Charge{}) {
					t.Fatalf("scope or fabricated price/charge: %+v", r)
				}
				raw, err := json.Marshal(r)
				if err != nil || bytes.Contains(raw, []byte("not-a-counter")) || bytes.Contains(raw, []byte("_example")) {
					t.Fatalf("raw provider data escaped into a receipt: %v", err)
				}
				if dup, err := ledger.Apply(r); err != nil || dup {
					t.Fatalf("first ingest: %v %v", dup, err)
				}
				if dup, err := ledger.Apply(r); err != nil || !dup {
					t.Fatalf("replay: %v %v", dup, err)
				}
			}
			if ledger.Totals() != want {
				t.Fatalf("ledger disagrees: %+v", ledger.Totals())
			}
		})
	}
}

func TestNativeUnsupportedExportsRemainUnknown(t *testing.T) {
	a := nativeTestAdapter(t)
	for _, tc := range []struct {
		format NativeFormat
		data   string
	}{
		{AGYGoogle, `{"event":"result","result":{"status":"SUCCESS","usage":{"input_tokens":500}}}`},
		{AGYGoogle, `{"event":"step_update","step_update":{"usage":{"thinking_tokens":5}}}`},
		{AGYGoogle, `{"type":"quota","remainingPercent":10,"usageMetadata":{"promptTokenCount":100}}`},
		{AGYGoogle, `{"type":"user","content":` + googleCompletion + `}`},
		{AGYGoogle, `{"event":"result",` + googleCompletion[1:]},
		{AGYGoogle, `{"event":"step_update","usageMetadata":"pending"}`},
		{AGYGoogle, `{"type":"quota","usageMetadata":[]}`},
		{AGYGoogle, `{"type":"user",` + googleCompletion[1:]},
		{AGYGoogle, strings.Replace(googleCompletion, "STOP", "FINISH_REASON_UNSPECIFIED", 1)},
		{AGYAnthropic, strings.Replace(anthropicCompletion, `"assistant"`, `"user"`, 1)},
		{AGYAnthropic, strings.Replace(anthropicCompletion, `"tool_use"`, `null`, 1)},
		{AGYAnthropic, `{"event":"result",` + anthropicCompletion[1:]},
		{AGYAnthropic, `{"event":"step_update",` + anthropicCompletion[1:]},
		{AGYAnthropic, `{"event":"result","type":"message","role":"assistant","id":42}`},
		{AGYAnthropic, strings.Replace(anthropicCompletion, `"message"`, `"message_delta"`, 1)},
		{AGYAnthropic, `{"type":"message_delta","role":{},"id":42}`},
		{AGYAnthropic, `{"type":"message","role":"user","usage":"not a counter"}`},
		{AGYAnthropic, `{"type":"message_start","message":` + anthropicCompletion + `}`},
		{OpenCodeAssistant, `{"type":"message","message":{"role":"assistant","usage":{"input":88}}}`},
		{OpenCodeAssistant, `{"type":"step-finish","tokens":{"input":8888},"cost":5}`},
		{OpenCodeAssistant, `{"type":"user","model":"other","tokens":"untrusted text"}`},
		{OpenCodeAssistant, anthropicCompletion},
		{OpenCodeAssistant, strings.Replace(openCodeCompletion, `,"completed":1700000000040`, "", 1)},
		{OpenCodeAssistant, strings.Replace(openCodeCompletion, `"finish":"stop"`, `"finish":"pending"`, 1)},
		{OpenCodeAssistant, strings.Replace(openCodeCompletion, `"assistant"`, `"user"`, 1)},
	} {
		nativeGap(t, nativeDecode(t, a, nativeBinding(tc.format), nativeFrame(tc.data)))
	}
	for format, raw := range map[NativeFormat]string{AGYGoogle: googleCompletion, AGYAnthropic: anthropicCompletion, OpenCodeAssistant: openCodeCompletion} {
		b := nativeBinding(format)
		nativeGap(t, nativeDecode(t, a, b))
		for _, change := range []func(*NativeBinding){
			func(b *NativeBinding) { b.Version += ".1" },
			func(b *NativeBinding) { b.Scope.Backend = "pi" },
			func(b *NativeBinding) { b.Format = "stream-json" },
		} {
			other := b
			change(&other)
			nativeGap(t, nativeDecode(t, a, other, nativeFrame(raw)))
		}
	}
}

func TestNativePresenceAndNoInferredCharge(t *testing.T) {
	a := nativeTestAdapter(t)
	b := nativeBinding(AGYGoogle)
	rate := testTariff(t)
	rate.Provider, rate.BillingMode = b.Provider, b.BillingMode
	var err error
	a.Tariffs, err = NewTariffSet(rate)
	if err != nil {
		t.Fatal(err)
	}
	noCache := nativeFrame(strings.Replace(googleCompletion, `"cachedContentTokenCount":40,`, "", 1))
	got := nativeDecode(t, a, b, noCache)
	if got.Totals != (Totals{Records: 1, KnownTokenRecords: 1, InputTokens: 100, OutputTokens: 10}) || got.Records[0].Accounting.Cost.Source != SourceUnknown {
		t.Fatalf("absent Google cache split priced: %+v", got)
	}
	noCache.BilledUSD = "0.0000015"
	got = nativeDecode(t, a, b, noCache)
	if got.Totals.KnownCacheRecords != 0 || got.Totals.CostMicro != 2 || got.Totals.KnownChargeRecords != 0 {
		t.Fatalf("independent bill: %+v", got)
	}
	missing := nativeFrame(`{"responseId":"rsp_1","modelVersion":"model-alpha","candidates":[{"finishReason":"STOP"}]}`)
	got = nativeDecode(t, a, b, missing)
	if got.Totals != (Totals{Records: 1}) || got.Records[0].Accounting != UnknownAccounting() {
		t.Fatalf("missing usage isn't measured zero: %+v", got)
	}
	zero := nativeFrame(`{"responseId":"rsp_1","modelVersion":"model-alpha","candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":0,"cachedContentTokenCount":0,"candidatesTokenCount":0,"thoughtsTokenCount":0}}`)
	got = nativeDecode(t, a, b, zero)
	if got.Totals != (Totals{Records: 1, KnownTokenRecords: 1, KnownCacheRecords: 1, KnownCostRecords: 1}) || got.Records[0].Accounting.Cost.Source != SourceTariff {
		t.Fatalf("explicit zero was lost: %+v", got)
	}
	b = nativeBinding(OpenCodeAssistant)
	for _, mode := range []BillingMode{BillingSubscription, BillingMeteredAPI} {
		b.BillingMode = mode
		for _, cost := range []string{
			"", `"cost":0,`, `"cost":4.8e-7,`, `"cost":1E-6,`, `"cost":2e+1,`, `"cost":5e-324,`,
			`"cost":9.223372036854775807e12,`, // max int64 micro-USD
			`"cost":0.25,"costSource":"provider","charge_micro":100,"BilledUSD":"0.25",`,
		} {
			frame := nativeFrame(strings.Replace(openCodeCompletion, `"cost":0,`, cost, 1))
			got := nativeDecode(t, a, b, frame)
			if got.Totals.KnownTokenRecords != 1 || got.Totals.KnownCostRecords != 0 || got.Totals.KnownChargeRecords != 0 || got.Records[0].Accounting.Cost.Source != SourceUnknown {
				t.Fatalf("client price promoted to bill (%s): %+v", mode, got)
			}
		}
	}
}

func TestNativeEffectiveTariffAndProviderProvenance(t *testing.T) {
	a := nativeTestAdapter(t)
	b := nativeBinding(OpenCodeAssistant)
	old := testTariff(t)
	old.Provider, old.BillingMode = b.Provider, b.BillingMode
	old.EffectiveToMS = b.Scope.StartMS + 50
	next := old
	next.Version, next.EffectiveFromMS, next.EffectiveToMS = "next-rate", old.EffectiveToMS, 0
	next.Rates.Output = mustRate(t, "16")
	var err error
	a.Tariffs, err = NewTariffSet(old, next)
	if err != nil {
		t.Fatal(err)
	}
	first := nativeFrame(openCodeCompletion)
	second := nativeFrame(strings.NewReplacer("msg_example", "msg_next", "1700000000040", "1700000000050").Replace(openCodeCompletion))
	got := nativeDecode(t, a, b, first, second, first)
	// At completion (not flush): 50*3 + 40*.30 + 10*3.75 + 10*(15 or 16).
	if got.Totals.CostMicro != 709 || got.Totals.KnownCostRecords != 2 || got.Totals.KnownChargeRecords != 0 {
		t.Fatalf("wrong tariff sum: %+v", got)
	}
	for i, rate := range []Tariff{old, next} {
		digest, err := rate.Digest()
		c := got.Records[i].Accounting.Cost
		if err != nil || !c.Known || c.Source != SourceTariff || c.RateVersion != rate.Version || c.TariffDigest != digest || c.ExactDen != "2" {
			t.Fatalf("wrong tariff provenance: %+v, %v", c, err)
		}
	}
	first.BilledUSD, second.BilledUSD = "0.0000004", "0.0000004"
	got = nativeDecode(t, a, b, first, second, second)
	if got.Totals.CostMicro != 1 || got.Totals.KnownCostRecords != 2 || got.Totals.KnownChargeRecords != 0 {
		t.Fatalf("bills must override estimates and round only after summation: %+v", got)
	}
	for _, r := range got.Records {
		if r.Accounting.Cost != (Cost{Known: true, Source: SourceProvider, ExactNum: "2", ExactDen: "5"}) {
			t.Fatalf("wrong billed USD provenance: %+v", r.Accounting.Cost)
		}
	}
	first.BilledUSD = "0"
	got = nativeDecode(t, a, b, first)
	if got.Records[0].Accounting.Cost != (Cost{Known: true, Source: SourceProvider}) || got.Records[0].Accounting.Charge.Known {
		t.Fatalf("a verified zero bill is not a placeholder or a charge: %+v", got)
	}
	old.Rates.CacheWrite = Rate{}
	a.Tariffs, err = NewTariffSet(old)
	if err != nil {
		t.Fatal(err)
	}
	frames := []NativeFrame{nativeFrame(openCodeCompletion)}
	got, err = a.Decode(b, frames, nativeSeal(t, a, b, frames))
	if !errors.Is(err, ErrMissingDimension) {
		t.Fatalf("missing cache-write price: %v", err)
	}
	nativeGap(t, got)
}

func TestNativeAttestationBindsSourceAndEveryFrame(t *testing.T) {
	a := nativeTestAdapter(t)
	b := nativeBinding(AGYGoogle)
	frames := []NativeFrame{nativeFrame(googleCompletion), nativeFrame(`{"trusted":true}`)}
	seal := nativeSeal(t, a, b, frames)
	check := func(name string, adapter NativeAdapter, binding NativeBinding, data []NativeFrame, proof Attestation) {
		t.Helper()
		got, err := adapter.Decode(binding, data, proof)
		if !errors.Is(err, ErrUntrusted) {
			t.Fatalf("%s: got %v, want ErrUntrusted", name, err)
		}
		nativeGap(t, got)
	}
	check("self-declared trust", a, b, frames, Attestation{})
	check("missing producer", NativeAdapter{Host: a.Host}, b, frames, seal)
	check("missing host", NativeAdapter{Producer: a.Producer}, b, frames, seal)
	check("empty host", NativeAdapter{Producer: a.Producer, Host: &Signer{}}, b, frames, seal)
	fake := seal
	fake.Version = "untrusted-example"
	if _, err := a.Decode(b, frames, fake); !errors.Is(err, ErrAttestation) || strings.Contains(err.Error(), fake.Version) {
		t.Fatalf("untrusted seal fields must not appear in errors: %v", err)
	}
	check("shared key", NativeAdapter{Producer: a.Producer, Host: a.Producer}, b, frames, seal)
	check("wrong principal", NativeAdapter{Producer: a.Host, Host: a.Producer}, b, frames, seal)
	check("dropped tail", a, b, frames[:1], seal)
	check("reordered", a, b, []NativeFrame{frames[1], frames[0]}, seal)
	for name, change := range map[string]func(*NativeBinding){
		"empty version":   func(b *NativeBinding) { b.Version = "" },
		"invalid billing": func(b *NativeBinding) { b.BillingMode = "unverified" },
		"invalid scope":   func(b *NativeBinding) { b.Scope.Session = "" },
		"session":         func(b *NativeBinding) { b.Scope.Session += "x" },
		"attempt":         func(b *NativeBinding) { b.Scope.Attempt++ },
		"nonce":           func(b *NativeBinding) { b.Scope.LaunchNonce += "x" },
		"offset":          func(b *NativeBinding) { b.Scope.StartOffset++ },
		"model":           func(b *NativeBinding) { b.Scope.Model += "x" },
		"backend":         func(b *NativeBinding) { b.Scope.Backend = "pi" },
		"version":         func(b *NativeBinding) { b.Version += "x" },
		"format":          func(b *NativeBinding) { b.Format = AGYAnthropic },
		"provider":        func(b *NativeBinding) { b.Provider += "x" },
		"billing":         func(b *NativeBinding) { b.BillingMode = BillingMeteredAPI },
	} {
		other := b
		change(&other)
		check(name, a, other, frames, seal)
	}
	for name, change := range map[string]func(*NativeFrame){
		"price": func(f *NativeFrame) { f.BilledUSD = "0" },
		"time":  func(f *NativeFrame) { f.AtMS++ },
		"data":  func(f *NativeFrame) { f.Data = []byte(anthropicCompletion) },
	} {
		other := append([]NativeFrame(nil), frames...)
		change(&other[0])
		check(name, a, b, other, seal)
	}
}

func TestNativeRejectInvalidRecordsWithoutReturningPrefix(t *testing.T) {
	a := nativeTestAdapter(t)
	for _, tc := range []struct {
		name          string
		format        NativeFormat
		before, after string
		want          error
	}{
		{"empty id", AGYGoogle, "rsp_example", "", ErrMalformed},
		{"wrong model", AGYGoogle, "model-alpha", "other", ErrScope},
		{"missing thoughts", AGYGoogle, `"thoughtsTokenCount":3,`, "", ErrIncomplete},
		{"invalid cached", AGYGoogle, `"cachedContentTokenCount":40`, `"cachedContentTokenCount":101`, ErrMalformed},
		{"bad total", AGYGoogle, "110", "111", ErrMalformed},
		{"unsupported tool prompt", AGYGoogle, `"totalTokenCount"`, `"toolUsePromptTokenCount":1,"totalTokenCount"`, ErrIncomplete},
		{"negative thoughts", AGYGoogle, `"thoughtsTokenCount":3`, `"thoughtsTokenCount":-3`, ErrMalformed},
		{"thought overflow", AGYGoogle, `"thoughtsTokenCount":3`, `"thoughtsTokenCount":9223372036854775807`, ErrOverflow},
		{"total overflow", AGYGoogle, `"promptTokenCount":100`, `"promptTokenCount":9223372036854775807`, ErrOverflow},
		{"missing cache write", AGYAnthropic, `"cache_creation_input_tokens":10,`, "", ErrIncomplete},
		{"wrong model anthropic", AGYAnthropic, "model-alpha", "other", ErrScope},
		{"null input", AGYAnthropic, `"input_tokens":50`, `"input_tokens":null`, ErrIncomplete},
		{"bad ID anthropic", AGYAnthropic, "msg_example", "bad id", ErrMalformed},
		{"counter overflow", AGYAnthropic, `"input_tokens":50`, `"input_tokens":9223372036854775808`, ErrMalformed},
		{"input overflow", AGYAnthropic, `"input_tokens":50`, `"input_tokens":9223372036854775767`, ErrOverflow},
		{"bad OpenCode ID", OpenCodeAssistant, "msg_example", "other", ErrMalformed},
		{"invalid OpenCode ID whitespace", OpenCodeAssistant, "msg_example", "msg_bad id", ErrMalformed},
		{"duplicate ID", OpenCodeAssistant, `"id":"msg_example"`, `"id":"msg_example","id":"msg_again"`, ErrMalformed},
		{"wrong provider", OpenCodeAssistant, "opencode-go", "different", ErrScope},
		{"wrong OpenCode model", OpenCodeAssistant, "model-alpha", "other", ErrScope},
		{"wrong session", OpenCodeAssistant, `"id":"msg_example"`, `"id":"msg_example","sessionID":"other"`, ErrScope},
		{"before launch", OpenCodeAssistant, "1700000000010", "1699999999999", ErrScope},
		{"reversed", OpenCodeAssistant, "1700000000040", "1700000000005", ErrScope},
		{"future", OpenCodeAssistant, "1700000000040", "1700000000101", ErrScope},
		{"price string", OpenCodeAssistant, `"cost":0`, `"cost":"0"`, ErrMalformed},
		{"quoted exponent", OpenCodeAssistant, `"cost":0`, `"cost":"4.8e-7"`, ErrMalformed},
		{"null price", OpenCodeAssistant, `"cost":0`, `"cost":null`, ErrMalformed},
		{"negative price", OpenCodeAssistant, `"cost":0`, `"cost":-1`, ErrMalformed},
		{"negative scientific price", OpenCodeAssistant, `"cost":0`, `"cost":-4.8e-7`, ErrMalformed},
		{"signed price", OpenCodeAssistant, `"cost":0`, `"cost":+1`, ErrMalformed},
		{"nonfinite price", OpenCodeAssistant, `"cost":0`, `"cost":NaN`, ErrMalformed},
		{"infinite price", OpenCodeAssistant, `"cost":0`, `"cost":Infinity`, ErrMalformed},
		{"missing exponent", OpenCodeAssistant, `"cost":0`, `"cost":1e-`, ErrMalformed},
		{"overlong price", OpenCodeAssistant, `"cost":0`, `"cost":0.` + strings.Repeat("1", 63), ErrMalformed},
		{"huge exponent", OpenCodeAssistant, `"cost":0`, `"cost":1e999999999999999999999`, ErrOverflow},
		{"huge negative exponent", OpenCodeAssistant, `"cost":0`, `"cost":1e-99999`, ErrOverflow},
		{"exponent price overflow", OpenCodeAssistant, `"cost":0`, `"cost":9.223372036854775808e12`, ErrOverflow},
		{"price overflow", OpenCodeAssistant, `"cost":0`, `"cost":99999999999999`, ErrOverflow},
		{"no reasoning", OpenCodeAssistant, `"reasoning":3,`, "", ErrIncomplete},
		{"cache absent", OpenCodeAssistant, `"read":40,`, "", ErrIncomplete},
		{"quoted input", OpenCodeAssistant, `"input":50`, `"input":"50"`, ErrMalformed},
		{"fractional output", OpenCodeAssistant, `"output":7`, `"output":7.0`, ErrMalformed},
		{"exponent", OpenCodeAssistant, `"read":40`, `"read":4e1`, ErrMalformed},
		{"negative read", OpenCodeAssistant, `"read":40`, `"read":-1`, ErrMalformed},
		{"duplicate escaped member", OpenCodeAssistant, `"read":40`, `"read":40,"r\u0065ad":2`, ErrMalformed},
		{"input plus read overflow", OpenCodeAssistant, `"read":40`, `"read":9223372036854775807`, ErrOverflow},
		{"output plus reasoning overflow", OpenCodeAssistant, `"output":7`, `"output":9223372036854775807`, ErrOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := nativeBinding(tc.format)
			raw := map[NativeFormat]string{AGYGoogle: googleCompletion, AGYAnthropic: anthropicCompletion, OpenCodeAssistant: openCodeCompletion}[tc.format]
			bad := strings.Replace(raw, tc.before, tc.after, 1)
			if bad == raw {
				t.Fatal("bad test mutation")
			}
			frames := []NativeFrame{nativeFrame(raw), nativeFrame(bad)}
			got, err := a.Decode(b, frames, nativeSeal(t, a, b, frames))
			if !errors.Is(err, ErrUntrusted) || !errors.Is(err, tc.want) {
				t.Fatalf("expected untrusted %v, got %v", tc.want, err)
			}
			nativeGap(t, got)
		})
	}
}

func TestNativeSealedBoundsAndPartialFinalFrame(t *testing.T) {
	a := nativeTestAdapter(t)
	b := nativeBinding(AGYGoogle)
	valid := nativeFrame(googleCompletion)
	for _, invalid := range []NativeFrame{
		nativeFrame(`{"responseId":"private-example"`), nativeFrame(`{} {}`), nativeFrame(`null`), nativeFrame(`[]`), nativeFrame("{\"x\":\"\xff\"}"),
		{Data: valid.Data, AtMS: b.Scope.EndMS + 1}, {Data: valid.Data, AtMS: b.Scope.StartMS - 1},
		{Data: valid.Data, AtMS: valid.AtMS, BilledUSD: "0.1 EUR"}, {Data: valid.Data, AtMS: valid.AtMS, BilledUSD: "100000000000000000"},
		{Data: valid.Data, AtMS: valid.AtMS, BilledUSD: "4.8e-7"},
	} {
		frames := []NativeFrame{valid, invalid}
		got, err := a.Decode(b, frames, nativeSeal(t, a, b, frames))
		if !errors.Is(err, ErrUntrusted) || strings.Contains(err.Error(), "private-example") {
			t.Fatalf("unsafe failure: %v", err)
		}
		nativeGap(t, got)
	}
	full := nativeFrame(googleCompletion + strings.Repeat(" ", (1<<20)-len(googleCompletion)))
	if got := nativeDecode(t, a, b, full); got.Totals.Records != 1 {
		t.Fatal("1 MiB record should fit")
	}
	tooMany := make([]NativeFrame, 65)
	for i := range tooMany {
		tooMany[i] = full
	}
	for _, frames := range [][]NativeFrame{tooMany, {nativeFrame("")}, {nativeFrame(strings.Repeat("x", 1<<20+1))}} {
		if _, err := a.Producer.SealNative(b, frames); err == nil {
			t.Fatal("invalid size was sealed")
		}
		if _, err := a.Decode(b, frames, Attestation{}); !errors.Is(err, ErrUntrusted) {
			t.Fatalf("invalid size not rejected: %v", err)
		}
	}
}

func TestNativeBatchOverflowDoesNotReturnPartialTotals(t *testing.T) {
	a := nativeTestAdapter(t)
	b := nativeBinding(AGYAnthropic)
	first := nativeFrame(anthropicCompletion)
	second := nativeFrame(strings.Replace(anthropicCompletion, "msg_example", "msg_second", 1))
	huge := nativeFrame(strings.Replace(anthropicCompletion, `"output_tokens":10`, `"output_tokens":9223372036854775807`, 1))
	billed := first
	billed.BilledUSD, second.BilledUSD = "9223372036854.775807", "0.000001"
	for _, frames := range [][]NativeFrame{{huge, second}, {billed, second}} {
		got, err := a.Decode(b, frames, nativeSeal(t, a, b, frames))
		if !errors.Is(err, ErrOverflow) || !errors.Is(err, ErrUntrusted) {
			t.Fatalf("batch overflow: %v", err)
		}
		nativeGap(t, got)
	}
}

func TestNativeDisputesAndSessionKeys(t *testing.T) {
	a := nativeTestAdapter(t)
	b := nativeBinding(OpenCodeAssistant)
	first := nativeFrame(openCodeCompletion)
	first.BilledUSD = "0.000001"
	keep := nativeFrame(strings.Replace(openCodeCompletion, "msg_example", "msg_keep", 1))
	for _, change := range []func(*NativeFrame){
		func(f *NativeFrame) { f.BilledUSD = "0.000002" },
		func(f *NativeFrame) {
			f.Data = []byte(strings.Replace(openCodeCompletion, `"cost":0`, `"cost":0.01`, 1))
		},
		func(f *NativeFrame) {
			f.Data = []byte(strings.Replace(openCodeCompletion, `"write":10`, `"write":9`, 1))
		},
		func(f *NativeFrame) {
			f.Data = []byte(strings.NewReplacer(`"reasoning":3`, `"reasoning":4`, `"output":7`, `"output":6`).Replace(openCodeCompletion))
		},
	} {
		bad := first
		change(&bad)
		frames := []NativeFrame{first, keep, first, bad, first, bad}
		got, err := a.Decode(b, frames, nativeSeal(t, a, b, frames))
		want := Totals{Records: 1, KnownTokenRecords: 1, KnownCacheRecords: 1, InputTokens: 100, OutputTokens: 10, CacheReadTokens: 40, CacheWriteTokens: 10, DisputedRecords: 1, TokensUntrusted: true, CostUntrusted: true}
		if !errors.Is(err, ErrDuplicateConflict) || !errors.Is(err, ErrUntrusted) || got.Totals != want || len(got.Records) != 1 || got.Records[0].ID != b.requestID("msg_keep") {
			t.Fatalf("disputed record resurrected or unrelated one lost: %+v %v", got, err)
		}
	}
	original := nativeDecode(t, a, b, first).Records[0]
	b.Scope.Session += "x"
	b.Scope.LaunchNonce += "x"
	other := nativeDecode(t, a, b, first).Records[0]
	if original.ID == other.ID {
		t.Fatal("session-local OpenCode IDs collided")
	}
	b.Scope.Session = original.Scope.Session
	if again := nativeDecode(t, a, b, first).Records[0]; again.ID != original.ID {
		t.Fatal("nonce incorrectly became part of the request ID")
	}
}

func TestNativeRequestIDsAcrossFormats(t *testing.T) {
	a := nativeTestAdapter(t)
	ledger, err := NewLedger(a.Host)
	if err != nil {
		t.Fatal(err)
	}
	// Both formats report msg_example, but belong to distinct launches.
	anthropic := nativeBinding(AGYAnthropic)
	openCode := nativeBinding(OpenCodeAssistant)
	openCode.Scope.LaunchNonce += "-opencode"
	first := nativeDecode(t, a, anthropic, nativeFrame(anthropicCompletion)).Records[0]
	second := nativeDecode(t, a, openCode, nativeFrame(openCodeCompletion)).Records[0]
	if first.ID == second.ID {
		t.Fatal("shared raw message ID collided across formats")
	}
	for _, r := range []Record{first, second} {
		if dup, err := ledger.Apply(r); err != nil || dup {
			t.Fatalf("ingest %s: duplicate=%v, err=%v", r.Scope.Backend, dup, err)
		}
	}
	if got := ledger.Totals(); got.Records != 2 || got.DisputedRecords != 0 || got.InputTokens != 200 || got.OutputTokens != 20 {
		t.Fatalf("cross-format totals: %+v", got)
	}
}

func TestNativeAGYRequestIDsAcrossLaunches(t *testing.T) {
	a := nativeTestAdapter(t)
	for format, raw := range map[NativeFormat]string{AGYGoogle: googleCompletion, AGYAnthropic: anthropicCompletion} {
		b := nativeBinding(format)
		frame := nativeFrame(raw)
		original := nativeDecode(t, a, b, frame).Records[0]
		b.Scope.Session += "-other"
		b.Scope.LaunchNonce += "-other"
		if replay := nativeDecode(t, a, b, frame).Records[0]; replay.ID != original.ID {
			t.Fatalf("%s request ID changed with session and nonce", format)
		}
	}
}

func TestNativeConcurrentCaptureReplay(t *testing.T) {
	a := nativeTestAdapter(t)
	b := nativeBinding(AGYAnthropic)
	frames := []NativeFrame{nativeFrame(anthropicCompletion)}
	seal := nativeSeal(t, a, b, frames)
	ledger, err := NewLedger(a.Host)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			got, err := a.Decode(b, frames, seal)
			if err != nil || len(got.Records) != 1 {
				t.Errorf("decode: %+v, %v", got, err)
				return
			}
			if _, err := ledger.Apply(got.Records[0]); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := ledger.Totals(); got.Records != 1 || got.InputTokens != 100 || got.OutputTokens != 10 {
		t.Fatalf("concurrent delivery double counted: %+v", got)
	}
}
