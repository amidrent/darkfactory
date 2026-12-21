package book

import (
	"bytes"
	"context"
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
	"syscall"

	"df3/internal/notify"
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
	headReceiptSuffix  = ".head"
	headReceiptLimit   = 4096
)

// HeadReceipt pins the last fully verified head outside the database file. It
// is protected by the private directory, mode 0600 and nlink=1.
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

func isVerifyBusy(err error) bool {
	if errors.Is(err, ErrMaintenance) {
		return true
	}
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "busy")
}

func mapVerifyOpenError(err error) error {
	if err == nil {
		return nil
	}
	if isVerifyBusy(err) {
		return verifyError(ErrBookBusy, "book is busy or fenced")
	}
	if errors.Is(err, errBookSchema) || errors.Is(err, errBookHead) || errors.Is(err, errBookState) ||
		errors.Is(err, notify.ErrBookCorrupt) || errors.Is(err, ErrDenied) || errors.Is(err, os.ErrNotExist) {
		return verifyError(ErrBookSchema, "book schema or container is unsupported")
	}
	return verifyError(ErrBookSchema, "book cannot be opened read-only")
}

// HeadReceiptPath returns the protected off-DB receipt sibling for a Book.
func HeadReceiptPath(bookPath string) string {
	abs, err := filepath.Abs(bookPath)
	if err != nil {
		return bookPath + headReceiptSuffix
	}
	return abs + headReceiptSuffix
}

func validBookHash(h string) bool {
	return decisionDigest.MatchString(h)
}

func validHeadForSeq(seq int, head string) bool {
	if seq == 0 {
		return head == ""
	}
	return validBookHash(head)
}

func canonicalReceipt(r HeadReceipt) ([]byte, error) {
	return jsonv2.Marshal(r)
}

func parseHeadReceipt(raw []byte) (HeadReceipt, error) {
	var r HeadReceipt
	if len(raw) == 0 || len(raw) > headReceiptLimit || jsonv2.Unmarshal(raw, &r, jsonv2.RejectUnknownMembers(true)) != nil {
		return HeadReceipt{}, verifyError(ErrBookChain, "head receipt is malformed")
	}
	canonical, err := canonicalReceipt(r)
	if err != nil || !bytes.Equal(raw, canonical) || r.Version != headReceiptVersion ||
		(r.Format != 0 && r.Format != projectionFormat) || r.Seq < 0 ||
		!validHeadForSeq(r.Seq, r.HeadSHA256) || !validBookHash(r.StateSHA256) {
		return HeadReceipt{}, verifyError(ErrBookChain, "head receipt is invalid")
	}
	return r, nil
}

