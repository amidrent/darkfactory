package book

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const projectionFormat = 1

const stateDDL = `CREATE TABLE book_state(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 format INTEGER NOT NULL CHECK(format=1),
 seq INTEGER NOT NULL CHECK(seq>=0),
 head_sha256 TEXT NOT NULL CHECK((seq=0 AND head_sha256='') OR
                                 (seq>0 AND length(head_sha256)=64)),
 state_json BLOB NOT NULL,
 state_sha256 TEXT NOT NULL CHECK(length(state_sha256)=64),
 updated_at_ms INTEGER NOT NULL CHECK(updated_at_ms>=0)
) STRICT`

// These are the definitions SQLite stores for the original Book. Use the same
// manifest for creation and validation, never CREATE IF NOT EXISTS on reopen.
var eventDDL = []string{
	`CREATE TABLE book_events(seq INTEGER PRIMARY KEY,ts INTEGER NOT NULL UNIQUE,entity_type TEXT NOT NULL,entity_id TEXT NOT NULL,event_kind TEXT NOT NULL,payload_json BLOB NOT NULL,sha256_prev TEXT NOT NULL,sha256 TEXT NOT NULL)`,
	`CREATE INDEX wake ON book_events(seq) WHERE event_kind NOT IN ('dispatch','heartbeat','sample','cursor','delivery')`,
	`CREATE TRIGGER sequential BEFORE INSERT ON book_events WHEN NEW.seq != COALESCE((SELECT max(seq)+1 FROM book_events),1) OR NEW.ts<=COALESCE((SELECT max(ts) FROM book_events),0) OR NEW.sha256_prev!=COALESCE((SELECT sha256 FROM book_events ORDER BY seq DESC LIMIT 1),'') BEGIN SELECT RAISE(ABORT,'non-sequential'); END`,
	`CREATE TRIGGER immutable BEFORE UPDATE ON book_events BEGIN SELECT RAISE(ABORT,'immutable'); END`,
	`CREATE TRIGGER permanent BEFORE DELETE ON book_events BEGIN SELECT RAISE(ABORT,'immutable'); END`,
	`CREATE VIEW runs AS SELECT seq,ts,j.key AS id,j.value AS fact FROM book_events,json_each(CAST(payload_json AS TEXT),'$.Runs') j`,
	`CREATE VIEW check_files AS SELECT seq,ts,j.key AS id,j.value AS fact FROM book_events,json_each(CAST(payload_json AS TEXT),'$.Checks') j`,
	`CREATE VIEW machine_samples AS SELECT seq,ts,j.key AS id,j.value AS fact FROM book_events,json_each(CAST(payload_json AS TEXT),'$.Samples') j`,
	`CREATE VIEW queue_snapshots AS SELECT seq,ts,j.key AS id,j.value AS fact FROM book_events,json_each(CAST(payload_json AS TEXT),'$.Queues') j`,
	`CREATE VIEW queue_deviations AS SELECT * FROM queue_snapshots WHERE fact->>'Chosen' != fact->>'Expected'`,
}

var (
	errBookSchema = errors.New("unsupported or incomplete book schema")
	errBookState  = errors.New("invalid book projection")
	errBookHead   = errors.New("broken book chain or projection head")
)

