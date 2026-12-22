package telemetry

import (
	"context"
	"df3/internal/book"
	"slices"
	"strings"
	"time"
)

// Only use states returned by Book.View or ReadCurrent: the Book reducer
// verifies the receipt against its predecessor. The moving head and the
// generation advertised by the disposable store are never sources of trust.
func bookGeneration(state book.State) (string, error) {
	if len(state.MigrationReceipts) > 1 {
		return "", ErrGeneration
	}
	for id, r := range state.MigrationReceipts {
		if r.ID != id || r.SourceHeadSHA256 != id || len(id) != 64 || strings.Trim(id, "0123456789abcdef") != "" {
			return "", ErrGeneration
		}
		return r.SourceHeadSHA256, nil
	}
	return "", nil
}

// OpenForBook binds a sibling to an already verified Book snapshot. A reader
// never initializes a missing store or adopts a different generation.
func OpenForBook(path string, state book.State, write bool) (*Store, error) {
	generation, err := bookGeneration(state)
	if err != nil {
		return nil, err
	}
	if write {
		return OpenStore(path, generation)
	}
	return OpenStoreReadOnly(path, generation)
}

// ForBook also checks injected handles. Snapshot and runTxLocked recheck the
// physical file and generation inside their own transactions.
func (s *Store) ForBook(state book.State) *Store {
	generation, err := bookGeneration(state)
	if s == nil || err != nil || s.generation != generation {
		return nil
	}
	return s
}

// Freshness describes the read cut, not a Book event. Revision and Lost are
// snapshot counters; the timestamp is the last actual, nonfuture observation.
type Freshness struct {
	AsOfMs          int64  `json:"as_of_ms"`
	TelemetryAsOfMs *int64 `json:"telemetry_as_of_ms"`
	Revision        int64  `json:"revision"`
	Stale           bool   `json:"stale"`
	Lost            int64  `json:"lost"`
}

func (f *Freshness) observe(at int64, fresh bool) {
	if f.TelemetryAsOfMs == nil || at > *f.TelemetryAsOfMs {
		f.TelemetryAsOfMs = &at
	}
	if fresh && f.Lost == 0 {
		f.Stale = false
	}
}

// QuotaPoint is observational, never routing authority. Do not join the
// latest-only subscriptions table (or its MACs) into an Observatory read.
type QuotaPoint struct {
	Seat      string `json:"seat"`
	AtMs      int64  `json:"at_ms"`
	Remaining *int   `json:"remaining"`
	Status    string `json:"status"`
}

type StateView struct {
	Freshness
	Samples     map[string]book.Sample
	Heartbeats  map[string]int64
	Quota       map[string]int
	LatestQuota []QuotaPoint
}

const (
	maxHosts       = 64
	maxHeartbeats  = 256
	maxQuotaPoints = 16384
	quotaFreshMs   = int64(15 * time.Minute / time.Millisecond)
)

// readCut never publishes a partial result on cancellation or a failed query.
// Even with delayed maintenance, an old historical cut cannot resurrect TTL'd rows.
func (s *Store) readCut(ctx context.Context, at int64, read func(*Snapshot, int64, *Freshness) error) (Freshness, error) {
	unknown := Freshness{AsOfMs: at, Stale: true}
	f := unknown
	err := s.Snapshot(ctx, func(sn *Snapshot) error {
		m, err := sn.Meta()
		if err != nil {
			return err
		}
		f.Revision, f.Lost = m.Revision, m.Lost
		from := max(1, max(at, s.now().UnixMilli())-StoreRetentionMs)
		return read(sn, from, &f)
	})
	if err != nil {
		return unknown, err
	}
	return f, nil
}

// ReadState reads all three series at one SQLite read mark. The maps are
// detached and can replace fields on a caller-owned Book view before Project.
func (s *Store) ReadState(ctx context.Context, at int64) StateView {
	var v StateView
	f, err := s.readCut(ctx, at, func(sn *Snapshot, from int64, f *Freshness) error {
		var err error
		v.Samples, err = sn.latestSamples(from, at)
		if err != nil {
			return err
		}
		for _, p := range v.Samples {
			f.observe(p.At, at-p.At < sampleWindowMs)
		}
		v.Heartbeats, err = sn.latestHeartbeats(from, at)
		if err != nil {
			return err
		}
		for _, beat := range v.Heartbeats {
			f.observe(beat, at-beat <= sampleWindowMs)
		}
		v.LatestQuota, err = sn.quotaPoints(max(from, at-quotaFreshMs+1), at, true)
		if err != nil {
			return err
		}
		for _, p := range v.LatestQuota {
			f.observe(p.AtMs, p.Remaining != nil)
			if p.Remaining != nil {
				if v.Quota == nil {
					v.Quota = make(map[string]int)
				}
				v.Quota[p.Seat] = *p.Remaining
			}
		}
		return nil
	})
	if err != nil {
		return StateView{Freshness: f}
	}
	v.Freshness = f
	return v
}

// ReadHeartbeats is the narrow status path: do not load samples or quotas.
func (s *Store) ReadHeartbeats(ctx context.Context, at int64) (map[string]int64, error) {
	var beats map[string]int64
	_, err := s.readCut(ctx, at, func(sn *Snapshot, from int64, _ *Freshness) error {
		var err error
		beats, err = sn.latestHeartbeats(from, at)
		return err
	})
	if err != nil {
		return nil, err
	}
	return beats, nil
}