func readHeadReceipt(bookPath string) (HeadReceipt, bool, error) {
	path := HeadReceiptPath(bookPath)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return HeadReceipt{}, false, nil
	}
	if err != nil {
		return HeadReceipt{}, false, verifyError(ErrBookChain, "head receipt cannot be inspected")
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 {
		return HeadReceipt{}, false, verifyError(ErrBookChain, "head receipt permissions are unsafe")
	}
	if nlink, ok := fileNlinkFromInfo(fi); !ok || nlink != 1 {
		return HeadReceipt{}, false, verifyError(ErrBookChain, "head receipt link count is unsafe")
	}
	id, ok := fileIdentityFromInfo(fi)
	if !ok {
		return HeadReceipt{}, false, verifyError(ErrBookChain, "head receipt identity is unsafe")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return HeadReceipt{}, false, verifyError(ErrBookChain, "head receipt cannot be opened")
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil {
		return HeadReceipt{}, false, verifyError(ErrBookChain, "head receipt cannot be opened")
	}
	actualID, ok := fileIdentityFromInfo(actual)
	if !ok || actualID != id || !actual.Mode().IsRegular() || actual.Mode().Perm() != 0600 {
		return HeadReceipt{}, false, verifyError(ErrBookChain, "head receipt identity changed")
	}
	raw, err := io.ReadAll(io.LimitReader(f, headReceiptLimit+1))
	if err != nil || len(raw) > headReceiptLimit {
		return HeadReceipt{}, false, verifyError(ErrBookChain, "head receipt cannot be read")
	}
	r, err := parseHeadReceipt(raw)
	if err != nil {
		return HeadReceipt{}, false, err
	}
	return r, true, nil
}

// PinVerifiedHead atomically advances the protected off-DB head receipt after
// a successful full verification. It never repairs an invalid receipt and
// never moves the receipt backwards.
func PinVerifiedHead(bookPath string, result VerifyResult) error {
	if !validHeadForSeq(result.Seq, result.HeadSHA256) || !validBookHash(result.StateSHA256) ||
		(result.Format != 0 && result.Format != projectionFormat) {
		return verifyError(ErrBookSchema, "verification result is invalid")
	}
	abs, err := filepath.Abs(bookPath)
	if err != nil {
		return verifyError(ErrBookSchema, "book path is invalid")
	}
	dir := filepath.Dir(abs)
	if _, err := validateExistingDirPath(dir, nil); err != nil {
		return verifyError(ErrBookSchema, "book directory is unsafe")
	}
	current, exists, err := readHeadReceipt(abs)
	if err != nil {
		return err
	}
	next := HeadReceipt{Version: headReceiptVersion, Format: result.Format, Seq: result.Seq, HeadSHA256: result.HeadSHA256, StateSHA256: result.StateSHA256}
	if exists {
		if current.Format != next.Format {
			return verifyError(ErrBookChain, "head receipt format differs")
		}
		if current.Seq > next.Seq {
			return verifyError(ErrBookChain, "head receipt would move backwards")
		}
		if current.Seq == next.Seq {
			if current != next {
				return verifyError(ErrBookChain, "head receipt conflicts at the verified head")
			}
			return nil
		}
	}
	raw, err := canonicalReceipt(next)
	if err != nil {
		return verifyError(ErrBookSchema, "head receipt cannot be encoded")
	}
	tmp, err := os.CreateTemp(dir, ".book-head-*")
	if err != nil {
		return verifyError(ErrBookBusy, "head receipt cannot be staged")
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0600); err != nil {
		cleanup()
		return verifyError(ErrBookBusy, "head receipt cannot be staged")
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return verifyError(ErrBookBusy, "head receipt cannot be staged")
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return verifyError(ErrBookBusy, "head receipt cannot be staged")
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return verifyError(ErrBookBusy, "head receipt cannot be staged")
	}
	if err := os.Rename(tmpName, abs+headReceiptSuffix); err != nil {
		_ = os.Remove(tmpName)
		return verifyError(ErrBookBusy, "head receipt cannot be published")
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	} else {
		return verifyError(ErrBookBusy, "head receipt directory cannot be synced")
	}
	return nil
}

func verifySchemaManifest(tx *sql.Tx, sealed bool, format int) error {
	if !sealed {
		if err := checkBookSchema(tx, format); err != nil {
			if isVerifyBusy(err) {
				return verifyError(ErrBookBusy, "book schema check is busy")
			}
			return verifyError(ErrBookSchema, "book schema or version is unsupported")
		}
		return nil
	}
	var version int
	if err := tx.QueryRow(`PRAGMA main.user_version`).Scan(&version); err != nil || version != format {
		return verifyError(ErrBookSchema, "book version is unsupported")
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
		if isVerifyBusy(err) {
			return verifyError(ErrBookBusy, "book schema check is busy")
		}
		return verifyError(ErrBookSchema, "book schema manifest is unreadable")
	}
	defer rows.Close()
	autoIndex := false
	for rows.Next() {
		var kind, name, table string
		var ddl sql.NullString
		if err := rows.Scan(&kind, &name, &table, &ddl); err != nil {
			return verifyError(ErrBookSchema, "book schema manifest is unreadable")
		}
		if !ddl.Valid && kind == "index" && table == "book_events" && name == "sqlite_autoindex_book_events_1" && !autoIndex {
			autoIndex = true
			continue
		}
		if !want[ddl.String] {
			return verifyError(ErrBookSchema, "book schema manifest has an unexpected object")
		}
		prefix := "CREATE " + strings.ToUpper(kind) + " " + name
		owner := name
		if kind == "index" || kind == "trigger" {
			owner = "book_events"
		}
		if table != owner || !(strings.HasPrefix(ddl.String, prefix+" ") || strings.HasPrefix(ddl.String, prefix+"(")) {
			return verifyError(ErrBookSchema, "book schema manifest object is malformed")
		}
		delete(want, ddl.String)
	}
	if err := rows.Err(); err != nil {
		return verifyError(ErrBookSchema, "book schema manifest is unreadable")
	}
	if !autoIndex || len(want) != 0 {
		return verifyError(ErrBookSchema, "book schema manifest is incomplete")
	}
	return nil
}

func verifyIntegrity(tx *sql.Tx) error {
	rows, err := tx.Query(`PRAGMA main.integrity_check`)
	if err != nil {
		if isVerifyBusy(err) {
			return verifyError(ErrBookBusy, "book integrity check is busy")
		}
		return verifyError(ErrBookSchema, "book integrity check failed to run")
	}
	defer rows.Close()
	count := 0
	ok := false
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return verifyError(ErrBookSchema, "book integrity check failed to run")
		}
		count++
		ok = line == "ok"
	}
	if err := rows.Err(); err != nil || count != 1 || !ok {
		return verifyError(ErrBookSchema, "book integrity check failed")
	}
	return nil
}

