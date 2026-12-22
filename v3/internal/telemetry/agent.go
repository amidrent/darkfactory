// Package telemetry authenticates and projects the meter's signed samples.
package telemetry

import (
	"context"
	"crypto/hmac"
	"df3/internal/book"
	"df3/internal/strict"
	"df3/internal/telemetry/meter"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type Sampler = meter.Sampler

var Sign = meter.Sign
var Send = meter.Send
var Memory = meter.Memory
var Endpoint = meter.Endpoint
var validID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`) })

const sampleWindowMs = 30_000

// AcceptToStore returns ErrInvalid (including ErrDuplicate) for denied samples
// and ErrUnavailable for operational failures. Only a committed sample succeeds.
func AcceptToStore(ctx context.Context, store *Store, b *book.Book, keys map[string]string, body []byte, sig string, now int64) error {
	if store == nil || b == nil || ctx == nil {
		return ErrUnavailable
	}
	var v meter.Sample
	if len(body) > 64<<10 || strict.Decode(body, &v) != nil {
		return ErrInvalid
	}
	key := keys[v.Machine]
	if len(key) < 32 || !hmac.Equal([]byte(sig), []byte(Sign(key, body))) {
		return ErrInvalid
	}
	// Apply the store's wire bounds (including all run usage) before taking
	// the Book read lock, even when the store itself is under pressure.
	if _, err := validateSample(v); err != nil || v.At > now || now-v.At > sampleWindowMs || v.Heartbeat > now {
		return ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	// View verifies the pinned Book and releases its read transaction before
	// any telemetry I/O. Even samples without runs require a healthy Book.
	state, err := b.View(0)
	if err != nil {
		return ErrUnavailable
	}
	for id := range v.Runs {
		r, ok := state.Runs[id]
		if !ok || r.Machine != v.Machine || r.Start > v.At || r.End != 0 && r.End <= v.At {
			return ErrInvalid
		}
	}
	if err := store.checkSampleReset(ctx, now); err != nil {
		return err
	}
	// PutSample compares both raw and compacted high-water marks inside
	// BEGIN IMMEDIATE, never against a racy preflight snapshot.
	err = store.PutSample(ctx, v)
	if err != nil && !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrUnavailable) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return err
}

// A reset loses the per-machine high-water marks. Quarantine moves the old
// file set under this UTC timestamp while holding the exclusive directory
// lock. Wait out the inclusive wire window, also across a serve restart. An
// open writer's shared lifecycle lock excludes another reset until Close.
func (s *Store) checkSampleReset(ctx context.Context, now int64) error {
	const layout = "20060102T150405.000000000Z"
	dir, err := lockStoreDir(s.dir, false, unix.LOCK_SH)
	if err != nil {
		return ErrUnavailable
	}
	defer dir.Close()
	prefix := filepath.Base(s.path) + ".quarantine."
	for ctx.Err() == nil {
		names, err := dir.Readdirnames(64)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return ErrUnavailable
		}
		for _, name := range names {
			stamp, ok := strings.CutPrefix(name, prefix)
			if !ok || len(stamp) < len(layout) {
				continue
			}
			// Sidecars and collision suffixes share the same timestamp prefix.
			reset, err := time.Parse(layout, stamp[:len(layout)])
			if err != nil || now <= reset.UnixMilli()+sampleWindowMs {
				return ErrUnavailable
			}
		}
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
}

func Accept(b *book.Book, keys map[string]string, body []byte, sig string, now int64) error {
	var v book.Sample
	if strict.Decode(body, &v) != nil {
		return book.ErrDenied
	}
	key := keys[v.Machine]
	pct := func(n float64) bool { return n >= 0 && n <= 100 }
	if len(key) < 32 || !hmac.Equal([]byte(sig), []byte(Sign(key, body))) || !validID().MatchString(v.Machine) || !validID().MatchString(v.Role) || v.At < now-30000 || v.At > now || v.Total <= 0 || v.Heartbeat < 0 || v.Other > v.CPU || v.Heartbeat > now || !pct(v.CPU) || !pct(v.Disk) || !pct(v.Other) || v.Free < 0 || v.Free > v.Total || v.Load < 0 {
		return book.ErrDenied
	}
	return b.Change(0, "sample", func(x *book.Tx) error {
		for _, p := range x.Samples {
			if p.Machine == v.Machine && p.At >= v.At {
				return book.ErrDenied
			}
		}
		for id, u := range v.Runs {
			r := x.Runs[id]
			if r.Machine != v.Machine || r.Start > v.At || r.End != 0 && r.End <= v.At || !pct(u.CPU) || u.MiB < 0 {
				return book.ErrDenied
			}
		}
		v.ID = fmt.Sprintf("%s:%d", v.Machine, v.At)
		x.Put(v)
		return nil
	})
}
func Latest(s book.State, at int64) map[string]*book.Sample {
	out := map[string]*book.Sample{}
	for _, r := range s.Runs {
		out[r.Machine] = nil
	}
	for _, p := range s.Samples {
		if p.At <= at && (out[p.Machine] == nil || out[p.Machine].At < p.At) {
			out[p.Machine] = &p
		}
	}
	for k, v := range out {
		if v != nil && (!v.Online || at-v.At >= 30000) {
			out[k] = nil
		}
	}
	return out
}
