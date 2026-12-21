package usage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"
)

var (
	// ErrCurrency rejects any tariff not denominated in exact USD.
	ErrCurrency = errors.New("USAGE_MALFORMED: unsupported currency")
	// ErrMissingDimension marks a token dimension with no rate to price it.
	ErrMissingDimension = errors.New("USAGE_INCOMPLETE: missing rate dimension")
	// ErrNoTariff means no effective tariff matches the exact key and time.
	ErrNoTariff = errors.New("USAGE_TARIFF_NOT_FOUND")
	// ErrAmbiguousTariff rejects overlapping tariffs or ambiguous lookup.
	ErrAmbiguousTariff = errors.New("USAGE_MALFORMED: ambiguous tariff")
	// ErrTariffConflict rejects a reused tariff version with different content.
	ErrTariffConflict = errors.New("USAGE_MALFORMED: conflicting tariff version")
)

// Rate is an exact nonnegative rational price in USD per million tokens. The
// zero value (Num=0, Den=0) means the dimension is absent; an explicit free
// dimension is Rate{Num:0, Den:1}.
type Rate struct {
	Num int64 `json:"num"`
	Den int64 `json:"den"`
}

// NewRate returns a reduced exact rate.
func NewRate(num, den int64) (Rate, error) {
	if num < 0 || den <= 0 {
		return Rate{}, fmt.Errorf("%w: rate must have nonnegative numerator and positive denominator", ErrMalformed)
	}
	if num == 0 {
		return Rate{Num: 0, Den: 1}, nil
	}
	g := gcdInt64(num, den)
	return Rate{Num: num / g, Den: den / g}, nil
}

func gcdInt64(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// Present reports whether r carries an explicit rate. The zero value is absent.
func (r Rate) Present() bool {
	return r.Num != 0 || r.Den != 0
}

// Canonical validates r and returns its reduced form.
func (r Rate) Canonical() (Rate, error) {
	if r.Den <= 0 {
		return Rate{}, fmt.Errorf("%w: rate denominator must be positive", ErrMalformed)
	}
	if r.Num < 0 {
		return Rate{}, fmt.Errorf("%w: rate numerator must be nonnegative", ErrMalformed)
	}
	return NewRate(r.Num, r.Den)
}

func parseDecimalRat(s string) (*big.Rat, error) {
	if s == "" || len(s) > 64 {
		return nil, fmt.Errorf("%w: invalid decimal amount", ErrMalformed)
	}
	dot := false
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '.' && !dot:
			dot = true
		default:
			return nil, fmt.Errorf("%w: invalid decimal amount", ErrMalformed)
		}
	}
	if digits == 0 {
		return nil, fmt.Errorf("%w: invalid decimal amount", ErrMalformed)
	}
	parts := strings.SplitN(s, ".", 2)
	intPart := parts[0]
	fracPart := ""
	if len(parts) == 2 {
		fracPart = parts[1]
		if intPart == "" || fracPart == "" {
			return nil, fmt.Errorf("%w: invalid decimal amount", ErrMalformed)
		}
	}
	digitsOnly := intPart + fracPart
	num, ok := new(big.Int).SetString(digitsOnly, 10)
	if !ok {
		return nil, fmt.Errorf("%w: invalid decimal amount", ErrMalformed)
	}
	den := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(len(fracPart))), nil)
	return new(big.Rat).SetFrac(num, den), nil
}

// ParseRate parses an exact decimal USD-per-million rate (for example "3" or
// "0.30"). Signs, exponents, fractions, whitespace and overflow are rejected.
func ParseRate(s string) (Rate, error) {
	rat, err := parseDecimalRat(s)
	if err != nil {
		return Rate{}, err
	}
	if !rat.Num().IsInt64() || !rat.Denom().IsInt64() {
		return Rate{}, fmt.Errorf("%w: rate does not fit exact rational bounds", ErrOverflow)
	}
	return NewRate(rat.Num().Int64(), rat.Denom().Int64())
}

// USD is an exact nonnegative USD amount. Its zero value is 0 USD.
type USD struct {
	rat *big.Rat
}

// ParseUSD parses an exact nonnegative decimal USD amount. It rejects signs,
// exponents, fractions, whitespace and unbounded inputs.
func ParseUSD(s string) (USD, error) {
	rat, err := parseDecimalRat(s)
	if err != nil {
		return USD{}, err
	}
	return USD{rat: rat}, nil
}

