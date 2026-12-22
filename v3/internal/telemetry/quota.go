package telemetry

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"df3/internal/book"
	"df3/internal/runtime"
	"df3/internal/strict"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

const (
	quotaKeyFile    = "quota.key"
	quotaCooldownMs = 300_000
)

// As for daemon pulses, unmigrated Books pin the empty generation. Never
// discover the expected generation from the disposable database itself.
func BookStorePath(b *book.Book) (string, error) {
	dir, err := b.PinnedDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "telemetry.db"), nil
}

// CheckQuotaBook rejects a borrowed writer from another Book directory or
// migration, even if the caller enrolled exactly the same seats there.
func (s *Store) CheckQuotaBook(b *book.Book) error {
	if b == nil {
		return book.ErrDenied
	}
	state, err := b.View(0)
	if err != nil {
		return err
	}
	return s.CheckQuotaBookState(b, state)
}

// CheckQuotaBookState verifies the same identity and generation against an
// already verified Book snapshot, without a second Book read.
func (s *Store) CheckQuotaBookState(b *book.Book, state book.State) error {
	path, err := BookStorePath(b)
	if err != nil {
		return err
	}
	generation, err := bookGeneration(state)
	if err != nil {
		return err
	}
	if s == nil || s.path != path || s.generation != generation {
		return ErrGeneration
	}
	return checkStoreIdentity(path, s.fileID)
}

// QuotaObservation is a probe result, not a raw provider response. Nil means
// unavailable (including an omitted seat), distinct from a measured zero.
type QuotaObservation struct {
	AtMs      int64
	Remaining *int
}

func quotaMAC(key []byte, generation string, seat runtime.Seat, row SubscriptionRow) []byte {
	remaining := -1 // outside the wire range; binds SQL NULL distinctly
	if row.Remaining != nil {
		remaining = *row.Remaining
	}
	// All strings are allowlisted and cannot contain the NUL separator.
	h := hmac.New(sha256.New, key)
	fmt.Fprintf(h, "df3/subscription/v1\x00%s\x00%s\x00%s\x00%s\x00%d\x00%d\x00%s",
		generation, row.Seat, seat.Provider, seat.Model, row.AtMs, remaining, row.Status)
	return h.Sum(nil)
}

// Pin the private directory component by component. Readers never create or
// repair a key. The daemon rotates it for each complete fleet refresh: even a
// replay of an authentic, still-young row from a previous set cannot restore
// an omitted seat. Publish before the SQL write, so failure leaves no grant.
func quotaKey(dir string, rotate bool) ([]byte, error) {
	d, err := lockStoreDir(dir, false, unix.LOCK_SH)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer d.Close()
	fd := int(d.Fd())
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || int(st.Uid) != os.Geteuid() || st.Mode&07777 != 0700 {
		return nil, ErrUnavailable
	}
	safe := func() bool {
		return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Mode&07777 == 0600 &&
			int(st.Uid) == os.Geteuid() && st.Nlink == 1 && st.Size == sha256.Size
	}
	key := make([]byte, sha256.Size)
	flags := unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if !rotate {
		n, err := unix.Openat(fd, quotaKeyFile, flags|unix.O_RDONLY, 0)
		if err != nil {
			return nil, ErrUnavailable
		}
		f := os.NewFile(uintptr(n), quotaKeyFile)
		defer f.Close()
		if unix.Fstat(n, &st) != nil || !safe() {
			return nil, ErrUnavailable
		}
		if _, err := io.ReadFull(f, key); err != nil {
			return nil, ErrUnavailable
		}
		return key, nil
	}
	err = unix.Fstatat(fd, quotaKeyFile, &st, unix.AT_SYMLINK_NOFOLLOW)
	if !errors.Is(err, unix.ENOENT) && (err != nil || !safe()) {
		return nil, ErrUnavailable
	}
	name := ".quota-" + rand.Text()
	n, err := unix.Openat(fd, name, flags|unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return nil, ErrUnavailable
	}
	f := os.NewFile(uintptr(n), name)
	defer f.Close()
	rand.Read(key)
	if _, err := f.Write(key); err != nil || unix.Fstat(n, &st) != nil || !safe() || f.Sync() != nil ||
		unix.Renameat(fd, name, fd, quotaKeyFile) != nil {
		_ = unix.Unlinkat(fd, name, 0)
		return nil, ErrUnavailable
	}
	if d.Sync() != nil {
		return nil, ErrUnavailable
	}
	return key, nil
}

