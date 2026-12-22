package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/telemetry"
	"df3/internal/verify"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type blocked chan string

func (c blocked) Call(ctx context.Context, j runtime.Job) (runtime.Result, error) {
	select {
	case c <- j.ID:
	case <-ctx.Done():
	}
	<-ctx.Done()
	return runtime.Result{}, ctx.Err()
}
func TestDaemonAdmission(t *testing.T) {
	d := t.TempDir()
	t.Setenv("HOME", d)
	repo := filepath.Join(d, "repo")
	os.Mkdir(repo, 0700)
	for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}} {
		if _, e := runtime.Git(repo, args...); e != nil {
			t.Fatal(e)
		}
	}
	b, e := book.Open(filepath.Join(d, "data", "b.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	c := make(blocked, 2)
	eng := Engine{B: b, Adapter: c, Policy: Policy{Project: "p", Repo: repo, Root: d, Home: d, Machine: "m", Defaults: true, Files: []verify.File{{Kind: "node", Path: "a.cjs"}}, Seats: []runtime.Seat{{Provider: "agy", Family: "google", Model: "gemini-4-neon"}}, Limits: scheduler.Limits{Slots: 2, SlotMiB: 1, Quota: map[string]int{"agy/gemini-4-neon": 60}}}}
	add := func(x *book.Tx) error {
		x.Put(book.Project{ID: "p", Slots: 2})
		_, e := x.Intake("p", "sample", "done", "", 2)
		return e
	}
	if e = b.Change(1, "intake", add); e != nil {
		t.Fatal(e)
	}
	seedHeartbeat(t, b, "p", time.Now().UnixMilli()-31_000)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx, d) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(6 * time.Second):
			t.Fatal("shutdown")
		}
	}()
	for i := range 2 {
		select {
		case <-c:
		case <-time.After(6 * time.Second):
			t.Fatal("admission")
		}
		if i == 0 {
			if e = b.Change(0, "intake", add); e != nil {
				t.Fatal(e)
			}
		}
	}
	s := dispatchState(t, b)
	if len(s.Leases) != 2 || len(s.Signals) != 1 || misses(s, "p") != 1 {
		t.Fatalf("leases=%d signals=%+v", len(s.Leases), s.Signals)
	}
	checkPulse(t, b, "p", d, 2, 1, 0)
}

func pulsePath(t *testing.T, b *book.Book) string {
	t.Helper()
	dir, err := b.PinnedDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "telemetry.db")
}

