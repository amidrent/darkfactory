package book

import (
	"crypto/sha256"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	MaxSpecReviewRounds = 5
	legacySpecReviewCap = 3 // Pre-D-152 handoffs already committed to the Book.
	RoundCapResetRef    = "ROUND_CAP"

	SignalDecisionRevoked        = "decision_revoked"
	SignalDecisionConsumed       = "decision_consumed"
	DecisionRevokedSignalPrefix  = "decision_revoked:"
	DecisionConsumedSignalPrefix = "decision_consumed:"

	DefaultUrgentDecisionTTL = int64(24 * time.Hour / time.Millisecond)
	MaxUrgentDecisionTTL     = int64(72 * time.Hour / time.Millisecond)
)

type SpecFinding struct {
	ID               string   `json:",omitempty"`
	Category         string   `json:",omitempty"`
	ResolutionMarker string   `json:",omitempty"`
	Status           string   `json:",omitempty"`
	EvidenceRef      string   `json:",omitempty"`
	FoundBy          []string `json:",omitempty"`
	RunIDs           []string `json:",omitempty"`
}

type SpecReviewMember struct {
	RunID, Provider, Family, Model, Status string `json:",omitempty"`
	OpenFindings                           int    `json:",omitempty"`
	Summary                                string `json:",omitempty"`
}

type SpecReview struct {
	ID, CaseID, PreviousID, Project, RunID                string
	Round                                                 int
	SpecPath, TicketsPath, PlanPath, Profile              string             `json:",omitempty"`
	SpecSHA256, TicketsSHA256, PlanSHA256, ManifestSHA256 string             `json:",omitempty"`
	SessionID, LogSource, LogSHA256                       string             `json:",omitempty"`
	LogMessageCount, LogMaxStep                           int                `json:",omitempty"`
	AuthorFamilies                                        []string           `json:",omitempty"`
	Provider, Family, Model                               string             `json:",omitempty"`
	PanelSize                                             int                `json:",omitempty"`
	PanelDegraded                                         bool               `json:",omitempty"`
	Members                                               []SpecReviewMember `json:",omitempty"`
	ReportRelPath, ReportSHA256                           string             `json:",omitempty"`
	Status                                                string
	OpenFindings                                          int
	Findings                                              []SpecFinding `json:",omitempty"`
	Summary                                               string        `json:",omitempty"`
	At                                                    int64
}

func DecisionRevokedSignalID(id string) string {
	return DecisionRevokedSignalPrefix + id
}

func DecisionConsumedSignalID(id string) string {
	return DecisionConsumedSignalPrefix + id
}

