package engine

import (
	"context"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"encoding/binary"
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"slices"
	"sync"
	"time"
)

const renewInterval = 8 * time.Second

// One guard per dispatch, shared by both review branches. Never hold mu over
// an adapter call: the call must be cancellable while renewal is in progress.
type leaseGuard struct {
	mu       sync.Mutex
	bound    book.Lease // last committed grant or run binding, not a clock
	last     time.Time
	deadline time.Time
	cancel   context.CancelCauseFunc
	timer    *time.Timer
	pin      *os.File
	calls    int
	closed   bool
}

func (e *Engine) now() time.Time {
	if e.leaseClock != nil {
		return e.leaseClock()
	}
	return time.Now()
}

func sameBinding(a, b book.Lease) bool {
	return a.ID == b.ID && a.Project == b.Project && a.Branch == b.Branch &&
		a.Until == b.Until && a.Run == b.Run && slices.Equal(a.Runs, b.Runs)
}

// The project spool flock is the exclusive controller lock. Also advertise
// in-flight work across Book handles, so even a competing recovery process
// with a different spool cannot mistake a paused writer for a dead one.
// A Linux OFD read lock on the private directory needs no sidecar, conflicts
// with neither SQLite nor flock, and disappears on process death. GETLK asks
// whether a *write* would conflict with another description's read pin.
func (e *Engine) writerPin(dir, id string, claim bool) (*os.File, error) {
	if dir == "" {
		return nil, book.ErrDenied
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256([]byte(id))
	lock := unix.Flock_t{Start: int64(binary.BigEndian.Uint64(h[:]) >> 1), Len: 1, Type: unix.F_RDLCK}
	if claim {
		err = unix.FcntlFlock(f.Fd(), unix.F_OFD_SETLK, &lock)
	}
	if err == nil {
		lock.Type = unix.F_WRLCK
		err = unix.FcntlFlock(f.Fd(), unix.F_OFD_GETLK, &lock)
		if err == nil && lock.Type != unix.F_UNLCK {
			err = book.ErrDenied
		}
	}
	if err != nil || !claim {
		f.Close()
		return nil, err
	}
	return f, nil
}

// The CLI holds the exclusive project spool flock for the lifetime of work.
// Consume only the local scheduler handoff, never a row read back on restart.
func (a *attempt) own(s book.State) error {
	g := &a.lease
	l := a.l
	v := s.Leases[l.ID]
	if l.ID == "" || l.ID != a.t.ID || l.Project != a.Project || l.Project != a.t.Project || l.Branch != a.t.Branch ||
		l.Token == "" || v.Token != l.Token || !sameBinding(l, v) {
		return book.ErrDenied
	}
	deadline, err := scheduler.TakeGrant(l)
	if err != nil {
		return err
	}
	dir := a.holdBook
	if dir == "" {
		if dir, err = a.B.PinnedDir(); err != nil {
			return err
		}
	}
	g.pin, err = a.writerPin(dir, l.ID, true)
	if err != nil {
		return err
	}
	scheduler.HoldTask(dir, l.Project, l.ID)
	a.holdBook, a.held = dir, true
	// Run and Portfolio mark the grant active before launching the goroutine.
	// Synchronous callers can also claim a just-committed dispatch directly.
	if _, loaded := a.active.LoadOrStore(l.Token, g); loaded && !a.active.CompareAndSwap(l.Token, true, g) {
		a.closePin()
		return book.ErrDenied
	}
	g.bound, g.deadline = l, deadline
	a.ctx, g.cancel = context.WithCancelCause(a.ctx)
	if err = a.local(); err != nil {
		a.active.CompareAndDelete(l.Token, g)
		a.closePin()
		return err
	}
	// Independent of the renewal goroutine and Book mutex: a stalled read or
	// write cannot keep an in-flight call alive past the last good deadline.
	g.timer = time.AfterFunc(time.Until(g.deadline), func() { g.cancel(book.ErrDenied) })
	return nil
}

// Caller holds lease.mu, or has not yet started the renewer.
func (g *leaseGuard) lose(err error) error {
	if !g.closed {
		g.closed = true
		if g.timer != nil {
			g.timer.Stop()
		}
		if g.cancel != nil {
			g.cancel(err)
		}
	}
	return err
}

// closePinLocked closes the writer pin once and releases its task hold.
// Caller holds lease.mu (or owns the guard before the renewer starts).
func (a *attempt) closePinLocked() {
	if a.lease.pin != nil {
		a.lease.pin.Close()
		a.lease.pin = nil
	}
	if a.held {
		scheduler.ReleaseTask(a.holdBook, a.l.Project, a.l.ID)
		a.held = false
	}
}

func (a *attempt) closePin() {
	a.lease.mu.Lock()
	a.closePinLocked()
	a.lease.mu.Unlock()
}

// local runs both before and after waiting for the Book. Comparisons between
// two monotonic readings ignore wall clock jumps; losing that clock is fatal.
func (a *attempt) local() error {
	g := &a.lease
	if g.closed {
		return book.ErrDenied
	}
	if a.l.Token == "" || a.ctx == nil {
		return g.lose(book.ErrDenied)
	}
	if err := context.Cause(a.ctx); err != nil {
		return g.lose(err)
	}
	if a.stopped() {
		return g.lose(fault.New("KILL_SWITCH", "Project or portfolio is paused. Check the stop file before retrying"))
	}
	now := a.now()
	owner, active := a.active.Load(a.l.Token)
	if g.cancel == nil {
		if active || now.UnixMilli() >= a.l.Until {
			return g.lose(book.ErrDenied)
		}
	} else if owner != g || g.pin == nil || g.pin.Fd() == ^uintptr(0) {
		return g.lose(book.ErrDenied)
	}
	if a.l.ID != g.bound.ID || a.l.Token != g.bound.Token {
		return g.lose(book.ErrDenied)
	}
	return g.checkTime(now)
}

func (g *leaseGuard) checkTime(now time.Time) error {
	if now == now.Round(0) || g.deadline == g.deadline.Round(0) || now.Before(g.last) || !now.Before(g.deadline) {
		return g.lose(book.ErrDenied)
	}
	g.last = now
	return nil
}

func (a *attempt) checkBinding(v book.Lease) error {
	g := &a.lease
	if !sameBinding(v, g.bound) {
		return g.lose(book.ErrDenied)
	}
	return a.local()
}

// Read-only admission. No heartbeat transaction, no extension on a fence.
func (a *attempt) checkLease(renew bool) error {
	a.lease.mu.Lock()
	defer a.lease.mu.Unlock()
	return a.checkLeaseLocked(renew)
}

func (a *attempt) checkLeaseLocked(renew bool) error {
	g := &a.lease
	initial := g.deadline.IsZero() && !g.closed && g.cancel == nil && !renew
	if !initial {
		if err := a.local(); err != nil {
			return err
		}
	}
	s, err := a.B.View(0)
	if err != nil {
		return g.lose(err)
	}
	v := s.Leases[a.l.ID]
	if initial {
		// Embedded synchronous steps have no launcher. They may only use the
		// unextended initial grant, never a daemon's or another writer's clock.
		_, daemon := a.Adapter.(interface{ TerminalName(runtime.Job) string })
		if daemon || a.l.ID != a.t.ID || a.l.Run != "" || len(a.l.Runs) != 0 || v.Token == "" || v.Token != a.l.Token || v.ID != a.l.ID ||
			v.Project != a.l.Project || v.Branch != a.l.Branch || v.Until != a.l.Until || v.Until <= s.Last {
			return book.ErrDenied
		}
		if dir, err := a.B.PinnedDir(); err != nil {
			return err
		} else if _, err := a.writerPin(dir, v.ID, false); err != nil {
			return err
		}
		now := a.now()
		g.bound = v
		g.deadline = now.Add(min(scheduler.LeaseDuration, time.UnixMilli(v.Until).Sub(now)))
	} else if v.Token != a.l.Token {
		return g.lose(book.ErrDenied)
	}
	if err = a.checkBinding(v); err != nil || !renew {
		return err
	}
	// Once the expiry callback has fired (even if not scheduled yet), no
	// subsequent successful Book read may resurrect this attempt.
	if g.timer == nil || !g.timer.Stop() {
		return g.lose(book.ErrDenied)
	}
	if err := g.checkTime(a.now()); err != nil {
		return err
	}
	g.deadline = g.last.Add(scheduler.LeaseDuration)
	g.timer.Reset(time.Until(g.deadline))
	return nil
}

func (a *attempt) keepAlive() func() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(renewInterval)
		defer tick.Stop()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-tick.C:
				if a.checkLease(true) != nil {
					return
				}
			}
		}
	}()
	return func() {
		a.lease.mu.Lock()
		a.lease.lose(context.Canceled)
		a.lease.mu.Unlock()
		<-done
		a.active.CompareAndDelete(a.l.Token, &a.lease)
		a.lease.mu.Lock()
		a.closePinLocked()
		a.lease.mu.Unlock()
	}
}

func (a *attempt) invoke(ctx context.Context, job runtime.Job) (runtime.Result, error) {
	// Re-admit after the durable start commit. A cancelled sibling must not
	// launch another tab, and an uncertain launch/teardown must retain its lock.
	g := &a.lease
	g.mu.Lock()
	if err := a.checkLeaseLocked(false); err != nil {
		g.mu.Unlock()
		return runtime.Result{}, err
	}
	g.calls++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.calls--
		g.mu.Unlock()
	}()
	if err := ctx.Err(); err != nil {
		return runtime.Result{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 24*time.Hour)
	defer cancel()
	out, err := a.Adapter.Call(ctx, job)
	var f *fault.Fault
	if errors.As(err, &f) && (f.Code == "HERDR_FENCE" || f.Code == "HERDR_BINDING") {
		g.mu.Lock()
		g.lose(err)
		g.mu.Unlock()
	}
	return out, err
}
