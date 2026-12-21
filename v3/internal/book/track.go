package book

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"

	"df3/internal/usage"
)

// TrackRun records outcomes of R&D invocations (research, colab, benchmark,
// experiment). It confers no task, proof, owner or quota authority.
const (
	TrackKindResearch   = "research"
	TrackKindColab      = "colab"
	TrackKindBenchmark  = "benchmark"
	TrackKindExperiment = "experiment"

	TrackStatusRunning     = "running"
	TrackStatusOK          = "ok"
	TrackStatusFailed      = "failed"
	TrackStatusCancelled   = "cancelled"
	TrackStatusInfraFailed = "infra_failed"
	TrackStatusUnknown     = "unknown"

	TrackPhaseStart  = "start"
	TrackPhaseFinish = "finish"

	TrackSummaryCompleted       = "completed"
	TrackSummaryNonzero         = "nonzero"
	TrackSummarySignal          = "signal"
	TrackSummaryAbandoned       = "abandoned"
	TrackSummaryLaunchFailed    = "launch_failed"
	TrackSummaryTurnUnconfirmed = "turn_unconfirmed"
	TrackSummaryLost            = "lost"

	// Explicit sentinel for a tracked invocation that has no model seat.
	TrackNonModelProvider = "none"
	TrackNonModelFamily   = "none"
	TrackNonModelModel    = "none"

	// MaxTrackDurationMS bounds both reported elapsed time and wall duration.
	MaxTrackDurationMS  = int64(366 * 24 * 60 * 60 * 1000)
	maxTrackTimestampMS = int64(253402300799999) // 9999-12-31T23:59:59.999Z
)

