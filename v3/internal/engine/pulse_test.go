package engine

import (
	"df3/internal/book"
	"df3/internal/telemetry"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func pulseHeartbeats(t *testing.T, b *book.Book, generation string) map[string]int64 {
	t.Helper()
	store, err := telemetry.OpenStoreReadOnly(pulsePath(t, b), generation)
	if err != nil {
		t.Fatalf("open pulse store with generation %q: %v", generation, err)
	}
	defer store.Close()
	out := make(map[string]int64)
	if err := store.Snapshot(t.Context(), func(sn *telemetry.Snapshot) error {
		rows, err := sn.Heartbeats()
		if err != nil {
			return err
		}
		for _, row := range rows {
			out[row.Project] = max(out[row.Project], row.AtMs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPulseWriterPinsMigratedBookGeneration(t *testing.T) {
	t.Run("migrated", func(t *testing.T) {
		generation := strings.Repeat("e", 64)
		b := leaseBook(t, t.TempDir())
		addValidMigrationReceipt(t, b, generation)
		spool := t.TempDir()
		members := []Member{{Engine: &Engine{B: b, Policy: Policy{Project: "p"}}, Spool: spool}}
		before := dispatchState(t, b)
		at := time.Now().UnixMilli()
		var w pulseWriter
		defer w.close()
		if err := w.tick(b, members, at); err != nil {
			t.Fatal(err)
		}
		if w.store == nil {
			t.Fatal("pulse writer did not open telemetry for migrated Book")
		}
		after := dispatchState(t, b)
		if after.Seq != before.Seq || after.Last != before.Last || len(after.Signals) != len(before.Signals) {
			t.Fatalf("pulse tick wrote Book after migration: seq %d->%d signals %d->%d",
				before.Seq, after.Seq, len(before.Signals), len(after.Signals))
		}
		if got := spoolPulse(spool); got != at {
			t.Fatalf("spool heartbeat=%d want %d", got, at)
		}
		beats := pulseHeartbeats(t, b, generation)
		if beats["daemon"] != at || beats["p"] != at {
			t.Fatalf("migrated telemetry heartbeats=%v, want daemon and p at %d", beats, at)
		}
		if _, err := telemetry.OpenStoreReadOnly(pulsePath(t, b), ""); !errors.Is(err, telemetry.ErrGeneration) {
			t.Fatalf("migrated pulse store accepted empty generation: %v", err)
		}
	})

	t.Run("unmigrated", func(t *testing.T) {
		b := leaseBook(t, t.TempDir())
		spool := t.TempDir()
		members := []Member{{Engine: &Engine{B: b, Policy: Policy{Project: "p"}}, Spool: spool}}
		before := dispatchState(t, b)
		at := time.Now().UnixMilli()
		var w pulseWriter
		defer w.close()
		if err := w.tick(b, members, at); err != nil {
			t.Fatal(err)
		}
		after := dispatchState(t, b)
		if after.Seq != before.Seq || after.Last != before.Last || len(after.Signals) != len(before.Signals) {
			t.Fatalf("unmigrated pulse tick wrote Book: seq %d->%d", before.Seq, after.Seq)
		}
		beats := pulseHeartbeats(t, b, "")
		if beats["daemon"] != at || beats["p"] != at {
			t.Fatalf("unmigrated telemetry heartbeats=%v, want daemon and p at %d", beats, at)
		}
		if _, err := telemetry.OpenStoreReadOnly(pulsePath(t, b), strings.Repeat("e", 64)); !errors.Is(err, telemetry.ErrGeneration) {
			t.Fatalf("unmigrated pulse store accepted nonempty generation: %v", err)
		}
	})

	t.Run("generation_change_fails_closed_and_reopens", func(t *testing.T) {
		b := leaseBook(t, t.TempDir())
		spool := t.TempDir()
		members := []Member{{Engine: &Engine{B: b, Policy: Policy{Project: "p"}}, Spool: spool}}
		at := time.Now().UnixMilli()
		var w pulseWriter
		defer w.close()
		if err := w.tick(b, members, at); err != nil {
			t.Fatal(err)
		}
		if w.store == nil {
			t.Fatal("unmigrated pulse tick did not open store")
		}
		generation := strings.Repeat("e", 64)
		addValidMigrationReceipt(t, b, generation)
		afterReceipt := dispatchState(t, b)
		if err := w.tick(b, members, at+10_000); err != nil {
			t.Fatal(err)
		}
		if w.store != nil {
			t.Fatal("stale-generation pulse store remained open")
		}
		if got := spoolPulse(spool); got != at+10_000 {
			t.Fatalf("degraded tick spool=%d want %d", got, at+10_000)
		}
		if state := dispatchState(t, b); state.Seq != afterReceipt.Seq || state.Last != afterReceipt.Last {
			t.Fatal("degraded pulse tick wrote Book")
		}
		path := pulsePath(t, b)
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
		if err := w.tick(b, members, at+20_000); err != nil {
			t.Fatal(err)
		}
		if w.store == nil {
			t.Fatal("pulse store did not reopen after generation handover")
		}
		if state := dispatchState(t, b); state.Seq != afterReceipt.Seq || state.Last != afterReceipt.Last {
			t.Fatal("generation handover tick wrote Book")
		}
		beats := pulseHeartbeats(t, b, generation)
		if beats["daemon"] != at+20_000 || beats["p"] != at+20_000 {
			t.Fatalf("handover heartbeats=%v, want daemon and p at %d", beats, at+20_000)
		}
	})
}
