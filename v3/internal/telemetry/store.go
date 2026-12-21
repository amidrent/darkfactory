package telemetry

import (
	"context"
	"database/sql"
	"df3/internal/telemetry/meter"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	sqlite "modernc.org/sqlite"
)

// Operational store errors use stable, operator-safe codes. They are never
// allowed to change a committed Book proof.
var (
	ErrInvalid     = errors.New("TELEMETRY_INVALID")
	ErrDuplicate   = errors.New("TELEMETRY_DUPLICATE")
	ErrFull        = errors.New("TELEMETRY_FULL")
	ErrBusy        = errors.New("TELEMETRY_BUSY")
	ErrClosed      = errors.New("TELEMETRY_UNAVAILABLE")
	ErrUnavailable = ErrClosed
	ErrReadOnly    = errors.New("TELEMETRY_READ_ONLY")
	ErrGeneration  = errors.New("TELEMETRY_GENERATION")
	ErrCorrupt     = errors.New("TELEMETRY_CORRUPT")
)

const (
	storeMaxRuns       = 64
	storeMaxRunsJSON   = 16 << 10
	storeMaxBatch      = 64
	storeMaxCounterAdd = int64(1_000_000)
	storeMaxTimestamp  = int64(1) << 62
	storeMaxTotalMiB   = int64(1) << 40
	storeMaintenanceTx = 64
	storeCompactBatch  = 256
	storeDeleteBatch   = 256
	storeShedBatch     = 128
	storeVacuumBatch   = 128
)

var (
	projectIDPattern = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`) })
	seatIDPattern    = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}(?:/[A-Za-z0-9][A-Za-z0-9._-]{0,63})?$`)
	})
	statusPattern     = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]{0,63}$`) })
	generationPattern = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9_.:-]{0,128}$`) })
)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func duplicatef(format string, args ...any) error {
	return fmt.Errorf("%w: %w: %s", ErrInvalid, ErrDuplicate, fmt.Sprintf(format, args...))
}

func storeError(err error) error {
	if err == nil {
		return nil
	}
	for _, sentinel := range []error{ErrInvalid, ErrFull, ErrBusy, ErrClosed, ErrReadOnly, ErrGeneration, ErrCorrupt} {
		if errors.Is(err, sentinel) {
			return err
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case 5, 6: // SQLITE_BUSY, SQLITE_LOCKED
			return ErrBusy
		case 8: // SQLITE_READONLY
			return ErrReadOnly
		case 11, 26: // SQLITE_CORRUPT, SQLITE_NOTADB
			return ErrCorrupt
		case 13: // SQLITE_FULL
			return ErrFull
		}
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked"):
		return ErrBusy
	case strings.Contains(msg, "database or disk is full"):
		return ErrFull
	case strings.Contains(msg, "malformed") || strings.Contains(msg, "not a database"):
		return ErrCorrupt
	case strings.Contains(msg, "readonly") || strings.Contains(msg, "read-only"):
		return ErrReadOnly
	}
	return err
}

// Meta is the singleton telemetry_meta row. Revision advances only when a
// transaction commits an actual mutation.
type Meta struct {
	Generation    string
	Revision      int64
	Lost          int64
	MaintenanceMs int64
}

// Store is the bounded operational SQLite writer. Every write is a short
// transaction on a single pinned writer connection; reads use dedicated
// read-only connections and transactions.
type Store struct {
	path       string
	dir        string
	generation string
	fileID     fileIdentity

	writer   *sql.DB
	readOnly bool

	writeMu     sync.Mutex
	closed      bool
	pendingLost int64 // guarded by writeMu
	fullAlerts  atomic.Int64

	now   func() time.Time
	alert func(string)

	// Resource limits are variables only so unit tests in this package can
	// exercise the bounded-quota paths without multi-megabyte fixtures.
	maxMainBytes  int64
	maxWALBytes   int64
	maxAuxBytes   int64
	maxTotalBytes int64
	highWaterMain int64
	highWaterWAL  int64
	rawRetention  int64
	retention     int64
}

// StoreOptions configures a Store. Generation binds the operational file to a
// Book migration generation.
type StoreOptions struct {
	Generation string
	Now        func() time.Time
	Alert      func(code string)
}

func defaultStoreOptions(opt StoreOptions) StoreOptions {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	return opt
}

// OpenStore opens or initializes the sibling telemetry database with the
// requested Book migration generation.
func OpenStore(path, generation string) (*Store, error) {
	return OpenStoreWithOptions(path, StoreOptions{Generation: generation})
}

// OpenStoreWithOptions opens or initializes the telemetry database.
func OpenStoreWithOptions(path string, opt StoreOptions) (*Store, error) {
	opt = defaultStoreOptions(opt)
	if path == "" {
		return nil, invalidf("store path required")
	}
	if err := validateGeneration(opt.Generation); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, invalidf("store path invalid")
	}
	dir := filepath.Dir(abs)
	if err := ensurePrivateStoreDir(dir); err != nil {
		return nil, err
	}

	fresh := false
	var id fileIdentity
	var size int64
	if _, statErr := os.Lstat(abs); statErr == nil {
		id, size, err = validateStoreRegular(abs, true)
		if err != nil {
			return nil, err
		}
		if size == 0 {
			fresh = true
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, err
	} else {
		f, createErr := os.OpenFile(abs, os.O_CREATE|os.O_EXCL|os.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if createErr != nil {
			return nil, createErr
		}
		id, _, err = statOpenStoreFile(f)
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		fresh = true
	}

	if fresh {
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, statErr := os.Lstat(abs + suffix); statErr == nil {
				return nil, fmt.Errorf("%w: stale sidecar for uninitialized store", ErrCorrupt)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return nil, statErr
			}
		}
	} else if err := checkStoreSidecars(abs, false); err != nil {
		return nil, err
	}

	db, err := openStoreWriterDB(abs)
	if err != nil {
		return nil, err
	}
	closeOnErr := true
	defer func() {
		if closeOnErr {
			_ = db.Close()
		}
	}()

	if fresh {
		if err := initializeFreshStore(db, opt.Generation); err != nil {
			return nil, err
		}
	} else {
		if err := verifyExistingWriter(db, opt.Generation); err != nil {
			return nil, err
		}
	}
	if err := checkStoreIdentity(abs, id); err != nil {
		return nil, err
	}
	if err := checkStoreSidecars(abs, true); err != nil {
		return nil, err
	}

	s := &Store{
		path:          abs,
		dir:           dir,
		generation:    opt.Generation,
		fileID:        id,
		writer:        db,
		now:           opt.Now,
		alert:         opt.Alert,
		maxMainBytes:  StoreMaxMainBytes,
		maxWALBytes:   StoreMaxWALBytes,
		maxAuxBytes:   StoreMaxAuxBytes,
		maxTotalBytes: StoreMaxTotalBytes,
		highWaterMain: StoreHighWaterMain,
		highWaterWAL:  StoreHighWaterWAL,
		rawRetention:  StoreRawRetentionMs,
		retention:     StoreRetentionMs,
	}
	closeOnErr = false
	return s, nil
}

// OpenStoreReadOnly validates and pins an existing store without creating any
// files. Snapshots from it open their own read-only connections.
func OpenStoreReadOnly(path, generation string) (*Store, error) {
	if path == "" {
		return nil, invalidf("store path required")
	}
	if err := validateGeneration(generation); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, invalidf("store path invalid")
	}
	dir := filepath.Dir(abs)
	if err := validatePrivateStoreDir(dir); err != nil {
		return nil, err
	}
	id, size, err := validateStoreRegular(abs, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrClosed
		}
		return nil, err
	}
	if size <= 0 {
		return nil, fmt.Errorf("%w: uninitialized store", ErrCorrupt)
	}
	if err := checkStoreSidecars(abs, false); err != nil {
		return nil, err
	}

	db, err := openStoreReaderDB(abs)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := verifyReadOnlyStore(db, generation); err != nil {
		return nil, err
	}
	if err := checkStoreIdentity(abs, id); err != nil {
		return nil, err
	}

	return &Store{
		path:       abs,
		dir:        dir,
		generation: generation,
		fileID:     id,
		readOnly:   true,
		now:        time.Now,
	}, nil
}

