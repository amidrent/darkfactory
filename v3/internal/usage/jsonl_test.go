package usage

import (
	"errors"
	"strings"
	"testing"
)

const (
	jsonlT0 = "2026-01-01T00:00:00.000Z"
	jsonlT1 = "2026-01-01T00:00:01.000Z"
	jsonlT2 = "2026-01-01T00:00:02.000Z"
	jsonlT3 = "2026-01-01T00:00:03.000Z"
	jsonlT4 = "2026-01-01T00:00:04.000Z"
	jsonlT5 = "2026-01-01T00:00:05.000Z"
	jsonlT6 = "2026-01-01T00:00:06.000Z"
	jsonlT7 = "2026-01-01T00:00:07.000Z"
)

func jsonlDoc(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

func jsonlTimeMS(t *testing.T, value string) int64 {
	t.Helper()
	ms, err := parseTimestampMS("test", value)
	if err != nil {
		t.Fatalf("parseTimestampMS(%q): %v", value, err)
	}
	return ms
}

func jsonlOffset(t *testing.T, doc, marker string) int64 {
	t.Helper()
	idx := strings.Index(doc, marker)
	if idx < 0 {
		t.Fatalf("marker %q not found", marker)
	}
	if strings.Contains(doc[idx+1:], marker) {
		t.Fatalf("marker %q is not unique", marker)
	}
	return int64(idx)
}

func jsonlTestScope(session, model string, startOffset, startMS, endMS int64) Scope {
	return Scope{
		RunID:       "run-jsonl-1",
		Attempt:     1,
		LaunchNonce: "nonce-jsonl-1",
		Backend:     "resolved",
		Model:       model,
		Session:     session,
		StartOffset: startOffset,
		StartMS:     startMS,
		EndMS:       endMS,
	}
}

func assertJSONLTokens(t *testing.T, got Tokens, in, out, cached, cacheWrite int64) {
	t.Helper()
	if !got.Known || !got.CacheKnown {
		t.Fatalf("tokens presence lost: %+v", got)
	}
	if got.In != in || got.Out != out || got.Cached != cached || got.CacheWrite != cacheWrite {
		t.Fatalf("tokens = %+v, want in=%d out=%d cached=%d cacheWrite=%d", got, in, out, cached, cacheWrite)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("tokens invalid: %v", err)
	}
}

func assertUnknownCostCharge(t *testing.T, accounting Accounting) {
	t.Helper()
	if accounting.Cost.Known || accounting.Cost.Source != SourceUnknown || accounting.Cost.Micro != 0 {
		t.Fatalf("expected unknown cost, got %+v", accounting.Cost)
	}
	if accounting.Charge.Known || accounting.Charge.Micro != 0 {
		t.Fatalf("expected unknown charge, got %+v", accounting.Charge)
	}
}

func piHeader(id string) string {
	return `{"type":"session","version":3,"id":"` + id + `","timestamp":"` + jsonlT0 + `","cwd":"/synthetic"}`
}

func piAssistant(id, model, provider, ts string, input, output, cacheRead, cacheWrite int64) string {
	return `{"type":"message","id":"` + id + `","timestamp":"` + ts + `","message":{"role":"assistant","model":"` + model + `","provider":"` + provider + `","usage":{"input":` + jsonlInt(input) + `,"output":` + jsonlInt(output) + `,"cacheRead":` + jsonlInt(cacheRead) + `,"cacheWrite":` + jsonlInt(cacheWrite) + `,"reasoning":7,"totalTokens":999,"cost":{"total":12.34}}}}`
}

func jsonlInt(v int64) string {
	if v == 0 {
		return "0"
	}
	negative := v < 0
	if negative {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if negative {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func TestDecodePiJSONLNormalizesAssistantUsage(t *testing.T) {
	log := jsonlDoc(
		piHeader("session-pi-1"),
		`{"type":"model_change","id":"mc1","provider":"provider-a","modelId":"model-alpha","timestamp":"`+jsonlT1+`"}`,
		`{"type":"message","id":"u1","timestamp":"`+jsonlT1+`","message":{"role":"user","content":"{\"type\":\"message\",\"message\":{\"role\":\"assistant\",\"usage\":{\"input\":999,\"output\":999,\"cacheRead\":0,\"cacheWrite\":0}}}"}}`,
		piAssistant("e1", "model-alpha", "provider-a", jsonlT2, 100, 20, 30, 5),
		`{"type":"message","id":"tr1","timestamp":"`+jsonlT3+`","message":{"role":"toolResult","content":[{"type":"text","text":"{\"usage\":{\"input\":777}}"}]}}`,
		`{"type":"message_end","id":"me1","timestamp":"`+jsonlT3+`","message":{"role":"assistant","model":"model-alpha","provider":"provider-a","usage":{"input":500,"output":500,"cacheRead":0,"cacheWrite":0}}}`,
		`{"type":"custom","id":"c1","timestamp":"`+jsonlT3+`","customType":"note","data":{"text":"assistant usage 123"}}`,
		piAssistant("e2", "model-alpha", "provider-a", jsonlT4, 40, 10, 0, 0),
	)
	session, err := DecodePiJSONL([]byte(log))
	if err != nil {
		t.Fatalf("DecodePiJSONL: %v", err)
	}
	if session.Version != PiSessionVersion || session.SessionID != "session-pi-1" {
		t.Fatalf("header = %+v", session)
	}
	if len(session.Records) != 2 {
		t.Fatalf("records = %d, want 2: %+v", len(session.Records), session.Records)
	}
	first := session.Records[0]
	if first.ID != "e1" || first.Model != "model-alpha" || first.Provider != "provider-a" {
		t.Fatalf("first record = %+v", first)
	}
	if first.TimestampMS != jsonlTimeMS(t, jsonlT2) {
		t.Fatalf("first timestamp = %d", first.TimestampMS)
	}
	assertJSONLTokens(t, first.Accounting.Tokens, 135, 20, 30, 5)
	assertUnknownCostCharge(t, first.Accounting)
	assertJSONLTokens(t, session.Records[1].Accounting.Tokens, 40, 10, 0, 0)
	assertJSONLTokens(t, session.Accounting.Tokens, 175, 30, 30, 5)
	assertUnknownCostCharge(t, session.Accounting)
}

func TestDecodePiJSONLZeroUsageIsMeasured(t *testing.T) {
	log := jsonlDoc(piHeader("session-pi-zero"), piAssistant("e0", "model-alpha", "provider-a", jsonlT1, 0, 0, 0, 0))
	session, err := DecodePiJSONL([]byte(log))
	if err != nil {
		t.Fatalf("DecodePiJSONL: %v", err)
	}
	if len(session.Records) != 1 {
		t.Fatalf("records = %d", len(session.Records))
	}
	assertJSONLTokens(t, session.Accounting.Tokens, 0, 0, 0, 0)
}

func TestDecodePiJSONLDuplicateAndConflict(t *testing.T) {
	entry := piAssistant("e1", "model-alpha", "provider-a", jsonlT2, 10, 5, 2, 1)
	duplicateLog := jsonlDoc(piHeader("session-pi-dup"), entry, entry)
	session, err := DecodePiJSONL([]byte(duplicateLog))
	if err != nil {
		t.Fatalf("exact duplicate should be idempotent: %v", err)
	}
	if len(session.Records) != 1 {
		t.Fatalf("records = %d, want 1", len(session.Records))
	}
	assertJSONLTokens(t, session.Accounting.Tokens, 13, 5, 2, 1)

	conflictLog := jsonlDoc(
		piHeader("session-pi-dup"),
		entry,
		piAssistant("e1", "model-alpha", "provider-a", jsonlT2, 11, 5, 2, 1),
	)
	if _, err := DecodePiJSONL([]byte(conflictLog)); !errors.Is(err, ErrDuplicateConflict) || !errors.Is(err, ErrUntrusted) {
		t.Fatalf("conflicting duplicate error = %v", err)
	}
}

func TestDecodePiJSONLVersionAndMalformedRecords(t *testing.T) {
	cases := []struct {
		name string
		log  string
		want error
	}{
		{
			name: "unsupported version",
			log:  `{"type":"session","version":4,"id":"session-pi-bad","timestamp":"` + jsonlT0 + `"}` + "\n",
			want: ErrUntrusted,
		},
		{
			name: "missing header",
			log:  jsonlDoc(piAssistant("e1", "model-alpha", "provider-a", jsonlT1, 1, 1, 0, 0)),
			want: ErrUntrusted,
		},
		{
			name: "version is string",
			log:  `{"type":"session","version":"3","id":"session-pi-bad","timestamp":"` + jsonlT0 + `"}` + "\n",
			want: ErrMalformed,
		},
		{
			name: "duplicate header",
			log:  jsonlDoc(piHeader("session-pi-bad"), piHeader("session-pi-bad")),
			want: ErrUntrusted,
		},
		{
			name: "missing usage",
			log: jsonlDoc(
				piHeader("session-pi-bad"),
				`{"type":"message","id":"e1","timestamp":"`+jsonlT1+`","message":{"role":"assistant","model":"model-alpha","provider":"provider-a"}}`,
			),
			want: ErrIncomplete,
		},
		{
			name: "negative input",
			log:  jsonlDoc(piHeader("session-pi-bad"), piAssistant("e1", "model-alpha", "provider-a", jsonlT1, -1, 1, 0, 0)),
			want: ErrMalformed,
		},
		{
			name: "float input",
			log: jsonlDoc(
				piHeader("session-pi-bad"),
				`{"type":"message","id":"e1","timestamp":"`+jsonlT1+`","message":{"role":"assistant","model":"model-alpha","provider":"provider-a","usage":{"input":1.5,"output":1,"cacheRead":0,"cacheWrite":0}}}`,
			),
			want: ErrMalformed,
		},
		{
			name: "string input",
			log: jsonlDoc(
				piHeader("session-pi-bad"),
				`{"type":"message","id":"e1","timestamp":"`+jsonlT1+`","message":{"role":"assistant","model":"model-alpha","provider":"provider-a","usage":{"input":"10","output":1,"cacheRead":0,"cacheWrite":0}}}`,
			),
			want: ErrMalformed,
		},
		{
			name: "missing cacheRead",
			log: jsonlDoc(
				piHeader("session-pi-bad"),
				`{"type":"message","id":"e1","timestamp":"`+jsonlT1+`","message":{"role":"assistant","model":"model-alpha","provider":"provider-a","usage":{"input":10,"output":1,"cacheWrite":0}}}`,
			),
			want: ErrMalformed,
		},
		{
			name: "invalid timestamp",
			log:  jsonlDoc(piHeader("session-pi-bad"), piAssistant("e1", "model-alpha", "provider-a", "not-a-time", 1, 1, 0, 0)),
			want: ErrMalformed,
		},
		{
			name: "invalid json line",
			log:  jsonlDoc(piHeader("session-pi-bad"), `{"type":"message",`),
			want: ErrMalformed,
		},
		{
			name: "truncated final line",
			log:  strings.TrimSuffix(jsonlDoc(piHeader("session-pi-bad"), piAssistant("e1", "model-alpha", "provider-a", jsonlT1, 1, 1, 0, 0)), "\n") + "\n{\"type\":\"message\",\"id\":\"e2\"",
			want: ErrUntrusted,
		},
		{
			name: "overflow inclusive input",
			log:  jsonlDoc(piHeader("session-pi-bad"), piAssistant("e1", "model-alpha", "provider-a", jsonlT1, int64(^uint64(0)>>1), 1, 1, 0)),
			want: ErrOverflow,
		},
		{
			name: "aggregate overflow",
			log: jsonlDoc(
				piHeader("session-pi-bad"),
				piAssistant("e1", "model-alpha", "provider-a", jsonlT1, int64(^uint64(0)>>1), 0, 0, 0),
				piAssistant("e2", "model-alpha", "provider-a", jsonlT2, int64(^uint64(0)>>1), 0, 0, 0),
			),
			want: ErrOverflow,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodePiJSONL([]byte(tc.log))
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDecodePiJSONLRecordSizeBound(t *testing.T) {
	huge := strings.Repeat("x", MaxJSONLRecordBytes+1)
	log := jsonlDoc(piHeader("session-pi-big"), `{"type":"message","id":"e1","timestamp":"`+jsonlT1+`","message":{"role":"user","content":"`+huge+`"}}`)
	if _, err := DecodePiJSONL([]byte(log)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("oversized record error = %v", err)
	}
}

func TestDecodePiJSONLScopeBindingAndResumedTurns(t *testing.T) {
	oldEntry := piAssistant("e1", "model-alpha", "provider-a", jsonlT2, 10, 1, 0, 0)
	newEntry := piAssistant("e2", "model-alpha", "provider-a", jsonlT4, 20, 2, 3, 1)
	log := jsonlDoc(piHeader("session-pi-scope"), oldEntry, newEntry)
	session, err := DecodePiJSONL([]byte(log))
	if err != nil {
		t.Fatalf("DecodePiJSONL: %v", err)
	}
	secondOffset := jsonlOffset(t, log, `{"type":"message","id":"e2"`)
	scope := jsonlTestScope("session-pi-scope", "model-alpha", secondOffset, jsonlTimeMS(t, jsonlT4), jsonlTimeMS(t, jsonlT5))
	bound, err := session.Bind(scope)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if len(bound.Records) != 1 || bound.Records[0].ID != "e2" {
		t.Fatalf("bound records = %+v", bound.Records)
	}
	assertJSONLTokens(t, bound.Accounting.Tokens, 24, 2, 3, 1)

	allScope := jsonlTestScope("session-pi-scope", "model-alpha", 0, jsonlTimeMS(t, jsonlT2), jsonlTimeMS(t, jsonlT5))
	allBound, err := session.Bind(allScope)
	if err != nil {
		t.Fatalf("Bind all: %v", err)
	}
	assertJSONLTokens(t, allBound.Accounting.Tokens, 34, 3, 3, 1)

	emptyScope := jsonlTestScope("session-pi-scope", "model-alpha", int64(len(log)), jsonlTimeMS(t, jsonlT4), jsonlTimeMS(t, jsonlT5))
	emptyBound, err := session.Bind(emptyScope)
	if err != nil {
		t.Fatalf("Bind empty tail: %v", err)
	}
	if len(emptyBound.Records) != 0 || emptyBound.Accounting.Tokens.Known {
		t.Fatalf("empty tail should be unknown: %+v", emptyBound)
	}
	assertUnknownCostCharge(t, emptyBound.Accounting)

	badScopes := []struct {
		name  string
		scope Scope
		want  error
	}{
		{
			name:  "session mismatch",
			scope: jsonlTestScope("session-pi-other", "model-alpha", 0, jsonlTimeMS(t, jsonlT2), jsonlTimeMS(t, jsonlT5)),
			want:  ErrScope,
		},
		{
			name:  "model mismatch",
			scope: jsonlTestScope("session-pi-scope", "model-other", 0, jsonlTimeMS(t, jsonlT2), jsonlTimeMS(t, jsonlT5)),
			want:  ErrScope,
		},
		{
			name:  "start offset beyond log",
			scope: jsonlTestScope("session-pi-scope", "model-alpha", int64(len(log))+1, jsonlTimeMS(t, jsonlT4), jsonlTimeMS(t, jsonlT5)),
			want:  ErrUntrusted,
		},
		{
			name:  "start offset inside line",
			scope: jsonlTestScope("session-pi-scope", "model-alpha", secondOffset+3, jsonlTimeMS(t, jsonlT4), jsonlTimeMS(t, jsonlT5)),
			want:  ErrUntrusted,
		},
		{
			name:  "record before start time",
			scope: jsonlTestScope("session-pi-scope", "model-alpha", 0, jsonlTimeMS(t, jsonlT4), jsonlTimeMS(t, jsonlT5)),
			want:  ErrUntrusted,
		},
		{
			name:  "record after end time",
			scope: jsonlTestScope("session-pi-scope", "model-alpha", 0, jsonlTimeMS(t, jsonlT2), jsonlTimeMS(t, jsonlT3)),
			want:  ErrUntrusted,
		},
		{
			name:  "invalid scope",
			scope: Scope{},
			want:  ErrScope,
		},
	}
	for _, tc := range badScopes {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := session.Bind(tc.scope); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func codexMeta(id, sessionID, version, ts string) string {
	return `{"type":"session_meta","timestamp":"` + ts + `","payload":{"id":"` + id + `","session_id":"` + sessionID + `","cli_version":"` + version + `","timestamp":"` + ts + `"}}`
}

func codexTaskStarted(turnID, ts string) string {
	return `{"type":"event_msg","timestamp":"` + ts + `","payload":{"type":"task_started","turn_id":"` + turnID + `"}}`
}

func codexTaskComplete(turnID, ts string) string {
	return `{"type":"event_msg","timestamp":"` + ts + `","payload":{"type":"task_complete","turn_id":"` + turnID + `"}}`
}

func codexTurnContextLine(turnID, model, ts string) string {
	return `{"type":"turn_context","timestamp":"` + ts + `","payload":{"turn_id":"` + turnID + `","model":"` + model + `"}}`
}

func codexTokenCount(ts string, input, cached, output, cacheWrite int64) string {
	return `{"type":"event_msg","timestamp":"` + ts + `","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":` + jsonlInt(input) + `,"cached_input_tokens":` + jsonlInt(cached) + `,"output_tokens":` + jsonlInt(output) + `,"cache_write_input_tokens":` + jsonlInt(cacheWrite) + `,"total_tokens":999},"last_token_usage":{"input_tokens":1}}}}`
}

func TestDecodeCodexRolloutCumulativeTurns(t *testing.T) {
	log := jsonlDoc(
		codexMeta("rollout-1", "rollout-1", CodexCLIVersion, jsonlT0),
		codexTaskStarted("turn-1", jsonlT1),
		codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
		`{"type":"response_item","timestamp":"`+jsonlT1+`","payload":{"type":"message","content":"{\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"total_token_usage\":{\"input_tokens\":999}}}}"}}`,
		codexTokenCount(jsonlT2, 100, 20, 10, 0),
		`{"type":"token_usage_record","timestamp":"`+jsonlT2+`","payload":{"turn_id":"turn-1","model":"model-alpha","usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":10}}}`,
		codexTokenCount(jsonlT3, 100, 20, 10, 0),
		codexTokenCount(jsonlT4, 150, 40, 25, 0),
		codexTaskComplete("turn-1", jsonlT4),
		codexTaskStarted("turn-2", jsonlT5),
		codexTurnContextLine("turn-2", "model-alpha", jsonlT5),
		codexTokenCount(jsonlT6, 200, 50, 30, 0),
		codexTaskComplete("turn-2", jsonlT6),
	)
	rollout, err := DecodeCodexRollout([]byte(log))
	if err != nil {
		t.Fatalf("DecodeCodexRollout: %v", err)
	}
	if rollout.CLIVersion != CodexCLIVersion || rollout.SessionID != "rollout-1" {
		t.Fatalf("header = %+v", rollout)
	}
	if len(rollout.Records) != 2 {
		t.Fatalf("records = %d, want 2: %+v", len(rollout.Records), rollout.Records)
	}
	first, second := rollout.Records[0], rollout.Records[1]
	if first.ID != "turn-1" || first.TurnID != "turn-1" || first.Model != "model-alpha" || first.Provider != "codex" {
		t.Fatalf("first record = %+v", first)
	}
	assertJSONLTokens(t, first.Accounting.Tokens, 150, 25, 40, 0)
	assertUnknownCostCharge(t, first.Accounting)
	assertJSONLTokens(t, second.Accounting.Tokens, 50, 5, 10, 0)
	assertJSONLTokens(t, rollout.Accounting.Tokens, 200, 30, 50, 0)
	assertUnknownCostCharge(t, rollout.Accounting)
}

func TestDecodeCodexRolloutPinnedVersions(t *testing.T) {
	for _, version := range []string{CodexCLIVersion, CodexCLIVersionV178} {
		log := jsonlDoc(
			codexMeta("rollout-version", "rollout-version", version, jsonlT0),
			codexTaskStarted("turn-1", jsonlT1),
			codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
			codexTokenCount(jsonlT2, 12, 3, 4, 0),
			codexTaskComplete("turn-1", jsonlT2),
		)
		rollout, err := DecodeCodexRollout([]byte(log))
		if err != nil {
			t.Fatalf("version %s: %v", version, err)
		}
		if rollout.CLIVersion != version {
			t.Fatalf("CLIVersion = %q, want %q", rollout.CLIVersion, version)
		}
		assertJSONLTokens(t, rollout.Accounting.Tokens, 12, 4, 3, 0)
	}
}

func TestDecodeCodexRolloutRepeatedSnapshotsInterleavingAndZeroDelta(t *testing.T) {
	log := jsonlDoc(
		codexMeta("rollout-repeat", "rollout-repeat", CodexCLIVersion, jsonlT0),
		`{"type":"event_msg","timestamp":"`+jsonlT1+`","payload":{"type":"token_count","info":null,"rate_limits":{"limit_id":"codex"}}}`,
		codexTaskStarted("turn-1", jsonlT1),
		codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
		codexTokenCount(jsonlT2, 10, 2, 3, 0),
		codexTokenCount(jsonlT3, 10, 2, 3, 0),
		codexTokenCount(jsonlT3, 10, 2, 3, 0),
		codexTaskComplete("turn-1", jsonlT3),
		codexTaskStarted("turn-2", jsonlT4),
		codexTurnContextLine("turn-2", "model-alpha", jsonlT4),
		codexTokenCount(jsonlT5, 10, 2, 3, 0),
		codexTaskComplete("turn-2", jsonlT5),
	)
	rollout, err := DecodeCodexRollout([]byte(log))
	if err != nil {
		t.Fatalf("DecodeCodexRollout: %v", err)
	}
	if len(rollout.Records) != 2 {
		t.Fatalf("records = %d, want 2", len(rollout.Records))
	}
	assertJSONLTokens(t, rollout.Records[0].Accounting.Tokens, 10, 3, 2, 0)
	assertJSONLTokens(t, rollout.Records[1].Accounting.Tokens, 0, 0, 0, 0)
	assertJSONLTokens(t, rollout.Accounting.Tokens, 10, 3, 2, 0)
}

func TestDecodeCodexRolloutResetsAndNonmonotonicCounters(t *testing.T) {
	resetAcrossTurn := jsonlDoc(
		codexMeta("rollout-reset", "rollout-reset", CodexCLIVersion, jsonlT0),
		codexTaskStarted("turn-1", jsonlT1),
		codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
		codexTokenCount(jsonlT2, 100, 20, 10, 0),
		codexTaskComplete("turn-1", jsonlT2),
		codexTaskStarted("turn-2", jsonlT3),
		codexTurnContextLine("turn-2", "model-alpha", jsonlT3),
		codexTokenCount(jsonlT4, 50, 10, 5, 0),
		codexTokenCount(jsonlT5, 70, 15, 7, 0),
		codexTaskComplete("turn-2", jsonlT5),
	)
	rollout, err := DecodeCodexRollout([]byte(resetAcrossTurn))
	if err != nil {
		t.Fatalf("reset across bound turn should be accepted: %v", err)
	}
	if len(rollout.Records) != 2 {
		t.Fatalf("records = %d, want 2", len(rollout.Records))
	}
	assertJSONLTokens(t, rollout.Records[0].Accounting.Tokens, 100, 10, 20, 0)
	assertJSONLTokens(t, rollout.Records[1].Accounting.Tokens, 70, 7, 15, 0)
	assertJSONLTokens(t, rollout.Accounting.Tokens, 170, 17, 35, 0)

	nonmonotonicWithinTurn := jsonlDoc(
		codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
		codexTaskStarted("turn-1", jsonlT1),
		codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
		codexTokenCount(jsonlT2, 100, 20, 10, 0),
		codexTokenCount(jsonlT3, 90, 15, 8, 0),
	)
	if _, err := DecodeCodexRollout([]byte(nonmonotonicWithinTurn)); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("nonmonotonic within turn error = %v", err)
	}
}

func TestDecodeCodexRolloutBindingAndMalformedRecords(t *testing.T) {
	cases := []struct {
		name string
		log  string
		want error
	}{
		{
			name: "unsupported version",
			log:  jsonlDoc(codexMeta("rollout-bad", "rollout-bad", "9.9.9", jsonlT0)),
			want: ErrUntrusted,
		},
		{
			name: "missing header",
			log:  jsonlDoc(codexTaskStarted("turn-1", jsonlT1)),
			want: ErrUntrusted,
		},
		{
			name: "session meta after events",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTaskStarted("turn-1", jsonlT1),
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT1),
			),
			want: ErrUntrusted,
		},
		{
			name: "mixed session metadata",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT1),
				codexMeta("rollout-other", "rollout-other", CodexCLIVersion, jsonlT2),
			),
			want: ErrUntrusted,
		},
		{
			name: "token count without turn",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTokenCount(jsonlT1, 10, 2, 3, 0),
			),
			want: ErrUntrusted,
		},
		{
			name: "token count before model binding",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTaskStarted("turn-1", jsonlT1),
				codexTokenCount(jsonlT2, 10, 2, 3, 0),
			),
			want: ErrUntrusted,
		},
		{
			name: "turn context wrong turn",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTaskStarted("turn-1", jsonlT1),
				codexTurnContextLine("turn-other", "model-alpha", jsonlT1),
			),
			want: ErrUntrusted,
		},
		{
			name: "turn model changed within turn",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTaskStarted("turn-1", jsonlT1),
				codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
				codexTurnContextLine("turn-1", "model-beta", jsonlT2),
			),
			want: ErrUntrusted,
		},
		{
			name: "task complete wrong turn",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTaskStarted("turn-1", jsonlT1),
				codexTaskComplete("turn-other", jsonlT2),
			),
			want: ErrUntrusted,
		},
		{
			name: "negative input tokens",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTaskStarted("turn-1", jsonlT1),
				codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
				codexTokenCount(jsonlT2, -1, 0, 0, 0),
			),
			want: ErrMalformed,
		},
		{
			name: "cached exceeds input",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTaskStarted("turn-1", jsonlT1),
				codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
				codexTokenCount(jsonlT2, 10, 11, 0, 0),
			),
			want: ErrMalformed,
		},
		{
			name: "cache write plus cached exceeds input",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTaskStarted("turn-1", jsonlT1),
				codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
				codexTokenCount(jsonlT2, 10, 6, 0, 5),
			),
			want: ErrMalformed,
		},
		{
			name: "missing total token usage",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTaskStarted("turn-1", jsonlT1),
				codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
				`{"type":"event_msg","timestamp":"`+jsonlT2+`","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1}}}}`,
			),
			want: ErrMalformed,
		},
		{
			name: "float input tokens",
			log: jsonlDoc(
				codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0),
				codexTaskStarted("turn-1", jsonlT1),
				codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
				`{"type":"event_msg","timestamp":"`+jsonlT2+`","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1.5,"cached_input_tokens":0,"output_tokens":0}}}}`,
			),
			want: ErrMalformed,
		},
		{
			name: "truncated final line",
			log:  strings.TrimSuffix(jsonlDoc(codexMeta("rollout-bad", "rollout-bad", CodexCLIVersion, jsonlT0)), "\n") + "\n{\"type\":\"event_msg\"",
			want: ErrUntrusted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeCodexRollout([]byte(tc.log))
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDecodeCodexRolloutParentMetaAndDuplicateTurnConflict(t *testing.T) {
	parentMeta := codexMeta("rollout-parent", "rollout-parent", CodexCLIVersion, jsonlT0)
	childMeta := codexMeta("rollout-child", "rollout-parent", CodexCLIVersion, jsonlT1)
	log := jsonlDoc(
		childMeta,
		parentMeta,
		codexTaskStarted("turn-1", jsonlT2),
		codexTurnContextLine("turn-1", "model-alpha", jsonlT2),
		codexTokenCount(jsonlT3, 10, 2, 3, 0),
		codexTaskComplete("turn-1", jsonlT3),
	)
	rollout, err := DecodeCodexRollout([]byte(log))
	if err != nil {
		t.Fatalf("initial parent metadata should be accepted: %v", err)
	}
	if rollout.SessionID != "rollout-child" || len(rollout.Records) != 1 {
		t.Fatalf("rollout = %+v", rollout)
	}
	assertJSONLTokens(t, rollout.Accounting.Tokens, 10, 3, 2, 0)

	conflict := jsonlDoc(
		codexMeta("rollout-conflict", "rollout-conflict", CodexCLIVersion, jsonlT0),
		codexTaskStarted("turn-1", jsonlT1),
		codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
		codexTokenCount(jsonlT2, 10, 2, 3, 0),
		codexTaskComplete("turn-1", jsonlT2),
		codexTaskStarted("turn-1", jsonlT3),
		codexTurnContextLine("turn-1", "model-alpha", jsonlT3),
		codexTokenCount(jsonlT4, 20, 4, 5, 0),
		codexTaskComplete("turn-1", jsonlT4),
	)
	if _, err := DecodeCodexRollout([]byte(conflict)); !errors.Is(err, ErrDuplicateConflict) || !errors.Is(err, ErrUntrusted) {
		t.Fatalf("duplicate turn conflict error = %v", err)
	}
}

func TestDecodeCodexRolloutScopeBindingAndResumedTurn(t *testing.T) {
	log := jsonlDoc(
		codexMeta("rollout-scope", "rollout-scope", CodexCLIVersion, jsonlT0),
		codexTaskStarted("turn-1", jsonlT1),
		codexTurnContextLine("turn-1", "model-alpha", jsonlT1),
		codexTokenCount(jsonlT2, 100, 20, 10, 0),
		codexTaskComplete("turn-1", jsonlT2),
		codexTaskStarted("turn-2", jsonlT3),
		codexTurnContextLine("turn-2", "model-alpha", jsonlT3),
		codexTokenCount(jsonlT4, 150, 30, 15, 0),
		codexTaskComplete("turn-2", jsonlT4),
	)
	rollout, err := DecodeCodexRollout([]byte(log))
	if err != nil {
		t.Fatalf("DecodeCodexRollout: %v", err)
	}
	turn2Offset := jsonlOffset(t, log, `{"type":"event_msg","timestamp":"`+jsonlT3+`","payload":{"type":"task_started","turn_id":"turn-2"`)
	scope := jsonlTestScope("rollout-scope", "model-alpha", turn2Offset, jsonlTimeMS(t, jsonlT3), jsonlTimeMS(t, jsonlT5))
	bound, err := rollout.Bind(scope)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if len(bound.Records) != 1 || bound.Records[0].ID != "turn-2" {
		t.Fatalf("bound records = %+v", bound.Records)
	}
	assertJSONLTokens(t, bound.Accounting.Tokens, 50, 5, 10, 0)

	allScope := jsonlTestScope("rollout-scope", "model-alpha", 0, jsonlTimeMS(t, jsonlT1), jsonlTimeMS(t, jsonlT5))
	allBound, err := rollout.Bind(allScope)
	if err != nil {
		t.Fatalf("Bind all: %v", err)
	}
	assertJSONLTokens(t, allBound.Accounting.Tokens, 150, 15, 30, 0)

	if _, err := rollout.Bind(jsonlTestScope("rollout-other", "model-alpha", 0, jsonlTimeMS(t, jsonlT1), jsonlTimeMS(t, jsonlT5))); !errors.Is(err, ErrScope) {
		t.Fatalf("session mismatch error = %v", err)
	}
	if _, err := rollout.Bind(jsonlTestScope("rollout-scope", "model-other", 0, jsonlTimeMS(t, jsonlT1), jsonlTimeMS(t, jsonlT5))); !errors.Is(err, ErrScope) {
		t.Fatalf("model mismatch error = %v", err)
	}
	if _, err := rollout.Bind(jsonlTestScope("rollout-scope", "model-alpha", turn2Offset+1, jsonlTimeMS(t, jsonlT3), jsonlTimeMS(t, jsonlT5))); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("misaligned offset error = %v", err)
	}
	if _, err := rollout.Bind(jsonlTestScope("rollout-scope", "model-alpha", 0, jsonlTimeMS(t, jsonlT1), jsonlTimeMS(t, jsonlT2))); !errors.Is(err, ErrUntrusted) {
		t.Fatalf("end window error = %v", err)
	}
}