var (
	ErrTrackInvalid  = errors.New("TRACK_INVALID")
	ErrTrackConflict = errors.New("TRACK_CONFLICT")
	ErrTrackOrder    = errors.New("TRACK_ORDER")

	trackIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// TrackRun is one logical invocation/turn keyed by an opaque 128-bit hex ID.
// Immutable identity fields come from start; finish adds terminal outcome,
// bounded measurements and per-phase normalized payload digests.
type TrackRun struct {
	ID       string
	Project  string
	Kind     string
	Provider string
	Family   string
	Model    string
	ParentID string `json:",omitempty"`

	Start      int64
	End        int64
	DurationMS int64
	Status     string
	// Explicit nil means process exit was not observed; pointer-to-zero is a
	// real observed successful exit and remains distinct.
	Exit           *int
	ArtifactSHA256 string `json:",omitempty"`
	LogSHA256      string `json:",omitempty"`
	SummaryCode    string `json:",omitempty"`

	TokensIn, TokensOut, CostMicro int
	TokensKnown, CostKnown         bool `json:",omitempty"`
	// Match Run's format-1 projection tags: omission preserves legacy zero/false
	// without conflating unknown cache or charge with measured zero.
	CachedTokens, ChargeMicro              int    `json:",omitempty,omitzero"`
	CacheKnown, ChargeKnown                bool   `json:",omitempty,omitzero"`
	UsageSource, RateVersion, TariffDigest string `json:",omitempty"`

	// PhaseDigests holds lowercase SHA-256 digests of normalized payload bytes
	// for each accepted phase ("start", then "finish").
	PhaseDigests map[string]string `json:",omitempty"`
}

var trackSeats = map[[3]string]bool{
	{"codex", "openai", "gpt-6.3-astra"}:               true,
	{"agy", "google", "gemini-4-neon"}:                 true,
	{"agy", "google", "gemini-4-hydrogen"}:             true,
	{"agy", "google", "gemini-helium"}:                 true,
	{"agy", "anthropic", "claude-opus-5.5"}:            true,
	{"opencode", "openai", "gpt-6.3-astra"}:            true,
	{"opencode", "google", "gemini-4-neon"}:            true,
	{"opencode-go", "deepseek", "deepseek-v4.1-flash"}: true,
	{"pi", "openai", "gpt-6.3-astra"}:                  true,
	{"pi", "google", "gemini-4-neon"}:                  true,
	{"pi", "google", "gemini-4-hydrogen"}:              true,
	{"pi", "google", "gemini-helium"}:                  true,
	{"pi", "anthropic", "claude-opus-5.5"}:             true,
	{"pi", "deepseek", "deepseek-v4.1-flash"}:          true,
	{"pi", "deepseek", "deepseek-v4.1-flash-free"}:     true,
}

func ValidTrackKind(kind string) bool {
	switch kind {
	case TrackKindResearch, TrackKindColab, TrackKindBenchmark, TrackKindExperiment:
		return true
	default:
		return false
	}
}

func ValidTrackStatus(status string) bool {
	switch status {
	case TrackStatusRunning, TrackStatusOK, TrackStatusFailed,
		TrackStatusCancelled, TrackStatusInfraFailed, TrackStatusUnknown:
		return true
	default:
		return false
	}
}

func ValidTrackSummaryCode(code string) bool {
	switch code {
	case TrackSummaryCompleted, TrackSummaryNonzero, TrackSummarySignal,
		TrackSummaryAbandoned, TrackSummaryLaunchFailed,
		TrackSummaryTurnUnconfirmed, TrackSummaryLost:
		return true
	default:
		return false
	}
}

// ValidTrackModel accepts an allowlisted model seat or the explicit non-model
// sentinel triple. Arbitrary provider/family/model text is rejected.
func ValidTrackModel(provider, family, model string) bool {
	if provider == TrackNonModelProvider && family == TrackNonModelFamily && model == TrackNonModelModel {
		return true
	}
	return trackSeats[[3]string{provider, family, model}]
}

func cloneIntPointer(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneTrackRun(r TrackRun) TrackRun {
	r.Exit = cloneIntPointer(r.Exit)
	r.PhaseDigests = maps.Clone(r.PhaseDigests)
	return r
}

// Terminal reports whether the invocation has a final, immutable status.
func (r TrackRun) Terminal() bool {
	switch r.Status {
	case TrackStatusOK, TrackStatusFailed, TrackStatusCancelled,
		TrackStatusInfraFailed, TrackStatusUnknown:
		return true
	default:
		return false
	}
}

// ValidUsage checks the shape of a measurement, not its origin or spend
// authority. Missing cache/charge provenance stays unknown, not zero.
// TrackRun is a new fact with no pre-flag legacy records, so every record is
// validated through the full accounting contract.
func (r TrackRun) ValidUsage() bool {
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

func (r TrackRun) usageUnset() bool {
	return r.TokensIn == 0 && r.TokensOut == 0 && r.CostMicro == 0 &&
		!r.TokensKnown && !r.CostKnown && r.CachedTokens == 0 && !r.CacheKnown &&
		r.ChargeMicro == 0 && !r.ChargeKnown && r.UsageSource == "" &&
		r.RateVersion == "" && r.TariffDigest == ""
}

func validTrackPhaseDigests(r TrackRun, terminal bool) bool {
	if len(r.PhaseDigests) == 0 {
		return false
	}
	for phase, digest := range r.PhaseDigests {
		if phase != TrackPhaseStart && phase != TrackPhaseFinish {
			return false
		}
		if !decisionDigest.MatchString(digest) {
			return false
		}
	}
	if _, ok := r.PhaseDigests[TrackPhaseStart]; !ok {
		return false
	}
	if terminal {
		if _, ok := r.PhaseDigests[TrackPhaseFinish]; !ok || len(r.PhaseDigests) != 2 {
			return false
		}
		return true
	}
	return len(r.PhaseDigests) == 1
}

func validTrackIdentityBase(s State, r TrackRun) bool {
	if !trackIDPattern.MatchString(r.ID) {
		return false
	}
	if r.Project == "" || s.Projects[r.Project].ID == "" {
		return false
	}
	return ValidTrackKind(r.Kind) && ValidTrackModel(r.Provider, r.Family, r.Model)
}

func validTrackParentLink(runs map[string]TrackRun, r TrackRun) bool {
	if r.ParentID == "" {
		return true
	}
	if !trackIDPattern.MatchString(r.ParentID) || r.ParentID == r.ID {
		return false
	}
	parent, ok := runs[r.ParentID]
	return ok && parent.ID == r.ParentID && parent.Project == r.Project
}

func validTrackIdentity(s State, r TrackRun) bool {
	return validTrackIdentityBase(s, r) && validTrackParentLink(s.TrackRuns, r)
}

// validTrackContinuationGraph validates every parent link and rejects cycles
// across the full TrackRuns map, including cold projections.
func validTrackContinuationGraph(runs map[string]TrackRun) bool {
	for id, r := range runs {
		if !trackIDPattern.MatchString(id) || r.ID != id {
			return false
		}
		if !validTrackParentLink(runs, r) {
			return false
		}
	}
	state := make(map[string]uint8, len(runs))
	for id := range runs {
		var path []string
		cur := id
		for cur != "" && state[cur] == 0 {
			state[cur] = 1
			path = append(path, cur)
			cur = runs[cur].ParentID
		}
		if cur != "" && state[cur] == 1 {
			return false
		}
		for _, node := range path {
			state[node] = 2
		}
	}
	return true
}

func validTrackStartShapeCore(s State, r TrackRun) bool {
	if !validTrackIdentityBase(s, r) || r.Status != TrackStatusRunning {
		return false
	}
	if !validTrackPhaseDigests(r, false) {
		return false
	}
	if r.Start <= 0 || r.Start > maxTrackTimestampMS {
		return false
	}
	if r.End != 0 || r.DurationMS != 0 || r.Exit != nil ||
		r.ArtifactSHA256 != "" || r.LogSHA256 != "" || r.SummaryCode != "" {
		return false
	}
	return r.usageUnset()
}

func validTrackStartShape(s State, r TrackRun) bool {
	return validTrackStartShapeCore(s, r) && validTrackParentLink(s.TrackRuns, r)
}

func (r TrackRun) isModelTurn() bool {
	return r.Provider != TrackNonModelProvider || r.Family != TrackNonModelFamily || r.Model != TrackNonModelModel
}

func validTrackOutcome(r TrackRun) bool {
	switch r.Status {
	case TrackStatusOK:
		if r.SummaryCode != TrackSummaryCompleted {
			return false
		}
		if r.Exit != nil {
			return *r.Exit == 0
		}
		// A process invocation must prove success with an observed zero exit;
		// only a settled model turn may omit a process exit.
		return r.isModelTurn()
	case TrackStatusFailed:
		if r.Exit == nil || *r.Exit == 0 {
			return false
		}
		return r.SummaryCode == TrackSummaryNonzero || r.SummaryCode == TrackSummarySignal
	case TrackStatusCancelled:
		if r.SummaryCode == TrackSummarySignal {
			return r.Exit != nil && *r.Exit != 0
		}
		return r.SummaryCode == TrackSummaryAbandoned && r.Exit == nil
	case TrackStatusInfraFailed:
		switch r.SummaryCode {
		case TrackSummaryLaunchFailed:
			return r.Exit == nil
		case TrackSummarySignal:
			return r.Exit != nil && *r.Exit != 0
		default:
			return false
		}
	case TrackStatusUnknown:
		return (r.SummaryCode == TrackSummaryTurnUnconfirmed || r.SummaryCode == TrackSummaryLost) && r.Exit == nil
	default:
		return false
	}
}

func validTrackFinishShape(s State, r TrackRun) bool {
	if !validTrackIdentity(s, r) || !r.Terminal() {
		return false
	}
	if r.Start <= 0 || r.Start > maxTrackTimestampMS || r.End < r.Start || r.End > maxTrackTimestampMS {
		return false
	}
	if r.End-r.Start > MaxTrackDurationMS || r.DurationMS < 0 || r.DurationMS > MaxTrackDurationMS {
		return false
	}
	if !validTrackPhaseDigests(r, true) || !ValidTrackSummaryCode(r.SummaryCode) {
		return false
	}
	if r.ArtifactSHA256 != "" && !decisionDigest.MatchString(r.ArtifactSHA256) {
		return false
	}
	if r.LogSHA256 != "" && !decisionDigest.MatchString(r.LogSHA256) {
		return false
	}
	if r.Exit != nil && (*r.Exit < -255 || *r.Exit > 255) {
		return false
	}
	if !r.ValidUsage() {
		return false
	}
	return validTrackOutcome(r)
}

func sameTrackIdentity(a, b TrackRun) bool {
	return a.ID == b.ID && a.Project == b.Project && a.Kind == b.Kind &&
		a.Provider == b.Provider && a.Family == b.Family && a.Model == b.Model &&
		a.ParentID == b.ParentID && a.Start == b.Start
}

func sameTrackFinish(a, b TrackRun) bool {
	if !sameTrackIdentity(a, b) || a.End != b.End || a.DurationMS != b.DurationMS ||
		a.Status != b.Status || a.ArtifactSHA256 != b.ArtifactSHA256 || a.LogSHA256 != b.LogSHA256 ||
		a.SummaryCode != b.SummaryCode || a.TokensIn != b.TokensIn || a.TokensOut != b.TokensOut ||
		a.CostMicro != b.CostMicro || a.TokensKnown != b.TokensKnown || a.CostKnown != b.CostKnown ||
		a.CachedTokens != b.CachedTokens || a.CacheKnown != b.CacheKnown ||
		a.ChargeMicro != b.ChargeMicro || a.ChargeKnown != b.ChargeKnown ||
		a.UsageSource != b.UsageSource || a.RateVersion != b.RateVersion || a.TariffDigest != b.TariffDigest {
		return false
	}
	if (a.Exit == nil) != (b.Exit == nil) {
		return false
	}
	return a.Exit == nil || *a.Exit == *b.Exit
}

func sameTrackStart(a, b TrackRun) bool {
	return sameTrackIdentity(a, b)
}

func validTrackFinishFrom(s State, old, next TrackRun) bool {
	if old.ID == "" || old.Status != TrackStatusRunning || old.Terminal() {
		return false
	}
	if !sameTrackIdentity(old, next) {
		return false
	}
	if !validTrackFinishShape(s, next) {
		return false
	}
	return old.PhaseDigests[TrackPhaseStart] == next.PhaseDigests[TrackPhaseStart]
}

func validTrackStateRecord(s State, id string, r TrackRun) bool {
	if r.ID == "" || r.ID != id {
		return false
	}
	if r.Status == TrackStatusRunning {
		return validTrackStartShape(s, r)
	}
	return validTrackFinishShape(s, r)
}

func validTrackPut(s State, r TrackRun) bool {
	old, exists := s.TrackRuns[r.ID]
	if !exists {
		return validTrackStartShape(s, r)
	}
	if old.Terminal() {
		return false
	}
	return validTrackFinishFrom(s, old, r)
}

func validTrackPatch(s State, projects map[string]Project, patch map[string]TrackRun) bool {
	if len(projects) > 0 {
		s.Projects = maps.Clone(s.Projects)
		for id, p := range projects {
			put(&s.Projects, id, p)
		}
	}
	next := maps.Clone(s.TrackRuns)
	if next == nil {
		next = map[string]TrackRun{}
	}
	ids := slices.Sorted(maps.Keys(patch))
	// Pass 1: validate non-parent fields and stage starts so a child may
	// reference a parent created in the same patch regardless of map order.
	for _, id := range ids {
		r := patch[id]
		if r.ID != id {
			return false
		}
		old, exists := s.TrackRuns[id]
		if !exists {
			if !validTrackStartShapeCore(s, r) {
				return false
			}
			next[id] = r
			continue
		}
		if old.Terminal() || !validTrackFinishFrom(s, old, r) {
			return false
		}
	}
	// Pass 2: validate intra-patch parent links and reject self-links/cycles
	// across the merged continuation graph.
	for _, id := range ids {
		if !validTrackParentLink(next, patch[id]) {
			return false
		}
	}
	return validTrackContinuationGraph(next)
}

func trackPhaseDigest(r TrackRun, phase, supplied string) (string, error) {
	if r.PhaseDigests != nil {
		for p := range r.PhaseDigests {
			if p != TrackPhaseStart && p != TrackPhaseFinish {
				return "", ErrTrackInvalid
			}
		}
		if d, ok := r.PhaseDigests[phase]; ok {
			if supplied != "" && supplied != d {
				return "", ErrTrackInvalid
			}
			supplied = d
		}
	}
	if !decisionDigest.MatchString(supplied) {
		return "", ErrTrackInvalid
	}
	return supplied, nil
}

// StartTrack records a new running invocation, or accepts an identical
// (ID, "start", digest) replay as a no-op. Finish must be a separate event.
func (x *Tx) StartTrack(r TrackRun, digest string) (TrackRun, bool, error) {
	d, err := trackPhaseDigest(r, TrackPhaseStart, digest)
	if err != nil {
		return TrackRun{}, false, err
	}
	if _, hasFinish := r.PhaseDigests[TrackPhaseFinish]; hasFinish {
		return TrackRun{}, false, ErrTrackInvalid
	}
	if len(r.PhaseDigests) > 0 && len(r.PhaseDigests) != 1 {
		return TrackRun{}, false, ErrTrackInvalid
	}
	if r.Status != "" && r.Status != TrackStatusRunning {
		return TrackRun{}, false, ErrTrackInvalid
	}
	cand := cloneTrackRun(r)
	cand.Status = TrackStatusRunning
	cand.PhaseDigests = map[string]string{TrackPhaseStart: d}
	if !validTrackStartShape(x.State, cand) {
		return TrackRun{}, false, ErrTrackInvalid
	}
	if old, ok := x.TrackRuns[r.ID]; ok {
		if old.PhaseDigests[TrackPhaseStart] != d {
			return TrackRun{}, false, ErrTrackConflict
		}
		if !sameTrackStart(old, cand) {
			return TrackRun{}, false, ErrTrackConflict
		}
		return cloneTrackRun(old), true, nil
	}
	x.Put(cand)
	return cloneTrackRun(cand), false, nil
}

// FinishTrack completes a started invocation, or accepts an identical
// (ID, "finish", digest) replay as a no-op. Finish before start returns
// ErrTrackOrder; changed identity or conflicting duplicate returns
// ErrTrackConflict; immutable terminal records are never rewritten.
func (x *Tx) FinishTrack(r TrackRun, digest string) (TrackRun, bool, error) {
	d, err := trackPhaseDigest(r, TrackPhaseFinish, digest)
	if err != nil {
		return TrackRun{}, false, err
	}
	old, ok := x.TrackRuns[r.ID]
	if !ok || old.ID == "" {
		return TrackRun{}, false, ErrTrackOrder
	}
	if r.Project == "" {
		return TrackRun{}, false, ErrTrackInvalid
	}
	if old.PhaseDigests[TrackPhaseStart] == "" {
		return TrackRun{}, false, ErrTrackInvalid
	}
	if r.Project != old.Project ||
		r.Kind != "" && r.Kind != old.Kind ||
		r.Provider != "" && r.Provider != old.Provider ||
		r.Family != "" && r.Family != old.Family ||
		r.Model != "" && r.Model != old.Model ||
		r.ParentID != "" && r.ParentID != old.ParentID ||
		r.Start != 0 && r.Start != old.Start {
		return TrackRun{}, false, ErrTrackConflict
	}
	if r.PhaseDigests != nil {
		if p, ok := r.PhaseDigests[TrackPhaseStart]; ok && p != "" && p != old.PhaseDigests[TrackPhaseStart] {
			return TrackRun{}, false, ErrTrackConflict
		}
	}
	cand := TrackRun{
		ID: old.ID, Project: old.Project, Kind: old.Kind,
		Provider: old.Provider, Family: old.Family, Model: old.Model,
		ParentID: old.ParentID, Start: old.Start,
		End: r.End, DurationMS: r.DurationMS, Status: r.Status,
		Exit: cloneIntPointer(r.Exit), ArtifactSHA256: r.ArtifactSHA256,
		LogSHA256: r.LogSHA256, SummaryCode: r.SummaryCode,
		TokensIn: r.TokensIn, TokensOut: r.TokensOut, CostMicro: r.CostMicro,
		TokensKnown: r.TokensKnown, CostKnown: r.CostKnown,
		CachedTokens: r.CachedTokens, CacheKnown: r.CacheKnown,
		ChargeMicro: r.ChargeMicro, ChargeKnown: r.ChargeKnown,
		UsageSource: r.UsageSource, RateVersion: r.RateVersion, TariffDigest: r.TariffDigest,
		PhaseDigests: map[string]string{
			TrackPhaseStart:  old.PhaseDigests[TrackPhaseStart],
			TrackPhaseFinish: d,
		},
	}
	if old.Terminal() {
		if old.PhaseDigests[TrackPhaseFinish] != d {
			return TrackRun{}, false, ErrTrackConflict
		}
		if !sameTrackFinish(old, cand) {
			return TrackRun{}, false, ErrTrackConflict
		}
		return cloneTrackRun(old), true, nil
	}
	if !validTrackFinishFrom(x.State, old, cand) {
		return TrackRun{}, false, ErrTrackInvalid
	}
	x.Put(cand)
	return cloneTrackRun(cand), false, nil
}