// ReplaceQuota publishes the complete enrolled set and its bucket history in
// one bounded writer transaction. Only subscriptions are routing authority.
func (s *Store) ReplaceQuota(ctx context.Context, observations map[runtime.Seat]QuotaObservation) error {
	if s == nil || s.closed.Load() {
		return ErrClosed
	}
	if s.readOnly {
		return ErrReadOnly
	}
	if len(observations) > storeMaxBatch || ctx == nil {
		return ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := s.now().UnixMilli()
	var size int64
	rows := make(map[runtime.Seat]SubscriptionRow, len(observations))
	for seat, v := range observations {
		id := seat.Provider + "/" + seat.Model
		if !seat.Valid() || validateSeat(id) != nil || v.AtMs <= 0 || v.AtMs > now || validateObservation(v.AtMs) != nil || validateRemaining(v.Remaining) != nil {
			return ErrInvalid
		}
		r := SubscriptionRow{Seat: id, AtMs: v.AtMs, Status: "QUOTA_UNAVAILABLE"}
		if v.Remaining != nil {
			pct := *v.Remaining
			r.Remaining, r.Status = &pct, "observed"
		}
		rows[seat] = r
		size += estimateRowBytes(len(id)+len(r.Status)+sha256.Size) + estimateRowBytes(len(id)+len(r.Status))
	}
	if err := checkStoreIdentity(s.path, s.fileID); err != nil {
		return err
	}
	return s.replaceQuotaWrite(ctx, int64(len(rows)), size, func(key []byte, tx *sql.Tx) (bool, error) {
		// A delayed result must not replace a newer observation and diverge
		// from the latest bucket. Reject the whole set on clock regression.
		for _, r := range rows {
			var newer bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM subscriptions WHERE seat=? AND at_ms>?)`, r.Seat, r.AtMs).Scan(&newer); err != nil {
				return false, storeError(err)
			}
			if newer {
				return false, ErrDuplicate
			}
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM subscriptions`)
		if err != nil {
			return false, storeError(err)
		}
		deleted, err := res.RowsAffected()
		if err != nil {
			return false, storeError(err)
		}
		for seat, row := range rows {
			mac := quotaMAC(key, s.generation, seat, row)
			if _, err := tx.ExecContext(ctx, `INSERT INTO subscriptions(seat,at_ms,remaining,status,mac) VALUES(?,?,?,?,?)`,
				row.Seat, row.AtMs, row.Remaining, row.Status, mac); err != nil {
				return false, storeError(err)
			}
			// Same-millisecond refreshes still replace an earlier positive.
			if _, err := tx.ExecContext(ctx, `INSERT INTO quota_snapshots(seat,bucket_ms,at_ms,remaining,status) VALUES(?,?,?,?,?)
				ON CONFLICT(seat,bucket_ms) DO UPDATE SET at_ms=excluded.at_ms,remaining=excluded.remaining,status=excluded.status
				WHERE excluded.at_ms>=quota_snapshots.at_ms`, row.Seat, floorBucket(row.AtMs), row.AtMs, row.Remaining, row.Status); err != nil {
				return false, storeError(err)
			}
		}
		return deleted != 0 || len(rows) != 0, nil
	})
}

// replaceQuotaWrite serializes key rotation and the quota transaction under
// the store's write mutex so concurrent ReplaceQuota calls cannot invert key
// rotation order against SQL commit order. Rotation still happens before the
// SQL write, so a failed refresh revokes the previous set.
func (s *Store) replaceQuotaWrite(ctx context.Context, weight, estBytes int64, fn func([]byte, *sql.Tx) (bool, error)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Load() {
		return ErrClosed
	}
	if s.readOnly || s.writer == nil {
		return ErrReadOnly
	}
	key, err := quotaKey(s.dir, true)
	if err != nil {
		return err
	}
	defer clear(key)
	main, wal, shm, err := s.storeSizesLocked()
	if err != nil {
		return err
	}
	growth, walGrowth := writeHeadroom(estBytes)
	switch {
	case main >= s.highWaterMain || wal >= s.highWaterWAL:
		err = s.maintainLocked(ctx, false)
	case wal > 0 && (wal+walGrowth > s.maxWALBytes || main+growth+wal+walGrowth+shm > s.maxTotalBytes):
		// A large batch may need a checkpoint even below high water.
		err = s.checkpointLocked(ctx, "TRUNCATE")
	}
	if err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrFull) {
		return err
	}
	err = s.runTxLocked(ctx, false, estBytes, func(tx *sql.Tx) (bool, error) {
		return fn(key, tx)
	})
	if errors.Is(err, ErrFull) {
		s.pendingLost += weight
		s.noteAlertLocked()
	}
	return err
}

// VerifiedSubscriptions returns detached, authenticated observations only.
// No MAC, key, bucket history or mutable Book map crosses this boundary.
func VerifiedSubscriptions(ctx context.Context, path, generation string, seats []runtime.Seat, now, maxAgeMs int64) (map[string]QuotaObservation, error) {
	if now <= 0 || maxAgeMs <= 0 || validateObservation(now) != nil {
		return nil, ErrInvalid
	}
	s, err := OpenStoreReadOnly(path, generation)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	var rows []SubscriptionRow
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		var err error
		rows, err = sn.Subscriptions()
		return err
	}); err != nil {
		return nil, err
	}
	if len(rows) > storeMaxBatch {
		return nil, ErrCorrupt
	}
	key, err := quotaKey(s.dir, false)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	enrolled := make(map[string]runtime.Seat, len(seats))
	for _, seat := range seats {
		if seat.Valid() {
			enrolled[seat.Provider+"/"+seat.Model] = seat
		}
	}
	out := make(map[string]QuotaObservation)
	for _, r := range rows {
		seat, ok := enrolled[r.Seat]
		if !ok || r.AtMs <= 0 || r.AtMs <= now-maxAgeMs || r.AtMs > now || validateRemaining(r.Remaining) != nil ||
			validateStatus(r.Status) != nil || !hmac.Equal(r.MAC, quotaMAC(key, generation, seat, r)) || r.Status != "observed" || r.Remaining == nil {
			continue
		}
		out[r.Seat] = QuotaObservation{AtMs: r.AtMs, Remaining: r.Remaining}
	}
	return out, nil
}

