package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strings"
	"sync"
	"testing"
)

func mustRate(t *testing.T, s string) Rate {
	t.Helper()
	r, err := ParseRate(s)
	if err != nil {
		t.Fatalf("ParseRate(%q): %v", s, err)
	}
	return r
}

func mustUSD(t *testing.T, s string) USD {
	t.Helper()
	u, err := ParseUSD(s)
	if err != nil {
		t.Fatalf("ParseUSD(%q): %v", s, err)
	}
	return u
}

func testTariff(t *testing.T) Tariff {
	t.Helper()
	return Tariff{
		Version:         "tariff-2026-01",
		Provider:        "provider-a",
		Model:           "model-alpha",
		BillingMode:     BillingMeteredAPI,
		Currency:        "USD",
		EffectiveFromMS: 1_700_000_000_000,
		Rates: Rates{
			UncachedInput: mustRate(t, "3"),
			CacheRead:     mustRate(t, "0.30"),
			CacheWrite:    mustRate(t, "3.75"),
			Output:        mustRate(t, "15"),
		},
	}
}

func validTokens() Tokens {
	return Tokens{
		Known:      true,
		In:         1_000_000,
		Out:        500_000,
		CacheKnown: true,
		Cached:     200_000,
		CacheWrite: 100_000,
	}
}

func validScope() Scope {
	return Scope{
		RunID:       "run-0001",
		Attempt:     1,
		LaunchNonce: "nonce-0001",
		Backend:     "pi",
		Model:       "model-alpha",
		Session:     "session-0001",
		StartOffset: 128,
		StartMS:     1_700_000_000_000,
		EndMS:       1_700_000_005_000,
	}
}

func testSigner(t *testing.T) *Signer {
	t.Helper()
	s, err := NewSigner("host-key-1", bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	return s
}

func mustCount(t *testing.T, digest string) Cost {
	t.Helper()
	cost := Cost{
		Known:        true,
		Micro:        10_035_000,
		Source:       SourceTariff,
		RateVersion:  "tariff-2026-01",
		TariffDigest: digest,
	}
	if len(digest) != 64 {
		t.Fatalf("bad test digest %q", digest)
	}
	return cost
}

func TestTokensPresenceAndValidation(t *testing.T) {
	valid := []Tokens{
		{},
		{Known: true, CacheKnown: true},
		{Known: true, CacheKnown: true, In: 0, Out: 0, Cached: 0, CacheWrite: 0},
		{Known: true, In: 100, Out: 50},
		{Known: true, In: 100, Out: 50, CacheKnown: true, Cached: 30, CacheWrite: 20},
		{Known: true, In: 0, Out: 5},
		{Known: true, In: 0, Out: 5, CacheKnown: true, Cached: 0, CacheWrite: 0},
	}
	for i, tok := range valid {
		if err := tok.Validate(); err != nil {
			t.Fatalf("valid[%d] %+v: %v", i, tok, err)
		}
	}

	invalid := []struct {
		name string
		tok  Tokens
		want error
	}{
		{"negative input", Tokens{Known: true, In: -1}, ErrMalformed},
		{"negative output", Tokens{Known: true, Out: -1}, ErrMalformed},
		{"negative cached", Tokens{Known: true, CacheKnown: true, Cached: -1}, ErrMalformed},
		{"negative cache write", Tokens{Known: true, CacheKnown: true, CacheWrite: -1}, ErrMalformed},
		{"unknown with input", Tokens{In: 1}, ErrMalformed},
		{"unknown with output", Tokens{Out: 1}, ErrMalformed},
		{"unknown with cache known", Tokens{CacheKnown: true}, ErrMalformed},
		{"unknown with cached", Tokens{Cached: 1}, ErrMalformed},
		{"unknown with cache write", Tokens{CacheWrite: 1}, ErrMalformed},
		{"cache unknown with cached", Tokens{Known: true, In: 10, Cached: 1}, ErrMalformed},
		{"cache unknown with cache write", Tokens{Known: true, In: 10, CacheWrite: 1}, ErrMalformed},
		{"cached exceeds inclusive input", Tokens{Known: true, In: 10, CacheKnown: true, Cached: 11}, ErrMalformed},
		{"cache write exceeds remaining input", Tokens{Known: true, In: 10, CacheKnown: true, Cached: 6, CacheWrite: 5}, ErrMalformed},
		{"cache sums exceed max input", Tokens{Known: true, In: math.MaxInt64, CacheKnown: true, Cached: math.MaxInt64 - 1, CacheWrite: 2}, ErrMalformed},
	}
	for _, tc := range invalid {
		if err := tc.tok.Validate(); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, err, tc.want)
		}
		if _, err := tc.tok.PlatformInts(); !errors.Is(err, tc.want) {
			t.Fatalf("%s platform conversion: got %v, want %v", tc.name, err, tc.want)
		}
	}

	got, err := Tokens{Known: true, In: 100, Out: 50, CacheKnown: true, Cached: 30, CacheWrite: 20}.PlatformInts()
	if err != nil {
		t.Fatalf("PlatformInts: %v", err)
	}
	if got != (PlatformInts{In: 100, Out: 50, Cached: 30, CacheWrite: 20}) {
		t.Fatalf("PlatformInts = %+v", got)
	}

	// Presence flags survive JSON even when measured counters are zero.
	raw, err := json.Marshal(Tokens{Known: true, CacheKnown: true})
	if err != nil {
		t.Fatalf("marshal tokens: %v", err)
	}
	if !strings.Contains(string(raw), `"tokens_known":true`) || !strings.Contains(string(raw), `"cache_known":true`) {
		t.Fatalf("measured zero lost presence: %s", raw)
	}
	var decoded Tokens
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal tokens: %v", err)
	}
	if !decoded.Known || !decoded.CacheKnown || decoded.In != 0 || decoded.Cached != 0 {
		t.Fatalf("roundtrip changed presence: %+v", decoded)
	}
}

func TestTokensPricingInputs(t *testing.T) {
	inputs, err := validTokens().PricingInputs()
	if err != nil {
		t.Fatalf("PricingInputs: %v", err)
	}
	want := PricingInputs{UncachedInput: 700_000, CacheRead: 200_000, CacheWrite: 100_000, Output: 500_000}
	if inputs != want {
		t.Fatalf("PricingInputs = %+v, want %+v", inputs, want)
	}

	if _, err := (Tokens{Known: true, In: 100}).PricingInputs(); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("missing cache presence: got %v, want ErrIncomplete", err)
	}
	outputOnly, err := (Tokens{Known: true, Out: 5}).PricingInputs()
	if err != nil {
		t.Fatalf("output-only pricing inputs: %v", err)
	}
	if outputOnly != (PricingInputs{Output: 5}) {
		t.Fatalf("output-only inputs = %+v", outputOnly)
	}
	if _, err := (Tokens{}).PricingInputs(); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("unknown tokens pricing: got %v, want ErrIncomplete", err)
	}
}

func TestCostChargeValidationAndSeparation(t *testing.T) {
	digest := strings.Repeat("a", 64)
	validCosts := []Cost{
		{Known: true, Source: SourceProvider},
		{Known: true, Micro: 450, Source: SourceProvider},
		{Known: true, Micro: 0, Source: SourceProvider, RateVersion: "provider-schema-1"},
		{Known: true, Micro: 0, Source: SourceTariff, RateVersion: "v1", TariffDigest: digest},
		{Known: true, Micro: 12, Source: SourceTariff, RateVersion: "v1", TariffDigest: digest},
		{Known: true, Micro: 0, Source: SourceProvider, ExactNum: "2", ExactDen: "5"},
		{Known: true, Micro: 1, Source: SourceProvider, ExactNum: "1", ExactDen: "2"},
		{Known: false, Source: SourceUnknown},
	}
	for i, c := range validCosts {
		if err := c.Validate(); err != nil {
			t.Fatalf("valid cost[%d] %+v: %v", i, c, err)
		}
	}

	invalidCosts := []struct {
		name string
		cost Cost
		want error
	}{
		{"empty source", Cost{}, ErrMalformed},
		{"invalid source", Cost{Source: "browser"}, ErrMalformed},
		{"negative micro", Cost{Known: true, Micro: -1, Source: SourceProvider}, ErrMalformed},
		{"unknown with micro", Cost{Source: SourceUnknown, Micro: 1}, ErrMalformed},
		{"unknown with provider source", Cost{Source: SourceProvider}, ErrMalformed},
		{"unknown with tariff source", Cost{Source: SourceTariff}, ErrMalformed},
		{"unknown with tariff version", Cost{Source: SourceUnknown, RateVersion: "v1"}, ErrMalformed},
		{"unknown with digest", Cost{Source: SourceUnknown, TariffDigest: digest}, ErrMalformed},
		{"known unknown source", Cost{Known: true, Source: SourceUnknown}, ErrIncomplete},
		{"provider with digest", Cost{Known: true, Source: SourceProvider, TariffDigest: digest}, ErrMalformed},
		{"tariff missing version", Cost{Known: true, Source: SourceTariff, TariffDigest: digest}, ErrIncomplete},
		{"tariff missing digest", Cost{Known: true, Source: SourceTariff, RateVersion: "v1"}, ErrMalformed},
		{"tariff short digest", Cost{Known: true, Source: SourceTariff, RateVersion: "v1", TariffDigest: "abc"}, ErrMalformed},
		{"tariff uppercase digest", Cost{Known: true, Source: SourceTariff, RateVersion: "v1", TariffDigest: strings.Repeat("A", 64)}, ErrMalformed},
		{"tariff nonhex digest", Cost{Known: true, Source: SourceTariff, RateVersion: "v1", TariffDigest: strings.Repeat("g", 64)}, ErrMalformed},
		{"provider whitespace version", Cost{Known: true, Source: SourceProvider, RateVersion: "bad version"}, ErrMalformed},
		{"unknown with exact", Cost{Source: SourceUnknown, ExactNum: "2", ExactDen: "5"}, ErrMalformed},
		{"exact missing den", Cost{Known: true, Micro: 0, Source: SourceProvider, ExactNum: "1"}, ErrMalformed},
		{"exact missing num", Cost{Known: true, Micro: 0, Source: SourceProvider, ExactDen: "2"}, ErrMalformed},
		{"exact leading zero", Cost{Known: true, Micro: 0, Source: SourceProvider, ExactNum: "02", ExactDen: "5"}, ErrMalformed},
		{"exact zero den", Cost{Known: true, Micro: 0, Source: SourceProvider, ExactNum: "1", ExactDen: "0"}, ErrMalformed},
		{"exact unreduced", Cost{Known: true, Micro: 0, Source: SourceProvider, ExactNum: "2", ExactDen: "4"}, ErrMalformed},
		{"exact integer den", Cost{Known: true, Micro: 0, Source: SourceProvider, ExactNum: "0", ExactDen: "1"}, ErrMalformed},
		{"exact negative sign", Cost{Known: true, Micro: 0, Source: SourceProvider, ExactNum: "-1", ExactDen: "2"}, ErrMalformed},
		{"exact rounds to other micro", Cost{Known: true, Micro: 0, Source: SourceProvider, ExactNum: "1", ExactDen: "2"}, ErrMalformed},
		{"exact numerator too long", Cost{Known: true, Micro: 0, Source: SourceProvider, ExactNum: strings.Repeat("9", maxExactDigits+1), ExactDen: "2"}, ErrMalformed},
		{"exact denominator too long", Cost{Known: true, Micro: 0, Source: SourceProvider, ExactNum: "1", ExactDen: strings.Repeat("9", maxExactDigits+1)}, ErrMalformed},
	}
	for _, tc := range invalidCosts {
		if err := tc.cost.Validate(); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}

	validCharges := []Charge{
		{},
		{Known: true},
		{Known: true, Micro: 450},
	}
	for i, c := range validCharges {
		if err := c.Validate(); err != nil {
			t.Fatalf("valid charge[%d]: %v", i, err)
		}
	}
	for _, tc := range []struct {
		name string
		c    Charge
		want error
	}{
		{"unknown with micro", Charge{Micro: 1}, ErrMalformed},
		{"negative known", Charge{Known: true, Micro: -1}, ErrMalformed},
	} {
		if err := tc.c.Validate(); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}

	// Prepaid subscription allocation: measured non-zero cost allocation with a
	// verified zero incremental charge.
	prepaid := Accounting{
		Tokens: validTokens(),
		Cost:   mustCount(t, digest),
		Charge: Charge{Known: true, Micro: 0},
	}
	if err := prepaid.Validate(); err != nil {
		t.Fatalf("prepaid allocation: %v", err)
	}
	// The same allocation can carry an explicit positive incremental charge for
	// a metered route; the two fields remain independent.
	metered := prepaid
	metered.Charge = Charge{Known: true, Micro: 10_035_000}
	if err := metered.Validate(); err != nil {
		t.Fatalf("metered charge: %v", err)
	}
	if prepaid.Cost.Micro != metered.Cost.Micro || prepaid.Charge.Micro == metered.Charge.Micro {
		t.Fatalf("charge must be tracked separately from allocation: %+v vs %+v", prepaid, metered)
	}

	if err := UnknownAccounting().Validate(); err != nil {
		t.Fatalf("UnknownAccounting: %v", err)
	}
	if UnknownAccounting() != (Accounting{Cost: Cost{Source: SourceUnknown}}) {
		t.Fatalf("UnknownAccounting mutated")
	}

	// Tariff cost requires measured tokens and cache presence for input.
	noTokens := Accounting{Cost: mustCount(t, digest)}
	if err := noTokens.Validate(); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("tariff without tokens: got %v, want ErrIncomplete", err)
	}
	missingCache := Accounting{
		Tokens: Tokens{Known: true, In: 10, Out: 2},
		Cost:   mustCount(t, digest),
	}
	if err := missingCache.Validate(); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("tariff without cache presence: got %v, want ErrIncomplete", err)
	}
	outputOnly := Accounting{
		Tokens: Tokens{Known: true, Out: 2},
		Cost:   mustCount(t, digest),
	}
	if err := outputOnly.Validate(); err != nil {
		t.Fatalf("output-only tariff accounting: %v", err)
	}

	// Malformed tokens or charge still fail validation.
	if err := (Accounting{Tokens: Tokens{In: -1}, Cost: Cost{Source: SourceUnknown}}).Validate(); !errors.Is(err, ErrMalformed) {
		t.Fatalf("bad tokens not rejected: %v", err)
	}
	if err := (Accounting{Cost: Cost{Source: SourceUnknown}, Charge: Charge{Micro: 1}}).Validate(); !errors.Is(err, ErrMalformed) {
		t.Fatalf("bad charge not rejected: %v", err)
	}
}

