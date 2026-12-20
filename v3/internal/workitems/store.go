// Package workitems implements the standalone, hub-owned df-items tracker.
package workitems

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

const (
	databaseName   = "work-items.db"
	checkbackDelay = 72 * time.Hour
	schema         = `
CREATE TABLE IF NOT EXISTS items (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 project TEXT NOT NULL, title TEXT NOT NULL, done_means TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('open','in_progress','waiting','needs_you','done','cancelled')),
 version INTEGER NOT NULL DEFAULT 1,
 waiting_note TEXT, waiting_since_utc TEXT, waiting_wake_ref TEXT, waiting_checkback_acked_utc TEXT,
 created_utc TEXT NOT NULL, updated_utc TEXT NOT NULL, closed_utc TEXT, close_reason TEXT
);
CREATE TABLE IF NOT EXISTS item_links (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 item_id INTEGER NOT NULL REFERENCES items(id),
 kind TEXT NOT NULL CHECK(kind IN ('bb_thread','hc_worker','df3_task','pr_url','artifact_path','handoff_id','owner_interaction')),
 ref TEXT NOT NULL, created_utc TEXT NOT NULL,
 UNIQUE(item_id, kind, ref)
);
CREATE TABLE IF NOT EXISTS item_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 item_id INTEGER NOT NULL REFERENCES items(id),
 actor TEXT NOT NULL, event_kind TEXT NOT NULL, payload_json TEXT NOT NULL, created_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_by_item ON item_events(item_id, seq);
CREATE TRIGGER IF NOT EXISTS events_no_update BEFORE UPDATE ON item_events
 BEGIN SELECT RAISE(ABORT, 'item events are append-only'); END;
CREATE TRIGGER IF NOT EXISTS events_no_delete BEFORE DELETE ON item_events
 BEGIN SELECT RAISE(ABORT, 'item events are append-only'); END;
CREATE TABLE IF NOT EXISTS idempotency_keys (
 key TEXT PRIMARY KEY, command TEXT NOT NULL, request_sha256 TEXT NOT NULL,
 response_json TEXT NOT NULL, created_utc TEXT NOT NULL
);
PRAGMA user_version=1;`
)

// Item is the mutation response and the row returned by list. Nullable fields
// are never omitted: consumers must be able to distinguish a cleared clock.
type Item struct {
	ID                       int64   `json:"id"`
	Project                  string  `json:"project"`
	Title                    string  `json:"title"`
	DoneMeans                string  `json:"done_means"`
	Status                   string  `json:"status"`
	Version                  int64   `json:"version"`
	WaitingNote              *string `json:"waiting_note"`
	WaitingSinceUTC          *string `json:"waiting_since_utc"`
	WaitingWakeRef           *string `json:"waiting_wake_ref"`
	WaitingCheckbackAckedUTC *string `json:"waiting_checkback_acked_utc"`
	CreatedUTC               string  `json:"created_utc"`
	UpdatedUTC               string  `json:"updated_utc"`
	ClosedUTC                *string `json:"closed_utc"`
	CloseReason              *string `json:"close_reason"`
}

type Link struct {
	ID         int64  `json:"id"`
	ItemID     int64  `json:"item_id"`
	Kind       string `json:"kind"`
	Ref        string `json:"ref"`
	CreatedUTC string `json:"created_utc"`
}

type Event struct {
	Seq         int64          `json:"seq"`
	ItemID      int64          `json:"item_id"`
	Actor       string         `json:"actor"`
	EventKind   string         `json:"event_kind"`
	PayloadJSON jsontext.Value `json:"payload_json"`
	CreatedUTC  string         `json:"created_utc"`
}

type Detail struct {
	Item
	Links  []Link  `json:"links"`
	Events []Event `json:"events"`
}

var (
	unsafePath      = &Error{Code: "unsafe_path", Message: "unsafe work item state directory or database", ExitCode: 5}
	versionConflict = &Error{Code: "version_conflict", Message: "item changed; refresh the expected version", ExitCode: 4}
)

// Walk from / without following even an intermediate symlink. Only create
// missing components; never repair an existing directory's permissions.
func openDir(path string) (int, error) {
	const flags = unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_RDONLY
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return -1, unsafePath
	}
	for part := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		next, err := unix.Openat(fd, part, flags, 0)
		if err == unix.ENOENT {
			if err = unix.Mkdirat(fd, part, 0700); err == nil || err == unix.EEXIST {
				next, err = unix.Openat(fd, part, flags, 0)
			}
		}
		unix.Close(fd)
		if err != nil {
			return -1, unsafePath
		}
		fd = next
	}
	return fd, nil
}