func (u USD) value() *big.Rat {
	if u.rat == nil {
		return new(big.Rat)
	}
	return new(big.Rat).Set(u.rat)
}

// IsZero reports whether u is exactly zero USD.
func (u USD) IsZero() bool {
	return u.rat == nil || u.rat.Sign() == 0
}

// Add returns the exact sum of u and other.
func (u USD) Add(other USD) USD {
	return USD{rat: new(big.Rat).Add(u.value(), other.value())}
}

// MicroUSD converts u to exact integer micro-USD, rounding half-up once after
// the exact rational amount is known.
func (u USD) MicroUSD() (int64, error) {
	micros := u.value()
	micros.Mul(micros, big.NewRat(1_000_000, 1))
	return roundRatHalfUp(micros)
}

// Rates is the complete tariff rate table. UncachedInput and Output are
// required; CacheRead and CacheWrite may be absent only while no tokens are
// measured for those dimensions.
type Rates struct {
	UncachedInput Rate `json:"uncached_input"`
	CacheRead     Rate `json:"cache_read,omitempty"`
	CacheWrite    Rate `json:"cache_write,omitempty"`
	Output        Rate `json:"output"`
}

func (r Rates) normalized() (Rates, error) {
	var out Rates
	if !r.UncachedInput.Present() {
		return Rates{}, fmt.Errorf("%w: uncached input", ErrMissingDimension)
	}
	if !r.Output.Present() {
		return Rates{}, fmt.Errorf("%w: output", ErrMissingDimension)
	}
	canonical := func(name string, in Rate) (Rate, error) {
		if !in.Present() {
			return Rate{}, nil
		}
		rate, err := in.Canonical()
		if err != nil {
			return Rate{}, fmt.Errorf("%w: %s rate: %w", ErrMalformed, name, err)
		}
		return rate, nil
	}
	var err error
	if out.UncachedInput, err = canonical("uncached input", r.UncachedInput); err != nil {
		return Rates{}, err
	}
	if out.CacheRead, err = canonical("cache read", r.CacheRead); err != nil {
		return Rates{}, err
	}
	if out.CacheWrite, err = canonical("cache write", r.CacheWrite); err != nil {
		return Rates{}, err
	}
	if out.Output, err = canonical("output", r.Output); err != nil {
		return Rates{}, err
	}
	return out, nil
}

// Validate rejects malformed and missing base rate dimensions.
func (r Rates) Validate() error {
	_, err := r.normalized()
	return err
}

// Tariff is one versioned, effective-dated USD tariff keyed by the exact
// provider, model and billing mode.
type Tariff struct {
	Version         string      `json:"version"`
	Provider        string      `json:"provider"`
	Model           string      `json:"model"`
	BillingMode     BillingMode `json:"billing_mode"`
	Currency        string      `json:"currency"`
	EffectiveFromMS int64       `json:"effective_from_ms"`
	EffectiveToMS   int64       `json:"effective_to_ms,omitempty"`
	Rates           Rates       `json:"rates"`
}

func (t Tariff) normalized() (Tariff, error) {
	out := t
	if err := validateIdentifier("tariff version", t.Version, maxIdentifierLen); err != nil {
		return Tariff{}, err
	}
	if err := validateIdentifier("provider", t.Provider, maxIdentifierLen); err != nil {
		return Tariff{}, err
	}
	if err := validateIdentifier("model", t.Model, maxIdentifierLen); err != nil {
		return Tariff{}, err
	}
	if !t.BillingMode.Valid() {
		return Tariff{}, fmt.Errorf("%w: invalid billing mode %q", ErrMalformed, t.BillingMode)
	}
	if t.Currency == "" {
		return Tariff{}, fmt.Errorf("%w: currency is required", ErrCurrency)
	}
	if t.Currency != "USD" {
		return Tariff{}, fmt.Errorf("%w: currency %q", ErrCurrency, t.Currency)
	}
	if t.EffectiveFromMS <= 0 {
		return Tariff{}, fmt.Errorf("%w: effective_from_ms must be positive", ErrMalformed)
	}
	if t.EffectiveToMS != 0 && t.EffectiveToMS <= t.EffectiveFromMS {
		return Tariff{}, fmt.Errorf("%w: effective_to_ms must be after effective_from_ms", ErrMalformed)
	}
	rates, err := t.Rates.normalized()
	if err != nil {
		return Tariff{}, err
	}
	out.Rates = rates
	return out, nil
}

// Validate checks tariff identity, currency, effective range and rates.
func (t Tariff) Validate() error {
	_, err := t.normalized()
	return err
}