func TestScopeValidation(t *testing.T) {
	if err := validScope().Validate(); err != nil {
		t.Fatalf("valid scope: %v", err)
	}
	instant := validScope()
	instant.EndMS = instant.StartMS
	if err := instant.Validate(); err != nil {
		t.Fatalf("instant scope: %v", err)
	}

	mutations := []struct {
		name string
		edit func(*Scope)
		want error
	}{
		{"empty run", func(s *Scope) { s.RunID = "" }, ErrScope},
		{"whitespace run", func(s *Scope) { s.RunID = "run 1" }, ErrScope},
		{"control run", func(s *Scope) { s.RunID = "run\x001" }, ErrScope},
		{"overlong run", func(s *Scope) { s.RunID = strings.Repeat("r", maxIdentifierLen+1) }, ErrScope},
		{"invalid utf8 run", func(s *Scope) { s.RunID = "\xff" }, ErrScope},
		{"zero attempt", func(s *Scope) { s.Attempt = 0 }, ErrScope},
		{"negative attempt", func(s *Scope) { s.Attempt = -1 }, ErrScope},
		{"empty nonce", func(s *Scope) { s.LaunchNonce = "" }, ErrScope},
		{"empty backend", func(s *Scope) { s.Backend = "" }, ErrScope},
		{"empty model", func(s *Scope) { s.Model = "" }, ErrScope},
		{"empty session", func(s *Scope) { s.Session = "" }, ErrScope},
		{"negative offset", func(s *Scope) { s.StartOffset = -1 }, ErrScope},
		{"zero start", func(s *Scope) { s.StartMS = 0 }, ErrScope},
		{"end before start", func(s *Scope) { s.EndMS = s.StartMS - 1 }, ErrScope},
	}
	for _, tc := range mutations {
		sc := validScope()
		tc.edit(&sc)
		if err := sc.Validate(); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestSignerAttestationScopeAndTamper(t *testing.T) {
	for _, tc := range []struct {
		name  string
		keyID string
		key   []byte
	}{
		{"empty key id", "", bytes.Repeat([]byte{1}, 32)},
		{"whitespace key id", "bad key", bytes.Repeat([]byte{1}, 32)},
		{"short key", "key-1", bytes.Repeat([]byte{1}, 31)},
	} {
		if _, err := NewSigner(tc.keyID, tc.key); !errors.Is(err, ErrMalformed) {
			t.Fatalf("%s: got %v, want ErrMalformed", tc.name, err)
		}
	}

	digest := strings.Repeat("b", 64)
	accounting := Accounting{
		Tokens: validTokens(),
		Cost:   mustCount(t, digest),
		Charge: Charge{Known: true, Micro: 500},
	}
	scope := validScope()

	key := bytes.Repeat([]byte{0x11}, 32)
	signer, err := NewSigner("host-key-1", key)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	// Mutating the caller's slice after NewSigner must not alter the key.
	for i := range key {
		key[i] = 0
	}
	if signer.KeyID() != "host-key-1" {
		t.Fatalf("KeyID = %q", signer.KeyID())
	}
	record, err := signer.SignRecord("record-0001", scope, accounting)
	if err != nil {
		t.Fatalf("SignRecord: %v", err)
	}
	if record.Attestation.Version != AttestationVersion || record.Attestation.KeyID != "host-key-1" || !isLowerHex64(record.Attestation.MAC) {
		t.Fatalf("unexpected attestation: %+v", record.Attestation)
	}
	if err := signer.VerifyRecord(record); err != nil {
		t.Fatalf("VerifyRecord: %v", err)
	}
	again, err := signer.SignRecord("record-0001", scope, accounting)
	if err != nil {
		t.Fatalf("SignRecord again: %v", err)
	}
	if again.Attestation.MAC != record.Attestation.MAC {
		t.Fatalf("signature is not deterministic")
	}
	// KeyID and AttestationVersion are bound directly into the HMAC input.
	sameKeyOtherID, err := NewSigner("host-key-2", bytes.Repeat([]byte{0x11}, 32))
	if err != nil {
		t.Fatalf("NewSigner same key other id: %v", err)
	}
	otherIDRecord, err := sameKeyOtherID.SignRecord("record-0001", scope, accounting)
	if err != nil {
		t.Fatalf("SignRecord other id: %v", err)
	}
	if otherIDRecord.Attestation.MAC == record.Attestation.MAC {
		t.Fatalf("key id must be bound into canonical bytes")
	}
	canonical := canonicalBytes("host-key-1", AttestationVersion, "record-0001", scope, accounting)
	otherVersion := canonicalBytes("host-key-1", "usage-v2", "record-0001", scope, accounting)
	if bytes.Equal(canonical, otherVersion) {
		t.Fatalf("attestation version must be bound into canonical bytes")
	}
	otherKeyID := canonicalBytes("host-key-2", AttestationVersion, "record-0001", scope, accounting)
	if bytes.Equal(canonical, otherKeyID) {
		t.Fatalf("key id must be bound into canonical bytes")
	}
	// Untrusted error sentinels compose with ErrUntrusted.
	for _, sentinel := range []error{ErrDuplicateConflict, ErrAttestation, ErrScope} {
		if !errors.Is(sentinel, ErrUntrusted) {
			t.Fatalf("%v does not wrap ErrUntrusted", sentinel)
		}
	}

	if _, err := (*Signer)(nil).SignRecord("record-0001", scope, accounting); !errors.Is(err, ErrMalformed) {
		t.Fatalf("nil signer sign: got %v", err)
	}
	if err := (*Signer)(nil).VerifyRecord(record); !errors.Is(err, ErrMalformed) {
		t.Fatalf("nil signer verify: got %v", err)
	}
	if (*Signer)(nil).KeyID() != "" {
		t.Fatalf("nil signer key id")
	}

	// Every signed scope and accounting field changes the MAC.
	tampers := []struct {
		name string
		edit func(*Record)
	}{
		{"id", func(r *Record) { r.ID = "record-0002" }},
		{"run id", func(r *Record) { r.Scope.RunID = "run-0002" }},
		{"attempt", func(r *Record) { r.Scope.Attempt = 2 }},
		{"launch nonce", func(r *Record) { r.Scope.LaunchNonce = "nonce-0002" }},
		{"backend", func(r *Record) { r.Scope.Backend = "codex" }},
		{"model", func(r *Record) { r.Scope.Model = "model-beta" }},
		{"session", func(r *Record) { r.Scope.Session = "session-0002" }},
		{"start offset", func(r *Record) { r.Scope.StartOffset++ }},
		{"start ms", func(r *Record) { r.Scope.StartMS++ }},
		{"end ms", func(r *Record) { r.Scope.EndMS++ }},
		{"tokens in", func(r *Record) { r.Accounting.Tokens.In++ }},
		{"tokens out", func(r *Record) { r.Accounting.Tokens.Out++ }},
		{"tokens known", func(r *Record) { r.Accounting.Tokens = Tokens{Known: true, CacheKnown: true} }},
		{"cache known", func(r *Record) {
			r.Accounting.Tokens.CacheKnown = false
			r.Accounting.Tokens.Cached = 0
			r.Accounting.Tokens.CacheWrite = 0
			r.Accounting.Cost.Source = SourceProvider
			r.Accounting.Cost.RateVersion = ""
			r.Accounting.Cost.TariffDigest = ""
		}},
		{"cached", func(r *Record) { r.Accounting.Tokens.Cached-- }},
		{"cache write", func(r *Record) { r.Accounting.Tokens.CacheWrite-- }},
		{"cost known", func(r *Record) { r.Accounting.Cost = Cost{Source: SourceUnknown} }},
		{"cost micro", func(r *Record) { r.Accounting.Cost.Micro++ }},
		{"cost source", func(r *Record) {
			r.Accounting.Cost.Source = SourceProvider
			r.Accounting.Cost.TariffDigest = ""
			r.Accounting.Cost.RateVersion = ""
		}},
		{"cost version", func(r *Record) { r.Accounting.Cost.RateVersion = "tariff-2026-02" }},
		{"cost digest", func(r *Record) { r.Accounting.Cost.TariffDigest = strings.Repeat("c", 64) }},
		{"charge known", func(r *Record) { r.Accounting.Charge = Charge{} }},
		{"charge micro", func(r *Record) { r.Accounting.Charge.Micro++ }},
	}
	for _, tc := range tampers {
		tampered := record
		tc.edit(&tampered)
		if err := signer.VerifyRecord(tampered); !errors.Is(err, ErrAttestation) {
			t.Fatalf("tamper %s: got %v, want ErrAttestation", tc.name, err)
		}
	}

	// Exact rational cost provenance is validated and bound into the HMAC.
	exactAccounting := accounting
	exactAccounting.Cost = Cost{Known: true, Micro: 0, Source: SourceProvider, ExactNum: "1", ExactDen: "3"}
	exactRecord, err := signer.SignRecord("record-exact", scope, exactAccounting)
	if err != nil {
		t.Fatalf("SignRecord exact: %v", err)
	}
	if err := signer.VerifyRecord(exactRecord); err != nil {
		t.Fatalf("VerifyRecord exact: %v", err)
	}
	tamperedExact := exactRecord
	// 1/4 also rounds half-up to 0 micro, so only the MAC can catch this swap.
	tamperedExact.Accounting.Cost.ExactNum = "1"
	tamperedExact.Accounting.Cost.ExactDen = "4"
	if err := signer.VerifyRecord(tamperedExact); !errors.Is(err, ErrAttestation) {
		t.Fatalf("exact provenance tamper: got %v, want ErrAttestation", err)
	}

	attTampers := []struct {
		name string
		edit func(*Attestation)
	}{
		{"version", func(a *Attestation) { a.Version = "usage-v2" }},
		{"key id", func(a *Attestation) { a.KeyID = "host-key-2" }},
		{"uppercase mac", func(a *Attestation) { a.MAC = strings.ToUpper(a.MAC) }},
		{"short mac", func(a *Attestation) { a.MAC = a.MAC[:62] }},
		{"nonhex mac", func(a *Attestation) { a.MAC = strings.Repeat("z", 64) }},
		{"flipped mac", func(a *Attestation) {
			if a.MAC[0] == '0' {
				a.MAC = "1" + a.MAC[1:]
			} else {
				a.MAC = "0" + a.MAC[1:]
			}
		}},
	}
	for _, tc := range attTampers {
		tampered := record
		tc.edit(&tampered.Attestation)
		if err := signer.VerifyRecord(tampered); !errors.Is(err, ErrAttestation) {
			t.Fatalf("attestation tamper %s: got %v, want ErrAttestation", tc.name, err)
		}
	}

	// Attestation checks run before accounting validation, so untrusted input
	// never triggers exact-rational GCD work.
	unauthenticated := record
	unauthenticated.ID = "record-unauthenticated"
	unauthenticated.Attestation.MAC = strings.Repeat("0", 64)
	unauthenticated.Accounting.Cost = Cost{
		Known:    true,
		Micro:    0,
		Source:   SourceProvider,
		ExactNum: strings.Repeat("9", maxExactDigits+1),
		ExactDen: "2",
	}
	if err := signer.VerifyRecord(unauthenticated); !errors.Is(err, ErrAttestation) {
		t.Fatalf("unauthenticated malformed accounting: got %v, want ErrAttestation", err)
	}

	other, err := NewSigner("host-key-1", bytes.Repeat([]byte{0x22}, 32))
	if err != nil {
		t.Fatalf("NewSigner other: %v", err)
	}
	if err := other.VerifyRecord(record); !errors.Is(err, ErrAttestation) {
		t.Fatalf("wrong key: got %v, want ErrAttestation", err)
	}
	otherID, err := NewSigner("host-key-2", bytes.Repeat([]byte{0x11}, 32))
	if err != nil {
		t.Fatalf("NewSigner other id: %v", err)
	}
	if err := otherID.VerifyRecord(record); !errors.Is(err, ErrAttestation) {
		t.Fatalf("wrong key id: got %v, want ErrAttestation", err)
	}

	// Sign refuses malformed inputs rather than signing partial evidence.
	if _, err := signer.SignRecord("", scope, accounting); !errors.Is(err, ErrMalformed) {
		t.Fatalf("empty id sign: got %v", err)
	}
	badScope := scope
	badScope.EndMS = badScope.StartMS - 1
	if _, err := signer.SignRecord("record-0002", badScope, accounting); !errors.Is(err, ErrScope) {
		t.Fatalf("bad scope sign: got %v", err)
	}
	badAccounting := accounting
	badAccounting.Tokens.In = -1
	if _, err := signer.SignRecord("record-0002", scope, badAccounting); !errors.Is(err, ErrMalformed) {
		t.Fatalf("bad accounting sign: got %v", err)
	}
}

func signedTestRecord(t *testing.T, signer *Signer, id string, scope Scope, accounting Accounting) Record {
	t.Helper()
	rec, err := signer.SignRecord(id, scope, accounting)
	if err != nil {
		t.Fatalf("SignRecord(%q): %v", id, err)
	}
	return rec
}

func TestLedgerIdempotencyConflictsAndTotals(t *testing.T) {
	signer := testSigner(t)
	if _, err := NewLedger(nil); !errors.Is(err, ErrMalformed) {
		t.Fatalf("nil signer ledger: %v", err)
	}
	ledger, err := NewLedger(signer)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	if _, err := (*Ledger)(nil).Apply(Record{}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("nil ledger apply: %v", err)
	}
	if (*Ledger)(nil).Totals() != (Totals{}) {
		t.Fatalf("nil ledger totals")
	}

	digest := strings.Repeat("d", 64)
	firstAccounting := Accounting{
		Tokens: validTokens(),
		Cost:   mustCount(t, digest),
		Charge: Charge{Known: true, Micro: 10_035_000},
	}
	first := signedTestRecord(t, signer, "record-1", validScope(), firstAccounting)
	duplicate, err := ledger.Apply(first)
	if err != nil || duplicate {
		t.Fatalf("first apply: duplicate=%v err=%v", duplicate, err)
	}
	want := Totals{
		Records:            1,
		KnownTokenRecords:  1,
		KnownCacheRecords:  1,
		KnownCostRecords:   1,
		KnownChargeRecords: 1,
		InputTokens:        1_000_000,
		OutputTokens:       500_000,
		CacheReadTokens:    200_000,
		CacheWriteTokens:   100_000,
		CostMicro:          10_035_000,
		ChargeMicro:        10_035_000,
	}
	if got := ledger.Totals(); got != want {
		t.Fatalf("totals after first = %+v, want %+v", got, want)
	}

	duplicate, err = ledger.Apply(first)
	if err != nil || !duplicate {
		t.Fatalf("repeat apply: duplicate=%v err=%v", duplicate, err)
	}
	if got := ledger.Totals(); got != want {
		t.Fatalf("duplicate changed totals: %+v", got)
	}

	// A tampered record with a fresh ID is rejected without changing totals.
	forged := signedTestRecord(t, signer, "record-forged", validScope(), firstAccounting)
	forged.Accounting.Charge.Micro++
	if _, err := ledger.Apply(forged); !errors.Is(err, ErrAttestation) {
		t.Fatalf("forged apply: got %v, want ErrAttestation", err)
	}
	if got := ledger.Totals(); got != want {
		t.Fatalf("forged changed totals: %+v", got)
	}

	// Unknown measurement is valid, explicit and does not invent cost or tokens.
	unknown := signedTestRecord(t, signer, "record-2", validScope(), UnknownAccounting())
	duplicate, err = ledger.Apply(unknown)
	if err != nil || duplicate {
		t.Fatalf("unknown apply: duplicate=%v err=%v", duplicate, err)
	}
	want.Records = 2
	if got := ledger.Totals(); got != want {
		t.Fatalf("unknown record totals = %+v, want %+v", got, want)
	}

	// Partial measurement: tokens known, cache unknown, cost provider reported,
	// charge unknown. Known-cache and known-charge counters stay unchanged.
	partialAccounting := Accounting{
		Tokens: Tokens{Known: true, In: 10, Out: 5},
		Cost:   Cost{Known: true, Micro: 1234, Source: SourceProvider},
	}
	partial := signedTestRecord(t, signer, "record-3", validScope(), partialAccounting)
	duplicate, err = ledger.Apply(partial)
	if err != nil || duplicate {
		t.Fatalf("partial apply: duplicate=%v err=%v", duplicate, err)
	}
	want.Records = 3
	want.KnownTokenRecords = 2
	want.KnownCostRecords = 2
	want.InputTokens += 10
	want.OutputTokens += 5
	want.CostMicro += 1234
	if got := ledger.Totals(); got != want {
		t.Fatalf("partial totals = %+v, want %+v", got, want)
	}

	var nilLedger *Ledger
	if nilLedger.Totals() != (Totals{}) {
		t.Fatalf("nil ledger totals must be zero")
	}
}

func TestLedgerConflictingDuplicateInvalidatesDisputedMeasurements(t *testing.T) {
	signer := testSigner(t)
	ledger, err := NewLedger(signer)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}

	keepAccounting := Accounting{
		Tokens: Tokens{Known: true, In: 10, Out: 5, CacheKnown: true, Cached: 2, CacheWrite: 1},
		Cost:   Cost{Known: true, Micro: 100, Source: SourceProvider},
		Charge: Charge{Known: true, Micro: 50},
	}
	keep := signedTestRecord(t, signer, "keep-1", validScope(), keepAccounting)
	if _, err := ledger.Apply(keep); err != nil {
		t.Fatalf("keep apply: %v", err)
	}

	dupAccounting := Accounting{
		Tokens: Tokens{Known: true, In: 20, Out: 10, CacheKnown: true, Cached: 4, CacheWrite: 2},
		Cost:   Cost{Known: true, Micro: 200, Source: SourceProvider},
		Charge: Charge{Known: true, Micro: 80},
	}
	firstDup := signedTestRecord(t, signer, "dup-1", validScope(), dupAccounting)
	if duplicate, err := ledger.Apply(firstDup); err != nil || duplicate {
		t.Fatalf("dup first apply: duplicate=%v err=%v", duplicate, err)
	}
	beforeConflict := ledger.Totals()
	if beforeConflict.Records != 2 || beforeConflict.InputTokens != 30 || beforeConflict.CostMicro != 300 || beforeConflict.ChargeMicro != 130 {
		t.Fatalf("totals before conflict = %+v", beforeConflict)
	}

	conflictAccounting := dupAccounting
	conflictAccounting.Charge.Micro = 81
	conflict := signedTestRecord(t, signer, "dup-1", validScope(), conflictAccounting)
	if _, err := ledger.Apply(conflict); !errors.Is(err, ErrDuplicateConflict) || !errors.Is(err, ErrUntrusted) {
		t.Fatalf("conflicting duplicate: got %v, want ErrDuplicateConflict wrapping ErrUntrusted", err)
	}
	wantDisputed := Totals{
		Records:            1,
		KnownTokenRecords:  1,
		KnownCacheRecords:  1,
		KnownCostRecords:   1,
		KnownChargeRecords: 1,
		InputTokens:        10,
		OutputTokens:       5,
		CacheReadTokens:    2,
		CacheWriteTokens:   1,
		CostMicro:          100,
		ChargeMicro:        50,
		DisputedRecords:    1,
		TokensUntrusted:    true,
		CostUntrusted:      true,
		ChargeUntrusted:    true,
	}
	if got := ledger.Totals(); got != wantDisputed {
		t.Fatalf("totals after conflict = %+v, want %+v", got, wantDisputed)
	}

	// Replays of the disputed ID stay rejected forever, identical or not.
	if _, err := ledger.Apply(firstDup); !errors.Is(err, ErrDuplicateConflict) {
		t.Fatalf("replay accepted record of disputed id: got %v, want ErrDuplicateConflict", err)
	}
	if _, err := ledger.Apply(conflict); !errors.Is(err, ErrDuplicateConflict) {
		t.Fatalf("replay conflicting record of disputed id: got %v, want ErrDuplicateConflict", err)
	}
	third := signedTestRecord(t, signer, "dup-1", validScope(), keepAccounting)
	if _, err := ledger.Apply(third); !errors.Is(err, ErrDuplicateConflict) {
		t.Fatalf("third variant of disputed id: got %v, want ErrDuplicateConflict", err)
	}
	if got := ledger.Totals(); got != wantDisputed {
		t.Fatalf("replays changed totals: %+v", got)
	}

	// Unrelated uncontested records remain intact while untrusted flags persist.
	after := signedTestRecord(t, signer, "after-1", validScope(), Accounting{
		Cost:   Cost{Known: true, Micro: 7, Source: SourceProvider},
		Charge: Charge{Known: true, Micro: 0},
	})
	if _, err := ledger.Apply(after); err != nil {
		t.Fatalf("after apply: %v", err)
	}
	wantAfter := wantDisputed
	wantAfter.Records = 2
	wantAfter.KnownCostRecords = 2
	wantAfter.KnownChargeRecords = 2
	wantAfter.CostMicro = 107
	if got := ledger.Totals(); got != wantAfter {
		t.Fatalf("totals after uncontested record = %+v, want %+v", got, wantAfter)
	}

	// Scope-only conflicts invalidate only dimensions the disputed record measured.
	scopeLedger, err := NewLedger(signer)
	if err != nil {
		t.Fatalf("NewLedger scope: %v", err)
	}
	tokenOnly := Accounting{Tokens: validTokens(), Cost: Cost{Source: SourceUnknown}}
	scopeRecord := signedTestRecord(t, signer, "scope-dup", validScope(), tokenOnly)
	if _, err := scopeLedger.Apply(scopeRecord); err != nil {
		t.Fatalf("scope record apply: %v", err)
	}
	changedScope := validScope()
	changedScope.Model = "model-beta"
	scopeConflict := signedTestRecord(t, signer, "scope-dup", changedScope, tokenOnly)
	if _, err := scopeLedger.Apply(scopeConflict); !errors.Is(err, ErrDuplicateConflict) {
		t.Fatalf("scope conflict: got %v, want ErrDuplicateConflict", err)
	}
	gotScope := scopeLedger.Totals()
	if gotScope != (Totals{DisputedRecords: 1, TokensUntrusted: true}) {
		t.Fatalf("scope conflict totals = %+v", gotScope)
	}
}

func TestLedgerLaunchScopePinningAndOverlappingSessions(t *testing.T) {
	signer := testSigner(t)
	ledger, err := NewLedger(signer)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	acct := Accounting{
		Tokens: Tokens{Known: true, In: 100, Out: 20, CacheKnown: true},
		Cost:   Cost{Known: true, Micro: 10, Source: SourceProvider},
	}
	baseScope := Scope{
		RunID:       "run-0001",
		Attempt:     1,
		LaunchNonce: "nonce-0001",
		Backend:     "pi",
		Model:       "model-alpha",
		Session:     "session-0001",
		StartOffset: 100,
		StartMS:     1_000,
		EndMS:       3_000,
	}
	first := signedTestRecord(t, signer, "seg-1", baseScope, acct)
	if _, err := ledger.Apply(first); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	// Legitimate multiple records bound to the same launch nonce are allowed.
	second := signedTestRecord(t, signer, "seg-2", baseScope, acct)
	if _, err := ledger.Apply(second); err != nil {
		t.Fatalf("same launch second record: %v", err)
	}
	if got := ledger.Totals(); got.Records != 2 || got.InputTokens != 200 {
		t.Fatalf("totals after same-launch records = %+v", got)
	}

	// Same launch nonce with a mismatched end time is rejected.
	wrongEnd := baseScope
	wrongEnd.EndMS = 4_000
	wrongEndRec := signedTestRecord(t, signer, "seg-endms", wrongEnd, acct)
	if _, err := ledger.Apply(wrongEndRec); !errors.Is(err, ErrScope) || !errors.Is(err, ErrUntrusted) {
		t.Fatalf("mismatched end_ms: got %v, want ErrScope wrapping ErrUntrusted", err)
	}

	// Same launch nonce with a rebound pinned scope identity is rejected.
	rebound := baseScope
	rebound.RunID = "run-0002"
	reboundRec := signedTestRecord(t, signer, "seg-rebound", rebound, acct)
	if _, err := ledger.Apply(reboundRec); !errors.Is(err, ErrScope) || !errors.Is(err, ErrUntrusted) {
		t.Fatalf("rebound launch scope: got %v, want ErrScope wrapping ErrUntrusted", err)
	}

	// Different launch nonce, same (backend, session), overlapping interval.
	overlap := baseScope
	overlap.LaunchNonce = "nonce-0002"
	overlap.StartOffset = 200
	overlap.StartMS = 2_000
	overlap.EndMS = 4_000
	overlapRec := signedTestRecord(t, signer, "seg-overlap", overlap, acct)
	if _, err := ledger.Apply(overlapRec); !errors.Is(err, ErrScope) || !errors.Is(err, ErrUntrusted) {
		t.Fatalf("overlapping session: got %v, want ErrScope wrapping ErrUntrusted", err)
	}

	// Different launch nonce with the same start offset is also rejected even
	// when its interval is disjoint.
	sameOffset := baseScope
	sameOffset.LaunchNonce = "nonce-0003"
	sameOffset.StartMS = 5_000
	sameOffset.EndMS = 6_000
	sameOffsetRec := signedTestRecord(t, signer, "seg-offset", sameOffset, acct)
	if _, err := ledger.Apply(sameOffsetRec); !errors.Is(err, ErrScope) {
		t.Fatalf("matching start offset: got %v, want ErrScope", err)
	}

	if got := ledger.Totals(); got.Records != 2 || got.InputTokens != 200 || got.CostMicro != 20 {
		t.Fatalf("rejected sessions mutated totals: %+v", got)
	}

	// A subsequent non-overlapping segment on the same session with a distinct
	// launch nonce and start offset is accepted.
	later := baseScope
	later.LaunchNonce = "nonce-0004"
	later.StartOffset = 300
	later.StartMS = 3_001
	later.EndMS = 5_000
	laterRec := signedTestRecord(t, signer, "seg-later", later, acct)
	if _, err := ledger.Apply(laterRec); err != nil {
		t.Fatalf("non-overlapping subsequent segment: %v", err)
	}
	if got := ledger.Totals(); got.Records != 3 || got.InputTokens != 300 || got.CostMicro != 30 {
		t.Fatalf("totals after later segment = %+v", got)
	}

	// The same session name under another backend is a distinct session key.
	otherBackend := baseScope
	otherBackend.LaunchNonce = "nonce-0005"
	otherBackend.Backend = "codex"
	otherBackend.StartOffset = 400
	otherBackend.StartMS = 2_000
	otherBackend.EndMS = 4_000
	otherBackendRec := signedTestRecord(t, signer, "seg-other-backend", otherBackend, acct)
	if _, err := ledger.Apply(otherBackendRec); err != nil {
		t.Fatalf("other backend same session name: %v", err)
	}
}

func TestLedgerDisputedScopeRetention(t *testing.T) {
	signer := testSigner(t)
	if _, err := NewLedger(signer); err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	ledger, err := NewLedger(signer)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	acct := Accounting{
		Tokens: Tokens{Known: true, In: 10, Out: 5, CacheKnown: true},
		Cost:   Cost{Known: true, Micro: 10, Source: SourceProvider},
	}
	base := Scope{
		RunID:       "run-ret",
		Attempt:     1,
		LaunchNonce: "nonce-ret",
		Backend:     "pi",
		Model:       "model-alpha",
		Session:     "session-ret",
		StartOffset: 100,
		StartMS:     1_000,
		EndMS:       3_000,
	}
	first := signedTestRecord(t, signer, "ret-1", base, acct)
	if _, err := ledger.Apply(first); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	conflictAcct := acct
	conflictAcct.Cost.Micro = 11
	conflict := signedTestRecord(t, signer, "ret-1", base, conflictAcct)
	if _, err := ledger.Apply(conflict); !errors.Is(err, ErrDuplicateConflict) {
		t.Fatalf("conflicting duplicate: got %v, want ErrDuplicateConflict", err)
	}

	// After the accepted entry is removed from seen, its launch/session scope
	// binding remains enforced against all future records.
	overlap := base
	overlap.RunID = "run-ret-2"
	overlap.LaunchNonce = "nonce-ret-2"
	overlap.StartOffset = 200
	overlap.StartMS = 2_000
	overlap.EndMS = 4_000
	overlapRec := signedTestRecord(t, signer, "ret-overlap", overlap, acct)
	if _, err := ledger.Apply(overlapRec); !errors.Is(err, ErrScope) || !errors.Is(err, ErrUntrusted) {
		t.Fatalf("post-dispute overlapping segment: got %v, want ErrScope wrapping ErrUntrusted", err)
	}
	rebound := base
	rebound.RunID = "run-ret-rebound"
	reboundRec := signedTestRecord(t, signer, "ret-rebound", rebound, acct)
	if _, err := ledger.Apply(reboundRec); !errors.Is(err, ErrScope) || !errors.Is(err, ErrUntrusted) {
		t.Fatalf("post-dispute rebound launch: got %v, want ErrScope wrapping ErrUntrusted", err)
	}
	wrongEnd := base
	wrongEnd.EndMS = 3_500
	wrongEndRec := signedTestRecord(t, signer, "ret-endms", wrongEnd, acct)
	if _, err := ledger.Apply(wrongEndRec); !errors.Is(err, ErrScope) {
		t.Fatalf("post-dispute mismatched end_ms: got %v, want ErrScope", err)
	}
	want := Totals{
		DisputedRecords: 1,
		TokensUntrusted: true,
		CostUntrusted:   true,
	}
	if got := ledger.Totals(); got != want {
		t.Fatalf("post-dispute totals = %+v, want %+v", got, want)
	}

	// Scope-only conflict on UnknownAccounting retains the accepted scope cleanly.
	unknownLedger, err := NewLedger(signer)
	if err != nil {
		t.Fatalf("NewLedger unknown: %v", err)
	}
	unknownScope := base
	unknownScope.RunID = "run-unk"
	unknownScope.LaunchNonce = "nonce-unk"
	unknownScope.Session = "session-unk"
	unknownScope.StartOffset = 500
	unknownScope.StartMS = 10_000
	unknownScope.EndMS = 12_000
	unknown := signedTestRecord(t, signer, "unk-1", unknownScope, UnknownAccounting())
	if _, err := unknownLedger.Apply(unknown); err != nil {
		t.Fatalf("unknown apply: %v", err)
	}
	changedScope := unknownScope
	changedScope.Model = "model-beta"
	unknownConflict := signedTestRecord(t, signer, "unk-1", changedScope, UnknownAccounting())
	if _, err := unknownLedger.Apply(unknownConflict); !errors.Is(err, ErrDuplicateConflict) {
		t.Fatalf("scope-only unknown conflict: got %v, want ErrDuplicateConflict", err)
	}
	if got := unknownLedger.Totals(); got != (Totals{DisputedRecords: 1}) {
		t.Fatalf("unknown scope-conflict totals = %+v, want only DisputedRecords=1", got)
	}
	unknownOverlap := unknownScope
	unknownOverlap.RunID = "run-unk-2"
	unknownOverlap.LaunchNonce = "nonce-unk-2"
	unknownOverlap.StartOffset = 600
	unknownOverlap.StartMS = 11_000
	unknownOverlap.EndMS = 13_000
	if _, err := unknownLedger.Apply(signedTestRecord(t, signer, "unk-overlap", unknownOverlap, UnknownAccounting())); !errors.Is(err, ErrScope) {
		t.Fatalf("post-dispute unknown overlap: got %v, want ErrScope", err)
	}
	unknownRebound := unknownScope
	unknownRebound.Model = "model-gamma"
	if _, err := unknownLedger.Apply(signedTestRecord(t, signer, "unk-rebound", unknownRebound, UnknownAccounting())); !errors.Is(err, ErrScope) {
		t.Fatalf("post-dispute unknown rebound: got %v, want ErrScope", err)
	}
	if got := unknownLedger.Totals(); got != (Totals{DisputedRecords: 1}) {
		t.Fatalf("rejected unknown records mutated totals: %+v", got)
	}
}

func TestAggregateAddExactProvenanceAndAtomicity(t *testing.T) {
	agg := &Aggregate{}
	valid, err := ProviderCostExact(mustUSD(t, "0.000002"))
	if err != nil {
		t.Fatalf("ProviderCostExact: %v", err)
	}
	if err := agg.Add(valid); err != nil {
		t.Fatalf("Aggregate.Add valid: %v", err)
	}
	beforeKnown := agg.KnownCostRecords()
	beforeMicro, err := agg.MicroUSD()
	if err != nil || beforeKnown != 1 || beforeMicro != 2 {
		t.Fatalf("aggregate before rejections: known=%d micro=%d err=%v", beforeKnown, beforeMicro, err)
	}

	digest := strings.Repeat("a", 64)
	invalid := []struct {
		name string
		cost ExactCost
		want error
	}{
		{"tariff missing version", ExactCost{Known: true, MicroUSD: big.NewRat(10, 1), Source: SourceTariff}, ErrIncomplete},
		{"tariff missing digest", ExactCost{Known: true, MicroUSD: big.NewRat(10, 1), Source: SourceTariff, RateVersion: "v1"}, ErrMalformed},
		{"tariff short digest", ExactCost{Known: true, MicroUSD: big.NewRat(10, 1), Source: SourceTariff, RateVersion: "v1", TariffDigest: "abc"}, ErrMalformed},
		{"invalid source", ExactCost{Known: true, MicroUSD: big.NewRat(10, 1), Source: Source("browser")}, ErrMalformed},
		{"empty source", ExactCost{Known: true, MicroUSD: big.NewRat(10, 1)}, ErrMalformed},
		{"known unknown source", ExactCost{Known: true, MicroUSD: big.NewRat(10, 1), Source: SourceUnknown}, ErrIncomplete},
		{"provider with digest", ExactCost{Known: true, MicroUSD: big.NewRat(10, 1), Source: SourceProvider, TariffDigest: digest}, ErrMalformed},
		{"provider bad rate version", ExactCost{Known: true, MicroUSD: big.NewRat(10, 1), Source: SourceProvider, RateVersion: "bad version"}, ErrMalformed},
	}
	for _, tc := range invalid {
		if err := agg.Add(tc.cost); !errors.Is(err, tc.want) {
			t.Fatalf("Aggregate.Add %s: got %v, want %v", tc.name, err, tc.want)
		}
		if _, err := tc.cost.Cost(); !errors.Is(err, tc.want) {
			t.Fatalf("ExactCost.Cost %s: got %v, want %v", tc.name, err, tc.want)
		}
		if gotKnown := agg.KnownCostRecords(); gotKnown != beforeKnown {
			t.Fatalf("Aggregate.Add %s mutated known count to %d", tc.name, gotKnown)
		}
		if gotMicro, err := agg.MicroUSD(); err != nil || gotMicro != beforeMicro {
			t.Fatalf("Aggregate.Add %s mutated total to %d, err=%v", tc.name, gotMicro, err)
		}
	}

	// Valid tariff provenance is accepted by both ExactCost.Cost and Aggregate.Add.
	validTariff := ExactCost{
		Known:        true,
		MicroUSD:     big.NewRat(1, 1),
		Source:       SourceTariff,
		RateVersion:  "v1",
		TariffDigest: digest,
	}
	cost, err := validTariff.Cost()
	if err != nil || cost.Micro != 1 || cost.Source != SourceTariff {
		t.Fatalf("ExactCost.Cost valid tariff = %+v, err=%v", cost, err)
	}
	if err := agg.Add(validTariff); err != nil {
		t.Fatalf("Aggregate.Add valid tariff: %v", err)
	}
	if gotKnown := agg.KnownCostRecords(); gotKnown != 2 {
		t.Fatalf("aggregate known after valid tariff = %d, want 2", gotKnown)
	}
	if gotMicro, err := agg.MicroUSD(); err != nil || gotMicro != 3 {
		t.Fatalf("aggregate micro after valid tariff = %d, err=%v; want 3", gotMicro, err)
	}

	// Count overflow and provenance rejection leave aggregate state unchanged.
	maxAgg := &Aggregate{known: platformMaxInt(), sum: big.NewRat(5, 1)}
	if err := maxAgg.Add(ExactCost{Known: true, MicroUSD: big.NewRat(7, 1), Source: SourceProvider}); !errors.Is(err, ErrOverflow) {
		t.Fatalf("Aggregate.Add count overflow: got %v, want ErrOverflow", err)
	}
	if maxAgg.known != platformMaxInt() || maxAgg.sum.RatString() != "5" {
		t.Fatalf("overflow mutated aggregate: known=%d sum=%s", maxAgg.known, maxAgg.sum.RatString())
	}
	if err := maxAgg.Add(ExactCost{Known: true, MicroUSD: big.NewRat(7, 1), Source: SourceTariff}); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("Aggregate.Add invalid provenance at max: got %v, want ErrIncomplete", err)
	}
	if maxAgg.known != platformMaxInt() || maxAgg.sum.RatString() != "5" {
		t.Fatalf("rejected provenance mutated aggregate: known=%d sum=%s", maxAgg.known, maxAgg.sum.RatString())
	}
	if err := maxAgg.AddCost(Cost{Known: true, Micro: 7, Source: SourceProvider}); !errors.Is(err, ErrOverflow) {
		t.Fatalf("Aggregate.AddCost count overflow: got %v, want ErrOverflow", err)
	}
	if maxAgg.known != platformMaxInt() || maxAgg.sum.RatString() != "5" {
		t.Fatalf("AddCost overflow mutated aggregate: known=%d sum=%s", maxAgg.known, maxAgg.sum.RatString())
	}
}