// RoutingQuota joins a pinned Book read with its sibling, never falling back
// to legacy signals on a missing, corrupt or mismatched operational store.
func RoutingQuota(ctx context.Context, b *book.Book, state book.State, seats []runtime.Seat, now, maxAgeMs int64, fixture map[string]int) map[string]int {
	path, err := BookStorePath(b)
	if err != nil {
		return nil
	}
	generation, err := bookGeneration(state)
	if err != nil {
		return nil
	}
	observations, _ := VerifiedSubscriptions(ctx, path, generation, seats, now, maxAgeMs)
	// The linker sets Testing only in go test binaries. Existing isolated
	// adapter fixtures have no collector. Never seed a live or failed probe.
	if testing.Testing() && fixture != nil {
		if _, err := os.Lstat(filepath.Join(filepath.Dir(path), quotaKeyFile)); os.IsNotExist(err) {
			observations = make(map[string]QuotaObservation)
			for _, seat := range seats {
				id := seat.Provider + "/" + seat.Model
				if pct, ok := fixture[id]; ok && state.Signals["probe:"+seat.Provider].ID == "" {
					observations[id] = QuotaObservation{Remaining: &pct}
				}
			}
		}
	}
	return applyReceipts(state, seats, observations, now)
}

// ReplayQuota is exclusively for historical, pre-telemetry Book snapshots.
func ReplayQuota(state book.State, seats []runtime.Seat, now, maxAgeMs int64) map[string]int {
	observations := make(map[string]QuotaObservation)
	for _, seat := range seats {
		id := seat.Provider + "/" + seat.Model
		m := state.Signals["subscription:"+id]
		if pct, err := strconv.Atoi(m.Ref); err == nil && m.At > 0 && m.At > now-maxAgeMs && m.At <= now {
			observations[id] = QuotaObservation{AtMs: m.At, Remaining: &pct}
		}
	}
	return applyReceipts(state, seats, observations, now)
}

func applyReceipts(state book.State, seats []runtime.Seat, observations map[string]QuotaObservation, now int64) map[string]int {
	out := make(map[string]int)
	for _, seat := range seats {
		if !seat.Valid() {
			continue
		}
		id := seat.Provider + "/" + seat.Model
		v := observations[id]
		if v.Remaining != nil && validateRemaining(v.Remaining) == nil {
			out[id] = *v.Remaining
		}
		// A direct zero always wins, including over a newer cached probe.
		// Other receipts can tighten, never resurrect, an observation.
		for _, prefix := range []string{"quota:", "rate_limit:"} {
			m, ok := state.Signals[prefix+id]
			if !ok || m.At <= 0 || m.At <= now-quotaCooldownMs {
				continue
			}
			pct, err := strconv.Atoi(m.Ref)
			switch {
			case m.At > now:
				delete(out, id)
			case prefix == "rate_limit:" || err == nil && pct == 0:
				out[id] = 0
			case err != nil || pct < 0 || pct > 100:
				delete(out, id)
			case m.At > v.AtMs && pct < out[id]:
				out[id] = pct
			}
		}
	}
	return out
}

// ApplyQuotaCaps can only reduce a detached routing map. An observation time
// of zero denotes an in-memory policy cap, not a file or a trusted probe.
func ApplyQuotaCaps(q, caps map[string]int, at, now int64) {
	if at != 0 && (at <= now-quotaCooldownMs || at > now) {
		return
	}
	for id, value := range q {
		if limit, ok := caps[id]; ok {
			if limit < 0 || limit > 100 {
				delete(q, id)
			} else {
				q[id] = min(value, limit)
			}
		}
	}
}

// ReadQuotaCaps shares the unsigned, deny-only file format between both routers.
func ReadQuotaCaps(path string, now int64) (map[string]int, int64) {
	if path == "" {
		return nil, 0
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	var src struct {
		At        int64
		Remaining map[string]int
		Headers   map[string]map[string]string
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || strict.Read(f, 1<<20, &src) != nil ||
		src.At <= 0 || src.At <= now-quotaCooldownMs || src.At > now {
		return nil, 0
	}
	if src.Remaining == nil {
		src.Remaining = make(map[string]int)
	}
	for id, h := range src.Headers {
		pct, ok := runtime.QuotaHeader(h)
		if !ok {
			pct = 0
		}
		if other, exists := src.Remaining[id]; exists {
			pct = min(pct, other)
		}
		src.Remaining[id] = pct
	}
	return src.Remaining, src.At
}