func writeRate(b *bytes.Buffer, r Rate) {
	writeBoolField(b, r.Present())
	if r.Present() {
		writeInt64Field(b, r.Num)
		writeInt64Field(b, r.Den)
	}
}

func tariffDigest(n Tariff) string {
	var b bytes.Buffer
	writeField(&b, "df3-usage-tariff-v1")
	writeField(&b, n.Version)
	writeField(&b, n.Provider)
	writeField(&b, n.Model)
	writeField(&b, string(n.BillingMode))
	writeField(&b, n.Currency)
	writeInt64Field(&b, n.EffectiveFromMS)
	writeInt64Field(&b, n.EffectiveToMS)
	writeRate(&b, n.Rates.UncachedInput)
	writeRate(&b, n.Rates.CacheRead)
	writeRate(&b, n.Rates.CacheWrite)
	writeRate(&b, n.Rates.Output)
	sum := sha256.Sum256(b.Bytes())
	return hex.EncodeToString(sum[:])
}

// Digest returns the canonical SHA-256 digest of the normalized tariff.
func (t Tariff) Digest() (string, error) {
	n, err := t.normalized()
	if err != nil {
		return "", err
	}
	return tariffDigest(n), nil
}

// TariffSet is a concurrency-safe catalog of versioned tariffs. Overlapping
// effective intervals for the same exact key are rejected as ambiguous.
type TariffSet struct {
	mu       sync.RWMutex
	versions map[string]Tariff
	entries  []Tariff
}

// NewTariffSet creates a catalog and adds the supplied tariffs.
func NewTariffSet(tariffs ...Tariff) (*TariffSet, error) {
	set := &TariffSet{versions: make(map[string]Tariff)}
	for _, t := range tariffs {
		if err := set.Add(t); err != nil {
			return nil, err
		}
	}
	return set, nil
}

func intervalsOverlap(a, b Tariff) bool {
	aEndsBeforeB := a.EffectiveToMS != 0 && a.EffectiveToMS <= b.EffectiveFromMS
	bEndsBeforeA := b.EffectiveToMS != 0 && b.EffectiveToMS <= a.EffectiveFromMS
	return !aEndsBeforeB && !bEndsBeforeA
}

// Add validates and stores a tariff. Re-adding the identical version is an
// idempotent no-op; a conflicting version or overlapping rate is rejected.
func (s *TariffSet) Add(t Tariff) error {
	if s == nil {
		return fmt.Errorf("%w: nil tariff set", ErrMalformed)
	}
	n, err := t.normalized()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.versions[n.Version]; ok {
		if existing == n {
			return nil
		}
		return fmt.Errorf("%w: tariff version %q", ErrTariffConflict, n.Version)
	}
	for _, entry := range s.entries {
		if entry.Provider == n.Provider && entry.Model == n.Model && entry.BillingMode == n.BillingMode && intervalsOverlap(entry, n) {
			return fmt.Errorf("%w: tariff %q overlaps %q", ErrAmbiguousTariff, n.Version, entry.Version)
		}
	}
	if s.versions == nil {
		s.versions = make(map[string]Tariff)
	}
	s.versions[n.Version] = n
	s.entries = append(s.entries, n)
	return nil
}

