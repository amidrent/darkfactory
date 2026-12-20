package book

import (
	"context"
	"database/sql"
	"df3/internal/notify"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
)

type queryContext interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// eventsIndex owns its replay state independently of Book.live. Only sequences
// with projected events need a count; the slice is ordered by (Seq, Idx).
type eventsIndex struct {
	s      State
	last   int64
	head   string
	events []notify.Event
	counts map[int64]int
	schema int // schema_version at verification, independent of Book.replay
}

func validCursorShape(seq int64, idx int) bool {
	return seq >= 0 && idx >= 0 && (seq != 0 || idx == 0)
}

// EventsSince extends the verified projection through the current head and
// returns a <=64 KiB page strictly after the cursor, or the bootstrap suffix.
func (b *Book) EventsSince(afterSeq int64, afterIdx int, limit int) (notify.Response, error) {
	if b == nil || b.db == nil {
		return notify.Response{}, ErrDenied
	}
	if limit <= 0 {
		return notify.Response{}, notify.ErrInvalidLimit
	}
	limit = min(limit, notify.MaxLimit)
	if !validCursorShape(afterSeq, afterIdx) {
		return notify.Response{}, notify.ErrInvalidCursor
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.syncEventsIndexLocked(context.Background()); err != nil {
		return notify.Response{}, err
	}
	idx := b.events
	headSeq := int64(idx.s.Seq)
	after := notify.Cursor{Seq: afterSeq, Idx: afterIdx}
	// Both notify builders copy the selected events into caller-owned slices.
	if after.IsBootstrap() {
		n := min(limit, notify.MaxRecentEvents, len(idx.events))
		return notify.BuildBootstrapResponse(headSeq, idx.counts[headSeq], idx.events[len(idx.events)-n:]), nil
	}
	if !notify.ValidCursorForSeq(after, headSeq, idx.counts[afterSeq]) {
		return notify.Response{}, notify.ErrInvalidCursor
	}
	start := sort.Search(len(idx.events), func(i int) bool {
		ev := idx.events[i]
		return ev.Seq > afterSeq || (ev.Seq == afterSeq && ev.Idx > afterIdx)
	})
	end := min(start+limit, len(idx.events))
	return notify.BuildIncrementalResponse(after, headSeq, idx.events[start:end], end < len(idx.events)), nil
}

// EventsSinceFile opens an existing regular 0600 SQLite WAL Book in read-only
// query_only mode and executes EventsSince without mutating or creating files.
func EventsSinceFile(ctx context.Context, path string, afterSeq int64, afterIdx int, limit int) (notify.Response, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return notify.Response{}, err
	}
	fi, err := os.Lstat(abs)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 {
		return notify.Response{}, errors.New("unsafe database")
	}
	uri := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return notify.Response{}, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return eventsSinceQuery(ctx, db, afterSeq, afterIdx, limit)
}

