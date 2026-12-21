package usage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math/big"
)

// NativeFormat is selected by the protected producer, never by fields found
// while walking an agent transcript. AGY's own stream-json result/step_update
// is NOT a per-request Google or Anthropic response.
type NativeFormat string

const (
	AGYVersion                = "1.6.1"
	AGYGoogle    NativeFormat = "google.generateContent"
	AGYAnthropic NativeFormat = "anthropic.messages"
)

// NativeBinding is the launcher's expected binding, not a header supplied by
// the exporter. Version is the exact executable version, not a model version.
type NativeBinding struct {
	Scope       Scope
	Version     string
	Format      NativeFormat
	Provider    string
	BillingMode BillingMode
}

// NativeFrame carries one bounded native object. AtMS is the producer's
// timestamp for the event. BilledUSD is optional independent provider billing
// evidence (exact decimal USD), NEVER a copy of a client's estimated cost.
type NativeFrame struct {
	AtMS      int64
	Data      []byte
	BilledUSD string
}

// NativeAdapter separates the protected producer key from the host receipt
// key. Neither key, nor a decision about origin, comes from the payload.
type NativeAdapter struct {
	Producer *Signer
	Host     *Signer
	Tariffs  *TariffSet
}

// NativeResult holds only normalized receipts and their exact roll-up. No
// records (including unsupported exports) means no measured coverage.
type NativeResult struct {
	Records []Record
	Totals  Totals
}

// Commit to the entire ordered, sealed stream, including the pricing inputs.
// The scope itself is covered by the existing host attestation. A domain-
// separated manifest ID never doubles as a normalized request ID.
func (b NativeBinding) manifestID(frames []NativeFrame) (string, error) {
	const maxRecord, maxRun = 1 << 20, 64 << 20
	if !b.BillingMode.Valid() {
		return "", ErrMalformed
	}
	var buf bytes.Buffer
	for _, field := range []string{b.Version, string(b.Format), b.Provider, string(b.BillingMode)} {
		if err := validateIdentifier("native binding", field, maxIdentifierLen); err != nil {
			return "", err
		}
		writeField(&buf, field)
	}
	h := sha256.New()
	h.Write(buf.Bytes())
	remaining := maxRun
	for _, f := range frames {
		if len(f.Data) == 0 || len(f.Data) > maxRecord || len(f.BilledUSD) > 64 {
			return "", ErrMalformed
		}
		buf.Reset()
		writeInt64Field(&buf, f.AtMS)
		writeField(&buf, f.BilledUSD)
		writeInt64Field(&buf, int64(len(f.Data)))
		remaining -= buf.Len() + len(f.Data)
		if remaining < 0 {
			return "", ErrOverflow
		}
		h.Write(buf.Bytes())
		h.Write(f.Data)
	}
	return "native-manifest-v1:" + hex.EncodeToString(h.Sum(nil)), nil
}

// SealNative is for the isolated producer ONLY, after verifying the session,
// start offset and complete capture on its protected channel. Never seal an
// agent-writable export. Send the seal with the frames; the temporary
// manifest record itself is not a usage measurement.
func (producer *Signer) SealNative(b NativeBinding, frames []NativeFrame) (Attestation, error) {
	id, err := b.manifestID(frames)
	if err != nil {
		return Attestation{}, err
	}
	manifest, err := producer.SignRecord(id, b.Scope, UnknownAccounting())
	return manifest.Attestation, err
}

type nativeCompletion struct {
	id     string
	atMS   int64
	tokens Tokens
}

type nativeDecoder func(NativeBinding, NativeFrame) (nativeCompletion, error)

func (b NativeBinding) decoder() nativeDecoder {
	switch {
	case b.Scope.Backend == "agy" && b.Version == AGYVersion:
		switch b.Format {
		case AGYGoogle:
			return decodeAGYGoogle
		case AGYAnthropic:
			return decodeAGYAnthropic
		}
	case b.Scope.Backend == "opencode" && b.Version == OpenCodeVersion && b.Format == OpenCodeAssistant:
		return decodeOpenCode
	}
	return nil
}

// OpenCode message IDs are session-local. AGY provider response IDs identify
// the request independently of which launch saw it. Do not include the launch
// nonce in either key: replay in a different scope must conflict in Ledger.
func (b NativeBinding) requestID(id string) string {
	var buf bytes.Buffer
	writeField(&buf, string(b.Format))
	if b.Format == OpenCodeAssistant {
		writeField(&buf, b.Scope.Session)
	}
	writeField(&buf, id)
	digest := sha256.Sum256(buf.Bytes())
	return "native-request-v1:" + hex.EncodeToString(digest[:])
}

