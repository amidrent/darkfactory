package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"df3/internal/book"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestSigned(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:0/api/sample", "http://127.0.0.1:66555/api/sample", "http://127.0.0.1:1@localhost/api/sample", "http://169.254.169.254:80/api/sample", "http://127.0.0.1:3/api/sample?x"} {
		if Endpoint(u) {
			t.Fatal("unsafe endpoint")
		}
	}
	key := rand.Text() + rand.Text()
	b, e := book.Open(filepath.Join(t.TempDir(), "private", "store.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	now := time.Now().UnixMilli()
	v := book.Sample{At: now, Machine: "lab", Role: "work", Online: true, Total: 1}
	raw, _ := json.Marshal(v)
	store, _ := openTestStore(t, "")
	accept := func(sig string) bool {
		return AcceptToStore(t.Context(), store, b, map[string]string{"lab": key}, raw, sig, now) == nil
	}
	if accept(Sign(key+"x", raw)) || !accept(Sign(key, raw)) || accept(Sign(key, raw)) {
		t.Fatal("binding")
	}
	s, err := b.View(0)
	if err != nil || s.Seq != 0 || len(s.Samples) != 0 {
		t.Fatalf("meter changed Book: seq=%d err=%v", s.Seq, err)
	}
	cut := store.ForBook(s).ReadState(t.Context(), now)
	if cut.Stale || cut.Revision != 1 || cut.TelemetryAsOfMs == nil || *cut.TelemetryAsOfMs != now {
		t.Fatalf("bad read cut: %+v", cut.Freshness)
	}
	s.Samples = cut.Samples
	if Latest(s, now)["lab"] == nil || Latest(s, now+29999)["lab"] == nil || Latest(s, now+30000)["lab"] != nil {
		t.Fatal("missing gap")
	}
}

func agentBook(t *testing.T, now int64) *book.Book {
	t.Helper()
	b, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	if err := b.Change(0, "runs", func(x *book.Tx) error {
		x.Put(book.Run{ID: "run-a", Machine: "lab", Start: now - 30_000, End: now + 1})
		x.Put(book.Run{ID: "open", Machine: "lab", Start: now})
		x.Put(book.Run{ID: "remote", Machine: "other", Start: now})
		x.Put(book.Run{ID: "future", Machine: "lab", Start: now + 1})
		x.Put(book.Run{ID: "ended", Machine: "lab", Start: now - 1000, End: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return b
}

func checkAgentBook(t *testing.T, b *book.Book) {
	t.Helper()
	if s, err := b.View(0); err != nil || s.Seq != 1 || len(s.Samples) != 0 {
		t.Fatalf("sample intake changed Book: seq=%d samples=%d err=%v", s.Seq, len(s.Samples), err)
	}
}

func sampleBody(t *testing.T, v book.Sample) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestAcceptToStoreValidation(t *testing.T) {
	now := time.Now().UnixMilli()
	b := agentBook(t, now)
	s, _ := openTestStore(t, "")
	key := rand.Text() + rand.Text()
	keys := map[string]string{"lab": key, "bad.name": key}
	accept := func(raw []byte) error {
		return AcceptToStore(t.Context(), s, b, keys, raw, Sign(key, raw), now)
	}
	invalid := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: want invalid only, got %v", name, err)
		}
	}
	for name, change := range map[string]func(*book.Sample){
		"machine": func(v *book.Sample) { v.Machine = "bad.name"; v.Runs = nil },
		"role":    func(v *book.Sample) { v.Role = "bad.role" },
		"past":    func(v *book.Sample) { v.At = now - 30_001; v.Runs = nil },
		"future":  func(v *book.Sample) { v.At++; v.Runs = nil },
		"total":   func(v *book.Sample) { v.Total, v.Free = 0, 0 },
		"free-":   func(v *book.Sample) { v.Free = -1 },
		"free+":   func(v *book.Sample) { v.Free = v.Total + 1 },
		"cpu-":    func(v *book.Sample) { v.CPU = -1 },
		"cpu+":    func(v *book.Sample) { v.CPU = 101 },
		"disk-":   func(v *book.Sample) { v.Disk = -1 },
		"disk+":   func(v *book.Sample) { v.Disk = 101 },
		"other-":  func(v *book.Sample) { v.Other = -1 },
		"other+":  func(v *book.Sample) { v.Other = v.CPU + 1 },
		"load":    func(v *book.Sample) { v.Load = -1 },
		"beat-":   func(v *book.Sample) { v.Heartbeat = -1 },
		"beat+":   func(v *book.Sample) { v.Heartbeat = now + 1 },
		"runCPU-": func(v *book.Sample) { v.Runs["run-a"] = book.Usage{CPU: -1} },
		"runCPU+": func(v *book.Sample) { v.Runs["run-a"] = book.Usage{CPU: 101} },
		"runMiB":  func(v *book.Sample) { v.Runs["run-a"] = book.Usage{MiB: -1} },
	} {
		v := testSample("lab", now)
		change(&v)
		invalid(name, accept(sampleBody(t, v)))
	}
	for _, id := range []string{"missing", "remote", "future", "ended"} {
		v := testSample("lab", now)
		v.Runs[id] = book.Usage{CPU: 1}
		invalid(id, accept(sampleBody(t, v)))
	}
	v := testSample("lab", now-30_000)
	raw := sampleBody(t, v)
	invalid("HMAC", AcceptToStore(t.Context(), s, b, keys, raw, Sign(key+"x", raw), now))
	invalid("short key", AcceptToStore(t.Context(), s, b, map[string]string{"lab": key[:31]}, raw, Sign(key[:31], raw), now))
	invalid("duplicate field", accept(append([]byte(`{"machine":"lab",`), raw[1:]...)))
	invalid("trailing JSON", accept(append(raw, "{}"...)))
	raw = append(raw, bytes.Repeat([]byte(" "), (64<<10)-len(raw))...)
	invalid("body limit", accept(append(raw, ' ')))
	if m := mustMeta(t, s); m.Revision != 0 || mustCounts(t, s)["samples"] != 0 {
		t.Fatalf("rejected samples persisted: %+v", m)
	}
	if err := accept(raw); err != nil {
		t.Fatal("64 KiB / inclusive lower bound", err)
	}
	v.At, v.Heartbeat, v.CPU, v.Other, v.Disk = now, now, 100, 100, 100
	v.Runs["open"] = book.Usage{CPU: 100}
	if err := accept(sampleBody(t, v)); err != nil {
		t.Fatal("inclusive upper bound", err)
	}
	invalid("equal", accept(sampleBody(t, v)))
	invalid("older", accept(raw))
	if m := mustMeta(t, s); m.Revision != 2 || mustCounts(t, s)["samples"] != 2 {
		t.Fatalf("unexpected committed samples: %+v", m)
	}
	checkAgentBook(t, b)
}

func TestAcceptToStoreConcurrent(t *testing.T) {
	now := time.Now().UnixMilli()
	b := agentBook(t, now)
	s, path := openTestStore(t, "")
	peer, err := OpenStore(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	keys := map[string]string{"lab": rand.Text() + rand.Text(), "other": rand.Text() + rand.Text(), "third": rand.Text() + rand.Text()}
	start := make(chan struct{})
	commits := make(chan string, len(keys)*6)
	var wg sync.WaitGroup
	for machine, key := range keys {
		v := testSample(machine, now)
		if machine != "lab" {
			v.Runs = nil
		}
		raw := sampleBody(t, v)
		sig := Sign(key, raw)
		for i := range 6 {
			writer := []*Store{s, peer}[i%2]
			wg.Go(func() {
				<-start
				err := AcceptToStore(t.Context(), writer, b, keys, raw, sig, now)
				if err == nil {
					commits <- machine
				} else if !errors.Is(err, ErrDuplicate) || !errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnavailable) {
					t.Errorf("unexpected replay result: %v", err)
				}
			})
		}
	}
	close(start)
	wg.Wait()
	close(commits)
	counts := map[string]int{}
	for machine := range commits {
		counts[machine]++
	}
	for machine := range keys {
		if counts[machine] != 1 {
			t.Fatalf("%s committed %d times", machine, counts[machine])
		}
	}
	if m := mustMeta(t, s); m.Revision != int64(len(keys)) || mustCounts(t, peer)["samples"] != m.Revision {
		t.Fatalf("revision / row count mismatch: %+v", m)
	}
	checkAgentBook(t, b)
}

func TestAcceptToStoreUnavailable(t *testing.T) {
	now := time.Now().UnixMilli()
	b := agentBook(t, now)
	s, path := openTestStore(t, "")
	key := rand.Text() + rand.Text()
	v := testSample("lab", now)
	v.Runs = nil // Even an idle meter must not bypass Book admission.
	raw := sampleBody(t, v)
	check := func(ctx context.Context, store *Store, live *book.Book, cause error) {
		t.Helper()
		err := AcceptToStore(ctx, store, live, map[string]string{"lab": key}, raw, Sign(key, raw), now)
		if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) || !errors.Is(err, cause) {
			t.Fatalf("want unavailable (%v), got %v", cause, err)
		}
	}
	ctx := t.Context()
	check(ctx, nil, b, ErrUnavailable)
	check(ctx, s, nil, ErrUnavailable)
	foreign, _ := openTestStore(t, "foreign")
	check(ctx, foreign, b, ErrGeneration)
	if mustMeta(t, foreign).Revision != 0 {
		t.Fatal("mismatched generation accepted a sample")
	}
	moved := agentBook(t, now)
	dir, err := moved.PinnedDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-moved"); err != nil {
		t.Fatal(err)
	}
	check(ctx, s, moved, ErrUnavailable)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	check(canceled, s, b, context.Canceled)
	peer, err := OpenStore(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	tx, err := peer.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	check(ctx, s, b, ErrBusy)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	check(ctx, peer, b, ErrClosed)
	s.maxTotalBytes = 1
	check(ctx, s, b, ErrFull)
	s.maxTotalBytes = StoreMaxTotalBytes
	checkAgentBook(t, b)
	b.Close()
	check(ctx, s, b, ErrUnavailable)
	if m := mustMeta(t, s); m.Revision != 0 || mustCounts(t, s)["samples"] != 0 || s.FullAlerts() != 1 {
		t.Fatalf("unavailable write changed telemetry: %+v", m)
	}
}

func TestAcceptToStoreCompactionAndReset(t *testing.T) {
	now := time.Now().UnixMilli()
	b := agentBook(t, now)
	s, path := openTestStore(t, "")
	key := rand.Text() + rand.Text()
	accept := func(store *Store, at, received int64) error {
		v := testSample("lab", at)
		v.Runs = nil
		raw := sampleBody(t, v)
		return AcceptToStore(t.Context(), store, b, map[string]string{"lab": key}, raw, Sign(key, raw), received)
	}
	if err := accept(s, now, now); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.UnixMilli(now + StoreRawRetentionMs + StoreBucketMs) }
	if err := s.Maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(t.Context(), func(sn *Snapshot) error {
		rows, err := sn.Samples()
		if err != nil || len(rows) != 1 || rows[0].StepMs != StoreBucketMs || rows[0].AtMs != now {
			t.Fatalf("not compacted: %+v %v", rows, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := mustMeta(t, s)
	if err := accept(s, now, now); !errors.Is(err, ErrDuplicate) || !errors.Is(err, ErrInvalid) || mustMeta(t, s) != before {
		t.Fatalf("compacted replay: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, err := RecoverStore(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if err := accept(fresh, now, now); !errors.Is(err, ErrUnavailable) || mustMeta(t, fresh).Revision != 0 {
		t.Fatalf("reset reopened replay window: %v", err)
	}
	later := time.Now().UnixMilli() + 30_001
	if err := accept(fresh, later, later); err != nil {
		t.Fatal("fresh sample after reset window", err)
	}
	checkAgentBook(t, b)
}

func TestObservatoryCutsRetentionAndCorruption(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t, "")
	now := floorBucket(time.Now().UnixMilli())
	s.now = func() time.Time { return time.UnixMilli(now) }
	old := now - StoreRawRetentionMs - StoreBucketMs
	if err := s.PutSamples(ctx, []book.Sample{testSample("lab", old), testSample("lab", old+100), testSample("lab", now)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if gap := s.ReadState(ctx, old); !gap.Stale || gap.TelemetryAsOfMs != nil || len(gap.Samples) != 0 {
		t.Fatal("interpolated a compacted bucket before its actual observation")
	}
	v := s.ReadState(ctx, old+100)
	if p := v.Samples["lab"]; v.Stale || p.At != old+100 || p.Runs != nil {
		t.Fatalf("bad compacted sample: %+v", p)
	}
	if err := s.PutQuota(ctx, "seat", now-quotaFreshMs, intPtr(70), "observed"); err != nil {
		t.Fatal(err)
	}
	if v := s.ReadState(ctx, now-1); v.Quota["seat"] != 70 {
		t.Fatal("fresh quota missing")
	}
	if v := s.ReadState(ctx, now); len(v.Quota) != 0 || v.Samples["lab"].At != now {
		t.Fatal("expired quota survived or latest raw observation masked")
	}
	if err := s.AddHeartbeat(ctx, "daemon", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writer.ExecContext(ctx, `UPDATE samples SET cpu=101 WHERE step_ms=0`); err != nil {
		t.Fatal(err)
	}
	if v := s.ReadState(ctx, now); !v.Stale || v.TelemetryAsOfMs != nil || v.Samples != nil || v.Heartbeats != nil {
		t.Fatal("published a partially corrupt cut")
	}
	// TTL is enforced on read even when the maintenance loop has stopped.
	now += StoreRetentionMs + 1
	if v := s.ReadState(ctx, old+100); !v.Stale || len(v.Samples) != 0 {
		t.Fatal("expired history was revived")
	}
	if pts, f := s.ReadQuotaSeries(ctx, 0, now); !f.Stale || pts != nil {
		t.Fatal("expired quota series was revived")
	}
}

func TestObservatoryBoundedQuotaSeries(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t, "")
	now := floorBucket(time.Now().UnixMilli())
	// More than a full response, all within TTL. Seed via one fixture query
	// rather than forcing one fsync per row on the test host.
	_, err := s.writer.ExecContext(ctx, `WITH RECURSIVE points(i) AS (
		VALUES(0) UNION ALL SELECT i+1 FROM points WHERE i<?1
	) INSERT INTO quota_snapshots(seat,bucket_ms,at_ms,remaining,status)
	SELECT 'seat'||(i%5), ?2-(i/5)*?3, ?2-(i/5)*?3, i%101, 'observed' FROM points`, maxQuotaPoints, now, StoreBucketMs)
	if err != nil {
		t.Fatal(err)
	}
	points, f := s.ReadQuotaSeries(ctx, 0, now)
	if !f.Stale || len(points) != maxQuotaPoints || points[len(points)-1].AtMs != now {
		t.Fatalf("truncation: length=%d freshness=%+v", len(points), f)
	}
	points, f = s.ReadQuotaSeries(ctx, now, now)
	if f.Stale || len(points) != 5 || points[0].Seat != "seat0" || points[4].Seat != "seat4" {
		t.Fatalf("inclusive window: length=%d freshness=%+v", len(points), f)
	}
}

func TestProcessTree(t *testing.T) {
	d := t.TempDir()
	if e := os.WriteFile(filepath.Join(d, "run.pid"), []byte(strconv.Itoa(os.Getpid())), 0600); e != nil {
		t.Fatal(e)
	}
	var s Sampler
	if _, ok := s.Scan("host", "worker", d, 0); ok {
		t.Fatal("missing delta")
	}
	time.Sleep(60 * time.Millisecond)
	v, ok := s.Scan("host", "worker", d, 0)
	if !ok || v.Runs["run"].MiB < 1 {
		t.Fatal(v)
	}
}
