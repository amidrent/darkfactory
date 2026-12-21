package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// PiSessionVersion pins the native Pi JSONL session schema accepted by the
	// decoder. Bump or disable this version explicitly before changing the
	// normalization contract.
	PiSessionVersion = 3

	// MaxJSONLRecordBytes bounds one native JSONL record (1 MiB).
	MaxJSONLRecordBytes = 1 << 20
	// MaxJSONLSessionBytes bounds one native JSONL session or rollout (64 MiB).
	MaxJSONLSessionBytes = 64 << 20
)

// JSONLRecord is one normalized native usage record decoded from a Pi session
// or a Codex rollout. Transcript text and session/host paths are never kept.
type JSONLRecord struct {
	ID          string
	TurnID      string
	Model       string
	Provider    string
	TimestampMS int64
	StartMS     int64
	EndMS       int64
	StartOffset int64
	EndOffset   int64
	Accounting  Accounting
}

// ScopedJSONL is the subset of decoded records attributed to one host-pinned
// launch scope. Accounting is the checked sum of those records, or unknown
// when the scope contains no measured records.
type ScopedJSONL struct {
	Scope      Scope
	Records    []JSONLRecord
	Accounting Accounting
}

// PiSession is a decoded native Pi JSONL session.
type PiSession struct {
	Version    int
	SessionID  string
	Records    []JSONLRecord
	Accounting Accounting

	lineStarts []int64
	dataLen    int64
}

func malformedf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrMalformed, fmt.Sprintf(format, args...))
}

func untrustedf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUntrusted, fmt.Sprintf(format, args...))
}

type jsonlLine struct {
	number     int
	start      int64
	end        int64
	raw        []byte
	terminated bool
}

func scanJSONLLines(data []byte) ([]jsonlLine, []int64, error) {
	if len(data) > MaxJSONLSessionBytes {
		return nil, nil, malformedf("jsonl log exceeds %d bytes", MaxJSONLSessionBytes)
	}
	if !utf8.Valid(data) {
		return nil, nil, malformedf("jsonl log is not valid UTF-8")
	}
	var lineStarts []int64
	addLineStart := func(pos int64) {
		if len(lineStarts) == 0 || lineStarts[len(lineStarts)-1] != pos {
			lineStarts = append(lineStarts, pos)
		}
	}
	addLineStart(0)
	var lines []jsonlLine
	start := 0
	lineNo := 1
	for pos := 0; pos < len(data); pos++ {
		if data[pos] != '\n' {
			continue
		}
		rawEnd := pos
		if rawEnd > start && data[rawEnd-1] == '\r' {
			rawEnd--
		}
		raw := data[start:rawEnd]
		if int64(len(raw)) > MaxJSONLRecordBytes {
			return nil, nil, malformedf("jsonl record on line %d exceeds %d bytes", lineNo, MaxJSONLRecordBytes)
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			lines = append(lines, jsonlLine{
				number:     lineNo,
				start:      int64(start),
				end:        int64(pos + 1),
				raw:        raw,
				terminated: true,
			})
		}
		start = pos + 1
		addLineStart(int64(start))
		lineNo++
	}
	if start < len(data) {
		rawEnd := len(data)
		if rawEnd > start && data[rawEnd-1] == '\r' {
			rawEnd--
		}
		raw := data[start:rawEnd]
		if int64(len(raw)) > MaxJSONLRecordBytes {
			return nil, nil, malformedf("jsonl record on line %d exceeds %d bytes", lineNo, MaxJSONLRecordBytes)
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			lines = append(lines, jsonlLine{
				number:     lineNo,
				start:      int64(start),
				end:        int64(len(data)),
				raw:        raw,
				terminated: false,
			})
		}
	}
	addLineStart(int64(len(data)))
	return lines, lineStarts, nil
}
func decodeJSONLRecord(line jsonlLine, v any) error {
	if err := json.Unmarshal(line.raw, v); err != nil {
		if !line.terminated {
			return untrustedf("partial final jsonl record on line %d", line.number)
		}
		return malformedf("invalid jsonl record on line %d", line.number)
	}
	if !utf8.Valid(line.raw) {
		return malformedf("jsonl record on line %d is not valid UTF-8", line.number)
	}
	if err := validateJSONObjectKeys(line.raw, "jsonl envelope"); err != nil {
		return fmt.Errorf("%w (line %d)", err, line.number)
	}
	return nil
}

