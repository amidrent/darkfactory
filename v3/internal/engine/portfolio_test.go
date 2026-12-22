package engine

import (
	"bytes"
	"context"
	"df3/internal/book"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/telemetry"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

var agentA = runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
var agentB = runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}

func TestNineSharedProjects(t *testing.T) {
	root := t.TempDir()
	b, err := book.Open(filepath.Join(root, "data", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	p := Portfolio{B: b, Limits: scheduler.Limits{Slots: 3, SlotMiB: 100}, Stop: filepath.Join(root, "pause")}
	for i := range 9 {
		id := fmt.Sprintf("site-%d", i)
		dir := filepath.Join(root, id)
		if err = os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err = runtime.Git(dir, "init", "-b", "main"); err != nil {
			t.Fatal(err)
		}
		// Site zero has no branch yet. Site one has only stale quota.
		if i != 0 {
			if _, err = runtime.Git(dir, "commit", "--allow-empty", "-m", "base"); err != nil {
				t.Fatal(err)
			}
		}
		policy := Policy{Repo: dir, Root: root, Home: root, Project: id, Machine: "lab", Seats: []runtime.Seat{agentB}, L1Cmd: "go test ./...", Limits: p.Limits}
		policy.Limits.Quota = map[string]int{key(agentB): 48}
		if i == 1 {
			policy.Seats = []runtime.Seat{agentA}
			policy.QuotaFile = filepath.Join(dir, "missing")
		}
		p.Members = append(p.Members, Member{Engine: &Engine{Policy: policy, B: b, Adapter: make(blocked, 1)}, Spool: filepath.Join(dir, "spool")})
		if err = b.Change(0, "intake", func(x *book.Tx) error {
			x.Put(book.Project{ID: id, Slots: 1, Rank: i + 1})
			priority := 3
			if i == 8 {
				priority = 1
			}
			_, err := x.Intake(id, "Implement contract", "Check boundaries", "", priority)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err = p.validate(); err != nil {
		t.Fatal(err)
	}
	var order []string
	launch := func(e *Engine, l book.Lease) {
		if e.Project != l.Project || l.Token == "" {
			t.Error("cross-project lease")
		}
		order = append(order, e.Project)
	}
	if err = p.dispatch(200, launch); err != nil || !slices.Equal(order, []string{"site-8", "site-2"}) {
		t.Fatal("RAM", order, err)
	}
	if err = p.dispatch(500, launch); err != nil || !slices.Equal(order, []string{"site-8", "site-2", "site-3"}) {
		t.Fatal("global slots", order, err)
	}
	if err = p.dispatch(500, launch); err != nil || len(order) != 3 {
		t.Fatal("overcommit", order, err)
	}
	s, _ := b.View(0)
	if len(s.Projects) != 9 || s.Signals["intake_error:site-0"].ID == "" || s.Projects["site-1"].Slots != 1 {
		t.Fatal("enrollment drift")
	}
	if err = os.WriteFile(p.Stop, nil, 0600); err != nil {
		t.Fatal(err)
	}
	p.Limits.Slots = 5
	if err = p.dispatch(500, launch); err != nil || len(order) != 3 {
		t.Fatal("fleet stop")
	}
	p.Members = append(p.Members, p.Members[0])
	if p.validate() == nil {
		t.Fatal("duplicate enrollment")
	}
}

func TestPortfolioDecisionSuppression(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	e := makeProfileEngine(root, base, b, &profileHarness{}, false)
	e.Seats = []runtime.Seat{agentB}
	e.Limits.Slots, e.Limits.SlotMiB = 1, 10
	p := Portfolio{B: b, Members: []Member{{Engine: &e}}, Limits: e.Limits}
	var grant book.Lease
	dispatch := func(free, quota, writes int, chosen string) book.State {
		t.Helper()
		before := dispatchState(t, b)
		e.Limits.Quota = map[string]int{key(agentB): quota}
		var launched string
		if err := p.dispatch(free, func(_ *Engine, l book.Lease) {
			launched, grant = l.ID, l
		}); err != nil {
			t.Fatal(err)
		}
		s := dispatchState(t, b)
		if s.Seq != before.Seq+writes || launched != chosen || writes == 0 && s.Last != before.Last {
			t.Fatalf("free=%d quota=%d: writes=%d launch=%q, want %d/%q", free, quota, s.Seq-before.Seq, launched, writes, chosen)
		}
		if writes != 0 {
			q := dispatchDecision(t, s)
			if q.Chosen != chosen || s.Projects[e.Project].Slots != 2 {
				t.Fatalf("wrong decision or changed project slots: %+v", q)
			}
		}
		return s
	}
	dispatch(20, 90, 0, "") // No initial empty idle event.
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		x.Put(book.Task{ID: "task", Branch: "branch", Project: e.Project, Role: "teamlead", Status: "queued"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	blocked := dispatch(20, 1, 1, "")
	if row, ok := latestQueueRow(blocked, "task"); !ok || row.Blocked != "quota" {
		t.Fatal("expected quota block", row)
	}
	if err := b.Change(blocked.Last+60_000, "heartbeat", func(x *book.Tx) error {
		x.Put(book.Signal{ID: "pulse", At: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dispatch(20, 1, 0, "") // No timer-based re-emission.
	dispatch(30, 4, 0, "")
	blocked = dispatch(9, 4, 1, "")
	if row, ok := latestQueueRow(blocked, "task"); !ok || row.Blocked != "ram" {
		t.Fatal("expected memory block", row)
	}
	dispatch(8, 90, 0, "") // Quota now sufficient, but RAM still blocks.
	e.Limits.Killed = true
	blocked = dispatch(8, 90, 1, "")
	if row, ok := latestQueueRow(blocked, "task"); !ok || row.Blocked != "stopped" {
		t.Fatal("expected project stop to take precedence over RAM", row)
	}
	dispatch(20, 90, 0, "") // More RAM cannot unblock a stopped project.
	e.Limits.Killed = false
	dispatch(8, 90, 1, "")
	allocated := dispatch(10, 90, 1, "task")
	if grant.Token == "" || allocated.Leases[grant.ID].Token != grant.Token || allocated.Tasks[grant.ID].Status != "running" {
		t.Fatal("missing atomic grant")
	}
	dispatch(20, 60, 1, "") // Empty candidate list, but the slot is held.
	dispatch(25, 50, 0, "")
	if err := b.Change(0, "finish", func(x *book.Tx) error {
		task := x.Tasks[grant.ID]
		task.Status = "done"
		x.Put(task)
		return scheduler.Renew(x, grant, true)
	}); err != nil {
		t.Fatal(err)
	}
	dispatch(25, 50, 1, "") // Same empty ranking; ownership was released.
	dispatch(15, 25, 0, "")
}

func TestPortfolioMultiSlotDecisions(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	e := makeProfileEngine(root, base, b, &profileHarness{}, false)
	p := Portfolio{B: b, Members: []Member{{Engine: &e}}, Limits: e.Limits}
	p.Limits.Slots = 3 // The ready project may use only two of these.
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "peer", Slots: 1})
		x.Put(book.Task{ID: "peer", Project: "peer", Branch: "peer", Role: "teamlead", Status: "queued", Priority: 1})
		for _, id := range []string{"a", "b", "c"} {
			x.Put(book.Task{ID: id, Project: e.Project, Branch: id, Role: "teamlead", Status: "queued", Priority: 2})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := dispatchState(t, b)
	var grants []string
	var snapshots []int64
	if err := p.dispatch(10, func(_ *Engine, l book.Lease) {
		grants = append(grants, l.ID)
		snapshots = append(snapshots, dispatchState(t, b).Last)
	}); err != nil {
		t.Fatal(err)
	}
	s := dispatchState(t, b)
	if !slices.Equal(grants, []string{"a", "b"}) || s.Seq != before.Seq+3 {
		t.Fatalf("want two grants and one blocked decision, got %v in %d writes", grants, s.Seq-before.Seq)
	}
	// Each grant must replay against its own committed leases, not the final set.
	want := []string{"a", "b", ""}
	for i, at := range append(snapshots, s.Last) {
		state, err := b.View(at)
		if err != nil {
			t.Fatal(err)
		}
		q := dispatchDecision(t, state)
		if state.Seq != before.Seq+i+1 || q.Chosen != want[i] || q.Expected != q.Chosen ||
			len(q.Rows) == 0 || q.Rows[0].ID != "peer" || q.Rows[0].Blocked != "stopped" {
			t.Fatalf("unexpected decision at %d: %+v", at, q)
		}
	}
	if row, ok := latestQueueRow(s, "c"); !ok || row.Blocked != "slots" {
		t.Fatal("expected project slot limit", row)
	}
	if err := p.dispatch(20, func(*Engine, book.Lease) { t.Error("overcommit") }); err != nil || dispatchState(t, b).Seq != s.Seq {
		t.Fatal("repeated blocked decision was not suppressed", err)
	}
}

func TestPortfolioQuotaTimerWithoutBookWake(t *testing.T) {
	b := gcBook(t)
	e := gcEngine(t, b, "site")
	if err := b.Change(1, "enroll", func(x *book.Tx) error {
		x.Put(book.Project{ID: e.Project, Slots: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "agy.json")
	p := Portfolio{B: b, Limits: e.Limits, Members: []Member{{Engine: e, Spool: t.TempDir()}}, Probes: map[string]Probe{"agy": {File: file}}}
	synctest.Test(t, func(t *testing.T) {
		write := func(pct int) {
			t.Helper()
			if err := os.WriteFile(file, fmt.Appendf(nil, `{"remaining":{%q:%d}}`, key(agentB), pct), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(file, time.Now(), time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		write(40)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- p.Run(ctx) }()
		synctest.Wait()
		checkQuotaStore(t, b, map[runtime.Seat]int{agentB: 40})
		first := dispatchState(t, b)
		write(75)
		// The pulse and quota writers tick together; allow the store's
		// bounded busy timeout to elapse on the simulated clock.
		synctest.Sleep(QuotaInterval + time.Second)
		select {
		case err := <-done:
			t.Fatalf("portfolio exited before refresh: %v", err)
		default:
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{agentB: 75})
		if s := dispatchState(t, b); s.Seq != first.Seq || s.Last != first.Last || e.quota()[key(agentB)] != 75 {
			t.Fatal("percentage-only refresh missed or woke Book", first.Seq, s.Seq)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

type quotaHoldAdapter struct {
	started, returned chan string
}

func (a quotaHoldAdapter) Call(ctx context.Context, j runtime.Job) (runtime.Result, error) {
	defer func() {
		select {
		case a.returned <- j.ID:
		default:
		}
	}()
	select {
	case a.started <- j.ID:
	case <-ctx.Done():
		return runtime.Result{}, ctx.Err()
	}
	<-ctx.Done()
	return runtime.Result{}, ctx.Err()
}

func TestQuotaTelemetryErrorClassification(t *testing.T) {
	ctx := t.Context()
	for _, err := range []error{
		telemetry.ErrFull, telemetry.ErrBusy, telemetry.ErrCorrupt,
		telemetry.ErrGeneration, telemetry.ErrDuplicate, telemetry.ErrInvalid,
		telemetry.ErrUnavailable, telemetry.ErrClosed, telemetry.ErrReadOnly,
		fmt.Errorf("wrapped: %w", telemetry.ErrBusy),
		fmt.Errorf("wrapped: %w", telemetry.ErrDuplicate),
	} {
		if code, ok := quotaErrorCode(ctx, err); !ok || !errors.Is(err, code) {
			t.Fatalf("%v classified as %v, ok=%v", err, code, ok)
		}
	}
	if code, ok := quotaErrorCode(ctx, context.DeadlineExceeded); !ok || code != context.DeadlineExceeded {
		t.Fatalf("live deadline classified as %v, ok=%v", code, ok)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if code, ok := quotaErrorCode(canceled, context.DeadlineExceeded); ok || code != nil {
		t.Fatalf("parent deadline classified as %v, ok=%v", code, ok)
	}
	if code, ok := quotaErrorCode(ctx, context.Canceled); ok || code != nil {
		t.Fatalf("canceled classified as %v, ok=%v", code, ok)
	}
	if code, ok := quotaErrorCode(ctx, errors.New("book fault")); ok || code != nil {
		t.Fatalf("book fault classified as %v, ok=%v", code, ok)
	}
	if code, ok := quotaErrorCode(ctx, errors.New("unsafe telemetry sidecar")); ok || code != nil {
		t.Fatalf("untyped sidecar error classified as %v, ok=%v", code, ok)
	}
}

func TestPortfolioRunDegradesOnQuotaTelemetryOutage(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}} {
		if _, err := runtime.Git(repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	b, err := book.Open(filepath.Join(dir, "data", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	dataDir, err := b.PinnedDir()
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dataDir, "quota.key")
	if err := os.WriteFile(keyPath, bytes.Repeat([]byte{7}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	// Startup store outage: telemetry.db is a directory so opening it fails.
	storePath := filepath.Join(dataDir, "telemetry.db")
	if err := os.Mkdir(storePath, 0700); err != nil {
		t.Fatal(err)
	}
	feed := filepath.Join(dir, "agy.json")
	writeFeed := func(pct int) {
		t.Helper()
		if err := os.WriteFile(feed, fmt.Appendf(nil, `{"Remaining":{%q:%d}}`, key(agentB), pct), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(feed, time.Now(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	adapter := quotaHoldAdapter{started: make(chan string, 1), returned: make(chan string, 1)}
	e := &Engine{B: b, Adapter: adapter, Policy: Policy{
		Project: "p", Repo: repo, Root: dir, Home: dir, Machine: "m", Defaults: true,
		L1Cmd: "true", Seats: []runtime.Seat{agentB}, QuotaFile: filepath.Join(dir, "caps.json"),
		Limits: scheduler.Limits{Slots: 1, SlotMiB: 1},
	}}
	if err := b.Change(1, "intake", func(x *book.Tx) error {
		x.Put(book.Project{ID: "p", Slots: 1})
		_, err := x.Intake("p", "sample", "done", "", 2)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const every = 500 * time.Millisecond
	p := Portfolio{B: b, Limits: e.Limits, Probes: map[string]Probe{"agy": {File: feed}}, Members: []Member{{Engine: e, Spool: t.TempDir()}}, quotaEvery: every}
	writeFeed(40)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	alive := func(phase string) {
		t.Helper()
		select {
		case err := <-done:
			t.Fatalf("portfolio exited during %s: %v", phase, err)
		default:
		}
	}
	notCanceled := func(phase string) {
		t.Helper()
		select {
		case job := <-adapter.returned:
			t.Fatalf("%s: worker %s was cancelled", phase, job)
		default:
		}
	}
	inFlight := func(phase string, token string) book.Lease {
		t.Helper()
		alive(phase)
		s := dispatchState(t, b)
		var live []book.Lease
		for _, l := range s.Leases {
			if l.Token != "" {
				live = append(live, l)
			}
		}
		if len(live) != 1 {
			t.Fatalf("%s: active leases=%d state=%+v", phase, len(live), s.Leases)
		}
		if status := s.Tasks[live[0].ID].Status; status != "running" {
			t.Fatalf("%s: task %s status %q", phase, live[0].ID, status)
		}
		if token != "" && live[0].Token != token {
			t.Fatalf("%s: lease token changed", phase)
		}
		notCanceled(phase)
		return live[0]
	}
	// Startup outage must degrade to empty quota without stopping Run.
	time.Sleep(2 * every)
	alive("startup store outage")
	if q := e.quota(); len(q) != 0 {
		t.Fatalf("startup store outage granted quota: %v", q)
	}
	// Recover the store: the next tick accepts quota and launches a worker.
	if err := os.Remove(storePath); err != nil {
		t.Fatal(err)
	}
	waitFor("startup recovery quota", func() bool { return e.quota()[key(agentB)] == 40 })
	select {
	case <-adapter.started:
	case err := <-done:
		t.Fatalf("portfolio exited before worker start: %v", err)
	case <-time.After(5 * time.Second):
		s := dispatchState(t, b)
		t.Fatalf("worker did not start after quota recovery: leases=%+v questions=%+v", s.Leases, s.Questions)
	}
	lease := inFlight("startup recovery", "")
	// Break quota.key while the worker is active: refresh fails closed
	// (ErrUnavailable) while Run and the in-flight worker stay alive.
	if err := os.Chmod(keyPath, 0644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * every)
	alive("refresh outage")
	if q := e.quota(); len(q) != 0 {
		t.Fatalf("refresh outage did not fail closed: %v", q)
	}
	inFlight("refresh outage", lease.Token)
	// Restore the key and update the probe: the next tick recovers cleanly.
	if err := os.Chmod(keyPath, 0600); err != nil {
		t.Fatal(err)
	}
	writeFeed(65)
	waitFor("refresh recovery quota", func() bool { return e.quota()[key(agentB)] == 65 })
	time.Sleep(2 * every)
	alive("refresh recovery")
	inFlight("refresh recovery", lease.Token)
	// An untyped sidecar error from ReplaceQuota must degrade instead of
	// terminating Portfolio.Run, and must remain fail-closed while the
	// corrupted sidecar path persists.
	walPath := storePath + "-wal"
	if _, err := os.Stat(walPath); err != nil {
		t.Fatalf("telemetry WAL sidecar missing: %v", err)
	}
	if err := os.Rename(walPath, walPath+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(walPath, 0700); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * every)
	alive("untyped sidecar outage")
	if !p.quotaDegraded.Load() {
		t.Fatal("untyped sidecar outage did not mark quota degraded")
	}
	if q := e.quota(); len(q) != 0 {
		t.Fatalf("untyped sidecar outage did not fail closed: %v", q)
	}
	inFlight("untyped sidecar outage", lease.Token)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("portfolio did not stop after cancel")
	}
	t.Run("ErrDuplicate", func(t *testing.T) {
		dir := t.TempDir()
		repo := filepath.Join(dir, "repo")
		if err := os.Mkdir(repo, 0700); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}} {
			if _, err := runtime.Git(repo, args...); err != nil {
				t.Fatal(err)
			}
		}
		b, err := book.Open(filepath.Join(dir, "data", "book.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		dataDir, err := b.PinnedDir()
		if err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(time.Hour)
		store, err := telemetry.OpenStoreWithOptions(filepath.Join(dataDir, "telemetry.db"), telemetry.StoreOptions{
			Generation: "", Now: func() time.Time { return future },
		})
		if err != nil {
			t.Fatal(err)
		}
		pct := 40
		if err := store.ReplaceQuota(t.Context(), map[runtime.Seat]telemetry.QuotaObservation{
			agentB: {AtMs: future.UnixMilli(), Remaining: &pct},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		feed := filepath.Join(dir, "agy.json")
		if err := os.WriteFile(feed, fmt.Appendf(nil, `{"Remaining":{%q:%d}}`, key(agentB), 40), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(feed, time.Now(), time.Now()); err != nil {
			t.Fatal(err)
		}
		adapter := quotaHoldAdapter{started: make(chan string, 1), returned: make(chan string, 1)}
		e := &Engine{B: b, Adapter: adapter, Policy: Policy{
			Project: "p", Repo: repo, Root: dir, Home: dir, Machine: "m", Defaults: true,
			L1Cmd: "true", Seats: []runtime.Seat{agentB}, QuotaFile: filepath.Join(dir, "caps.json"),
			Limits: scheduler.Limits{Slots: 1, SlotMiB: 1},
		}}
		if err := b.Change(1, "intake", func(x *book.Tx) error {
			x.Put(book.Project{ID: "p", Slots: 1})
			_, err := x.Intake("p", "sample", "done", "", 2)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		const every = 300 * time.Millisecond
		p := Portfolio{B: b, Limits: e.Limits, Probes: map[string]Probe{"agy": {File: feed}}, Members: []Member{{Engine: e, Spool: t.TempDir()}}, quotaEvery: every}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- p.Run(ctx) }()
		time.Sleep(2 * every)
		select {
		case err := <-done:
			t.Fatalf("portfolio exited on ErrDuplicate: %v", err)
		default:
		}
		if !p.quotaDegraded.Load() {
			t.Fatal("ErrDuplicate did not mark quota degraded")
		}
		if q := e.quota(); len(q) != 0 {
			t.Fatalf("ErrDuplicate did not fail closed: %v", q)
		}
		select {
		case job := <-adapter.started:
			t.Fatalf("ErrDuplicate admitted worker %s", job)
		default:
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("portfolio did not stop after cancel")
		}
	})
}

func TestPortfolioSuppressesStaleQuotaAfterFailedRefresh(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}} {
		if _, err := runtime.Git(repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	b, err := book.Open(filepath.Join(dir, "data", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	dataDir, err := b.PinnedDir()
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dataDir, "quota.key")
	feed := filepath.Join(dir, "agy.json")
	adapter := quotaHoldAdapter{started: make(chan string, 2), returned: make(chan string, 2)}
	e := &Engine{B: b, Adapter: adapter, Policy: Policy{
		Project: "p", Repo: repo, Root: dir, Home: dir, Machine: "m", Defaults: true,
		L1Cmd: "true", Seats: []runtime.Seat{agentB}, QuotaFile: filepath.Join(dir, "caps.json"),
		Limits: scheduler.Limits{Slots: 2, SlotMiB: 2},
	}}
	if err := b.Change(1, "intake", func(x *book.Tx) error {
		x.Put(book.Project{ID: "p", Slots: 2})
		_, err := x.Intake("p", "first", "done", "", 2)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(feed, fmt.Appendf(nil, `{"Remaining":{%q:%d}}`, key(agentB), 40), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(feed, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	const every = 6 * time.Second
	p := Portfolio{B: b, Limits: e.Limits, Probes: map[string]Probe{"agy": {File: feed}}, Members: []Member{{Engine: e, Spool: t.TempDir()}}, quotaEvery: every}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	alive := func(phase string) {
		t.Helper()
		select {
		case err := <-done:
			t.Fatalf("portfolio exited during %s: %v", phase, err)
		default:
		}
	}
	waitFor("initial quota", func() bool { return e.quota()[key(agentB)] == 40 && !p.quotaDegraded.Load() })
	var firstID string
	select {
	case firstID = <-adapter.started:
	case err := <-done:
		t.Fatalf("portfolio exited before first worker start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("first task not started: %+v", dispatchState(t, b).Leases)
	}
	// Fail the next refresh before quota.key rotation: the previous key and
	// signed rows stay readable on disk.
	if err := os.Chmod(keyPath, 0644); err != nil {
		t.Fatal(err)
	}
	waitFor("degraded after failed refresh", p.quotaDegraded.Load)
	// Restore the key while no successful refresh has happened yet, so a
	// direct read would recover the stale 40% observation.
	if err := os.Chmod(keyPath, 0600); err != nil {
		t.Fatal(err)
	}
	if q := e.quota(); q[key(agentB)] != 40 {
		t.Fatalf("stale observation not readable: %v", q)
	}
	if err := b.Change(0, "queue", func(x *book.Tx) error {
		_, err := x.Intake("p", "second", "done", "", 2)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// At least one dispatch tick must observe the queued task while degraded,
	// well before the next successful quota refresh.
	time.Sleep(2 * time.Second)
	alive("degraded stale quota")
	if !p.quotaDegraded.Load() {
		t.Fatal("quota degradation cleared without a successful refresh")
	}
	select {
	case job := <-adapter.started:
		t.Fatalf("stale quota admitted queued task %s", job)
	default:
	}
	select {
	case job := <-adapter.returned:
		t.Fatalf("in-flight worker %s was interrupted", job)
	default:
	}
	// The next successful refresh clears degradation and admits the queued task.
	select {
	case job := <-adapter.started:
		if job == firstID {
			t.Fatalf("first task started twice: %s", job)
		}
	case err := <-done:
		t.Fatalf("portfolio exited before recovered dispatch: %v", err)
	case <-time.After(8 * time.Second):
		t.Fatalf("queued task not dispatched after recovery: quota=%v leases=%+v", e.quota(), dispatchState(t, b).Leases)
	}
	if p.quotaDegraded.Load() {
		t.Fatal("degradation not cleared after successful refresh")
	}
	select {
	case job := <-adapter.returned:
		t.Fatalf("in-flight worker %s was interrupted", job)
	default:
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("portfolio did not stop after cancel")
	}
}

func TestPortfolioDegradedBetweenSlotsStopsSecondLease(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	e := makeProfileEngine(root, base, b, &profileHarness{}, false)
	e.Seats = []runtime.Seat{agentB}
	e.Limits.Slots, e.Limits.SlotMiB = 2, 10
	e.Limits.Quota = map[string]int{key(agentB): 40}
	p := Portfolio{B: b, Members: []Member{{Engine: &e}}, Limits: e.Limits}
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		for _, id := range []string{"a", "b"} {
			x.Put(book.Task{ID: id, Project: e.Project, Branch: id, Role: "teamlead", Status: "queued", Priority: 2})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var grants []string
	if err := p.dispatch(100, func(_ *Engine, l book.Lease) {
		grants = append(grants, l.ID)
		p.quotaDegraded.Store(true)
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(grants, []string{"a"}) {
		t.Fatalf("degraded mid-pass still admitted second lease: %v", grants)
	}
	s := dispatchState(t, b)
	if s.Tasks["a"].Status != "running" || s.Tasks["b"].Status != "queued" {
		t.Fatalf("unexpected task states after degradation: %+v", s.Tasks)
	}
	p.quotaDegraded.Store(false)
	if err := p.dispatch(100, func(_ *Engine, l book.Lease) {
		grants = append(grants, l.ID)
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(grants, []string{"a", "b"}) {
		t.Fatalf("second lease not admitted after recovery: %v", grants)
	}
}

func TestPortfolioProviderRefresh(t *testing.T) {
	root := t.TempDir()
	b, err := book.Open(filepath.Join(root, "data", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	dev := runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}
	oc := runtime.Seat{Provider: "opencode", Family: "openai", Model: "gpt-6.3-astra"}
	sources := map[string]Probe{}
	fixture := func(name, data string) string {
		file := filepath.Join(root, name)
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		sources[name] = Probe{File: file}
		return file
	}
	codex := fixture("codex", `{"Headers":{"codex/gpt-6.3-astra":{"X-Codex-Primary-Used-Percent":"12","X-Codex-Secondary-Used-Percent":"73"}}}`)
	fixture("agy", `{"command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"remaining_fraction":0.86},{"remaining_fraction":0.79}]}]}}}`)
	fixture("devin", `{"devin":{"status":"ok","windows":[{"usedPercent":7},{"usedPercent":11.5}]}}`)
	fixture("opencode", `{"usage":{"weekly":{"percent":17},"monthly":{"percent":31}}}`)
	c := Collector{Book: b, Probes: sources, Seats: []runtime.Seat{agentA, agentB, dev, oc, dev}}
	e := Engine{B: b, Policy: Policy{Seats: c.Seats, QuotaFile: filepath.Join(root, "expired")}}
	if QuotaInterval != 120*time.Second || c.Refresh(t.Context()) != nil {
		t.Fatal("refresh")
	}
	checkQuotaStore(t, b, map[runtime.Seat]int{agentA: 27, agentB: 79, dev: 88, oc: 69})
	q := e.quota()
	if q[key(agentA)] != 27 || q[key(agentB)] != 79 || q[key(dev)] != 88 || q[key(oc)] != 69 {
		t.Fatal(q)
	}
	stale := time.Now().Add(-8 * time.Minute)
	if err = os.Chtimes(codex, stale, stale); err != nil {
		t.Fatal(err)
	}
	fixture("agy", `{"Remaining":{"agy/gemini-4-neon":42}}`)
	if err = c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	q = e.quota()
	s, _ := b.View(0)
	change := s.Signals["probe_change:codex"].At
	if _, known := q[key(agentA)]; known || q[key(agentB)] != 42 || s.Signals["probe:codex"].Ref != "QUOTA_UNAVAILABLE" || change == 0 {
		t.Fatal("stale provider still routable or healthy provider lost", q)
	}
	checkQuotaStore(t, b, map[runtime.Seat]int{agentA: -1, agentB: 42, dev: 88, oc: 69})
	before := s.Seq
	if err = c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, _ = b.View(0)
	if s.Signals["probe_change:codex"].At != change || s.Seq != before {
		t.Fatal("unchanged refresh wrote to Book")
	}
	if err = b.Change(0, "rate_limited", func(x *book.Tx) error {
		x.Put(book.Signal{ID: "quota:" + key(agentB), Kind: "quota", Ref: "0", At: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	q = e.quota()
	if _, ok := q[key(agentA)]; ok || q[key(agentB)] != 0 {
		t.Fatal("stale quota or lost limit", q)
	}
}

func TestUsageFormats(t *testing.T) {
	now := time.Now()
	for _, f := range []struct {
		provider, raw string
		want          int
	}{
		{"opencode", `{"rollingUsage":{"usagePercent":85},"weeklyUsage":{"usagePercent":64}}`, 15},
		{"devin", `{"status":"ok","windows":[{"usedPercent":100}]}`, 0},
		{"devin", `{"quotaPct":90}`, 10},
		{"devin", `{"status":"unauthenticated","windows":[{"usedPercent":0}]}`, -1},
		{"devin", `{"windows":[{"usedPercent":7,"resetsAt":"2020-01-01T01:00:00Z"}]}`, -1},
		{"devin", `{"windows":[{"usedPercent":-1}]}`, -1},
		{"opencode", `{"usage":{"weekly":{"percent":104}}}`, -1},
		{"opencode", `{"usage":{"daily":{"percent":0}}}`, -1},
		{"devin", `{"tokens":300,"minutes":230}`, -1},
	} {
		v, ok := usagePercent([]byte(f.raw), f.provider, now)
		if ok != (f.want >= 0) || ok && v != f.want {
			t.Error(f.provider, f.raw, v, ok)
		}
	}
	ctx := t.Context()
	for _, cmd := range []string{"exit 2", "head -c 1048580 /dev/zero"} {
		if _, ok := readProbe(ctx, Probe{Command: "/bin/sh", Args: []string{"-c", cmd}}); ok {
			t.Fatal("invalid probe")
		}
	}
	if data, ok := readProbe(ctx, Probe{Command: "/usr/bin/printf", Args: []string{"42"}}); !ok || strings.TrimSpace(string(data)) != "42" {
		t.Fatal("command")
	}
}

func TestRoleQuotaAdmission(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}} {
		if _, err := runtime.Git(root, args...); err != nil {
			t.Fatal(err)
		}
	}
	b, err := book.Open(filepath.Join(root, "data", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	limits := scheduler.Limits{Slots: 3, SlotMiB: 1}
	e := &Engine{B: b, Adapter: make(blocked, 1), Policy: Policy{
		Project: "lab", Repo: root, Root: root, Home: root, Machine: "lab", L1Cmd: "go test ./...", Limits: limits,
		Seats:         []runtime.Seat{agentA, agentB},
		RoleProviders: map[string][]string{"teamlead": {"agy"}, "worker": {"codex"}, "critic": {"agy"}},
	}}
	p := Portfolio{B: b, Limits: limits, Members: []Member{{Engine: e}}}
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "lab", Slots: 3})
		for i, role := range []string{"worker", "release", "teamlead"} {
			x.Put(book.Task{ID: role, Project: "lab", Role: role, Status: "queued", Branch: "df3/" + role, Priority: i + 1})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dispatch := func(a, b int, want ...string) {
		t.Helper()
		e.Limits.Quota = map[string]int{key(agentA): a, key(agentB): b}
		var got []string
		err := p.dispatch(10, func(_ *Engine, l book.Lease) { got = append(got, l.ID) })
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("quota %d/%d got %v want %v, err %v", a, b, got, want, err)
		}
	}
	dispatch(50, 0)
	dispatch(0, 94, "teamlead")
	e.RoleProviders["critic"] = []string{"codex"}
	dispatch(50, 94)
	e.RoleProviders["worker"] = []string{"codex", "agy"}
	dispatch(50, 94, "worker", "release")
	if seat, err := e.routeWorker(key(agentA), e.quota(), nil); err != nil || seat != agentB {
		t.Fatal("preferred worker would have no independent critic", seat, err)
	}
}

func TestNoImplicitUsageBridge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("HOME", dir)
	if err := os.WriteFile(filepath.Join(dir, "bb"), []byte("#!/bin/sh\necho 75\n"), 0700); err != nil {
		t.Fatal(err)
	}
	c := Collector{Seats: []runtime.Seat{{Provider: "devin", Family: "devin", Model: "swe-2.1"}}}
	if len(c.collect(t.Context(), "devin")) != 0 {
		t.Fatal("missing provider feed acquired unrelated quota")
	}
}
