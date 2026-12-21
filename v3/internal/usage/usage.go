// Package usage implements the host-measured usage contract: typed presence
// for token measurements, exact micro-USD accounting, scoped host
// attestations, and deterministic aggregation. Provider-specific log decoders
// live in sibling files; this file contains no transcript parsing.
package usage

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	// AttestationVersion pins the canonical host attestation format.
	AttestationVersion = "usage-v1"

	maxIdentifierLen = 256
	minSignerKeyLen  = 32
	signatureHexLen  = 64
)

var (
	// ErrMalformed marks a structurally invalid measurement, scope, tariff or
	// record. Callers must not normalize or guess missing fields.
	ErrMalformed = errors.New("USAGE_MALFORMED")
	// ErrIncomplete marks accounting whose presence flags say a value was
	// measured but a required dimension or companion fact is missing.
	ErrIncomplete = errors.New("USAGE_INCOMPLETE")
	// ErrOverflow marks any arithmetic or platform-conversion overflow.
	ErrOverflow = errors.New("USAGE_OVERFLOW")
	// ErrUntrusted marks evidence that cannot be authenticated as host origin.
	ErrUntrusted = errors.New("USAGE_UNTRUSTED")
	// ErrDuplicateConflict marks a reused record ID with different content.
	ErrDuplicateConflict = fmt.Errorf("%w: duplicate conflicting record", ErrUntrusted)
	// ErrAttestation marks a missing, malformed or bad host attestation.
	ErrAttestation = fmt.Errorf("%w: invalid attestation", ErrUntrusted)
	// ErrScope marks a malformed or mismatched launch scope.
	ErrScope = fmt.Errorf("%w: invalid scope", ErrUntrusted)
)

func platformMaxInt() int64 {
	return int64(^uint(0) >> 1)
}

// Source identifies how a measured cost was obtained. Unknown is stored
// explicitly instead of being conflated with a measured zero.
type Source string

const (
	SourceProvider Source = "provider"
	SourceTariff   Source = "tariff"
	SourceUnknown  Source = "unknown"
)

// Valid reports whether s is one of the closed set of cost sources.
func (s Source) Valid() bool {
	switch s {
	case SourceProvider, SourceTariff, SourceUnknown:
		return true
	default:
		return false
	}
}

// BillingMode pins tariff lookup to the enrolled commercial mode.
type BillingMode string

const (
	BillingMeteredAPI   BillingMode = "metered_api"
	BillingSubscription BillingMode = "subscription"
)

// Valid reports whether m is a supported billing mode.
func (m BillingMode) Valid() bool {
	switch m {
	case BillingMeteredAPI, BillingSubscription:
		return true
	default:
		return false
	}
}

func validateIdentifier(field, value string, maxLen int) error {
	if value == "" {
		return fmt.Errorf("%w: %s is required", ErrMalformed, field)
	}
	if len(value) > maxLen {
		return fmt.Errorf("%w: %s is too long", ErrMalformed, field)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: %s is not valid UTF-8", ErrMalformed, field)
	}
	for _, r := range value {
		if r <= 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: %s contains forbidden whitespace or control characters", ErrMalformed, field)
		}
	}
	return nil
}

func validateScopeIdentifier(field, value string) error {
	if err := validateIdentifier(field, value, maxIdentifierLen); err != nil {
		return fmt.Errorf("%w: %s", ErrScope, field)
	}
	return nil
}

func isLowerHex64(s string) bool {
	if len(s) != signatureHexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func writeField(b *bytes.Buffer, s string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(s)))
	b.Write(length[:])
	b.WriteString(s)
}

func writeInt64Field(b *bytes.Buffer, v int64) {
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], uint64(v))
	b.Write(encoded[:])
}

func writeBoolField(b *bytes.Buffer, v bool) {
	if v {
		b.WriteByte(1)
	} else {
		b.WriteByte(0)
	}
}

func checkedNonNegative(value int64, field string) error {
	if value < 0 {
		return fmt.Errorf("%w: %s must be nonnegative", ErrMalformed, field)
	}
	if value > platformMaxInt() {
		return fmt.Errorf("%w: %s exceeds platform int", ErrOverflow, field)
	}
	return nil
}