func TestLedgerExactCostAggregationBeforeRounding(t *testing.T) {
	signer := testSigner(t)
	tariff := testTariff(t)
	tariff.Rates.CacheRead = Rate{}
	tariff.Rates.CacheWrite = Rate{}

	for _, tc := range []struct {
		name        string
		prefix      string
		rate        string
		recordMicro int64
		wantSum     int64
	}{
		// 0.4 + 0.4 micro-USD = 0.8 -> 1; rounding each record first gives 0.
		{"sub-half pair", "subhalf", "0.4", 0, 1},
		// 0.5 + 0.5 micro-USD = 1; rounding each record first gives 2.
		{"half pair", "halfpair", "0.5", 1, 1},
	} {
		priceTariff := tariff
		priceTariff.Rates.UncachedInput = mustRate(t, tc.rate)
		tokens := Tokens{Known: true, In: 1, CacheKnown: true}
		cost, err := PriceTariff(priceTariff, tokens)
		if err != nil {
			t.Fatalf("%s PriceTariff: %v", tc.name, err)
		}
		if cost.Micro != tc.recordMicro {
			t.Fatalf("%s per-record Micro = %d, want %d", tc.name, cost.Micro, tc.recordMicro)
		}
		ledger, err := NewLedger(signer)
		if err != nil {
			t.Fatalf("%s NewLedger: %v", tc.name, err)
		}
		acct := Accounting{Tokens: tokens, Cost: cost}
		scope := validScope()
		scope.Model = tariff.Model
		for i := 0; i < 2; i++ {
			rec := signedTestRecord(t, signer, tc.prefix+"-"+string(rune('a'+i)), scope, acct)
			if _, err := ledger.Apply(rec); err != nil {
				t.Fatalf("%s apply %d: %v", tc.name, i, err)
			}
		}
		totals := ledger.Totals()
		if totals.Records != 2 || totals.KnownCostRecords != 2 || totals.CostMicro != tc.wantSum {
			t.Fatalf("%s totals = %+v, want CostMicro=%d", tc.name, totals, tc.wantSum)
		}
	}

	// Exact rational exposure and Aggregate API cover provider USD as well.
	exactProvider, err := ProviderCostExact(mustUSD(t, "0.0000004"))
	if err != nil {
		t.Fatalf("ProviderCostExact: %v", err)
	}
	if !exactProvider.Known || exactProvider.MicroUSD == nil || exactProvider.MicroUSD.RatString() != "2/5" {
		t.Fatalf("exact provider cost = %+v", exactProvider)
	}
	agg := &Aggregate{}
	for i := 0; i < 2; i++ {
		if err := agg.Add(exactProvider); err != nil {
			t.Fatalf("Aggregate.Add 0.4: %v", err)
		}
	}
	if agg.KnownCostRecords() != 2 {
		t.Fatalf("aggregate known records = %d", agg.KnownCostRecords())
	}
	if got, err := agg.MicroUSD(); err != nil || got != 1 {
		t.Fatalf("aggregate 0.4+0.4 = %d, %v; want 1", got, err)
	}
	halfProvider, err := ProviderCostExact(mustUSD(t, "0.0000005"))
	if err != nil {
		t.Fatalf("ProviderCostExact half: %v", err)
	}
	halfAgg := &Aggregate{}
	for i := 0; i < 2; i++ {
		if err := halfAgg.Add(halfProvider); err != nil {
			t.Fatalf("Aggregate.Add 0.5: %v", err)
		}
	}
	if got, err := halfAgg.MicroUSD(); err != nil || got != 1 {
		t.Fatalf("aggregate 0.5+0.5 = %d, %v; want 1", got, err)
	}
	providerCost, err := exactProvider.Cost()
	if err != nil {
		t.Fatalf("exactProvider.Cost: %v", err)
	}
	if providerCost.Micro != 0 || providerCost.ExactNum != "2" || providerCost.ExactDen != "5" {
		t.Fatalf("provider Cost exact fields = %+v", providerCost)
	}
	if err := (&Aggregate{}).AddCost(providerCost); err != nil {
		t.Fatalf("Aggregate.AddCost: %v", err)
	}

	// Disputing one exact record removes its exact rational contribution and
	// rounds the remaining uncontested total once.
	ledger, err := NewLedger(signer)
	if err != nil {
		t.Fatalf("NewLedger exact invalidate: %v", err)
	}
	tariffSmall := tariff
	tariffSmall.Rates.UncachedInput = mustRate(t, "0.4")
	tokens := Tokens{Known: true, In: 1, CacheKnown: true}
	costSmall, err := PriceTariff(tariffSmall, tokens)
	if err != nil {
		t.Fatalf("PriceTariff small: %v", err)
	}
	acctSmall := Accounting{Tokens: tokens, Cost: costSmall}
	scopeSmall := validScope()
	scopeSmall.Model = tariff.Model
	recA := signedTestRecord(t, signer, "exact-a", scopeSmall, acctSmall)
	recB := signedTestRecord(t, signer, "exact-b", scopeSmall, acctSmall)
	if _, err := ledger.Apply(recA); err != nil {
		t.Fatalf("apply exact-a: %v", err)
	}
	if _, err := ledger.Apply(recB); err != nil {
		t.Fatalf("apply exact-b: %v", err)
	}
	if got := ledger.Totals().CostMicro; got != 1 {
		t.Fatalf("exact pair total = %d, want 1", got)
	}
	// Conflicting exact-b invalidates only exact-b: remaining 0.4 rounds to 0.
	conflictB := signedTestRecord(t, signer, "exact-b", scopeSmall, Accounting{
		Tokens: tokens,
		Cost: Cost{
			Known:        true,
			Micro:        1,
			Source:       SourceTariff,
			RateVersion:  tariff.Version,
			TariffDigest: costSmall.TariffDigest,
		},
	})
	if _, err := ledger.Apply(conflictB); !errors.Is(err, ErrDuplicateConflict) {
		t.Fatalf("conflict exact-b: got %v", err)
	}
	if got := ledger.Totals().CostMicro; got != 0 {
		t.Fatalf("remaining exact 0.4 total = %d, want 0", got)
	}
}