func seedHeartbeat(t *testing.T, b *book.Book, project string, at int64) {
	t.Helper()
	s, err := telemetry.OpenStore(pulsePath(t, b), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddHeartbeat(t.Context(), project, at); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func misses(s book.State, project string) int {
	n := 0
	for id, v := range s.Signals {
		if strings.HasPrefix(id, "miss:") && v.Ref == project && v.Kind == "miss" && v.At > 0 {
			n++
		}
	}
	return n
}

// Read independently of the controller's handle. Sum across bucket edges so
// the assertions do not depend on which millisecond the test started in.
func checkPulse(t *testing.T, b *book.Book, project, spool string, beats, ticks, live int64) int64 {
	t.Helper()
	file := filepath.Join(spool, "heartbeat")
	st, err := os.Lstat(file)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
		t.Fatalf("private spool heartbeat: %v %v", st, err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	at, err := strconv.ParseInt(string(data), 10, 64)
	if err != nil || at <= 0 {
		t.Fatalf("spool timestamp: %d %v", at, err)
	}
	s, err := telemetry.OpenStoreReadOnly(pulsePath(t, b), "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Snapshot(t.Context(), func(sn *telemetry.Snapshot) error {
		rows, err := sn.Heartbeats()
		if err != nil {
			return err
		}
		var daemonAt, last, n int64
		for _, r := range rows {
			if r.Project == project {
				last, n = max(last, r.AtMs), n+r.N
			}
			if r.Project == "daemon" {
				daemonAt = max(daemonAt, r.AtMs)
			}
		}
		if last != at || daemonAt != at || n != beats {
			t.Fatalf("heartbeat %s: want %d at %d, got %+v", project, beats, at, rows)
		}
		reconciled, err := sn.ReconcileTicks()
		if err != nil {
			return err
		}
		last, n = 0, 0
		var peak int64
		for _, r := range reconciled {
			if r.Project == project {
				last, n, peak = max(last, r.AtMs), n+r.N, max(peak, r.Live)
			}
		}
		if last != at || n != ticks || peak != live {
			t.Fatalf("reconcile %s: want %d at %d peak=%d, got %+v", project, ticks, at, live, reconciled)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return at
}

func TestPortfolioPulse(t *testing.T) {
	b := leaseBook(t, t.TempDir())
	p := Portfolio{B: b}
	defer p.pulses.close()
	for _, id := range []string{"gap", "current", "legacy"} {
		p.Members = append(p.Members, Member{Engine: &Engine{B: b, Policy: Policy{Project: id}}, Spool: t.TempDir()})
	}
	p.Members[0].Engine.active.Store("active", true)
	now := time.Now().UnixMilli()
	seedHeartbeat(t, b, "gap", now-31_000)
	seedHeartbeat(t, b, "current", now-1000)
	leaseChange(t, b, func(x *book.Tx) {
		for _, id := range []string{"current", "legacy"} {
			x.Put(book.Signal{ID: "pulse:" + id, Kind: "pulse", At: now - 60_000})
		}
	})
	if err := p.pulse(); err != nil {
		t.Fatal(err)
	}
	s := dispatchState(t, b)
	if s.Seq != 2 || len(s.Signals) != 4 || misses(s, "gap") != 1 || misses(s, "legacy") != 1 ||
		s.Signals["pulse:current"].At != now-60_000 || s.Signals["pulse:legacy"].At != now-60_000 {
		t.Fatalf("want one miss patch, no legacy pulse writes: seq=%d %+v", s.Seq, s.Signals)
	}
	spool := p.Members[0].Spool
	at := checkPulse(t, b, "gap", spool, 2, 1, 1)
	checkPulse(t, b, "current", p.Members[1].Spool, 2, 1, 0)
	checkPulse(t, b, "legacy", p.Members[2].Spool, 1, 1, 0)
	old, err := os.Stat(filepath.Join(spool, "heartbeat"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.pulses.tick(b, p.Members, at+30_000); err != nil {
		t.Fatal(err)
	}
	current, err := os.Stat(filepath.Join(spool, "heartbeat"))
	if err != nil || os.SameFile(old, current) || dispatchState(t, b).Seq != s.Seq {
		t.Fatal("exactly 30s must replace the spool file without a Book event", err)
	}
	if err := p.pulses.tick(b, p.Members, at+60_001); err != nil {
		t.Fatal(err)
	}
	s = dispatchState(t, b)
	if s.Seq != 3 || len(s.Signals) != 7 || misses(s, "gap") != 2 || misses(s, "current") != 1 || misses(s, "legacy") != 2 {
		t.Fatalf("30s + 1ms: seq=%d signals=%+v", s.Seq, s.Signals)
	}
	checkPulse(t, b, "gap", spool, 4, 3, 1)
}

func TestPulseStoreFailureAndRestart(t *testing.T) {
	b := leaseBook(t, t.TempDir())
	spool := t.TempDir()
	members := []Member{{Engine: &Engine{B: b, Policy: Policy{Project: "p"}}, Spool: spool}}
	var w pulseWriter
	defer w.close()
	at := time.Now().UnixMilli()
	path := pulsePath(t, b)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	tick := func(offset int64) {
		t.Helper()
		if err := w.tick(b, members, at+offset); err != nil || spoolPulse(spool) != at+offset {
			t.Fatalf("lost spool heartbeat at %d: %v", offset, err)
		}
	}
	tick(0) // No store: admission and reconciliation must still run.
	if err := os.Rename(path, path+".unavailable"); err != nil {
		t.Fatal(err)
	}
	// Another controller on the same Book already reported this daemon
	// millisecond. That duplicate must not suppress our project observation.
	seedHeartbeat(t, b, "daemon", at+15_000)
	tick(15_000)
	checkPulse(t, b, "p", spool, 1, 1, 0)
	if err := w.store.Close(); err != nil {
		t.Fatal(err)
	}
	tick(35_000) // The spool advances but telemetry cannot commit.
	w.close()
	tick(55_000) // Restart: 20s since the last real pulse, not 40s.
	if s := dispatchState(t, b); s.Seq != 0 || len(s.Signals) != 0 {
		t.Fatalf("store loss caused a false miss or pulse fallback: %+v", s.Signals)
	}
	checkPulse(t, b, "p", spool, 2, 2, 0)
	if err := w.store.Close(); err != nil {
		t.Fatal(err)
	}
	tick(86_000)
	if s := dispatchState(t, b); s.Seq != 1 || len(s.Signals) != 1 || misses(s, "p") != 1 {
		t.Fatalf("real miss lost while degraded: %+v", s.Signals)
	}
}

func TestPulseMissCommitBeforeSpool(t *testing.T) {
	setup := func(t *testing.T) (*book.Book, string, []Member, int64) {
		t.Helper()
		dir := t.TempDir()
		b := leaseBook(t, dir)
		spool := t.TempDir()
		members := []Member{{Engine: &Engine{B: b, Policy: Policy{Project: "p"}}, Spool: spool}}
		at := time.Now().UnixMilli()
		return b, filepath.Join(dir, "data", "book.db"), members, at
	}
	// Renaming the Book path makes the next Change fail deterministically
	// before SQLite runs, simulating a transient commit failure.
	failTick := func(t *testing.T, b *book.Book, db string, w *pulseWriter, members []Member, at int64) {
		t.Helper()
		away := db + ".away"
		if err := os.Rename(db, away); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Rename(away, db); err != nil {
				t.Fatal(err)
			}
		}()
		if err := w.tick(b, members, at); err == nil {
			t.Fatal("tick succeeded while the Book commit was impossible")
		}
	}
	t.Run("same_writer_retry", func(t *testing.T) {
		b, db, members, at := setup(t)
		spool := members[0].Spool
		var w pulseWriter
		defer w.close()
		if err := w.tick(b, members, at); err != nil {
			t.Fatal(err)
		}
		failTick(t, b, db, &w, members, at+31_000)
		if got := spoolPulse(spool); got != at {
			t.Fatalf("failed miss commit advanced spool to %d, want %d", got, at)
		}
		if s := dispatchState(t, b); len(s.Signals) != 0 {
			t.Fatalf("unexpected signals after failed commit: %+v", s.Signals)
		}
		if err := w.tick(b, members, at+31_000); err != nil {
			t.Fatal(err)
		}
		if got := spoolPulse(spool); got != at+31_000 {
			t.Fatalf("retry spool=%d want %d", got, at+31_000)
		}
		if s := dispatchState(t, b); misses(s, "p") != 1 {
			t.Fatalf("retry lost miss: %+v", s.Signals)
		}
	})
	t.Run("fresh_writer_restart", func(t *testing.T) {
		b, db, members, at := setup(t)
		spool := members[0].Spool
		var w1 pulseWriter
		if err := w1.tick(b, members, at); err != nil {
			w1.close()
			t.Fatal(err)
		}
		failTick(t, b, db, &w1, members, at+31_000)
		if got := spoolPulse(spool); got != at {
			w1.close()
			t.Fatalf("failed miss commit advanced spool to %d, want %d", got, at)
		}
		w1.close()
		var w2 pulseWriter
		defer w2.close()
		if err := w2.tick(b, members, at+31_000); err != nil {
			t.Fatal(err)
		}
		if got := spoolPulse(spool); got != at+31_000 {
			t.Fatalf("restart spool=%d want %d", got, at+31_000)
		}
		if s := dispatchState(t, b); misses(s, "p") != 1 {
			t.Fatalf("restart lost miss: %+v", s.Signals)
		}
	})
}

func TestPortfolioDispatchBookIdentity(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	e := makeProfileEngine(root, base, b, &profileHarness{}, false)
	p := Portfolio{B: b, Members: []Member{{Engine: &e}}, Limits: e.Limits}
	leaseChange(t, b, func(x *book.Tx) {
		x.Put(book.Task{ID: "task", Branch: "branch", Project: e.Project, Role: "teamlead", Status: "queued"})
	})
	foreign := t.TempDir()
	scheduler.HoldTask(foreign, e.Project, "task")
	defer scheduler.ReleaseTask(foreign, e.Project, "task")
	var grant book.Lease
	if err := p.dispatch(10, func(_ *Engine, l book.Lease) { grant = l }); err != nil || grant.ID != "task" {
		t.Fatalf("another Book's hold blocked dispatch: %+v %v", grant, err)
	}
}

func TestOrphanAndBudget(t *testing.T) {
	d := t.TempDir()
	b, e := book.Open(filepath.Join(d, "private", "b.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	eng := Engine{B: b, Policy: Policy{Project: "lab", CapMicro: 3}}
	if e = b.Change(1, "orphan", func(x *book.Tx) error {
		task := book.Task{ID: "T", Project: "lab", SHA: strings.Repeat("a", 40), Status: "running", Request: "R"}
		x.Put(task)
		x.Put(book.Run{ID: "run", Task: "T", Reserved: 2, Status: "running"})
		x.Put(book.Lease{ID: "T", Project: "lab", Token: "occupied", Until: 2, Run: "run"})
		if eng.reserve(x, task, runtime.Job{MaxCostMicro: 2}) == nil {
			t.Fatal("over cap")
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	for range 2 {
		if e = eng.Reconcile(d); e != nil {
			t.Fatal(e)
		}
	}
	s, _ := b.View(0)
	if len(s.Questions) != 1 || s.Questions["Q1"].Auto != nil || s.Runs["run"].Status != "stopped" || s.Leases["T"].Token != "" {
		t.Fatal("orphan")
	}
}
