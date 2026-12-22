package book

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Stable verification phase errors. They are deliberately exported so the CLI
// and higher layers can report a safe code without leaking Book payloads.
var (
	ErrBookSchema        = errors.New("BOOK_SCHEMA")
	ErrBookChain         = errors.New("BOOK_CHAIN")
	ErrBookStateMismatch = errors.New("BOOK_STATE_MISMATCH")
	ErrBookReduce        = errors.New("BOOK_REDUCE")
	ErrBookProof         = errors.New("BOOK_PROOF")
	ErrBookBusy          = errors.New("BOOK_BUSY")
)

const (
	headReceiptVersion = 1
	headReceiptLimit   = 4096
)

// HeadReceipt pins a verified prefix in a separate private directory.
type HeadReceipt struct {
	Version     int    `json:"version"`
	Format      int    `json:"format"`
	Seq         int    `json:"seq"`
	HeadSHA256  string `json:"head_sha256"`
	StateSHA256 string `json:"state_sha256"`
}

// VerifyResult is the redacted result of a full verification. State and
// ProofIDs are available to upper layers (for release.Green) but never emitted
// by the CLI JSON contract.
type VerifyResult struct {
	OK          bool     `json:"ok"`
	Format      int      `json:"format"`
	Seq         int      `json:"seq"`
	HeadSHA256  string   `json:"head_sha256"`
	StateSHA256 string   `json:"state_sha256"`
	Proofs      int      `json:"proofs"`
	GreenProofs int      `json:"green_proofs"`
	ProofIDs    []string `json:"-"`
	State       State    `json:"-"`
}

func verifyError(code error, detail string) error {
	return fmt.Errorf("%w: %s", code, detail)
}

// A cancelled transaction can surface as ErrTxDone, a closed Rows or a
// driver-specific error. Never classify it as corruption or contention.
func verifySQLError(ctx context.Context, err, phase error, detail string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	msg := strings.ToLower(err.Error())
	if errors.Is(err, ErrMaintenance) || strings.Contains(msg, "database is locked") || strings.Contains(msg, "sqlite_busy") {
		return verifyError(ErrBookBusy, "book is busy or fenced")
	}
	return verifyError(phase, detail)
}

func validBookHash(h string) bool { return decisionDigest.MatchString(h) }

func validHeadForSeq(seq int, head string) bool {
	if seq == 0 {
		return head == ""
	}
	return seq > 0 && validBookHash(head)
}

func parseHeadReceipt(raw []byte) (HeadReceipt, error) {
	var r HeadReceipt
	if len(raw) == 0 || len(raw) > headReceiptLimit || jsonv2.Unmarshal(raw, &r, jsonv2.RejectUnknownMembers(true)) != nil {
		return HeadReceipt{}, verifyError(ErrBookChain, "head receipt is malformed")
	}
	canonical, err := jsonv2.Marshal(r)
	if err != nil || !bytes.Equal(raw, canonical) || r.Version != headReceiptVersion ||
		(r.Format != 0 && r.Format != projectionFormat) || !validHeadForSeq(r.Seq, r.HeadSHA256) || !validBookHash(r.StateSHA256) {
		return HeadReceipt{}, verifyError(ErrBookChain, "head receipt is invalid")
	}
	return r, nil
}

// Keep every operation, including the lock, staging and rename, relative to
// the same checked directory FD. A receipt is never a Book sidecar.
type receiptFile struct {
	dir  *os.File
	id   fileIdentity
	name string
	lock *os.File
}

func openReceipt(ctx context.Context, path, bookPath string, bookDir fileIdentity, pin bool) (*receiptFile, error) {
	abs, err := filepath.Abs(path)
	if err != nil || strings.TrimSpace(path) == "" || abs == filepath.Dir(bookPath) || strings.HasPrefix(abs, filepath.Dir(bookPath)+"/") {
		return nil, verifyError(ErrBookChain, "use a separate head receipt directory")
	}
	dir, err := openDirNoFollow(filepath.Dir(abs), false)
	if err != nil {
		return nil, verifyError(ErrBookChain, "head receipt directory is unavailable")
	}
	var st unix.Stat_t
	if unix.Fstat(int(dir.Fd()), &st) != nil || !privateDirMode(st.Mode, !pin) || (fileIdentity{uint64(st.Dev), st.Ino}) == bookDir {
		dir.Close()
		return nil, verifyError(ErrBookChain, "head receipt directory is unsafe")
	}
	r := &receiptFile{dir: dir, id: fileIdentity{uint64(st.Dev), st.Ino}, name: filepath.Base(abs)}
	if pin {
		if err := r.lockExclusive(ctx); err != nil {
			r.close()
			return nil, err
		}
	}
	return r, nil
}

