package book

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"df3/internal/notify"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
)

// eventChain advances independently of decoded state during prefix verification.
type eventChain struct {
	last int64
	head string
}

// eventsIndex owns its replay state independently of Book.live. Only sequences
// with projected events need a count; the slice is ordered by (Seq, Idx).
type eventsIndex struct {
	eventChain
	s      State
	events []notify.Event
	counts map[int64]int
}

func validCursorShape(seq int64, idx int) bool {
	return seq >= 0 && idx >= 0 && (seq != 0 || idx == 0)
}

// EventsSince extends the verified projection through the current head and
// returns a <=64 KiB page strictly after the cursor, or the bootstrap suffix.
func (b *Book) EventsSince(afterSeq int64, afterIdx int, limit int) (notify.Response, error) {
	return b.EventsSinceContext(context.Background(), afterSeq, afterIdx, limit)
}

// EventsSinceContext allows cancellation while waiting for or scanning the Book.
func (b *Book) EventsSinceContext(ctx context.Context, afterSeq int64, afterIdx int, limit int) (notify.Response, error) {
	ctx, done := b.admitEventsScan(ctx)
	if done == nil {
		return notify.Response{}, ErrDenied
	}
	defer done()
	if limit <= 0 {
		return notify.Response{}, notify.ErrInvalidLimit
	}
	limit = min(limit, notify.MaxLimit)
	if !validCursorShape(afterSeq, afterIdx) {
		return notify.Response{}, notify.ErrInvalidCursor
	}
	idx, err := b.lockEventsIndex(ctx)
	if err != nil {
		return notify.Response{}, err
	}
	defer b.unlockEventsIndex()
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
	id, err := validateExistingFilePath(abs, nil)
	if err != nil {
		return notify.Response{}, errors.New("unsafe database")
	}
	db, _, err := openFileReader(abs, id)
	if err != nil {
		return notify.Response{}, err
	}
	acquireBookFDRef(id)
	defer releaseBookFDRef(id)
	defer db.Close()
	return eventsSinceQuery(ctx, db, abs, afterSeq, afterIdx, limit)
}

// Preserve modernc's optional interfaces, notably cancellation, read-only
// BeginTx and session validation on return to the pool.
type eventsSQLiteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

// Only verified readers can own an idle WAL lock. Keep them distinct from
// rejected connections and never park the wrapper (its Close takes the lock).
type retiredEventsConn struct {
	eventsSQLiteConn
	reusePath string // only after the last checkout committed successfully
	euid      int
	fence     *bookFence
	sealed    bool
}

// A parked POSIX reader still owns a live SQLite file description. Release
// its maintenance guard only after the physical reader has actually closed.
func (c retiredEventsConn) Close() error {
	if c.fence != nil {
		defer c.fence.Close()
	}
	return c.eventsSQLiteConn.Close()
}

type eventsDriverConn struct {
	retiredEventsConn
	id fileIdentity
}

func (c *eventsDriverConn) Unwrap() driver.Conn { return c.eventsSQLiteConn }

func (c *eventsDriverConn) ResetSession(ctx context.Context) error {
	c.reusePath = "" // a subsequent checkout may be canceled or discarded
	return c.eventsSQLiteConn.ResetSession(ctx)
}

func markEventsReaderIdle(conn *sql.Conn, path string) {
	if sqlite.OFDLockingEnabled() || path == "" {
		return
	}
	_ = conn.Raw(func(raw any) error {
		if dc, ok := raw.(*eventsDriverConn); ok && !dc.sealed {
			dc.reusePath = path
		}
		return nil
	})
}

// database/sql may discard a connection independently of DB.Close.
func (c *eventsDriverConn) Close() error {
	bookFDState.mu.Lock()
	if bookFDState.eventsReaders[c.id]--; bookFDState.eventsReaders[c.id] == 0 {
		delete(bookFDState.eventsReaders, c.id)
	}
	retireBookCloserLocked(c.retiredEventsConn, c.id)
	bookFDState.mu.Unlock()
	return nil
}

type eventsConnector struct {
	driver.Connector
	path   string
	id     fileIdentity
	dirID  fileIdentity
	sealed bool
}