// validateJSONObjectKeys rejects duplicate and case-insensitively colliding
// keys in one decoded object without constraining unknown fields or walking
// arbitrary nested values.
func validateJSONObjectKeys(raw []byte, field string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return malformedf("%s must be a JSON object", field)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return malformedf("%s must be a JSON object", field)
	}
	seen := make(map[string]string)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return malformedf("%s has an invalid object key", field)
		}
		key, ok := keyTok.(string)
		if !ok {
			return malformedf("%s has an invalid object key", field)
		}
		folded := strings.ToLower(key)
		if prev, exists := seen[folded]; exists {
			return malformedf("%s has duplicate or case-colliding key %q (conflicts with %q)", field, key, prev)
		}
		seen[folded] = key
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return malformedf("%s has an invalid value for key %q", field, key)
		}
	}
	if tok, err := dec.Token(); err != nil {
		return malformedf("%s is not a valid JSON object", field)
	} else if delim, ok := tok.(json.Delim); !ok || delim != '}' {
		return malformedf("%s is not a valid JSON object", field)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return malformedf("%s has trailing JSON data", field)
	}
	return nil
}

func hasLineStart(lineStarts []int64, offset int64) bool {
	i := sort.Search(len(lineStarts), func(i int) bool { return lineStarts[i] >= offset })
	return i < len(lineStarts) && lineStarts[i] == offset
}

func isStrictJSONInteger(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[0] == '-' {
		i = 1
		if len(s) == 1 {
			return false
		}
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseStrictInt(raw json.RawMessage, field string) (int64, error) {
	trimmed := string(bytes.TrimSpace(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, malformedf("%s is required", field)
	}
	if !isStrictJSONInteger(trimmed) {
		return 0, malformedf("%s must be a JSON integer", field)
	}
	value, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return 0, fmt.Errorf("%w: %s overflows int64", ErrOverflow, field)
		}
		return 0, malformedf("%s must be a JSON integer", field)
	}
	return value, nil
}

func parseOptionalStrictInt(raw json.RawMessage, field string) (int64, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return 0, false, nil
	}
	value, err := parseStrictInt(raw, field)
	return value, true, err
}

func parseTimestampMS(field, value string) (int64, error) {
	if value == "" {
		return 0, malformedf("%s timestamp is required", field)
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return 0, malformedf("%s timestamp is invalid", field)
	}
	ms := parsed.UnixMilli()
	if ms <= 0 {
		return 0, malformedf("%s timestamp must be positive", field)
	}
	return ms, nil
}

func sameDecodedRecord(a, b JSONLRecord) bool {
	return a.ID == b.ID &&
		a.TurnID == b.TurnID &&
		a.Model == b.Model &&
		a.Provider == b.Provider &&
		a.TimestampMS == b.TimestampMS &&
		a.StartMS == b.StartMS &&
		a.EndMS == b.EndMS &&
		a.Accounting == b.Accounting
}

func aggregateJSONLRecords(records []JSONLRecord) (Accounting, error) {
	if len(records) == 0 {
		return UnknownAccounting(), nil
	}
	total := Tokens{Known: true, CacheKnown: true}
	for i, record := range records {
		if err := record.Accounting.Validate(); err != nil {
			return Accounting{}, err
		}
		if !record.Accounting.Tokens.Known || !record.Accounting.Tokens.CacheKnown {
			return Accounting{}, fmt.Errorf("%w: decoded record %d lacks token or cache presence", ErrIncomplete, i)
		}
		if record.Accounting.Cost.Known || record.Accounting.Cost.Source != SourceUnknown {
			return Accounting{}, fmt.Errorf("%w: decoded record %d carries unsupported cost provenance", ErrIncomplete, i)
		}
		if record.Accounting.Charge.Known {
			return Accounting{}, fmt.Errorf("%w: decoded record %d carries unsupported charge", ErrIncomplete, i)
		}
		var err error
		if total.In, err = checkedAddInt64(total.In, record.Accounting.Tokens.In, "tokens_in total"); err != nil {
			return Accounting{}, err
		}
		if total.Out, err = checkedAddInt64(total.Out, record.Accounting.Tokens.Out, "tokens_out total"); err != nil {
			return Accounting{}, err
		}
		if total.Cached, err = checkedAddInt64(total.Cached, record.Accounting.Tokens.Cached, "cached_tokens total"); err != nil {
			return Accounting{}, err
		}
		if total.CacheWrite, err = checkedAddInt64(total.CacheWrite, record.Accounting.Tokens.CacheWrite, "cache_write_tokens total"); err != nil {
			return Accounting{}, err
		}
	}
	if err := total.Validate(); err != nil {
		return Accounting{}, err
	}
	return Accounting{Tokens: total, Cost: Cost{Source: SourceUnknown}, Charge: Charge{}}, nil
}