func TestLedgerOverflowAndConcurrency(t *testing.T) {
	signer := testSigner(t)
	ledger, err := NewLedger(signer)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	nearMax := Accounting{
		Tokens: Tokens{Known: true, CacheKnown: true},
		Cost:   Cost{Known: true, Micro: platformMaxInt() - 1, Source: SourceProvider},
	}
	first := signedTestRecord(t, signer, "max-1", validScope(), nearMax)
	if duplicate, err := ledger.Apply(first); err != nil || duplicate {
		t.Fatalf("first near-max apply: duplicate=%v err=%v", duplicate, err)
	}
	second := signedTestRecord(t, signer, "max-2", validScope(), nearMax)
	if _, err := ledger.Apply(second); !errors.Is(err, ErrOverflow) {
		t.Fatalf("overflowing total: got %v, want ErrOverflow", err)
	}
	after := ledger.Totals()
	if after.Records != 1 || after.CostMicro != platformMaxInt()-1 || after.KnownCostRecords != 1 {
		t.Fatalf("overflow mutated ledger: %+v", after)
	}

	// Concurrent exact duplicate delivery is idempotent and race-free.
	concurrentLedger, err := NewLedger(signer)
	if err != nil {
		t.Fatalf("NewLedger concurrent: %v", err)
	}
	record := signedTestRecord(t, signer, "parallel-1", validScope(), Accounting{
		Tokens: validTokens(),
		Cost:   Cost{Known: true, Micro: 100, Source: SourceProvider},
		Charge: Charge{Known: true, Micro: 100},
	})
	const workers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	fresh := 0
	duplicates := 0
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			duplicate, err := concurrentLedger.Apply(record)
			if err != nil {
				t.Errorf("concurrent apply: %v", err)
				return
			}
			mu.Lock()
			if duplicate {
				duplicates++
			} else {
				fresh++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if fresh != 1 || duplicates != workers-1 {
		t.Fatalf("concurrent idempotency: fresh=%d duplicates=%d", fresh, duplicates)
	}
	totals := concurrentLedger.Totals()
	if totals.Records != 1 || totals.CostMicro != 100 || totals.ChargeMicro != 100 || totals.InputTokens != 1_000_000 {
		t.Fatalf("concurrent totals = %+v", totals)
	}
}

func TestRateAndUSDExactParsing(t *testing.T) {
	rateCases := []struct {
		in       string
		num, den int64
	}{
		{"0", 0, 1},
		{"0.000000", 0, 1},
		{"3", 3, 1},
		{"0.30", 3, 10},
		{"0.000001", 1, 1_000_000},
		{"12.500", 25, 2},
		{"007.50", 15, 2},
	}
	for _, tc := range rateCases {
		got, err := ParseRate(tc.in)
		if err != nil {
			t.Fatalf("ParseRate(%q): %v", tc.in, err)
		}
		if got != (Rate{Num: tc.num, Den: tc.den}) {
			t.Fatalf("ParseRate(%q) = %+v, want %d/%d", tc.in, got, tc.num, tc.den)
		}
	}
	badDecimals := []string{"", "-1", "+1", "1e3", "1/3", ".5", "5.", "1.2.3", " 1", "1 ", "abc", "1,5", "0x10"}
	for _, s := range badDecimals {
		if _, err := ParseRate(s); !errors.Is(err, ErrMalformed) {
			t.Fatalf("ParseRate(%q): got %v, want ErrMalformed", s, err)
		}
		if _, err := ParseUSD(s); !errors.Is(err, ErrMalformed) {
			t.Fatalf("ParseUSD(%q): got %v, want ErrMalformed", s, err)
		}
	}
	if _, err := ParseRate(strings.Repeat("9", 30)); !errors.Is(err, ErrOverflow) {
		t.Fatalf("huge rate: got %v, want ErrOverflow", err)
	}
	if _, err := ParseUSD(strings.Repeat("9", 70)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("overlong usd: got %v, want ErrMalformed", err)
	}

	if _, err := NewRate(-1, 1); !errors.Is(err, ErrMalformed) {
		t.Fatalf("negative rate: %v", err)
	}
	if _, err := NewRate(1, 0); !errors.Is(err, ErrMalformed) {
		t.Fatalf("zero denominator: %v", err)
	}
	if r, err := NewRate(2, 4); err != nil || r != (Rate{Num: 1, Den: 2}) {
		t.Fatalf("NewRate(2,4) = %+v, %v", r, err)
	}
	if r, err := NewRate(0, 9); err != nil || r != (Rate{Num: 0, Den: 1}) {
		t.Fatalf("NewRate(0,9) = %+v, %v", r, err)
	}
	if (Rate{}).Present() || !(Rate{Num: 0, Den: 1}).Present() || !(Rate{Num: 1, Den: 0}).Present() {
		t.Fatalf("Rate.Present mismatch")
	}
	for _, bad := range []Rate{{Num: 1, Den: 0}, {Num: -1, Den: 1}, {Num: 0, Den: -1}, {}} {
		if _, err := bad.Canonical(); !errors.Is(err, ErrMalformed) {
			t.Fatalf("Canonical(%+v): got %v, want ErrMalformed", bad, err)
		}
	}
	if r, err := (Rate{Num: 2, Den: 4}).Canonical(); err != nil || r != (Rate{Num: 1, Den: 2}) {
		t.Fatalf("Canonical(2/4) = %+v, %v", r, err)
	}

	microCases := []struct {
		usd   string
		micro int64
	}{
		{"0", 0},
		{"0.000001", 1},
		{"0.0000004", 0},
		{"0.0000005", 1}, // exact half rounds up
		{"0.0000015", 2}, // exact half rounds up
		{"0.0000025", 3}, // exact half rounds up
		{"1.2345675", 1_234_568},
		{"3", 3_000_000},
		{"12.50000149", 12_500_001},
	}
	for _, tc := range microCases {
		u := mustUSD(t, tc.usd)
		got, err := u.MicroUSD()
		if err != nil {
			t.Fatalf("MicroUSD(%q): %v", tc.usd, err)
		}
		if got != tc.micro {
			t.Fatalf("MicroUSD(%q) = %d, want %d", tc.usd, got, tc.micro)
		}
	}
	if !mustUSD(t, "0").IsZero() || mustUSD(t, "0.000001").IsZero() || !(USD{}).IsZero() {
		t.Fatalf("USD.IsZero mismatch")
	}

	// Sum before rounding: two half-micro amounts sum to exactly one micro.
	half := mustUSD(t, "0.0000005")
	if each, _ := half.MicroUSD(); each != 1 {
		t.Fatalf("half alone = %d", each)
	}
	if summed, err := half.Add(half).MicroUSD(); err != nil || summed != 1 {
		t.Fatalf("half+half = %d, %v; want 1 (sum before rounding)", summed, err)
	}
	// Two sub-half amounts round individually to zero but sum to one micro.
	small := mustUSD(t, "0.0000004")
	if each, _ := small.MicroUSD(); each != 0 {
		t.Fatalf("small alone = %d", each)
	}
	smallSum := USD{}.Add(small).Add(small)
	if summed, err := smallSum.MicroUSD(); err != nil || summed != 1 {
		t.Fatalf("small+small = %d, %v; want 1", summed, err)
	}
	if got := mustUSD(t, "1").Add(mustUSD(t, "2.25")); func() bool { m, _ := got.MicroUSD(); return m != 3_250_000 }() {
		t.Fatalf("USD.Add mismatch")
	}

	huge := mustUSD(t, "99999999999999999999")
	if _, err := huge.MicroUSD(); !errors.Is(err, ErrOverflow) {
		t.Fatalf("huge USD: got %v, want ErrOverflow", err)
	}

	cost, err := ProviderCost(mustUSD(t, "0"))
	if err != nil {
		t.Fatalf("ProviderCost zero: %v", err)
	}
	if !cost.Known || cost.Micro != 0 || cost.Source != SourceProvider || cost.TariffDigest != "" {
		t.Fatalf("ProviderCost zero = %+v", cost)
	}
	cost, err = ProviderCost(mustUSD(t, "0.0012345"))
	if err != nil {
		t.Fatalf("ProviderCost: %v", err)
	}
	if !cost.Known || cost.Micro != 1_235 || cost.Source != SourceProvider {
		t.Fatalf("ProviderCost = %+v", cost)
	}
	if _, err := ProviderCost(huge); !errors.Is(err, ErrOverflow) {
		t.Fatalf("ProviderCost huge: got %v, want ErrOverflow", err)
	}
}

func TestRatesAndTariffValidation(t *testing.T) {
	if err := testTariff(t).Validate(); err != nil {
		t.Fatalf("valid tariff: %v", err)
	}
	if err := (Rates{UncachedInput: mustRate(t, "1"), Output: mustRate(t, "2")}).Validate(); err != nil {
		t.Fatalf("minimal rates: %v", err)
	}

	badRates := []struct {
		name string
		in   Rates
		want error
	}{
		{"missing input", Rates{Output: mustRate(t, "1")}, ErrMissingDimension},
		{"missing output", Rates{UncachedInput: mustRate(t, "1")}, ErrMissingDimension},
		{"negative cache", Rates{UncachedInput: mustRate(t, "1"), Output: mustRate(t, "1"), CacheRead: Rate{Num: -1, Den: 1}}, ErrMalformed},
		{"zero denominator cache", Rates{UncachedInput: mustRate(t, "1"), Output: mustRate(t, "1"), CacheWrite: Rate{Num: 1, Den: 0}}, ErrMalformed},
		{"negative output", Rates{UncachedInput: mustRate(t, "1"), Output: Rate{Num: -1, Den: 1}}, ErrMalformed},
	}
	for _, tc := range badRates {
		if err := tc.in.Validate(); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
	// Explicit free cache rate is valid and distinct from absence.
	free := Rates{
		UncachedInput: mustRate(t, "1"),
		CacheRead:     Rate{Num: 0, Den: 1},
		CacheWrite:    Rate{Num: 0, Den: 1},
		Output:        mustRate(t, "2"),
	}
	if err := free.Validate(); err != nil {
		t.Fatalf("explicit free cache rates: %v", err)
	}

	base := testTariff(t)
	invalidTariffs := []struct {
		name string
		edit func(*Tariff)
		want error
	}{
		{"empty version", func(x *Tariff) { x.Version = "" }, ErrMalformed},
		{"bad version whitespace", func(x *Tariff) { x.Version = "v 1" }, ErrMalformed},
		{"empty provider", func(x *Tariff) { x.Provider = "" }, ErrMalformed},
		{"empty model", func(x *Tariff) { x.Model = "" }, ErrMalformed},
		{"bad mode", func(x *Tariff) { x.BillingMode = "free" }, ErrMalformed},
		{"empty currency", func(x *Tariff) { x.Currency = "" }, ErrCurrency},
		{"non-usd currency", func(x *Tariff) { x.Currency = "EUR" }, ErrCurrency},
		{"zero from", func(x *Tariff) { x.EffectiveFromMS = 0 }, ErrMalformed},
		{"negative from", func(x *Tariff) { x.EffectiveFromMS = -1 }, ErrMalformed},
		{"to equals from", func(x *Tariff) { x.EffectiveToMS = x.EffectiveFromMS }, ErrMalformed},
		{"to before from", func(x *Tariff) { x.EffectiveToMS = x.EffectiveFromMS - 1 }, ErrMalformed},
		{"missing rates", func(x *Tariff) { x.Rates = Rates{} }, ErrMissingDimension},
	}
	for _, tc := range invalidTariffs {
		tf := base
		tc.edit(&tf)
		if err := tf.Validate(); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}

	digest, err := base.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	if !isLowerHex64(digest) {
		t.Fatalf("bad digest %q", digest)
	}
	again, _ := base.Digest()
	if digest != again {
		t.Fatalf("digest not deterministic")
	}
	// Equivalent non-reduced rates normalize to the same digest.
	unreduced := base
	unreduced.Rates.UncachedInput = Rate{Num: 6, Den: 2}
	if d, err := unreduced.Digest(); err != nil || d != digest {
		t.Fatalf("unreduced digest mismatch: %q %v", d, err)
	}

	digests := map[string]string{digest: "base"}
	mutations := []struct {
		name string
		edit func(*Tariff)
	}{
		{"version", func(x *Tariff) { x.Version = "tariff-2026-02" }},
		{"provider", func(x *Tariff) { x.Provider = "provider-b" }},
		{"model", func(x *Tariff) { x.Model = "model-beta" }},
		{"mode", func(x *Tariff) { x.BillingMode = BillingSubscription }},
		{"from", func(x *Tariff) { x.EffectiveFromMS++ }},
		{"to", func(x *Tariff) { x.EffectiveToMS = x.EffectiveFromMS + 10 }},
		{"uncached rate", func(x *Tariff) { x.Rates.UncachedInput = mustRate(t, "3.01") }},
		{"cache read", func(x *Tariff) { x.Rates.CacheRead = mustRate(t, "0.31") }},
		{"cache write", func(x *Tariff) { x.Rates.CacheWrite = mustRate(t, "3.76") }},
		{"output", func(x *Tariff) { x.Rates.Output = mustRate(t, "15.01") }},
		{"remove cache read", func(x *Tariff) { x.Rates.CacheRead = Rate{} }},
		{"free cache read", func(x *Tariff) { x.Rates.CacheRead = Rate{Num: 0, Den: 1} }},
	}
	for _, tc := range mutations {
		mutated := base
		tc.edit(&mutated)
		d, err := mutated.Digest()
		if err != nil {
			t.Fatalf("%s digest: %v", tc.name, err)
		}
		if prev, ok := digests[d]; ok {
			t.Fatalf("%s produced same digest as %s", tc.name, prev)
		}
		digests[d] = tc.name
	}
	if _, err := (Tariff{}).Digest(); !errors.Is(err, ErrMalformed) {
		t.Fatalf("invalid tariff digest: got %v", err)
	}
}

func TestTariffSetLookupAndAmbiguity(t *testing.T) {
	base := testTariff(t)
	base.Version = "tariff-v1"
	base.EffectiveFromMS = 1000
	base.EffectiveToMS = 2000

	v2 := base
	v2.Version = "tariff-v2"
	v2.EffectiveFromMS = 2000
	v2.EffectiveToMS = 4000
	v2.Rates.Output = mustRate(t, "16")

	v3 := base
	v3.Version = "tariff-v3"
	v3.EffectiveFromMS = 4000
	v3.EffectiveToMS = 0

	sub := base
	sub.Version = "tariff-sub"
	sub.BillingMode = BillingSubscription
	sub.Rates.Output = mustRate(t, "9")

	otherModel := base
	otherModel.Version = "tariff-model-beta"
	otherModel.Model = "model-beta"

	otherProvider := base
	otherProvider.Version = "tariff-provider-b"
	otherProvider.Provider = "provider-b"

	set, err := NewTariffSet(base, v2, v3, sub, otherModel, otherProvider)
	if err != nil {
		t.Fatalf("NewTariffSet: %v", err)
	}
	lookupCases := []struct {
		provider, model string
		mode            BillingMode
		at              int64
		wantVersion     string
		wantErr         error
	}{
		{"provider-a", "model-alpha", BillingMeteredAPI, 999, "", ErrNoTariff},
		{"provider-a", "model-alpha", BillingMeteredAPI, 1000, "tariff-v1", nil},
		{"provider-a", "model-alpha", BillingMeteredAPI, 1999, "tariff-v1", nil},
		{"provider-a", "model-alpha", BillingMeteredAPI, 2000, "tariff-v2", nil},
		{"provider-a", "model-alpha", BillingMeteredAPI, 3999, "tariff-v2", nil},
		{"provider-a", "model-alpha", BillingMeteredAPI, 4000, "tariff-v3", nil},
		{"provider-a", "model-alpha", BillingMeteredAPI, 9_999_999, "tariff-v3", nil},
		{"provider-a", "model-alpha", BillingSubscription, 1500, "tariff-sub", nil},
		{"provider-a", "model-beta", BillingMeteredAPI, 1500, "tariff-model-beta", nil},
		{"provider-b", "model-alpha", BillingMeteredAPI, 1500, "tariff-provider-b", nil},
		{"Provider-A", "model-alpha", BillingMeteredAPI, 1500, "", ErrNoTariff},
		{"provider-a", "Model-alpha", BillingMeteredAPI, 1500, "", ErrNoTariff},
		{"provider-a", "model-alpha", BillingMode("free"), 1500, "", ErrMalformed},
	}
	for _, tc := range lookupCases {
		got, err := set.Lookup(tc.provider, tc.model, tc.mode, tc.at)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Lookup(%s,%s,%s,%d): got %v, want %v", tc.provider, tc.model, tc.mode, tc.at, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("Lookup(%s,%s,%s,%d): %v", tc.provider, tc.model, tc.mode, tc.at, err)
		}
		if got.Version != tc.wantVersion {
			t.Fatalf("Lookup(%s,%s,%s,%d) = %q, want %q", tc.provider, tc.model, tc.mode, tc.at, got.Version, tc.wantVersion)
		}
	}
	if _, err := set.Lookup("bad provider", "model-alpha", BillingMeteredAPI, 1500); !errors.Is(err, ErrMalformed) {
		t.Fatalf("bad provider lookup: got %v", err)
	}
	if _, err := set.Lookup("provider-a", "model-alpha", BillingMeteredAPI, -1); !errors.Is(err, ErrMalformed) {
		t.Fatalf("negative time lookup: got %v", err)
	}

	// Re-adding an identical version is idempotent.
	if err := set.Add(base); err != nil {
		t.Fatalf("idempotent add: %v", err)
	}
	// Same version with different content conflicts.
	conflicting := base
	conflicting.Rates.Output = mustRate(t, "99")
	if err := set.Add(conflicting); !errors.Is(err, ErrTariffConflict) {
		t.Fatalf("conflicting version: got %v, want ErrTariffConflict", err)
	}
	// Overlapping effective interval for the same exact key is ambiguous.
	overlap := base
	overlap.Version = "tariff-overlap"
	overlap.EffectiveFromMS = 1999
	overlap.EffectiveToMS = 2001
	if err := set.Add(overlap); !errors.Is(err, ErrAmbiguousTariff) {
		t.Fatalf("overlap: got %v, want ErrAmbiguousTariff", err)
	}
	// Boundary touching (v1 ends at 2000, v2 starts at 2000) is non-overlapping
	// and already verified by the lookups above. An empty interval is malformed.
	emptyRange := base
	emptyRange.Version = "tariff-touch"
	emptyRange.EffectiveFromMS = 4000
	emptyRange.EffectiveToMS = 4000
	if err := set.Add(emptyRange); !errors.Is(err, ErrMalformed) {
		t.Fatalf("empty touching range: got %v, want ErrMalformed", err)
	}
	// Open-ended v3 starts at 4000, so [4000,5000) overlaps it.
	touchingV3 := emptyRange
	touchingV3.EffectiveToMS = 5000
	if err := set.Add(touchingV3); !errors.Is(err, ErrAmbiguousTariff) {
		t.Fatalf("touching v3 start: got %v, want ErrAmbiguousTariff", err)
	}
	// A new version with the exact v2 interval [2000,4000) overlaps v2.
	sameInterval := emptyRange
	sameInterval.EffectiveFromMS = 2000
	sameInterval.EffectiveToMS = 4000
	if err := set.Add(sameInterval); !errors.Is(err, ErrAmbiguousTariff) {
		t.Fatalf("same interval: got %v, want ErrAmbiguousTariff", err)
	}
	if _, err := set.Lookup("provider-a", "model-alpha", BillingMeteredAPI, 1500); err != nil {
		t.Fatalf("rejected adds mutated set: %v", err)
	}

	if _, err := NewTariffSet(Tariff{}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("bad set constructor: got %v", err)
	}
	var nilSet *TariffSet
	if _, err := nilSet.Lookup("provider-a", "model-alpha", BillingMeteredAPI, 1000); !errors.Is(err, ErrNoTariff) {
		t.Fatalf("nil set lookup: got %v, want ErrNoTariff", err)
	}
	if err := nilSet.Add(base); !errors.Is(err, ErrMalformed) {
		t.Fatalf("nil set add: got %v, want ErrMalformed", err)
	}

	// Concurrent reads and disjoint writes overlap truly in time.
	concurrent, err := NewTariffSet()
	if err != nil {
		t.Fatalf("NewTariffSet concurrent: %v", err)
	}
	seed := base
	seed.Version = "tariff-read"
	seed.Model = "model-read"
	if err := concurrent.Add(seed); err != nil {
		t.Fatalf("seed concurrent tariff: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tf := base
			tf.Version = "tariff-concurrent-" + string(rune('a'+i))
			tf.Model = "model-concurrent-" + string(rune('a'+i))
			if err := concurrent.Add(tf); err != nil {
				t.Errorf("concurrent add %d: %v", i, err)
			}
		}(i)
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tf := base
			tf.Version = "tariff-extra-" + string(rune('a'+i))
			tf.Model = "model-extra-" + string(rune('a'+i))
			if err := concurrent.Add(tf); err != nil {
				t.Errorf("concurrent extra add %d: %v", i, err)
			}
		}(i)
	}
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := concurrent.Lookup("provider-a", "model-read", BillingMeteredAPI, 1500)
			if err != nil {
				t.Errorf("concurrent lookup: %v", err)
				return
			}
			if got.Version != "tariff-read" {
				t.Errorf("concurrent lookup version = %q", got.Version)
			}
		}()
	}
	wg.Wait()
}

