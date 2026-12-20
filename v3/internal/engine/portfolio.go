package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/telemetry"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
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
		q := e.quota()
		maps.Copy(l.Quota, q)
		ready[e.Project], quotas[e.Project] = e, q
	}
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
			original := x.Projects
			x.Projects = maps.Clone(original)
			defer func() { x.Projects = original }()
			for id, project := range x.Projects {
				if ready[id] == nil {
					project.Slots = 0
					x.Projects[id] = project
				}
			}
			if len(x.Queues) > 0 {
				var recent book.Queue
				for _, q := range x.Queues {
					if q.At > recent.At {
						recent = q
					}
				}
				if recent.Chosen == "" && recent.Killed == l.Killed && recent.At > x.At-14000 && maps.Equal(recent.Quota, l.Quota) {
					rows := scheduler.Rank(x.State, l)
					if slices.EqualFunc(rows, recent.Rows, func(a, b book.Candidate) bool {
						return a.ID == b.ID && a.Blocked == b.Blocked && a.Priority == b.Priority && a.Boost == b.Boost && a.Recovery == b.Recovery && slices.Equal(a.Needs, b.Needs)
					}) {
						return nil
					}
				}
			}
			var err error
			lease, err = scheduler.Tick(x, l, "")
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
	for _, m := range p.Members {
		if err := runtime.Atomic(filepath.Join(m.Spool, "heartbeat"), []byte(fmt.Sprint(time.Now().UnixMilli()))); err != nil {
			return fault.Wrap("HEARTBEAT", "Cannot write the project heartbeat", err)
		}
		if err := m.Engine.Reconcile(m.Spool); err != nil {
			return err
		}
	}
	return p.B.Change(0, "heartbeat", func(x *book.Tx) error {
		for _, m := range p.Members {
			k := "pulse:" + m.Engine.Project
			if v := x.Signals[k]; v.At > 0 && x.At-v.At > 30000 {
				x.Put(book.Signal{ID: fmt.Sprintf("miss:%s:%d", m.Engine.Project, x.At), Kind: "miss", At: x.At, Ref: m.Engine.Project})
			}
			x.Put(book.Signal{ID: k, Kind: "pulse", At: x.At})
		}
		return nil
	})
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
	collector := Collector{Book: p.B, Probes: p.Probes}
	for _, m := range p.Members {
		collector.Seats = append(collector.Seats, m.Engine.Seats...)
	}
	if err := collector.Refresh(ctx); err != nil {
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
	wg.Go(func() {
		timer := time.NewTicker(QuotaInterval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			notify(collector.Refresh(ctx))
		}
	})
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var last time.Time
	var deadline <-chan time.Time
	previous := -1
	for {
		pulse := time.Since(last) >= 15*time.Second
		n, err := p.B.Watermark()
		if err != nil {
			return err
		}
		if pulse || n != previous {
			if pulse {
				if err = p.pulse(); err != nil {
					return err
				}
				last = time.Now()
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