func ensurePrivateStoreDir(dir string) error {
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	return validatePrivateStoreDir(dir)
}

func validatePrivateStoreDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrClosed
		}
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("private telemetry directory required")
	}
	return nil
}

type fileIdentity struct {
	dev uint64
	ino uint64
}

func statOpenStoreFile(f *os.File) (fileIdentity, int64, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return fileIdentity{}, 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o7777 != 0o600 || st.Nlink != 1 {
		return fileIdentity{}, 0, errors.New("unsafe telemetry database")
	}
	return fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}, st.Size, nil
}

func validateStoreRegular(path string, allowEmpty bool) (fileIdentity, int64, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return fileIdentity{}, 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o7777 != 0o600 || st.Nlink != 1 {
		return fileIdentity{}, 0, errors.New("unsafe telemetry database")
	}
	if !allowEmpty && st.Size <= 0 {
		return fileIdentity{}, 0, fmt.Errorf("%w: uninitialized store", ErrCorrupt)
	}
	return fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}, st.Size, nil
}

func checkStoreIdentity(path string, want fileIdentity) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrClosed
		}
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o7777 != 0o600 || st.Nlink != 1 ||
		uint64(st.Dev) != want.dev || uint64(st.Ino) != want.ino {
		return fmt.Errorf("%w: telemetry database identity changed", ErrCorrupt)
	}
	return nil
}

// checkStoreSidecars validates sidecar files. When tighten is true, freshly
// created SQLite sidecars are narrowed to 0600; symlinks and hard links remain
// rejected.
func checkStoreSidecars(path string, tighten bool) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		p := path + suffix
		var st unix.Stat_t
		err := unix.Lstat(p, &st)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
			return errors.New("unsafe telemetry sidecar")
		}
		perm := st.Mode & 0o7777
		if perm == 0o600 {
			continue
		}
		if !tighten {
			return errors.New("unsafe telemetry sidecar permissions")
		}
		if err := os.Chmod(p, 0o600); err != nil {
			return err
		}
		var after unix.Stat_t
		if err := unix.Lstat(p, &after); err != nil {
			return err
		}
		if after.Mode&unix.S_IFMT != unix.S_IFREG || after.Mode&0o7777 != 0o600 || after.Nlink != 1 ||
			uint64(after.Dev) != uint64(st.Dev) || uint64(after.Ino) != uint64(st.Ino) {
			return errors.New("unsafe telemetry sidecar")
		}
	}
	return nil
}

func storeURI(path, query string) string {
	return (&url.URL{Scheme: "file", Path: path, RawQuery: query}).String()
}

func openStoreWriterDB(path string) (*sql.DB, error) {
	uri := storeURI(path, "mode=rw&_txlock=immediate&vfs=unix")
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, storeError(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(0)
	db.SetConnMaxLifetime(0)
	for _, pragma := range []string{`PRAGMA busy_timeout=250`, `PRAGMA trusted_schema=OFF`, `PRAGMA synchronous=FULL`, `PRAGMA max_page_count=4096`, `PRAGMA wal_autocheckpoint=128`, `PRAGMA journal_size_limit=3145728`} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, storeError(err)
		}
	}
	return db, nil
}

func openStoreReaderDB(path string) (*sql.DB, error) {
	uri := storeURI(path, "mode=ro&vfs=unix")
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, storeError(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(0)
	db.SetConnMaxLifetime(0)
	for _, pragma := range []string{`PRAGMA busy_timeout=250`, `PRAGMA query_only=ON`, `PRAGMA trusted_schema=OFF`} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, storeError(err)
		}
	}
	return db, nil
}

func initializeFreshStore(db *sql.DB, generation string) error {
	for _, pragma := range []string{
		`PRAGMA page_size=4096`,
		`PRAGMA auto_vacuum=INCREMENTAL`,
		`PRAGMA journal_mode=WAL`,
		`PRAGMA max_page_count=4096`,
		`PRAGMA wal_autocheckpoint=128`,
		`PRAGMA journal_size_limit=3145728`,
		`PRAGMA synchronous=FULL`,
		`PRAGMA busy_timeout=250`,
		`PRAGMA trusted_schema=OFF`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			return storeError(err)
		}
	}
	if err := verifyWriterPragmas(db); err != nil {
		return err
	}

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return storeError(err)
	}
	if err := createStoreSchema(tx, generation); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return storeError(err)
	}
	if err := verifyStoreSchema(db); err != nil {
		return err
	}
	meta, err := readMeta(db)
	if err != nil {
		return err
	}
	if meta.Generation != generation || meta.Revision != 0 || meta.Lost != 0 || meta.MaintenanceMs != 0 {
		return fmt.Errorf("%w: invalid initial metadata", ErrCorrupt)
	}
	if err := verifyQuickCheck(db); err != nil {
		return err
	}
	return nil
}

func verifyWriterPragmas(q storeQueryer) error {
	if err := verifyPragmaInt(q, "page_size", StorePageSize); err != nil {
		return err
	}
	if err := verifyPragmaInt(q, "auto_vacuum", 2); err != nil {
		return err
	}
	if err := verifyPragmaString(q, "journal_mode", "wal"); err != nil {
		return err
	}
	if err := verifyPragmaInt(q, "max_page_count", StoreMaxPageCount); err != nil {
		return err
	}
	if err := verifyPragmaInt(q, "wal_autocheckpoint", StoreWALAutocheckpt); err != nil {
		return err
	}
	if err := verifyPragmaInt(q, "journal_size_limit", StoreWALSizeLimit); err != nil {
		return err
	}
	return verifyPragmaInt(q, "synchronous", 2)
}

func verifyExistingWriter(db *sql.DB, generation string) error {
	if err := verifyWriterPragmas(db); err != nil {
		return err
	}
	if err := verifyStoreSchema(db); err != nil {
		return err
	}
	meta, err := readMeta(db)
	if err != nil {
		return err
	}
	if err := validateGeneration(meta.Generation); err != nil {
		return fmt.Errorf("%w: invalid stored generation", ErrCorrupt)
	}
	if meta.Generation != generation {
		return ErrGeneration
	}
	if meta.Revision < 0 || meta.Lost < 0 || meta.MaintenanceMs < 0 {
		return fmt.Errorf("%w: invalid metadata", ErrCorrupt)
	}
	for _, pragma := range []string{
		`PRAGMA max_page_count=4096`,
		`PRAGMA wal_autocheckpoint=128`,
		`PRAGMA journal_size_limit=3145728`,
		`PRAGMA synchronous=FULL`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			return storeError(err)
		}
	}
	if err := verifyWriterPragmas(db); err != nil {
		return err
	}
	return verifyQuickCheck(db)
}

func verifyReadOnlyStore(db *sql.DB, generation string) error {
	if err := verifyPragmaInt(db, "page_size", StorePageSize); err != nil {
		return err
	}
	if err := verifyPragmaInt(db, "auto_vacuum", 2); err != nil {
		return err
	}
	if err := verifyPragmaString(db, "journal_mode", "wal"); err != nil {
		return err
	}
	if err := verifyStoreSchema(db); err != nil {
		return err
	}
	meta, err := readMeta(db)
	if err != nil {
		return err
	}
	if err := validateGeneration(meta.Generation); err != nil {
		return fmt.Errorf("%w: invalid stored generation", ErrCorrupt)
	}
	if meta.Generation != generation {
		return ErrGeneration
	}
	if meta.Revision < 0 || meta.Lost < 0 || meta.MaintenanceMs < 0 {
		return fmt.Errorf("%w: invalid metadata", ErrCorrupt)
	}
	return verifyQuickCheck(db)
}

