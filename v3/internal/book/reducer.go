package book

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"

	"df3/internal/usage"
)

// Keep the legacy event bytes (including omitempty, nil slices and sorted map
// keys), but never let the encoder replace invalid UTF-8 in a fact or its ID.
func marshalPatch(patch State) ([]byte, error) {
	return jsonv2.Marshal(patch, json.DefaultOptionsV1(), jsontext.AllowInvalidUTF8(false))
}

// Read just the identity of each member, not another copy of every payload.
// Older facts can rely on the map key alone; an explicit conflicting ID is
// ambiguous (transitions and notifications would otherwise use different IDs).
type factMaps map[string]map[string]*struct{ ID string }

// rawTrackPatch keeps per-member presence so terminal TrackRun payloads can
// distinguish an omitted "Exit" member from an explicit "Exit": null.
type rawTrackPatch struct {
	TrackRuns map[string]map[string]jsontext.Value
}

var patchNames = jsonv2.JoinOptions(jsonv2.MatchCaseInsensitiveNames(true), json.MatchCaseSensitiveDelimiter(true))

// A patch is an object of fact maps, not a serialized projection. In particular
// History cannot be supplied by a writer, and null must not erase a map or
// silently turn a fact into a zero value. Keep the original map names for the
// legacy scrubber. The typed pass accepts legacy case variants but rejects
// unknown fields and duplicate names (including aliases of the same field).
func decodePatch(p []byte) (factMaps, State, error) {
	var raw factMaps
	if err := jsonv2.Unmarshal(p, &raw, patchNames); err != nil {
		return nil, State{}, ErrDenied
	}
	count := 0
	for _, facts := range raw {
		if facts == nil {
			return nil, State{}, ErrDenied
		}
		for id, fact := range facts {
			if fact == nil || fact.ID != "" && fact.ID != id {
				return nil, State{}, ErrDenied
			}
			count++
		}
	}
	if count == 0 {
		return nil, State{}, ErrDenied
	}
	var patch State
	if err := jsonv2.Unmarshal(p, &patch, patchNames, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, State{}, ErrDenied
	}
	// This new, single-member fact has no legacy spelling or nullable fields.
	if patch.Milestones != nil {
		canonical, err := marshalPatch(patch)
		if err != nil || len(raw) != 1 || len(patch.Milestones) != 1 || !bytes.Equal(canonical, p) {
			return nil, State{}, ErrDenied
		}
	}
	if len(patch.TrackRuns) > 0 {
		var rawTracks rawTrackPatch
		if err := jsonv2.Unmarshal(p, &rawTracks, patchNames); err != nil {
			return nil, State{}, ErrDenied
		}
		for id, r := range patch.TrackRuns {
			if !r.Terminal() {
				continue
			}
			members, ok := rawTracks.TrackRuns[id]
			if !ok {
				return nil, State{}, ErrDenied
			}
			present := false
			for name := range members {
				if strings.EqualFold(name, "Exit") {
					present = true
					break
				}
			}
			if !present {
				return nil, State{}, ErrDenied
			}
		}
	}
	return raw, patch, nil
}

type reductionMode bool

const (
	reduceReplay reductionMode = false
	reduceWrite  reductionMode = true
)

// reduceEvent consumes exactly one serialized transaction on a privately owned
// prefix. Callers discard the working state on error and publish only after the
// whole replay or SQL commit succeeds. No callback state is an input here.
func reduceEvent(s *State, seq int, m Mark, typ string, p []byte, mode reductionMode) error {
	raw, patch, err := decodePatch(p)
	if err != nil {
		return err
	}
	return reduceDecoded(s, seq, m, typ, raw, patch, mode)
}