func checkedAddInt64(a, b int64, field string) (int64, error) {
	if a < 0 || b < 0 {
		return 0, fmt.Errorf("%w: %s must be nonnegative", ErrMalformed, field)
	}
	if a > math.MaxInt64-b {
		return 0, fmt.Errorf("%w: %s sum overflow", ErrOverflow, field)
	}
	sum := a + b
	if sum > platformMaxInt() {
		return 0, fmt.Errorf("%w: %s exceeds platform int", ErrOverflow, field)
	}
	return sum, nil
}

// Tokens is the normalized token contract. In is inclusive: Cached (cache
// reads) and CacheWrite are subsets of In and must never be added to it again.
// Out includes billable reasoning tokens exactly once. Presence is explicit:
// an absent measurement is not a measured zero.
type Tokens struct {
	Known      bool  `json:"tokens_known,omitempty"`
	In         int64 `json:"tokens_in,omitempty"`
	Out        int64 `json:"tokens_out,omitempty"`
	CacheKnown bool  `json:"cache_known,omitempty"`
	Cached     int64 `json:"cached_tokens,omitempty"`
	CacheWrite int64 `json:"cache_write_tokens,omitempty"`
}

// Validate rejects malformed, negative, inconsistent or unbounded counters.
func (t Tokens) Validate() error {
	if err := checkedNonNegative(t.In, "tokens_in"); err != nil {
		return err
	}
	if err := checkedNonNegative(t.Out, "tokens_out"); err != nil {
		return err
	}
	if err := checkedNonNegative(t.Cached, "cached_tokens"); err != nil {
		return err
	}
	if err := checkedNonNegative(t.CacheWrite, "cache_write_tokens"); err != nil {
		return err
	}
	if !t.Known {
		if t.In != 0 || t.Out != 0 || t.CacheKnown || t.Cached != 0 || t.CacheWrite != 0 {
			return fmt.Errorf("%w: unknown token measurement carries counters", ErrMalformed)
		}
		return nil
	}
	if !t.CacheKnown {
		if t.Cached != 0 || t.CacheWrite != 0 {
			return fmt.Errorf("%w: unknown cache presence carries counters", ErrMalformed)
		}
		return nil
	}
	if t.Cached > t.In {
		return fmt.Errorf("%w: cached_tokens exceeds inclusive tokens_in", ErrMalformed)
	}
	// Both values are nonnegative and Cached <= In, so the subtraction cannot
	// underflow and this also rejects an overflowing Cached+CacheWrite sum.
	if t.CacheWrite > t.In-t.Cached {
		return fmt.Errorf("%w: cache read plus write tokens exceed inclusive tokens_in", ErrMalformed)
	}
	return nil
}

// PlatformInts is the bounded conversion of validated counters to platform int
// fields used by Result and Run records.
type PlatformInts struct {
	In         int
	Out        int
	Cached     int
	CacheWrite int
}

// PlatformInts validates t and returns platform-int counters.
func (t Tokens) PlatformInts() (PlatformInts, error) {
	if err := t.Validate(); err != nil {
		return PlatformInts{}, err
	}
	return PlatformInts{
		In:         int(t.In),
		Out:        int(t.Out),
		Cached:     int(t.Cached),
		CacheWrite: int(t.CacheWrite),
	}, nil
}

// Cost is the measured cost allocation: provider-reported billed USD or a
// trusted tariff estimate. It is accounting evidence, never by itself an
// authorization to charge a route.
type Cost struct {
	Known        bool   `json:"known,omitempty"`
	Micro        int64  `json:"micro,omitempty"`
	Source       Source `json:"source"`
	RateVersion  string `json:"rate_version,omitempty"`
	TariffDigest string `json:"tariff_digest,omitempty"`
	// ExactNum and ExactDen carry the reduced exact rational micro-USD amount
	// when it is not an integer. They are empty when Micro itself is exact.
	// When present, half-up rounding ExactNum/ExactDen must equal Micro.
	ExactNum string `json:"exact_micro_num,omitempty"`
	ExactDen string `json:"exact_micro_den,omitempty"`
}