// Lookup returns the single tariff effective for the exact provider, model,
// billing mode and timestamp. Matching is case-sensitive with no aliases.
func (s *TariffSet) Lookup(provider, model string, mode BillingMode, atMS int64) (Tariff, error) {
	if s == nil {
		return Tariff{}, ErrNoTariff
	}
	if err := validateIdentifier("provider", provider, maxIdentifierLen); err != nil {
		return Tariff{}, err
	}
	if err := validateIdentifier("model", model, maxIdentifierLen); err != nil {
		return Tariff{}, err
	}
	if !mode.Valid() {
		return Tariff{}, fmt.Errorf("%w: invalid billing mode %q", ErrMalformed, mode)
	}
	if atMS < 0 {
		return Tariff{}, fmt.Errorf("%w: timestamp must be nonnegative", ErrMalformed)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var matched Tariff
	found := false
	for _, entry := range s.entries {
		if entry.Provider != provider || entry.Model != model || entry.BillingMode != mode {
			continue
		}
		if atMS < entry.EffectiveFromMS {
			continue
		}
		if entry.EffectiveToMS != 0 && atMS >= entry.EffectiveToMS {
			continue
		}
		if found {
			return Tariff{}, ErrAmbiguousTariff
		}
		matched = entry
		found = true
	}
	if !found {
		return Tariff{}, ErrNoTariff
	}
	return matched, nil
}

// PricingInputs are the mutually exclusive token dimensions used by tariff
// arithmetic. UncachedInput excludes cache reads and writes.
type PricingInputs struct {
	UncachedInput int64
	CacheRead     int64
	CacheWrite    int64
	Output        int64
}

// PricingInputs derives exclusive dimensions from inclusive Tokens. Input
// tokens require cache presence so missing cache data is never treated as
// measured zero.
func (t Tokens) PricingInputs() (PricingInputs, error) {
	if err := t.Validate(); err != nil {
		return PricingInputs{}, err
	}
	if !t.Known {
		return PricingInputs{}, fmt.Errorf("%w: token measurement is unknown", ErrIncomplete)
	}
	if t.In > 0 && !t.CacheKnown {
		return PricingInputs{}, fmt.Errorf("%w: cache presence is required to price input tokens", ErrIncomplete)
	}
	return PricingInputs{
		UncachedInput: t.In - t.Cached - t.CacheWrite,
		CacheRead:     t.Cached,
		CacheWrite:    t.CacheWrite,
		Output:        t.Out,
	}, nil
}

func roundRatHalfUp(value *big.Rat) (int64, error) {
	if value.Sign() < 0 {
		return 0, fmt.Errorf("%w: negative cost", ErrMalformed)
	}
	num := new(big.Int).Set(value.Num())
	den := new(big.Int).Set(value.Denom())
	q := new(big.Int)
	rem := new(big.Int)
	q.QuoRem(num, den, rem)
	twice := new(big.Int).Lsh(rem, 1)
	if twice.Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, fmt.Errorf("%w: micro-USD exceeds int64", ErrOverflow)
	}
	micro := q.Int64()
	if micro > platformMaxInt() {
		return 0, fmt.Errorf("%w: micro-USD exceeds platform int", ErrOverflow)
	}
	return micro, nil
}

// maxExactDigits bounds ExactNum/ExactDen so untrusted input cannot drive
// unbounded big.Int parsing or GCD work. Four int64 rate denominators plus
// int64 token counters cannot legitimately exceed this many decimal digits.
const maxExactDigits = 128

// parseCanonicalUint parses a canonical nonnegative base-10 integer string with
// no sign, no leading zeros and a bounded digit length.
func parseCanonicalUint(s string) (*big.Int, error) {
	if s == "" || len(s) > maxExactDigits || (len(s) > 1 && s[0] == '0') {
		return nil, fmt.Errorf("%w: non-canonical integer %q", ErrMalformed, s)
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return nil, fmt.Errorf("%w: non-canonical integer %q", ErrMalformed, s)
		}
	}
	z, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return nil, fmt.Errorf("%w: non-canonical integer %q", ErrMalformed, s)
	}
	return z, nil
}

// parseExactRatio validates a canonical reduced non-integer rational micro-USD
// representation. Integer amounts are carried directly in Cost.Micro.
func parseExactRatio(numStr, denStr string) (*big.Rat, error) {
	num, err := parseCanonicalUint(numStr)
	if err != nil {
		return nil, err
	}
	den, err := parseCanonicalUint(denStr)
	if err != nil {
		return nil, err
	}
	if den.Sign() <= 0 {
		return nil, fmt.Errorf("%w: exact cost denominator must be positive", ErrMalformed)
	}
	if den.Cmp(big.NewInt(1)) == 0 {
		return nil, fmt.Errorf("%w: integer exact cost belongs in cost_micro", ErrMalformed)
	}
	g := new(big.Int).GCD(nil, nil, num, den)
	if g.Cmp(big.NewInt(1)) != 0 {
		return nil, fmt.Errorf("%w: exact cost ratio is not reduced", ErrMalformed)
	}
	return new(big.Rat).SetFrac(num, den), nil
}

// costExactMicro returns the exact rational micro-USD contribution of a
// validated known Cost. Unknown costs contribute nil.
func costExactMicro(c Cost) (*big.Rat, error) {
	if !c.Known {
		return nil, nil
	}
	if c.ExactDen != "" {
		return parseExactRatio(c.ExactNum, c.ExactDen)
	}
	return new(big.Rat).SetInt64(c.Micro), nil
}

func formatExactRatio(rat *big.Rat) (string, string) {
	if rat.Denom().Cmp(big.NewInt(1)) == 0 {
		return "", ""
	}
	return rat.Num().String(), rat.Denom().String()
}

