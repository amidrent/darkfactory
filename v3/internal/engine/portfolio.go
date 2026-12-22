package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/telemetry"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

type Member struct {
	Engine *Engine
	Spool  string
}
type Portfolio struct {
	B       *book.Book
	Members []Member
	Limits  scheduler.Limits
	Probes  map[string]Probe
	Stop    string
	pulses  pulseWriter
	// quotaEvery overrides QuotaInterval for deterministic tests.
	quotaEvery time.Duration
	// quotaDegraded suppresses quota admission until a complete refresh
	// succeeds; stale pre-failure observations remain readable on disk.
	quotaDegraded atomic.Bool
}

func stopped(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return !os.IsNotExist(err)
}
func (p *Portfolio) validate() error {
	if p.B == nil || len(p.Members) == 0 || p.Limits.Slots < 1 || p.Limits.SlotMiB < 1 {
		return fault.New("FLEET_LIMITS", "Set slots, memory_per_slot_mib and at least one project")
	}
	ids := map[string]bool{}
	repos := map[string]bool{}
	for _, m := range p.Members {
		e := m.Engine
		if e == nil || e.B != p.B || ids[e.Project] || repos[e.Repo] || !filepath.IsAbs(m.Spool) {
			return fault.New("FLEET_MEMBER", "Each project needs a distinct repository and ID, an absolute spool and the common Book")
		}
		if err := e.Validate(); err != nil {
			return err
		}
		ids[e.Project], repos[e.Repo] = true, true
		e.globalStop = p.Stop
	}
	return nil
}

// Exclude stopped and temporarily unavailable projects from this pass without
// modifying the registered slot counts or the scheduler's priority algorithm.
func (p *Portfolio) dispatch(free int, launch func(*Engine, book.Lease)) error {
	l := p.Limits
	var err error
	l.BookDir, err = p.B.PinnedDir()
	if err != nil {
		return err
	}
	l.Killed = l.Killed || stopped(p.Stop)
	l.FreeMiB = free
	l.Quota = map[string]int{}
	ready := map[string]*Engine{}
	quotas := map[string]map[string]int{}
	for _, m := range p.Members {
		e := m.Engine
		if e.stopped() {
			continue
		}
		if err := e.intake(); err != nil {
			if fail := p.B.Change(0, "intake_error", func(x *book.Tx) error {
				key := "intake_error:" + e.Project
				prev := x.Signals[key]
				if prev.At > x.At-120000 {
					return nil
				}
				x.Put(book.Signal{ID: key, Kind: "intake_error", At: x.At, Ref: fault.Text(err, "GIT_BASE · Check repository and configured base branch")})
				return nil
			}); fail != nil {
				return fail
			}
			continue
		}
		q := map[string]int{}
		if !p.quotaDegraded.Load() {
			q = e.quota()
		}
		maps.Copy(l.Quota, q)
		ready[e.Project], quotas[e.Project] = e, q
	}
	// Pass-local availability belongs in the ranked rows, not in the
	// registered slot limits used to reconstruct the decision on replay.
	l.ProjectReady = func(project string) bool { return ready[project] != nil }
	l.Stage3Ready = func(s book.State, t book.Task) bool {
		e := ready[t.Project]
		if e == nil {
			for _, m := range p.Members {
				if m.Engine.Project == t.Project {
					e = m.Engine
					break
				}
			}
		}
		if e == nil {
			return CanExecuteCodeTask(s, t, 0)
		}
		return CanExecuteCodeTask(s, t, e.Stage3CutoverAt)
	}
	l.QuotaReady = func(t book.Task) bool {
		if p.quotaDegraded.Load() {
			return false
		}
		e := ready[t.Project]
		if e == nil {
			return false
		}
		q := quotas[t.Project]
		switch t.Role {
		case "teamlead":
			_, err := runtime.Route(e.pool("teamlead"), q)
			return err == nil
		case "worker", "release", "recovery":
			_, err := e.routeWorkerForTask(t, q, nil)
			return err == nil
		}
		return false
	}
	for range l.Slots {
		var lease book.Lease
		err := p.B.Change(0, "dispatch", func(x *book.Tx) error {
			step := l
			if p.quotaDegraded.Load() {
				step.Quota = map[string]int{}
			}
			var err error
			lease, err = scheduler.Tick(x, step, "")
			return err
		})
		if err != nil {
			return err
		}
		if lease.ID == "" {
			break
		}
		e := ready[lease.Project]
		if e == nil {
			return fault.New("FLEET_LEASE", "Lease project is no longer registered")
		}
		launch(e, lease)
	}
	return nil
}
func (p *Portfolio) pulse() error {
	return p.pulses.tick(p.B, p.Members, time.Now().UnixMilli())
}

// quotaRunner owns the portfolio quota writer. Telemetry is advisory
// infrastructure: losing it must degrade quota capacity to empty without
// stopping supervision, reconciliation or active workers.
type quotaRunner struct {
	book          *book.Book
	probes        map[string]Probe
	seats         []runtime.Seat
	store         *telemetry.Store
	degradedState *atomic.Bool
}

func quotaErrorCode(ctx context.Context, err error) (error, bool) {
	if err == nil {
		return nil, false
	}
	for _, known := range []error{
		telemetry.ErrFull, telemetry.ErrBusy, telemetry.ErrCorrupt,
		telemetry.ErrGeneration, telemetry.ErrDuplicate, telemetry.ErrInvalid,
		telemetry.ErrUnavailable, telemetry.ErrReadOnly,
	} {
		if errors.Is(err, known) {
			return known, true
		}
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return context.DeadlineExceeded, true
	}
	return nil, false
}