func privateFile(st *unix.Stat_t) bool {
	return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Mode&07777 == 0600 &&
		st.Nlink == 1 && st.Uid == uint32(os.Geteuid())
}

func safeSidecars(dir int) bool {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if !safeSidecar(dir, databaseName+suffix) {
			return false
		}
	}
	return true
}

func safeSidecar(dir int, name string) bool {
	// The last SQLite close can unlink a sidecar during fstatat. Discard
	// that stale observation, never accept a linked file with nlink != 1.
	for range 3 {
		var st unix.Stat_t
		err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == unix.ENOENT {
			return true
		}
		if err != nil {
			return false
		}
		if st.Nlink != 0 {
			return privateFile(&st)
		}
	}
	return false
}

func safeDirectory(dir int, path string) bool {
	var opened, named unix.Stat_t
	return unix.Fstat(dir, &opened) == nil && unix.Lstat(path, &named) == nil &&
		opened.Ino == named.Ino && opened.Dev == named.Dev && opened.Mode&07777 == 0700 &&
		opened.Uid == uint32(os.Geteuid()) && safeSidecars(dir)
}

// SQLite's first conversion to WAL can return SQLITE_BUSY immediately when
// concurrent openers both try to upgrade a shared lock. Serialize only the
// bootstrap, not the commands (especially not probes), on the private dirfd.
func lockBootstrap(ctx context.Context, dir int) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		err := unix.Flock(dir, unix.LOCK_EX|unix.LOCK_NB)
		if err != unix.EWOULDBLOCK {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Pin the validated inode through SQLite close. O_PATH avoids releasing another
// SQLite connection's process-wide record locks by closing a second data fd.
func pinDatabase(dir int) (int, error) {
	const flags = unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(dir, databaseName, flags|unix.O_CREAT|unix.O_EXCL|unix.O_RDWR, 0600)
	if err == nil {
		unix.Close(fd) // still under the bootstrap lock, before SQLite opens
	} else if err != unix.EEXIST {
		return -1, unsafePath
	}
	fd, err = unix.Openat(dir, databaseName, flags|unix.O_PATH, 0)
	if err != nil {
		return -1, unsafePath
	}
	return fd, nil
}

type store struct {
	cfg      Config
	db       *sql.DB
	projects map[string]bool
	path     string
	dir, pin int
}

func (s *store) safe() bool {
	var opened, named unix.Stat_t
	return safeDirectory(s.dir, s.path) && unix.Fstat(s.pin, &opened) == nil && privateFile(&opened) &&
		unix.Fstatat(s.dir, databaseName, &named, unix.AT_SYMLINK_NOFOLLOW) == nil && privateFile(&named) &&
		opened.Ino == named.Ino && opened.Dev == named.Dev
}

func (c Config) local(ctx context.Context, r Request) ([]byte, error) {
	if !filepath.IsAbs(c.HomeDir) || filepath.Clean(c.HomeDir) != c.HomeDir {
		return nil, unsafePath
	}
	projects, err := loadProjects(filepath.Join(c.HomeDir, ".config", "df3", "fleet-prod.yaml"))
	if err != nil {
		return nil, err
	}
	s := store{cfg: c, projects: projects, path: filepath.Join(c.HomeDir, ".local", "state", "darkfactory"), pin: -1}
	s.dir, err = openDir(s.path)
	if err != nil {
		return nil, err
	}
	defer s.close()
	if err := s.open(ctx); err != nil {
		return nil, err
	}
	switch r.Command {
	case "show":
		return s.show(ctx, r.ID)
	case "list":
		return s.list(ctx, r)
	default:
		return s.mutate(ctx, r)
	}
}

func (s *store) close() {
	if s.db != nil {
		s.db.Close()
	}
	if s.pin >= 0 {
		unix.Close(s.pin)
	}
	unix.Close(s.dir)
}

func (s *store) open(ctx context.Context) error {
	if err := lockBootstrap(ctx, s.dir); err != nil {
		return err
	}
	defer unix.Flock(s.dir, unix.LOCK_UN)
	if !safeDirectory(s.dir, s.path) {
		return unsafePath
	}
	var err error
	s.pin, err = pinDatabase(s.dir)
	if err != nil {
		return err
	}
	if !s.safe() {
		return unsafePath
	}
	// mode=rw prevents SQLite from creating a replacement. The DSN applies
	// these settings to every connection; BeginTx for writes is BEGIN IMMEDIATE.
	uri := url.URL{Scheme: "file", Path: filepath.Join(s.path, databaseName),
		RawQuery: "mode=rw&_txlock=immediate&_busy_timeout=5000&_foreign_keys=on"}
	s.db, err = sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	s.db.SetMaxOpenConns(1)
	return s.initialize(ctx)
}

func (s *store) initialize(ctx context.Context) error {
	var file, mode string
	if err := s.db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file); err != nil {
		return err
	}
	if file != filepath.Join(s.path, databaseName) || !s.safe() {
		return unsafePath
	}
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode=WAL`).Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return errors.New("work item database requires WAL")
	}
	var version int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if !s.safe() {
		return unsafePath
	}
	switch version {
	case 0:
		return s.createSchema(ctx)
	case 1:
		return nil
	default:
		return errors.New("unsupported work item schema")
	}
}

func (s *store) createSchema(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	if !s.safe() {
		return unsafePath
	}
	return tx.Commit()
}

func (s *store) now() time.Time {
	if s.cfg.Now != nil {
		return s.cfg.Now().UTC()
	}
	return time.Now().UTC()
}

const itemColumns = `id, project, title, done_means, status, version,
 waiting_note, waiting_since_utc, waiting_wake_ref, waiting_checkback_acked_utc,
 created_utc, updated_utc, closed_utc, close_reason`

func scanItem(row interface{ Scan(...any) error }) (Item, error) {
	var i Item
	err := row.Scan(&i.ID, &i.Project, &i.Title, &i.DoneMeans, &i.Status, &i.Version,
		&i.WaitingNote, &i.WaitingSinceUTC, &i.WaitingWakeRef, &i.WaitingCheckbackAckedUTC,
		&i.CreatedUTC, &i.UpdatedUTC, &i.ClosedUTC, &i.CloseReason)
	return i, err
}

func getItem(ctx context.Context, tx *sql.Tx, id int64) (Item, error) {
	i, err := scanItem(tx.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM items WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return Item{}, invalid("unknown item ID")
	}
	return i, err
}

func getLinks(ctx context.Context, tx *sql.Tx, id int64) ([]Link, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, item_id, kind, ref, created_utc FROM item_links WHERE item_id=? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var links []Link
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.ID, &l.ItemID, &l.Kind, &l.Ref, &l.CreatedUTC); err != nil {
			return nil, err
		}
		links = append(links, l)
	}
	return links, rows.Err()
}

func getEvents(ctx context.Context, tx *sql.Tx, id int64) ([]Event, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq, item_id, actor, event_kind, payload_json, created_utc
 FROM item_events WHERE item_id=? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []Event
	for rows.Next() {
		var e Event
		var payload string
		if err := rows.Scan(&e.Seq, &e.ItemID, &e.Actor, &e.EventKind, &payload, &e.CreatedUTC); err != nil {
			return nil, err
		}
		e.PayloadJSON = jsontext.Value(payload)
		events = append(events, e)
	}
	return events, rows.Err()
}

func (s *store) show(ctx context.Context, id int64) ([]byte, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var d Detail
	if d.Item, err = getItem(ctx, tx, id); err != nil {
		return nil, err
	}
	if d.Links, err = getLinks(ctx, tx, id); err != nil {
		return nil, err
	}
	if d.Events, err = getEvents(ctx, tx, id); err != nil {
		return nil, err
	}
	return json.Marshal(d)
}

func (s *store) list(ctx context.Context, r Request) ([]byte, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+itemColumns+` FROM items
 WHERE (?1='' OR project=?1) AND (?2='' OR instr(',' || ?2 || ',', ',' || status || ',')>0)
 AND (NOT ?3 OR (status='waiting' AND waiting_checkback_acked_utc IS NULL)) ORDER BY id`,
		r.Project, r.Status, r.DueWaiting)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.now()
	var items []Item
	for rows.Next() {
		item, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		if !r.DueWaiting || item.due(now) {
			items = append(items, item)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return json.Marshal(items)
}

func (i Item) due(now time.Time) bool {
	if i.WaitingWakeRef != nil {
		kind, stamp, _ := strings.Cut(*i.WaitingWakeRef, ":")
		if kind == "timer" || kind == "checkback" {
			if deadline, ok := parseUTC(stamp); ok {
				return !now.Before(deadline)
			}
		}
	}
	if i.WaitingSinceUTC == nil {
		return false
	}
	since, err := time.Parse(time.RFC3339Nano, *i.WaitingSinceUTC)
	return err == nil && !now.Before(since.Add(checkbackDelay))
}

// time.Parse alone also accepts single-digit hours and comma fractions, which
// are not RFC3339. A malformed timer is a custom ref with the 72-hour fallback.
var extendedUTC = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|\+00:00)$`)