func readMeta(q storeQueryer) (Meta, error) {
	var m Meta
	err := q.QueryRow(`SELECT generation,revision,lost,maintenance_ms FROM telemetry_meta WHERE singleton=1`).Scan(&m.Generation, &m.Revision, &m.Lost, &m.MaintenanceMs)
	if errors.Is(err, sql.ErrNoRows) {
		return Meta{}, fmt.Errorf("%w: missing telemetry metadata", ErrCorrupt)
	}
	if err != nil {
		return Meta{}, storeError(err)
	}
	if m.Revision < 0 || m.Lost < 0 || m.MaintenanceMs < 0 {
		return Meta{}, fmt.Errorf("%w: invalid telemetry metadata", ErrCorrupt)
	}
	return m, nil
}

// Close checkpoints and closes the writer. It is idempotent.
func (s *Store) Close() error {
	if s == nil {
		return ErrClosed
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed {
		return nil
	}
	return s.closeLocked()
}

func (s *Store) closeLocked() error {
	if !s.readOnly && s.writer != nil && s.pendingLost > 0 {
		// Backfill any gap counted while the store was full before closing.
		_ = s.flushLostLocked(context.Background())
	}
	s.closed = true
	if s.readOnly || s.writer == nil {
		s.writer = nil
		return nil
	}
	db := s.writer
	s.writer = nil
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		_ = db.Close()
		return storeError(err)
	}
	return db.Close()
}

