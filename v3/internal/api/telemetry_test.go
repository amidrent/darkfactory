package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"df3/internal/book"
	"df3/internal/scorecard"
	"df3/internal/telemetry"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func meterServer(t *testing.T, generation string) (Server, string) {
	t.Helper()
	b, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	path, err := telemetry.BookStorePath(b)
	if err != nil {
		t.Fatal(err)
	}
	store, err := telemetry.OpenStore(path, generation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return Server{Host: "127.0.0.1:7313", Live: b, Telemetry: store, Write: true,
		Secret: rand.Text() + rand.Text(), MeterKeys: map[string]string{"lab": rand.Text() + rand.Text()},
		AuthProbe: func(time.Time) []telemetry.AuthWarning { return nil }}, path
}

func meterPost(t *testing.T, s Server, sample book.Sample, key string, want int) {
	t.Helper()
	body, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/sample", bytes.NewReader(body))
	r.Host = s.Host
	r.Header.Set("X-Signature", telemetry.Sign(key, body))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != want || want == http.StatusNoContent && w.Body.Len() != 0 {
		t.Fatalf("meter: got %d, want %d", w.Code, want)
	}
}

func observatoryGet(t *testing.T, s Server, target string, out any) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Host = s.Host
	r.Header.Set("Authorization", "Bearer "+s.Secret)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d", target, w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
		t.Fatal(err)
	}
	return w.Body.String()
}

