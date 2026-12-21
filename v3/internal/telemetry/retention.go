package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	storeMaintenanceTx = 64 // maximum transactions per phase, including catch-up
	storeCompactBatch  = 32
	storeDeleteBatch   = 12 // per table in a six-table transaction
	storeShedBatch     = 32
	storeVacuumBatch   = 128
	storeVacuumPasses  = 8
	maintenancePeriod  = time.Duration(StoreBucketMs) * time.Millisecond
)

// RunMaintenance is the daemon's blocking maintenance loop. Opening a store
// (notably the HTTP sample writer) does not start another timer. Catch up on
// startup and align subsequent passes to UTC bucket boundaries, not to the
// completion time of the last pass. Return failures to the supervisor.
func (s *Store) RunMaintenance(ctx context.Context) error {
	if ctx == nil {
		return invalidf("maintenance requires a context")
	}
	for {
		if err := s.Maintain(ctx); err != nil {
			return err
		}
		now := s.now().UTC()
		timer := time.NewTimer(now.Truncate(maintenancePeriod).Add(maintenancePeriod).Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Maintain runs one bounded pass. All progress is in committed rows, never a
// wall-clock watermark: a restart can resume even in the middle of a bucket.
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
	if s.closed.Load() {
		return ErrClosed
	}
	if s.readOnly || s.writer == nil {
		return ErrReadOnly
	}
	return s.maintainLocked(ctx, true)
}

func (s *Store) checkpointLocked(ctx context.Context, mode string) error {
	if err := checkStoreIdentity(s.path, s.fileID); err != nil {
		return err
	}
	switch mode {
	case "PASSIVE", "FULL", "RESTART", "TRUNCATE":
	default:
		return invalidf("invalid checkpoint mode")
	}
	var busy, frames, copied int
	if err := s.writer.QueryRowContext(ctx, `PRAGMA wal_checkpoint(`+mode+`)`).Scan(&busy, &frames, &copied); err != nil {
		return storeError(err)
	}
	if busy != 0 || copied < frames {
		return ErrBusy
	}
	return nil
}

func (s *Store) maintainLocked(ctx context.Context, standalone bool) error {
	if err := s.checkpointLocked(ctx, "TRUNCATE"); err != nil {
		return err
	}
	now := s.now().UnixMilli()
	// Reclaim expired rows before allocating aggregates. Never change the
	// retention cutoffs to make an incoming observation fit.
	var pressure error
	for _, step := range []func(context.Context, int64) (bool, error){s.expireBatchLocked, s.compactOnceLocked} {
		for i := 0; i < storeMaintenanceTx; i++ {
			more, err := step(ctx, now)
			if errors.Is(err, ErrFull) {
				// Even the upsert of a single aggregate can require a page
				// before its input rows are freed. Still try to make space.
				pressure = err
				break
			}
			if err != nil {
				return err
			}
			if !more {
				break
			}
		}
	}
	if err := s.vacuumLocked(ctx); err != nil {
		return err
	}
	if pressure != nil || s.needsMaintenanceLocked() {
		for i := 0; i < storeMaintenanceTx; i++ {
			did, err := s.shedRunsOnceLocked(ctx)
			if err != nil {
				return err
			}
			if !did {
				break
			}
		}
		if err := s.vacuumLocked(ctx); err != nil {
			return err
		}
	}
	if pressure != nil {
		return pressure // incomplete pass; no watermark skips its inputs on retry
	}
	// Only actual mutations backfill loss on the ingest path. A rejected
	// observation must not create a standalone revision.
	if standalone {
		return s.flushLostLocked(ctx)
	}
	return nil
}

// Reserve space for each batch, including during catch-up. A successful
// autocheckpoint need not shrink the WAL. Recheck admission under the actual
// BEGIN IMMEDIATE lock in runTxLocked, since another process can write too.
func (s *Store) maintenanceTx(ctx context.Context, estimate int64, fn func(*sql.Tx) (bool, error)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	main, wal, shm, err := s.storeSizesLocked()
	if err != nil {
		return false, err
	}
	_, frames := writeHeadroom(estimate)
	if wal > 0 && (wal+frames > s.maxWALBytes || main+wal+shm+frames > s.maxTotalBytes) {
		if err := s.checkpointLocked(ctx, "TRUNCATE"); err != nil {
			return false, err
		}
	}
	var did bool
	err = s.runTxLocked(ctx, true, estimate, func(tx *sql.Tx) (bool, error) {
		var err error
		did, err = fn(tx)
		return did, err
	})
	return did && err == nil, err
}

func (s *Store) vacuumLocked(ctx context.Context) error {
	if err := s.checkpointLocked(ctx, "TRUNCATE"); err != nil {
		return err
	}
	for i := 0; i < storeVacuumPasses; i++ {
		var free int64
		did, err := s.maintenanceTx(ctx, 3*storeVacuumBatch*StorePageSize, func(tx *sql.Tx) (bool, error) {
			if err := tx.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil {
				return false, storeError(err)
			}
			if free == 0 {
				return false, nil
			}
			_, err := tx.ExecContext(ctx, `PRAGMA incremental_vacuum(128)`)
			return true, storeError(err)
		})
		if errors.Is(err, ErrFull) {
			// The larger vacuum reservation can fail while a smaller detail
			// shedding batch still fits. Do not spend the rest of the budget.
			break
		}
		if err != nil || !did {
			return err
		}
		if free <= storeVacuumBatch {
			break
		}
	}
	// Make the reduced main size visible before deciding to shed details.
	return s.checkpointLocked(ctx, "TRUNCATE")
}

// Schema v1 is WITHOUT ROWID, keyed by series then time, with no time index.
// Seek to each successive key instead of scanning fourteen days of live rows
// on every five-minute tick. Only fixed schema identifiers are interpolated.
func seriesKeys(table, key string) string {
	return fmt.Sprintf(`WITH RECURSIVE series(k) AS (
		SELECT min(%[1]s) FROM %[2]s UNION ALL
		SELECT (SELECT min(%[1]s) FROM %[2]s WHERE %[1]s>k) FROM series WHERE k IS NOT NULL
	) `, key, table)
}

// Pick one bounded, contiguous raw prefix. The writer lock keeps that prefix
// invariant through both the upsert and delete. A single bucket can span many
// prefixes, including ones committed on opposite sides of a process restart.
var compactRangeSQL = seriesKeys("samples", "machine") + `
	SELECT max(machine),max(bucket_ms),count(*),count(DISTINCT bucket_ms/300000)
	FROM (SELECT machine,bucket_ms FROM samples
	      WHERE machine=(SELECT k FROM series WHERE EXISTS (
	          SELECT 1 FROM samples WHERE machine=k AND step_ms=0 AND bucket_ms<?1
	      ) LIMIT 1) AND step_ms=0 AND bucket_ms<?1
	      ORDER BY bucket_ms LIMIT ?2)
	HAVING count(*)>0`

// The latest row supplies all last-value fields. Weight by counts, not by
// batches. Exclude malformed or overlapping groups: the expected group count
// below then fails the entire transaction, leaving the raw prefix untouched.
const compactMergeSQL = `WITH folded AS (
	SELECT bucket_ms/300000*300000 AS start,min(bucket_ms) AS first,max(bucket_ms) AS last,
	       sum(n) AS n,sum(cpu*n) AS cpu,sum(load*n) AS load,sum(other*n) AS other,
	       max(disk) AS disk,min(free_mib) AS free,
	       min(at_ms=bucket_ms AND at_ms>=0 AND typeof(n)='integer' AND n>0
	           AND total_mib>0 AND free_mib BETWEEN 0 AND total_mib AND heartbeat_ms>=0
	           AND online IN (0,1) AND cpu BETWEEN 0 AND 100 AND other BETWEEN 0 AND cpu
	           AND disk BETWEEN 0 AND 100 AND load BETWEEN 0 AND 1e9) AS valid
	FROM samples WHERE machine=?1 AND step_ms=0 AND bucket_ms<=?2 GROUP BY start
)
INSERT INTO samples(machine,bucket_ms,step_ms,at_ms,n,role,online,heartbeat_ms,total_mib,
                    free_mib,cpu,load,disk,other,runs_json)
SELECT ?1,b.start,300000,b.last,b.n+coalesce(p.n,0),r.role,r.online,r.heartbeat_ms,r.total_mib,
       min(b.free,coalesce(p.free_mib,b.free)),
       (b.cpu+coalesce(p.cpu*p.n,0))/(b.n+coalesce(p.n,0)),
       (b.load+coalesce(p.load*p.n,0))/(b.n+coalesce(p.n,0)),
       max(b.disk,coalesce(p.disk,b.disk)),
       (b.other+coalesce(p.other*p.n,0))/(b.n+coalesce(p.n,0)),CAST('{}' AS BLOB)
FROM folded AS b
JOIN samples AS r ON r.machine=?1 AND r.step_ms=0 AND r.bucket_ms=b.last
LEFT JOIN samples AS p ON p.machine=?1 AND p.step_ms=300000 AND p.bucket_ms=b.start
WHERE b.valid AND (p.n IS NULL OR (
      p.at_ms>=b.start AND p.at_ms<b.first AND typeof(p.n)='integer' AND p.n>0
      AND p.n<=9223372036854775807-b.n AND p.total_mib>0 AND p.free_mib BETWEEN 0 AND p.total_mib
      AND p.cpu BETWEEN 0 AND 100 AND p.other BETWEEN 0 AND p.cpu
      AND p.disk BETWEEN 0 AND 100 AND p.load BETWEEN 0 AND 1e9))
ON CONFLICT(machine,step_ms,bucket_ms) DO UPDATE SET
 at_ms=excluded.at_ms,n=excluded.n,role=excluded.role,online=excluded.online,
 heartbeat_ms=excluded.heartbeat_ms,total_mib=excluded.total_mib,free_mib=excluded.free_mib,
 cpu=excluded.cpu,load=excluded.load,disk=excluded.disk,other=excluded.other,runs_json=excluded.runs_json`

const compactDeleteSQL = `DELETE FROM samples WHERE machine=?1 AND step_ms=0 AND bucket_ms<=?2`

func (s *Store) compactOnceLocked(ctx context.Context, nowMs int64) (bool, error) {
	if nowMs <= s.rawRetention {
		return false, nil
	}
	cutoff := floorBucket(nowMs - s.rawRetention)
	estimate := storeCompactBatch * (estimateRowBytes(storeMaxRunsJSON) + estimateRowBytes(128))
	return s.maintenanceTx(ctx, estimate, func(tx *sql.Tx) (bool, error) {
		var machine string
		var last, inputs, groups int64
		err := tx.QueryRowContext(ctx, compactRangeSQL, cutoff, storeCompactBatch).Scan(&machine, &last, &inputs, &groups)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, storeError(err)
		}
		for _, op := range []struct {
			query string
			want  int64
		}{{compactMergeSQL, groups}, {compactDeleteSQL, inputs}} {
			res, err := tx.ExecContext(ctx, op.query, machine, last)
			if err != nil {
				return false, storeError(err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return false, storeError(err)
			}
			if n != op.want {
				return false, fmt.Errorf("%w: inconsistent compaction prefix", ErrCorrupt)
			}
		}
		return true, nil
	})
}

func expireSeries(table, key string) string {
	pk, steps := key+",bucket_ms", ""
	if table == "samples" {
		pk, steps = "machine,step_ms,bucket_ms", " AND step_ms IN (0,300000)"
	}
	// bucket_ms is only a seek bound. An observation exactly at the cut
	// survives, even if the UTC floor of its bucket precedes the cut.
	return seriesKeys(table, key) + fmt.Sprintf(`DELETE FROM %[1]s WHERE (%[2]s) IN (
		SELECT %[2]s FROM series CROSS JOIN %[1]s WHERE %[3]s=k%[4]s AND bucket_ms<?1 AND at_ms<?1 LIMIT ?2
	)`, table, pk, key, steps)
}

var expirySQL = []string{
	expireSeries("samples", "machine"),
	expireSeries("heartbeats", "project"),
	`DELETE FROM subscriptions WHERE seat IN (SELECT seat FROM subscriptions WHERE at_ms<?1 LIMIT ?2)`,
	expireSeries("lease_heartbeats", "lease_ref"),
	expireSeries("reconcile_ticks", "project"),
	expireSeries("quota_snapshots", "seat"),
}

// expireBatchLocked reports whether a table hit its limit and needs another
// pass. A partial batch is already exhaustive under the immediate write lock.
func (s *Store) expireBatchLocked(ctx context.Context, nowMs int64) (bool, error) {
	if nowMs <= s.retention {
		return false, nil
	}
	estimate := storeDeleteBatch * (estimateRowBytes(storeMaxRunsJSON) + int64(len(expirySQL)-1)*estimateRowBytes(256))
	var more bool
	_, err := s.maintenanceTx(ctx, estimate, func(tx *sql.Tx) (bool, error) {
		var changed bool
		for _, q := range expirySQL {
			res, err := tx.ExecContext(ctx, q, nowMs-s.retention, storeDeleteBatch)
			if err != nil {
				return false, storeError(err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return false, storeError(err)
			}
			changed = changed || n > 0
			more = more || n == storeDeleteBatch
		}
		return changed, nil
	})
	return more && err == nil, err
}

const shedRunsSQL = `UPDATE samples SET runs_json=CAST('{}' AS BLOB)
	WHERE (machine,step_ms,bucket_ms) IN (
		SELECT machine,step_ms,bucket_ms FROM samples
		WHERE step_ms=0 AND runs_json!=CAST('{}' AS BLOB) LIMIT ?
	)`

func (s *Store) shedRunsOnceLocked(ctx context.Context) (bool, error) {
	return s.maintenanceTx(ctx, storeShedBatch*estimateRowBytes(storeMaxRunsJSON), func(tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, shedRunsSQL, storeShedBatch)
		if err != nil {
			return false, storeError(err)
		}
		n, err := res.RowsAffected()
		return n > 0, storeError(err)
	})
}