func (a NativeAdapter) accounting(b NativeBinding, c nativeCompletion, billed string) (Accounting, error) {
	req := PriceRequest{Provider: b.Provider, Model: b.Scope.Model, BillingMode: b.BillingMode, AtMS: c.atMS, Tokens: c.tokens}
	if billed != "" {
		usd, err := ParseUSD(billed)
		if err != nil {
			return Accounting{}, err
		}
		req.ProviderUSD = &usd
	}
	// An inclusive prompt can be measured even when the cache split needed
	// to price it isn't. Do not invent a zero read count for tariff lookup.
	tariffs := a.Tariffs
	if c.tokens.In > 0 && !c.tokens.CacheKnown {
		tariffs = nil
	}
	cost, err := ResolveCost(req, tariffs)
	if err != nil {
		return Accounting{}, err
	}
	return Accounting{Tokens: c.tokens, Cost: cost}, nil // no charge authorization
}

// Decode authenticates the whole capture against the expected binding before
// parsing. Invalid or truncated input cannot leak a trusted prefix. Unsupported
// modes/versions are gaps. A disputed ID contributes nothing, including on a
// later replay; unrelated completed requests remain available with the error.
func (a NativeAdapter) Decode(b NativeBinding, frames []NativeFrame, seal Attestation) (NativeResult, error) {
	if a.Producer == nil || a.Host == nil || len(a.Host.key) == 0 || bytes.Equal(a.Producer.key, a.Host.key) {
		return NativeResult{}, ErrUntrusted
	}
	if err := b.Scope.Validate(); err != nil {
		return NativeResult{}, fmt.Errorf("%w: %w", ErrUntrusted, err)
	}
	id, err := b.manifestID(frames)
	if err != nil {
		return NativeResult{}, fmt.Errorf("%w: %w", ErrUntrusted, err)
	}
	manifest := Record{ID: id, Scope: b.Scope, Accounting: UnknownAccounting(), Attestation: seal}
	if err := a.Producer.VerifyRecord(manifest); err != nil {
		return NativeResult{}, ErrAttestation // never echo untrusted seal fields
	}
	decode := b.decoder()
	if decode == nil {
		return NativeResult{}, nil
	}
	type entry struct {
		digest     [sha256.Size]byte
		accounting Accounting
		disputed   bool
	}
	seen := make(map[string]*entry)
	var order []string
	var result NativeResult
	for _, frame := range frames {
		if frame.AtMS < b.Scope.StartMS || frame.AtMS > b.Scope.EndMS {
			return NativeResult{}, ErrScope
		}
		if jsontext.Value(frame.Data).Kind() != '{' {
			return NativeResult{}, fmt.Errorf("%w: %w", ErrUntrusted, ErrMalformed)
		}
		c, err := decode(b, frame)
		if err != nil {
			return NativeResult{}, fmt.Errorf("%w: %w", ErrUntrusted, err)
		}
		if c.id == "" { // not a completed native request
			continue
		}
		accounting, err := a.accounting(b, c, frame.BilledUSD)
		if err != nil {
			return NativeResult{}, fmt.Errorf("%w: %w", ErrUntrusted, err)
		}
		// Equal normalized totals can conceal a conflicting reasoning split.
		// Keep only the digest of the native record, not its content.
		digest := sha256.Sum256(frame.Data)
		if old := seen[c.id]; old != nil {
			if old.digest != digest || old.accounting != accounting {
				if !old.disputed {
					old.disputed = true
					result.Totals.DisputedRecords++
				}
				result.Totals.TokensUntrusted = result.Totals.TokensUntrusted || old.accounting.Tokens.Known || accounting.Tokens.Known
				result.Totals.CostUntrusted = result.Totals.CostUntrusted || old.accounting.Cost.Known || accounting.Cost.Known
			}
			continue
		}
		seen[c.id] = &entry{digest: digest, accounting: accounting}
		order = append(order, c.id)
	}
	var sum *big.Rat
	for _, request := range order {
		e := seen[request]
		if e.disputed {
			continue
		}
		record, err := a.Host.SignRecord(b.requestID(request), b.Scope, e.accounting)
		if err != nil {
			return NativeResult{}, err
		}
		result.Totals, sum, err = addAccountingTotals(result.Totals, sum, e.accounting)
		if err != nil {
			return NativeResult{}, fmt.Errorf("%w: %w", ErrUntrusted, err)
		}
		result.Records = append(result.Records, record)
	}
	if result.Totals.DisputedRecords != 0 {
		return result, ErrDuplicateConflict
	}
	return result, nil
}