// validateKnownCostProvenance validates source and tariff provenance shared by
// Cost.Validate, ExactCost.Cost and Aggregate.Add.
func validateKnownCostProvenance(source Source, rateVersion, tariffDigest string) error {
	if !source.Valid() {
		return fmt.Errorf("%w: invalid usage source %q", ErrMalformed, source)
	}
	switch source {
	case SourceUnknown:
		return fmt.Errorf("%w: known cost requires provider or tariff source", ErrIncomplete)
	case SourceProvider:
		if tariffDigest != "" {
			return fmt.Errorf("%w: provider cost must not carry a tariff digest", ErrMalformed)
		}
		if rateVersion != "" {
			if err := validateIdentifier("rate version", rateVersion, maxIdentifierLen); err != nil {
				return err
			}
		}
	case SourceTariff:
		if rateVersion == "" {
			return fmt.Errorf("%w: tariff cost requires rate version", ErrIncomplete)
		}
		if err := validateIdentifier("rate version", rateVersion, maxIdentifierLen); err != nil {
			return err
		}
		if !isLowerHex64(tariffDigest) {
			return fmt.Errorf("%w: tariff cost requires lowercase sha256 tariff digest", ErrMalformed)
		}
	}
	return nil
}

// Validate rejects inconsistent source/presence combinations and malformed
// tariff provenance.
func (c Cost) Validate() error {
	if !c.Source.Valid() {
		return fmt.Errorf("%w: invalid usage source %q", ErrMalformed, c.Source)
	}
	if c.Micro < 0 {
		return fmt.Errorf("%w: cost_micro must be nonnegative", ErrMalformed)
	}
	if c.Micro > platformMaxInt() {
		return fmt.Errorf("%w: cost_micro exceeds platform int", ErrOverflow)
	}
	if !c.Known {
		if c.Micro != 0 {
			return fmt.Errorf("%w: unknown cost carries micro amount", ErrMalformed)
		}
		if c.Source != SourceUnknown {
			return fmt.Errorf("%w: unknown cost requires unknown source", ErrMalformed)
		}
		if c.RateVersion != "" || c.TariffDigest != "" {
			return fmt.Errorf("%w: unknown cost carries tariff provenance", ErrMalformed)
		}
		if c.ExactNum != "" || c.ExactDen != "" {
			return fmt.Errorf("%w: unknown cost carries exact amount", ErrMalformed)
		}
		return nil
	}
	if err := validateKnownCostProvenance(c.Source, c.RateVersion, c.TariffDigest); err != nil {
		return err
	}
	if (c.ExactNum == "") != (c.ExactDen == "") {
		return fmt.Errorf("%w: exact cost requires both numerator and denominator", ErrMalformed)
	}
	if c.ExactNum != "" {
		rat, err := parseExactRatio(c.ExactNum, c.ExactDen)
		if err != nil {
			return err
		}
		rounded, err := roundRatHalfUp(rat)
		if err != nil {
			return err
		}
		if rounded != c.Micro {
			return fmt.Errorf("%w: exact cost does not round to cost_micro", ErrMalformed)
		}
	}
	return nil
}

// Charge is the authorized incremental charge for a route or seat. It is kept
// separate from Cost: a prepaid subscription can have a measured allocation
// (Cost.Known with positive Micro) and a verified zero incremental charge.
type Charge struct {
	Known bool  `json:"known,omitempty"`
	Micro int64 `json:"micro,omitempty"`
}

// Validate rejects negative, unbounded or present-without-flag charges.
func (c Charge) Validate() error {
	if c.Micro < 0 {
		return fmt.Errorf("%w: charge_micro must be nonnegative", ErrMalformed)
	}
	if c.Micro > platformMaxInt() {
		return fmt.Errorf("%w: charge_micro exceeds platform int", ErrOverflow)
	}
	if !c.Known && c.Micro != 0 {
		return fmt.Errorf("%w: unknown charge carries micro amount", ErrMalformed)
	}
	return nil
}

// Accounting is the complete normalized usage contract for a record.
type Accounting struct {
	Tokens Tokens `json:"tokens"`
	Cost   Cost   `json:"cost"`
	Charge Charge `json:"charge"`
}