// The offline splitter needs the same decoded transaction and its predecessor.
func reduceDecoded(s *State, seq int, m Mark, typ string, raw factMaps, patch State, mode reductionMode) error {
	if seq <= 0 || seq != s.Seq+1 || m.At <= s.Last {
		return errors.New("broken book chain")
	}
	if len(patch.MigrationReceipts) != 0 || typ == "book.MigrationReceipt" || m.Kind == "migration_receipt" {
		r, ok := patch.MigrationReceipts[m.ID]
		if !ok || len(raw) != 1 || typ != "book.MigrationReceipt" || m.Kind != "migration_receipt" || r.AtMs != m.At || r.KeptRows != s.Seq {
			return ErrDenied
		}
	}
	if len(patch.Milestones) != 0 || typ == "book.Milestone" || m.Kind == "milestone" {
		seal, ok := patch.Milestones[m.ID]
		if !ok || len(raw) != 1 || typ != "book.Milestone" || m.Kind != "milestone" || seal.AtMS != m.At {
			return ErrDenied
		}
		// Reconstruct the signed commitment to the entire predecessor, including
		// the chain head. Never take a callback's working state as evidence.
		if !seal.bindsProjection(*s) {
			return ErrDenied
		}
	}
	// A stage and its observation must be separate committed events. Never
	// let another Put hide the identity or timestamp of a journal record.
	if len(patch.ReleaseSteps) != 0 || typ == "book.ReleaseStep" {
		step, ok := patch.ReleaseSteps[m.ID]
		if !ok || len(raw) != 1 || typ != "book.ReleaseStep" || step.At != m.At {
			return ErrDenied
		}
	}
	validReview := validateSpecReview
	if mode == reduceWrite {
		if overwritesFinalFact(*s, patch) {
			return ErrDenied
		}
		validReview = func(s State, sr SpecReview) bool {
			return validateSpecReviewWrite(s, sr, m.At)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(patch.Tasks)) {
		if status := patch.Tasks[id].Status; status != s.Tasks[id].Status {
			s.Changes = append(s.Changes, Transition{id, status, m.At})
		}
	}
	if err := applyPatchWithReviewValidator(s, patch, m.At, validReview); err != nil {
		return err
	}

	// The first mark and all semantic marks survive. A transient tail is
	// replaced by the next mark, even across a cached prefix boundary.
	if s.transient && len(s.History) > 1 {
		s.History = s.History[:len(s.History)-1]
	}
	s.transient = transientEvent(typ, m.Kind, raw)
	s.History = append(s.History, m)
	s.Seq, s.Last = seq, m.At
	// Every prefix must match incremental application, independent of where
	// reads happened to stop. Trim only after applying the entire transaction.
	trim(*s, m.At)
	return nil
}

func transientEvent(typ, kind string, raw factMaps) bool {
	// The event header describes only the last Put, never the entire patch.
	if len(raw) != 1 || (raw["Samples"] == nil && raw["Queues"] == nil && raw["Signals"] == nil && raw["Leases"] == nil) {
		return false
	}
	return typ == "book.Sample" || typ == "book.Queue" && kind == "dispatch" ||
		kind == "heartbeat" || kind == "cursor" || kind == "delivery"
}

// Recheck Put's write-only fences against the actual predecessor. Deleting a
// map entry in the callback must not allow it to rewrite a finalized fact.
func overwritesFinalFact(s, patch State) bool {
	for id := range patch.Words {
		if s.Words[id].ID != "" {
			return true
		}
	}
	for id := range patch.Proofs {
		if s.Proofs[id].ID != "" {
			return true
		}
	}
	for id := range patch.Checks {
		if s.Checks[id].ID != "" {
			return true
		}
	}
	for id := range patch.Runs {
		if s.Runs[id].End != 0 {
			return true
		}
	}
	for id := range patch.TrackRuns {
		if old := s.TrackRuns[id]; old.ID != "" && old.Terminal() {
			return true
		}
	}
	return false
}

func mergeFacts[T any](dst *map[string]T, facts map[string]T, clone func(T) T) {
	for _, id := range slices.Sorted(maps.Keys(facts)) {
		v := facts[id]
		if clone != nil {
			v = clone(v)
		}
		put(dst, id, v)
	}
}

// The notification index shares map validation and application, but maintains
// its own cursor and does not need the scrubber or transition slices.
func applyPatch(s *State, patch State) error {
	return applyPatchWithReviewValidator(s, patch, 0, validateSpecReview)
}

func (r Run) hasUsageDetails() bool {
	return r.CacheKnown || r.CachedTokens != 0 || r.ChargeKnown || r.ChargeMicro != 0 ||
		r.UsageSource != "" || r.RateVersion != "" || r.TariffDigest != ""
}

// ValidUsage checks the shape of a measurement, not its origin or spend authority.
// Legacy facts can contain unflagged counters and costs without provenance. Never
// infer flags, charge or source for them on replay.
func (r Run) ValidUsage() bool {
	if !r.hasUsageDetails() {
		return r.TokensIn >= 0 && r.TokensOut >= 0 && r.CostMicro >= 0
	}
	source := usage.Source(r.UsageSource)
	if source == "" {
		source = usage.SourceUnknown
	}
	a := usage.Accounting{
		Tokens: usage.Tokens{Known: r.TokensKnown, In: int64(r.TokensIn), Out: int64(r.TokensOut),
			CacheKnown: r.CacheKnown, Cached: int64(r.CachedTokens)},
		Cost: usage.Cost{Known: r.CostKnown, Micro: int64(r.CostMicro), Source: source,
			RateVersion: r.RateVersion, TariffDigest: r.TariffDigest},
		Charge: usage.Charge{Known: r.ChargeKnown, Micro: int64(r.ChargeMicro)},
	}
	return a.Validate() == nil && (r.RateVersion == "" || !strings.ContainsAny(r.RateVersion, `/\`) && !Sensitive(r.RateVersion))
}

var decisionDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (r MigrationReceipt) valid(id string) bool {
	return r.ID == id && id == r.SourceHeadSHA256 && validBookHash(id) && validBookHash(r.BackupSHA256) &&
		r.SourceSeq > 0 && r.KeptRows >= 0 && r.KeptRows <= r.SourceSeq && r.DroppedTelemetryRows == r.SourceSeq-r.KeptRows &&
		r.SplitMembers >= 0 && (r.KeptRows > 0 || r.SplitMembers == 0) && r.AtMs > 0 && strings.TrimSpace(r.PolicyVersion) != ""
}

func applyPatchWithReviewValidator(s *State, patch State, at int64, validReview func(State, SpecReview) bool) error {
	// Enforce once-only even on replay and against the real predecessor, not
	// just the callback's mutable copy. No subsequent generation can be added.
	for id, r := range patch.MigrationReceipts {
		if len(s.MigrationReceipts) != 0 || len(patch.MigrationReceipts) != 1 || !r.valid(id) {
			return ErrDenied
		}
	}
	for id, m := range patch.Milestones {
		if len(patch.Milestones) != 1 || !validMilestone(*s, id, m) {
			return ErrDenied
		}
	}
	for id, r := range patch.Runs {
		// Legacy replay predates the write fence. Never let an extended
		// event add, replace or erase measurements on a finalized run.
		old := s.Runs[id]
		if !r.ValidUsage() || old.End != 0 && (old.hasUsageDetails() || r.hasUsageDetails()) {
			return ErrDenied
		}
	}
	if len(patch.TrackRuns) > 0 && !validTrackPatch(*s, patch.Projects, patch.TrackRuns) {
		return ErrDenied
	}
	for id, step := range patch.ReleaseSteps {
		if len(patch.ReleaseSteps) != 1 || id != step.ID || !validReleaseStep(*s, step) {
			return ErrDenied
		}
	}
	if len(patch.Proofs) != 0 && !validReleaseProofs(*s, patch.Proofs, at) {
		return ErrDenied
	}
	for _, q := range patch.Queues {
		if q.DecisionSHA256 != "" && !decisionDigest.MatchString(q.DecisionSHA256) {
			return ErrDenied
		}
	}
	mergeFacts(&s.Projects, patch.Projects, nil)
	mergeFacts(&s.Requests, patch.Requests, nil)
	mergeFacts(&s.Tasks, patch.Tasks, cloneTask)
	mergeFacts(&s.Words, patch.Words, nil)
	mergeFacts(&s.Questions, patch.Questions, cloneQuestion)
	mergeFacts(&s.Runs, patch.Runs, nil)
	mergeFacts(&s.TrackRuns, patch.TrackRuns, cloneTrackRun)
	mergeFacts(&s.Checks, patch.Checks, nil)
	mergeFacts(&s.Samples, patch.Samples, cloneSample)
	mergeFacts(&s.Queues, patch.Queues, cloneQueue)
	mergeFacts(&s.Leases, patch.Leases, cloneLease)
	mergeFacts(&s.Proofs, patch.Proofs, nil)
	mergeFacts(&s.ReleaseSteps, patch.ReleaseSteps, nil)
	mergeFacts(&s.MigrationReceipts, patch.MigrationReceipts, nil)
	mergeFacts(&s.Milestones, patch.Milestones, cloneMilestone)

	// A signal can bind a decision in this patch. Reviews see both, plus
	// project and run facts, and must be replayed in numeric (SR9, SR10) order.
	for _, id := range slices.Sorted(maps.Keys(patch.Decisions)) {
		d := patch.Decisions[id]
		if id == "" || d.ID != id || s.Decisions[id].ID != "" {
			return ErrDenied
		}
		put(&s.Decisions, id, d)
	}
	for _, id := range slices.Sorted(maps.Keys(patch.Signals)) {
		sig := patch.Signals[id]
		if isReservedDecisionSignal(id, sig) && (sig.ID != id || !validateReservedDecisionSignal(*s, sig)) {
			return ErrDenied
		}
		put(&s.Signals, id, sig)
	}
	if len(patch.SpecReviews) > 0 {
		ids, ok := sortedSpecReviewIDs(patch.SpecReviews)
		if !ok {
			return ErrDenied
		}
		for _, id := range ids {
			sr := patch.SpecReviews[id]
			if sr.ID != id || !validReview(*s, sr) {
				return ErrDenied
			}
			put(&s.SpecReviews, id, cloneSpecReview(sr))
		}
	}
	return nil
}

func trim(s State, last int64) {
	hosts := map[string]int64{}
	for _, v := range s.Samples {
		hosts[v.Machine] = max(hosts[v.Machine], v.At)
	}
	for id, v := range s.Samples {
		if v.At < last-600000 && v.At < hosts[v.Machine] {
			delete(s.Samples, id)
		}
	}
	var latest int64
	for _, q := range s.Queues {
		latest = max(latest, q.At)
	}
	for id, q := range s.Queues {
		if q.At < latest && q.Expected == q.Chosen {
			delete(s.Queues, id)
		}
	}
}