func bindJSONLRecords(records []JSONLRecord, scope Scope, expectedBackend, sessionID string, lineStarts []int64, dataLen int64) (ScopedJSONL, error) {
	if err := scope.Validate(); err != nil {
		return ScopedJSONL{}, err
	}
	if scope.Backend != expectedBackend {
		return ScopedJSONL{}, fmt.Errorf("%w: scope backend %q does not match %s decoder", ErrScope, scope.Backend, expectedBackend)
	}
	if scope.Session != sessionID {
		return ScopedJSONL{}, fmt.Errorf("%w: session does not match native log", ErrScope)
	}
	if scope.StartOffset > dataLen {
		return ScopedJSONL{}, untrustedf("start offset exceeds native log length")
	}
	if !hasLineStart(lineStarts, scope.StartOffset) {
		return ScopedJSONL{}, untrustedf("start offset is not a jsonl record boundary")
	}
	selected := make([]JSONLRecord, 0, len(records))
	for _, record := range records {
		if record.StartOffset < scope.StartOffset {
			if record.EndOffset > scope.StartOffset {
				return ScopedJSONL{}, untrustedf("record straddles the launch start offset")
			}
			continue
		}
		if record.Model != scope.Model {
			return ScopedJSONL{}, fmt.Errorf("%w: record model does not match scope", ErrScope)
		}
		if record.StartMS <= 0 || record.EndMS < record.StartMS {
			return ScopedJSONL{}, untrustedf("record has an invalid measurement interval")
		}
		if record.StartMS < scope.StartMS || record.EndMS > scope.EndMS {
			return ScopedJSONL{}, untrustedf("record measurement interval lies outside the launch window")
		}
		selected = append(selected, record)
	}
	accounting, err := aggregateJSONLRecords(selected)
	if err != nil {
		return ScopedJSONL{}, err
	}
	return ScopedJSONL{Scope: scope, Records: selected, Accounting: accounting}, nil
}

type piEnvelope struct {
	Type      string          `json:"type"`
	Version   json.RawMessage `json:"version"`
	ID        string          `json:"id"`
	Timestamp string          `json:"timestamp"`
	Message   json.RawMessage `json:"message"`
}

type piMessage struct {
	Role     string          `json:"role"`
	Model    string          `json:"model"`
	Provider string          `json:"provider"`
	Usage    json.RawMessage `json:"usage"`
}

type piUsage struct {
	Input      json.RawMessage `json:"input"`
	Output     json.RawMessage `json:"output"`
	CacheRead  json.RawMessage `json:"cacheRead"`
	CacheWrite json.RawMessage `json:"cacheWrite"`
}