func TestTariffPricingMath(t *testing.T) {
	tariff := testTariff(t)
	digest, err := tariff.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	cost, err := PriceTariff(tariff, validTokens())
	if err != nil {
		t.Fatalf("PriceTariff: %v", err)
	}
	// Uncached = 1,000,000 - 200,000 - 100,000 = 700,000.
	// 700,000*3 + 200,000*0.30 + 100,000*3.75 + 500,000*15 = 10,035,000 micro.
	if !cost.Known || cost.Micro != 10_035_000 || cost.Source != SourceTariff ||
		cost.RateVersion != tariff.Version || cost.TariffDigest != digest {
		t.Fatalf("tariff cost = %+v", cost)
	}

	// Sum before rounding: two 0.5 micro contributions total exactly 1 micro.
	halfRates := tariff
	halfRates.Rates.UncachedInput = mustRate(t, "0.5")
	halfRates.Rates.Output = mustRate(t, "0.5")
	halfCost, err := PriceTariff(halfRates, Tokens{Known: true, In: 1, Out: 1, CacheKnown: true})
	if err != nil {
		t.Fatalf("half-rate pricing: %v", err)
	}
	if halfCost.Micro != 1 {
		t.Fatalf("half+half cost = %d, want 1 (sum before rounding)", halfCost.Micro)
	}
	// 0.4 + 0.4 = 0.8 rounds half-up to 1; rounding each first would give 0.
	smallRates := tariff
	smallRates.Rates.UncachedInput = mustRate(t, "0.4")
	smallRates.Rates.Output = mustRate(t, "0.4")
	smallCost, err := PriceTariff(smallRates, Tokens{Known: true, In: 1, Out: 1, CacheKnown: true})
	if err != nil {
		t.Fatalf("small-rate pricing: %v", err)
	}
	if smallCost.Micro != 1 {
		t.Fatalf("0.4+0.4 cost = %d, want 1", smallCost.Micro)
	}
	// Half-up boundaries: 0.5 -> 1, 1.5 -> 2, 2.499... -> 2.
	for _, tc := range []struct {
		tokens int64
		rate   string
		want   int64
	}{
		{1, "0.5", 1},
		{3, "0.5", 2},
		{1, "0.4", 0},
		{1, "1.5", 2},
		{1, "2.49", 2},
		{1, "2.5", 3},
	} {
		tf := tariff
		tf.Rates.UncachedInput = mustRate(t, tc.rate)
		tf.Rates.CacheRead = Rate{}
		tf.Rates.CacheWrite = Rate{}
		c, err := PriceTariff(tf, Tokens{Known: true, In: tc.tokens, CacheKnown: true})
		if err != nil {
			t.Fatalf("boundary %d@%s: %v", tc.tokens, tc.rate, err)
		}
		if c.Micro != tc.want {
			t.Fatalf("boundary %d@%s = %d, want %d", tc.tokens, tc.rate, c.Micro, tc.want)
		}
	}

	// Output tokens include reasoning once; only Out is billed, never In again.
	outOnly, err := PriceTariff(tariff, Tokens{Known: true, Out: 400_000, CacheKnown: true})
	if err != nil {
		t.Fatalf("output-only: %v", err)
	}
	if outOnly.Micro != 6_000_000 {
		t.Fatalf("output-only cost = %d, want 6,000,000", outOnly.Micro)
	}

	// Cache reads and writes are subsets of inclusive input, not add-ons.
	noCache := tariff
	noCache.Rates.CacheRead = Rate{}
	noCache.Rates.CacheWrite = Rate{}
	costNoCache, err := PriceTariff(noCache, Tokens{Known: true, In: 1_000_000, Out: 500_000, CacheKnown: true})
	if err != nil {
		t.Fatalf("no-cache pricing: %v", err)
	}
	if costNoCache.Micro != 10_500_000 {
		t.Fatalf("inclusive input cost = %d, want 10,500,000", costNoCache.Micro)
	}
	// Absent cache rates do not matter when the corresponding counts are zero.
	withCache, err := PriceTariff(noCache, Tokens{Known: true, In: 1_000_000, Out: 500_000, CacheKnown: true, Cached: 200_000})
	if !errors.Is(err, ErrMissingDimension) {
		t.Fatalf("missing cache read rate: got %v, want ErrMissingDimension", err)
	}
	if withCache.Micro != 0 || withCache.Known {
		t.Fatalf("missing dimension produced cost: %+v", withCache)
	}
	if _, err := PriceTariff(noCache, Tokens{Known: true, In: 1_000_000, Out: 500_000, CacheKnown: true, CacheWrite: 1}); !errors.Is(err, ErrMissingDimension) {
		t.Fatalf("missing cache write rate: got %v, want ErrMissingDimension", err)
	}

	// Explicit zero cache rates are allowed and preserve a measured zero cost.
	freeCache := tariff
	freeCache.Rates.CacheRead = Rate{Num: 0, Den: 1}
	freeCache.Rates.CacheWrite = Rate{Num: 0, Den: 1}
	freeCache.Rates.UncachedInput = Rate{Num: 0, Den: 1}
	freeCache.Rates.Output = Rate{Num: 0, Den: 1}
	freeCost, err := PriceTariff(freeCache, validTokens())
	if err != nil {
		t.Fatalf("free tariff: %v", err)
	}
	if !freeCost.Known || freeCost.Micro != 0 || freeCost.Source != SourceTariff {
		t.Fatalf("free tariff cost = %+v", freeCost)
	}

	// Missing cache presence for input tokens is rejected, never treated as 0.
	if _, err := PriceTariff(tariff, Tokens{Known: true, In: 10, Out: 2}); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("unknown cache presence: got %v, want ErrIncomplete", err)
	}
	// Output-only pricing does not need cache presence.
	cacheless, err := PriceTariff(tariff, Tokens{Known: true, Out: 2})
	if err != nil {
		t.Fatalf("output-only cacheless: %v", err)
	}
	if cacheless.Micro != 30 {
		t.Fatalf("output-only cacheless = %d, want 30", cacheless.Micro)
	}
	if _, err := PriceTariff(tariff, Tokens{}); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("unknown tokens pricing: got %v, want ErrIncomplete", err)
	}
	if _, err := PriceTariff(tariff, Tokens{Known: true, In: -1}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("malformed tokens pricing: got %v, want ErrMalformed", err)
	}

	// Overflow is rejected rather than wrapping.
	overflowTariff := tariff
	overflowTariff.Rates.UncachedInput = mustRate(t, "9999999999999")
	if _, err := PriceTariff(overflowTariff, Tokens{Known: true, In: 1_000_000_000, CacheKnown: true}); !errors.Is(err, ErrOverflow) {
		t.Fatalf("overflow pricing: got %v, want ErrOverflow", err)
	}
	// Also in the middle of exact rational summation: each term fits int64,
	// but their sum does not, and rounding must not hide the overflow.
	twoTermOverflow := tariff
	twoTermOverflow.Rates.UncachedInput = mustRate(t, "9000000000000000000")
	twoTermOverflow.Rates.Output = mustRate(t, "9000000000000000000")
	if _, err := PriceTariff(twoTermOverflow, Tokens{Known: true, In: 1, Out: 1, CacheKnown: true}); !errors.Is(err, ErrOverflow) {
		t.Fatalf("two-term overflow: got %v, want ErrOverflow", err)
	}

	// Invalid tariff is rejected before any math.
	badTariff := tariff
	badTariff.Currency = "EUR"
	if _, err := PriceTariff(badTariff, validTokens()); !errors.Is(err, ErrCurrency) {
		t.Fatalf("bad tariff pricing: got %v, want ErrCurrency", err)
	}
}