// Quarantine closes the writer and renames the closed database file set under
// the same private directory. The returned prefix identifies the isolated
// generation; observations are unavailable until a fresh store is opened.
func (s *Store) Quarantine() (string, error) {
	if s == nil {
		return "", ErrClosed
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.readOnly {
		return "", ErrReadOnly
	}
	if !s.closed {
		if err := s.closeLocked(); err != nil {
			return "", err
		}
	}
	return quarantineFilesLocked(s.path, s.dir)
}

// QuarantineStore isolates a closed operational database file set. It is used
// when a corrupt store cannot be opened.
func QuarantineStore(path string) (string, error) {
	if path == "" {
		return "", invalidf("store path required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", invalidf("store path invalid")
	}
	dir := filepath.Dir(abs)
	if err := validatePrivateStoreDir(dir); err != nil {
		return "", err
	}
	return quarantineFilesLocked(abs, dir)
}

// RecoverStore explicitly quarantines an existing operational file set and
// recreates an empty generation. Ordinary OpenStore never auto-repairs.
func RecoverStore(path, generation string) (*Store, error) {
	if path == "" {
		return nil, invalidf("store path required")
	}
	if err := validateGeneration(generation); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, invalidf("store path invalid")
	}
	if err := validatePrivateStoreDir(filepath.Dir(abs)); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(abs); err == nil {
		if _, qerr := QuarantineStore(abs); qerr != nil {
			return nil, qerr
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return OpenStore(abs, generation)
}

func quarantineFilesLocked(abs, dir string) (string, error) {
	id, _, err := validateStoreRegular(abs, true)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", ErrClosed
		}
		return "", err
	}
	if err := checkStoreIdentity(abs, id); err != nil {
		return "", err
	}
	if err := checkStoreSidecars(abs, false); err != nil {
		return "", err
	}
	suffix := ".quarantine." + time.Now().UTC().Format("20060102T150405.000000000Z")
	prefix := abs + suffix
	for i := 1; ; i++ {
		if _, err := os.Lstat(prefix); errors.Is(err, os.ErrNotExist) {
			break
		}
		prefix = abs + suffix + fmt.Sprintf(".%d", i)
	}
	type move struct{ from, to string }
	var moved []move
	rollback := func() {
		for i := len(moved) - 1; i >= 0; i-- {
			_ = os.Rename(moved[i].to, moved[i].from)
		}
	}
	// Move sidecars first so the main file is the final atomic-looking marker.
	for _, suffix := range []string{"-wal", "-shm", ""} {
		from := abs + suffix
		if _, err := os.Lstat(from); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			rollback()
			return "", err
		}
		to := prefix + suffix
		if err := os.Rename(from, to); err != nil {
			rollback()
			return "", err
		}
		moved = append(moved, move{from: from, to: to})
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return prefix, nil
}

// Generation returns the Book migration generation this store is bound to.
func (s *Store) Generation() string {
	if s == nil {
		return ""
	}
	return s.generation
}

// Revision returns the committed revision counter.
func (s *Store) Revision(ctx context.Context) (int64, error) {
	m, err := s.Meta(ctx)
	if err != nil {
		return 0, err
	}
	return m.Revision, nil
}

// FullAlerts returns how many local TELEMETRY_FULL alerts were raised.
func (s *Store) FullAlerts() int64 {
	if s == nil {
		return 0
	}
	return s.fullAlerts.Load()
}

// Meta reads the singleton metadata through a dedicated read-only snapshot.
func (s *Store) Meta(ctx context.Context) (Meta, error) {
	var m Meta
	err := s.Snapshot(ctx, func(sn *Snapshot) error {
		var err error
		m, err = sn.Meta()
		return err
	})
	return m, err
}

// Snapshot opens a dedicated read-only connection and read transaction pinned
// to the requested generation. The transaction sees one consistent snapshot.
func (s *Store) Snapshot(ctx context.Context, fn func(*Snapshot) error) error {
	if s == nil {
		return ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.writeMu.Lock()
	closed := s.closed
	s.writeMu.Unlock()
	if closed {
		return ErrClosed
	}
	if err := checkStoreIdentity(s.path, s.fileID); err != nil {
		return err
	}
	if err := checkStoreSidecars(s.path, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrClosed
		}
		return err
	}
	db, err := openStoreReaderDB(s.path)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return storeError(err)
	}
	defer tx.Rollback()
	if err := verifyStoreSchema(tx); err != nil {
		return err
	}
	meta, err := readMeta(tx)
	if err != nil {
		return err
	}
	if meta.Generation != s.generation {
		return ErrGeneration
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sn := &Snapshot{tx: tx, ctx: ctx}
	if err := fn(sn); err != nil {
		return err
	}
	return tx.Rollback()
}

// Snapshot provides bounded, read-only queries inside one pinned transaction.
type Snapshot struct {
	tx  *sql.Tx
	ctx context.Context
}

func (sn *Snapshot) Meta() (Meta, error) {
	if sn == nil || sn.tx == nil {
		return Meta{}, ErrClosed
	}
	return readMeta(sn.tx)
}

// SampleRow is one stored raw or compacted sample bucket.
type SampleRow struct {
	Machine     string
	BucketMs    int64
	StepMs      int64
	AtMs        int64
	N           int64
	Role        string
	Online      bool
	HeartbeatMs int64
	TotalMiB    int64
	FreeMiB     int64
	CPU         float64
	Load        float64
	Disk        float64
	Other       float64
	RunsJSON    []byte
}

func (sn *Snapshot) Samples() ([]SampleRow, error) {
	return sn.querySamples(`SELECT machine,bucket_ms,step_ms,at_ms,n,role,online,heartbeat_ms,total_mib,free_mib,cpu,load,disk,other,runs_json FROM samples ORDER BY machine,step_ms,bucket_ms`)
}

// SamplesBetween returns rows with fromMs <= at_ms <= toMs. Empty machine means
// all machines.
func (sn *Snapshot) SamplesBetween(machine string, fromMs, toMs int64) ([]SampleRow, error) {
	if fromMs < 0 || toMs < fromMs || toMs > storeMaxTimestamp {
		return nil, invalidf("invalid sample range")
	}
	if machine != "" && !validID().MatchString(machine) {
		return nil, invalidf("invalid machine")
	}
	if machine == "" {
		return sn.querySamples(`SELECT machine,bucket_ms,step_ms,at_ms,n,role,online,heartbeat_ms,total_mib,free_mib,cpu,load,disk,other,runs_json FROM samples WHERE at_ms>=? AND at_ms<=? ORDER BY machine,step_ms,bucket_ms`, fromMs, toMs)
	}
	return sn.querySamples(`SELECT machine,bucket_ms,step_ms,at_ms,n,role,online,heartbeat_ms,total_mib,free_mib,cpu,load,disk,other,runs_json FROM samples WHERE machine=? AND at_ms>=? AND at_ms<=? ORDER BY machine,step_ms,bucket_ms`, machine, fromMs, toMs)
}

func (sn *Snapshot) querySamples(query string, args ...any) ([]SampleRow, error) {
	if sn == nil || sn.tx == nil {
		return nil, ErrClosed
	}
	rows, err := sn.tx.QueryContext(sn.ctx, query, args...)
	if err != nil {
		return nil, storeError(err)
	}
	defer rows.Close()
	var out []SampleRow
	for rows.Next() {
		var r SampleRow
		var online int
		if err := rows.Scan(&r.Machine, &r.BucketMs, &r.StepMs, &r.AtMs, &r.N, &r.Role, &online, &r.HeartbeatMs, &r.TotalMiB, &r.FreeMiB, &r.CPU, &r.Load, &r.Disk, &r.Other, &r.RunsJSON); err != nil {
			return nil, storeError(err)
		}
		r.Online = online != 0
		r.RunsJSON = append([]byte(nil), r.RunsJSON...)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, storeError(err)
	}
	return out, nil
}

type HeartbeatRow struct {
	Project  string
	BucketMs int64
	AtMs     int64
	N        int64
}

func (sn *Snapshot) Heartbeats() ([]HeartbeatRow, error) {
	if sn == nil || sn.tx == nil {
		return nil, ErrClosed
	}
	rows, err := sn.tx.QueryContext(sn.ctx, `SELECT project,bucket_ms,at_ms,n FROM heartbeats ORDER BY project,bucket_ms`)
	if err != nil {
		return nil, storeError(err)
	}
	defer rows.Close()
	var out []HeartbeatRow
	for rows.Next() {
		var r HeartbeatRow
		if err := rows.Scan(&r.Project, &r.BucketMs, &r.AtMs, &r.N); err != nil {
			return nil, storeError(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, storeError(err)
	}
	return out, nil
}

type SubscriptionRow struct {
	Seat      string
	AtMs      int64
	Remaining *int
	Status    string
	MAC       []byte
}

func (sn *Snapshot) Subscriptions() ([]SubscriptionRow, error) {
	if sn == nil || sn.tx == nil {
		return nil, ErrClosed
	}
	rows, err := sn.tx.QueryContext(sn.ctx, `SELECT seat,at_ms,remaining,status,mac FROM subscriptions ORDER BY seat`)
	if err != nil {
		return nil, storeError(err)
	}
	defer rows.Close()
	var out []SubscriptionRow
	for rows.Next() {
		var r SubscriptionRow
		var remaining sql.NullInt64
		if err := rows.Scan(&r.Seat, &r.AtMs, &remaining, &r.Status, &r.MAC); err != nil {
			return nil, storeError(err)
		}
		if remaining.Valid {
			v := int(remaining.Int64)
			r.Remaining = &v
		}
		r.MAC = append([]byte(nil), r.MAC...)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, storeError(err)
	}
	return out, nil
}

type LeaseHeartbeatRow struct {
	LeaseRef string
	BucketMs int64
	AtMs     int64
	N        int64
}

func (sn *Snapshot) LeaseHeartbeats() ([]LeaseHeartbeatRow, error) {
	if sn == nil || sn.tx == nil {
		return nil, ErrClosed
	}
	rows, err := sn.tx.QueryContext(sn.ctx, `SELECT lease_ref,bucket_ms,at_ms,n FROM lease_heartbeats ORDER BY lease_ref,bucket_ms`)
	if err != nil {
		return nil, storeError(err)
	}
	defer rows.Close()
	var out []LeaseHeartbeatRow
	for rows.Next() {
		var r LeaseHeartbeatRow
		if err := rows.Scan(&r.LeaseRef, &r.BucketMs, &r.AtMs, &r.N); err != nil {
			return nil, storeError(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, storeError(err)
	}
	return out, nil
}

type ReconcileTickRow struct {
	Project  string
	BucketMs int64
	AtMs     int64
	N        int64
	Live     int64
}

func (sn *Snapshot) ReconcileTicks() ([]ReconcileTickRow, error) {
	if sn == nil || sn.tx == nil {
		return nil, ErrClosed
	}
	rows, err := sn.tx.QueryContext(sn.ctx, `SELECT project,bucket_ms,at_ms,n,live FROM reconcile_ticks ORDER BY project,bucket_ms`)
	if err != nil {
		return nil, storeError(err)
	}
	defer rows.Close()
	var out []ReconcileTickRow
	for rows.Next() {
		var r ReconcileTickRow
		if err := rows.Scan(&r.Project, &r.BucketMs, &r.AtMs, &r.N, &r.Live); err != nil {
			return nil, storeError(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, storeError(err)
	}
	return out, nil
}

type QuotaSnapshotRow struct {
	Seat      string
	BucketMs  int64
	AtMs      int64
	Remaining *int
	Status    string
}

func (sn *Snapshot) QuotaSnapshots() ([]QuotaSnapshotRow, error) {
	if sn == nil || sn.tx == nil {
		return nil, ErrClosed
	}
	rows, err := sn.tx.QueryContext(sn.ctx, `SELECT seat,bucket_ms,at_ms,remaining,status FROM quota_snapshots ORDER BY seat,bucket_ms`)
	if err != nil {
		return nil, storeError(err)
	}
	defer rows.Close()
	var out []QuotaSnapshotRow
	for rows.Next() {
		var r QuotaSnapshotRow
		var remaining sql.NullInt64
		if err := rows.Scan(&r.Seat, &r.BucketMs, &r.AtMs, &remaining, &r.Status); err != nil {
			return nil, storeError(err)
		}
		if remaining.Valid {
			v := int(remaining.Int64)
			r.Remaining = &v
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, storeError(err)
	}
	return out, nil
}

// Counts returns the row count of each operational series table.
func (sn *Snapshot) Counts() (map[string]int64, error) {
	if sn == nil || sn.tx == nil {
		return nil, ErrClosed
	}
	out := make(map[string]int64, 6)
	for _, table := range []string{"samples", "heartbeats", "subscriptions", "lease_heartbeats", "reconcile_ticks", "quota_snapshots"} {
		var n int64
		if err := sn.tx.QueryRowContext(sn.ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
			return nil, storeError(err)
		}
		out[table] = n
	}
	return out, nil
}

func validateGeneration(g string) error {
	if !generationPattern().MatchString(g) {
		return invalidf("invalid generation")
	}
	return nil
}

func validateProject(project string) error {
	if !projectIDPattern().MatchString(project) {
		return invalidf("invalid project")
	}
	return nil
}

func validateSeat(seat string) error {
	if !seatIDPattern().MatchString(seat) || strings.Contains(seat, "..") || strings.HasSuffix(seat, ".") {
		return invalidf("invalid seat")
	}
	return nil
}

func validateStatus(status string) error {
	if !statusPattern().MatchString(status) {
		return invalidf("invalid status")
	}
	return nil
}

func validateLeaseRef(ref string) error {
	if len(ref) != 64 {
		return invalidf("invalid lease digest")
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return invalidf("invalid lease digest")
		}
	}
	return nil
}

func validateObservation(at int64) error {
	if at < 0 || at > storeMaxTimestamp {
		return invalidf("invalid timestamp")
	}
	return nil
}

func validateCount(n int64) error {
	if n <= 0 || n > storeMaxCounterAdd {
		return invalidf("invalid counter increment")
	}
	return nil
}

func validateRemaining(remaining *int) error {
	if remaining != nil && (*remaining < 0 || *remaining > 100) {
		return invalidf("invalid remaining quota")
	}
	return nil
}

func validateMAC(mac []byte) error {
	if len(mac) != 32 {
		return invalidf("invalid subscription mac")
	}
	return nil
}

func finiteRange(v, lo, hi float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= lo && v <= hi
}

func floorBucket(at int64) int64 {
	return at / StoreBucketMs * StoreBucketMs
}

func validateSample(v meter.Sample) ([]byte, error) {
	if !validID().MatchString(v.Machine) {
		return nil, invalidf("invalid machine")
	}
	if !validID().MatchString(v.Role) {
		return nil, invalidf("invalid role")
	}
	if err := validateObservation(v.At); err != nil {
		return nil, err
	}
	if v.Heartbeat < 0 || v.Heartbeat > storeMaxTimestamp {
		return nil, invalidf("invalid heartbeat")
	}
	if v.Total <= 0 || v.Total > storeMaxTotalMiB {
		return nil, invalidf("invalid total memory")
	}
	if v.Free < 0 || v.Free > v.Total {
		return nil, invalidf("invalid free memory")
	}
	if !finiteRange(v.CPU, 0, 100) || !finiteRange(v.Disk, 0, 100) || !finiteRange(v.Other, 0, 100) {
		return nil, invalidf("invalid percentage")
	}
	if v.Other > v.CPU {
		return nil, invalidf("other cpu exceeds total cpu")
	}
	if !finiteRange(v.Load, 0, 1e9) {
		return nil, invalidf("invalid load")
	}
	if len(v.Runs) > storeMaxRuns {
		return nil, invalidf("too many runs")
	}
	for id, u := range v.Runs {
		if !validID().MatchString(id) {
			return nil, invalidf("invalid run id")
		}
		if !finiteRange(u.CPU, 0, 100) || u.MiB < 0 || u.MiB > storeMaxTotalMiB {
			return nil, invalidf("invalid run usage")
		}
	}
	if len(v.Runs) == 0 {
		return []byte(`{}`), nil
	}
	raw, err := json.Marshal(v.Runs)
	if err != nil || len(raw) > storeMaxRunsJSON {
		return nil, invalidf("oversize run detail")
	}
	return raw, nil
}

// PutSample stores one raw sample at step_ms=0,bucket_ms=At.
func (s *Store) PutSample(ctx context.Context, v meter.Sample) error {
	if s == nil {
		return ErrClosed
	}
	runs, err := validateSample(v)
	if err != nil {
		return err
	}
	return s.withWrite(ctx, func(tx *sql.Tx) (bool, error) {
		if err := s.putSampleTx(ctx, tx, v, runs); err != nil {
			return false, err
		}
		return true, nil
	})
}

// PutSamples stores a bounded batch of raw samples atomically. Duplicate or
// out-of-order timestamps and any invalid member reject the whole batch before
// commit.
func (s *Store) PutSamples(ctx context.Context, vs []meter.Sample) error {
	if s == nil {
		return ErrClosed
	}
	if len(vs) == 0 || len(vs) > storeMaxBatch {
		return invalidf("invalid sample batch size")
	}
	runs := make([][]byte, len(vs))
	lastAt := make(map[string]int64)
	for i := range vs {
		raw, err := validateSample(vs[i])
		if err != nil {
			return err
		}
		runs[i] = raw
		if prev, ok := lastAt[vs[i].Machine]; ok && vs[i].At <= prev {
			return duplicatef("duplicate or reordered batch sample")
		}
		lastAt[vs[i].Machine] = vs[i].At
	}
	return s.withWrite(ctx, func(tx *sql.Tx) (bool, error) {
		for i := range vs {
			if err := s.putSampleTx(ctx, tx, vs[i], runs[i]); err != nil {
				return false, err
			}
		}
		return true, nil
	})
}

func (s *Store) putSampleTx(ctx context.Context, tx *sql.Tx, v meter.Sample, runsJSON []byte) error {
	var prev sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(at_ms) FROM samples WHERE machine=?`, v.Machine).Scan(&prev); err != nil {
		return storeError(err)
	}
	if prev.Valid && v.At <= prev.Int64 {
		return duplicatef("duplicate or stale sample")
	}
	online := 0
	if v.Online {
		online = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO samples(machine,bucket_ms,step_ms,at_ms,n,role,online,heartbeat_ms,total_mib,free_mib,cpu,load,disk,other,runs_json) VALUES(?,?,0,?,1,?,?,?,?,?,?,?,?,?,?)`,
		v.Machine, v.At, v.At, v.Role, online, v.Heartbeat, v.Total, v.Free, v.CPU, v.Load, v.Disk, v.Other, runsJSON)
	if err != nil {
		e := storeError(err)
		if errors.Is(e, ErrInvalid) {
			return duplicatef("duplicate sample")
		}
		if strings.Contains(strings.ToLower(err.Error()), "constraint") {
			return duplicatef("duplicate sample")
		}
		return e
	}
	return nil
}

// AddHeartbeat coalesces one daemon/project heartbeat into its 5-minute bucket.
func (s *Store) AddHeartbeat(ctx context.Context, project string, atMs int64) error {
	return s.AddHeartbeatN(ctx, project, atMs, 1)
}

// AddHeartbeatN coalesces n heartbeats into the 5-minute bucket.
func (s *Store) AddHeartbeatN(ctx context.Context, project string, atMs, n int64) error {
	if s == nil {
		return ErrClosed
	}
	if err := validateProject(project); err != nil {
		return err
	}
	if err := validateObservation(atMs); err != nil {
		return err
	}
	if err := validateCount(n); err != nil {
		return err
	}
	return s.withWrite(ctx, func(tx *sql.Tx) (bool, error) {
		if err := addCounterTx(ctx, tx, "heartbeats", "project", project, atMs, n); err != nil {
			return false, err
		}
		return true, nil
	})
}

// AddLeaseHeartbeat coalesces one lease heartbeat keyed by the opaque grant
// digest (never the token).
func (s *Store) AddLeaseHeartbeat(ctx context.Context, leaseRef string, atMs int64) error {
	return s.AddLeaseHeartbeatN(ctx, leaseRef, atMs, 1)
}

// AddLeaseHeartbeatN coalesces n lease heartbeats into the 5-minute bucket.
func (s *Store) AddLeaseHeartbeatN(ctx context.Context, leaseRef string, atMs, n int64) error {
	if s == nil {
		return ErrClosed
	}
	if err := validateLeaseRef(leaseRef); err != nil {
		return err
	}
	if err := validateObservation(atMs); err != nil {
		return err
	}
	if err := validateCount(n); err != nil {
		return err
	}
	return s.withWrite(ctx, func(tx *sql.Tx) (bool, error) {
		if err := addCounterTx(ctx, tx, "lease_heartbeats", "lease_ref", leaseRef, atMs, n); err != nil {
			return false, err
		}
		return true, nil
	})
}

// AddReconcileTick coalesces one reconcile tick into its 5-minute bucket. live
// records the observed live-owner count (0/1 for a boolean tick) and coalesces
// as the bucket peak.
func (s *Store) AddReconcileTick(ctx context.Context, project string, atMs, live int64) error {
	return s.AddReconcileTickN(ctx, project, atMs, live, 1)
}

// AddReconcileTickN coalesces n reconcile ticks into the 5-minute bucket.
func (s *Store) AddReconcileTickN(ctx context.Context, project string, atMs, live, n int64) error {
	if s == nil {
		return ErrClosed
	}
	if err := validateProject(project); err != nil {
		return err
	}
	if err := validateObservation(atMs); err != nil {
		return err
	}
	if err := validateCount(n); err != nil {
		return err
	}
	if live < 0 || live > storeMaxTimestamp {
		return invalidf("invalid live count")
	}
	return s.withWrite(ctx, func(tx *sql.Tx) (bool, error) {
		var maxAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(at_ms) FROM reconcile_ticks WHERE project=?`, project).Scan(&maxAt); err != nil {
			return false, storeError(err)
		}
		if maxAt.Valid && atMs <= maxAt.Int64 {
			return false, duplicatef("duplicate or stale reconcile tick")
		}
		bucket := floorBucket(atMs)
		var prevAt, prevN, prevLive int64
		err := tx.QueryRowContext(ctx, `SELECT at_ms,n,live FROM reconcile_ticks WHERE project=? AND bucket_ms=?`, project, bucket).Scan(&prevAt, &prevN, &prevLive)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = tx.ExecContext(ctx, `INSERT INTO reconcile_ticks(project,bucket_ms,at_ms,n,live) VALUES(?,?,?,?,?)`, project, bucket, atMs, n, live)
			if err != nil {
				return false, storeError(err)
			}
			return true, nil
		}
		if err != nil {
			return false, storeError(err)
		}
		if prevAt < 0 || prevN <= 0 || prevLive < 0 {
			return false, fmt.Errorf("%w: invalid reconcile row", ErrCorrupt)
		}
		if atMs <= prevAt {
			return false, duplicatef("duplicate or stale reconcile tick")
		}
		nextN, err := checkedAddCount(prevN, n)
		if err != nil {
			return false, err
		}
		if live < prevLive {
			live = prevLive
		}
		_, err = tx.ExecContext(ctx, `UPDATE reconcile_ticks SET at_ms=?,n=?,live=? WHERE project=? AND bucket_ms=?`, atMs, nextN, live, project, bucket)
		if err != nil {
			return false, storeError(err)
		}
		return true, nil
	})
}

func addCounterTx(ctx context.Context, tx *sql.Tx, table, keyCol, key string, atMs, n int64) error {
	var maxAt sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(at_ms) FROM `+table+` WHERE `+keyCol+`=?`, key).Scan(&maxAt); err != nil {
		return storeError(err)
	}
	if maxAt.Valid && atMs <= maxAt.Int64 {
		return duplicatef("duplicate or stale counter observation")
	}
	bucket := floorBucket(atMs)
	var prevAt, prevN int64
	err := tx.QueryRowContext(ctx, `SELECT at_ms,n FROM `+table+` WHERE `+keyCol+`=? AND bucket_ms=?`, key, bucket).Scan(&prevAt, &prevN)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `INSERT INTO `+table+`(`+keyCol+`,bucket_ms,at_ms,n) VALUES(?,?,?,?)`, key, bucket, atMs, n)
		if err != nil {
			return storeError(err)
		}
		return nil
	}
	if err != nil {
		return storeError(err)
	}
	if prevAt < 0 || prevN <= 0 {
		return fmt.Errorf("%w: invalid counter row", ErrCorrupt)
	}
	if atMs <= prevAt {
		return duplicatef("duplicate or stale counter observation")
	}
	nextN, err := checkedAddCount(prevN, n)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE `+table+` SET at_ms=?,n=? WHERE `+keyCol+`=? AND bucket_ms=?`, atMs, nextN, key, bucket)
	if err != nil {
		return storeError(err)
	}
	return nil
}

func checkedAddCount(a, b int64) (int64, error) {
	if a <= 0 || b <= 0 || a > math.MaxInt64-b {
		return 0, invalidf("counter overflow")
	}
	return a + b, nil
}

// PutSubscription replaces the latest-only subscription row for a seat. A
// host-only MAC must be exactly 32 bytes.
func (s *Store) PutSubscription(ctx context.Context, seat string, atMs int64, remaining *int, status string, mac []byte) error {
	if s == nil {
		return ErrClosed
	}
	if err := validateSeat(seat); err != nil {
		return err
	}
	if err := validateObservation(atMs); err != nil {
		return err
	}
	if err := validateRemaining(remaining); err != nil {
		return err
	}
	if err := validateStatus(status); err != nil {
		return err
	}
	if err := validateMAC(mac); err != nil {
		return err
	}
	macCopy := append([]byte(nil), mac...)
	var rem any
	if remaining != nil {
		rem = *remaining
	}
	return s.withWrite(ctx, func(tx *sql.Tx) (bool, error) {
		var prevAt int64
		err := tx.QueryRowContext(ctx, `SELECT at_ms FROM subscriptions WHERE seat=?`, seat).Scan(&prevAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO subscriptions(seat,at_ms,remaining,status,mac) VALUES(?,?,?,?,?)`, seat, atMs, rem, status, macCopy)
			if err != nil {
				return false, storeError(err)
			}
			return true, nil
		case err != nil:
			return false, storeError(err)
		}
		if prevAt < 0 {
			return false, fmt.Errorf("%w: invalid subscription row", ErrCorrupt)
		}
		if atMs <= prevAt {
			return false, duplicatef("duplicate or stale subscription")
		}
		_, err = tx.ExecContext(ctx, `UPDATE subscriptions SET at_ms=?,remaining=?,status=?,mac=? WHERE seat=?`, atMs, rem, status, macCopy, seat)
		if err != nil {
			return false, storeError(err)
		}
		return true, nil
	})
}

// PutQuotaSnapshot coalesces the latest quota observation for a seat in its
// 5-minute bucket.
func (s *Store) PutQuotaSnapshot(ctx context.Context, seat string, atMs int64, remaining *int, status string) error {
	if s == nil {
		return ErrClosed
	}
	if err := validateSeat(seat); err != nil {
		return err
	}
	if err := validateObservation(atMs); err != nil {
		return err
	}
	if err := validateRemaining(remaining); err != nil {
		return err
	}
	if err := validateStatus(status); err != nil {
		return err
	}
	var rem any
	if remaining != nil {
		rem = *remaining
	}
	bucket := floorBucket(atMs)
	return s.withWrite(ctx, func(tx *sql.Tx) (bool, error) {
		var maxAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(at_ms) FROM quota_snapshots WHERE seat=?`, seat).Scan(&maxAt); err != nil {
			return false, storeError(err)
		}
		if maxAt.Valid && atMs <= maxAt.Int64 {
			return false, duplicatef("duplicate or stale quota snapshot")
		}
		var prevAt int64
		err := tx.QueryRowContext(ctx, `SELECT at_ms FROM quota_snapshots WHERE seat=? AND bucket_ms=?`, seat, bucket).Scan(&prevAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO quota_snapshots(seat,bucket_ms,at_ms,remaining,status) VALUES(?,?,?,?,?)`, seat, bucket, atMs, rem, status)
		case err != nil:
			return false, storeError(err)
		default:
			if prevAt < 0 || atMs <= prevAt {
				return false, duplicatef("duplicate or stale quota snapshot")
			}
			_, err = tx.ExecContext(ctx, `UPDATE quota_snapshots SET at_ms=?,remaining=?,status=? WHERE seat=? AND bucket_ms=?`, atMs, rem, status, seat, bucket)
		}
		if err != nil {
			return false, storeError(err)
		}
		return true, nil
	})
}