// ExactCost is an exact unrounded cost in micro-USD with full provenance.
// Callers can sum ExactCost values before rounding half-up once through Cost or
// Aggregate.
type ExactCost struct {
	Known        bool
	MicroUSD     *big.Rat
	Source       Source
	RateVersion  string
	TariffDigest string
}

// rat returns a defensive copy of the exact micro-USD amount.
func (e ExactCost) rat() (*big.Rat, error) {
	if !e.Known || e.MicroUSD == nil {
		return nil, fmt.Errorf("%w: known exact cost requires an amount", ErrIncomplete)
	}
	if e.MicroUSD.Sign() < 0 {
		return nil, fmt.Errorf("%w: negative exact cost", ErrMalformed)
	}
	return new(big.Rat).Set(e.MicroUSD), nil
}

// Cost rounds the exact micro-USD amount half-up once to an integer Cost,
// preserving the exact non-integer rational for later aggregation.
func (e ExactCost) Cost() (Cost, error) {
	rat, err := e.rat()
	if err != nil {
		return Cost{}, err
	}
	if err := validateKnownCostProvenance(e.Source, e.RateVersion, e.TariffDigest); err != nil {
		return Cost{}, err
	}
	micro, err := roundRatHalfUp(rat)
	if err != nil {
		return Cost{}, err
	}
	num, den := formatExactRatio(rat)
	cost := Cost{
		Known:        true,
		Micro:        micro,
		Source:       e.Source,
		RateVersion:  e.RateVersion,
		TariffDigest: e.TariffDigest,
		ExactNum:     num,
		ExactDen:     den,
	}
	if err := cost.Validate(); err != nil {
		return Cost{}, err
	}
	return cost, nil
}

// Aggregate sums exact monetary costs and rounds half-up once to micro-USD at
// the run boundary, so rounding never happens per record.
type Aggregate struct {
	known int64
	sum   *big.Rat
}

// Add accumulates one exact known cost. Unknown costs are ignored.
func (a *Aggregate) Add(cost ExactCost) error {
	if a == nil {
		return fmt.Errorf("%w: nil aggregate", ErrMalformed)
	}
	if !cost.Known {
		if cost.MicroUSD != nil && cost.MicroUSD.Sign() != 0 {
			return fmt.Errorf("%w: unknown exact cost carries amount", ErrMalformed)
		}
		return nil
	}
	rat, err := cost.rat()
	if err != nil {
		return err
	}
	if err := validateKnownCostProvenance(cost.Source, cost.RateVersion, cost.TariffDigest); err != nil {
		return err
	}
	if a.known == math.MaxInt64 || a.known+1 > platformMaxInt() {
		return fmt.Errorf("%w: aggregate record count overflow", ErrOverflow)
	}
	if a.sum == nil {
		a.sum = new(big.Rat)
	}
	a.sum.Add(a.sum, rat)
	a.known++
	return nil
}

// AddCost accumulates a validated known Cost using its exact contribution.
func (a *Aggregate) AddCost(cost Cost) error {
	if a == nil {
		return fmt.Errorf("%w: nil aggregate", ErrMalformed)
	}
	if err := cost.Validate(); err != nil {
		return err
	}
	if !cost.Known {
		return nil
	}
	rat, err := costExactMicro(cost)
	if err != nil {
		return err
	}
	if a.known == math.MaxInt64 || a.known+1 > platformMaxInt() {
		return fmt.Errorf("%w: aggregate record count overflow", ErrOverflow)
	}
	if a.sum == nil {
		a.sum = new(big.Rat)
	}
	a.sum.Add(a.sum, rat)
	a.known++
	return nil
}

// KnownCostRecords returns the count of known costs accumulated.
func (a *Aggregate) KnownCostRecords() int64 {
	if a == nil {
		return 0
	}
	return a.known
}

// MicroUSD rounds the exact accumulated total half-up once to int64 micro-USD.
func (a *Aggregate) MicroUSD() (int64, error) {
	if a == nil || a.sum == nil {
		return 0, nil
	}
	return roundRatHalfUp(a.sum)
}