// Repeated file polls alongside a long-lived POSIX Book must not park a
// new FD per poll. Transfer an already parked, healthy reader exclusively;
// neither failed opens nor connections discarded by the pool are eligible.
func (c eventsConnector) takeParkedReader() *eventsDriverConn {
	bookFDState.mu.Lock()
	defer bookFDState.mu.Unlock()
	closers := bookFDState.deferredClosers[c.id]
	for i, closer := range closers {
		r, ok := closer.(retiredEventsConn)
		if !ok || r.reusePath == "" || r.reusePath != c.path || r.euid != os.Geteuid() || r.fence.id != c.dirID || !r.IsValid() {
			continue
		}
		if len(closers) == 1 {
			delete(bookFDState.deferredClosers, c.id)
		} else {
			bookFDState.deferredClosers[c.id] = slices.Delete(closers, i, i+1)
		}
		bookFDState.eventsReaders[c.id]++
		r.reusePath = ""
		return &eventsDriverConn{r, c.id}
	}
	return nil
}

func (c eventsConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// This also covers standalone event, current and offline legacy reads.
	how := unix.LOCK_SH
	if c.sealed {
		how = unix.LOCK_EX // exclude all cooperating writers for immutable reads
	}
	fence, err := lockBookDir(c.path, false, how)
	if err != nil {
		return nil, err
	}
	defer func() {
		if fence != nil {
			_ = fence.Close()
		}
	}()
	if fence.id != c.dirID {
		return nil, ErrDenied
	}
	if c.sealed {
		if err := fence.checkJournal(c.path); err != nil {
			return nil, err
		}
		if sealed, err := closedBook(c.path); err != nil || !sealed {
			return nil, ErrDenied
		}
	} else if dc := c.takeParkedReader(); dc != nil {
		_, _, err := verifyEventsConn(dc, c.id)
		if _, pathErr := validateExistingFilePath(c.path, &c.id); err != nil || pathErr != nil {
			_ = dc.Close()
			return nil, ErrDenied
		}
		if err := dc.ResetSession(ctx); err != nil {
			_ = dc.Close()
			return nil, err
		}
		return dc, nil
	}
	if err := acquireBookOpenSlot(ctx, c.id); err != nil {
		return nil, err
	}
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		releaseBookOpenSlot(c.id)
		return nil, err
	}
	actual, known, err := verifyEventsConn(conn, c.id)
	if !known {
		retireUnknownBookCloserWithSlot(conn, c.id)
		return nil, err
	}
	dc, ok := conn.(eventsSQLiteConn)
	if _, pathErr := validateExistingFilePath(c.path, &c.id); err != nil || pathErr != nil || !ok {
		retireBookCloserWithSlot(conn, actual, c.id)
		return nil, ErrDenied
	}
	reader := retiredEventsConn{eventsSQLiteConn: dc, euid: os.Geteuid(), fence: fence, sealed: c.sealed}
	fence = nil // transferred to the physical reader, including deferred close
	if _, err := validateExistingDirPath(filepath.Dir(c.path), &c.dirID); err != nil {
		retireBookCloserWithSlot(reader, actual, c.id)
		return nil, ErrDenied
	}
	if c.sealed {
		if err := checkWALHeader(dc); err != nil {
			retireBookCloserWithSlot(reader, actual, c.id)
			return nil, err
		}
	}
	// DSN pragmas would run before we know which file SQLite opened.
	for _, pragma := range []string{`PRAGMA query_only=1`, `PRAGMA busy_timeout=5000`} {
		if _, err := dc.ExecContext(ctx, pragma, nil); err != nil {
			retireBookCloserWithSlot(reader, actual, c.id)
			return nil, err
		}
	}
	// Keep the inode/total budget reserved until driver.Close, but release
	// the transient unknown-inode slot as soon as identity is established.
	bookFDState.mu.Lock()
	releaseBookOpenSlotLocked(c.id)
	bookFDState.eventsReaders[actual]++
	bookFDState.mu.Unlock()
	return &eventsDriverConn{reader, actual}, nil
}

func openEventsDB(path string, id fileIdentity) (*sql.DB, error) {
	return openReadDB(path, id, false)
}

func openReadDB(path string, id fileIdentity, sealed bool) (*sql.DB, error) {
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&vfs=unix"}
	if sealed {
		uri.RawQuery += "&immutable=1"
	}
	base, err := sqlite.NewConnector(uri.String())
	if err != nil {
		return nil, err
	}
	dirID, err := validateExistingDirPath(filepath.Dir(path), nil)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(eventsConnector{base, path, id, dirID, sealed})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(0)
	db.SetConnMaxLifetime(0)
	return db, nil
}