func TestTelemetryMeterIngressAndProjection(t *testing.T) {
	s, _ := meterServer(t, "")
	now := time.Now().UnixMilli()
	lease := rand.Text()
	if err := s.Live.Change(now-50_000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "one", Space: "private-space"})
		x.Put(book.Task{ID: "task", Project: "one", Status: "queued", Worktree: "private-tree"})
		x.Put(book.Queue{ID: "queue", At: x.At, Slots: 2, SlotMiB: 1536, Free: 8192, Quota: map[string]int{"private-cache": 93}})
		x.Put(book.Run{ID: "run", Machine: "lab", Start: x.At, Tab: "private-tab"})
		x.Put(book.Lease{ID: "task", Token: lease, Run: "run"})
		x.Put(book.Signal{ID: "private-signal", Kind: "diagnostic", Ref: "private-ref", At: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	key := s.MeterKeys["lab"]
	p := book.Sample{At: now - 31_000, Machine: "lab", Role: "worker", Total: 8192, Free: 500, Online: true}
	if err := s.Telemetry.PutSample(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	meterPost(t, s, p, key, 403)
	p.At = now - 100
	meterPost(t, s, p, key+"bad", 403)
	p.Runs = map[string]book.Usage{"unknown": {CPU: 10}}
	meterPost(t, s, p, key, 403)
	var offline Snapshot
	observatoryGet(t, s, "/api/state?mode=live", &offline)
	if host, ok := offline.Hosts["lab"]; !ok || host != nil || !offline.Stale || offline.Revision != 1 {
		t.Fatal("denied or stale sample revived an offline host")
	}
	p.Runs = map[string]book.Usage{"run": {CPU: 11, MiB: 123}}
	meterPost(t, s, p, key, 204)
	meterPost(t, s, p, key, 403)
	var live Snapshot
	body := observatoryGet(t, s, "/api/state?mode=live", &live)
	host := live.Hosts["lab"]
	if host == nil || host.At != p.At || !host.Online || host.Runs != nil || live.Runs["run"].Machine != "" {
		t.Fatal("host projection missing or exposed per-machine runs")
	}
	if live.Stale || live.Lost != 0 || live.Revision != 2 || live.AsOfMs != live.At || live.TelemetryAsOfMs == nil || *live.TelemetryAsOfMs != p.At {
		t.Fatalf("bad freshness: %+v", live.Freshness)
	}
	if len(live.MemGuards) != 1 || live.MemGuards[0].Machine != "lab" || live.MemGuards[0].NeedMiB != 3072 || live.Slots != 2 || live.StatusSince["task"] != now-50_000 {
		t.Fatalf("wrong guard or Book overlay: guards=%+v slots=%d", live.MemGuards, live.Slots)
	}
	for _, forbidden := range []string{key, s.Secret, lease, "private-", `"Leases"`, `"Samples"`, `"Signals"`, `"MiB":123`} {
		if strings.Contains(body, forbidden) {
			t.Fatal("operational internals reached state")
		}
	}
	original, err := s.Live.View(0)
	if err != nil || original.Seq != 1 || len(original.Samples) != 0 {
		t.Fatalf("POST changed Book: seq=%d err=%v", original.Seq, err)
	}
	_ = Project(original, now, now-60_000, false, true)
	if original.Projects["one"].Space == "" || original.Tasks["task"].Worktree == "" || original.Runs["run"].Machine != "lab" ||
		original.Runs["run"].Tab == "" || original.History[0].ID != "private-signal" || original.Queues["queue"].Quota["private-cache"] != 93 {
		t.Fatal("redaction mutated the caller's state")
	}
}

func TestTelemetryUnavailableAndLoss(t *testing.T) {
	s, path := meterServer(t, "")
	now := time.Now().UnixMilli()
	if err := s.Live.Change(now-100, "seed", func(x *book.Tx) error { x.Put(book.Project{ID: "one"}); return nil }); err != nil {
		t.Fatal(err)
	}
	p := book.Sample{At: now, Machine: "lab", Role: "worker", Online: true, Total: 8192}
	post := func(app Server) { t.Helper(); meterPost(t, app, p, s.MeterKeys["lab"], 503) }
	degraded := func(app Server) {
		t.Helper()
		var v Snapshot
		observatoryGet(t, app, "/api/state?mode=live", &v)
		if !v.Stale || v.TelemetryAsOfMs != nil || v.Projects["one"].ID != "one" || v.Hosts["lab"] != nil || v.Quota != nil {
			t.Fatalf("failed ancillary read broke Book isolation: %+v", v.Freshness)
		}
	}
	missing := s
	missing.Telemetry = nil
	post(missing)
	degraded(missing)
	noBook := s
	noBook.Live = nil
	post(noBook)
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	post(s) // busy writer
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Exercise the real aggregate admission guard without filling the disk.
	shm, err := os.Stat(path + "-shm")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path+"-shm", telemetry.StoreMaxAuxBytes+1); err != nil {
		t.Fatal(err)
	}
	post(s)
	if err := os.Truncate(path+"-shm", shm.Size()); err != nil {
		t.Fatal(err)
	}
	if rev, err := s.Telemetry.Revision(t.Context()); err != nil || rev != 0 || s.Telemetry.FullAlerts() != 1 {
		t.Fatalf("failed writes changed revision or missed full alert: rev=%d err=%v", rev, err)
	}
	meterPost(t, s, p, s.MeterKeys["lab"], 204)
	var recovered Snapshot
	observatoryGet(t, s, "/api/state?mode=live", &recovered)
	if recovered.Revision != 1 || !recovered.Stale || recovered.Lost != 1 || recovered.Hosts["lab"] == nil {
		t.Fatalf("loss not surfaced on recovery: %+v", recovered.Freshness)
	}
	if _, err := db.Exec(`UPDATE telemetry_meta SET lost=-1`); err != nil {
		t.Fatal(err)
	}
	degraded(s)
	post(s)
	if err := s.Telemetry.Close(); err != nil {
		t.Fatal(err)
	}
	degraded(s)
	post(s)
	if n, err := s.Live.Count(); err != nil || n != 1 {
		t.Fatalf("telemetry changed Book: seq=%d err=%v", n, err)
	}
}

func TestTelemetryGenerationAndHistoricalCut(t *testing.T) {
	generation := strings.Repeat("a", 64)
	s, _ := meterServer(t, generation)
	s.AuthProbe = func(time.Time) []telemetry.AuthWarning {
		return []telemetry.AuthWarning{{Code: "current-only"}}
	}
	ctx := t.Context()
	cut := time.Now().UTC().Add(-10 * time.Minute).Truncate(5 * time.Minute).Add(time.Minute + 123456789*time.Nanosecond)
	at := cut.UnixMilli()
	if err := s.Live.Change(at-100, "seed", func(x *book.Tx) error { x.Put(book.Project{ID: "one"}); return nil }); err != nil {
		t.Fatal(err)
	}
	p := book.Sample{At: at, Machine: "lab", Role: "worker", Online: true, Total: 8192, Free: 6000,
		Runs: map[string]book.Usage{"private-run": {CPU: 17}}}
	if err := s.Telemetry.PutSample(ctx, p); err != nil {
		t.Fatal(err)
	}
	p.At, p.Runs = time.Now().UnixMilli(), nil
	meterPost(t, s, p, s.MeterKeys["lab"], 503)
	var mismatch Snapshot
	observatoryGet(t, s, "/api/state?mode=live&at="+cut.Format(time.RFC3339Nano), &mismatch)
	if !mismatch.Stale || mismatch.Hosts["lab"] != nil || mismatch.TelemetryAsOfMs != nil || len(mismatch.Projects) != 1 {
		t.Fatal("adopted the store's generation instead of the Book's")
	}
	if err := s.Live.Change(at+1, "migration_receipt", func(x *book.Tx) error {
		x.Put(book.MigrationReceipt{ID: generation, SourceHeadSHA256: generation, BackupSHA256: strings.Repeat("b", 64),
			SourceSeq: 2, KeptRows: 1, DroppedTelemetryRows: 1, PolicyVersion: "test", AtMs: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Live.Change(at+2, "seed", func(x *book.Tx) error { x.Put(book.Project{ID: "future-project"}); return nil }); err != nil {
		t.Fatal(err)
	}
	meterPost(t, s, p, s.MeterKeys["lab"], 204)
	zero, high := 0, 97
	mac := bytes.Repeat([]byte{4}, 32)
	for _, err := range []error{
		s.Telemetry.AddHeartbeat(ctx, "daemon", at-1), s.Telemetry.AddHeartbeat(ctx, "one", at),
		s.Telemetry.AddHeartbeat(ctx, "daemon", p.At), s.Telemetry.AddHeartbeat(ctx, "one", p.At),
		s.Telemetry.PutQuota(ctx, "global/seat", at-25*3600_000, &high, "observed"),
		s.Telemetry.PutQuota(ctx, "global/seat", at, &zero, "observed"),
		s.Telemetry.PutQuota(ctx, "global/seat", p.At, &high, "observed"),
		s.Telemetry.PutQuota(ctx, "missing/seat", at-1, nil, "QUOTA_UNAVAILABLE"),
		s.Telemetry.PutQuota(ctx, "gap/seat", at-1, &zero, "observed"),
		s.Telemetry.PutQuota(ctx, "gap/seat", at+1, &high, "observed"), // same bucket: cannot interpolate
		s.Telemetry.PutSubscription(ctx, "private/seat", at-1, &high, "observed", mac),
		s.Telemetry.AddLeaseHeartbeat(ctx, strings.Repeat("f", 64), at),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	query := "?mode=live&at=" + cut.Format(time.RFC3339Nano)
	var historical Snapshot
	body := observatoryGet(t, s, "/api/state"+query, &historical)
	if historical.At != at || historical.AsOfMs != at || historical.TelemetryAsOfMs == nil || *historical.TelemetryAsOfMs != at || historical.Stale || historical.Writable || len(historical.AuthWarnings) != 0 {
		t.Fatalf("historical read mixed with live state: %+v", historical.Freshness)
	}
	if h := historical.Hosts["lab"]; h == nil || h.At != at || h.Runs != nil || historical.Heartbeats["one"] != at || historical.Diagnostics.Heartbeat != at-1 {
		t.Fatal("missing or future sample/heartbeat")
	}
	if v, ok := historical.Quota["global/seat"]; !ok || v != 0 || len(historical.Quota) != 1 || len(historical.LatestQuota) != 2 {
		t.Fatalf("historical quota: %+v", historical.Quota)
	}
	for _, forbidden := range []string{generation, "future-project", "private/seat", "private-run", "current-only", "gap/seat", strings.Repeat("f", 64), base64.StdEncoding.EncodeToString(mac), `"MAC"`} {
		if strings.Contains(body, forbidden) {
			t.Fatal("private or future data in historical state")
		}
	}
	var live Snapshot
	body = observatoryGet(t, s, "/api/state?mode=live", &live)
	if live.Hosts["lab"] == nil || live.Hosts["lab"].At != p.At || live.Diagnostics.Heartbeat != p.At || live.Quota["global/seat"] != high || len(live.AuthWarnings) != 1 || strings.Contains(body, generation) || strings.Contains(body, "private/seat") {
		t.Fatal("current generation or live overlay missing, or private row exposed")
	}
	type card struct {
		scorecard.Report
		telemetry.Freshness
		Series []telemetry.QuotaPoint `json:"quota_series"`
	}
	for window, want := range map[string]int{"24h": 2, "7d": 3} {
		var rep card
		body = observatoryGet(t, s, "/api/scorecard"+query+"&window="+window, &rep)
		if rep.AtMs != at || rep.AsOfMs != at || rep.Stale || len(rep.Series) != want || rep.TelemetryAsOfMs == nil || *rep.TelemetryAsOfMs != at || strings.Contains(body, "private/seat") {
			t.Fatalf("%s: wrong historical scorecard: %+v points=%+v", window, rep.Freshness, rep.Series)
		}
		for i, pt := range rep.Series {
			if pt.AtMs > at || pt.AtMs < rep.FromMs || i > 0 && pt.AtMs < rep.Series[i-1].AtMs {
				t.Fatalf("out of range point: %+v", pt)
			}
		}
		if rep.Series[want-2].Remaining != nil || rep.Series[want-1].Remaining == nil || *rep.Series[want-1].Remaining != 0 {
			t.Fatal("unknown and measured zero must remain distinct")
		}
	}
	var gap card
	observatoryGet(t, s, "/api/scorecard?mode=live&at="+cut.Add(-48*time.Hour).Format(time.RFC3339Nano), &gap)
	if !gap.Stale || gap.TelemetryAsOfMs != nil || gap.Series != nil {
		t.Fatal("historical gap shown as a measurement")
	}
}

func TestTelemetryEventsThrottledAndSeparate(t *testing.T) {
	s, _ := meterServer(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	ticks := make(chan time.Time)
	start := time.Now()
	w := &sseRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 4)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/events?mode=live", nil)
		streamEvents(w, r, s.Live, s.Telemetry, start, ticks)
	}()
	defer func() { cancel(); <-done }()
	flush := func() {
		t.Helper()
		select {
		case <-w.flushed:
		case <-time.After(3 * time.Second):
			t.Fatal("missing SSE flush")
		}
	}
	tick := func(seconds int) {
		t.Helper()
		select {
		case ticks <- start.Add(time.Duration(seconds) * time.Second):
		case <-done:
			t.Fatal("stream closed unexpectedly")
		case <-time.After(3 * time.Second):
			t.Fatal("blocked SSE tick")
		}
	}
	flush()
	for i := range 2 {
		if err := s.Telemetry.AddHeartbeat(ctx, "daemon", start.UnixMilli()+int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	tick(1)
	tick(14)
	tick(14) // unbuffered tick: the previous iteration has completed
	if len(w.flushed) != 0 {
		t.Fatal("telemetry refresh before the 15 s deadline")
	}
	tick(15)
	flush()
	if err := s.Telemetry.AddHeartbeat(ctx, "daemon", start.UnixMilli()+2); err != nil {
		t.Fatal(err)
	}
	tick(16)
	tick(29)
	tick(29)
	if len(w.flushed) != 0 {
		t.Fatal("revision burst bypassed the throttle")
	}
	tick(30)
	flush()
	tick(45) // unchanged revision
	if err := s.Live.Change(0, "seed", func(x *book.Tx) error { x.Put(book.Project{ID: "one"}); return nil }); err != nil {
		t.Fatal(err)
	}
	tick(46)
	flush()
	cancel()
	<-done
	const want = "data: 0\n\nevent: telemetry\ndata: {\"revision\":2}\n\nevent: telemetry\ndata: {\"revision\":3}\n\ndata: 1\n\n"
	if got := w.Body.String(); got != want {
		t.Fatalf("unexpected SSE stream: %q", got)
	}
}