// UnknownAccounting returns a valid accounting value with no measured fields.
func UnknownAccounting() Accounting {
	return Accounting{Cost: Cost{Source: SourceUnknown}}
}

// Validate checks token, cost and charge consistency. Tariff-derived cost
// requires measured tokens and, when input tokens exist, cache presence, so an
// absent cache measurement is never silently priced as measured zero.
func (a Accounting) Validate() error {
	if err := a.Tokens.Validate(); err != nil {
		return err
	}
	if err := a.Cost.Validate(); err != nil {
		return err
	}
	if err := a.Charge.Validate(); err != nil {
		return err
	}
	if a.Cost.Known && a.Cost.Source == SourceTariff {
		if !a.Tokens.Known {
			return fmt.Errorf("%w: tariff cost requires measured tokens", ErrIncomplete)
		}
		if a.Tokens.In > 0 && !a.Tokens.CacheKnown {
			return fmt.Errorf("%w: tariff cost requires cache presence for input tokens", ErrIncomplete)
		}
	}
	return nil
}

// Scope pins usage evidence to one host-observed launch and attempt.
type Scope struct {
	RunID       string `json:"run_id"`
	Attempt     int64  `json:"attempt"`
	LaunchNonce string `json:"launch_nonce"`
	Backend     string `json:"backend"`
	Model       string `json:"model"`
	Session     string `json:"session"`
	StartOffset int64  `json:"start_offset"`
	StartMS     int64  `json:"start_ms"`
	EndMS       int64  `json:"end_ms"`
}

// Validate rejects missing, malformed or inconsistent scope fields.
func (s Scope) Validate() error {
	if err := validateScopeIdentifier("run id", s.RunID); err != nil {
		return err
	}
	if s.Attempt <= 0 {
		return fmt.Errorf("%w: attempt must be positive", ErrScope)
	}
	if s.Attempt > platformMaxInt() {
		return fmt.Errorf("%w: attempt exceeds platform int", ErrOverflow)
	}
	if err := validateScopeIdentifier("launch nonce", s.LaunchNonce); err != nil {
		return err
	}
	if err := validateScopeIdentifier("backend", s.Backend); err != nil {
		return err
	}
	if err := validateScopeIdentifier("model", s.Model); err != nil {
		return err
	}
	if err := validateScopeIdentifier("session", s.Session); err != nil {
		return err
	}
	if s.StartOffset < 0 {
		return fmt.Errorf("%w: start offset must be nonnegative", ErrScope)
	}
	if s.StartMS <= 0 {
		return fmt.Errorf("%w: start_ms must be positive", ErrScope)
	}
	if s.EndMS < s.StartMS {
		return fmt.Errorf("%w: end_ms must not precede start_ms", ErrScope)
	}
	return nil
}

// Attestation is a scoped host-only HMAC-SHA256 signature over a normalized
// record. The key never belongs to a worker, prompt or Book payload.
type Attestation struct {
	Version string `json:"version"`
	KeyID   string `json:"key_id"`
	MAC     string `json:"mac"`
}

// Record binds normalized accounting and its scope under an attestation.
type Record struct {
	ID          string      `json:"id"`
	Scope       Scope       `json:"scope"`
	Accounting  Accounting  `json:"accounting"`
	Attestation Attestation `json:"attestation"`
}

// Signer signs and verifies normalized receipts with a host-only key.
type Signer struct {
	keyID string
	key   []byte
}

// NewSigner copies key and returns an immutable signer. KeyID names the key
// without revealing it and is bound inside every attestation.
func NewSigner(keyID string, key []byte) (*Signer, error) {
	if err := validateIdentifier("key id", keyID, maxIdentifierLen); err != nil {
		return nil, err
	}
	if len(key) < minSignerKeyLen {
		return nil, fmt.Errorf("%w: host key must be at least %d bytes", ErrMalformed, minSignerKeyLen)
	}
	copied := append([]byte(nil), key...)
	return &Signer{keyID: keyID, key: copied}, nil
}

