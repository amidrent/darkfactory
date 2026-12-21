package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func leaseBook(t *testing.T, dir string) *book.Book {
	t.Helper()
	b, err := book.Open(filepath.Join(dir, "data", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func leaseChange(t *testing.T, b *book.Book, fn func(*book.Tx)) {
	t.Helper()
	if err := b.Change(0, "fixture", func(x *book.Tx) error { fn(x); return nil }); err != nil {
		t.Fatal(err)
	}
}

func leaseAttempt(t *testing.T, b *book.Book, tree, sha string) *attempt {
	t.Helper()
	if sha == "" {
		sha = strings.Repeat("a", 40)
	}
	e := &Engine{B: b, Policy: Policy{Project: "demo", Machine: "lab", Seats: []runtime.Seat{agentB, agentA},
		Limits: scheduler.Limits{Slots: 2, SlotMiB: 1, FreeMiB: 8, Quota: map[string]int{key(agentB): 90, key(agentA): 80}}}}
	leaseChange(t, b, func(x *book.Tx) {
		x.Put(book.Project{ID: e.Project, Slots: 2})
		x.Put(book.Task{ID: "T01", Role: "worker", Branch: "branch", Project: e.Project, Status: "queued", Worktree: tree, SHA: sha})
		x.Put(book.Task{ID: "T02", Role: "worker", Branch: "branch", Project: e.Project, Status: "queued"})
	})
	var l book.Lease
	if err := b.Change(0, "dispatch", func(x *book.Tx) error {
		var err error
		l, err = scheduler.Tick(x, e.limits(), "T01")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s := dispatchState(t, b)
	a := &attempt{Engine: e, l: l, ctx: t.Context(), t: s.Tasks[l.ID]}
	if err := a.own(s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		a.lease.mu.Lock()
		a.lease.lose(context.Canceled)
		a.closePinLocked()
		a.lease.mu.Unlock()
		a.active.CompareAndDelete(l.Token, &a.lease)
	})
	return a
}

func TestRejectStaleAttemptToken(t *testing.T) {
	for _, finish := range []bool{false, true} {
		t.Run(fmt.Sprint(finish), func(t *testing.T) {
			b := leaseBook(t, t.TempDir())
			a := leaseAttempt(t, b, "", "")
			if err := a.checkLease(true); err != nil {
				t.Fatal(err)
			}
			// Rotate only the token. The run set and local clock are still valid.
			leaseChange(t, b, func(x *book.Tx) {
				v := x.Leases[a.l.ID]
				v.Token = rand.Text()
				x.Put(v)
			})
			before := dispatchState(t, b)
			called := false
			err := a.change("stale", finish, func(x *book.Tx) error {
				called = true
				x.Put(book.Signal{ID: "forbidden"})
				return nil
			})
			s := dispatchState(t, b)
			if !errors.Is(err, book.ErrDenied) || called || a.ctx.Err() == nil || s.Seq != before.Seq || s.Leases[a.l.ID].Token != before.Leases[a.l.ID].Token {
				t.Fatalf("stale writer admitted: err=%v callback=%t seq=%d", err, called, s.Seq)
			}
			leaseChange(t, b, func(x *book.Tx) { x.Put(a.l) })
			if a.fence() == nil || a.checkLease(true) == nil {
				t.Fatal("restoring a Book row resurrected a lost clock")
			}
		})
	}
}

type leaseCall func(context.Context, runtime.Job) (runtime.Result, error)

func (f leaseCall) Call(ctx context.Context, j runtime.Job) (runtime.Result, error) { return f(ctx, j) }

func TestLeaseRenewalAndRunBinding(t *testing.T) {
	root, sha, b := setupProfileEnv(t, false)
	a := leaseAttempt(t, b, filepath.Join(root, "repo"), sha)
	now := time.Now()
	a.leaseClock = func() time.Time { return now }
	before := dispatchState(t, b)
	for range 15 {
		now = now.Add(renewInterval)
		if err := a.checkLease(true); err != nil {
			t.Fatal(err)
		}
		if err := a.fence(); err != nil {
			t.Fatal(err)
		}
	}
	s := dispatchState(t, b)
	if s.Seq != before.Seq || s.Last != before.Last || !sameBinding(s.Leases[a.l.ID], a.l) || now.UnixMilli() <= a.l.Until {
		t.Fatal("pure renewal touched durable state or failed to outlive Until")
	}
	// Book time can also run ahead of the process. Neither clock substitutes
	// for the other. A real start still atomically binds both run fields.
	if err := b.Change(s.Last+180_000, "other", func(x *book.Tx) error { x.Put(book.Signal{ID: "other"}); return nil }); err != nil {
		t.Fatal(err)
	}
	a.Adapter = leaseCall(func(ctx context.Context, j runtime.Job) (runtime.Result, error) {
		s := dispatchState(t, b)
		l := s.Leases[j.Task]
		if _, ok := ctx.Deadline(); !ok || l.Run != j.ID || !slices.Contains(l.Runs, j.ID) || l.Until != a.lease.deadline.UnixMilli() || s.Runs[j.ID].Status != "running" {
			t.Fatal("call preceded its durable binding or lacked a bound")
		}
		return runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE"}, nil
	})
	var ids []string
	for range 2 {
		r, _, _, err := a.call("worker", nil)
		if err != nil || r.Status != "ok" {
			t.Fatal("worker admission", err, r.Status)
		}
		ids = append(ids, r.ID)
	}
	if err := a.change("finish", true, func(*book.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	s = dispatchState(t, b)
	v := s.Leases[a.l.ID]
	if s.Seq != before.Seq+6 || v.Run != ids[1] || !slices.Equal(ids, v.Runs) || v.Token != "" || v.Until != 0 || a.ctx.Err() == nil {
		t.Fatal("wrong durable run/release sequence", s.Seq-before.Seq)
	}
}

func TestLeaseLossCannotBeRewound(t *testing.T) {
	for _, tc := range []string{"deadline", "rewind", "lost_clock", "lost_deadline", "inactive", "cancel", "project_stop", "portfolio_stop", "deadline_drift", "run_drift"} {
		t.Run(tc, func(t *testing.T) {
			d := t.TempDir()
			b := leaseBook(t, d)
			a := leaseAttempt(t, b, "", "")
			now := time.Now()
			a.leaseClock = func() time.Time { return now }
			switch tc {
			case "deadline":
				now = a.lease.deadline
			case "rewind":
				now = a.lease.last.Add(-time.Second)
			case "lost_clock":
				now = now.Round(0)
			case "lost_deadline":
				a.lease.deadline = a.lease.deadline.Round(0)
			case "inactive":
				a.active.Delete(a.l.Token)
			case "cancel":
				a.lease.cancel(context.Canceled)
			case "project_stop":
				a.KillFile = d
			case "portfolio_stop":
				a.globalStop = d
			case "deadline_drift", "run_drift":
				leaseChange(t, b, func(x *book.Tx) {
					v := x.Leases[a.l.ID]
					if tc == "deadline_drift" {
						v.Until--
					} else {
						v.Runs = []string{"alien"}
					}
					x.Put(v)
				})
			}
			before := dispatchState(t, b)
			if a.checkLease(true) == nil || a.ctx.Err() == nil {
				t.Fatal("renewal survived loss of authority")
			}
			now, a.KillFile, a.globalStop = time.Now(), "", ""
			a.active.Store(a.l.Token, &a.lease)
			if a.fence() == nil || a.change("late", true, func(*book.Tx) error { t.Fatal("late callback"); return nil }) == nil || dispatchState(t, b).Seq != before.Seq {
				t.Fatal("late admission or release")
			}
		})
	}
}

func TestLeaseFinishSerializesAdmission(t *testing.T) {
	b := leaseBook(t, t.TempDir())
	a := leaseAttempt(t, b, "", "")
	before := dispatchState(t, b)
	entered, proceed := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- a.change("done", true, func(*book.Tx) error { close(entered); <-proceed; return nil })
	}()
	<-entered
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if a.checkLease(true) == nil || a.fence() == nil || a.change("late", false, func(*book.Tx) error { t.Error("late callback"); return nil }) == nil {
				t.Error("admitted after finish")
			}
		})
	}
	close(proceed)
	wg.Wait()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if s := dispatchState(t, b); s.Seq != before.Seq+1 || s.Leases[a.l.ID].Token != "" {
		t.Fatal("non-atomic finish")
	}
}

func TestLeaseCallPreventsEarlyFinish(t *testing.T) {
	b := leaseBook(t, t.TempDir())
	a := leaseAttempt(t, b, "", "")
	entered := make(chan struct{})
	a.Adapter = leaseCall(func(ctx context.Context, _ runtime.Job) (runtime.Result, error) {
		close(entered)
		<-ctx.Done()
		return runtime.Result{}, ctx.Err()
	})
	done := make(chan error, 1)
	go func() {
		_, err := a.invoke(a.ctx, runtime.Job{})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatal("missing invocation", err)
	}
	if err := a.checkLease(true); err != nil {
		t.Fatal("running call blocked renewal", err)
	}
	if err := a.change("finish", true, func(*book.Tx) error { t.Fatal("early release"); return nil }); err != book.ErrDenied {
		t.Fatal("released live call", err)
	}
	leaseChange(t, b, func(x *book.Tx) {
		l := x.Leases[a.l.ID]
		l.Token = rand.Text()
		x.Put(l)
	})
	if err := a.checkLease(true); err != book.ErrDenied {
		t.Fatal("renewed after replacement", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("call survived token loss")
	}
}

func TestLeaseFinishClosesPinBeforeRedispatch(t *testing.T) {
	for _, kind := range []string{"rework", "simplify_recovery"} {
		t.Run(kind, func(t *testing.T) {
			b := leaseBook(t, t.TempDir())
			e := &Engine{B: b, Policy: Policy{Project: "demo", Machine: "lab", Seats: []runtime.Seat{agentB, agentA},
				Limits: scheduler.Limits{Slots: 2, SlotMiB: 1, FreeMiB: 8, Quota: map[string]int{key(agentB): 90, key(agentA): 80}}}}
			leaseChange(t, b, func(x *book.Tx) {
				x.Put(book.Project{ID: e.Project, Slots: 2})
				x.Put(book.Task{ID: "T01", Role: "worker", Branch: "branch", Project: e.Project, Status: "queued", SHA: strings.Repeat("a", 40)})
			})
			var l1 book.Lease
			if err := b.Change(0, "dispatch", func(x *book.Tx) error {
				var err error
				l1, err = scheduler.TickProject(x, e.limits(), e.Project)
				return err
			}); err != nil || l1.Token == "" {
				t.Fatal("initial dispatch", l1, err)
			}
			s := dispatchState(t, b)
			a1 := &attempt{Engine: e, l: l1, ctx: t.Context(), t: s.Tasks["T01"]}
			if err := a1.own(s); err != nil {
				t.Fatal("own first attempt", err)
			}
			stop1 := a1.keepAlive()
			defer stop1()
			// Finish releases the durable token, while teardown (stop1 and the
			// renewer goroutine) deliberately has not run yet.
			if err := a1.change(kind, true, func(x *book.Tx) error {
				task := x.Tasks["T01"]
				task.Status = "rework"
				if kind == "simplify_recovery" {
					task.Status = "queued"
				}
				x.Put(task)
				return nil
			}); err != nil {
				t.Fatal("finish first attempt", err)
			}
			if a1.lease.pin != nil {
				t.Fatal("writer pin stayed open after durable finish")
			}

			var l2 book.Lease
			if err := b.Change(0, "dispatch", func(x *book.Tx) error {
				var err error
				l2, err = scheduler.TickProject(x, e.limits(), e.Project)
				return err
			}); err != nil {
				t.Fatal("redispatch", err)
			}
			if l2.ID != "T01" || l2.Token == "" {
				t.Fatalf("task was not cleanly re-dispatched: %+v", l2)
			}
			s2 := dispatchState(t, b)
			a2 := &attempt{Engine: e, l: l2, ctx: t.Context(), t: s2.Tasks["T01"]}
			if err := a2.own(s2); err != nil {
				t.Fatalf("redispatch self-contended on the prior writer pin: %v", err)
			}
			stop2 := a2.keepAlive()
			defer stop2()
			if err := a2.change("done", true, func(x *book.Tx) error {
				task := x.Tasks["T01"]
				task.Status = "done"
				x.Put(task)
				return nil
			}); err != nil {
				t.Fatal("finish second attempt", err)
			}
			stop2()
			stop1()
			sf := dispatchState(t, b)
			if sf.Leases["T01"].Token != "" || sf.Tasks["T01"].Status != "done" {
				t.Fatalf("stranded lease or unfinished task: lease=%+v task=%+v", sf.Leases["T01"], sf.Tasks["T01"])
			}
		})
	}
}

func TestLeaseDispatchSkipsHeldWriterPin(t *testing.T) {
	b := leaseBook(t, t.TempDir())
	e := &Engine{B: b, Policy: Policy{Project: "demo", Machine: "lab", Seats: []runtime.Seat{agentB, agentA},
		Limits: scheduler.Limits{Slots: 2, SlotMiB: 1, FreeMiB: 8, Quota: map[string]int{key(agentB): 90, key(agentA): 80}}}}
	leaseChange(t, b, func(x *book.Tx) {
		x.Put(book.Project{ID: e.Project, Slots: 2})
		x.Put(book.Task{ID: "T01", Role: "worker", Branch: "branch", Project: e.Project, Status: "queued", SHA: strings.Repeat("a", 40)})
	})
	var l1 book.Lease
	if err := b.Change(0, "dispatch", func(x *book.Tx) error {
		var err error
		l1, err = scheduler.TickProject(x, e.limits(), e.Project)
		return err
	}); err != nil || l1.Token == "" {
		t.Fatal("initial dispatch", l1, err)
	}
	s := dispatchState(t, b)
	a1 := &attempt{Engine: e, l: l1, ctx: t.Context(), t: s.Tasks["T01"]}
	if err := a1.own(s); err != nil {
		t.Fatal("own first attempt", err)
	}
	stop1 := a1.keepAlive()
	defer stop1()
	if !scheduler.TaskHeld(e.limits().BookDir, e.Project, "T01") {
		t.Fatal("own did not register the task hold under its Book")
	}
	// Simulate another transaction making T01 runnable while a1 still holds
	// its in-process writer pin.
	leaseChange(t, b, func(x *book.Tx) {
		l := x.Leases["T01"]
		l.Token, l.Until = "", 0
		x.Put(l)
		task := x.Tasks["T01"]
		task.Status = "rework"
		x.Put(task)
	})
	var skipped book.Lease
	if err := b.Change(0, "dispatch", func(x *book.Tx) error {
		var err error
		skipped, err = scheduler.TickProject(x, e.limits(), e.Project)
		return err
	}); err != nil {
		t.Fatal("dispatch while held", err)
	}
	if skipped.Token != "" || dispatchState(t, b).Leases["T01"].Token != "" {
		t.Fatalf("minted a lease while the prior writer pin was held: %+v", skipped)
	}
	stop1()
	if scheduler.TaskHeld(e.limits().BookDir, e.Project, "T01") {
		t.Fatal("task hold survived writer pin release")
	}
	var l2 book.Lease
	if err := b.Change(0, "dispatch", func(x *book.Tx) error {
		var err error
		l2, err = scheduler.TickProject(x, e.limits(), e.Project)
		return err
	}); err != nil || l2.ID != "T01" || l2.Token == "" {
		t.Fatal("dispatch after pin release", l2, err)
	}
	s2 := dispatchState(t, b)
	a2 := &attempt{Engine: e, l: l2, ctx: t.Context(), t: s2.Tasks["T01"]}
	if err := a2.own(s2); err != nil {
		t.Fatal("own after pin release", err)
	}
	stop2 := a2.keepAlive()
	defer stop2()
	if err := a2.change("done", true, func(x *book.Tx) error {
		task := x.Tasks["T01"]
		task.Status = "done"
		x.Put(task)
		return nil
	}); err != nil {
		t.Fatal("finish second attempt", err)
	}
	stop2()
	if sf := dispatchState(t, b); sf.Leases["T01"].Token != "" || sf.Tasks["T01"].Status != "done" {
		t.Fatalf("stranded lease or unfinished task: lease=%+v task=%+v", sf.Leases["T01"], sf.Tasks["T01"])
	}
}

func TestTaskHoldsScopedByBookIdentity(t *testing.T) {
	dirA, dirB := t.TempDir(), t.TempDir()
	bA := leaseBook(t, dirA)
	bB := leaseBook(t, dirB)
	pathA := filepath.Join(dirA, "data", "book.db")
	bA2, err := book.OpenExisting(pathA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bA2.Close() })
	policy := Policy{Project: "demo", Machine: "lab", Seats: []runtime.Seat{agentB, agentA},
		Limits: scheduler.Limits{Slots: 2, SlotMiB: 1, FreeMiB: 8, Quota: map[string]int{key(agentB): 90, key(agentA): 80}}}
	eA := &Engine{B: bA, Policy: policy}
	eB := &Engine{B: bB, Policy: policy}
	eA2 := &Engine{B: bA2, Policy: policy}
	seed := func(b *book.Book) {
		leaseChange(t, b, func(x *book.Tx) {
			x.Put(book.Project{ID: "demo", Slots: 2})
			x.Put(book.Task{ID: "T01", Role: "worker", Branch: "branch", Project: "demo", Status: "queued", SHA: strings.Repeat("a", 40)})
		})
	}
	seed(bA)
	seed(bB)
	keyA, keyB, keyA2 := eA.limits().BookDir, eB.limits().BookDir, eA2.limits().BookDir
	if keyA == "" || keyB == "" || keyA != keyA2 || keyA == keyB {
		t.Fatalf("book identity not canonical: A=%q A2=%q B=%q", keyA, keyA2, keyB)
	}
	scheduler.HoldTask(keyA, "demo", "T01")
	t.Cleanup(func() { scheduler.ReleaseTask(keyA, "demo", "T01") })
	// Book A is fenced through either handle; independent Book B is not.
	if rows := scheduler.Rank(dispatchState(t, bA), eA.limits()); len(rows) != 1 || rows[0].Blocked != "writer" {
		t.Fatalf("Book A hold did not block its own writer: %+v", rows)
	}
	if rows := scheduler.Rank(dispatchState(t, bA2), eA2.limits()); len(rows) != 1 || rows[0].Blocked != "writer" {
		t.Fatalf("Book A hold not shared by a second handle: %+v", rows)
	}
	if rows := scheduler.Rank(dispatchState(t, bB), eB.limits()); len(rows) != 1 || rows[0].Blocked != "" {
		t.Fatalf("Book A hold blocked independent Book B: %+v", rows)
	}
	// Book B dispatches demo/T01 while both handles of Book A stay fenced.
	if err := bB.Change(0, "dispatch", func(x *book.Tx) error {
		l, err := scheduler.TickProject(x, eB.limits(), "demo")
		if err != nil || l.ID != "T01" || l.Token == "" {
			return fmt.Errorf("Book B dispatch failed: %+v %w", l, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		b *book.Book
		e *Engine
	}{"A": {bA, eA}, "A2": {bA2, eA2}} {
		if err := tc.b.Change(0, "dispatch", func(x *book.Tx) error {
			l, err := scheduler.TickProject(x, tc.e.limits(), "demo")
			if err != nil || l.ID != "" || l.Token != "" {
				return fmt.Errorf("%s dispatched held task: %+v %w", name, l, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Releasing Book A's hold makes both handles dispatchable again.
	scheduler.ReleaseTask(keyA, "demo", "T01")
	if rows := scheduler.Rank(dispatchState(t, bA), eA.limits()); len(rows) != 1 || rows[0].Blocked != "" {
		t.Fatalf("Book A stayed blocked after release: %+v", rows)
	}
	if rows := scheduler.Rank(dispatchState(t, bA2), eA2.limits()); len(rows) != 1 || rows[0].Blocked != "" {
		t.Fatalf("Book A second handle stayed blocked after release: %+v", rows)
	}
	if err := bA2.Change(0, "dispatch", func(x *book.Tx) error {
		l, err := scheduler.TickProject(x, eA2.limits(), "demo")
		if err != nil || l.ID != "T01" || l.Token == "" || l.Project != "demo" {
			return fmt.Errorf("released Book A did not dispatch: %+v %w", l, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLeaseLossDuringLongCall(t *testing.T) {
	for _, tc := range []string{"stalled_renewal", "expired_during_write", "uncertain_tab"} {
		t.Run(tc, func(t *testing.T) {
			b := leaseBook(t, t.TempDir())
			a := leaseAttempt(t, b, "", "")
			before := dispatchState(t, b)
			if tc == "expired_during_write" {
				now := time.Now()
				a.leaseClock = func() time.Time { return now }
				if err := a.change("late", true, func(x *book.Tx) error {
					x.Put(book.Signal{ID: "late"})
					now = a.lease.deadline
					return nil
				}); err != book.ErrDenied {
					t.Fatal("expired callback committed", err)
				}
			} else {
				a.Adapter = leaseCall(func(ctx context.Context, _ runtime.Job) (runtime.Result, error) {
					if tc == "uncertain_tab" {
						return runtime.Result{}, fault.New("HERDR_FENCE", "uncertain terminal")
					}
					// The expiry watchdog must not depend on the renewal lock.
					a.lease.mu.Lock()
					defer a.lease.mu.Unlock()
					a.lease.timer.Reset(time.Millisecond)
					select {
					case <-ctx.Done():
					case <-time.After(2 * time.Second):
						t.Fatal("call survived expiry")
					}
					return runtime.Result{}, ctx.Err()
				})
				if _, err := a.invoke(a.ctx, runtime.Job{}); err == nil {
					t.Fatal("expected call failure")
				}
			}
			if s := dispatchState(t, b); a.ctx.Err() == nil || a.fence() == nil || s.Seq != before.Seq || s.Leases[a.l.ID].Token != a.l.Token {
				t.Fatal("lost call released or reused the writer fence")
			}
		})
	}
}

func seedOrphan(t *testing.T, b *book.Book) {
	t.Helper()
	leaseChange(t, b, func(x *book.Tx) {
		x.Put(book.Project{ID: "demo", Slots: 2})
		x.Put(book.Task{ID: "T", Project: "demo", Branch: "b", Status: "reviewing", Role: "worker", SHA: strings.Repeat("a", 40)})
		x.Put(book.Task{ID: "other", Project: "demo", Branch: "b", Status: "queued"})
		x.Put(book.Run{ID: "older", Task: "T", Role: "worker", Start: 1, End: 2, Status: "ok", Verdict: "DONE"})
		x.Put(book.Run{ID: "spec", Task: "T", Role: "spec_critic", Start: 3, Status: "running"})
		x.Put(book.Run{ID: "code", Task: "T", Role: "critic", Start: 4, Status: "running"})
		x.Put(book.Lease{ID: "T", Project: "demo", Branch: "b", Token: rand.Text(), Until: 1, Runs: []string{"older", "spec"}, Run: "code"})
	})
}

func ambiguousTab(t *testing.T, spool, id string) {
	t.Helper()
	writeTestReceipt(t, spool, id, "")
	raw, err := json.Marshal(map[string]any{"Job": runtime.Job{ID: id}, "Nonce": "nonce-" + id, "Terminal": map[string]any{"Dir": spool}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, id), raw, 0600); err != nil {
		t.Fatal(err)
	}
	// Invalid binding forces Live's uncertain path without calling a live Core.
	if err := os.WriteFile(filepath.Join(spool, id+".terminal"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Receipt(filepath.Join(spool, id)); err != nil || !runtime.Live(spool, id) {
		t.Fatal("fixture needs a valid receipt AND uncertain tab", err)
	}
}

func TestLeaseTakeoverGraceAndLostClock(t *testing.T) {
	d := t.TempDir()
	b := leaseBook(t, d)
	seedOrphan(t, b)
	writeTestReceipt(t, d, "code", "")
	now := time.Now()
	controller := func() *Engine {
		return &Engine{B: b, Policy: Policy{Project: "demo"}, Adapter: runtime.Gateway{Dir: d}, leaseClock: func() time.Time { return now }}
	}
	e := controller()
	before := dispatchState(t, b)
	check := func() {
		t.Helper()
		if err := e.Reconcile(d); err != nil {
			t.Fatal(err)
		}
		s := dispatchState(t, b)
		rows := scheduler.Rank(s, scheduler.Limits{Slots: 2, SlotMiB: 1, FreeMiB: 8})
		if s.Seq != before.Seq || s.Last != before.Last || s.Leases["T"].Until != 1 || s.Runs["code"].End != 0 || len(rows) != 1 || rows[0].Blocked != "writer" {
			t.Fatal("lost writer fence inside takeover grace", rows)
		}
	}
	check()
	now = now.Add(29 * time.Second)
	check()
	e = controller() // a second takeover starts a full, independent window
	check()
	now = now.Add(29 * time.Second)
	check()
	valid := now
	now = now.Add(-time.Hour).Round(0)
	check()
	now = valid.Add(time.Second)
	check()
	now = now.Add(30*time.Second - time.Nanosecond)
	check()
	now = now.Add(time.Nanosecond)
	for range 2 {
		if err := e.Reconcile(d); err != nil {
			t.Fatal(err)
		}
	}
	s := dispatchState(t, b)
	if s.Seq != before.Seq+1 || s.Leases["T"].Token != "" || s.Leases["T"].Until != 0 || s.Runs["older"] != before.Runs["older"] ||
		s.Runs["spec"].Status != "stopped" || s.Runs["code"].Status != "stopped" || s.Questions["Q1"].Kind != "red_stop" || len(s.Proofs) != 0 {
		t.Fatal("non-atomic expiry or implicit review")
	}
}

func TestLeaseTakeoverFencesUnclaimedGrant(t *testing.T) {
	d := t.TempDir()
	b := leaseBook(t, d)
	e := &Engine{B: b, Policy: Policy{Project: "demo"}, Adapter: runtime.Gateway{Dir: d}}
	var grant book.Lease
	if err := b.Change(0, "dispatch", func(x *book.Tx) error {
		x.Put(book.Project{ID: "demo", Slots: 1})
		x.Put(book.Task{ID: "T", Project: "demo", Status: "queued", Branch: "b"})
		var err error
		grant, err = scheduler.Tick(x, scheduler.Limits{Slots: 1, SlotMiB: 1, FreeMiB: 8}, "")
		return err
	}); err != nil || grant.Token == "" {
		t.Fatal("no dispatch", err)
	}
	if err := e.Reconcile(d); err != nil {
		t.Fatal(err)
	}
	if err := e.work(t.Context(), grant); err != book.ErrDenied {
		t.Fatal("replayed a grant from before takeover", err)
	}
	a := attempt{Engine: e, l: grant, t: dispatchState(t, b).Tasks[grant.ID], ctx: t.Context()}
	if a.fence() == nil || a.change("late", true, func(*book.Tx) error { t.Fatal("unowned write"); return nil }) == nil {
		t.Fatal("unexpired timestamp restored controller authority")
	}
	if s := dispatchState(t, b); s.Seq != 1 || s.Leases[grant.ID].Token != grant.Token {
		t.Fatal("grant released during grace")
	}
}

func TestLeaseUncertainBindings(t *testing.T) {
	for _, tc := range []string{"older", "spec", "code", "missing_run", "wrong_task", "missing_ticket", "bad_ticket", "pid", "merge", "simplify"} {
		t.Run(tc, func(t *testing.T) {
			d := t.TempDir()
			b := leaseBook(t, d)
			seedOrphan(t, b)
			now := time.Now()
			e := &Engine{B: b, Policy: Policy{Project: "demo"}, Adapter: runtime.Gateway{Dir: d}, leaseClock: func() time.Time { return now }}
			switch tc {
			case "missing_run", "wrong_task", "missing_ticket":
				leaseChange(t, b, func(x *book.Tx) {
					l, r := x.Leases["T"], x.Runs["spec"]
					switch tc {
					case "missing_run":
						l.Run = "absent"
					case "wrong_task":
						r.Task = "other"
					case "missing_ticket":
						r.Tab = r.ID
					}
					x.Put(l)
					x.Put(r)
				})
			case "bad_ticket":
				if err := os.WriteFile(filepath.Join(d, "spec"), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "pid":
				writeTestReceipt(t, d, "spec", "")
				if err := os.WriteFile(filepath.Join(d, "spec.pid"), []byte(fmt.Sprint(os.Getpid())), 0600); err != nil {
					t.Fatal(err)
				}
			case "merge", "simplify":
				ambiguousTab(t, d, "spec")
				leaseChange(t, b, func(x *book.Tx) {
					task := x.Tasks["T"]
					if tc == "merge" {
						task.Status, task.PendingMergeBranch = "merging", "main"
					} else {
						task.Simplification, task.SimplificationAttempted = "pending", true
					}
					x.Put(task)
				})
			default:
				ambiguousTab(t, d, tc)
			}
			before := dispatchState(t, b)
			for range 3 {
				if err := e.Reconcile(d); err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Hour)
			}
			if s := dispatchState(t, b); s.Seq != before.Seq || s.Last != before.Last || s.Leases["T"].Token == "" || s.Runs["code"].End != 0 {
				t.Fatal("uncertain writer unlocked or reconciled as a renewal")
			}
		})
	}
}

// Run the owner in a real second process. SIGSTOP freezes its monotonic
// renewer, not its kernel locks. No telemetry store is available to either.
func TestLeaseCompetingController(t *testing.T) {
	const childDir = "DF_TEST_LEASE_OWNER_DIR"
	if d := os.Getenv(childDir); d != "" {
		lock, err := os.Open(d)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		b := leaseBook(t, d)
		a := leaseAttempt(t, b, "", "")
		if err := a.change("start", false, func(x *book.Tx) error {
			v := x.Leases[a.l.ID]
			v.Run, v.Runs = "job", []string{"job"}
			x.Put(book.Run{ID: v.Run, Role: "critic", Task: v.ID, Status: "running", Start: x.At})
			x.Put(v)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		writeTestReceipt(t, d, "job", "")
		defer a.keepAlive()()
		if os.Getenv("DF_TEST_LEASE_SOAK") == "1" {
			// Optional real-time soak of the same supervised restart scenario.
			before := dispatchState(t, b)
			time.Sleep(3*scheduler.LeaseDuration + renewInterval)
			if err := a.fence(); err != nil {
				t.Fatal("lost active writer", err)
			}
			if s := dispatchState(t, b); s.Seq != before.Seq || s.Last != before.Last || !sameBinding(s.Leases[a.l.ID], before.Leases[a.l.ID]) {
				t.Fatal("ticker wrote a durable renewal")
			}
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		// Do not race signal delivery into a new SQLite write transaction.
		var resume [1]byte
		if _, err := os.Stdin.Read(resume[:]); err != nil {
			t.Fatal(err)
		}
		if err := a.change("late", true, func(*book.Tx) error { t.Fatal("resumed stale writer"); return nil }); err != book.ErrDenied {
			t.Fatal("resumed after takeover", err)
		}
		return
	}
	d := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLeaseCompetingController$")
	cmd.Env = append(os.Environ(), childDir+"="+d)
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &log, &log
	resume, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer resume.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	var status syscall.WaitStatus
	if _, err := syscall.Wait4(cmd.Process.Pid, &status, syscall.WUNTRACED, nil); err != nil || !status.Stopped() {
		_ = cmd.Wait()
		t.Fatal("owner did not stop", err, log.String())
	}
	lock, err := os.Open(d)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal("competitor entered the paused owner's spool", err)
	}
	b, err := book.OpenExisting(filepath.Join(d, "data", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	now := time.Now()
	e := &Engine{B: b, Policy: Policy{Project: "demo"}, Adapter: runtime.Gateway{Dir: d}, leaseClock: func() time.Time { return now }}
	before := dispatchState(t, b)
	if err := e.work(t.Context(), before.Leases["T01"]); err != book.ErrDenied {
		t.Fatal("competitor restored a Book lease", err)
	}
	for range 3 {
		now = now.Add(time.Hour)
		if err := e.Reconcile(d); err != nil {
			t.Fatal(err)
		}
	}
	if s := dispatchState(t, b); s.Seq != before.Seq || s.Leases["T01"].Token == "" {
		t.Fatal("paused writer was taken over")
	}
	leaseChange(t, b, func(x *book.Tx) {
		v := x.Leases["T01"]
		v.Token = rand.Text()
		x.Put(v)
	})
	replacement := dispatchState(t, b).Leases["T01"].Token
	if _, err := resume.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err, log.String())
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal("spool not released", err)
	}
	ambiguousTab(t, d, "job")
	for range 2 {
		if err := e.Reconcile(d); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
	}
	if s := dispatchState(t, b); s.Seq != before.Seq+1 || s.Leases["T01"].Token != replacement {
		t.Fatal("uncertain tab was released")
	}
	if err := os.Remove(filepath.Join(d, "job.terminal")); err != nil {
		t.Fatal(err)
	}
	writeTestReceipt(t, d, "job", "")
	if err := e.Reconcile(d); err != nil {
		t.Fatal(err)
	}
	if s := dispatchState(t, b); s.Seq != before.Seq+2 || s.Leases["T01"].Token != "" || s.Runs["job"].Status != "stopped" || len(s.Proofs) != 0 || len(s.Questions) != 1 {
		t.Fatal("restart did not stop exactly once")
	}
}