func checkBookSchema(tx *sql.Tx, format int) error {
	var version int
	var mode string
	if err := tx.QueryRow(`PRAGMA main.user_version`).Scan(&version); err != nil {
		return err
	}
	if err := tx.QueryRow(`PRAGMA main.journal_mode`).Scan(&mode); err != nil {
		return err
	}
	if version != format || mode != "wal" || format != 0 && format != projectionFormat {
		return errBookSchema
	}
	want := make(map[string]bool, len(eventDDL)+1)
	for _, ddl := range eventDDL {
		want[ddl] = true
	}
	if format == projectionFormat {
		want[stateDDL] = true
	}
	rows, err := tx.Query(`SELECT type,name,tbl_name,sql FROM main.sqlite_schema
		UNION ALL SELECT 'temp',name,tbl_name,sql FROM temp.sqlite_schema`)
	if err != nil {
		return err
	}
	defer rows.Close()
	autoIndex := false
	for rows.Next() {
		var kind, name, table string
		var ddl sql.NullString
		if err := rows.Scan(&kind, &name, &table, &ddl); err != nil {
			return err
		}
		if !ddl.Valid && kind == "index" && table == "book_events" && name == "sqlite_autoindex_book_events_1" && !autoIndex {
			autoIndex = true // UNIQUE(ts)
			continue
		}
		if !want[ddl.String] {
			return errBookSchema
		}
		prefix := "CREATE " + strings.ToUpper(kind) + " " + name
		owner := name
		if kind == "index" || kind == "trigger" {
			owner = "book_events"
		}
		if table != owner || !(strings.HasPrefix(ddl.String, prefix+" ") || strings.HasPrefix(ddl.String, prefix+"(")) {
			return errBookSchema
		}
		delete(want, ddl.String)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !autoIndex || len(want) != 0 {
		return errBookSchema
	}
	return nil
}

func execOne(tx *sql.Tx, stmt string, args ...any) error {
	result, err := tx.Exec(stmt, args...)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errBookState
	}
	return nil
}

