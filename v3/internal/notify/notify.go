// Package notify implements deterministic transaction-to-event projection,
// cursor/query validation, summary redaction, and bounded pagination for
// Darkfactory factory events (§2.6).
package notify

import (
	"cmp"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	// KindSpecReviewCompleted is emitted when a SpecReview with status
	// pass/revise/block is recorded in a transaction.
	KindSpecReviewCompleted = "spec_review_completed"
	// KindFastTrackSubmitted is emitted when a new Task is created with FastTrack=true.
	KindFastTrackSubmitted = "fast_track_submitted"
	// KindTaskDone is emitted when a Task transitions from non-"done" to "done".
	KindTaskDone = "task_done"
	// KindTaskFailed is emitted when a Task transitions from non-"failed" to "failed".
	KindTaskFailed = "task_failed"
	// KindReworkLimit is emitted when an open decision Question starting with
	// "REWORK_LIMIT" is written in a transaction (unless suppressed by task_failed).
	KindReworkLimit = "rework_limit"
	// KindRedStop is emitted when an open red_stop or release_confirm Question is
	// written in a transaction (unless suppressed by task_failed or rework_limit).
	KindRedStop = "red_stop"
	// KindTaskWaitingOwner is emitted when a Task transitions from non-"waiting_owner"
	// to "waiting_owner" and none of task_failed/rework_limit/red_stop matched.
	KindTaskWaitingOwner = "task_waiting_owner"

	// GenerationHeader binds numeric cursors to the verified source head.
	GenerationHeader = "X-Book-Generation"

	// DefaultConsumer is the default consumer ID when ?consumer is omitted.
	DefaultConsumer = "default"
	// ReservedWebhookConsumer is reserved exclusively for the internal webhook pump.
	ReservedWebhookConsumer = "webhook"

	// DefaultLimit is the default page size when ?limit is omitted.
	DefaultLimit = 50
	// MaxLimit is the maximum page size; larger valid values are clamped to MaxLimit.
	MaxLimit = 100
	// MaxRecentEvents caps bootstrap recent_events length (min(limit, MaxRecentEvents)).
	MaxRecentEvents = 20
	// MaxSummaryRunes is the strict upper bound on Event.Summary rune count.
	MaxSummaryRunes = 180
	// MaxPayloadBytes is the strict 64 KiB JSON payload cap for /api/factory-events.
	MaxPayloadBytes = 64 * 1024

	// RedactedSummary is the verbatim replacement when summary triggers book.Sensitive.
	RedactedSummary = "[redacted]"
)

var (
	// ErrInvalidConsumer indicates a malformed or reserved consumer identifier.
	ErrInvalidConsumer = errors.New("INVALID_CONSUMER")
	// ErrInvalidLimit indicates a missing/non-integer/non-positive limit value.
	ErrInvalidLimit = errors.New("INVALID_LIMIT")
	// ErrInvalidCursor indicates a malformed, out-of-range, or invalid SEQ:IDX cursor.
	ErrInvalidCursor = errors.New("INVALID_CURSOR")
	// ErrCursorGeneration requires a fresh bootstrap, not a numeric retry.
	ErrCursorGeneration = errors.New("CURSOR_GENERATION")
	// ErrBookCorrupt indicates a genesis-to-head SHA-256 chain or payload integrity failure.
	ErrBookCorrupt = errors.New("BOOK_CORRUPT")

	consumerRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	cursorRe   = regexp.MustCompile(`^(0|[1-9][0-9]*):(0|[1-9][0-9]*)$`)

	stripBidiEsc = strings.NewReplacer("\x1b", "", "\u202e", "")
)

// CheckGeneration takes Header.Values, not Header.Get: even two identical
// values are ambiguous. Only a bootstrap GET may discover a new generation.
func CheckGeneration(generation string, values []string, bootstrapGET bool) error {
	if len(values) == 0 && (generation == "" || bootstrapGET) {
		return nil
	}
	if len(values) != 1 || values[0] != generation {
		return ErrCursorGeneration
	}
	return nil
}

