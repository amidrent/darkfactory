package telemetry

import (
	"bytes"
	"context"
	"database/sql/driver"
	"df3/internal/telemetry/meter"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRetentionDisjointRestartAndLastObservation(t *testing.T) {
	ctx := t.Context()
	start := floorBucket(1_750_000_000_000)
	now := start + StoreBucketMs + StoreRawRetentionMs + 1000
	opt := StoreOptions{Generation: "restart", Now: func() time.Time { return time.UnixMilli(now) }}
	path := testStorePath(t)
	s, err := OpenStoreWithOptions(path, opt)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	batch := make([]meter.Sample, storeCompactBatch+4)
	for i := range batch {
		v := testSample("host", start+int64(i)*1000)
		v.CPU, v.Load, v.Other = 20, 1, 2
		if i >= storeCompactBatch {
			v.CPU, v.Load, v.Other = 65, 10, 11
		}
		batch[i] = v
	}
	batch[0].Disk, batch[1].Free = 99, 17
	last := &batch[len(batch)-1]
	last.Role, last.Online, last.Total, last.Heartbeat = "last", false, 9000, last.At-400
	if err := s.PutSamples(ctx, batch); err != nil {
		t.Fatal(err)
	}
	// Fail *after* the upsert. An ignored delete must not turn a retry
	// into a second accounting of the same inputs.
	if _, err := s.writer.ExecContext(ctx, `CREATE TEMP TRIGGER ignore_one BEFORE DELETE ON main.samples
		WHEN OLD.at_ms=(SELECT min(at_ms) FROM samples) BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(ctx); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("partial delete: %v", err)
	}
	if mustMeta(t, s).Revision != 1 || mustCounts(t, s)["samples"] != int64(len(batch)) {
		t.Fatal("partial prefix persisted")
	}
	if _, err := s.writer.ExecContext(ctx, `DROP TRIGGER temp.ignore_one`); err != nil {
		t.Fatal(err)
	}
	s.writeMu.Lock()
	did, err := s.compactOnceLocked(ctx, now)
	s.writeMu.Unlock()
	if err != nil || !did || mustCounts(t, s)["samples"] != 5 {
		t.Fatalf("first bounded prefix: %t %v", did, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenStoreWithOptions(path, opt)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSample(ctx, *last); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("replay after downsampling: %v", err)
	}
	// Even the old part of the next bucket stays raw until it is complete.
	next := start + StoreBucketMs
	if err := s.PutSample(ctx, testSample("host", next)); err != nil {
		t.Fatal(err)
	}
	before := mustMeta(t, s)
	if err := s.Maintain(ctx); err != nil || mustMeta(t, s) != before {
		t.Fatalf("non-idempotent restart: %v", err)
	}
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		rows, err := sn.SamplesBetween("host", last.At, next)
		if err != nil || len(rows) != 2 || rows[0].StepMs != 0 || rows[0].AtMs != next {
			t.Fatalf("partial bucket or incorrect at_ms range: %+v %v", rows, err)
		}
		g := rows[1]
		if g.N != int64(len(batch)) || g.AtMs != last.At || g.BucketMs != start || g.StepMs != StoreBucketMs ||
			g.CPU != 25 || g.Load != 2 || g.Other != 3 || g.Disk != 99 || g.FreeMiB != 17 ||
			g.TotalMiB != last.Total || g.Role != last.Role || g.Online || g.HeartbeatMs != last.Heartbeat || string(g.RunsJSON) != "{}" {
			t.Fatalf("incorrect weighted merge: %+v", g)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionExactTTLAndStartup(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t, "ttl")
	cut := floorBucket(1_750_000_000_000) + 1234
	now := cut + StoreRetentionMs
	s.now = func() time.Time { return time.UnixMilli(now) }
	for i, at := range []int64{cut - 1, cut, cut + 1} {
		key := fmt.Sprintf("key%d", i)
		for _, err := range []error{
			s.PutSample(ctx, testSample(key, at)), s.AddHeartbeat(ctx, key, at),
			s.AddLeaseHeartbeat(ctx, fmt.Sprintf("%064x", i), at), s.AddReconcileTick(ctx, key, at, 1),
			s.PutQuota(ctx, key, at, nil, "unknown"), s.PutSubscription(ctx, key, at, nil, "unknown", make([]byte, 32)),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	// Startup catches up before waiting for the next five-minute boundary.
	loop, stop := context.WithCancel(ctx)
	defer stop()
	started := make(chan struct{}, 1)
	s.now = func() time.Time {
		select {
		case started <- struct{}{}:
		default:
		}
		return time.UnixMilli(now)
	}
	done := make(chan error, 1)
	go func() { done <- s.RunMaintenance(loop) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("maintenance failed to start: %v", err)
	}
	// The write lock is held until the initial pass has finished.
	s.writeMu.Lock()
	s.writeMu.Unlock()
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("timer cancellation: %v", err)
	}
	if err := s.Snapshot(ctx, func(sn *Snapshot) error {
		for _, table := range storeTables[:6] {
			var n, first, last int64
			err := sn.tx.QueryRowContext(sn.ctx, `SELECT count(*),min(at_ms),max(at_ms) FROM `+table.name).Scan(&n, &first, &last)
			if err != nil || n != 2 || first != cut || last != cut+1 {
				t.Fatalf("%s: %d [%d,%d] %v", table.name, n, first, last, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now++
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	for name, n := range mustCounts(t, s) {
		if n != 1 {
			t.Errorf("%s retained %d after advancing by one ms", name, n)
		}
	}
}

func TestRetentionVacuumFullStillSheds(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t, "vacuum")
	at := time.Now().UnixMilli()
	for i := 0; i < 3; i++ {
		if err := s.PutSamples(ctx, heavySampleBatch(at+int64(i)*storeMaxBatch, storeMaxBatch)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.writer.ExecContext(ctx, `DELETE FROM samples WHERE at_ms>?`, at); err != nil {
		t.Fatal(err)
	}
	var free int64
	if err := s.writer.QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil || free <= storeVacuumBatch {
		t.Fatalf("expected multiple vacuum passes: %d %v", free, err)
	}
	// The vacuum reservation does not fit, but a smaller shedding batch does.
	s.highWaterMain, s.maxWALBytes = 1, 1450<<10
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	var detail string
	if err := s.writer.QueryRow(`SELECT runs_json FROM samples`).Scan(&detail); err != nil || detail != "{}" {
		t.Fatalf("vacuum prevented shedding: %v %v", detail, err)
	}
	before, _, _, err := s.storeSizesLocked()
	if err != nil {
		t.Fatal(err)
	}
	s.highWaterMain, s.maxWALBytes = StoreHighWaterMain, StoreMaxWALBytes
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	after, wal, _, err := s.storeSizesLocked()
	if err != nil || after >= before || wal != 0 || mustCounts(t, s)["samples"] != 1 {
		t.Fatalf("vacuum %d -> %d, wal=%d: %v", before, after, wal, err)
	}
}

func TestRetentionShortSnapshot(t *testing.T) {
	s, _ := openTestStore(t, "short")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan time.Time, 1)
	resume := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- s.Snapshot(ctx, func(sn *Snapshot) error {
			deadline, _ := sn.ctx.Deadline()
			entered <- deadline
			select {
			case <-resume:
			case <-t.Context().Done():
			}
			return nil
		})
	}()
	select {
	case deadline := <-entered:
		if deadline.IsZero() || time.Until(deadline) > storeSnapshotLimit {
			t.Fatalf("unbounded read: %v", deadline)
		}
	case err := <-result:
		t.Fatalf("no read transaction: %v", err)
	}
	if err := s.AddHeartbeat(t.Context(), "daemon", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(t.Context()); !errors.Is(err, ErrBusy) {
		t.Fatalf("pinned checkpoint: %v", err)
	}
	cancel() // even a stalled callback must release its WAL read mark
	if err := s.Maintain(t.Context()); err != nil {
		t.Fatalf("checkpoint after cancellation: %v", err)
	}
	close(resume)
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("snapshot swallowed cancellation: %v", err)
	}
}

func TestRetentionSQLiteFull(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t, "full")
	for _, cause := range []error{unix.ENOSPC, unix.EDQUOT} {
		if !errors.Is(storeError(&os.PathError{Op: "write", Err: cause}), ErrFull) {
			t.Errorf("unmapped storage error: %v", cause)
		}
	}
	if !errors.Is(storeError(fmt.Errorf("connection lost: %w", driver.ErrBadConn)), ErrClosed) {
		t.Fatal("bad connection must fail closed")
	}
	// Force a real SQLITE_FULL inside SQLite, not a refusal by the size
	// estimator. Even a partial batch must roll back without a revision.
	var pages int
	if err := s.writer.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	limit := func(n int) {
		t.Helper()
		var got int
		if err := s.writer.QueryRow(fmt.Sprintf(`PRAGMA max_page_count=%d`, n)).Scan(&got); err != nil || got != n {
			t.Fatalf("page limit %d: %d %v", n, got, err)
		}
	}
	limit(pages + 2)
	if err := s.PutSamples(ctx, heavySampleBatch(1, 5)); !errors.Is(err, ErrFull) {
		t.Fatalf("SQLite full: %v", err)
	}
	if m := mustMeta(t, s); m.Revision != 0 || m.Lost != 0 || mustCounts(t, s)["samples"] != 0 || s.FullAlerts() != 1 || s.pendingLost != 5 {
		t.Fatalf("failed commit: %+v", m)
	}
	limit(StoreMaxPageCount)
	if err := s.AddHeartbeat(ctx, "daemon", 1000); err != nil {
		t.Fatal(err)
	}
	if m := mustMeta(t, s); m.Revision != 1 || m.Lost != 5 || s.pendingLost != 0 {
		t.Fatalf("recovered: %+v", m)
	}
}

func TestTelemetryBudgetRejectsUnverifiedLocation(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	book := filepath.Join(root, "book.db")
	if err := os.WriteFile(book, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	path := testStorePath(t)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	deny := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "bash", append([]string{"../../ops/cutover/telemetry-budget.sh"}, args...)...).CombinedOutput()
		if err == nil || !strings.HasPrefix(string(out), "TELEMETRY_BUDGET:") || bytes.Contains(out, []byte(root)) {
			t.Fatalf("unsafe preflight: %v %s", err, out)
		}
	}
	deny("--book", book, "--telemetry", path)
	deny("--book", book, "--telemetry", filepath.Join(root, "telemetry.db"))
	deny("--book", book, "--telemetry", path, "--quota", "20971520")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preflight created telemetry: %v", err)
	}
	if err := os.Symlink(book, path); err != nil {
		t.Fatal(err)
	}
	deny("--telemetry", path, "--book", book)
	if b, err := os.ReadFile(book); err != nil || string(b) != "unchanged" {
		t.Fatal("preflight changed Book")
	}
}

func TestTelemetryBudgetKernelEvidence(t *testing.T) {
	// CI does not own a privileged project quota. Exercise the actual
	// preflight with only the two read-only Linux ABI calls substituted in
	// this test process. The shipped command has no fake-quota option.
	script, err := os.ReadFile("../../ops/cutover/telemetry-budget.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(string(script), "<<'PY'\n")
	if !ok {
		t.Fatal("missing preflight")
	}
	body, _, ok = strings.Cut(body, "\nPY\n")
	if !ok {
		t.Fatal("unterminated preflight")
	}
	const kernel = `
import ctypes, fcntl, os, struct, sys
case = sys.argv.pop()
def ioctl(fd, op, buf):
    assert op == 0x801c581f and len(buf) == 28
    path = os.readlink('/proc/self/fd/'+str(fd))
    project = 71 if path.startswith(os.path.dirname(sys.argv[4])) or case == 'shared' else 0
    if case == 'sidecar' and path.endswith('-wal'): project = 0
    return struct.pack('=7I',0 if case == 'noinherit' else 0x200,0,0,project,0,0,0)
class Kernel:
    def syscall(self, nr, fd, cmd, project, buf):
        assert nr == 443 and project == 71
        if case == 'denied': return -1
        if cmd == 0x580802:
            struct.pack_into('=BxH',buf,0,1,0x10 if case == 'accounting' else 0x30)
        else:
            assert cmd == 0x80000702
            hard = {'oversized':20481, 'undersized':20479, 'soft':0}.get(case,20480)
            struct.pack_into('=8QI',buf,0,hard,20480,12288,0,0,4 if case == 'foreign' else 3,0,0,15)
        return 0
fcntl.ioctl = ioctl
ctypes.CDLL = lambda _: Kernel()
`
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	book, path := filepath.Join(root, "book.db"), testStorePath(t)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{book, path, path + "-wal"} {
		if err := os.WriteFile(p, make([]byte, 4096), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []string{"ok", "denied", "accounting", "soft", "oversized", "undersized", "shared", "noinherit", "foreign", "sidecar", "overwal"} {
		if tc == "overwal" {
			if err := os.Truncate(path+"-wal", StoreMaxWALBytes+1); err != nil {
				t.Fatal(err)
			}
		}
		out, err := exec.CommandContext(t.Context(), "python3", "-I", "-c", kernel+body, "--book", book, "--telemetry", path, tc).CombinedOutput()
		if tc == "ok" {
			if err != nil || string(out) != "TELEMETRY_BUDGET_OK hard_bytes=20971520 db=4096 wal=4096 shm=0 total=8192\n" {
				t.Fatalf("valid quota: %v %s", err, out)
			}
		} else if err == nil || !bytes.HasPrefix(out, []byte("TELEMETRY_BUDGET:")) {
			t.Fatalf("%s: %v %s", tc, err, out)
		}
	}
}

// Run every five-minute window, not a sample of windows extrapolated to 28
// days. Native SQLite is the bulk load driver for ~1M raw inserts under -race.
// It uses the real on-disk Store schema and production retention statements;
// Go owns initialization, daily burst writes, the boundary maintenance pass,
// the pinned-reader restart and verification of the resulting generation.
const loadDay = `
import json, os, sqlite3, sys
path, start = sys.argv[1], int(sys.argv[2])
q = json.load(sys.stdin)
conn = sqlite3.connect(path, isolation_level=None, timeout=.25)
e = conn.execute
def scalar(sql): return e(sql).fetchone()[0]
assert scalar('PRAGMA journal_mode') == 'wal'
assert scalar('PRAGMA max_page_count=4096') == 4096
assert scalar('PRAGMA wal_autocheckpoint=128') == 128
assert scalar('PRAGMA journal_size_limit=3145728') == 3145728
e('PRAGMA cache_spill=OFF')
e('PRAGMA cache_size=-16384')
e('PRAGMA temp_store=MEMORY')
e('PRAGMA synchronous=FULL')
peak = [0, 0, 0, 0]
def measure():
    sizes = [os.stat(path+s).st_size for s in ('', '-wal', '-shm')]
    sizes.append(sum(sizes))
    for i,n in enumerate(sizes):
        assert n <= q['limits'][i], (i, n)
        peak[i] = max(peak[i], n)

# Each five-minute counter includes all pulses, not a synthetic hourly row.
# Model the daemon and ten projects, eight continuously occupied slots, all
# five enrolled seats and the latest-only routing records.
projects = ['project-%d'%i for i in range(10)]
seats = ['seat/model-%d'%i for i in range(5)]
refs = ['%064x'%i for i in range(1,9)]
runs = json.dumps({'run-%d'%i:{'CPU':1.5,'MiB':256} for i in range(8)},separators=(',',':')).encode()
for tick in range(288):
    at = start + tick*300000
    end = at + 300000
    e('BEGIN IMMEDIATE')
    for host in range(4):
        e('''WITH RECURSIVE t(ms) AS (VALUES(?1) UNION ALL SELECT ms+10000 FROM t WHERE ms<?1+290000)
             INSERT INTO samples SELECT ?2,ms,0,ms,1,'worker',1,ms-100,32768,8192,
                 30.5,1.25,60.5,2.5,?3 FROM t''',{'1':at,'2':'host%d'%host,'3':runs if host==0 else b'{}'})
    conn.executemany('INSERT INTO heartbeats VALUES(?,?,?,20)',[(p,at,end-15000) for p in ['daemon']+projects])
    last = (end-1)//8000*8000
    conn.executemany('INSERT INTO lease_heartbeats VALUES(?,?,?,?)',[(k,at,last,(last-at)//8000+1) for k in refs])
    conn.executemany('INSERT INTO reconcile_ticks VALUES(?,?,?,20,1)',[(p,at,end-15000) for p in projects])
    conn.executemany("INSERT INTO quota_snapshots VALUES(?,?,?,80,'observed')",[(k,at,end-1000) for k in seats])
    conn.executemany("INSERT OR REPLACE INTO subscriptions VALUES(?,?,80,'observed',zeroblob(32))",[(k,end-1000) for k in seats])
    if tick < 287: # last pass each day is run by the Go Store
        if end-14*86400000 > q['epoch']:
            for sql in q['expiry']:
                e(sql,{'1':end-14*86400000,'2':q['deleteBatch']})
        while end-86400000 > q['epoch']:
            row = e(q['range'],{'1':end-86400000,'2':q['compactBatch']}).fetchone()
            if not row: break
            host, last, n, groups = row
            before = conn.total_changes
            e(q['merge'],{'1':host,'2':last})
            assert conn.total_changes == before+groups
            e(q['delete'],{'1':host,'2':last})
            assert conn.total_changes == before+groups+n
        if scalar('PRAGMA page_count')*4096 >= q['highWater']:
            for _ in range(q['passes']):
                e(q['shed'],(q['shedBatch'],))
                if not scalar('SELECT changes()'): break
        if scalar('PRAGMA freelist_count'):
            e('PRAGMA incremental_vacuum(128)').fetchall()
    e('UPDATE telemetry_meta SET revision=revision+1')
    e('COMMIT')
    measure()
    if os.stat(path+'-wal').st_size >= 2<<20:
        assert not e('PRAGMA wal_checkpoint(TRUNCATE)').fetchone()[0]
        measure()
print(json.dumps(peak))
conn.close()
`

func TestRetentionContinuous28Days(t *testing.T) {
	ctx := t.Context()
	const day = StoreRawRetentionMs
	start := floorBucket(1_750_000_000_000)
	now := start
	// Exercise actual WAL/SHM files and locks without forcing thousands
	// of simulated fsyncs onto the shared build volume.
	var fs unix.Statfs_t
	if unix.Statfs("/dev/shm", &fs) == nil && fs.Bavail*uint64(fs.Bsize) > 2*uint64(StoreMaxTotalBytes) && unix.Access("/dev/shm", unix.W_OK) == nil {
		t.Setenv("TMPDIR", "/dev/shm")
	}
	path := testStorePath(t)
	opt := StoreOptions{Generation: "continuous", Now: func() time.Time { return time.UnixMilli(now) }}
	open := func() *Store {
		t.Helper()
		s, err := OpenStoreWithOptions(path, opt)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	defer func() { _ = s.Close() }()
	limits := [4]int64{StoreMaxMainBytes, StoreMaxWALBytes, StoreMaxAuxBytes, StoreMaxTotalBytes}
	args, err := json.Marshal(map[string]any{
		"range": compactRangeSQL, "merge": compactMergeSQL, "delete": compactDeleteSQL,
		"expiry": expirySQL, "shed": shedRunsSQL, "compactBatch": storeCompactBatch,
		"deleteBatch": storeDeleteBatch, "shedBatch": storeShedBatch, "passes": storeMaintenanceTx,
		"limits": limits, "highWater": StoreHighWaterMain, "epoch": start,
	})
	if err != nil {
		t.Fatal(err)
	}
	var peak [4]int64
	measure := func() {
		t.Helper()
		main, wal, shm, err := s.storeSizesLocked()
		if err != nil {
			t.Fatal(err)
		}
		for i, n := range []int64{main, wal, shm, main + wal + shm} {
			peak[i] = max(peak[i], n)
			if peak[i] > limits[i] {
				t.Fatalf("file-set excursion: %v", peak)
			}
		}
	}
	for d := int64(1); d <= 28; d++ {
		cmd := exec.CommandContext(ctx, "python3", "-I", "-c", loadDay, path, fmt.Sprint(now))
		cmd.Stdin = bytes.NewReader(args)
		out, err := cmd.CombinedOutput()
		var sizes [4]int64
		if err != nil || json.Unmarshal(out, &sizes) != nil {
			t.Fatalf("day %d: %v %s", d, err, out)
		}
		for i, size := range sizes {
			peak[i] = max(peak[i], size)
		}
		now += day
		burst := make([]meter.Sample, 4)
		for i := range burst {
			burst[i] = testSample(fmt.Sprintf("host%d", i), now-5000)
		}
		write := func() error {
			err := s.PutSamples(ctx, burst)
			measure()
			return err
		}
		if d == 14 {
			// A read mark spanning a writer restart must not change, silently
			// discard the burst or allow a truncation past that mark.
			// Model an external reader without Store.Snapshot's automatic
			// deadline: a full reopen runs quick_check over the entire DB.
			reader, err := openStoreReaderDB(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			pin, err := reader.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer pin.Rollback()
			before, err := readMeta(pin)
			if err != nil {
				t.Fatal(err)
			}
			if err := write(); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); !errors.Is(err, ErrBusy) {
				t.Fatalf("pinned checkpoint: %v", err)
			}
			s = open()
			if after, err := readMeta(pin); err != nil || after != before {
				t.Fatalf("changed read mark: %v -> %v: %v", before, after, err)
			}
			if err := pin.Rollback(); err != nil {
				t.Fatal(err)
			}
			if m := mustMeta(t, s); m.Revision != before.Revision+1 || m.Lost != 0 {
				t.Fatalf("writer restart lost burst: %+v -> %+v", before, m)
			}
		} else if err := write(); err != nil {
			t.Fatalf("burst on day %d: %v", d, err)
		}
		if err := s.Maintain(ctx); err != nil {
			t.Fatalf("pass on day %d: %v", d, err)
		}
		measure()
		if m := mustMeta(t, s); m.Lost != 0 || m.Generation != opt.Generation || s.FullAlerts() != 0 {
			t.Fatalf("premature loss on day %d: %+v", d, m)
		}
	}
	oldest := now - StoreRetentionMs
	const buckets = StoreRetentionMs / StoreBucketMs
	const raw = day/10_000 + 1 // daily burst
	const folded = (StoreRetentionMs - day) / StoreBucketMs
	for _, spec := range []struct {
		from, count                     string
		rows, observations, first, last int64
	}{
		{"samples WHERE step_ms=0", "sum(n)", 4 * raw, 4 * raw, now - day, now - 5000},
		{"samples WHERE step_ms=300000", "sum(n)", 4 * folded, 4 * 13 * raw, oldest + 290000, now - day - 5000},
		{"heartbeats", "sum(n)", 11 * buckets, 11 * buckets * 20, oldest + 285000, now - 15000},
		{"reconcile_ticks", "sum(n)", 10 * buckets, 10 * buckets * 20, oldest + 285000, now - 15000},
		{"lease_heartbeats", "sum(n)", 8 * buckets, 8 * StoreRetentionMs / 8000, (oldest + 299999) / 8000 * 8000, (now - 1) / 8000 * 8000},
		{"quota_snapshots", "count(*)", 5 * buckets, 5 * buckets, oldest + 299000, now - 1000},
		{"subscriptions", "count(*)", 5, 5, now - 1000, now - 1000},
	} {
		var rows, n, first, last int64
		err := s.Snapshot(ctx, func(sn *Snapshot) error {
			return sn.tx.QueryRowContext(sn.ctx, `SELECT count(*),`+spec.count+`,min(at_ms),max(at_ms) FROM `+spec.from).Scan(&rows, &n, &first, &last)
		})
		if err != nil || rows != spec.rows || n != spec.observations || first != spec.first || last != spec.last {
			t.Fatalf("want %+v; got %d rows, %d observations [%d,%d]: %v", spec, rows, n, first, last, err)
		}
	}
	t.Logf("28 days, 8064 windows, 4 hosts/10s + bursts; peak DB/WAL/SHM/total bytes %v, lost=0", peak)
}