func parseSeqID(prefix, id string) (int, bool) {
	if !strings.HasPrefix(id, prefix) {
		return 0, false
	}
	suffix := strings.TrimPrefix(id, prefix)
	if len(suffix) == 0 || suffix[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(suffix)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func (x *Tx) nextDecisionID() string {
	maxN := 0
	for id := range x.Decisions {
		if n, ok := parseSeqID("D", id); ok && n > maxN {
			maxN = n
		}
	}
	return fmt.Sprintf("D%d", maxN+1)
}

func (x *Tx) nextSpecReviewID() string {
	maxN := 0
	for id := range x.SpecReviews {
		if n, ok := parseSeqID("SR", id); ok && n > maxN {
			maxN = n
		}
	}
	return fmt.Sprintf("SR%d", maxN+1)
}

func sortedSpecReviewIDs(m map[string]SpecReview) ([]string, bool) {
	type item struct {
		id string
		n  int
	}
	items := make([]item, 0, len(m))
	for id := range m {
		n, ok := parseSeqID("SR", id)
		if !ok {
			return nil, false
		}
		items = append(items, item{id: id, n: n})
	}
	slices.SortFunc(items, func(a, b item) int {
		if a.n < b.n {
			return -1
		}
		if a.n > b.n {
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.id
	}
	return out, true
}

func isReservedDecisionSignal(id string, sig Signal) bool {
	return strings.HasPrefix(id, DecisionRevokedSignalPrefix) ||
		strings.HasPrefix(id, DecisionConsumedSignalPrefix) ||
		strings.HasPrefix(sig.ID, DecisionRevokedSignalPrefix) ||
		strings.HasPrefix(sig.ID, DecisionConsumedSignalPrefix) ||
		sig.Kind == SignalDecisionRevoked ||
		sig.Kind == SignalDecisionConsumed
}

func validateReservedDecisionSignal(s State, sig Signal) bool {
	if sig.ID == "" || s.Signals[sig.ID].ID != "" {
		return false
	}
	var decID string
	switch sig.Kind {
	case SignalDecisionRevoked:
		if !strings.HasPrefix(sig.ID, DecisionRevokedSignalPrefix) {
			return false
		}
		decID = strings.TrimPrefix(sig.ID, DecisionRevokedSignalPrefix)
	case SignalDecisionConsumed:
		if !strings.HasPrefix(sig.ID, DecisionConsumedSignalPrefix) {
			return false
		}
		decID = strings.TrimPrefix(sig.ID, DecisionConsumedSignalPrefix)
	default:
		return false
	}
	if decID == "" {
		return false
	}
	d, ok := s.Decisions[decID]
	if !ok || d.ID == "" || d.Actor != "owner" {
		return false
	}
	return Clean(sig.Ref)
}

func validOwnerDecisionKind(kind string) bool {
	return kind == "spec_finding" || kind == "urgent_fast_track"
}

func validOwnerDecisionOutcome(outcome string) bool {
	return outcome == "approved" || outcome == "rejected" || outcome == "selected_option"
}

func validOwnerAuthSource(src string) bool {
	return src == "api_tailscale" || src == "api_owner_key" || src == "cli_owner_key"
}

// DecisionStatus reports revocation, expiration, and single-use consumption
// status for a Decision ID at timestamp now (Unix milliseconds).
func (s State) DecisionStatus(id string, now int64) (revoked bool, expired bool, consumedBy string) {
	if sig, ok := s.Signals[DecisionRevokedSignalID(id)]; ok && sig.ID != "" {
		revoked = true
	}
	if d, ok := s.Decisions[id]; ok && d.ExpiresAt > 0 && now >= d.ExpiresAt {
		expired = true
	}
	if sig, ok := s.Signals[DecisionConsumedSignalID(id)]; ok && sig.ID != "" {
		consumedBy = sig.Ref
	}
	return revoked, expired, consumedBy
}

// RecordOwnerDecision validates and appends an immutable pre-task owner Decision.
// Callers must leave d.ID empty; the transaction allocates the next D<n>.
func (x *Tx) RecordOwnerDecision(d Decision) (Decision, error) {
	if d.ID != "" {
		return Decision{}, ErrDenied
	}
	if d.Actor != "" && d.Actor != "owner" {
		return Decision{}, ErrDenied
	}
	if d.Project == "" || x.Projects[d.Project].ID == "" {
		return Decision{}, ErrDenied
	}
	if !validOwnerDecisionKind(d.Kind) || !validOwnerDecisionOutcome(d.Outcome) || !validOwnerAuthSource(d.AuthSource) {
		return Decision{}, ErrDenied
	}
	if !Clean(d.Ref) || !Clean(d.Reason) {
		return Decision{}, ErrDenied
	}
	if d.Kind == "spec_finding" {
		if !Clean(d.CaseID) {
			return Decision{}, ErrDenied
		}
		if d.ExpiresAt != 0 && d.ExpiresAt <= x.At {
			return Decision{}, ErrDenied
		}
	} else {
		// urgent_fast_track
		if d.CaseID != "" && !Clean(d.CaseID) {
			return Decision{}, ErrDenied
		}
		if d.ExpiresAt <= x.At || d.ExpiresAt > x.At+MaxUrgentDecisionTTL {
			return Decision{}, ErrDenied
		}
	}
	if d.Outcome == "selected_option" {
		if !Clean(d.ChoiceText) {
			return Decision{}, ErrDenied
		}
	} else if d.ChoiceText != "" && !Clean(d.ChoiceText) {
		return Decision{}, ErrDenied
	}
	for _, existing := range x.Decisions {
		if existing.Project != d.Project || existing.Kind != d.Kind || existing.CaseID != d.CaseID || existing.Ref != d.Ref {
			continue
		}
		revoked, expired, consumedBy := x.DecisionStatus(existing.ID, x.At)
		if !revoked && !expired && consumedBy == "" {
			return Decision{}, ErrDenied
		}
	}
	d.ID = x.nextDecisionID()
	d.Actor = "owner"
	d.At = x.At
	x.Put(d)
	return d, nil
}

// RevokeOwnerDecision appends an immutable decision_revoked:<id> Signal for an
// existing owner Decision without mutating the Decision record itself.
func (x *Tx) RevokeOwnerDecision(id, reason string) error {
	d, ok := x.Decisions[id]
	if !ok || d.ID == "" || d.Actor != "owner" || !Clean(reason) {
		return ErrDenied
	}
	sigID := DecisionRevokedSignalID(id)
	if x.Signals[sigID].ID != "" {
		return ErrDenied
	}
	x.Put(Signal{
		ID:   sigID,
		Kind: SignalDecisionRevoked,
		Ref:  reason,
		At:   x.At,
	})
	return nil
}

// CleanRepoRelPath validates and normalizes a repo-relative path.
func CleanRepoRelPath(p string) (string, bool) {
	if p == "" || strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') || strings.HasPrefix(p, "/") {
		return "", false
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	if !Clean(cleaned) {
		return "", false
	}
	return cleaned, true
}

// SpecReviewCaseID computes the canonical deterministic CaseID for (project, clean(specPath)).
func SpecReviewCaseID(project, specPath string) string {
	cleanSpec, ok := CleanRepoRelPath(specPath)
	if !ok {
		cleanSpec = path.Clean(specPath)
	}
	sum := sha256.Sum256([]byte(project + "\x00" + cleanSpec))
	return fmt.Sprintf("%x", sum)[:16]
}

func validSpecReviewStatus(status string) bool {
	return status == "pass" || status == "revise" || status == "block"
}

func validSpecFindingStatus(status string) bool {
	return status == "open" || status == "fixed" || status == "dismissed" || status == "still_open"
}

// Unlike DecisionStatus, a historical handoff must ignore later revocations.
func decisionActiveAsOf(s State, d Decision, at int64) bool {
	rev, ok := s.Signals[DecisionRevokedSignalID(d.ID)]
	return d.At <= at && (d.ExpiresAt == 0 || at < d.ExpiresAt) &&
		!(ok && rev.ID != "" && rev.At <= at)
}

// HasApprovedRoundCapReset requires separate, affirmative owner decisions for
// reopening the capped case and for every outstanding product choice.
func HasApprovedRoundCapReset(s State, project, cappedCaseID string, cappedLatest SpecReview, at int64) bool {
	return cappedLatest.Round >= MaxSpecReviewRounds && approvedHistoricalReset(s, project, cappedCaseID, cappedLatest, at)
}

// A recorded successor may have been authorized under the old cap. Never use
// this lower threshold to authorize a new handoff.
func approvedHistoricalReset(s State, project, cappedCaseID string, cappedLatest SpecReview, at int64) bool {
	if cappedLatest.Round < legacySpecReviewCap || cappedLatest.Status == "pass" {
		return false
	}
	required := map[string]bool{RoundCapResetRef: true}
	for _, f := range cappedLatest.Findings {
		if f.Status != "open" && f.Status != "still_open" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(f.ID), RoundCapResetRef) {
			return false // Legacy collision: one decision cannot serve both purposes.
		}
		if f.ResolutionMarker == "User decision needed" {
			required[f.ID] = true
		}
	}
	for _, d := range s.Decisions {
		if !required[d.Ref] || d.Actor != "owner" || d.Kind != "spec_finding" ||
			d.Project != project || d.CaseID != cappedCaseID || !decisionActiveAsOf(s, d, at) {
			continue
		}
		if d.Outcome == "approved" || (d.Ref != RoundCapResetRef && d.Outcome == "selected_option") {
			delete(required, d.Ref)
		}
	}
	return len(required) == 0
}

// IsSupersededCappedCase anchors a successor's authorization to its first
// committed round, not to the clock at continuation or replay time.
func IsSupersededCappedCase(s State, project, cappedCaseID string, cappedLatest SpecReview, candidateCaseID string, candidateRound int, now int64) bool {
	if candidateRound == 1 {
		return HasApprovedRoundCapReset(s, project, cappedCaseID, cappedLatest, now)
	}
	cappedNum, valid := parseSeqID("SR", cappedLatest.ID)
	for _, first := range s.SpecReviews {
		if first.CaseID != candidateCaseID || first.Round != 1 || first.Project != project ||
			first.SpecPath != cappedLatest.SpecPath || first.At < cappedLatest.At {
			continue
		}
		if n, ok := parseSeqID("SR", first.ID); valid && ok && n > cappedNum &&
			approvedHistoricalReset(s, project, cappedCaseID, cappedLatest, first.At) {
			return true
		}
	}
	return false
}

// Live writes are stricter than replay: old events may predate the round cap,
// reserved finding namespace, or binding to transaction time.
func validateSpecReviewWrite(s State, sr SpecReview, txAt int64) bool {
	if sr.At != txAt || sr.Round > MaxSpecReviewRounds {
		return false
	}
	for _, f := range sr.Findings {
		if strings.EqualFold(strings.TrimSpace(f.ID), RoundCapResetRef) {
			return false
		}
	}
	return validReviewChain(s, sr, false)
}

func validateSpecReview(s State, sr SpecReview) bool {
	return validReviewChain(s, sr, true)
}

// A zero-size legacy review has no members and need not reference a Run.
// New panels bind each finding's parallel arrays to the actual seat receipts.
func validReviewPanel(s State, sr SpecReview) bool {
	if sr.PanelSize != len(sr.Members) || sr.PanelSize > 2 || sr.PanelDegraded && sr.PanelSize != 1 {
		return false
	}
	labels := make(map[string]string, sr.PanelSize)
	families := make(map[string]bool, sr.PanelSize)
	for i, m := range sr.Members {
		if i == 0 && (m.RunID != sr.RunID || m.Provider != sr.Provider || m.Family != sr.Family || m.Model != sr.Model) {
			return false
		}
		if !Clean(m.RunID) || !Clean(m.Provider) || !Clean(m.Family) || !Clean(m.Model) ||
			!validSpecReviewStatus(m.Status) || m.OpenFindings < 0 || m.Summary != "" && !Clean(m.Summary) {
			return false
		}
		if labels[m.RunID] != "" || families[m.Family] || slices.Contains(sr.AuthorFamilies, m.Family) ||
			sr.Status == "pass" && (m.Status != "pass" || m.OpenFindings != 0) {
			return false
		}
		r := s.Runs[m.RunID]
		if r.ID != m.RunID || r.Role != "spec_review" || r.Status != "ok" ||
			r.Provider != m.Provider || r.Family != m.Family || r.Model != m.Model ||
			r.ManifestSHA256 != sr.ManifestSHA256 || !strings.EqualFold(r.Verdict, m.Status) {
			return false
		}
		labels[m.RunID] = m.Family + "/" + m.Model
		families[m.Family] = true
	}
	for _, f := range sr.Findings {
		if !cleanUnique(f.FoundBy) || !cleanUnique(f.RunIDs) {
			return false
		}
		if sr.PanelSize == 0 {
			continue
		}
		if len(f.RunIDs) == 0 || len(f.RunIDs) != len(f.FoundBy) {
			return false
		}
		for i, id := range f.RunIDs {
			if labels[id] != f.FoundBy[i] {
				return false
			}
		}
	}
	return true
}

func cleanUnique(values []string) bool {
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		if !Clean(v) || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

func validReviewChain(s State, sr SpecReview, replay bool) bool {
	if _, ok := parseSeqID("SR", sr.ID); !ok {
		return false
	}
	if s.SpecReviews[sr.ID].ID != "" {
		return false
	}
	if sr.Project == "" || s.Projects[sr.Project].ID == "" {
		return false
	}
	cleanSpec, ok := CleanRepoRelPath(sr.SpecPath)
	if !ok || sr.SpecPath != cleanSpec {
		return false
	}
	if sr.TicketsPath != "" {
		if c, ok := CleanRepoRelPath(sr.TicketsPath); !ok || sr.TicketsPath != c {
			return false
		}
	}
	if sr.PlanPath != "" {
		if c, ok := CleanRepoRelPath(sr.PlanPath); !ok || sr.PlanPath != c {
			return false
		}
	}
	if sr.ReportRelPath != "" {
		if c, ok := CleanRepoRelPath(sr.ReportRelPath); !ok || sr.ReportRelPath != c {
			return false
		}
	}
	if sr.Profile != "" && !ValidProfile(sr.Profile) {
		return false
	}
	if sr.Summary != "" && !Clean(sr.Summary) {
		return false
	}
	if !Clean(sr.CaseID) || !validSpecReviewStatus(sr.Status) || sr.Round < 1 || sr.OpenFindings < 0 {
		return false
	}
	if !validReviewPanel(s, sr) {
		return false
	}
	openCount := 0
	for _, f := range sr.Findings {
		if !Clean(f.ID) || !validSpecFindingStatus(f.Status) {
			return false
		}
		if f.Category != "" && !Clean(f.Category) {
			return false
		}
		if f.ResolutionMarker != "" && !Clean(f.ResolutionMarker) {
			return false
		}
		if f.EvidenceRef != "" && !Clean(f.EvidenceRef) {
			return false
		}
		if f.Status == "open" || f.Status == "still_open" {
			openCount++
		}
	}
	if len(sr.Findings) > 0 && sr.OpenFindings != openCount {
		return false
	}
	if sr.Status == "pass" && (openCount > 0 || sr.OpenFindings > 0) {
		return false
	}

	// Find latest review per CaseID and detect any open case for (Project, SpecPath).
	latestByCase := map[string]SpecReview{}
	for _, existing := range s.SpecReviews {
		if cur, ok := latestByCase[existing.CaseID]; !ok || existing.Round > cur.Round {
			latestByCase[existing.CaseID] = existing
		}
	}

	// An open case blocks both new cases and continuations without a proven handoff.
	for caseID, latest := range latestByCase {
		if caseID == sr.CaseID || latest.Project != sr.Project || latest.SpecPath != sr.SpecPath || latest.Status == "pass" {
			continue
		}
		if replay && sr.Round == 1 && approvedHistoricalReset(s, sr.Project, caseID, latest, sr.At) {
			continue
		}
		if !IsSupersededCappedCase(s, sr.Project, caseID, latest, sr.CaseID, sr.Round, sr.At) {
			return false
		}
	}

	latestSameCase, hasSameCase := latestByCase[sr.CaseID]
	if sr.Round == 1 {
		if sr.PreviousID != "" || hasSameCase {
			return false
		}
	} else {
		if sr.PreviousID == "" || !hasSameCase {
			return false
		}
		prev, ok := s.SpecReviews[sr.PreviousID]
		if !ok || prev.ID == "" {
			return false
		}
		if prev.CaseID != sr.CaseID || prev.ID != latestSameCase.ID || sr.Round != prev.Round+1 {
			return false
		}
		if sr.Project != prev.Project || sr.SpecPath != prev.SpecPath {
			return false
		}
	}
	return true
}

// RecordSpecReview validates and appends an immutable SpecReview.
// Callers must leave sr.ID empty; the transaction allocates the next SR<n>.
func (x *Tx) RecordSpecReview(sr SpecReview) (SpecReview, error) {
	if sr.ID != "" {
		return SpecReview{}, ErrDenied
	}
	cleanSpec, ok := CleanRepoRelPath(sr.SpecPath)
	if !ok {
		return SpecReview{}, ErrDenied
	}
	sr.SpecPath = cleanSpec
	if sr.TicketsPath != "" {
		c, ok := CleanRepoRelPath(sr.TicketsPath)
		if !ok {
			return SpecReview{}, ErrDenied
		}
		sr.TicketsPath = c
	}
	if sr.PlanPath != "" {
		c, ok := CleanRepoRelPath(sr.PlanPath)
		if !ok {
			return SpecReview{}, ErrDenied
		}
		sr.PlanPath = c
	}
	if sr.ReportRelPath != "" {
		c, ok := CleanRepoRelPath(sr.ReportRelPath)
		if !ok {
			return SpecReview{}, ErrDenied
		}
		sr.ReportRelPath = c
	}
	if sr.CaseID == "" {
		sr.CaseID = SpecReviewCaseID(sr.Project, sr.SpecPath)
	}
	if len(sr.Findings) > 0 && sr.OpenFindings == 0 {
		openCount := 0
		for _, f := range sr.Findings {
			if f.Status == "open" || f.Status == "still_open" {
				openCount++
			}
		}
		sr.OpenFindings = openCount
	}
	sr.ID = x.nextSpecReviewID()
	if sr.At == 0 {
		sr.At = x.At
	}
	if !validateSpecReviewWrite(x.State, sr, x.At) {
		return SpecReview{}, ErrDenied
	}
	x.Put(sr)
	return cloneSpecReview(sr), nil
}
