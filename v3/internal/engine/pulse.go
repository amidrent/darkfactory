package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/telemetry"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

const pulseInterval = 15 * time.Second

// Owned by one scheduling loop under the existing exclusive spool locks.
// A failed observation must not turn healthy controller ticks into misses.
type pulseWriter struct {
	store           *telemetry.Store
	last            map[string]int64
	nextMaintenance int64
}

func (w *pulseWriter) close() {
	w.releaseStore()
	w.last = nil
}

func (w *pulseWriter) releaseStore() {
	if w.store != nil && w.store.Close() != nil {
		log.Print("TELEMETRY_UNAVAILABLE: pulse store close failed")
	}
	w.store, w.nextMaintenance = nil, 0
}

func (w *pulseWriter) degraded(err error) {
	code := telemetry.ErrUnavailable
	for _, known := range []error{telemetry.ErrFull, telemetry.ErrBusy, telemetry.ErrCorrupt, telemetry.ErrGeneration, telemetry.ErrInvalid} {
		if errors.Is(err, known) {
			code = known
			break
		}
	}
	log.Printf("%s: pulse telemetry degraded; retrying on the next tick", code)
	// Keep pending loss accounting on transient failures. Release a broken
	// handle so a recovered store can be opened without restarting dispatch.
	if w.store != nil && code != telemetry.ErrFull && code != telemetry.ErrBusy && code != telemetry.ErrInvalid && !errors.Is(err, context.DeadlineExceeded) {
		w.releaseStore()
	}
}

// The private atomic file can be newer than the database after a failed
// telemetry commit. Never follow a link or block on a special file at startup.
func spoolPulse(spool string) int64 {
	f, err := os.OpenFile(filepath.Join(spool, "heartbeat"), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return 0
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 19 {
		return 0
	}
	data, err := io.ReadAll(io.LimitReader(f, 20))
	if err != nil {
		return 0
	}
	at, err := strconv.ParseInt(string(data), 10, 64)
	if err != nil {
		return 0
	}
	return at
}

// Read the bucket history only on takeover. The legacy signal is an upgrade
// baseline, never a clock to consult again after the first local heartbeat.
func (w *pulseWriter) seed(b *book.Book, members []Member, at int64) error {
	s, err := b.View(0)
	if err != nil {
		return err
	}
	w.last = make(map[string]int64, len(members))
	// An unavailable snapshot is not evidence of an empty store. In that
	// case only a previous spool observation can establish a real gap.
	readable := w.store != nil
	if readable {
		err := w.store.Snapshot(context.Background(), func(sn *telemetry.Snapshot) error {
			rows, err := sn.Heartbeats()
			for _, r := range rows {
				if r.AtMs <= at {
					w.last[r.Project] = max(w.last[r.Project], r.AtMs)
				}
			}
			return err
		})
		if err != nil {
			clear(w.last)
			readable = false
			w.degraded(err)
		}
	}
	for _, m := range members {
		id := m.Engine.Project
		if prev := spoolPulse(m.Spool); prev <= at {
			w.last[id] = max(w.last[id], prev)
		}
		if readable && w.last[id] == 0 {
			w.last[id] = s.Signals["pulse:"+id].At
		}
	}
	return nil
}

func (w *pulseWriter) tick(b *book.Book, members []Member, at int64) error {
	state, err := b.View(0)
	if err != nil {
		return err
	}
	if w.store != nil && w.store.ForBook(state) == nil {
		w.releaseStore()
	}
	if w.store == nil {
		dir, err := b.PinnedDir()
		if err != nil {
			return err
		}
		w.store, err = telemetry.OpenForBook(filepath.Join(dir, "telemetry.db"), state, true)
		if err != nil {
			w.degraded(err)
		}
	}
	if w.last == nil {
		if err := w.seed(b, members, at); err != nil {
			return err
		}
	}
	var missed []string
	for _, m := range members {
		id := m.Engine.Project
		if prev := w.last[id]; prev > 0 && at-prev > 30_000 {
			missed = append(missed, id)
		}
	}
	// Commit the durable miss facts before touching the spool or the local
	// baseline: a failed commit or crash must leave both untouched so retry
	// and restart still observe the real gap.
	if len(missed) != 0 {
		if err := b.Change(0, "miss", func(x *book.Tx) error {
			for _, id := range missed {
				x.Put(book.Signal{ID: fmt.Sprintf("miss:%s:%d", id, x.At), Kind: "miss", At: x.At, Ref: id})
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, m := range members {
		if err := runtime.Atomic(filepath.Join(m.Spool, "heartbeat"), strconv.AppendInt(nil, at, 10)); err != nil {
			return fault.Wrap("HEARTBEAT", "Cannot write the project heartbeat", err)
		}
		w.last[m.Engine.Project] = at
	}
	for _, m := range members {
		if err := m.Engine.Reconcile(m.Spool); err != nil {
			return err
		}
	}
	if w.store != nil {
		// Bound the entire pass, not one lock timeout per enrolled project.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := w.record(ctx, members, at); err != nil {
			w.degraded(err)
		}
	}
	return nil
}

func (w *pulseWriter) record(ctx context.Context, members []Member, at int64) error {
	// A duplicate daemon timestamp or invalid project key must not starve
	// other projects. Never resubmit an observation with an uncertain commit.
	var rejected error
	observe := func(err error) error {
		if errors.Is(err, telemetry.ErrInvalid) {
			rejected = err
			return nil
		}
		return err
	}
	if err := observe(w.store.AddHeartbeat(ctx, "daemon", at)); err != nil {
		return err
	}
	for _, m := range members {
		id := m.Engine.Project
		if id != "daemon" {
			if err := observe(w.store.AddHeartbeat(ctx, id, at)); err != nil {
				return err
			}
		}
		var live int64
		m.Engine.active.Range(func(_, _ any) bool { live++; return true })
		if err := observe(w.store.AddReconcileTick(ctx, id, at, live)); err != nil {
			return err
		}
	}
	// Catch up on startup, then once per UTC five-minute bucket. No
	// maintenance goroutine or second timer in the sample writer.
	if at >= w.nextMaintenance {
		if err := w.store.Maintain(ctx); err != nil {
			return err
		}
		w.nextMaintenance = at - at%telemetry.StoreBucketMs + telemetry.StoreBucketMs
	}
	return rejected
}