func parseUTC(stamp string) (time.Time, bool) {
	const basic = "20060102T150405Z"
	if len(stamp) == len(basic) {
		t, err := time.Parse(basic, stamp)
		return t, err == nil
	}
	if !extendedUTC.MatchString(stamp) {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, stamp)
	return t, err == nil
}

// A mutation's input digest never includes computed timestamps, probe results
// or the resulting version. A failed attempt leaves no reservation of its key.
type mutation struct {
	Request
	digest   string
	checked  []Link
	blocked  error
	bypassed []string
	now      time.Time
	at       string
}

func (s *store) mutate(ctx context.Context, r Request) ([]byte, error) {
	payload, err := json.Marshal(r)
	if err != nil {
		return nil, invalid("invalid request encoding")
	}
	m := mutation{Request: r, digest: fmt.Sprintf("%x", sha256.Sum256(payload))}
	if r.Command == "done" && !r.Force {
		if reply, err := m.snapshot(ctx, s.db); reply != nil || err != nil {
			return reply, err
		}
		// Never hold a SQLite transaction while waiting on an external probe.
		m.blocked = s.cfg.checkBlockers(ctx, m.checked)
	}
	return s.write(ctx, &m)
}

func (s *store) write(ctx context.Context, m *mutation) ([]byte, error) {
	if !s.safe() {
		return nil, unsafePath
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if reply, err := m.replay(ctx, tx); reply != nil || err != nil {
		return reply, err
	}
	if m.Command == "add" && !s.projects[m.Project] {
		return nil, &Error{Code: "unknown_project", Message: "project not in fleet or hub allowlist", ExitCode: 2}
	}
	m.now = s.now()
	m.at = m.now.Format(time.RFC3339Nano)
	item, err := m.apply(ctx, tx)
	if err != nil {
		return nil, err
	}
	reply, err := m.record(ctx, tx, item)
	if err != nil {
		return nil, err
	}
	if !s.safe() {
		return nil, unsafePath
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return reply, nil
}

func (m *mutation) replay(ctx context.Context, tx *sql.Tx) ([]byte, error) {
	if m.IdempotencyKey == "" {
		return nil, nil
	}
	var command, digest, reply string
	err := tx.QueryRowContext(ctx, `SELECT command, request_sha256, response_json FROM idempotency_keys WHERE key=?`,
		m.IdempotencyKey).Scan(&command, &digest, &reply)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if command != m.Command || digest != m.digest {
		return nil, &Error{Code: "idempotency_conflict", Message: "key already committed for a different request", ExitCode: 4}
	}
	return []byte(reply), nil
}

// The read snapshot allows a completed done to replay without re-probing. The
// writer repeats replay and current checks after any intervening commits.
func (m *mutation) snapshot(ctx context.Context, db *sql.DB) ([]byte, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if reply, err := m.replay(ctx, tx); reply != nil || err != nil {
		return reply, err
	}
	if _, err := m.current(ctx, tx); err != nil {
		return nil, err
	}
	m.checked, err = getLinks(ctx, tx, m.ID)
	return nil, err
}

func (m *mutation) current(ctx context.Context, tx *sql.Tx) (Item, error) {
	i, err := getItem(ctx, tx, m.ID)
	if err != nil || m.Command == "comment" {
		return i, err
	}
	if i.Version != m.ExpectedVersion {
		return Item{}, versionConflict
	}
	if terminal(i.Status) && m.Command != "reopen" {
		return Item{}, &Error{Code: "item_terminal", Message: "reopen the item before changing it", ExitCode: 2}
	}
	if m.Command == "reopen" && !terminal(i.Status) {
		return Item{}, invalid("only terminal items can be reopened")
	}
	return i, nil
}

func (m *mutation) apply(ctx context.Context, tx *sql.Tx) (Item, error) {
	if m.Command == "add" {
		return scanItem(tx.QueryRowContext(ctx, `INSERT INTO items(project,title,done_means,status,created_utc,updated_utc)
 VALUES(?,?,?,'open',?,?) RETURNING `+itemColumns, m.Project, m.Title, m.DoneMeans, m.at, m.at))
	}
	i, err := m.current(ctx, tx)
	if err != nil || m.Command == "comment" {
		return i, err
	}
	if err := m.change(ctx, tx, &i); err != nil {
		return Item{}, err
	}
	updated, err := scanItem(tx.QueryRowContext(ctx, `UPDATE items SET version=version+1, updated_utc=?, status=?,
 waiting_note=?, waiting_since_utc=?, waiting_wake_ref=?, waiting_checkback_acked_utc=?, closed_utc=?, close_reason=?
 WHERE id=? AND version=? RETURNING `+itemColumns, m.at, i.Status, i.WaitingNote, i.WaitingSinceUTC,
		i.WaitingWakeRef, i.WaitingCheckbackAckedUTC, i.ClosedUTC, i.CloseReason, m.ID, m.ExpectedVersion))
	if err == sql.ErrNoRows {
		return Item{}, versionConflict
	}
	return updated, err
}

func (m *mutation) change(ctx context.Context, tx *sql.Tx, i *Item) error {
	switch m.Command {
	case "link":
		return m.insertLink(ctx, tx)
	case "ack-checkback":
		if i.Status != "waiting" {
			return invalid("ack-checkback requires a waiting item")
		}
		i.WaitingCheckbackAckedUTC = &m.at
	case "set":
		m.transition(i, m.Status, m.Note)
	case "reopen":
		m.transition(i, "in_progress", "")
	case "done":
		if err := m.verifyLinks(ctx, tx); err != nil {
			return err
		}
		m.transition(i, "done", m.Reason)
	default:
		return invalid("unknown mutation")
	}
	return nil
}

func (m *mutation) transition(i *Item, status, reason string) {
	if status == "waiting" {
		i.WaitingNote = &m.Note
		if i.Status != "waiting" {
			i.WaitingSinceUTC, i.WaitingCheckbackAckedUTC = &m.at, nil
			wake := "checkback:" + m.now.Add(checkbackDelay).Format(time.RFC3339Nano)
			i.WaitingWakeRef = &wake
		}
		if m.WakeRef != "" {
			i.WaitingWakeRef = &m.WakeRef
		}
	} else {
		i.WaitingNote, i.WaitingSinceUTC, i.WaitingWakeRef, i.WaitingCheckbackAckedUTC = nil, nil, nil, nil
	}
	i.Status = status
	i.ClosedUTC, i.CloseReason = nil, nil
	if terminal(status) {
		i.ClosedUTC = &m.at
		if reason != "" {
			i.CloseReason = &reason
		}
	}
}

func (m *mutation) insertLink(ctx context.Context, tx *sql.Tx) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO item_links(item_id,kind,ref,created_utc) VALUES(?,?,?,?)
 ON CONFLICT(item_id,kind,ref) DO NOTHING`, m.ID, m.Kind, m.Ref, m.at)
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err == nil && count != 1 {
		return invalid("link already exists")
	}
	return err
}

func (m *mutation) verifyLinks(ctx context.Context, tx *sql.Tx) error {
	links, err := getLinks(ctx, tx, m.ID)
	if err != nil {
		return err
	}
	if !m.Force {
		if !slices.Equal(links, m.checked) {
			return versionConflict
		}
		return m.blocked
	}
	for _, link := range links {
		if link.blocker() {
			m.bypassed = append(m.bypassed, link.Kind+":"+link.Ref)
		}
	}
	return nil
}

func (m *mutation) record(ctx context.Context, tx *sql.Tx, item Item) ([]byte, error) {
	payload, err := json.Marshal(struct {
		Request
		Bypassed []string `json:"bypassed,omitempty"`
	}{m.Request, m.bypassed})
	if err != nil {
		return nil, err
	}
	kind := strings.ReplaceAll(m.Command, "-", "_")
	_, err = tx.ExecContext(ctx, `INSERT INTO item_events(item_id,actor,event_kind,payload_json,created_utc)
 VALUES(?,'df-items',?,?,?)`, item.ID, kind, string(payload), m.at)
	if err != nil {
		return nil, err
	}
	reply, err := json.Marshal(item)
	if err != nil {
		return nil, err
	}
	if m.IdempotencyKey != "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO idempotency_keys(key,command,request_sha256,response_json,created_utc)
 VALUES(?,?,?,?,?)`, m.IdempotencyKey, m.Command, m.digest, string(reply), m.at)
	}
	return reply, err
}
