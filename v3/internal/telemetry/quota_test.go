package telemetry

import (
	"database/sql"
	"df3/internal/book"
	"df3/internal/runtime"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func migratedQuotaBook(t *testing.T, root, generation string) *book.Book {
	t.Helper()
	b, err := book.Open(filepath.Join(root, "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "seed"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "migration_receipt", func(x *book.Tx) error {
		x.Put(book.MigrationReceipt{
			ID:               generation,
			SourceHeadSHA256: generation,
			SourceSeq:        1,
			KeptRows:         1,
			BackupSHA256:     strings.Repeat("b", 64),
			PolicyVersion:    "test",
			AtMs:             x.At,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRoutingQuotaMigratedGeneration(t *testing.T) {
	generation := strings.Repeat("a", 64)
	seat := runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	id := seat.Provider + "/" + seat.Model
	now := time.Now().UnixMilli()
	for _, tc := range []struct {
		name       string
		storeGen   string
		tamper     bool
		wantQuota  int
		wantAccept bool
	}{
		{name: "pinned_to_source_head", storeGen: generation, wantQuota: 47, wantAccept: true},
		{name: "empty_generation_rejected", storeGen: ""},
		{name: "wrong_generation_rejected", storeGen: strings.Repeat("c", 64)},
		{name: "tampered_mac_rejected", storeGen: generation, tamper: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			b := migratedQuotaBook(t, root, generation)
			path, err := BookStorePath(b)
			if err != nil {
				t.Fatal(err)
			}
			store, err := OpenStore(path, tc.storeGen)
			if err != nil {
				t.Fatal(err)
			}
			pct := 47
			if err := store.ReplaceQuota(t.Context(), map[runtime.Seat]QuotaObservation{
				seat: {AtMs: now, Remaining: &pct},
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.tamper {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`UPDATE subscriptions SET mac=zeroblob(32)`); err != nil {
					db.Close()
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			state, err := b.View(0)
			if err != nil {
				t.Fatal(err)
			}
			got := RoutingQuota(t.Context(), b, state, []runtime.Seat{seat}, now, 900_000, nil)
			if tc.wantAccept {
				if got[id] != tc.wantQuota {
					t.Fatalf("routing quota=%v, want %s=%d", got, id, tc.wantQuota)
				}
			} else if len(got) != 0 {
				t.Fatalf("routing accepted rejected store: %v", got)
			}
		})
	}
	t.Run("cross_generation_mac_replay_rejected", func(t *testing.T) {
		root := t.TempDir()
		b := migratedQuotaBook(t, root, generation)
		path, err := BookStorePath(b)
		if err != nil {
			t.Fatal(err)
		}
		store, err := OpenStore(path, generation)
		if err != nil {
			t.Fatal(err)
		}
		pct := 47
		if err := store.ReplaceQuota(t.Context(), map[runtime.Seat]QuotaObservation{
			seat: {AtMs: now, Remaining: &pct},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		key, err := quotaKey(filepath.Dir(path), false)
		if err != nil {
			t.Fatal(err)
		}
		defer clear(key)
		// A valid row under the empty generation cannot be replayed into a
		// migrated store because the generation is bound into the MAC.
		row := SubscriptionRow{Seat: id, AtMs: now, Remaining: &pct, Status: "observed"}
		replay := quotaMAC(key, "", seat, row)
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE subscriptions SET mac=? WHERE seat=?`, replay, id); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		state, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		if got := RoutingQuota(t.Context(), b, state, []runtime.Seat{seat}, now, 900_000, nil); len(got) != 0 {
			t.Fatalf("routing accepted cross-generation MAC replay: %v", got)
		}
	})

}

func TestCheckQuotaBookStateGeneration(t *testing.T) {
	generation := strings.Repeat("a", 64)
	t.Run("stale_store_rejected", func(t *testing.T) {
		root := t.TempDir()
		b := migratedQuotaBook(t, root, generation)
		path, err := BookStorePath(b)
		if err != nil {
			t.Fatal(err)
		}
		store, err := OpenStore(path, "")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		state, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CheckQuotaBook(b); !errors.Is(err, ErrGeneration) {
			t.Fatalf("CheckQuotaBook accepted stale generation: %v", err)
		}
		if err := store.CheckQuotaBookState(b, state); !errors.Is(err, ErrGeneration) {
			t.Fatalf("CheckQuotaBookState accepted stale generation: %v", err)
		}
	})
	t.Run("pinned_store_uses_supplied_state", func(t *testing.T) {
		root := t.TempDir()
		b := migratedQuotaBook(t, root, generation)
		path, err := BookStorePath(b)
		if err != nil {
			t.Fatal(err)
		}
		store, err := OpenStore(path, generation)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		state, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CheckQuotaBook(b); err != nil {
			t.Fatalf("CheckQuotaBook rejected pinned generation: %v", err)
		}
		if err := store.CheckQuotaBookState(b, state); err != nil {
			t.Fatalf("CheckQuotaBookState rejected pinned generation: %v", err)
		}
		// The supplied state, not a second b.View(0), decides the generation.
		if err := store.CheckQuotaBookState(b, book.State{}); !errors.Is(err, ErrGeneration) {
			t.Fatalf("CheckQuotaBookState ignored supplied state: %v", err)
		}
	})
}

func TestRoutingQuotaUnmigratedGeneration(t *testing.T) {
	seat := runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	id := seat.Provider + "/" + seat.Model
	now := time.Now().UnixMilli()
	for _, tc := range []struct {
		name      string
		storeGen  string
		wantQuota int
	}{
		{name: "empty_generation_unchanged", storeGen: "", wantQuota: 39},
		{name: "nonempty_generation_rejected", storeGen: strings.Repeat("d", 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			b, err := book.Open(filepath.Join(root, "private", "book.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			path, err := BookStorePath(b)
			if err != nil {
				t.Fatal(err)
			}
			store, err := OpenStore(path, tc.storeGen)
			if err != nil {
				t.Fatal(err)
			}
			pct := 39
			if err := store.ReplaceQuota(t.Context(), map[runtime.Seat]QuotaObservation{
				seat: {AtMs: now, Remaining: &pct},
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			state, err := b.View(0)
			if err != nil {
				t.Fatal(err)
			}
			got := RoutingQuota(t.Context(), b, state, []runtime.Seat{seat}, now, 900_000, nil)
			if tc.wantQuota != 0 {
				if got[id] != tc.wantQuota {
					t.Fatalf("routing quota=%v, want %s=%d", got, id, tc.wantQuota)
				}
			} else if len(got) != 0 {
				t.Fatalf("unmigrated routing accepted nonempty-generation store: %v", got)
			}
		})
	}
}

func TestBookGenerationRejectsInvalidReceipts(t *testing.T) {
	generation := strings.Repeat("a", 64)
	valid := book.MigrationReceipt{ID: generation, SourceHeadSHA256: generation}
	if got, err := bookGeneration(book.State{}); err != nil || got != "" {
		t.Fatalf("empty state generation=%q err=%v", got, err)
	}
	if got, err := bookGeneration(book.State{MigrationReceipts: map[string]book.MigrationReceipt{generation: valid}}); err != nil || got != generation {
		t.Fatalf("valid receipt generation=%q err=%v", got, err)
	}
	for name, state := range map[string]book.State{
		"multiple": {MigrationReceipts: map[string]book.MigrationReceipt{
			generation:              valid,
			strings.Repeat("b", 64): {ID: strings.Repeat("b", 64), SourceHeadSHA256: strings.Repeat("b", 64)},
		}},
		"short":     {MigrationReceipts: map[string]book.MigrationReceipt{strings.Repeat("a", 63): {ID: strings.Repeat("a", 63), SourceHeadSHA256: strings.Repeat("a", 63)}}},
		"uppercase": {MigrationReceipts: map[string]book.MigrationReceipt{strings.Repeat("A", 64): {ID: strings.Repeat("A", 64), SourceHeadSHA256: strings.Repeat("A", 64)}}},
		"mismatch":  {MigrationReceipts: map[string]book.MigrationReceipt{generation: {ID: generation, SourceHeadSHA256: strings.Repeat("b", 64)}}},
	} {
		if _, err := bookGeneration(state); !errors.Is(err, ErrGeneration) {
			t.Fatalf("%s receipt accepted: %v", name, err)
		}
	}
}
