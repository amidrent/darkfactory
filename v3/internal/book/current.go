package book

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"df3/internal/notify"
	"golang.org/x/sys/unix"
)

// ErrMaintenance means the generation is not available for normal admission.
var ErrMaintenance = errors.New("book maintenance in progress")

// The directory, unlike the DB and its sidecars, survives a generation swap.
// flock is tied to this open file description, not to SQLite's POSIX locks.
// In particular, readers need neither a writable descriptor nor a lock file.
type bookFence struct {
	dir *os.File
	id  fileIdentity
}

func (f *bookFence) Close() error { return f.dir.Close() }

// LockMaintenance fences the whole private directory, including a window in
// which the main file is absent. The offline operator must hold the returned
// guard until all file sets are closed, verified and durably enabled.
func LockMaintenance(path string) (io.Closer, error) {
	if path == "" {
		return nil, ErrDenied
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	guard, err := lockBookDir(abs, false, unix.LOCK_EX)
	if err != nil {
		return nil, err
	}
	return guard, nil
}

// An active journal must be archived under the exclusive lock on successful
// enable/rollback. Its mere presence (including an unreadable or torn file)
// keeps ordinary opens fenced after a crash. Only recovery may interpret it.
const migrationJournalSuffix = ".migration"

func lockBookDir(abs string, create bool, how int) (*bookFence, error) {
	dir := filepath.Dir(abs)
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
		next, err := unix.Openat(fd, name, flags, 0)
		if create && errors.Is(err, unix.ENOENT) {
			if err = unix.Mkdirat(fd, name, 0700); err == nil || errors.Is(err, unix.EEXIST) {
				next, err = unix.Openat(fd, name, flags, 0)
			}
		}
		_ = unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	f := os.NewFile(uintptr(fd), dir)
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
		}
	}()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode != unix.S_IFDIR|0700 {
		return nil, errors.New("private book directory required")
	}
	if err := unix.Flock(fd, how|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrMaintenance
		}
		return nil, err
	}
	id := fileIdentity{uint64(st.Dev), st.Ino}
	if _, err := validateExistingDirPath(dir, &id); err != nil {
		return nil, err
	}
	fence := &bookFence{dir: f, id: id}
	if how == unix.LOCK_SH {
		if err := fence.checkJournal(abs); err != nil {
			return nil, err
		}
	}
	ok = true
	return fence, nil
}

func (f *bookFence) checkJournal(abs string) error {
	var st unix.Stat_t
	journal := filepath.Base(abs) + migrationJournalSuffix
	if err := unix.Fstatat(int(f.dir.Fd()), journal, &st, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(err, unix.ENOENT) {
		return ErrMaintenance
	}
	return nil
}

// PinnedDir returns the verified absolute directory for resolving a sibling
// store. The caller owns no handle and must keep the Book open during use.
func (b *Book) PinnedDir() (string, error) {
	if b == nil || b.fence == nil {
		return "", ErrDenied
	}
	if _, err := b.fence.dir.Stat(); err != nil {
		return "", ErrDenied
	}
	dir := filepath.Dir(b.path)
	if _, err := validateExistingDirPath(dir, &b.dirID); err != nil {
		return "", err
	}
	if _, err := validateExistingFilePath(b.path, &b.fileID); err != nil {
		return "", err
	}
	return dir, nil
}

// mode=ro still creates -shm and -wal on a checkpointed, closed WAL Book.
// Only that case may use immutable=1: take an exclusive directory fence before
// SQLite open, check again under it and never ignore a live or partial WAL.
func openFileReader(path string, id fileIdentity) (*sql.DB, bool, error) {
	sealed, err := closedBook(path)
	if err != nil {
		return nil, false, err
	}
	db, err := openReadDB(path, id, sealed)
	return db, sealed, err
}

func closedBook(path string) (bool, error) {
	var present int
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		var st unix.Stat_t
		err := unix.Lstat(path+suffix, &st)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil || suffix == "-journal" || st.Mode != unix.S_IFREG|0600 || st.Nlink != 1 {
			return false, ErrDenied
		}
		present++
	}
	if present == 1 {
		return false, ErrDenied
	}
	return present == 0, nil
}