// ReadQuotaSeries returns the newest bounded suffix in chronological order.
// Truncation is explicit, never interpolation or an implicit zero.
func (s *Store) ReadQuotaSeries(ctx context.Context, from, at int64) ([]QuotaPoint, Freshness) {
	var points []QuotaPoint
	f, err := s.readCut(ctx, at, func(sn *Snapshot, floor int64, f *Freshness) error {
		var err error
		points, err = sn.quotaPoints(max(from, floor), at, false)
		if err != nil {
			return err
		}
		if len(points) != 0 {
			last := points[0]
			f.observe(last.AtMs, last.Remaining != nil && at-last.AtMs < quotaFreshMs)
		}
		if from < floor || len(points) > maxQuotaPoints {
			points = points[:min(len(points), maxQuotaPoints)]
			f.Stale = true
		}
		slices.Reverse(points)
		return nil
	})
	if err != nil {
		return nil, f
	}
	return points, f
}

// Schema v1 is keyed by series, then bucket. Seek backwards once per key and
// step, not through a day's worth of raw run payloads. The bucket is only a
// seek bound: a compacted row's last observation can be later than the cut.
var latestSamplesSQL = seriesKeys("samples", "machine") + `, steps(step) AS (VALUES(0),(300000))
 SELECT machine,role,at_ms,online,heartbeat_ms,total_mib,free_mib,cpu,load,disk,other,bucket_ms,step_ms
 FROM series CROSS JOIN steps CROSS JOIN samples
 WHERE machine=k AND step_ms=step AND bucket_ms=(
   SELECT bucket_ms FROM samples WHERE machine=k AND step_ms=step
   AND bucket_ms BETWEEN ?1 AND ?2 AND at_ms BETWEEN ?3 AND ?2 ORDER BY bucket_ms DESC LIMIT 1)
 LIMIT ?4`

func (sn *Snapshot) latestSamples(from, at int64) (map[string]book.Sample, error) {
	rows, err := sn.tx.QueryContext(sn.ctx, latestSamplesSQL, floorBucket(from), at, from, 2*maxHosts+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]book.Sample)
	for rows.Next() {
		var p book.Sample
		var bucket, step int64
		if err := rows.Scan(&p.Machine, &p.Role, &p.At, &p.Online, &p.Heartbeat, &p.Total, &p.Free, &p.CPU, &p.Load, &p.Disk, &p.Other, &bucket, &step); err != nil {
			return nil, err
		}
		if _, err := validateSample(p); err != nil || step == 0 && bucket != p.At || step != 0 && bucket != floorBucket(p.At) || p.At == out[p.Machine].At {
			return nil, ErrCorrupt
		}
		if p.Heartbeat > at {
			p.Heartbeat = 0
		}
		if p.At > out[p.Machine].At {
			out[p.Machine] = p
		}
		if len(out) > maxHosts {
			return nil, ErrCorrupt
		}
	}
	return out, rows.Err()
}

var latestHeartbeatsSQL = seriesKeys("heartbeats", "project") + `
 SELECT project,at_ms,bucket_ms,n FROM series CROSS JOIN heartbeats
 WHERE project=k AND bucket_ms=(
   SELECT bucket_ms FROM heartbeats WHERE project=k AND bucket_ms BETWEEN ?1 AND ?2
   AND at_ms BETWEEN ?3 AND ?2 ORDER BY bucket_ms DESC LIMIT 1)
 LIMIT ?4`

func (sn *Snapshot) latestHeartbeats(from, at int64) (map[string]int64, error) {
	rows, err := sn.tx.QueryContext(sn.ctx, latestHeartbeatsSQL, floorBucket(from), at, from, maxHeartbeats+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int64)
	for rows.Next() {
		var r HeartbeatRow
		if err := rows.Scan(&r.Project, &r.AtMs, &r.BucketMs, &r.N); err != nil {
			return nil, err
		}
		if validateProject(r.Project) != nil || r.BucketMs != floorBucket(r.AtMs) || r.N <= 0 || len(out) >= maxHeartbeats {
			return nil, ErrCorrupt
		}
		out[r.Project] = r.AtMs
	}
	return out, rows.Err()
}

var latestQuotaSQL = seriesKeys("quota_snapshots", "seat") + `
 SELECT seat,at_ms,remaining,status,bucket_ms FROM series CROSS JOIN quota_snapshots
 WHERE seat=k AND bucket_ms=(
   SELECT bucket_ms FROM quota_snapshots WHERE seat=k AND bucket_ms BETWEEN ?1 AND ?2
   AND at_ms BETWEEN ?3 AND ?2 ORDER BY bucket_ms DESC LIMIT 1)
 LIMIT ?4`

const quotaSeriesSQL = `SELECT seat,at_ms,remaining,status,bucket_ms FROM quota_snapshots
 WHERE bucket_ms BETWEEN ?1 AND ?2 AND at_ms BETWEEN ?3 AND ?2
 ORDER BY at_ms DESC,seat DESC LIMIT ?4`

func (sn *Snapshot) quotaPoints(from, at int64, latest bool) ([]QuotaPoint, error) {
	query, limit := quotaSeriesSQL, maxQuotaPoints
	if latest {
		query, limit = latestQuotaSQL, storeMaxBatch
	}
	rows, err := sn.tx.QueryContext(sn.ctx, query, floorBucket(from), at, from, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaPoint
	for rows.Next() {
		var p QuotaPoint
		var bucket int64
		if err := rows.Scan(&p.Seat, &p.AtMs, &p.Remaining, &p.Status, &bucket); err != nil {
			return nil, err
		}
		if validateSeat(p.Seat) != nil || validateRemaining(p.Remaining) != nil || validateStatus(p.Status) != nil ||
			bucket != floorBucket(p.AtMs) || latest && len(out) >= limit {
			return nil, ErrCorrupt
		}
		if p.Status != "observed" && p.Status != "unverified" {
			p.Status, p.Remaining = "QUOTA_UNAVAILABLE", nil
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