func (r *receiptFile) close() {
	if r.lock != nil {
		_ = r.lock.Close()
	}
	_ = r.dir.Close()
}

func (r *receiptFile) matches(name string, f *os.File) bool {
	var st, actual unix.Stat_t
	return unix.Fstatat(int(r.dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		unix.Fstat(int(f.Fd()), &actual) == nil && actual.Dev == st.Dev && actual.Ino == st.Ino &&
		actual.Mode == unix.S_IFREG|0600 && actual.Nlink == 1
}

// A lock survives receipt replacement. Wait without making cancellation
// depend on another process releasing its flock.
func (r *receiptFile) lockExclusive(ctx context.Context) error {
	name := r.name + ".lock"
	fd, err := unix.Openat(int(r.dir.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return verifyError(ErrBookChain, "head receipt lock is unavailable")
	}
	r.lock = os.NewFile(uintptr(fd), name)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !r.matches(name, r.lock) {
			return verifyError(ErrBookChain, "head receipt lock is unsafe")
		}
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return verifyError(ErrBookBusy, "head receipt cannot be locked")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (r *receiptFile) read() (*HeadReceipt, error) {
	validate := validateReadDirPath
	if r.lock != nil {
		validate = validateExistingDirPath
		if !r.matches(r.name+".lock", r.lock) {
			return nil, verifyError(ErrBookChain, "head receipt lock changed")
		}
	}
	if _, err := validate(r.dir.Name(), &r.id); err != nil {
		return nil, verifyError(ErrBookChain, "head receipt directory changed")
	}
	dirFD := int(r.dir.Fd())
	var st unix.Stat_t
	err := unix.Fstatat(dirFD, r.name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) && r.lock != nil {
		return nil, nil // only explicit pinning may initialize an absent receipt
	}
	if err != nil || st.Mode != unix.S_IFREG|0600 || st.Nlink != 1 {
		return nil, verifyError(ErrBookChain, "head receipt is missing or unsafe")
	}
	fd, err := unix.Openat(dirFD, r.name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, verifyError(ErrBookChain, "head receipt cannot be opened")
	}
	f := os.NewFile(uintptr(fd), r.name)
	defer f.Close()
	var actual unix.Stat_t
	if unix.Fstat(fd, &actual) != nil || actual.Dev != st.Dev || actual.Ino != st.Ino || actual.Mode != unix.S_IFREG|0600 || actual.Nlink != 1 {
		return nil, verifyError(ErrBookChain, "head receipt identity changed")
	}
	raw, err := io.ReadAll(io.LimitReader(f, headReceiptLimit+1))
	if err != nil || !r.matches(r.name, f) {
		return nil, verifyError(ErrBookChain, "head receipt cannot be read")
	}
	head, err := parseHeadReceipt(raw)
	if err != nil {
		return nil, err
	}
	return &head, nil
}

func (r *receiptFile) publish(ctx context.Context, old *HeadReceipt, result VerifyResult) error {
	next := HeadReceipt{headReceiptVersion, result.Format, result.Seq, result.HeadSHA256, result.StateSHA256}
	if old != nil {
		if old.Format != next.Format || old.Seq > next.Seq || old.Seq == next.Seq && *old != next {
			return verifyError(ErrBookChain, "head receipt would regress or conflict")
		}
		if *old == next {
			return r.syncDir() // also retry a previous post-rename sync failure
		}
	}
	raw, err := jsonv2.Marshal(next)
	if err != nil {
		return verifyError(ErrBookChain, "head receipt cannot be encoded")
	}
	dirFD := int(r.dir.Fd())
	name := ".book-head-" + rand.Text()
	fd, err := unix.Openat(dirFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return verifyError(ErrBookBusy, "head receipt cannot be staged")
	}
	published := false
	defer func() {
		if !published {
			_ = unix.Unlinkat(dirFD, name, 0)
		}
	}()
	tmp := os.NewFile(uintptr(fd), name)
	if err = tmp.Chmod(0600); err == nil {
		_, err = tmp.Write(raw)
	}
	if err == nil {
		err = tmp.Sync()
	}
	safe := r.matches(name, tmp)
	if closeErr := tmp.Close(); err != nil || closeErr != nil || !safe {
		return verifyError(ErrBookBusy, "head receipt cannot be staged")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Renameat(dirFD, name, dirFD, r.name); err != nil {
		return verifyError(ErrBookBusy, "head receipt cannot be published")
	}
	published = true
	return r.syncDir()
}

func (r *receiptFile) syncDir() error {
	if err := r.dir.Sync(); err != nil {
		return fmt.Errorf("%w: head receipt directory cannot be synced: %w", ErrBookBusy, err)
	}
	return nil
}

func verifySchemaManifest(ctx context.Context, tx *sql.Tx, sealed bool, format int) error {
	// Immutable reads report journal_mode=delete; their actual WAL header
	// was verified on the physical reader before any SQL ran.
	if !sealed {
		var mode string
		if err := tx.QueryRowContext(ctx, `PRAGMA main.journal_mode`).Scan(&mode); err != nil {
			return err
		}
		if mode != "wal" {
			return errBookSchema
		}
	}
	var version int
	if err := tx.QueryRowContext(ctx, `PRAGMA main.user_version`).Scan(&version); err != nil {
		return err
	}
	if version != format {
		return errBookSchema
	}
	want := make(map[string]bool, len(eventDDL)+1)
	for _, ddl := range eventDDL {
		want[ddl] = true
	}
	if format == projectionFormat {
		want[stateDDL] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT type,name,tbl_name,sql FROM main.sqlite_schema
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
			autoIndex = true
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

func verifyIntegrity(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA main.integrity_check`)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		if line != "ok" {
			return errBookSchema
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != 1 {
		return errBookSchema
	}
	return nil
}

func verifyStateRow(ctx context.Context, tx *sql.Tx) (projectionHead, []byte, error) {
	var h projectionHead
	var format, count int
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT format,seq,head_sha256,state_json,state_sha256,updated_at_ms,(SELECT count(*) FROM main.book_state)
		FROM main.book_state WHERE singleton=1`).Scan(&format, &h.seq, &h.hash, &raw, &h.checksum, &h.last, &count)
	if err != nil {
		return h, nil, verifySQLError(ctx, err, ErrBookStateMismatch, "book state row cannot be read")
	}
	if count != 1 || format != projectionFormat || h.last < int64(h.seq) || h.seq == 0 && h.last != 0 ||
		!validHeadForSeq(h.seq, h.hash) || h.checksum != projectionDigest(format, h.seq, h.hash, h.last, raw) {
		return h, nil, verifyError(ErrBookStateMismatch, "book state row digest or bounds are invalid")
	}
	return h, raw, nil
}

func verifyPrefix(receipt *HeadReceipt, s State, head string) error {
	if receipt == nil || receipt.Seq != s.Seq {
		return nil
	}
	canonical, err := marshalProjection(s)
	if err != nil || head != receipt.HeadSHA256 || projectionDigest(receipt.Format, s.Seq, head, s.Last, canonical) != receipt.StateSHA256 {
		return verifyError(ErrBookChain, "verified head receipt continuity failed")
	}
	return nil
}

func verifyReplay(ctx context.Context, tx *sql.Tx, receipt *HeadReceipt) (State, string, error) {
	var s State
	head := ""
	if err := verifyPrefix(receipt, s, head); err != nil {
		return State{}, "", err
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq,ts,entity_type,entity_id,event_kind,payload_json,sha256_prev,sha256
		FROM main.book_events ORDER BY seq`)
	if err != nil {
		return State{}, "", verifySQLError(ctx, err, ErrBookSchema, "book events cannot be read")
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return State{}, "", err
		}
		var seq int
		var m Mark
		var typ, prev, hash string
		var p []byte
		if err := rows.Scan(&seq, &m.At, &typ, &m.ID, &m.Kind, &p, &prev, &hash); err != nil {
			return State{}, "", verifySQLError(ctx, err, ErrBookChain, "book event row cannot be read")
		}
		if seq != s.Seq+1 || m.At <= s.Last || prev != head || digest(seq, m, typ, prev, p) != hash {
			return State{}, "", verifyError(ErrBookChain, fmt.Sprintf("broken event chain at seq %d", seq))
		}
		if err := reduceEvent(&s, seq, m, typ, p, reduceReplay); err != nil {
			return State{}, "", verifyError(ErrBookReduce, fmt.Sprintf("event patch cannot be reduced at seq %d", seq))
		}
		if typ == "book.Milestone" && s.Milestones[m.ID].SourceHead != prev {
			return State{}, "", verifyError(ErrBookReduce, fmt.Sprintf("milestone source head mismatch at seq %d", seq))
		}
		head = hash
		if err := verifyPrefix(receipt, s, head); err != nil {
			return State{}, "", err
		}
	}
	if err := rows.Err(); err != nil {
		return State{}, "", verifySQLError(ctx, err, ErrBookChain, "book events cannot be read")
	}
	if receipt != nil && receipt.Seq > s.Seq {
		return State{}, "", verifyError(ErrBookChain, "book is behind the verified receipt")
	}
	return s, head, nil
}

func verifySnapshot(ctx context.Context, tx *sql.Tx, sealed bool, format int, receipt *HeadReceipt) (VerifyResult, error) {
	if err := verifySchemaManifest(ctx, tx, sealed, format); err != nil {
		return VerifyResult{}, verifySQLError(ctx, err, ErrBookSchema, "book schema or version is unsupported")
	}
	if err := verifyIntegrity(ctx, tx); err != nil {
		return VerifyResult{}, verifySQLError(ctx, err, ErrBookSchema, "book integrity check failed")
	}
	if receipt != nil && receipt.Format != format {
		return VerifyResult{}, verifyError(ErrBookChain, "head receipt format differs")
	}
	var h projectionHead
	var raw []byte
	if format == projectionFormat {
		var err error
		h, raw, err = verifyStateRow(ctx, tx)
		if err != nil {
			return VerifyResult{}, err
		}
	}
	s, head, err := verifyReplay(ctx, tx, receipt)
	if err != nil {
		return VerifyResult{}, err
	}
	canonical, err := marshalProjection(s)
	if err != nil {
		return VerifyResult{}, verifyError(ErrBookStateMismatch, "replayed state cannot be canonicalized")
	}
	sum := projectionDigest(format, s.Seq, head, s.Last, canonical)
	if format == projectionFormat {
		projected, err := decodeProjection(h, raw)
		if err != nil {
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "book state envelope is invalid")
		}
		if s.Seq != h.seq || s.Last != h.last || head != h.hash || sum != h.checksum ||
			!bytes.Equal(canonical, raw) || !reflect.DeepEqual(s, projected) {
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "projection differs from full replay")
		}
	}
	ids := make([]string, 0, len(s.Proofs))
	for id := range s.Proofs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return VerifyResult{OK: true, Format: format, Seq: s.Seq, HeadSHA256: head, StateSHA256: sum,
		Proofs: len(ids), ProofIDs: ids, State: s}, nil
}

type verifyOptions struct {
	legacy  bool
	receipt string
	pin     bool
	check   func(State) error
	live    *Book
}

// The checked-out physical reader owns the directory flock (exclusive for
// immutable images). Keep it checked out even after SQL commit, through the
// final continuity check, proof gate, rename and directory fsync.
func verifyBook(ctx context.Context, path string, opts verifyOptions) (VerifyResult, error) {
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, err
	}
	abs, err := filepath.Abs(path)
	if err != nil || strings.TrimSpace(path) == "" {
		return VerifyResult{}, verifyError(ErrBookSchema, "book path is invalid")
	}
	dir, err := validateReadDirPath(filepath.Dir(abs), nil)
	if err != nil {
		return VerifyResult{}, verifyError(ErrBookSchema, "book directory is unsafe")
	}
	id, err := validateExistingFilePath(abs, nil)
	if err != nil || opts.live != nil && (opts.live.dirID != dir || opts.live.fileID != id) {
		return VerifyResult{}, verifyError(ErrBookSchema, "book file or generation is unsafe")
	}
	var file *receiptFile
	if opts.pin || opts.receipt != "" {
		file, err = openReceipt(ctx, opts.receipt, abs, dir, opts.pin)
		if err != nil {
			return VerifyResult{}, err
		}
		defer file.close()
	}
	db, sealed, err := openSnapshotReader(abs, dir, id)
	if err != nil {
		return VerifyResult{}, verifySQLError(ctx, err, ErrBookSchema, "book cannot be opened read-only")
	}
	acquireBookFDRef(id)
	defer releaseBookFDRef(id)
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return VerifyResult{}, verifySQLError(ctx, err, ErrBookSchema, "book cannot be opened read-only")
	}
	defer conn.Close()
	checkFence := func(raw any) error {
		dc, ok := raw.(*eventsDriverConn)
		if !ok || dc.fence == nil || dc.fence.id != dir || dc.id != id || dc.sealed != sealed {
			return ErrDenied
		}
		if _, err := validateReadDirPath(filepath.Dir(abs), &dir); err != nil {
			return err
		}
		if _, err := validateExistingFilePath(abs, &id); err != nil {
			return err
		}
		if closed, err := closedBook(abs); err != nil || closed != sealed {
			return ErrDenied
		}
		return dc.fence.checkJournal(abs)
	}
	if err := conn.Raw(checkFence); err != nil {
		return VerifyResult{}, verifySQLError(ctx, err, ErrBookSchema, "book changed during open")
	}
	var receipt *HeadReceipt
	if file != nil {
		receipt, err = file.read()
		if err != nil {
			return VerifyResult{}, err
		}
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return VerifyResult{}, verifySQLError(ctx, err, ErrBookSchema, "book snapshot cannot be opened")
	}
	defer tx.Rollback()
	format := projectionFormat
	if opts.legacy {
		format = 0
	}
	result, err := verifySnapshot(ctx, tx, sealed, format, receipt)
	if ctx.Err() != nil {
		return VerifyResult{}, ctx.Err()
	}
	if err != nil {
		return VerifyResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return VerifyResult{}, verifySQLError(ctx, err, ErrBookSchema, "book snapshot cannot be closed")
	}
	if opts.check != nil {
		if err := opts.check(result.State); err != nil {
			return VerifyResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, err
	}
	if err := conn.Raw(checkFence); err != nil {
		return VerifyResult{}, verifySQLError(ctx, err, ErrBookSchema, "book changed during verification")
	}
	if file != nil {
		current, err := file.read()
		if err != nil {
			return VerifyResult{}, err
		}
		if !reflect.DeepEqual(current, receipt) {
			return VerifyResult{}, verifyError(ErrBookBusy, "head receipt changed during verification")
		}
		if opts.pin {
			if err := file.publish(ctx, receipt, result); err != nil {
				return VerifyResult{}, err
			}
		}
	}
	markEventsReaderIdle(conn, abs)
	return result, nil
}

// Verify performs full, cache-free, read-only current-format verification.
func Verify(path string) (VerifyResult, error) {
	return VerifyContext(context.Background(), path)
}

// VerifyContext is Verify with cancellation.
func VerifyContext(ctx context.Context, path string) (VerifyResult, error) {
	return verifyBook(ctx, path, verifyOptions{})
}

// VerifyLegacy explicitly verifies a complete pre-projection Book (format 0).
func VerifyLegacy(path string) (VerifyResult, error) {
	return VerifyLegacyContext(context.Background(), path)
}

// VerifyLegacyContext is VerifyLegacy with cancellation.
func VerifyLegacyContext(ctx context.Context, path string) (VerifyResult, error) {
	return verifyBook(ctx, path, verifyOptions{legacy: true})
}

// VerifyWithReceipt requires an existing protected prefix. Neither the Book
// nor the receipt directory needs to be writable.
func VerifyWithReceipt(ctx context.Context, path, receiptPath string, legacy bool) (VerifyResult, error) {
	if receiptPath == "" {
		return VerifyResult{}, verifyError(ErrBookChain, "head receipt path is required")
	}
	return verifyBook(ctx, path, verifyOptions{legacy: legacy, receipt: receiptPath})
}

// PinVerifiedHead serializes a fresh current-format replay and publication.
// No caller-supplied verification result can be used to advance a receipt.
func PinVerifiedHead(ctx context.Context, bookPath, receiptPath string) error {
	_, err := VerifyAndPin(ctx, bookPath, receiptPath, nil)
	return err
}

// VerifyAndPin lets an upper layer check proofs on the very snapshot being
// published, without a package cycle or a second, potentially different read.
func VerifyAndPin(ctx context.Context, bookPath, receiptPath string, check func(State) error) (VerifyResult, error) {
	return verifyBook(ctx, bookPath, verifyOptions{receipt: receiptPath, pin: true, check: check})
}

// ValidateCurrent replays the generation pinned by this open Book.
func (b *Book) ValidateCurrent(ctx context.Context) error {
	return b.ValidateCurrentWithReceipt(ctx, "")
}

// ValidateCurrentWithReceipt additionally checks an optional off-DB prefix.
func (b *Book) ValidateCurrentWithReceipt(ctx context.Context, receiptPath string) error {
	if b == nil || b.fence == nil || b.path == "" {
		return verifyError(ErrBookSchema, "book handle is unavailable")
	}
	if _, err := b.fence.dir.Stat(); err != nil {
		return verifyError(ErrBookSchema, "book handle is closed")
	}
	_, err := verifyBook(ctx, b.path, verifyOptions{receipt: receiptPath, live: b})
	return err
}