// SQLite reports journal_mode=delete for immutable connections even on WAL
// images. Verify both SQLite header format bytes on the actual read-only FD,
// without opening or closing any extra descriptor on the Book inode.
func checkWALHeader(dc driver.Conn) error {
	fd, moved, err := inspectSQLiteConnMainFD(dc)
	if err != nil || moved {
		return ErrDenied
	}
	var format [2]byte
	if n, err := unix.Pread(fd, format[:], 18); err != nil || n != len(format) || format != [2]byte{2, 2} {
		return errors.Join(notify.ErrBookCorrupt, errBookSchema)
	}
	return nil
}

// Compare the very same DDL manifest as checkBookSchema. Only the journal
// mode probe differs for a closed image (see checkWALHeader). readProjection
// checks user_version and format independently, even with a validated cookie.
func closedSchema(tx *sql.Tx) (int, error) {
	var cookie int
	if err := tx.QueryRow(`PRAGMA main.schema_version`).Scan(&cookie); err != nil || cookie == 0 {
		return 0, errBookSchema
	}
	type object struct{ kind, name, table, ddl string }
	want := map[object]bool{{"index", "sqlite_autoindex_book_events_1", "book_events", ""}: true}
	for _, ddl := range append([]string{stateDDL}, eventDDL...) {
		parts := strings.Fields(ddl)
		kind := strings.ToLower(parts[1])
		name, _, _ := strings.Cut(parts[2], "(")
		table := name
		if kind == "index" || kind == "trigger" {
			table = "book_events"
		}
		want[object{kind, name, table, ddl}] = true
	}
	rows, err := tx.Query(`SELECT type,name,tbl_name,sql FROM main.sqlite_schema
		UNION ALL SELECT 'temp',name,tbl_name,sql FROM temp.sqlite_schema`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var obj object
		var ddl sql.NullString
		if err := rows.Scan(&obj.kind, &obj.name, &obj.table, &ddl); err != nil {
			return 0, err
		}
		obj.ddl = ddl.String
		if !want[obj] || ddl.Valid && obj.ddl == "" {
			return 0, errBookSchema
		}
		delete(want, obj)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(want) != 0 {
		return 0, errBookSchema
	}
	return cookie, nil
}

// A schema cookie is a cache key, not proof of the manifest: an edited
// sqlite_schema may have the old cookie. readProjection checks the manifest
// itself on cold WAL reads. Verify it here on hits as well, in the same tx.
func (b *Book) checkedProjection(tx *sql.Tx, sealed bool) (projectionCache, error) {
	if sealed {
		cookie, err := closedSchema(tx)
		if err != nil {
			return projectionCache{}, err
		}
		b.schema = cookie // the private read-only handle, not a published cache
	} else if b.schema != 0 {
		if err := checkBookSchema(tx, projectionFormat); err != nil {
			return projectionCache{}, err
		}
	}
	return b.readProjection(tx)
}

// The hot path never borrows the event scan connection or aliases its index.
// Publish only after commit, and clone after releasing the WAL read snapshot.
func (b *Book) viewCurrent() (State, error) {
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
	snapshot, err := b.checkedProjection(tx, false)
	if err != nil {
		return State{}, err
	}
	if err := b.commitSnapshot(tx, snapshot); err != nil {
		return State{}, err
	}
	return cloneState(b.live), nil
}

// A stateless caller may reuse one immutable, fully replayed prefix. Never
// retain a DB, a connection, or an unbounded set of private Books. A stamp is
// only an invalidation signal: even a hit must verify the actual SQL snapshot.
type currentFile struct {
	id      fileIdentity
	size    int64
	changed unix.Timespec
}

type currentStamp struct{ main, wal currentFile }

type currentSnapshot struct {
	path  string
	dir   fileIdentity
	stamp currentStamp
	projectionCache
}

var lastCurrent atomic.Pointer[currentSnapshot]

func currentFiles(path string, id fileIdentity) (currentStamp, error) {
	var stamp currentStamp
	for i, dst := range []*currentFile{&stamp.main, &stamp.wal} {
		name := path
		if i == 1 {
			name += "-wal"
		}
		var st unix.Stat_t
		err := unix.Lstat(name, &st)
		if i == 1 && errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil || st.Mode != unix.S_IFREG|0600 || st.Nlink != 1 {
			return currentStamp{}, ErrDenied
		}
		*dst = currentFile{fileIdentity{uint64(st.Dev), st.Ino}, st.Size, st.Ctim}
	}
	if stamp.main.id != id || stamp.main.size <= 0 {
		return currentStamp{}, ErrDenied
	}
	return stamp, nil
}

// ReadCurrent reads an existing Book in mode=ro, query_only. It returns a
// caller-owned state and the corresponding head from one WAL snapshot. Unlike
// Book.View's incremental continuity check, a cold or changed file must first
// agree with a strict reduction from genesis. This is not an integrity_check
// or an external head receipt. Chain, schema and projection failures match
// notify.ErrBookCorrupt; cancellation and admission failures remain distinct.
func ReadCurrent(ctx context.Context, path string) (State, string, error) {
	if err := ctx.Err(); err != nil {
		return State{}, "", err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return State{}, "", err
	}
	dir, err := validateExistingDirPath(filepath.Dir(abs), nil)
	if err != nil {
		return State{}, "", err
	}
	id, err := validateExistingFilePath(abs, nil)
	if err != nil {
		return State{}, "", err
	}
	db, sealed, err := openFileReader(abs, id)
	if err != nil {
		return State{}, "", err
	}
	acquireBookFDRef(id)
	defer releaseBookFDRef(id)
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return State{}, "", err
	}
	defer conn.Close()
	b := &Book{path: abs, dirID: dir, fileID: id}
	if err := b.loadCurrent(ctx, conn, sealed); err != nil {
		if ctx.Err() != nil {
			return State{}, "", ctx.Err()
		}
		return State{}, "", err
	}
	markEventsReaderIdle(conn, abs)
	return cloneState(b.live), b.verified.hash, nil
}