// Admit before waiting for the scan slot so Close cancels and drains both
// queued and active readers. The caller releases admission after all defers
// in syncEventsIndex (including rollback and returning the connection).
func (b *Book) admitEventsScan(ctx context.Context) (context.Context, func()) {
	if b == nil || b.db == nil {
		return nil, nil
	}
	b.eventsDBMu.Lock()
	if b.eventsClosed {
		b.eventsDBMu.Unlock()
		return nil, nil
	}
	if b.eventsCtx == nil {
		b.eventsCtx, b.eventsCancel = context.WithCancel(context.Background())
		b.eventsSem = make(chan struct{}, 1)
	}
	b.eventsWG.Add(1)
	b.eventsDBMu.Unlock()

	scanCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(b.eventsCtx, cancel)
	return scanCtx, func() {
		stop()
		cancel()
		b.eventsWG.Done()
	}
}

func (b *Book) eventsReader() (*sql.DB, error) {
	b.eventsDBMu.Lock()
	defer b.eventsDBMu.Unlock()
	if b.eventsClosed {
		return nil, ErrDenied
	}
	if b.path == "" {
		return b.db, nil // Books constructed directly around an existing pool
	}
	if b.eventsDB == nil {
		db, err := openEventsDB(b.path, b.fileID)
		if err != nil {
			return nil, err
		}
		b.eventsDB = db
	}
	return b.eventsDB, nil
}