// Only the final GenerateContent response is eligible. The prompt includes
// cache reads; candidates exclude thoughts in this schema. Never derive an
// absent dimension from a total or from generated text.
func decodeAGYGoogle(b NativeBinding, f NativeFrame) (nativeCompletion, error) {
	// CLI events can reuse completion field names with unrelated types.
	var header struct {
		Type  jsontext.Value `json:"type"`
		Event jsontext.Value `json:"event"`
	}
	if err := json.Unmarshal(f.Data, &header); err != nil {
		return nativeCompletion{}, ErrMalformed
	}
	if header.Type != nil || header.Event != nil {
		return nativeCompletion{}, nil
	}
	var response struct {
		ID         string `json:"responseId"`
		Model      string `json:"modelVersion"`
		Candidates []struct {
			Finish string `json:"finishReason"`
		} `json:"candidates"`
		Usage *struct {
			Prompt     *int64 `json:"promptTokenCount"`
			Cached     *int64 `json:"cachedContentTokenCount"`
			Candidates *int64 `json:"candidatesTokenCount"`
			Thoughts   *int64 `json:"thoughtsTokenCount"`
			Total      *int64 `json:"totalTokenCount"`
			ToolPrompt *int64 `json:"toolUsePromptTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(f.Data, &response); err != nil {
		return nativeCompletion{}, ErrMalformed
	}
	if len(response.Candidates) == 0 {
		return nativeCompletion{}, nil
	}
	for _, candidate := range response.Candidates {
		switch candidate.Finish {
		case "STOP", "MAX_TOKENS", "SAFETY", "RECITATION", "LANGUAGE", "OTHER", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "MALFORMED_FUNCTION_CALL":
		default:
			return nativeCompletion{}, nil
		}
	}
	if err := validateIdentifier("response ID", response.ID, maxIdentifierLen); err != nil {
		return nativeCompletion{}, err
	}
	if response.Model != b.Scope.Model {
		return nativeCompletion{}, ErrScope
	}
	c := nativeCompletion{id: response.ID, atMS: f.AtMS}
	u := response.Usage
	if u == nil {
		return c, nil
	}
	if u.Prompt == nil || u.Candidates == nil || u.Thoughts == nil || (u.ToolPrompt != nil && *u.ToolPrompt != 0) {
		return nativeCompletion{}, ErrIncomplete
	}
	out, err := checkedAddInt64(*u.Candidates, *u.Thoughts, "Google output")
	if err != nil {
		return nativeCompletion{}, err
	}
	c.tokens = Tokens{Known: true, In: *u.Prompt, Out: out}
	if u.Cached != nil {
		c.tokens.CacheKnown, c.tokens.Cached = true, *u.Cached
	}
	if u.Total != nil {
		total, err := checkedAddInt64(*u.Prompt, out, "Google total")
		if err != nil {
			return nativeCompletion{}, err
		}
		if total != *u.Total {
			return nativeCompletion{}, ErrMalformed
		}
	}
	return c, c.tokens.Validate()
}

// A non-string discriminator belongs to another schema, not a malformed
// completion. Decode strings rather than comparing their JSON escape spelling.
func agyHeaderMatches(raw jsontext.Value, want string) bool {
	var s string
	return raw.Kind() == '"' && json.Unmarshal(raw, &s) == nil && s == want
}

// Anthropic Messages reports uncached input and already includes reasoning in
// output_tokens. Streaming message_start/message_delta events are not totals.
func decodeAGYAnthropic(b NativeBinding, f NativeFrame) (nativeCompletion, error) {
	var header struct {
		Event jsontext.Value `json:"event"`
		Type  jsontext.Value `json:"type"`
		Role  jsontext.Value `json:"role"`
	}
	if err := json.Unmarshal(f.Data, &header); err != nil {
		return nativeCompletion{}, ErrMalformed
	}
	if header.Event != nil || !agyHeaderMatches(header.Type, "message") || !agyHeaderMatches(header.Role, "assistant") {
		return nativeCompletion{}, nil
	}
	var message struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Stop  string `json:"stop_reason"`
		Usage *struct {
			Input  *int64 `json:"input_tokens"`
			Output *int64 `json:"output_tokens"`
			Read   *int64 `json:"cache_read_input_tokens"`
			Write  *int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(f.Data, &message); err != nil {
		return nativeCompletion{}, ErrMalformed
	}
	switch message.Stop {
	case "end_turn", "max_tokens", "stop_sequence", "tool_use", "pause_turn", "refusal", "model_context_window_exceeded":
	default:
		return nativeCompletion{}, nil
	}
	if err := validateIdentifier("message ID", message.ID, maxIdentifierLen); err != nil {
		return nativeCompletion{}, err
	}
	if message.Model != b.Scope.Model {
		return nativeCompletion{}, ErrScope
	}
	c := nativeCompletion{id: message.ID, atMS: f.AtMS}
	if u := message.Usage; u != nil {
		var err error
		c.tokens, err = exclusiveNativeTokens(u.Input, u.Output, u.Read, u.Write, 0)
		if err != nil {
			return nativeCompletion{}, err
		}
	}
	return c, nil
}

func exclusiveNativeTokens(input, output, read, write *int64, reasoning int64) (Tokens, error) {
	if input == nil || output == nil || read == nil || write == nil {
		return Tokens{}, ErrIncomplete
	}
	in, err := checkedAddInt64(*input, *read, "native input + cache read")
	if err != nil {
		return Tokens{}, err
	}
	in, err = checkedAddInt64(in, *write, "native input + cache write")
	if err != nil {
		return Tokens{}, err
	}
	out, err := checkedAddInt64(*output, reasoning, "native output + reasoning")
	if err != nil {
		return Tokens{}, err
	}
	return Tokens{Known: true, In: in, Out: out, CacheKnown: true, Cached: *read, CacheWrite: *write}, nil
}