func verifyBook(ctx context.Context, path string, legacy bool) (VerifyResult, error) {
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, err
	}
	if strings.TrimSpace(path) == "" {
		return VerifyResult{}, verifyError(ErrBookSchema, "book path is required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return VerifyResult{}, verifyError(ErrBookSchema, "book path is invalid")
	}
	dir, err := validateExistingDirPath(filepath.Dir(abs), nil)
	if err != nil {
		return VerifyResult{}, verifyError(ErrBookSchema, "book directory is unsafe")
	}
	id, err := validateExistingFilePath(abs, nil)
	if err != nil {
		return VerifyResult{}, verifyError(ErrBookSchema, "book file is unsafe")
	}
	format := projectionFormat
	if legacy {
		format = 0
	}
	receipt, hasReceipt, err := readHeadReceipt(abs)
	if err != nil {
		return VerifyResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, err
	}
	db, sealed, err := openFileReader(abs, id)
	if err != nil {
		return VerifyResult{}, mapVerifyOpenError(err)
	}
	acquireBookFDRef(id)
	defer releaseBookFDRef(id)
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return VerifyResult{}, ctx.Err()
		}
		return VerifyResult{}, mapVerifyOpenError(err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		if ctx.Err() != nil {
			return VerifyResult{}, ctx.Err()
		}
		return VerifyResult{}, mapVerifyOpenError(err)
	}
	defer tx.Rollback()
	if err := verifySchemaManifest(tx, sealed, format); err != nil {
		return VerifyResult{}, err
	}
	if err := verifyIntegrity(tx); err != nil {
		return VerifyResult{}, err
	}
	if hasReceipt && receipt.Format != format {
		return VerifyResult{}, verifyError(ErrBookChain, "head receipt format differs")
	}

	var row struct {
		format      int
		seq         int
		head        string
		state       []byte
		stateSHA    string
		updatedAtMS int64
	}
	if !legacy {
		var count int
		if err := tx.QueryRow(`SELECT count(*) FROM main.book_state`).Scan(&count); err != nil {
			if isVerifyBusy(err) {
				return VerifyResult{}, verifyError(ErrBookBusy, "book state is busy")
			}
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "book state row cannot be read")
		}
		if count != 1 {
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "book state singleton is missing or duplicated")
		}
		err := tx.QueryRow(`SELECT format,seq,head_sha256,state_json,state_sha256,updated_at_ms
			FROM main.book_state WHERE singleton=1`).Scan(&row.format, &row.seq, &row.head, &row.state, &row.stateSHA, &row.updatedAtMS)
		if err != nil {
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "book state row cannot be read")
		}
		if row.format != projectionFormat || row.seq < 0 || row.updatedAtMS < 0 || row.updatedAtMS < int64(row.seq) ||
			(row.seq == 0 && (row.head != "" || row.updatedAtMS != 0)) || !validHeadForSeq(row.seq, row.head) ||
			!validBookHash(row.stateSHA) ||
			row.stateSHA != projectionDigest(row.format, row.seq, row.head, row.updatedAtMS, row.state) {
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "book state row digest or bounds are invalid")
		}
	}

	var s State
	head := ""
	var prefixHead, prefixState string
	prefixSet := false
	if hasReceipt && receipt.Seq == 0 {
		p, err := marshalProjection(State{})
		if err != nil {
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "empty state cannot be canonicalized")
		}
		prefixHead = ""
		prefixState = projectionDigest(format, 0, "", 0, p)
		prefixSet = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq,ts,entity_type,entity_id,event_kind,payload_json,sha256_prev,sha256
		FROM main.book_events ORDER BY seq`)
	if err != nil {
		if ctx.Err() != nil {
			return VerifyResult{}, ctx.Err()
		}
		if isVerifyBusy(err) {
			return VerifyResult{}, verifyError(ErrBookBusy, "book events are busy")
		}
		return VerifyResult{}, verifyError(ErrBookSchema, "book events cannot be read")
	}
	expectedSeq := 0
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			rows.Close()
			return VerifyResult{}, err
		}
		var seq int
		var m Mark
		var typ, prev, hash string
		var p []byte
		if err := rows.Scan(&seq, &m.At, &typ, &m.ID, &m.Kind, &p, &prev, &hash); err != nil {
			rows.Close()
			return VerifyResult{}, verifyError(ErrBookChain, "book event row cannot be read")
		}
		expectedSeq++
		if seq != expectedSeq || m.At <= s.Last || prev != head || digest(seq, m, typ, prev, p) != hash {
			rows.Close()
			return VerifyResult{}, verifyError(ErrBookChain, fmt.Sprintf("broken event chain at seq %d", seq))
		}
		if err := reduceEvent(&s, seq, m, typ, p, reduceReplay); err != nil {
			rows.Close()
			return VerifyResult{}, verifyError(ErrBookReduce, fmt.Sprintf("event patch cannot be reduced at seq %d", seq))
		}
		head = hash
		if hasReceipt && receipt.Seq == s.Seq {
			canonical, err := marshalProjection(s)
			if err != nil {
				rows.Close()
				return VerifyResult{}, verifyError(ErrBookStateMismatch, "state cannot be canonicalized")
			}
			prefixHead = head
			prefixState = projectionDigest(format, s.Seq, head, s.Last, canonical)
			prefixSet = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		if isVerifyBusy(err) {
			return VerifyResult{}, verifyError(ErrBookBusy, "book events are busy")
		}
		return VerifyResult{}, verifyError(ErrBookChain, "book events cannot be read")
	}
	rows.Close()

	var stateSHA string
	if !legacy {
		projected, err := decodeProjection(projectionHead{row.seq, row.head, row.updatedAtMS, row.stateSHA}, row.state)
		if err != nil {
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "book state envelope is invalid")
		}
		canonical, err := marshalProjection(s)
		if err != nil {
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "replayed state cannot be canonicalized")
		}
		if s.Seq != row.seq || s.Last != row.updatedAtMS || head != row.head ||
			!bytes.Equal(canonical, row.state) || !reflect.DeepEqual(s, projected) ||
			row.stateSHA != projectionDigest(projectionFormat, row.seq, row.head, row.updatedAtMS, canonical) {
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "projection differs from full replay")
		}
		stateSHA = row.stateSHA
	} else {
		canonical, err := marshalProjection(s)
		if err != nil {
			return VerifyResult{}, verifyError(ErrBookStateMismatch, "legacy state cannot be canonicalized")
		}
		stateSHA = projectionDigest(0, s.Seq, head, s.Last, canonical)
	}
	if hasReceipt {
		if receipt.Seq > s.Seq || !prefixSet || prefixHead != receipt.HeadSHA256 || prefixState != receipt.StateSHA256 {
			return VerifyResult{}, verifyError(ErrBookChain, "verified head receipt continuity failed")
		}
	}
	proofIDs := sortedProofIDs(s.Proofs)
	result := VerifyResult{
		OK:          true,
		Format:      format,
		Seq:         s.Seq,
		HeadSHA256:  head,
		StateSHA256: stateSHA,
		Proofs:      len(proofIDs),
		ProofIDs:    proofIDs,
		State:       s,
	}
	if _, err := validateExistingFilePath(abs, &id); err != nil {
		return VerifyResult{}, verifyError(ErrBookSchema, "book file changed during verification")
	}
	if _, err := validateExistingDirPath(filepath.Dir(abs), &dir); err != nil {
		return VerifyResult{}, verifyError(ErrBookSchema, "book directory changed during verification")
	}
	if err := tx.Commit(); err != nil {
		if isVerifyBusy(err) {
			return VerifyResult{}, verifyError(ErrBookBusy, "book verification commit is busy")
		}
		return VerifyResult{}, verifyError(ErrBookSchema, "book read snapshot cannot be closed")
	}
	markEventsReaderIdle(conn, abs)
	return result, nil
}

func sortedProofIDs(proofs map[string]Proof) []string {
	ids := make([]string, 0, len(proofs))
	for id := range proofs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Verify performs a full, cache-free, read-only current-format verification.
// It also checks existing off-DB head receipt continuity, but never writes one.
func Verify(path string) (VerifyResult, error) {
	return VerifyContext(context.Background(), path)
}

// VerifyContext is Verify with cancellation.
func VerifyContext(ctx context.Context, path string) (VerifyResult, error) {
	return verifyBook(ctx, path, false)
}

// VerifyLegacy explicitly verifies a complete pre-projection Book (format 0)
// by full replay without reading or requiring a projection row.
func VerifyLegacy(path string) (VerifyResult, error) {
	return VerifyLegacyContext(context.Background(), path)
}

// VerifyLegacyContext is VerifyLegacy with cancellation.
func VerifyLegacyContext(ctx context.Context, path string) (VerifyResult, error) {
	return verifyBook(ctx, path, true)
}

// ValidateCurrent re-verifies the pinned Book path from genesis before a
// server accepts requests. It is read-only and checks receipt continuity.
func (b *Book) ValidateCurrent(ctx context.Context) error {
	if b == nil || b.path == "" {
		return verifyError(ErrBookSchema, "book path is unavailable")
	}
	_, err := verifyBook(ctx, b.path, false)
	return err
}