// KeyID returns the non-secret identifier of the signer key.
func (s *Signer) KeyID() string {
	if s == nil {
		return ""
	}
	return s.keyID
}

func canonicalBytes(keyID, version, id string, scope Scope, accounting Accounting) []byte {
	var b bytes.Buffer
	writeField(&b, "df3-usage-attestation-v1")
	writeField(&b, keyID)
	writeField(&b, version)
	writeField(&b, id)
	writeField(&b, scope.RunID)
	writeInt64Field(&b, scope.Attempt)
	writeField(&b, scope.LaunchNonce)
	writeField(&b, scope.Backend)
	writeField(&b, scope.Model)
	writeField(&b, scope.Session)
	writeInt64Field(&b, scope.StartOffset)
	writeInt64Field(&b, scope.StartMS)
	writeInt64Field(&b, scope.EndMS)

	writeBoolField(&b, accounting.Tokens.Known)
	writeInt64Field(&b, accounting.Tokens.In)
	writeInt64Field(&b, accounting.Tokens.Out)
	writeBoolField(&b, accounting.Tokens.CacheKnown)
	writeInt64Field(&b, accounting.Tokens.Cached)
	writeInt64Field(&b, accounting.Tokens.CacheWrite)

	writeBoolField(&b, accounting.Cost.Known)
	writeInt64Field(&b, accounting.Cost.Micro)
	writeField(&b, string(accounting.Cost.Source))
	writeField(&b, accounting.Cost.RateVersion)
	writeField(&b, accounting.Cost.TariffDigest)
	writeField(&b, accounting.Cost.ExactNum)
	writeField(&b, accounting.Cost.ExactDen)

	writeBoolField(&b, accounting.Charge.Known)
	writeInt64Field(&b, accounting.Charge.Micro)
	return b.Bytes()
}

// SignRecord validates the record fields and returns a signed copy.
func (s *Signer) SignRecord(id string, scope Scope, accounting Accounting) (Record, error) {
	if s == nil || len(s.key) == 0 {
		return Record{}, fmt.Errorf("%w: nil signer", ErrMalformed)
	}
	if err := validateIdentifier("record id", id, maxIdentifierLen); err != nil {
		return Record{}, err
	}
	if err := scope.Validate(); err != nil {
		return Record{}, err
	}
	if err := accounting.Validate(); err != nil {
		return Record{}, err
	}
	mac := hmac.New(sha256.New, s.key)
	mac.Write(canonicalBytes(s.keyID, AttestationVersion, id, scope, accounting))
	signature := hex.EncodeToString(mac.Sum(nil))
	return Record{
		ID:         id,
		Scope:      scope,
		Accounting: accounting,
		Attestation: Attestation{
			Version: AttestationVersion,
			KeyID:   s.keyID,
			MAC:     signature,
		},
	}, nil
}

// VerifyRecord verifies record structure and the scoped host attestation.
func (s *Signer) VerifyRecord(record Record) error {
	if s == nil || len(s.key) == 0 {
		return fmt.Errorf("%w: nil signer", ErrMalformed)
	}
	if err := validateIdentifier("record id", record.ID, maxIdentifierLen); err != nil {
		return err
	}
	if err := record.Scope.Validate(); err != nil {
		return err
	}
	// Authenticate before running potentially expensive accounting validation
	// (for example big.Int GCD on ExactNum/ExactDen) on untrusted input.
	if record.Attestation.Version != AttestationVersion {
		return fmt.Errorf("%w: unsupported attestation version %q", ErrAttestation, record.Attestation.Version)
	}
	if subtle.ConstantTimeCompare([]byte(record.Attestation.KeyID), []byte(s.keyID)) != 1 {
		return fmt.Errorf("%w: key id mismatch", ErrAttestation)
	}
	if !isLowerHex64(record.Attestation.MAC) {
		return fmt.Errorf("%w: malformed signature encoding", ErrAttestation)
	}
	provided, err := hex.DecodeString(record.Attestation.MAC)
	if err != nil || len(provided) != sha256.Size {
		return fmt.Errorf("%w: malformed signature encoding", ErrAttestation)
	}
	mac := hmac.New(sha256.New, s.key)
	mac.Write(canonicalBytes(record.Attestation.KeyID, record.Attestation.Version, record.ID, record.Scope, record.Accounting))
	expected := mac.Sum(nil)
	if !hmac.Equal(provided, expected) {
		return fmt.Errorf("%w: signature mismatch", ErrAttestation)
	}
	if err := record.Accounting.Validate(); err != nil {
		return err
	}
	return nil
}