// InspectCursor validates a cursor against the same verified projection used
// by EventsSince. A well-formed but out-of-range cursor still gets a bootstrap.
func (b *Book) InspectCursor(seq int64, idx int) (headSeq int64, bootstrap notify.Cursor, err error) {
	if b == nil || b.db == nil {
		return 0, notify.Cursor{}, ErrDenied
	}
	if !validCursorShape(seq, idx) {
		return 0, notify.Cursor{}, notify.ErrInvalidCursor
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.syncEventsIndexLocked(context.Background()); err != nil {
		return 0, notify.Cursor{}, err
	}
	headSeq = int64(b.events.s.Seq)
	bootstrap = notify.BootstrapCursor(headSeq, b.events.counts[headSeq])
	if !notify.ValidCursorForSeq(notify.Cursor{Seq: seq, Idx: idx}, headSeq, b.events.counts[seq]) {
		return headSeq, bootstrap, notify.ErrInvalidCursor
	}
	return headSeq, bootstrap, nil
}

func eventRows(ctx context.Context, db queryContext, after int) (*sql.Rows, error) {
	const query = `SELECT seq,ts,entity_type,entity_id,event_kind,payload_json,sha256_prev,sha256 FROM book_events`
	if after == 0 {
		// A genesis scan must also reject any non-positive sequence numbers.
		return db.QueryContext(ctx, query+` ORDER BY seq`)
	}
	return db.QueryContext(ctx, query+` WHERE seq > ? ORDER BY seq`, after)
}

// syncEventsIndexLocked runs under b.mu. Check the prefix and read the tail in
// one SQLite snapshot, without taking the writer lock on an immediate-mode DB.
func (b *Book) syncEventsIndexLocked(ctx context.Context) error {
	idx := b.events
	b.events = nil // publish only after a complete scan; applyPatch mutates maps
	tx, err := b.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// The head hash alone cannot reveal an edit to an earlier payload. A
	// dropped (even subsequently restored) append-only trigger changes the
	// schema version. Never reuse a prefix while any guard is missing.
	var schema int
	var guarded bool
	if err := tx.QueryRowContext(ctx, `SELECT schema_version,
		(SELECT count(*) = 3 FROM sqlite_schema WHERE type='trigger' AND tbl_name='book_events'
		 AND name IN ('sequential','immutable','permanent')) FROM pragma_schema_version`).Scan(&schema, &guarded); err != nil {
		return err
	}
	if idx != nil && idx.s.Seq > 0 {
		var hash string
		err := tx.QueryRowContext(ctx, `SELECT sha256 FROM book_events WHERE seq = ?`, idx.s.Seq).Scan(&hash)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err != nil || hash != idx.head || !guarded || schema != idx.schema {
			idx = nil
		}
	}
	if idx == nil {
		idx = &eventsIndex{counts: make(map[int64]int)}
	}
	idx.schema = schema
	rows, err := eventRows(ctx, tx, idx.s.Seq)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		evts, err := idx.advance(rows, true)
		if err != nil {
			return err
		}
		if len(evts) > 0 {
			idx.events = append(idx.events, evts...)
			idx.counts[int64(idx.s.Seq)] = len(evts)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	b.events = idx
	return nil
}

func toTaskFact(key string, t Task) notify.TaskFact {
	id := t.ID
	if id == "" {
		id = key
	}
	return notify.TaskFact{
		ID:           id,
		Project:      t.Project,
		Request:      t.Request,
		SpecReviewID: t.SpecReviewID,
		SHA:          t.SHA,
		Status:       t.Status,
		Title:        t.Title,
		Feedback:     t.Feedback,
		FastTrack:    t.FastTrack,
	}
}

func toQuestionFact(key string, q Question) notify.QuestionFact {
	id := q.ID
	if id == "" {
		id = key
	}
	return notify.QuestionFact{
		ID:      id,
		Task:    q.Task,
		Project: q.Project,
		Kind:    q.Kind,
		Text:    q.Text,
		SHA:     q.SHA,
		Status:  q.Status,
	}
}

func toSpecReviewFact(key string, sr SpecReview) notify.SpecReviewFact {
	id := sr.ID
	if id == "" {
		id = key
	}
	return notify.SpecReviewFact{
		ID:      id,
		CaseID:  sr.CaseID,
		Project: sr.Project,
		Round:   sr.Round,
		Status:  sr.Status,
		Summary: sr.Summary,
	}
}

func buildTxInput(seq int64, atMs int64, prevExisted map[string]bool, prevStatus map[string]string, stateAtSeq State, patch State) notify.TxInput {
	in := notify.TxInput{
		Seq:             seq,
		AtMs:            atMs,
		PrevTaskExisted: prevExisted,
		PrevTaskStatus:  prevStatus,
	}
	if len(patch.Tasks) > 0 {
		in.DeltaTasks = make(map[string]notify.TaskFact, len(patch.Tasks))
		for k, t := range patch.Tasks {
			in.DeltaTasks[k] = toTaskFact(k, t)
		}
	}
	if len(patch.Questions) > 0 {
		in.DeltaQuestions = make(map[string]notify.QuestionFact, len(patch.Questions))
		in.StateTasks = make(map[string]notify.TaskFact, len(patch.Questions))
		for k, q := range patch.Questions {
			in.DeltaQuestions[k] = toQuestionFact(k, q)
			if q.Task != "" {
				if t, ok := stateAtSeq.Tasks[q.Task]; ok {
					in.StateTasks[q.Task] = toTaskFact(q.Task, t)
				}
			}
		}
	}
	if len(patch.SpecReviews) > 0 {
		in.DeltaSpecReviews = make(map[string]notify.SpecReviewFact, len(patch.SpecReviews))
		for k, sr := range patch.SpecReviews {
			in.DeltaSpecReviews[k] = toSpecReviewFact(k, sr)
		}
	}
	return in
}

func eventsSinceQuery(ctx context.Context, db queryContext, afterSeq int64, afterIdx int, limit int) (notify.Response, error) {
	if limit <= 0 {
		return notify.Response{}, notify.ErrInvalidLimit
	}
	if limit > notify.MaxLimit {
		limit = notify.MaxLimit
	}
	if !validCursorShape(afterSeq, afterIdx) {
		return notify.Response{}, notify.ErrInvalidCursor
	}
	isBootstrap := afterSeq == 0 && afterIdx == 0
	recentCap := min(limit, notify.MaxRecentEvents)

	rows, err := eventRows(ctx, db, 0)
	if err != nil {
		return notify.Response{}, err
	}
	defer rows.Close()

	var (
		replay            eventsIndex
		headSeqCount      int
		afterSeqCount     int
		recent            []notify.Event
		collected         []notify.Event
		hasMoreAfterLimit bool
	)

	for rows.Next() {
		seq64 := int64(replay.s.Seq) + 1
		evts, err := replay.advance(rows, seq64 >= afterSeq && !hasMoreAfterLimit)
		if err != nil {
			return notify.Response{}, err
		}

		if isBootstrap {
			headSeqCount = len(evts)
			if len(evts) > 0 && recentCap > 0 {
				recent = append(recent, evts...)
				if len(recent) > recentCap {
					trimmed := make([]notify.Event, recentCap)
					copy(trimmed, recent[len(recent)-recentCap:])
					recent = trimmed
				}
			}
		} else if seq64 == afterSeq {
			afterSeqCount = len(evts)
			for _, ev := range evts {
				if ev.Idx > afterIdx {
					if len(collected) < limit {
						collected = append(collected, ev)
					} else {
						hasMoreAfterLimit = true
					}
				}
			}
		} else if seq64 > afterSeq && !hasMoreAfterLimit {
			for _, ev := range evts {
				if len(collected) < limit {
					collected = append(collected, ev)
				} else {
					hasMoreAfterLimit = true
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return notify.Response{}, err
	}

	headSeq := int64(replay.s.Seq)
	if isBootstrap {
		return notify.BuildBootstrapResponse(headSeq, headSeqCount, recent), nil
	}
	afterCur := notify.Cursor{Seq: afterSeq, Idx: afterIdx}
	if !notify.ValidCursorForSeq(afterCur, headSeq, afterSeqCount) {
		return notify.Response{}, notify.ErrInvalidCursor
	}
	return notify.BuildIncrementalResponse(afterCur, headSeq, collected, hasMoreAfterLimit), nil
}

// advance verifies and applies one row. Stateless file reads can skip projection
// outside the requested page, but must still verify and apply every patch.
func (idx *eventsIndex) advance(rows *sql.Rows, project bool) ([]notify.Event, error) {
	var seq int
	var m Mark
	var typ, prev, hash string
	var p []byte
	if err := rows.Scan(&seq, &m.At, &typ, &m.ID, &m.Kind, &p, &prev, &hash); err != nil {
		return nil, fmt.Errorf("%w: scan: %v", notify.ErrBookCorrupt, err)
	}
	if seq != idx.s.Seq+1 || m.At <= idx.last || prev != idx.head || digest(seq, m, typ, prev, p) != hash {
		return nil, fmt.Errorf("%w: broken book chain at seq %d", notify.ErrBookCorrupt, seq)
	}
	_, patch, err := decodePatch(p)
	if err != nil {
		return nil, fmt.Errorf("%w: decode seq %d: %v", notify.ErrBookCorrupt, seq, err)
	}

	var prevExisted map[string]bool
	var prevStatus map[string]string
	if project && len(patch.Tasks) > 0 {
		prevExisted = make(map[string]bool, len(patch.Tasks))
		prevStatus = make(map[string]string, len(patch.Tasks))
		for k, t := range patch.Tasks {
			id := t.ID
			if id == "" {
				id = k
			}
			if old, ok := idx.s.Tasks[id]; ok {
				prevExisted[id] = true
				prevStatus[id] = old.Status
			}
		}
	}
	if err := applyPatch(&idx.s, patch); err != nil {
		return nil, fmt.Errorf("%w: apply seq %d: %v", notify.ErrBookCorrupt, seq, err)
	}
	var evts []notify.Event
	if project && (len(patch.Tasks) > 0 || len(patch.Questions) > 0 || len(patch.SpecReviews) > 0) {
		txIn := buildTxInput(int64(seq), m.At, prevExisted, prevStatus, idx.s, patch)
		evts = notify.ProjectTx(txIn, Sensitive)
	}
	idx.s.Seq = seq
	idx.s.Last = m.At
	idx.last = m.At
	idx.head = hash
	if seq%256 == 0 {
		trim(idx.s, idx.last)
	}
	return evts, nil
}