// PutQuota is an alias for PutQuotaSnapshot.
func (s *Store) PutQuota(ctx context.Context, seat string, atMs int64, remaining *int, status string) error {
	return s.PutQuotaSnapshot(ctx, seat, atMs, remaining, status)
}

func (s *Store) withWrite(ctx context.Context, fn func(*sql.Tx) (bool, error)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.readOnly || s.writer == nil {
		return ErrReadOnly
	}
	if s.needsMaintenanceLocked() {
		if err := s.maintainLocked(ctx); err != nil && !errors.Is(err, ErrFull) {
			return err
		}
	}
	if err := s.admitLocked(); err != nil {
		if errors.Is(err, ErrFull) {
			s.pendingLost++
			s.noteAlertLocked()
			_ = s.flushLostLocked(ctx)
		}
		return err
	}
	if err := checkStoreIdentity(s.path, s.fileID); err != nil {
		return err
	}
	err := s.runTxLocked(ctx, false, fn)
	if errors.Is(err, ErrFull) {
		s.pendingLost++
		s.noteAlertLocked()
		_ = s.flushLostLocked(ctx)
	}
	return err
}

func (s *Store) noteAlertLocked() {
	s.fullAlerts.Add(1)
	if s.alert != nil {
		s.alert("TELEMETRY_FULL")
	}
}