// Totals is an additive roll-up over accepted records. Known*Records counts
// show partial coverage for each measured field, so partial sums are never
// presented as complete totals. When conflicting evidence invalidates a
// measurement dimension, its contribution is removed and the matching
// *Untrusted flag is set permanently while unrelated records remain intact.
type Totals struct {
	Records            int64 `json:"records"`
	KnownTokenRecords  int64 `json:"known_token_records"`
	KnownCacheRecords  int64 `json:"known_cache_records"`
	KnownCostRecords   int64 `json:"known_cost_records"`
	KnownChargeRecords int64 `json:"known_charge_records"`
	InputTokens        int64 `json:"tokens_in"`
	OutputTokens       int64 `json:"tokens_out"`
	CacheReadTokens    int64 `json:"cached_tokens"`
	CacheWriteTokens   int64 `json:"cache_write_tokens"`
	CostMicro          int64 `json:"cost_micro"`
	ChargeMicro        int64 `json:"charge_micro"`
	DisputedRecords    int64 `json:"disputed_records,omitempty"`
	TokensUntrusted    bool  `json:"tokens_untrusted,omitempty"`
	CostUntrusted      bool  `json:"cost_untrusted,omitempty"`
	ChargeUntrusted    bool  `json:"charge_untrusted,omitempty"`
}

func addCount(current int64) (int64, error) {
	if current == math.MaxInt64 {
		return 0, fmt.Errorf("%w: record count overflow", ErrOverflow)
	}
	next := current + 1
	if next > platformMaxInt() {
		return 0, fmt.Errorf("%w: record count exceeds platform int", ErrOverflow)
	}
	return next, nil
}

func addAccountingTotals(t Totals, costSum *big.Rat, a Accounting) (Totals, *big.Rat, error) {
	next := t
	nextCost := new(big.Rat)
	if costSum != nil {
		nextCost.Set(costSum)
	}
	var err error
	if next.Records, err = addCount(next.Records); err != nil {
		return Totals{}, nil, err
	}
	if a.Tokens.Known {
		if next.KnownTokenRecords, err = addCount(next.KnownTokenRecords); err != nil {
			return Totals{}, nil, err
		}
		if next.InputTokens, err = checkedAddInt64(next.InputTokens, a.Tokens.In, "tokens_in total"); err != nil {
			return Totals{}, nil, err
		}
		if next.OutputTokens, err = checkedAddInt64(next.OutputTokens, a.Tokens.Out, "tokens_out total"); err != nil {
			return Totals{}, nil, err
		}
		if a.Tokens.CacheKnown {
			if next.KnownCacheRecords, err = addCount(next.KnownCacheRecords); err != nil {
				return Totals{}, nil, err
			}
			if next.CacheReadTokens, err = checkedAddInt64(next.CacheReadTokens, a.Tokens.Cached, "cached_tokens total"); err != nil {
				return Totals{}, nil, err
			}
			if next.CacheWriteTokens, err = checkedAddInt64(next.CacheWriteTokens, a.Tokens.CacheWrite, "cache_write_tokens total"); err != nil {
				return Totals{}, nil, err
			}
		}
	}
	if a.Cost.Known {
		if next.KnownCostRecords, err = addCount(next.KnownCostRecords); err != nil {
			return Totals{}, nil, err
		}
		exact, err := costExactMicro(a.Cost)
		if err != nil {
			return Totals{}, nil, err
		}
		nextCost.Add(nextCost, exact)
		if next.CostMicro, err = roundRatHalfUp(nextCost); err != nil {
			return Totals{}, nil, err
		}
	}
	if a.Charge.Known {
		if next.KnownChargeRecords, err = addCount(next.KnownChargeRecords); err != nil {
			return Totals{}, nil, err
		}
		if next.ChargeMicro, err = checkedAddInt64(next.ChargeMicro, a.Charge.Micro, "charge_micro total"); err != nil {
			return Totals{}, nil, err
		}
	}
	return next, nextCost, nil
}