// DeliveryState is the private delivery:<consumer> signal, never the ACK
// request. Keep the old encoding intact until a migration has taken place.
type DeliveryState struct {
	AckedCursor     string `json:"acked_cursor"`
	MaxServedCursor string `json:"max_served_cursor"`
	UpdatedAt       int64  `json:"updated_at"`
	LastErrorCursor string `json:"last_error_cursor,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	Generation      string `json:"generation,omitempty"`
}

// DecodeDeliveryState rejects ambiguous checkpoints instead of resetting an
// unknown ACK to zero and replaying confirmed notifications.
func DecodeDeliveryState(ref string) (DeliveryState, error) {
	var ds DeliveryState
	if jsonv2.Unmarshal([]byte(ref), &ds, jsonv2.RejectUnknownMembers(true)) != nil || ds.UpdatedAt <= 0 {
		return DeliveryState{}, ErrInvalidCursor
	}
	ack, err := ParseCursor(ds.AckedCursor)
	served, serveErr := ParseCursor(ds.MaxServedCursor)
	if err != nil || serveErr != nil || CompareCursor(ack, served) > 0 {
		return DeliveryState{}, ErrInvalidCursor
	}
	return ds, nil
}

// Cursor identifies a deterministic event position "<seq>:<idx>".
type Cursor struct {
	Seq int64
	Idx int
}

// String formats c in canonical "<seq>:<idx>" notation.
func (c Cursor) String() string {
	return strconv.FormatInt(c.Seq, 10) + ":" + strconv.Itoa(c.Idx)
}

// IsBootstrap reports whether c is the canonical genesis bootstrap cursor "0:0".
func (c Cursor) IsBootstrap() bool {
	return c.Seq == 0 && c.Idx == 0
}

// Compare orders two cursors lexicographically by (Seq, Idx).
func CompareCursor(a, b Cursor) int {
	if c := cmp.Compare(a.Seq, b.Seq); c != 0 {
		return c
	}
	return cmp.Compare(a.Idx, b.Idx)
}

// ValidConsumer reports whether id matches ^[a-z0-9][a-z0-9._-]{0,63}$ and is not
// the reserved internal "webhook" consumer.
func ValidConsumer(id string) bool {
	return id != ReservedWebhookConsumer && consumerRe.MatchString(id)
}

// ParseConsumer validates a consumer query or payload value.
func ParseConsumer(raw string) (string, error) {
	if !ValidConsumer(raw) {
		return "", ErrInvalidConsumer
	}
	return raw, nil
}

// ParseLimit parses a base-10 positive integer limit, clamping values > MaxLimit to MaxLimit.
func ParseLimit(raw string) (int, error) {
	if raw == "" {
		return 0, ErrInvalidLimit
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, ErrInvalidLimit
		}
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return 0, ErrInvalidLimit
	}
	if n > MaxLimit {
		return MaxLimit, nil
	}
	return int(n), nil
}

// ParseCursor validates canonical non-negative "<seq>:<idx>" syntax and int64/int bounds.
// When seq == 0, only idx == 0 is valid ("0:1" and any "0:N" with N > 0 are rejected).
func ParseCursor(raw string) (Cursor, error) {
	m := cursorRe.FindStringSubmatch(raw)
	if m == nil {
		return Cursor{}, ErrInvalidCursor
	}
	seq, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || seq < 0 {
		return Cursor{}, ErrInvalidCursor
	}
	idx, err := strconv.Atoi(m[2])
	if err != nil || idx < 0 {
		return Cursor{}, ErrInvalidCursor
	}
	if seq == 0 && idx != 0 {
		return Cursor{}, ErrInvalidCursor
	}
	return Cursor{Seq: seq, Idx: idx}, nil
}

// ValidCursorForSeq checks the exact cursor bounds formula against headSeq and
// k = len(projected(c.Seq)):
//   - if c.Seq == 0: valid iff c.Idx == 0
//   - if c.Seq > 0: valid iff c.Seq <= headSeq && ((k == 0 && c.Idx == 0) || (k > 0 && c.Idx >= 0 && c.Idx < k))
func ValidCursorForSeq(c Cursor, headSeq int64, k int) bool {
	if c.Seq < 0 || c.Idx < 0 || headSeq < 0 || k < 0 {
		return false
	}
	if c.Seq == 0 {
		return c.Idx == 0
	}
	if c.Seq > headSeq {
		return false
	}
	if k == 0 {
		return c.Idx == 0
	}
	return c.Idx < k
}

// BootstrapCursor returns the canonical next_cursor for a bootstrap request:
//   - "0:0" if headSeq == 0
//   - "<headSeq>:<headCount-1>" if headCount > 0
//   - "<headSeq>:0" if headCount == 0
func BootstrapCursor(headSeq int64, headCount int) Cursor {
	if headSeq <= 0 {
		return Cursor{Seq: 0, Idx: 0}
	}
	if headCount > 0 {
		return Cursor{Seq: headSeq, Idx: headCount - 1}
	}
	return Cursor{Seq: headSeq, Idx: 0}
}

// Event is the canonical §2.6 JSON event object emitted by /api/factory-events
// and webhook delivery. All 12 fields are always serialized (absent strings as "").
type Event struct {
	Cursor     string `json:"cursor"`
	Seq        int64  `json:"seq"`
	Idx        int    `json:"idx"`
	AtMs       int64  `json:"at_ms"`
	Kind       string `json:"kind"`
	Project    string `json:"project"`
	Task       string `json:"task"`
	Request    string `json:"request"`
	SpecReview string `json:"spec_review"`
	SHA        string `json:"sha"`
	Status     string `json:"status"`
	Summary    string `json:"summary"`
}

// Response is the canonical §2.6 JSON response payload for GET /api/factory-events.
type Response struct {
	Cursor       string  `json:"cursor"`
	NextCursor   string  `json:"next_cursor"`
	HeadSeq      int64   `json:"head_seq"`
	HasMore      bool    `json:"has_more"`
	Events       []Event `json:"events"`
	RecentEvents []Event `json:"recent_events"`
}

// TaskFact captures the subset of a book.Task needed to project transaction seq.
type TaskFact struct {
	ID           string
	Project      string
	Request      string
	SpecReviewID string
	SHA          string
	Status       string
	Title        string
	Feedback     string
	FastTrack    bool
}

// QuestionFact captures the subset of a book.Question needed to project transaction seq.
type QuestionFact struct {
	ID      string
	Task    string
	Project string
	Kind    string
	Text    string
	SHA     string
	Status  string
}

// SpecReviewFact captures the subset of a book.SpecReview needed to project transaction seq.
type SpecReviewFact struct {
	ID      string
	CaseID  string
	Project string
	Round   int
	Status  string
	Summary string
}

// TxInput carries the exact point-in-time state for projecting transaction Seq.
// PrevTaskStatus and PrevTaskExisted reflect state strictly prior to Seq;
// StateTasks reflects state AT Seq (after applying Seq's delta, never post-Seq).
type TxInput struct {
	Seq              int64
	AtMs             int64
	PrevTaskExisted  map[string]bool
	PrevTaskStatus   map[string]string
	StateTasks       map[string]TaskFact
	DeltaTasks       map[string]TaskFact
	DeltaQuestions   map[string]QuestionFact
	DeltaSpecReviews map[string]SpecReviewFact
}

// SanitizeSummary applies the exact §2.6 redaction and <= 180-rune truncation rule
// without dropping events or shifting cursors:
//  1. If sensitive is nil (fail-closed) or sensitive(raw) is true -> "[redacted]".
//  2. Strip \x1b and \u202e, collapse whitespace/control runes to single ASCII spaces,
//     and if len(runes) > 180 truncate to string(runes[:179]) + "…" (<= 180 runes total).
//  3. If sensitive(summary) is true after normalization/truncation -> "[redacted]".
func SanitizeSummary(raw string, sensitive func(string) bool) string {
	if sensitive == nil || sensitive(raw) {
		return RedactedSummary
	}
	cleaned := stripBidiEsc.Replace(raw)
	summary := strings.Join(strings.FieldsFunc(cleaned, func(c rune) bool {
		return unicode.IsSpace(c) || unicode.IsControl(c)
	}), " ")
	runes := []rune(summary)
	if len(runes) > MaxSummaryRunes {
		summary = string(runes[:MaxSummaryRunes-1]) + "…"
	}
	if sensitive(summary) {
		return RedactedSummary
	}
	return summary
}

func kindRank(kind string) int {
	switch kind {
	case KindSpecReviewCompleted:
		return 1
	case KindFastTrackSubmitted:
		return 2
	case KindTaskDone:
		return 3
	case KindTaskFailed:
		return 4
	case KindReworkLimit:
		return 5
	case KindRedStop:
		return 6
	case KindTaskWaitingOwner:
		return 7
	default:
		return 99
	}
}

// EventIdentity survives re-numbering: the splitter retains every notification
// in the same atomic transaction and preserves its deterministic ordinal.
type EventIdentity struct {
	Kind, Entity string
	AtMs         int64
	Ordinal      int
}

func (e Event) Identity() EventIdentity {
	return EventIdentity{e.Kind, eventEntityID(e), e.AtMs, e.Idx}
}

func eventEntityID(e Event) string {
	if e.Task != "" {
		return e.Task
	}
	return e.SpecReview
}

func nonEmptyOr(primary, fallback string) string {
	if strings.TrimSpace(primary) != "" {
		return primary
	}
	return fallback
}

// ProjectTx deterministically projects a single Book transaction at in.Seq into
// ordered §2.6 Events with assigned idx = 0..k-1 and cursor = "<seq>:<idx>".
func ProjectTx(in TxInput, sensitive func(string) bool) []Event {
	var events []Event

	// 1. Orthogonal non-competing facts.
	for _, srID := range slices.Sorted(maps.Keys(in.DeltaSpecReviews)) {
		sr := in.DeltaSpecReviews[srID]
		if sr.Status != "pass" && sr.Status != "revise" && sr.Status != "block" {
			continue
		}
		id := sr.ID
		if id == "" {
			id = srID
		}
		rawSummary := sr.Summary
		if strings.TrimSpace(rawSummary) == "" {
			rawSummary = sr.CaseID + " round " + strconv.Itoa(sr.Round) + " " + sr.Status
		}
		events = append(events, Event{
			Seq:        in.Seq,
			AtMs:       in.AtMs,
			Kind:       KindSpecReviewCompleted,
			Project:    sr.Project,
			Task:       "",
			Request:    "",
			SpecReview: id,
			SHA:        "",
			Status:     sr.Status,
			Summary:    SanitizeSummary(rawSummary, sensitive),
		})
	}

	// Track competing candidates per taskID (strict priority 1..4).
	type competing struct {
		priority int // 1=task_failed, 2=rework_limit, 3=red_stop, 4=task_waiting_owner
		event    Event
	}
	winners := map[string]competing{}
	consider := func(taskID string, prio int, ev Event) {
		if cur, ok := winners[taskID]; !ok || prio < cur.priority {
			winners[taskID] = competing{priority: prio, event: ev}
		}
	}

	for _, tKey := range slices.Sorted(maps.Keys(in.DeltaTasks)) {
		t := in.DeltaTasks[tKey]
		taskID := t.ID
		if taskID == "" {
			taskID = tKey
		}
		existed := in.PrevTaskExisted[taskID]
		prevStatus := in.PrevTaskStatus[taskID]

		if !existed && t.FastTrack {
			events = append(events, Event{
				Seq:        in.Seq,
				AtMs:       in.AtMs,
				Kind:       KindFastTrackSubmitted,
				Project:    t.Project,
				Task:       taskID,
				Request:    t.Request,
				SpecReview: t.SpecReviewID,
				SHA:        t.SHA,
				Status:     t.Status,
				Summary:    SanitizeSummary(t.Title, sensitive),
			})
		}
		if prevStatus != "done" && t.Status == "done" {
			events = append(events, Event{
				Seq:        in.Seq,
				AtMs:       in.AtMs,
				Kind:       KindTaskDone,
				Project:    t.Project,
				Task:       taskID,
				Request:    t.Request,
				SpecReview: t.SpecReviewID,
				SHA:        t.SHA,
				Status:     "done",
				Summary:    SanitizeSummary(t.Title, sensitive),
			})
		}
		if prevStatus != "failed" && t.Status == "failed" {
			consider(taskID, 1, Event{
				Seq:        in.Seq,
				AtMs:       in.AtMs,
				Kind:       KindTaskFailed,
				Project:    t.Project,
				Task:       taskID,
				Request:    t.Request,
				SpecReview: t.SpecReviewID,
				SHA:        t.SHA,
				Status:     "failed",
				Summary:    SanitizeSummary(nonEmptyOr(t.Feedback, t.Title), sensitive),
			})
		}
		if prevStatus != "waiting_owner" && t.Status == "waiting_owner" {
			consider(taskID, 4, Event{
				Seq:        in.Seq,
				AtMs:       in.AtMs,
				Kind:       KindTaskWaitingOwner,
				Project:    t.Project,
				Task:       taskID,
				Request:    t.Request,
				SpecReview: t.SpecReviewID,
				SHA:        t.SHA,
				Status:     "waiting_owner",
				Summary:    SanitizeSummary(nonEmptyOr(t.Feedback, t.Title), sensitive),
			})
		}
	}

	// 2. Question-sourced competing facts (sorted by question ID for deterministic tie-breaking).
	for _, qKey := range slices.Sorted(maps.Keys(in.DeltaQuestions)) {
		q := in.DeltaQuestions[qKey]
		if q.Status != "open" {
			continue
		}
		var kind string
		var prio int
		switch {
		case q.Kind == "decision" && strings.HasPrefix(q.Text, "REWORK_LIMIT"):
			kind = KindReworkLimit
			prio = 2
		case q.Kind == "red_stop" || q.Kind == "release_confirm":
			kind = KindRedStop
			prio = 3
		default:
			continue
		}
		t := taskAtSeq(in, q.Task)
		project := q.Project
		if project == "" {
			project = t.Project
		}
		sha := q.SHA
		if sha == "" {
			sha = t.SHA
		}
		consider(q.Task, prio, Event{
			Seq:        in.Seq,
			AtMs:       in.AtMs,
			Kind:       kind,
			Project:    project,
			Task:       q.Task,
			Request:    t.Request,
			SpecReview: t.SpecReviewID,
			SHA:        sha,
			Status:     q.Status,
			Summary:    SanitizeSummary(q.Text, sensitive),
		})
	}

	for _, taskID := range slices.Sorted(maps.Keys(winners)) {
		events = append(events, winners[taskID].event)
	}

	if len(events) == 0 {
		return nil
	}

	// 3. Deterministic intra-transaction ordering by (project, kind_rank, entity_id).
	slices.SortFunc(events, func(a, b Event) int {
		if c := strings.Compare(a.Project, b.Project); c != 0 {
			return c
		}
		if c := cmp.Compare(kindRank(a.Kind), kindRank(b.Kind)); c != 0 {
			return c
		}
		return strings.Compare(eventEntityID(a), eventEntityID(b))
	})

	for i := range events {
		events[i].Seq = in.Seq
		events[i].Idx = i
		events[i].Cursor = fmt.Sprintf("%d:%d", in.Seq, i)
	}
	return events
}

func taskAtSeq(in TxInput, taskID string) TaskFact {
	if taskID == "" {
		return TaskFact{}
	}
	if t, ok := in.DeltaTasks[taskID]; ok {
		return t
	}
	return in.StateTasks[taskID]
}

// BuildBootstrapResponse builds a canonical bootstrap Response capped at MaxPayloadBytes.
// recent must be in ascending cursor order and already bounded to <= min(limit, MaxRecentEvents).
func BuildBootstrapResponse(headSeq int64, headCount int, recent []Event) Response {
	return BuildBootstrapAt(headSeq, BootstrapCursor(headSeq, headCount), recent)
}

// BuildBootstrapAt applies the same size cap with an explicit durable resume
// boundary. The cursor's ordinal can be wider than the silent head's "0".
func BuildBootstrapAt(headSeq int64, nextCur Cursor, recent []Event) Response {
	if recent == nil {
		recent = []Event{}
	}
	makeResp := func(slice []Event) Response {
		out := make([]Event, len(slice))
		copy(out, slice)
		return Response{
			Cursor:       "0:0",
			NextCursor:   nextCur.String(),
			HeadSeq:      headSeq,
			HasMore:      false,
			Events:       []Event{},
			RecentEvents: out,
		}
	}
	resp := makeResp(recent)
	raw, err := json.Marshal(resp)
	if err == nil && len(raw) <= MaxPayloadBytes {
		return resp
	}
	// Keep the longest suffix (latest display events) that fits within MaxPayloadBytes.
	lo, hi := 1, len(recent)
	best := len(recent)
	for lo <= hi {
		mid := lo + (hi-lo)/2
		cand := makeResp(recent[mid:])
		if b, mErr := json.Marshal(cand); mErr == nil && len(b) <= MaxPayloadBytes {
			best = mid
			hi = mid - 1
		} else {
			lo = mid + 1
		}
	}
	return makeResp(recent[best:])
}

// BuildIncrementalResponse builds a canonical non-bootstrap Response capped at
// MaxPayloadBytes on a clean event boundary.
func BuildIncrementalResponse(after Cursor, headSeq int64, events []Event, hasMoreAfterLimit bool) Response {
	afterStr := after.String()
	if len(events) == 0 {
		return Response{
			Cursor:       afterStr,
			NextCursor:   afterStr,
			HeadSeq:      headSeq,
			HasMore:      false,
			Events:       []Event{},
			RecentEvents: []Event{},
		}
	}
	makeCand := func(prefix []Event, hasMore bool) Response {
		out := make([]Event, len(prefix))
		copy(out, prefix)
		nextCur := afterStr
		if len(out) > 0 {
			nextCur = out[len(out)-1].Cursor
		}
		return Response{
			Cursor:       afterStr,
			NextCursor:   nextCur,
			HeadSeq:      headSeq,
			HasMore:      hasMore,
			Events:       out,
			RecentEvents: []Event{},
		}
	}
	full := makeCand(events, hasMoreAfterLimit)
	if raw, err := json.Marshal(full); err == nil && len(raw) <= MaxPayloadBytes {
		return full
	}
	// Binary search the largest prefix fitting within MaxPayloadBytes.
	// Because len(prefix) < len(events), at least one additional event remains -> HasMore=true.
	lo, hi := 0, len(events)-1
	best := 0
	for lo <= hi {
		mid := lo + (hi-lo)/2
		cand := makeCand(events[:mid], true)
		if raw, err := json.Marshal(cand); err == nil && len(raw) <= MaxPayloadBytes {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return makeCand(events[:best], true)
}