// DecodePiJSONL decodes one complete native Pi session JSONL log (version 3).
// It accepts only top-level `type=message` assistant records and deliberately
// ignores `message_end`, transcript content and provider-estimated cost.
func DecodePiJSONL(data []byte) (PiSession, error) {
	lines, lineStarts, err := scanJSONLLines(data)
	if err != nil {
		return PiSession{}, err
	}
	if len(lines) == 0 {
		return PiSession{}, untrustedf("missing pi session header")
	}

	var session PiSession
	session.Accounting = UnknownAccounting()
	session.lineStarts = lineStarts
	session.dataLen = int64(len(data))
	seen := make(map[string]JSONLRecord)

	for i, line := range lines {
		var env piEnvelope
		if err := decodeJSONLRecord(line, &env); err != nil {
			return PiSession{}, err
		}
		if env.Type == "" {
			return PiSession{}, malformedf("missing pi record type on line %d", line.number)
		}
		if i == 0 {
			if env.Type != "session" {
				return PiSession{}, untrustedf("missing pi session header")
			}
			version, err := parseStrictInt(env.Version, "pi session version")
			if err != nil {
				return PiSession{}, err
			}
			if version != PiSessionVersion {
				return PiSession{}, untrustedf("unsupported pi session version %d", version)
			}
			if err := validateIdentifier("pi session id", env.ID, maxIdentifierLen); err != nil {
				return PiSession{}, err
			}
			session.Version = int(version)
			session.SessionID = env.ID
			continue
		}
		if env.Type == "session" {
			return PiSession{}, untrustedf("overlapping pi session header on line %d", line.number)
		}
		if env.Type != "message" {
			continue
		}
		if len(bytes.TrimSpace(env.Message)) == 0 || string(bytes.TrimSpace(env.Message)) == "null" {
			return PiSession{}, malformedf("pi message record on line %d lacks message object", line.number)
		}
		if err := validateJSONObjectKeys(env.Message, "pi message"); err != nil {
			return PiSession{}, fmt.Errorf("%w (line %d)", err, line.number)
		}
		var message piMessage
		if err := json.Unmarshal(env.Message, &message); err != nil {
			return PiSession{}, malformedf("invalid pi message on line %d", line.number)
		}
		if message.Role == "" {
			return PiSession{}, malformedf("pi message record on line %d lacks role", line.number)
		}
		if message.Role != "assistant" {
			// User, tool result and other transcript content can never supply
			// usage, even when it embeds forged assistant-looking JSON.
			continue
		}
		if err := validateIdentifier("pi entry id", env.ID, maxIdentifierLen); err != nil {
			return PiSession{}, err
		}
		if err := validateIdentifier("pi model", message.Model, maxIdentifierLen); err != nil {
			return PiSession{}, err
		}
		if err := validateIdentifier("pi provider", message.Provider, maxIdentifierLen); err != nil {
			return PiSession{}, err
		}
		timestampMS, err := parseTimestampMS("pi message", env.Timestamp)
		if err != nil {
			return PiSession{}, err
		}
		if len(bytes.TrimSpace(message.Usage)) == 0 || string(bytes.TrimSpace(message.Usage)) == "null" {
			return PiSession{}, fmt.Errorf("%w: pi assistant entry on line %d lacks usage", ErrIncomplete, line.number)
		}
		if err := validateJSONObjectKeys(message.Usage, "pi usage"); err != nil {
			return PiSession{}, fmt.Errorf("%w (line %d)", err, line.number)
		}
		var usage piUsage
		if err := json.Unmarshal(message.Usage, &usage); err != nil {
			return PiSession{}, malformedf("invalid pi usage on line %d", line.number)
		}
		input, err := parseStrictInt(usage.Input, "pi usage.input")
		if err != nil {
			return PiSession{}, err
		}
		if err := checkedNonNegative(input, "pi usage.input"); err != nil {
			return PiSession{}, err
		}
		output, err := parseStrictInt(usage.Output, "pi usage.output")
		if err != nil {
			return PiSession{}, err
		}
		if err := checkedNonNegative(output, "pi usage.output"); err != nil {
			return PiSession{}, err
		}
		cacheRead, err := parseStrictInt(usage.CacheRead, "pi usage.cacheRead")
		if err != nil {
			return PiSession{}, err
		}
		if err := checkedNonNegative(cacheRead, "pi usage.cacheRead"); err != nil {
			return PiSession{}, err
		}
		cacheWrite, err := parseStrictInt(usage.CacheWrite, "pi usage.cacheWrite")
		if err != nil {
			return PiSession{}, err
		}
		if err := checkedNonNegative(cacheWrite, "pi usage.cacheWrite"); err != nil {
			return PiSession{}, err
		}
		inclusiveInput, err := checkedAddInt64(input, cacheRead, "pi inclusive input")
		if err != nil {
			return PiSession{}, err
		}
		if inclusiveInput, err = checkedAddInt64(inclusiveInput, cacheWrite, "pi inclusive input"); err != nil {
			return PiSession{}, err
		}
		tokens := Tokens{
			Known:      true,
			In:         inclusiveInput,
			Out:        output,
			CacheKnown: true,
			Cached:     cacheRead,
			CacheWrite: cacheWrite,
		}
		if err := tokens.Validate(); err != nil {
			return PiSession{}, err
		}
		accounting := Accounting{
			Tokens: tokens,
			Cost:   Cost{Source: SourceUnknown},
			Charge: Charge{},
		}
		if err := accounting.Validate(); err != nil {
			return PiSession{}, err
		}
		record := JSONLRecord{
			ID:          env.ID,
			Model:       message.Model,
			Provider:    message.Provider,
			TimestampMS: timestampMS,
			StartMS:     timestampMS,
			EndMS:       timestampMS,
			StartOffset: line.start,
			EndOffset:   line.end,
			Accounting:  accounting,
		}
		if existing, ok := seen[record.ID]; ok {
			if sameDecodedRecord(existing, record) {
				continue
			}
			return PiSession{}, fmt.Errorf("%w: conflicting pi entry %q", ErrDuplicateConflict, record.ID)
		}
		seen[record.ID] = record
		session.Records = append(session.Records, record)
	}

	accounting, err := aggregateJSONLRecords(session.Records)
	if err != nil {
		return PiSession{}, err
	}
	session.Accounting = accounting
	return session, nil
}

// Bind attributes decoded Pi records to one pinned host launch scope. Records
// before StartOffset belong to earlier launches of the same resumed session and
// are excluded.
func (s PiSession) Bind(scope Scope) (ScopedJSONL, error) {
	return bindJSONLRecords(s.Records, scope, "pi", s.SessionID, s.lineStarts, s.dataLen)
}
