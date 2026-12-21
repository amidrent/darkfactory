package usage

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// CodexCLIVersion and CodexCLIVersionV178 pin the native Codex rollout schema
// versions accepted by the decoder. Rollback removes a version from
// supportedCodexCLIVersions instead of substituting transcript totals.
const (
	CodexCLIVersion     = "0.177.3"
	CodexCLIVersionV178 = "0.178.0"
)

var supportedCodexCLIVersions = map[string]struct{}{
	CodexCLIVersion:     {},
	CodexCLIVersionV178: {},
}

// CodexRollout is a decoded native Codex rollout JSONL file.
type CodexRollout struct {
	CLIVersion string
	SessionID  string
	Records    []JSONLRecord
	Accounting Accounting

	lineStarts []int64
	dataLen    int64
}

type codexEnvelope struct {
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Timestamp string          `json:"timestamp"`
}

type codexSessionMeta struct {
	ID         string `json:"id"`
	SessionID  string `json:"session_id"`
	CLIVersion string `json:"cli_version"`
	Timestamp  string `json:"timestamp"`
}

type codexEventMsg struct {
	Type   string          `json:"type"`
	TurnID string          `json:"turn_id"`
	Info   json.RawMessage `json:"info"`
}

type codexTokenInfo struct {
	TotalTokenUsage json.RawMessage `json:"total_token_usage"`
}

type codexTokenUsage struct {
	InputTokens           json.RawMessage `json:"input_tokens"`
	CachedInputTokens     json.RawMessage `json:"cached_input_tokens"`
	OutputTokens          json.RawMessage `json:"output_tokens"`
	CacheWriteInputTokens json.RawMessage `json:"cache_write_input_tokens"`
}

type codexTurnContext struct {
	TurnID string `json:"turn_id"`
	Model  string `json:"model"`
}

type codexCounters struct {
	input      int64
	cached     int64
	output     int64
	cacheWrite int64
}

type codexTurnEvidence struct {
	Model             string
	Baseline          codexCounters
	Final             codexCounters
	StartMS           int64
	ContextMS         int64
	FirstSnapshotMS   int64
	LastSnapshotMS    int64
	CompleteMS        int64
	Completion        string
	CacheWritePresent bool
	SnapshotDigest    [sha256.Size]byte
}

func (c codexCounters) less(other codexCounters) bool {
	return c.input < other.input ||
		c.cached < other.cached ||
		c.output < other.output ||
		c.cacheWrite < other.cacheWrite
}

func subtractCodexCounters(current, baseline codexCounters) (codexCounters, error) {
	if current.less(baseline) {
		return codexCounters{}, untrustedf("nonmonotonic codex cumulative counters")
	}
	return codexCounters{
		input:      current.input - baseline.input,
		cached:     current.cached - baseline.cached,
		output:     current.output - baseline.output,
		cacheWrite: current.cacheWrite - baseline.cacheWrite,
	}, nil
}

func parseCodexTokenUsage(usage codexTokenUsage) (codexCounters, bool, error) {
	input, err := parseStrictInt(usage.InputTokens, "codex total_token_usage.input_tokens")
	if err != nil {
		return codexCounters{}, false, err
	}
	if err := checkedNonNegative(input, "codex total_token_usage.input_tokens"); err != nil {
		return codexCounters{}, false, err
	}
	cached, err := parseStrictInt(usage.CachedInputTokens, "codex total_token_usage.cached_input_tokens")
	if err != nil {
		return codexCounters{}, false, err
	}
	if err := checkedNonNegative(cached, "codex total_token_usage.cached_input_tokens"); err != nil {
		return codexCounters{}, false, err
	}
	output, err := parseStrictInt(usage.OutputTokens, "codex total_token_usage.output_tokens")
	if err != nil {
		return codexCounters{}, false, err
	}
	if err := checkedNonNegative(output, "codex total_token_usage.output_tokens"); err != nil {
		return codexCounters{}, false, err
	}
	cacheWrite, present, err := parseOptionalStrictInt(usage.CacheWriteInputTokens, "codex total_token_usage.cache_write_input_tokens")
	if err != nil {
		return codexCounters{}, false, err
	}
	if present {
		if err := checkedNonNegative(cacheWrite, "codex total_token_usage.cache_write_input_tokens"); err != nil {
			return codexCounters{}, false, err
		}
	}
	if cached > input {
		return codexCounters{}, false, malformedf("codex cached_input_tokens exceeds input_tokens")
	}
	if cacheWrite > input-cached {
		return codexCounters{}, false, malformedf("codex cache writes plus cached input exceed input_tokens")
	}
	return codexCounters{input: input, cached: cached, output: output, cacheWrite: cacheWrite}, present, nil
}