func (b *Book) loadCurrent(ctx context.Context, conn *sql.Conn, sealed bool) error {
	if closed, err := closedBook(b.path); err != nil || closed != sealed {
		return ErrDenied
	}
	before, err := currentFiles(b.path, b.fileID)
	if err != nil {
		return err
	}
	old := lastCurrent.Load()
	same := old != nil && old.path == b.path && old.dir == b.dirID && old.stamp.main.id == b.fileID
	hit := same && old.schema != 0 && old.stamp == before
	if hit {
		b.projectionCache = old.projectionCache
	} else {
		// Start at the independently known empty prefix, not at the alleged
		// head in book_state. readProjection will replay and byte-compare it.
		empty, err := marshalProjection(State{})
		if err != nil {
			return err
		}
		b.verified.checksum = projectionDigest(projectionFormat, 0, "", 0, empty)
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	snapshot, err := b.checkedProjection(tx, sealed)
	if err == nil && same && !hit && old.verified.seq > 0 {
		// Do not accept a rollback or a different, internally valid chain.
		_, err = verifyProjectionTail(tx, old.verified, true)
	}
	if err != nil {
		if same {
			// Drop suspect maps, not the continuity pin.
			pin := *old
			pin.live, pin.schema = State{}, 0
			lastCurrent.CompareAndSwap(old, &pin)
		}
		if errors.Is(err, errBookSchema) || errors.Is(err, errBookHead) || errors.Is(err, errBookState) ||
			errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrDenied) {
			return errors.Join(notify.ErrBookCorrupt, err)
		}
		return err
	}
	after, err := currentFiles(b.path, b.fileID)
	if err != nil {
		return err
	}
	if sealed && before != after {
		return ErrDenied
	}
	if err := b.commitSnapshot(tx, snapshot); err != nil {
		return err
	}
	// A concurrent WAL write may have raced the snapshot. Never associate
	// the verified prefix with a newer stamp, nor overwrite another reader.
	if before == after {
		lastCurrent.CompareAndSwap(old, &currentSnapshot{b.path, b.dirID, after, snapshot})
	}
	return nil
}