func (q *quotaRunner) releaseStore() {
	if q.store == nil {
		return
	}
	if err := q.store.Close(); err != nil {
		log.Print("TELEMETRY_UNAVAILABLE: quota store close failed")
	}
	q.store = nil
}

func (q *quotaRunner) close() {
	q.releaseStore()
}

func (q *quotaRunner) degraded(code error) {
	if normalized, ok := quotaErrorCode(context.Background(), code); ok {
		code = normalized
	} else {
		code = telemetry.ErrUnavailable
	}
	if q.degradedState != nil {
		q.degradedState.Store(true)
	}
	log.Printf("%s: quota telemetry degraded; retrying on the next tick", code)
	// Keep pending loss accounting on transient failures. Release a broken
	// handle so a recovered store can be opened on the next tick.
	if q.store != nil && code != telemetry.ErrFull && code != telemetry.ErrBusy &&
		code != telemetry.ErrInvalid && code != telemetry.ErrDuplicate && !errors.Is(code, context.DeadlineExceeded) {
		q.releaseStore()
	}
}

// refresh returns only durable Book failures or parent context errors.
// Operational telemetry failures degrade quota capacity to empty while the
// portfolio loop keeps running.
func (q *quotaRunner) refresh(ctx context.Context) error {
	if q.store == nil {
		store, err := openQuotaStore(q.book)
		if err != nil {
			var bookErr *quotaRefreshBookError
			if errors.As(err, &bookErr) {
				return bookErr.err
			}
			if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				return err
			}
			// Opening the telemetry store only touches telemetry files;
			// any other failure is an unavailable store, not a Book fault.
			q.degraded(err)
			return nil
		}
		q.store = store
	}
	c := Collector{Book: q.book, Telemetry: q.store, Probes: q.probes, Seats: q.seats}
	if err := c.Refresh(ctx); err != nil {
		var bookErr *quotaRefreshBookError
		if errors.As(err, &bookErr) {
			return bookErr.err
		}
		if errors.Is(err, context.Canceled) || (ctx.Err() != nil && errors.Is(err, context.DeadlineExceeded)) {
			return err
		}
		// Telemetry failures, including untyped filesystem or sidecar errors,
		// are advisory degradation rather than fatal Portfolio.Run errors.
		q.degraded(err)
		return nil
	}
	if q.degradedState != nil {
		q.degradedState.Store(false)
	}
	return nil
}

// GC is best effort: a failed snapshot or repository inspection can wait for
// the next pass and must not stop dispatch for other projects.
func (p *Portfolio) pruneWorktrees(ctx context.Context) {
	if p.Limits.Killed || stopped(p.Stop) {
		return
	}
	s, err := p.B.View(0)
	if err != nil {
		return
	}
	for _, m := range p.Members {
		if ctx.Err() != nil {
			return
		}
		if !m.Engine.stopped() {
			_, _ = m.Engine.PruneWorktrees(s)
		}
	}
}

func (p *Portfolio) Run(parent context.Context) error {
	if err := p.validate(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	p.quotaDegraded.Store(false)
	quota := &quotaRunner{book: p.B, probes: p.Probes, degradedState: &p.quotaDegraded}
	for _, m := range p.Members {
		quota.seats = append(quota.seats, m.Engine.Seats...)
	}
	// The quota store is closed only after all refreshes and workers stopped.
	defer quota.close()
	defer p.pulses.close()
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	wake := make(chan struct{}, 1)
	fail := make(chan error, 1)
	notify := func(err error) {
		if err != nil && ctx.Err() == nil {
			select {
			case fail <- err:
			default:
			}
			return
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	launch := func(e *Engine, l book.Lease) {
		e.active.Store(l.Token, true)
		wg.Go(func() { defer e.active.Delete(l.Token); notify(e.work(ctx, l)) })
	}
	if err := quota.refresh(ctx); err != nil {
		return err
	}
	p.pruneWorktrees(ctx)
	wg.Go(func() {
		timer := time.NewTicker(WorktreeGCInterval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				p.pruneWorktrees(ctx)
			}
		}
	})
	quotaEvery := p.quotaEvery
	if quotaEvery <= 0 {
		quotaEvery = QuotaInterval
	}
	wg.Go(func() {
		timer := time.NewTicker(quotaEvery)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			notify(quota.refresh(ctx))
		}
	})
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var last time.Time
	var deadline <-chan time.Time
	previous := -1
	for {
		pulse := time.Since(last) >= pulseInterval
		n, err := p.B.Watermark()
		if err != nil {
			return err
		}
		if pulse || n != previous {
			if pulse {
				last = time.Now()
				if err = p.pulse(); err != nil {
					return err
				}
			}
			_, free := telemetry.Memory()
			if err = p.dispatch(int(free), launch); err != nil {
				return err
			}
			deadline = nil
			enabled := map[string]bool{}
			for _, m := range p.Members {
				if e := m.Engine; e.Defaults && !e.stopped() {
					enabled[e.Project] = true
				}
			}
			if len(enabled) > 0 {
				s, readErr := p.B.View(0)
				if readErr != nil {
					return readErr
				}
				var next int64
				for _, q := range s.Questions {
					if q.Status == "open" && enabled[q.Project] && q.Auto != nil && *q.Auto > s.Last && (next == 0 || *q.Auto < next) {
						next = *q.Auto
					}
				}
				if next != 0 {
					deadline = time.After(time.Until(time.UnixMilli(next)))
				}
			}
			previous = n
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-fail:
			return err
		case <-tick.C:
		case <-deadline:
			previous = -1
		case <-wake:
			previous = -1
		}
	}
}