// DecodeCodexRollout decodes one complete native Codex rollout JSONL file. It
// binds cumulative `event_msg`/`token_count` snapshots to the rollout session
// and active turn, subtracts each turn's pre-turn cumulative baseline, ignores
// repeated snapshots and deliberately ignores `token_usage_record` duplicates
// and transcript content.
func DecodeCodexRollout(data []byte) (CodexRollout, error) {
	lines, lineStarts, err := scanJSONLLines(data)
	if err != nil {
		return CodexRollout{}, err
	}
	if len(lines) == 0 {
		return CodexRollout{}, untrustedf("missing codex session_meta header")
	}

	var rollout CodexRollout
	rollout.Accounting = UnknownAccounting()
	rollout.lineStarts = lineStarts
	rollout.dataLen = int64(len(data))

	var (
		firstMetaMS         int64
		firstMetaSessionRef string
		parentMetaSeen      bool
		sawNonMeta          bool

		activeTurn                   string
		activeModel                  string
		activeStartOffset            int64
		activeEndOffset              int64
		activeStartMS                int64
		activeMinMS                  int64
		activeMaxMS                  int64
		activeContextMS              int64
		activeCompleteMS             int64
		activeFirstSnapshotMS        int64
		activeHasSnapshot            bool
		activeBaseline               codexCounters
		activeLast                   codexCounters
		activeLastMS                 int64
		activeFinalCacheWritePresent bool
		activeCompletion             string

		lastTotal     codexCounters
		hasLastTotal  bool
		hasCacheWrite bool

		activeSnapshots = sha256.New()
		completedTurns  = make(map[string]codexTurnEvidence)
	)
	seen := make(map[string]JSONLRecord)

	addRecord := func(record JSONLRecord) error {
		if existing, ok := seen[record.ID]; ok {
			if sameDecodedRecord(existing, record) {
				return nil
			}
			return fmt.Errorf("%w: conflicting codex turn %q", ErrDuplicateConflict, record.ID)
		}
		seen[record.ID] = record
		rollout.Records = append(rollout.Records, record)
		return nil
	}

	resetActive := func() {
		activeTurn = ""
		activeModel = ""
		activeStartOffset = 0
		activeEndOffset = 0
		activeStartMS = 0
		activeMinMS = 0
		activeMaxMS = 0
		activeContextMS = 0
		activeCompleteMS = 0
		activeFirstSnapshotMS = 0
		activeHasSnapshot = false
		activeBaseline = codexCounters{}
		activeLast = codexCounters{}
		activeLastMS = 0
		activeFinalCacheWritePresent = false
		activeCompletion = ""
		activeSnapshots.Reset()
	}

	closeTurn := func() error {
		if activeTurn == "" {
			return nil
		}
		previous, isReplay := completedTurns[activeTurn]
		if !activeHasSnapshot {
			if isReplay {
				return fmt.Errorf("%w: conflicting codex turn %q", ErrDuplicateConflict, activeTurn)
			}
			resetActive()
			return nil
		}
		if activeModel == "" {
			return untrustedf("codex usage turn %q lacks bound turn model", activeTurn)
		}
		delta, err := subtractCodexCounters(activeLast, activeBaseline)
		if err != nil {
			return err
		}
		evidence := codexTurnEvidence{
			Model:             activeModel,
			Baseline:          activeBaseline,
			Final:             activeLast,
			StartMS:           activeStartMS,
			ContextMS:         activeContextMS,
			FirstSnapshotMS:   activeFirstSnapshotMS,
			LastSnapshotMS:    activeLastMS,
			CompleteMS:        activeCompleteMS,
			Completion:        activeCompletion,
			CacheWritePresent: activeFinalCacheWritePresent,
			SnapshotDigest:    [sha256.Size]byte(activeSnapshots.Sum(nil)),
		}
		if isReplay {
			if previous == evidence {
				resetActive()
				return nil
			}
			return fmt.Errorf("%w: conflicting codex turn %q", ErrDuplicateConflict, activeTurn)
		}
		tokens := Tokens{
			Known:      true,
			In:         delta.input,
			Out:        delta.output,
			CacheKnown: true,
			Cached:     delta.cached,
			CacheWrite: delta.cacheWrite,
		}
		if err := tokens.Validate(); err != nil {
			return err
		}
		accounting := Accounting{
			Tokens: tokens,
			Cost:   Cost{Source: SourceUnknown},
			Charge: Charge{},
		}
		if err := accounting.Validate(); err != nil {
			return err
		}
		record := JSONLRecord{
			ID:          activeTurn,
			TurnID:      activeTurn,
			Model:       activeModel,
			Provider:    "codex",
			TimestampMS: activeLastMS,
			StartMS:     activeMinMS,
			EndMS:       activeMaxMS,
			StartOffset: activeStartOffset,
			EndOffset:   activeEndOffset,
			Accounting:  accounting,
		}
		if err := addRecord(record); err != nil {
			return err
		}
		completedTurns[activeTurn] = evidence
		resetActive()
		return nil
	}

	for i, line := range lines {
		var env codexEnvelope
		if err := decodeJSONLRecord(line, &env); err != nil {
			return CodexRollout{}, err
		}
		if env.Type == "" {
			return CodexRollout{}, malformedf("missing codex record type on line %d", line.number)
		}
		if i == 0 {
			if env.Type != "session_meta" {
				return CodexRollout{}, untrustedf("missing codex session_meta header")
			}
		}
		switch env.Type {
		case "session_meta":
			if sawNonMeta {
				return CodexRollout{}, untrustedf("overlapping codex session_meta on line %d", line.number)
			}
			if len(bytes.TrimSpace(env.Payload)) == 0 || string(bytes.TrimSpace(env.Payload)) == "null" {
				return CodexRollout{}, malformedf("codex session_meta on line %d lacks payload", line.number)
			}
			if err := validateJSONObjectKeys(env.Payload, "codex session_meta payload"); err != nil {
				return CodexRollout{}, fmt.Errorf("%w (line %d)", err, line.number)
			}
			var meta codexSessionMeta
			if err := json.Unmarshal(env.Payload, &meta); err != nil {
				return CodexRollout{}, malformedf("invalid codex session_meta on line %d", line.number)
			}
			if err := validateIdentifier("codex session id", meta.ID, maxIdentifierLen); err != nil {
				return CodexRollout{}, err
			}
			if meta.SessionID != "" {
				if err := validateIdentifier("codex session_id", meta.SessionID, maxIdentifierLen); err != nil {
					return CodexRollout{}, err
				}
			}
			if _, ok := supportedCodexCLIVersions[meta.CLIVersion]; !ok {
				return CodexRollout{}, untrustedf("unsupported codex cli version %q", meta.CLIVersion)
			}
			metaMS, err := parseTimestampMS("codex session_meta", meta.Timestamp)
			if err != nil {
				return CodexRollout{}, err
			}
			if rollout.SessionID == "" {
				rollout.SessionID = meta.ID
				rollout.CLIVersion = meta.CLIVersion
				firstMetaMS = metaMS
				firstMetaSessionRef = meta.SessionID
			} else {
				if meta.CLIVersion != rollout.CLIVersion {
					return CodexRollout{}, untrustedf("mixed codex cli versions on line %d", line.number)
				}
				// A forked subagent rollout may carry its parent's metadata
				// immediately after the rollout header, but only when line 0
				// explicitly names that parent session and the parent record is
				// strictly older. Any unrelated, equal-time or repeated
				// session_meta is a mixed/overlapping session.
				if parentMetaSeen || firstMetaSessionRef == "" ||
					meta.ID != firstMetaSessionRef || meta.ID == rollout.SessionID ||
					metaMS >= firstMetaMS {
					return CodexRollout{}, untrustedf("unrelated, equal-time or ambiguous codex session_meta on line %d", line.number)
				}
				parentMetaSeen = true
			}
		case "event_msg":
			sawNonMeta = true
			if len(bytes.TrimSpace(env.Payload)) == 0 || string(bytes.TrimSpace(env.Payload)) == "null" {
				return CodexRollout{}, malformedf("codex event_msg on line %d lacks payload", line.number)
			}
			if err := validateJSONObjectKeys(env.Payload, "codex event_msg payload"); err != nil {
				return CodexRollout{}, fmt.Errorf("%w (line %d)", err, line.number)
			}
			var event codexEventMsg
			if err := json.Unmarshal(env.Payload, &event); err != nil {
				return CodexRollout{}, malformedf("invalid codex event_msg on line %d", line.number)
			}
			switch event.Type {
			case "task_started":
				if err := validateIdentifier("codex turn id", event.TurnID, maxIdentifierLen); err != nil {
					return CodexRollout{}, err
				}
				tsMS, err := parseTimestampMS("codex task_started", env.Timestamp)
				if err != nil {
					return CodexRollout{}, err
				}
				if activeTurn != "" {
					return CodexRollout{}, untrustedf("overlapping codex task_started for turn %q while turn %q is active", event.TurnID, activeTurn)
				}
				activeTurn = event.TurnID
				activeModel = ""
				activeStartOffset = line.start
				activeEndOffset = line.end
				activeStartMS = tsMS
				activeMinMS = tsMS
				activeMaxMS = tsMS
				activeContextMS = 0
				activeCompleteMS = 0
				activeFirstSnapshotMS = 0
				activeHasSnapshot = false
				activeFinalCacheWritePresent = false
				activeCompletion = ""
				if previous, ok := completedTurns[event.TurnID]; ok {
					activeBaseline = previous.Baseline
				} else if hasLastTotal {
					activeBaseline = lastTotal
				} else {
					activeBaseline = codexCounters{}
				}
			case "task_complete", "turn_aborted":
				if err := validateIdentifier("codex turn id", event.TurnID, maxIdentifierLen); err != nil {
					return CodexRollout{}, err
				}
				if activeTurn == "" || event.TurnID != activeTurn {
					return CodexRollout{}, untrustedf("codex %s does not match active turn", event.Type)
				}
				tsMS, err := parseTimestampMS("codex "+event.Type, env.Timestamp)
				if err != nil {
					return CodexRollout{}, err
				}
				activeCompleteMS = tsMS
				activeCompletion = event.Type
				if tsMS < activeMinMS {
					activeMinMS = tsMS
				}
				if tsMS > activeMaxMS {
					activeMaxMS = tsMS
				}
				activeEndOffset = line.end
				if err := closeTurn(); err != nil {
					return CodexRollout{}, err
				}
			case "token_count":
				if event.TurnID != "" {
					if activeTurn == "" || event.TurnID != activeTurn {
						return CodexRollout{}, untrustedf("codex token_count turn does not match active turn")
					}
				}
				infoRaw := bytes.TrimSpace(event.Info)
				if len(infoRaw) == 0 || string(infoRaw) == "null" {
					// Rate-limit-only token_count events carry no usage snapshot.
					continue
				}
				if activeTurn == "" {
					return CodexRollout{}, untrustedf("codex token_count without a bound turn")
				}
				if activeModel == "" {
					return CodexRollout{}, untrustedf("codex token_count before turn model binding")
				}
				tsMS, err := parseTimestampMS("codex token_count", env.Timestamp)
				if err != nil {
					return CodexRollout{}, err
				}
				if err := validateJSONObjectKeys(infoRaw, "codex token_count info"); err != nil {
					return CodexRollout{}, fmt.Errorf("%w (line %d)", err, line.number)
				}
				var info codexTokenInfo
				if err := json.Unmarshal(infoRaw, &info); err != nil {
					return CodexRollout{}, malformedf("invalid codex token_count info on line %d", line.number)
				}
				totalRaw := bytes.TrimSpace(info.TotalTokenUsage)
				if len(totalRaw) == 0 || string(totalRaw) == "null" {
					return CodexRollout{}, malformedf("codex token_count on line %d lacks total_token_usage", line.number)
				}
				if err := validateJSONObjectKeys(totalRaw, "codex total_token_usage"); err != nil {
					return CodexRollout{}, fmt.Errorf("%w (line %d)", err, line.number)
				}
				var usage codexTokenUsage
				if err := json.Unmarshal(totalRaw, &usage); err != nil {
					return CodexRollout{}, malformedf("invalid codex total_token_usage on line %d", line.number)
				}
				current, cacheWritePresent, err := parseCodexTokenUsage(usage)
				if err != nil {
					return CodexRollout{}, err
				}
				_, replayCandidate := completedTurns[activeTurn]
				// closeTurn compares replay presence with the original turn, not later turns.
				if !replayCandidate && hasCacheWrite && !cacheWritePresent {
					return CodexRollout{}, untrustedf("codex cache_write_input_tokens omitted after being present")
				}
				if !activeHasSnapshot {
					// A rollout segment retains one monotonic cumulative baseline.
					// Any decrease in any counter is rejected; a reset requires a
					// distinct bound rollout segment. A replay candidate is
					// validated only against the completed turn's original
					// baseline so later turns advancing lastTotal cannot turn an
					// exact replay into a false nonmonotonic rejection.
					if !replayCandidate && hasLastTotal && current.less(lastTotal) {
						return CodexRollout{}, untrustedf("nonmonotonic codex cumulative counters")
					}
					if current.less(activeBaseline) {
						return CodexRollout{}, untrustedf("nonmonotonic codex cumulative counters")
					}
					activeHasSnapshot = true
					activeFirstSnapshotMS = tsMS
				} else if current.less(activeLast) {
					return CodexRollout{}, untrustedf("nonmonotonic codex cumulative counters")
				}
				fmt.Fprintf(activeSnapshots, "%d:%d:%d:%d:%d:%t\n", tsMS, current.input, current.cached, current.output, current.cacheWrite, cacheWritePresent)
				activeFinalCacheWritePresent = cacheWritePresent
				activeLast = current
				activeLastMS = tsMS
				activeEndOffset = line.end
				if tsMS < activeMinMS {
					activeMinMS = tsMS
				}
				if tsMS > activeMaxMS {
					activeMaxMS = tsMS
				}
				if !replayCandidate {
					hasCacheWrite = cacheWritePresent
					lastTotal = current
					hasLastTotal = true
				}
			}
		case "turn_context":
			sawNonMeta = true
			if len(bytes.TrimSpace(env.Payload)) == 0 || string(bytes.TrimSpace(env.Payload)) == "null" {
				return CodexRollout{}, malformedf("codex turn_context on line %d lacks payload", line.number)
			}
			if err := validateJSONObjectKeys(env.Payload, "codex turn_context payload"); err != nil {
				return CodexRollout{}, fmt.Errorf("%w (line %d)", err, line.number)
			}
			var ctx codexTurnContext
			if err := json.Unmarshal(env.Payload, &ctx); err != nil {
				return CodexRollout{}, malformedf("invalid codex turn_context on line %d", line.number)
			}
			if err := validateIdentifier("codex turn id", ctx.TurnID, maxIdentifierLen); err != nil {
				return CodexRollout{}, err
			}
			if err := validateIdentifier("codex model", ctx.Model, maxIdentifierLen); err != nil {
				return CodexRollout{}, err
			}
			if activeTurn == "" || ctx.TurnID != activeTurn {
				return CodexRollout{}, untrustedf("codex turn_context does not match active turn")
			}
			if activeModel != "" && activeModel != ctx.Model {
				return CodexRollout{}, untrustedf("codex turn model changed within one turn")
			}
			tsMS, err := parseTimestampMS("codex turn_context", env.Timestamp)
			if err != nil {
				return CodexRollout{}, err
			}
			activeModel = ctx.Model
			activeContextMS = tsMS
			if tsMS < activeMinMS {
				activeMinMS = tsMS
			}
			if tsMS > activeMaxMS {
				activeMaxMS = tsMS
			}
		default:
			// response_item, token_usage_record, world_state and other records
			// are not usage sources and never contribute counters.
			sawNonMeta = true
		}
	}

	if err := closeTurn(); err != nil {
		return CodexRollout{}, err
	}
	if rollout.SessionID == "" {
		return CodexRollout{}, untrustedf("missing codex session_meta header")
	}
	accounting, err := aggregateJSONLRecords(rollout.Records)
	if err != nil {
		return CodexRollout{}, err
	}
	rollout.Accounting = accounting
	return rollout, nil
}

// Bind attributes decoded Codex turn records to one pinned host launch scope.
// Turns before StartOffset belong to earlier launches and are excluded, while
// their cumulative totals still establish the pre-turn baseline.
func (r CodexRollout) Bind(scope Scope) (ScopedJSONL, error) {
	return bindJSONLRecords(r.Records, scope, "codex", r.SessionID, r.lineStarts, r.dataLen)
}