func removeAccountingTotals(t Totals, costSum *big.Rat, a Accounting) (Totals, *big.Rat, error) {
	next := t
	nextCost := new(big.Rat)
	if costSum != nil {
		nextCost.Set(costSum)
	}
	if next.Records <= 0 {
		return Totals{}, nil, fmt.Errorf("%w: ledger record underflow", ErrMalformed)
	}
	next.Records--
	if a.Tokens.Known {
		if next.KnownTokenRecords <= 0 || next.InputTokens < a.Tokens.In || next.OutputTokens < a.Tokens.Out {
			return Totals{}, nil, fmt.Errorf("%w: ledger token underflow", ErrMalformed)
		}
		next.KnownTokenRecords--
		next.InputTokens -= a.Tokens.In
		next.OutputTokens -= a.Tokens.Out
		if a.Tokens.CacheKnown {
			if next.KnownCacheRecords <= 0 || next.CacheReadTokens < a.Tokens.Cached || next.CacheWriteTokens < a.Tokens.CacheWrite {
				return Totals{}, nil, fmt.Errorf("%w: ledger cache underflow", ErrMalformed)
			}
			next.KnownCacheRecords--
			next.CacheReadTokens -= a.Tokens.Cached
			next.CacheWriteTokens -= a.Tokens.CacheWrite
		}
	}
	if a.Cost.Known {
		if next.KnownCostRecords <= 0 {
			return Totals{}, nil, fmt.Errorf("%w: ledger cost underflow", ErrMalformed)
		}
		exact, err := costExactMicro(a.Cost)
		if err != nil {
			return Totals{}, nil, err
		}
		next.KnownCostRecords--
		nextCost.Sub(nextCost, exact)
		if nextCost.Sign() < 0 {
			return Totals{}, nil, fmt.Errorf("%w: ledger exact cost underflow", ErrMalformed)
		}
		var errRound error
		if next.CostMicro, errRound = roundRatHalfUp(nextCost); errRound != nil {
			return Totals{}, nil, errRound
		}
	}
	if a.Charge.Known {
		if next.KnownChargeRecords <= 0 || next.ChargeMicro < a.Charge.Micro {
			return Totals{}, nil, fmt.Errorf("%w: ledger charge underflow", ErrMalformed)
		}
		next.KnownChargeRecords--
		next.ChargeMicro -= a.Charge.Micro
	}
	return next, nextCost, nil
}

func pinnedLaunchMatches(existing, candidate Scope) bool {
	return existing.RunID == candidate.RunID &&
		existing.Attempt == candidate.Attempt &&
		existing.Backend == candidate.Backend &&
		existing.Model == candidate.Model &&
		existing.Session == candidate.Session &&
		existing.StartOffset == candidate.StartOffset &&
		existing.StartMS == candidate.StartMS &&
		existing.EndMS == candidate.EndMS
}

func validateScopeBinding(existing, candidate Scope) error {
	if existing.LaunchNonce == candidate.LaunchNonce {
		if !pinnedLaunchMatches(existing, candidate) {
			return fmt.Errorf("%w: launch nonce %q scope mismatch", ErrScope, candidate.LaunchNonce)
		}
		return nil
	}
	if existing.Backend == candidate.Backend && existing.Session == candidate.Session {
		if existing.StartOffset == candidate.StartOffset || scopesOverlap(existing, candidate) {
			return fmt.Errorf("%w: overlapping launch session for backend %q session %q", ErrScope, candidate.Backend, candidate.Session)
		}
	}
	return nil
}

func scopesOverlap(a, b Scope) bool {
	return a.StartMS <= b.EndMS && b.StartMS <= a.EndMS
}

type ledgerEntry struct {
	digest     string
	scope      Scope
	accounting Accounting
}