func TestResolveCostPriorityAndUnknown(t *testing.T) {
	base := testTariff(t)
	base.Version = "tariff-v1"
	base.EffectiveFromMS = 1000
	base.EffectiveToMS = 5000
	set, err := NewTariffSet(base)
	if err != nil {
		t.Fatalf("NewTariffSet: %v", err)
	}
	tokens := Tokens{Known: true, In: 1_000_000, Out: 100_000, CacheKnown: true, Cached: 200_000, CacheWrite: 100_000}
	req := PriceRequest{
		Provider:    "provider-a",
		Model:       "model-alpha",
		BillingMode: BillingMeteredAPI,
		AtMS:        2000,
		Tokens:      tokens,
	}

	// Tariff estimate when no provider bill exists.
	estimated, err := ResolveCost(req, set)
	if err != nil {
		t.Fatalf("ResolveCost tariff: %v", err)
	}
	digest, _ := base.Digest()
	wantEstimated, err := PriceTariff(base, tokens)
	if err != nil {
		t.Fatalf("PriceTariff reference: %v", err)
	}
	if estimated != wantEstimated || !estimated.Known || estimated.Source != SourceTariff || estimated.TariffDigest != digest {
		t.Fatalf("tariff resolved cost = %+v, want %+v", estimated, wantEstimated)
	}

	// Provider-reported USD takes precedence over the tariff, including exact
	// measured zero cost.
	providerUSD := mustUSD(t, "0.0025")
	withProvider := req
	withProvider.ProviderUSD = &providerUSD
	cost, err := ResolveCost(withProvider, set)
	if err != nil {
		t.Fatalf("ResolveCost provider: %v", err)
	}
	if !cost.Known || cost.Source != SourceProvider || cost.Micro != 2500 || cost.TariffDigest != "" || cost.RateVersion != "" {
		t.Fatalf("provider priority cost = %+v", cost)
	}
	zeroUSD := mustUSD(t, "0")
	withZero := req
	withZero.ProviderUSD = &zeroUSD
	cost, err = ResolveCost(withZero, set)
	if err != nil {
		t.Fatalf("ResolveCost provider zero: %v", err)
	}
	if !cost.Known || cost.Source != SourceProvider || cost.Micro != 0 {
		t.Fatalf("provider measured zero = %+v", cost)
	}

	// Subscription without an attributable rate is an explicit unknown cost,
	// even when tokens are measured and nonzero.
	subscription := req
	subscription.BillingMode = BillingSubscription
	cost, err = ResolveCost(subscription, set)
	if err != nil {
		t.Fatalf("ResolveCost subscription: %v", err)
	}
	if cost.Known || cost.Source != SourceUnknown || cost.Micro != 0 || cost.RateVersion != "" || cost.TariffDigest != "" {
		t.Fatalf("subscription cost = %+v", cost)
	}
	if err := cost.Validate(); err != nil {
		t.Fatalf("unknown cost invalid: %v", err)
	}

	// Disabled tariff estimates (nil catalog) preserve measured tokens and leave
	// cost explicitly unknown.
	cost, err = ResolveCost(req, nil)
	if err != nil {
		t.Fatalf("ResolveCost disabled: %v", err)
	}
	if cost.Known || cost.Source != SourceUnknown {
		t.Fatalf("disabled tariff cost = %+v", cost)
	}

	// Unknown token measurement yields unknown cost without inventing zero.
	unknownTokens := req
	unknownTokens.Tokens = Tokens{}
	cost, err = ResolveCost(unknownTokens, set)
	if err != nil {
		t.Fatalf("ResolveCost unknown tokens: %v", err)
	}
	if cost.Known || cost.Source != SourceUnknown {
		t.Fatalf("unknown token cost = %+v", cost)
	}

	// No matching tariff / outside effective range -> unknown, not an error.
	for _, altered := range []PriceRequest{
		func() PriceRequest { r := req; r.Model = "model-unknown"; return r }(),
		func() PriceRequest { r := req; r.AtMS = 999; return r }(),
		func() PriceRequest { r := req; r.AtMS = 5000; return r }(),
		func() PriceRequest { r := req; r.Provider = "Provider-A"; return r }(),
	} {
		c, err := ResolveCost(altered, set)
		if err != nil {
			t.Fatalf("no tariff resolve: %v", err)
		}
		if c.Known || c.Source != SourceUnknown {
			t.Fatalf("no tariff cost = %+v", c)
		}
	}

	// Incomplete cache presence with a matching tariff is rejected.
	missingCache := req
	missingCache.Tokens = Tokens{Known: true, In: 100, Out: 5}
	if _, err := ResolveCost(missingCache, set); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("missing cache resolve: got %v, want ErrIncomplete", err)
	}
	// Missing cache rate dimension is rejected.
	noCacheRates := base
	noCacheRates.Version = "tariff-no-cache"
	noCacheRates.Rates.CacheRead = Rate{}
	noCacheRates.Rates.CacheWrite = Rate{}
	set2, err := NewTariffSet(noCacheRates)
	if err != nil {
		t.Fatalf("NewTariffSet no-cache: %v", err)
	}
	usesCache := req
	usesCache.Tokens = Tokens{Known: true, In: 100, Out: 5, CacheKnown: true, Cached: 10}
	if _, err := ResolveCost(usesCache, set2); !errors.Is(err, ErrMissingDimension) {
		t.Fatalf("missing cache rate resolve: got %v, want ErrMissingDimension", err)
	}

	// Request validation rejects malformed identity, mode, time and tokens
	// before pricing or unknown fallback.
	badRequests := []struct {
		name string
		req  PriceRequest
		want error
	}{
		{"empty provider", PriceRequest{Provider: "", Model: "m", BillingMode: BillingMeteredAPI, AtMS: 1, Tokens: Tokens{Known: true, CacheKnown: true}}, ErrMalformed},
		{"empty model", PriceRequest{Provider: "p", Model: "", BillingMode: BillingMeteredAPI, AtMS: 1, Tokens: Tokens{Known: true, CacheKnown: true}}, ErrMalformed},
		{"bad mode", PriceRequest{Provider: "p", Model: "m", BillingMode: "free", AtMS: 1, Tokens: Tokens{Known: true, CacheKnown: true}}, ErrMalformed},
		{"negative time", PriceRequest{Provider: "p", Model: "m", BillingMode: BillingMeteredAPI, AtMS: -1, Tokens: Tokens{Known: true, CacheKnown: true}}, ErrMalformed},
		{"bad tokens", PriceRequest{Provider: "p", Model: "m", BillingMode: BillingMeteredAPI, AtMS: 1, Tokens: Tokens{Known: true, In: -1}}, ErrMalformed},
		{"bad provider whitespace", PriceRequest{Provider: "p q", Model: "m", BillingMode: BillingMeteredAPI, AtMS: 1, Tokens: Tokens{Known: true, CacheKnown: true}}, ErrMalformed},
	}
	for _, tc := range badRequests {
		if _, err := ResolveCost(tc.req, set); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
	huge := mustUSD(t, "99999999999999999999")
	overflowReq := req
	overflowReq.ProviderUSD = &huge
	if _, err := ResolveCost(overflowReq, set); !errors.Is(err, ErrOverflow) {
		t.Fatalf("provider USD overflow: got %v, want ErrOverflow", err)
	}
}