func (b *Book) eventsConn(ctx context.Context) (*sql.Conn, error) {
	db, err := b.eventsReader()
	if err != nil {
		return nil, err
	}
	if b.tracked {
		if err := b.checkProjectionPath(); err != nil {
			return nil, ErrDenied
		}
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if b.tracked {
		if err := conn.Raw(func(raw any) error {
			dc, ok := raw.(driver.Conn)
			if !ok {
				return driver.ErrBadConn
			}
			if _, _, err := verifyEventsConn(dc, b.fileID); err != nil {
				return driver.ErrBadConn // retire rather than repool a rejected reader
			}
			return nil
		}); err != nil {
			_ = conn.Close()
			if errors.Is(err, driver.ErrBadConn) {
				return nil, ErrDenied
			}
			return nil, err
		}
	}
	return conn, nil
}

// InspectCursor validates a cursor against the same verified projection used
// by EventsSince. A well-formed but out-of-range cursor still gets a bootstrap.
func (b *Book) InspectCursor(seq int64, idx int) (headSeq int64, bootstrap notify.Cursor, err error) {
	return b.InspectCursorContext(context.Background(), seq, idx)
}

// InspectCursorContext shares the cancellable scan and index with EventsSinceContext.
func (b *Book) InspectCursorContext(ctx context.Context, seq int64, idx int) (headSeq int64, bootstrap notify.Cursor, err error) {
	ctx, done := b.admitEventsScan(ctx)
	if done == nil {
		return 0, notify.Cursor{}, ErrDenied
	}
	defer done()
	if !validCursorShape(seq, idx) {
		return 0, notify.Cursor{}, notify.ErrInvalidCursor
	}
	index, err := b.lockEventsIndex(ctx)
	if err != nil {
		return 0, notify.Cursor{}, err
	}
	defer b.unlockEventsIndex()
	headSeq = int64(index.s.Seq)
	bootstrap = notify.BootstrapCursor(headSeq, index.counts[headSeq])
	if !notify.ValidCursorForSeq(notify.Cursor{Seq: seq, Idx: idx}, headSeq, index.counts[seq]) {
		return headSeq, bootstrap, notify.ErrInvalidCursor
	}
	return headSeq, bootstrap, nil
}

// Hold the slot until the caller has copied its response out of the index.
func (b *Book) lockEventsIndex(ctx context.Context) (*eventsIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case b.eventsSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := b.syncEventsIndex(ctx); err != nil {
		b.unlockEventsIndex()
		// A canceled transaction may also surface as sql.ErrTxDone or a driver error.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return b.events, nil
}

func (b *Book) unlockEventsIndex() { <-b.eventsSem }

func eventRows(ctx context.Context, tx *sql.Tx) (*sql.Rows, error) {
	return tx.QueryContext(ctx, `SELECT seq,ts,entity_type,entity_id,event_kind,payload_json,sha256_prev,sha256 FROM book_events ORDER BY seq`)
}

// Never trust the stored head or the schema alone. Recompute the entire chain
// without decoding any cached patches, leaving rows positioned before the tail.
func (b *Book) verifyEventsPrefix(rows *sql.Rows) (bool, error) {
	var chain eventChain
	for seq := 1; seq <= b.events.s.Seq; seq++ {
		if !rows.Next() {
			return false, rows.Err()
		}
		if _, err := chain.verify(rows, seq); err != nil {
			return false, err
		}
		if seq == 1 && b.afterEventsPrefixRow != nil {
			b.afterEventsPrefixRow()
		}
	}
	return chain == b.events.eventChain, nil
}

func (b *Book) eventTail(ctx context.Context, tx *sql.Tx) (*sql.Rows, error) {
	rows, err := eventRows(ctx, tx)
	if err != nil || b.events == nil {
		return rows, err
	}
	match, err := b.verifyEventsPrefix(rows)
	if match {
		return rows, nil
	}
	closeErr := rows.Close()
	if ctx.Err() != nil {
		return nil, ctx.Err() // the cached state has not been touched
	}
	b.events = nil
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	// A valid shorter or different chain needs a fresh replay in this snapshot.
	return eventRows(ctx, tx)
}

func (b *Book) syncEventsIndex(ctx context.Context) error {
	conn, err := b.eventsConn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if b.beforeEventsScan != nil {
		b.beforeEventsScan(ctx)
	}
	rows, err := b.eventTail(ctx, tx)
	if err != nil {
		return err
	}
	defer rows.Close()
	idx := b.events
	if idx == nil {
		idx = &eventsIndex{counts: make(map[int64]int)}
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Applying a tail patch mutates maps. Republish only after commit.
		b.events = nil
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
	if b.tracked {
		if err := b.checkProjectionPath(); err != nil {
			return ErrDenied
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	markEventsReaderIdle(conn, b.path)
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

func eventsSinceQuery(ctx context.Context, db *sql.DB, path string, afterSeq int64, afterIdx int, limit int) (notify.Response, error) {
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

	conn, err := db.Conn(ctx)
	if err != nil {
		return notify.Response{}, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return notify.Response{}, err
	}
	defer tx.Rollback()
	rows, err := eventRows(ctx, tx)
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
	if err := conn.Raw(func(raw any) error {
		dc, ok := raw.(*eventsDriverConn)
		if !ok {
			return ErrDenied
		}
		if _, err := validateExistingDirPath(filepath.Dir(path), &dc.fence.id); err != nil {
			return ErrDenied
		}
		_, err := validateExistingFilePath(path, &dc.id)
		return err
	}); err != nil {
		return notify.Response{}, err
	}
	if err := tx.Commit(); err != nil {
		return notify.Response{}, err
	}

	markEventsReaderIdle(conn, path)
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

// verify is shared by hash-only prefix checks and full replay. The returned
// payload is borrowed from rows and must be consumed before the next Next.
func (c *eventChain) verify(rows *sql.Rows, expectedSeq int) (sql.RawBytes, error) {
	var seq int
	var m Mark
	var typ, prev, hash string
	var p sql.RawBytes
	if err := rows.Scan(&seq, &m.At, &typ, &m.ID, &m.Kind, &p, &prev, &hash); err != nil {
		return nil, fmt.Errorf("%w: scan: %v", notify.ErrBookCorrupt, err)
	}
	if seq != expectedSeq || m.At <= c.last || prev != c.head || digest(seq, m, typ, prev, p) != hash {
		return nil, fmt.Errorf("%w: broken book chain at seq %d", notify.ErrBookCorrupt, seq)
	}
	c.last, c.head = m.At, hash
	return p, nil
}

// advance verifies and applies one row. Stateless file reads can skip projection
// outside the requested page, but must still verify and apply every patch.
func (idx *eventsIndex) advance(rows *sql.Rows, project bool) ([]notify.Event, error) {
	seq := idx.s.Seq + 1
	p, err := idx.verify(rows, seq)
	if err != nil {
		return nil, err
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
		txIn := buildTxInput(int64(seq), idx.last, prevExisted, prevStatus, idx.s, patch)
		evts = notify.ProjectTx(txIn, Sensitive)
	}
	idx.s.Seq = seq
	idx.s.Last = idx.last
	if seq%256 == 0 {
		trim(idx.s, idx.last)
	}
	return evts, nil
}