// Ledger verifies signed records, makes exact duplicate record IDs idempotent,
// rejects conflicting duplicates, enforces launch pinning and non-overlapping
// sessions, and maintains deterministic totals. A conflicting duplicate
// permanently invalidates that record ID, removes its contribution and marks
// affected measurement dimensions untrusted.
type Ledger struct {
	mu     sync.Mutex
	signer *Signer
	seen   map[string]ledgerEntry
	// disputed retains the immutable scope binding of invalidated record IDs
	// even after their accepted entry is removed from seen.
	disputed  map[string]Scope
	costExact *big.Rat
	totals    Totals
}

// NewLedger creates a ledger bound to one host signer.
func NewLedger(signer *Signer) (*Ledger, error) {
	if signer == nil {
		return nil, fmt.Errorf("%w: signer is required", ErrMalformed)
	}
	return &Ledger{
		signer:    signer,
		seen:      make(map[string]ledgerEntry),
		disputed:  make(map[string]Scope),
		costExact: new(big.Rat),
	}, nil
}

// Apply verifies record and adds it once. It returns duplicate=true only for an
// identical previously accepted record. A conflicting duplicate permanently
// invalidates that record ID, removes its contribution and returns
// ErrDuplicateConflict. Re-applying a disputed ID stays rejected. Unverifiable
// records leave the ledger unchanged.
func (l *Ledger) Apply(record Record) (duplicate bool, err error) {
	if l == nil || l.signer == nil {
		return false, fmt.Errorf("%w: nil ledger", ErrMalformed)
	}
	if err := l.signer.VerifyRecord(record); err != nil {
		return false, err
	}
	payload := canonicalBytes(record.Attestation.KeyID, record.Attestation.Version, record.ID, record.Scope, record.Accounting)
	digest := sha256.Sum256(payload)
	recordDigest := hex.EncodeToString(digest[:])

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = make(map[string]ledgerEntry)
	}
	if l.disputed == nil {
		l.disputed = make(map[string]Scope)
	}
	if l.costExact == nil {
		l.costExact = new(big.Rat)
	}
	if _, ok := l.disputed[record.ID]; ok {
		return false, fmt.Errorf("%w: record %q is disputed", ErrDuplicateConflict, record.ID)
	}
	if existing, ok := l.seen[record.ID]; ok {
		if existing.digest == recordDigest {
			return true, nil
		}
		// Conflicting duplicate: permanently invalidate this record ID, remove
		// its previously accepted contribution and distrust affected dimensions.
		nextTotals, nextCost, err := removeAccountingTotals(l.totals, l.costExact, existing.accounting)
		if err != nil {
			return false, err
		}
		if nextTotals.DisputedRecords, err = addCount(nextTotals.DisputedRecords); err != nil {
			return false, err
		}
		if existing.accounting.Tokens.Known || record.Accounting.Tokens.Known {
			nextTotals.TokensUntrusted = true
		}
		if existing.accounting.Cost.Known || record.Accounting.Cost.Known {
			nextTotals.CostUntrusted = true
		}
		if existing.accounting.Charge.Known || record.Accounting.Charge.Known {
			nextTotals.ChargeUntrusted = true
		}
		delete(l.seen, record.ID)
		l.disputed[record.ID] = existing.scope
		l.totals = nextTotals
		l.costExact = nextCost
		return false, fmt.Errorf("%w: record %q", ErrDuplicateConflict, record.ID)
	}

	for _, existing := range l.seen {
		if err := validateScopeBinding(existing.scope, record.Scope); err != nil {
			return false, err
		}
	}
	for _, retainedScope := range l.disputed {
		if err := validateScopeBinding(retainedScope, record.Scope); err != nil {
			return false, err
		}
	}

	nextTotals, nextCost, err := addAccountingTotals(l.totals, l.costExact, record.Accounting)
	if err != nil {
		return false, err
	}
	l.seen[record.ID] = ledgerEntry{digest: recordDigest, scope: record.Scope, accounting: record.Accounting}
	l.totals = nextTotals
	l.costExact = nextCost
	return false, nil
}

// Totals returns a snapshot of accepted measurements.
func (l *Ledger) Totals() Totals {
	if l == nil {
		return Totals{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.totals
}