func (s *Store) runTxLocked(ctx context.Context, maintenance bool, fn func(*sql.Tx) (bool, error)) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return storeError(err)
	}
	changed, err := fn(tx)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	lost := int64(0)
	if !changed {
		if s.pendingLost > 0 {
			lost = s.pendingLost
			changed = true
		} else {
			_ = tx.Rollback()
			return nil
		}
	} else if s.pendingLost > 0 {
		lost = s.pendingLost
	}
	if changed {
		if err := s.bumpMetaTx(ctx, tx, maintenance, lost); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return storeError(err)
		}
		if lost > 0 {
			s.pendingLost -= lost
		}
		if s.walBytesExceeded() {
			_ = s.checkpointLocked(ctx, "TRUNCATE")
		}
	}
	return nil
}

func (s *Store) bumpMetaTx(ctx context.Context, tx *sql.Tx, maintenance bool, lost int64) error {
	nowMs := s.now().UnixMilli()
	if nowMs < 0 {
		nowMs = 0
	}
	var res sql.Result
	var err error
	if maintenance {
		res, err = tx.ExecContext(ctx, `UPDATE telemetry_meta SET revision=revision+1,lost=lost+?,maintenance_ms=? WHERE singleton=1`, lost, nowMs)
	} else {
		res, err = tx.ExecContext(ctx, `UPDATE telemetry_meta SET revision=revision+1,lost=lost+? WHERE singleton=1`, lost)
	}
	if err != nil {
		return storeError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return storeError(err)
	}
	if n != 1 {
		return fmt.Errorf("%w: metadata update affected %d rows", ErrCorrupt, n)
	}
	return nil
}