func createBookSchema(tx *sql.Tx) error {
	for _, ddl := range eventDDL {
		if _, err := tx.Exec(ddl); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(stateDDL); err != nil {
		return err
	}
	if _, err := tx.Exec(`PRAGMA main.user_version=1`); err != nil {
		return err
	}
	p, err := marshalProjection(State{})
	if err != nil {
		return err
	}
	return execOne(tx, `INSERT INTO book_state VALUES(1,?,0,'',?,?,0)`, projectionFormat, p, projectionDigest(projectionFormat, 0, "", 0, p))
}

type projectionHead struct {
	seq      int
	hash     string
	last     int64
	checksum string
}

type projectionCache struct {
	live     State
	verified projectionHead // continuity pin; survives invalidation of live
	schema   int
}

type projectionEnvelope struct {
	State     State        `json:"state"`
	Changes   []Transition `json:"changes"`
	Transient bool         `json:"transient"`
}

// Version 1 frames each field with its unsigned 64-bit big-endian byte length.
// Integers use decimal ASCII, hashes lowercase hex, and JSON its exact bytes.
func projectionDigest(format, seq int, head string, last int64, p []byte) string {
	h := sha256.New()
	for _, field := range [][]byte{[]byte(strconv.Itoa(format)), []byte(strconv.Itoa(seq)), []byte(head), []byte(strconv.FormatInt(last, 10)), p} {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		h.Write(size[:])
		h.Write(field)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// The event wire format intentionally omits empty slices and maps. A legacy
// patch can nevertheless explicitly contain [] or {}. Build tag-only views of
// the affected types once, so snapshots omit nil collections but preserve
// present-empty ones without copying fact definitions or changing event bytes.
func projectionCollections[T any]() *json.Marshalers {
	t := reflect.TypeFor[T]()
	fields := make([]reflect.StructField, t.NumField())
	for i := range fields {
		f := t.Field(i)
		if (f.Type.Kind() == reflect.Slice || f.Type.Kind() == reflect.Map) && f.Tag.Get("json") == ",omitempty" {
			f.Tag = `json:",omitzero"`
		}
		fields[i] = f
	}
	wire := reflect.PointerTo(reflect.StructOf(fields))
	return json.MarshalToFunc(func(enc *jsontext.Encoder, v *T) error {
		return json.MarshalEncode(enc, reflect.ValueOf(v).Convert(wire).Interface())
	})
}

var projectionOptions = json.JoinOptions(json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true),
	json.WithMarshalers(json.JoinMarshalers(projectionCollections[State](), projectionCollections[Task](),
		projectionCollections[Lease](), projectionCollections[SpecReview](), projectionCollections[SpecFinding]())))

func marshalProjection(s State) ([]byte, error) {
	p, err := json.Marshal(projectionEnvelope{s, s.Changes, s.transient}, projectionOptions)
	if err != nil {
		return nil, errBookState
	}
	// Sort struct fields as well as map keys. Do not canonicalize via float64:
	// timestamps, lease deadlines and counters must retain all 64 bits.
	v := jsontext.Value(p)
	if err := v.Format(jsontext.ReorderRawObjects(true)); err != nil {
		return nil, errBookState
	}
	return v, nil
}

func decodeProjection(h projectionHead, p []byte) (State, error) {
	var env projectionEnvelope
	// v2 rejects duplicate names and invalid UTF-8, including in nested maps.
	if err := json.Unmarshal(p, &env, json.RejectUnknownMembers(true)); err != nil {
		return State{}, errBookState
	}
	s := env.State
	s.Seq, s.Last, s.Changes, s.transient = h.seq, h.last, env.Changes, env.Transient
	canonical, err := marshalProjection(s)
	if err != nil || !bytes.Equal(p, canonical) {
		return State{}, errBookState
	}
	if h.seq == 0 {
		if !reflect.DeepEqual(s, State{}) {
			return State{}, errBookState
		}
		return s, nil
	}
	if len(s.History) < min(2, h.seq) || len(s.History) > h.seq || s.History[len(s.History)-1].At != h.last {
		return State{}, errBookState
	}
	var prev int64
	for _, mark := range s.History {
		if mark.At <= prev {
			return State{}, errBookState
		}
		prev = mark.At
	}
	for i, c := range s.Changes {
		if c.At < s.History[0].At || c.At > s.Last || i > 0 && (c.At < s.Changes[i-1].At || c.At == s.Changes[i-1].At && c.ID <= s.Changes[i-1].ID) {
			return State{}, errBookState
		}
	}
	for _, q := range s.Queues {
		if q.DecisionSHA256 != "" && !decisionDigest.MatchString(q.DecisionSHA256) {
			return State{}, errBookState
		}
	}
	return s, nil
}

func advanceProjection(tx *sql.Tx, old projectionHead, next State, hash string) (projectionHead, error) {
	if next.Seq <= old.seq || next.Last <= old.last || !decisionDigest.MatchString(hash) {
		return projectionHead{}, errBookHead
	}
	p, err := marshalProjection(next)
	if err != nil {
		return projectionHead{}, err
	}
	h := projectionHead{next.Seq, hash, next.Last, projectionDigest(projectionFormat, next.Seq, hash, next.Last, p)}
	err = execOne(tx, `UPDATE book_state SET seq=?,head_sha256=?,state_json=?,state_sha256=?,updated_at_ms=?
		WHERE singleton=1 AND format=? AND seq=? AND head_sha256=?`, h.seq, h.hash, p, h.checksum, h.last, projectionFormat, old.seq, old.hash)
	return h, err
}

// Always check the actual tail, not only the row selected by book_state.seq.
// On an advance, check the old boundary too, before reducing unseen rows.
// Both rows are individually rehashed; the predecessor must link to the last.
func verifyProjectionTail(tx *sql.Tx, h projectionHead, prefix bool) (Mark, error) {
	stmt := `SELECT seq,ts,entity_type,entity_id,event_kind,payload_json,sha256_prev,sha256 FROM main.book_events`
	var args []any
	if prefix {
		stmt += ` WHERE seq<=?`
		args = append(args, h.seq)
	}
	rows, err := tx.Query(stmt+` ORDER BY seq DESC LIMIT 2`, args...)
	if err != nil {
		return Mark{}, err
	}
	defer rows.Close()
	var tail Mark
	want := h.hash
	n := 0
	for rows.Next() {
		var seq int
		var m Mark
		var typ, prev, hash string
		var p sql.RawBytes
		if err := rows.Scan(&seq, &m.At, &typ, &m.ID, &m.Kind, &p, &prev, &hash); err != nil {
			return Mark{}, err
		}
		if seq != h.seq-n || seq < 1 || m.At < int64(seq) || hash != want || digest(seq, m, typ, prev, p) != hash ||
			seq == 1 && prev != "" || seq > 1 && !decisionDigest.MatchString(prev) {
			return Mark{}, errBookHead
		}
		if n == 0 {
			if m.At != h.last {
				return Mark{}, errBookHead
			}
			tail = m
		} else if m.At >= tail.At {
			return Mark{}, errBookHead
		}
		want = prev
		n++
	}
	if err := rows.Err(); err != nil {
		return Mark{}, err
	}
	if n != min(2, h.seq) {
		return Mark{}, errBookHead
	}
	return tail, nil
}

func (b *Book) dropProjectionCache() {
	b.live, b.schema = State{}, 0
}

// readProjection returns an immutable snapshot. Do not publish it until commit
// or let either the reducer or a callback mutate the cached maps.
func (b *Book) readProjection(tx *sql.Tx) (projectionCache, error) {
	var h projectionHead
	var version, format, count, schema int
	var p []byte
	if err := tx.QueryRow(`PRAGMA main.schema_version`).Scan(&schema); err != nil {
		return projectionCache{}, err
	}
	cached := b.schema != 0 && schema == b.schema
	if !cached {
		if err := checkBookSchema(tx, projectionFormat); err != nil {
			return projectionCache{}, err
		}
	}
	if err := tx.QueryRow(`PRAGMA main.user_version`).Scan(&version); err != nil {
		return projectionCache{}, err
	}
	err := tx.QueryRow(`SELECT format,seq,head_sha256,state_json,state_sha256,updated_at_ms,(SELECT count(*) FROM main.book_state)
		FROM main.book_state WHERE singleton=1`).Scan(&format, &h.seq, &h.hash, &p, &h.checksum, &h.last, &count)
	if err != nil {
		return projectionCache{}, err
	}
	if count != 1 || format != projectionFormat || version != format || h.seq < 0 || h.last < int64(h.seq) ||
		h.seq == 0 && (h.hash != "" || h.last != 0) || h.seq > 0 && !decisionDigest.MatchString(h.hash) ||
		h.checksum != projectionDigest(format, h.seq, h.hash, h.last, p) {
		return projectionCache{}, errBookState
	}
	tail, err := verifyProjectionTail(tx, h, false)
	if err != nil {
		return projectionCache{}, err
	}
	old := b.verified
	if old.checksum == "" { // first open: validated row plus real head link, not full verification
		s, err := decodeProjection(h, p)
		if err != nil || h.seq > 0 && s.History[len(s.History)-1] != tail {
			return projectionCache{}, errBookState
		}
		return projectionCache{s, h, schema}, nil
	}
	if h.seq < old.seq || h.seq == old.seq && h != old {
		return projectionCache{}, errBookHead
	}
	if cached && h == old {
		return b.projectionCache, nil
	}
	// A different schema cookie or a dropped cache requires a full replay,
	// but never forget the previous head even when rebuilding private state.
	if old.seq != 0 && h.seq > old.seq {
		if _, err := verifyProjectionTail(tx, old, true); err != nil {
			return projectionCache{}, err
		}
	}
	var prefix State
	var prev string
	if cached {
		prefix, prev = cloneState(b.live), old.hash
	}
	s, head, err := replayFrom(tx, prefix, prev, 0)
	if err != nil {
		return projectionCache{}, err
	}
	raw, err := marshalProjection(s)
	if err != nil || head != h.hash || s.Last != h.last || s.Seq != h.seq || !bytes.Equal(raw, p) {
		return projectionCache{}, errBookState
	}
	return projectionCache{s, h, schema}, nil
}

func (b *Book) checkProjectionPath() error {
	if _, err := validateExistingDirPath(filepath.Dir(b.path), &b.dirID); err != nil {
		return err
	}
	if _, err := validateExistingFilePathAllowEmpty(b.path, &b.fileID, true); err != nil {
		return ErrDenied
	}
	return nil
}

// Recheck both the path and the physical connection on every checkout.
// A hard link invalidates even an already pinned SQLite handle.
func (b *Book) projectionConn(create bool) (*sql.Conn, error) {
	if err := b.checkProjectionPath(); err != nil {
		return nil, err
	}
	conn, err := b.db.Conn(context.Background())
	if err != nil {
		return nil, err
	}
	err = conn.Raw(func(raw any) error {
		dc, ok := raw.(driver.Conn)
		if !ok || inspectSQLiteConnMainFD == nil || inspectSQLiteConnReadOnly == nil {
			return ErrDenied
		}
		if ro, err := inspectSQLiteConnReadOnly(dc); err != nil || ro {
			return ErrDenied
		}
		fd, moved, err := inspectSQLiteConnMainFD(dc)
		var st unix.Stat_t
		if err != nil || moved || fd < 0 || fstatBookFD(fd, &st) != nil || st.Nlink != 1 ||
			(fileIdentity{uint64(st.Dev), st.Ino}) != b.fileID || st.Mode != unix.S_IFREG|0600 || create != (st.Size == 0) {
			return ErrDenied
		}
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		if err != nil || flags&unix.O_ACCMODE != unix.O_RDWR {
			return ErrDenied
		}
		return b.checkProjectionPath()
	})
	if err == nil {
		_, err = conn.ExecContext(context.Background(), `PRAGMA busy_timeout=10000; PRAGMA synchronous=FULL`)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (b *Book) openProjection(create bool) error {
	conn, err := b.projectionConn(create)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx := context.Background()
	if create {
		if _, err := conn.ExecContext(ctx, `PRAGMA journal_mode=WAL`); err != nil {
			return err
		}
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: !create})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if create {
		if err := createBookSchema(tx); err != nil {
			return err
		}
	}
	snapshot, err := b.readProjection(tx)
	if err != nil {
		return err
	}
	return b.commitSnapshot(tx, snapshot)
}

func (b *Book) commitSnapshot(tx *sql.Tx, snapshot projectionCache) error {
	if err := b.checkProjectionPath(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	b.projectionCache = snapshot
	return nil
}

func (b *Book) viewProjection(at int64) (s State, err error) {
	defer func() {
		if err != nil {
			b.dropProjectionCache()
		}
	}()
	if at < 0 {
		return State{}, ErrDenied
	}
	conn, err := b.projectionConn(false)
	if err != nil {
		return State{}, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return State{}, err
	}
	defer tx.Rollback()
	snapshot, err := b.readProjection(tx)
	if err != nil {
		return State{}, err
	}
	// A historical cut is valid only within the same verified current Book.
	if at > 0 {
		s, _, err = replayFrom(tx, State{}, "", at)
		if err != nil {
			return State{}, err
		}
	}
	if err := b.commitSnapshot(tx, snapshot); err != nil {
		return State{}, err
	}
	if at == 0 {
		s = cloneState(b.live)
	}
	return s, nil
}

// ReadLegacy is the explicit offline import reader. It accepts only a complete
// pre-projection Book (version 0) and never returns a writable handle.
func ReadLegacy(path string) (State, string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return State{}, "", err
	}
	if _, err := validateExistingDirPath(filepath.Dir(abs), nil); err != nil {
		return State{}, "", err
	}
	id, err := validateExistingFilePath(abs, nil)
	if err != nil {
		return State{}, "", err
	}
	db, err := openEventsDB(abs, id)
	if err != nil {
		return State{}, "", err
	}
	acquireBookFDRef(id)
	defer releaseBookFDRef(id)
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return State{}, "", err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return State{}, "", err
	}
	defer tx.Rollback()
	if err := checkBookSchema(tx, 0); err != nil {
		return State{}, "", err
	}
	var integrity string
	if err := tx.QueryRow(`PRAGMA main.integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		return State{}, "", errBookSchema
	}
	s, h, err := replayFrom(tx, State{}, "", 0)
	if err != nil {
		return State{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return State{}, "", err
	}
	markEventsReaderIdle(conn, abs)
	return s, h, nil
}