// PriceTariffExact computes the exact unrounded rational micro-USD cost from a
// validated tariff and normalized tokens. Every measured dimension contributes
// an exact rational term.
func PriceTariffExact(tariff Tariff, tokens Tokens) (ExactCost, error) {
	n, err := tariff.normalized()
	if err != nil {
		return ExactCost{}, err
	}
	inputs, err := tokens.PricingInputs()
	if err != nil {
		return ExactCost{}, err
	}
	total := new(big.Rat)
	addDimension := func(name string, count int64, rate Rate) error {
		if count == 0 {
			return nil
		}
		if !rate.Present() {
			return fmt.Errorf("%w: %s tokens measured without a rate", ErrMissingDimension, name)
		}
		term := new(big.Rat).SetFrac64(count, 1)
		term.Mul(term, new(big.Rat).SetFrac64(rate.Num, rate.Den))
		total.Add(total, term)
		return nil
	}
	if err := addDimension("uncached input", inputs.UncachedInput, n.Rates.UncachedInput); err != nil {
		return ExactCost{}, err
	}
	if err := addDimension("cache read", inputs.CacheRead, n.Rates.CacheRead); err != nil {
		return ExactCost{}, err
	}
	if err := addDimension("cache write", inputs.CacheWrite, n.Rates.CacheWrite); err != nil {
		return ExactCost{}, err
	}
	if err := addDimension("output", inputs.Output, n.Rates.Output); err != nil {
		return ExactCost{}, err
	}
	if _, err := roundRatHalfUp(total); err != nil {
		return ExactCost{}, err
	}
	return ExactCost{
		Known:        true,
		MicroUSD:     total,
		Source:       SourceTariff,
		RateVersion:  n.Version,
		TariffDigest: tariffDigest(n),
	}, nil
}

// PriceTariff computes exact integer micro-USD from a validated tariff and
// normalized tokens. Every measured dimension contributes an exact rational
// term; terms are summed before the single half-up micro-USD rounding.
func PriceTariff(tariff Tariff, tokens Tokens) (Cost, error) {
	exact, err := PriceTariffExact(tariff, tokens)
	if err != nil {
		return Cost{}, err
	}
	return exact.Cost()
}

// ProviderCostExact converts provider-reported billed USD to an exact
// unrounded micro-USD cost.
func ProviderCostExact(usd USD) (ExactCost, error) {
	exact := usd.value()
	exact.Mul(exact, big.NewRat(1_000_000, 1))
	if _, err := roundRatHalfUp(exact); err != nil {
		return ExactCost{}, err
	}
	return ExactCost{
		Known:    true,
		MicroUSD: exact,
		Source:   SourceProvider,
	}, nil
}

// ProviderCost converts provider-reported billed USD to the measured cost
// allocation. Provider-reported cost takes precedence over tariff estimates.
func ProviderCost(usd USD) (Cost, error) {
	exact, err := ProviderCostExact(usd)
	if err != nil {
		return Cost{}, err
	}
	cost, err := exact.Cost()
	if err != nil {
		return Cost{}, err
	}
	return cost, nil
}

// PriceRequest carries one normalized usage record to cost resolution.
type PriceRequest struct {
	Provider    string
	Model       string
	BillingMode BillingMode
	AtMS        int64
	Tokens      Tokens
	ProviderUSD *USD
}

// ResolveCost prefers provider-reported billed USD, otherwise resolves the
// exact effective tariff. A missing tariff (for example a subscription without
// an attributable USD rate) or disabled catalog yields an explicit unknown cost
// with measured tokens preserved, never an invented zero.
func ResolveCost(req PriceRequest, tariffs *TariffSet) (Cost, error) {
	if err := validateIdentifier("provider", req.Provider, maxIdentifierLen); err != nil {
		return Cost{}, err
	}
	if err := validateIdentifier("model", req.Model, maxIdentifierLen); err != nil {
		return Cost{}, err
	}
	if !req.BillingMode.Valid() {
		return Cost{}, fmt.Errorf("%w: invalid billing mode %q", ErrMalformed, req.BillingMode)
	}
	if req.AtMS < 0 {
		return Cost{}, fmt.Errorf("%w: timestamp must be nonnegative", ErrMalformed)
	}
	if err := req.Tokens.Validate(); err != nil {
		return Cost{}, err
	}
	if req.ProviderUSD != nil {
		return ProviderCost(*req.ProviderUSD)
	}
	if !req.Tokens.Known || tariffs == nil {
		return Cost{Source: SourceUnknown}, nil
	}
	tariff, err := tariffs.Lookup(req.Provider, req.Model, req.BillingMode, req.AtMS)
	if errors.Is(err, ErrNoTariff) {
		return Cost{Source: SourceUnknown}, nil
	}
	if err != nil {
		return Cost{}, err
	}
	return PriceTariff(tariff, req.Tokens)
}