func (s *Store) flushLostLocked(ctx context.Context) error {
	if s.pendingLost <= 0 || s.writer == nil || s.closed {
		return nil
	}
	lost := s.pendingLost
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return storeError(err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE telemetry_meta SET revision=revision+1,lost=lost+? WHERE singleton=1`, lost)
	if err != nil {
		_ = tx.Rollback()
		return storeError(err)
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		_ = tx.Rollback()
		if err != nil {
			return storeError(err)
		}
		return fmt.Errorf("%w: metadata update affected %d rows", ErrCorrupt, n)
	}
	if err := tx.Commit(); err != nil {
		return storeError(err)
	}
	s.pendingLost -= lost
	return nil
}

func (s *Store) storeSizesLocked() (main, wal, shm int64, err error) {
	var st unix.Stat_t
	if err = unix.Lstat(s.path, &st); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, 0, ErrClosed
		}
		return 0, 0, 0, err
	}
	main = st.Size
	for i, suffix := range []string{"-wal", "-shm"} {
		p := s.path + suffix
		if lerr := unix.Lstat(p, &st); lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				continue
			}
			return 0, 0, 0, lerr
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o7777 != 0o600 || st.Nlink != 1 {
			return 0, 0, 0, errors.New("unsafe telemetry sidecar")
		}
		if i == 0 {
			wal = st.Size
		} else {
			shm = st.Size
		}
	}
	return main, wal, shm, nil
}

func (s *Store) needsMaintenanceLocked() bool {
	main, wal, _, err := s.storeSizesLocked()
	if err != nil {
		return false
	}
	return main >= s.highWaterMain || wal >= s.highWaterWAL
}

func (s *Store) walBytesExceeded() bool {
	_, wal, _, err := s.storeSizesLocked()
	return err == nil && wal >= s.highWaterWAL
}

func (s *Store) admitLocked() error {
	main, wal, shm, err := s.storeSizesLocked()
	if err != nil {
		return err
	}
	if main > s.maxMainBytes || wal > s.maxWALBytes || shm > s.maxAuxBytes || main+wal+shm > s.maxTotalBytes {
		return ErrFull
	}
	headroom := int64(2 * StorePageSize)
	if main+headroom > s.maxMainBytes || wal+4*headroom > s.maxWALBytes || main+wal+shm+5*headroom > s.maxTotalBytes {
		return ErrFull
	}
	return nil
}

func (s *Store) checkpointLocked(ctx context.Context, mode string) error {
	switch mode {
	case "PASSIVE", "FULL", "RESTART", "TRUNCATE":
	default:
		return invalidf("invalid checkpoint mode")
	}
	rows, err := s.writer.QueryContext(ctx, `PRAGMA wal_checkpoint(`+mode+`)`)
	if err != nil {
		return storeError(err)
	}
	defer rows.Close()
	if rows.Next() {
		var busy, logFrames, checkpointed int
		if err := rows.Scan(&busy, &logFrames, &checkpointed); err != nil {
			return storeError(err)
		}
	}
	if err := rows.Err(); err != nil {
		return storeError(err)
	}
	return nil
}

// Maintain compacts old raw samples, enforces the 14-day retention, runs
// bounded truncating checkpoints/incremental vacuum and sheds optional per-run
// detail only when the store remains above high water.
func (s *Store) Maintain(ctx context.Context) error {
	if s == nil {
		return ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.readOnly || s.writer == nil {
		return ErrReadOnly
	}
	return s.maintainLocked(ctx)
}

func (s *Store) maintainLocked(ctx context.Context) error {
	if err := checkStoreIdentity(s.path, s.fileID); err != nil {
		return err
	}
	nowMs := s.now().UnixMilli()
	changed := false
	for i := 0; i < storeMaintenanceTx; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		did, err := s.compactOnceLocked(ctx, nowMs)
		if err != nil {
			return err
		}
		if !did {
			break
		}
		changed = true
	}
	for i := 0; i < storeMaintenanceTx; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		did, err := s.deleteExpiredOnceLocked(ctx, nowMs)
		if err != nil {
			return err
		}
		if !did {
			break
		}
		changed = true
	}
	_ = s.checkpointLocked(ctx, "TRUNCATE")
	for i := 0; i < 8; i++ {
		if _, err := s.writer.ExecContext(ctx, `PRAGMA incremental_vacuum(128)`); err != nil {
			return storeError(err)
		}
		var free int64
		if err := s.writer.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil {
			return storeError(err)
		}
		if free == 0 {
			break
		}
		changed = true
	}
	if s.needsMaintenanceLocked() {
		for i := 0; i < storeMaintenanceTx; i++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			did, err := s.shedRunsOnceLocked(ctx)
			if err != nil {
				return err
			}
			if !did {
				break
			}
			changed = true
			if !s.needsMaintenanceLocked() {
				break
			}
		}
		_ = s.checkpointLocked(ctx, "TRUNCATE")
		for i := 0; i < 8; i++ {
			if _, err := s.writer.ExecContext(ctx, `PRAGMA incremental_vacuum(128)`); err != nil {
				return storeError(err)
			}
			var free int64
			if err := s.writer.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil {
				return storeError(err)
			}
			if free == 0 {
				break
			}
		}
	}
	if s.pendingLost > 0 {
		if err := s.flushLostLocked(ctx); err != nil {
			return err
		}
	}
	_ = changed
	return nil
}

func (s *Store) compactOnceLocked(ctx context.Context, nowMs int64) (bool, error) {
	cutoff := nowMs - s.rawRetention
	if cutoff <= 0 {
		return false, nil
	}
	cutoffBucket := floorBucket(cutoff)
	if cutoffBucket <= 0 {
		return false, nil
	}
	var did bool
	err := s.runTxLocked(ctx, true, func(tx *sql.Tx) (bool, error) {
		rows, err := tx.QueryContext(ctx, `SELECT machine,bucket_ms,at_ms,n,role,online,heartbeat_ms,total_mib,free_mib,cpu,load,disk,other FROM samples WHERE step_ms=0 AND at_ms<? ORDER BY at_ms,machine LIMIT ?`, cutoffBucket, storeCompactBatch)
		if err != nil {
			return false, storeError(err)
		}
		type groupKey struct {
			machine string
			bucket  int64
		}
		type compactGroup struct {
			n        int64
			sumCPU   float64
			sumLoad  float64
			sumOther float64
			maxDisk  float64
			minFree  int64
			lastAt   int64
			role     string
			online   bool
			hb       int64
			total    int64
		}
		var order []groupKey
		groups := map[groupKey]*compactGroup{}
		type rawPK struct {
			machine string
			at      int64
		}
		var selected []rawPK
		for rows.Next() {
			var machine string
			var bucket, atMs, n, hb, total, free int64
			var role string
			var online int
			var cpu, load, disk, other float64
			if err := rows.Scan(&machine, &bucket, &atMs, &n, &role, &online, &hb, &total, &free, &cpu, &load, &disk, &other); err != nil {
				rows.Close()
				return false, storeError(err)
			}
			if bucket != atMs || atMs < 0 || n <= 0 || total <= 0 || free < 0 || free > total ||
				!finiteRange(cpu, 0, 100) || !finiteRange(load, 0, 1e9) ||
				!finiteRange(disk, 0, 100) || !finiteRange(other, 0, 100) || hb < 0 {
				rows.Close()
				return false, fmt.Errorf("%w: invalid raw sample row", ErrCorrupt)
			}
			key := groupKey{machine: machine, bucket: floorBucket(atMs)}
			g, ok := groups[key]
			if !ok {
				g = &compactGroup{minFree: free, maxDisk: disk}
				groups[key] = g
				order = append(order, key)
			}
			if g.n == 0 {
				g.lastAt = atMs
				g.role = role
				g.online = online != 0
				g.hb = hb
				g.total = total
			}
			if g.n > math.MaxInt64-n {
				rows.Close()
				return false, invalidf("compaction counter overflow")
			}
			g.n += n
			g.sumCPU += cpu * float64(n)
			g.sumLoad += load * float64(n)
			g.sumOther += other * float64(n)
			if disk > g.maxDisk {
				g.maxDisk = disk
			}
			if free < g.minFree {
				g.minFree = free
			}
			if atMs > g.lastAt {
				g.lastAt = atMs
				g.role = role
				g.online = online != 0
				g.hb = hb
				g.total = total
			}
			selected = append(selected, rawPK{machine: machine, at: atMs})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return false, storeError(err)
		}
		rows.Close()
		if len(selected) == 0 {
			return false, nil
		}
		for _, k := range order {
			g := groups[k]
			if g.n <= 0 || !finiteRange(g.sumCPU, 0, float64(g.n)*100) ||
				!finiteRange(g.sumLoad, 0, float64(g.n)*1e9) || !finiteRange(g.sumOther, 0, float64(g.n)*100) {
				return false, fmt.Errorf("%w: invalid compaction aggregate", ErrCorrupt)
			}
			meanCPU := g.sumCPU / float64(g.n)
			meanLoad := g.sumLoad / float64(g.n)
			meanOther := g.sumOther / float64(g.n)
			online := 0
			if g.online {
				online = 1
			}
			var prevN, prevAt, prevHB, prevTotal, prevFree int64
			var prevRole string
			var prevOnline int
			var prevCPU, prevLoad, prevDisk, prevOther float64
			err := tx.QueryRowContext(ctx, `SELECT n,at_ms,role,online,heartbeat_ms,total_mib,free_mib,cpu,load,disk,other FROM samples WHERE machine=? AND step_ms=300000 AND bucket_ms=?`, k.machine, k.bucket).Scan(
				&prevN, &prevAt, &prevRole, &prevOnline, &prevHB, &prevTotal, &prevFree, &prevCPU, &prevLoad, &prevDisk, &prevOther)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				_, err = tx.ExecContext(ctx, `INSERT INTO samples(machine,bucket_ms,step_ms,at_ms,n,role,online,heartbeat_ms,total_mib,free_mib,cpu,load,disk,other,runs_json) VALUES(?,?,300000,?,?,?,?,?,?,?,?,?,?,?,?)`,
					k.machine, k.bucket, g.lastAt, g.n, g.role, online, g.hb, g.total, g.minFree, meanCPU, meanLoad, g.maxDisk, meanOther, []byte(`{}`))
			case err != nil:
				return false, storeError(err)
			default:
				if prevN <= 0 || prevAt < 0 || prevTotal <= 0 || prevFree < 0 || prevFree > prevTotal {
					return false, fmt.Errorf("%w: invalid compacted row", ErrCorrupt)
				}
				newN, err := checkedAddCount(prevN, g.n)
				if err != nil {
					return false, err
				}
				mergedCPU := (prevCPU*float64(prevN) + g.sumCPU) / float64(newN)
				mergedLoad := (prevLoad*float64(prevN) + g.sumLoad) / float64(newN)
				mergedOther := (prevOther*float64(prevN) + g.sumOther) / float64(newN)
				mergedDisk := math.Max(prevDisk, g.maxDisk)
				mergedFree := min(prevFree, g.minFree)
				mergedAt, mergedRole, mergedOnline := prevAt, prevRole, prevOnline
				mergedHB, mergedTotal := prevHB, prevTotal
				if g.lastAt > prevAt {
					mergedAt = g.lastAt
					mergedRole = g.role
					mergedOnline = online
					mergedHB = g.hb
					mergedTotal = g.total
				}
				_, err = tx.ExecContext(ctx, `UPDATE samples SET at_ms=?,n=?,role=?,online=?,heartbeat_ms=?,total_mib=?,free_mib=?,cpu=?,load=?,disk=?,other=?,runs_json=? WHERE machine=? AND step_ms=300000 AND bucket_ms=?`,
					mergedAt, newN, mergedRole, mergedOnline, mergedHB, mergedTotal, mergedFree, mergedCPU, mergedLoad, mergedDisk, mergedOther, []byte(`{}`), k.machine, k.bucket)
			}
			if err != nil {
				return false, storeError(err)
			}
		}
		stmt, err := tx.PrepareContext(ctx, `DELETE FROM samples WHERE machine=? AND step_ms=0 AND bucket_ms=?`)
		if err != nil {
			return false, storeError(err)
		}
		defer stmt.Close()
		for _, pk := range selected {
			if _, err := stmt.ExecContext(ctx, pk.machine, pk.at); err != nil {
				return false, storeError(err)
			}
		}
		did = true
		return true, nil
	})
	return did, err
}

func (s *Store) deleteExpiredOnceLocked(ctx context.Context, nowMs int64) (bool, error) {
	cutoff := nowMs - s.retention
	if cutoff <= 0 {
		return false, nil
	}
	queries := []string{
		`DELETE FROM samples WHERE (machine,step_ms,bucket_ms) IN (SELECT machine,step_ms,bucket_ms FROM samples WHERE at_ms<? ORDER BY machine,step_ms,bucket_ms LIMIT ?)`,
		`DELETE FROM heartbeats WHERE (project,bucket_ms) IN (SELECT project,bucket_ms FROM heartbeats WHERE at_ms<? ORDER BY project,bucket_ms LIMIT ?)`,
		`DELETE FROM subscriptions WHERE seat IN (SELECT seat FROM subscriptions WHERE at_ms<? ORDER BY seat LIMIT ?)`,
		`DELETE FROM lease_heartbeats WHERE (lease_ref,bucket_ms) IN (SELECT lease_ref,bucket_ms FROM lease_heartbeats WHERE at_ms<? ORDER BY lease_ref,bucket_ms LIMIT ?)`,
		`DELETE FROM reconcile_ticks WHERE (project,bucket_ms) IN (SELECT project,bucket_ms FROM reconcile_ticks WHERE at_ms<? ORDER BY project,bucket_ms LIMIT ?)`,
		`DELETE FROM quota_snapshots WHERE (seat,bucket_ms) IN (SELECT seat,bucket_ms FROM quota_snapshots WHERE at_ms<? ORDER BY seat,bucket_ms LIMIT ?)`,
	}
	var did bool
	err := s.runTxLocked(ctx, true, func(tx *sql.Tx) (bool, error) {
		for _, q := range queries {
			res, err := tx.ExecContext(ctx, q, cutoff, storeDeleteBatch)
			if err != nil {
				return false, storeError(err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return false, storeError(err)
			}
			if n > 0 {
				did = true
			}
		}
		return did, nil
	})
	return did, err
}

func (s *Store) shedRunsOnceLocked(ctx context.Context) (bool, error) {
	var did bool
	err := s.runTxLocked(ctx, true, func(tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, `UPDATE samples SET runs_json=? WHERE (machine,step_ms,bucket_ms) IN (SELECT machine,step_ms,bucket_ms FROM samples WHERE runs_json!=? ORDER BY machine,step_ms,bucket_ms LIMIT ?)`, []byte(`{}`), []byte(`{}`), storeShedBatch)
		if err != nil {
			return false, storeError(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, storeError(err)
		}
		did = n > 0
		return did, nil
	})
	return did, err
}
