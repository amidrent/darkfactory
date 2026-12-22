package engine

import (
	"df3/internal/book"
	"df3/internal/runtime"
	"df3/internal/specreview"
	"df3/internal/telemetry"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var (
	devinSweSeat  = runtime.Seat{Provider: "devin", Family: "devin", Model: "swe-2.1"}
	devinOpusSeat = runtime.Seat{Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5"}
	agyNeonSeat   = runtime.Seat{Provider: "agy", Family: "google", Model: "gemini-4-neon"}
	agyOpusSeat   = runtime.Seat{Provider: "agy", Family: "anthropic", Model: "claude-opus-5.5"}
	codexAstra    = runtime.Seat{Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"}
	piAstraSeat   = runtime.Seat{Provider: "pi", Family: "openai", Model: "gpt-6.3-astra"}
	piZenDeepSeek = runtime.Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash-free"}
	piFlashSeat   = runtime.Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash"}
	piProSeat     = runtime.Seat{Provider: "pi", Family: "deepseek", Model: "deepseek-v4-pro"}
)

func openCollectorTestBook(t *testing.T, dir string) *book.Book {
	t.Helper()
	b, err := book.Open(filepath.Join(dir, "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

// A negative expectation means unknown, not an observed 0%. Check both
// representations and the absence of recurring Book signals on every read.
func checkQuotaStore(t *testing.T, b *book.Book, want map[runtime.Seat]int) int64 {
	t.Helper()
	state := dispatchState(t, b)
	for id, sig := range state.Signals {
		if strings.HasPrefix(id, "subscription:") || sig.Kind == "subscription" {
			t.Fatalf("subscription leaked into Book: %s", id)
		}
	}
	store, err := telemetry.OpenForBook(pulsePath(t, b), state, false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var revision int64
	if err := store.Snapshot(t.Context(), func(sn *telemetry.Snapshot) error {
		meta, err := sn.Meta()
		if err != nil {
			return err
		}
		revision = meta.Revision
		rows, err := sn.Subscriptions()
		if err != nil {
			return err
		}
		buckets, err := sn.QuotaSnapshots()
		if err != nil {
			return err
		}
		if len(rows) != len(want) {
			t.Fatalf("subscriptions=%d want %d", len(rows), len(want))
		}
		check := func(status string, remaining *int, pct int) bool {
			if pct < 0 {
				return status == "QUOTA_UNAVAILABLE" && remaining == nil
			}
			return status == "observed" && remaining != nil && *remaining == pct
		}
		for seat, pct := range want {
			var latest telemetry.SubscriptionRow
			for _, r := range rows {
				if r.Seat == key(seat) {
					latest = r
				}
			}
			if latest.AtMs <= 0 || len(latest.MAC) != 32 || !check(latest.Status, latest.Remaining, pct) {
				got := -1
				if latest.Remaining != nil {
					got = *latest.Remaining
				}
				t.Fatalf("%s: %s %d at %d (now %d), want %d", key(seat), latest.Status, got, latest.AtMs, time.Now().UnixMilli(), pct)
			}
			matches := 0
			for _, r := range buckets {
				if r.Seat == latest.Seat && r.BucketMs == latest.AtMs-latest.AtMs%300_000 && r.AtMs == latest.AtMs && check(r.Status, r.Remaining, pct) {
					matches++
				}
			}
			if matches != 1 {
				t.Fatalf("%s: %d matching five-minute buckets, want one", latest.Seat, matches)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return revision
}

func TestCollectorRejectsForeignStore(t *testing.T) {
	b := openCollectorTestBook(t, t.TempDir())
	other := openCollectorTestBook(t, t.TempDir())
	store, err := openQuotaStore(other)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := Collector{Book: b, Telemetry: store, Seats: []runtime.Seat{agentA}, Probes: map[string]Probe{"codex": {}}}
	if err := c.Refresh(t.Context()); err != telemetry.ErrGeneration {
		t.Fatalf("cross-Book collector: %v", err)
	}
	if revision, err := store.Revision(t.Context()); err != nil || revision != 0 || dispatchState(t, b).Seq != 0 {
		t.Fatal("cross-Book write", revision, err)
	}
}

func TestCollectorProbeTransitionsOnly(t *testing.T) {
	root := t.TempDir()
	b := openCollectorTestBook(t, root)
	store, err := openQuotaStore(b)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	file := filepath.Join(root, "probe")
	c := Collector{Book: b, Telemetry: store, Seats: []runtime.Seat{agentA, agentA}, Probes: map[string]Probe{"codex": {File: file}}}
	var last int64
	var rev int64
	for _, tc := range []struct {
		body     string
		pct, seq int
	}{
		{"71", 71, 1}, {"71", 71, 1}, {"22", 22, 1}, {"{", -1, 2}, {"{}", -1, 2},
		{`{"status":"error","percent":99}`, -1, 2}, {"0", 0, 3},
	} {
		if err := os.WriteFile(file, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := checkQuotaStore(t, b, map[runtime.Seat]int{agentA: tc.pct}); got != rev+1 {
			t.Fatalf("revision=%d want %d", got, rev+1)
		}
		rev++
		s := dispatchState(t, b)
		watermark, err := b.Watermark()
		if err != nil || watermark != tc.seq || s.Seq != tc.seq || len(s.Signals) != 2 {
			t.Fatalf("body=%q seq=%d watermark=%d signals=%d err=%v", tc.body, s.Seq, watermark, len(s.Signals), err)
		}
		status := "observed"
		if tc.pct < 0 {
			status = "QUOTA_UNAVAILABLE"
		}
		for _, kind := range []string{"probe", "probe_change"} {
			sig := s.Signals[kind+":codex"]
			if sig.Kind != kind || sig.Ref != status || sig.At != s.Last || sig.At < last {
				t.Fatalf("body=%q: bad %s transition: %+v", tc.body, kind, sig)
			}
		}
		last = s.Last
	}
}

func writeFakeBinary(t *testing.T, dir, name, script string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeDevinCreds(t *testing.T, home, body string, mode os.FileMode) string {
	t.Helper()
	credsDir := filepath.Join(home, ".local", "share", "devin")
	if err := os.MkdirAll(credsDir, 0700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(credsDir, "credentials.toml")
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDevinFallbackSweOnlyAndNoOpusInheritance(t *testing.T) {
	t.Run("credentials_file_regular_0600", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		homeDir := filepath.Join(root, "home")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		// Exit 1 on auth status to prove 0600 credentials.toml alone suffices when devin binary exists.
		writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
		writeDevinCreds(t, homeDir, "profile = \"local\"\n", 0600)
		t.Setenv("PATH", binDir)
		t.Setenv("HOME", homeDir)

		b := openCollectorTestBook(t, root)
		seats := []runtime.Seat{devinSweSeat, devinOpusSeat}
		c := Collector{Book: b, Seats: seats}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		s, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Signals["probe:devin"].Ref; got != "observed" {
			t.Fatalf("probe:devin = %q, want observed", got)
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{devinSweSeat: 100, devinOpusSeat: -1})

		eng := Engine{B: b, Policy: Policy{Seats: seats}}
		q := eng.quota()
		if q[key(devinSweSeat)] != 100 {
			t.Fatalf("quota swe-2.1 = %d, want 100 (map=%v)", q[key(devinSweSeat)], q)
		}
		if _, exists := q[key(devinOpusSeat)]; exists {
			t.Fatalf("paid opus seat unexpectedly received quota: %v", q)
		}
	})

	t.Run("credentials_symlink_to_0600_isolated_cli_home", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		hostDir := filepath.Join(root, "host")
		homeDir := filepath.Join(root, "cli-home")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(hostDir, 0700); err != nil {
			t.Fatal(err)
		}
		writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
		target := filepath.Join(hostDir, "credentials.toml")
		if err := os.WriteFile(target, []byte("profile = \"isolated\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		credsDir := filepath.Join(homeDir, ".local", "share", "devin")
		if err := os.MkdirAll(credsDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(credsDir, "credentials.toml")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		t.Setenv("HOME", homeDir)

		b := openCollectorTestBook(t, root)
		c := Collector{Book: b, Seats: []runtime.Seat{devinSweSeat, devinOpusSeat}}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		s, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		if s.Signals["probe:devin"].Ref != "observed" {
			t.Fatal("symlinked 0600 credentials failed")
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{devinSweSeat: 100, devinOpusSeat: -1})
	})

	t.Run("auth_status_exits_zero_without_credentials_file", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		homeDir := filepath.Join(root, "home")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(homeDir, 0700); err != nil {
			t.Fatal(err)
		}
		writeFakeBinary(t, binDir, "devin", "#!/bin/sh\n[ \"$1\" = \"auth\" ] && [ \"$2\" = \"status\" ]\n", 0700)
		t.Setenv("PATH", binDir)
		t.Setenv("HOME", homeDir)

		b := openCollectorTestBook(t, root)
		c := Collector{Book: b, Seats: []runtime.Seat{devinSweSeat, devinOpusSeat}}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		s, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		if s.Signals["probe:devin"].Ref != "observed" {
			t.Fatal("auth status fallback failed")
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{devinSweSeat: 100, devinOpusSeat: -1})
	})

	t.Run("opus_only_seat_not_auto_granted", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		homeDir := filepath.Join(root, "home")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 0\n", 0700)
		writeDevinCreds(t, homeDir, "profile = \"local\"\n", 0600)
		t.Setenv("PATH", binDir)
		t.Setenv("HOME", homeDir)

		b := openCollectorTestBook(t, root)
		c := Collector{Book: b, Seats: []runtime.Seat{devinOpusSeat}}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		s, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Signals["probe:devin"].Ref; got != "QUOTA_UNAVAILABLE" {
			t.Fatalf("probe:devin = %q, want QUOTA_UNAVAILABLE", got)
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{devinOpusSeat: -1})
	})
}

func TestDevinFallbackNegativeFailClosed(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, binDir, homeDir string)
	}{
		{
			name: "missing_binary",
			setup: func(t *testing.T, binDir, homeDir string) {
				writeDevinCreds(t, homeDir, "profile = \"local\"\n", 0600)
			},
		},
		{
			name: "non_executable_binary",
			setup: func(t *testing.T, binDir, homeDir string) {
				writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 0\n", 0600)
				writeDevinCreds(t, homeDir, "profile = \"local\"\n", 0600)
			},
		},
		{
			name: "missing_creds_and_unauthenticated",
			setup: func(t *testing.T, binDir, homeDir string) {
				writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
			},
		},
		{
			name: "empty_creds",
			setup: func(t *testing.T, binDir, homeDir string) {
				writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
				writeDevinCreds(t, homeDir, "", 0600)
			},
		},
		{
			name: "world_readable_creds",
			setup: func(t *testing.T, binDir, homeDir string) {
				writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
				writeDevinCreds(t, homeDir, "profile = \"local\"\n", 0644)
			},
		},
		{
			name: "group_readable_creds",
			setup: func(t *testing.T, binDir, homeDir string) {
				writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
				writeDevinCreds(t, homeDir, "profile = \"local\"\n", 0640)
			},
		},
		{
			name: "directory_creds",
			setup: func(t *testing.T, binDir, homeDir string) {
				writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
				if err := os.MkdirAll(filepath.Join(homeDir, ".local", "share", "devin", "credentials.toml"), 0700); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink_to_world_readable_creds",
			setup: func(t *testing.T, binDir, homeDir string) {
				writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
				target := filepath.Join(homeDir, "bad-creds.toml")
				if err := os.WriteFile(target, []byte("profile = \"bad\"\n"), 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0644); err != nil {
					t.Fatal(err)
				}
				credsDir := filepath.Join(homeDir, ".local", "share", "devin")
				if err := os.MkdirAll(credsDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(credsDir, "credentials.toml")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "dangling_symlink_creds",
			setup: func(t *testing.T, binDir, homeDir string) {
				writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
				credsDir := filepath.Join(homeDir, ".local", "share", "devin")
				if err := os.MkdirAll(credsDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(homeDir, "missing.toml"), filepath.Join(credsDir, "credentials.toml")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			binDir := filepath.Join(root, "bin")
			homeDir := filepath.Join(root, "home")
			if err := os.MkdirAll(binDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(homeDir, 0700); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, binDir, homeDir)
			t.Setenv("PATH", binDir)
			t.Setenv("HOME", homeDir)

			b := openCollectorTestBook(t, root)
			c := Collector{Book: b, Seats: []runtime.Seat{devinSweSeat, devinOpusSeat}}
			if err := c.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			s, err := b.View(0)
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Signals["probe:devin"].Ref; got != "QUOTA_UNAVAILABLE" {
				t.Fatalf("probe:devin = %q, want QUOTA_UNAVAILABLE", got)
			}
			checkQuotaStore(t, b, map[runtime.Seat]int{devinSweSeat: -1, devinOpusSeat: -1})
		})
	}
}

func TestDevinExplicitPerSeatUsageAndNoTopLevelBroadcast(t *testing.T) {
	t.Run("devin_usage_json_per_seat_including_opus", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		homeDir := filepath.Join(root, "home")
		stateDir := filepath.Join(homeDir, ".local", "state", "darkfactory")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		payload := fmt.Sprintf(`{"at":%d,"remaining":{"devin/swe-2.1":72,"devin/claude-opus-5.5":35}}`, time.Now().UnixMilli())
		if err := os.WriteFile(filepath.Join(stateDir, "devin-usage.json"), []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		t.Setenv("HOME", homeDir)

		b := openCollectorTestBook(t, root)
		seats := []runtime.Seat{devinSweSeat, devinOpusSeat}
		c := Collector{Book: b, Seats: seats}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		eng := Engine{B: b, Policy: Policy{Seats: seats}}
		q := eng.quota()
		if q[key(devinSweSeat)] != 72 || q[key(devinOpusSeat)] != 35 {
			t.Fatalf("got quota %v, want swe=72 opus=35", q)
		}
	})

	t.Run("devin_usage_json_top_level_percent_never_broadcast_to_opus", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		homeDir := filepath.Join(root, "home")
		stateDir := filepath.Join(homeDir, ".local", "state", "darkfactory")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		payload := fmt.Sprintf(`{"at":%d,"percent":90}`, time.Now().UnixMilli())
		if err := os.WriteFile(filepath.Join(stateDir, "devin-usage.json"), []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		t.Setenv("HOME", homeDir)

		b := openCollectorTestBook(t, root)
		seats := []runtime.Seat{devinSweSeat, devinOpusSeat}
		c := Collector{Book: b, Seats: seats}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		eng := Engine{B: b, Policy: Policy{Seats: seats}}
		q := eng.quota()
		if q[key(devinSweSeat)] != 90 {
			t.Fatalf("swe-2.1 = %d, want 90", q[key(devinSweSeat)])
		}
		if _, exists := q[key(devinOpusSeat)]; exists {
			t.Fatalf("top-level percent leaked to paid opus seat: %v", q)
		}
	})

	t.Run("devin_usage_cli_per_seat_and_headers", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		homeDir := filepath.Join(root, "home")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(homeDir, 0700); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UnixMilli()
		script := fmt.Sprintf("#!/bin/sh\nprintf '{\"at\":%d,\"remaining\":{\"devin/swe-2.1\":84},\"headers\":{\"devin/claude-opus-5.5\":{\"x-remaining-7d-percent\":\"63\"}}}'\n", now)
		writeFakeBinary(t, binDir, "devin-usage", script, 0700)
		t.Setenv("PATH", binDir)
		t.Setenv("HOME", homeDir)

		b := openCollectorTestBook(t, root)
		seats := []runtime.Seat{devinSweSeat, devinOpusSeat}
		c := Collector{Book: b, Seats: seats}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		eng := Engine{B: b, Policy: Policy{Seats: seats}}
		q := eng.quota()
		if q[key(devinSweSeat)] != 84 || q[key(devinOpusSeat)] != 63 {
			t.Fatalf("got quota %v, want swe=84 opus=63", q)
		}
	})

	t.Run("historical_operator_signal_replays_but_cannot_restore_omitted_opus", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		homeDir := filepath.Join(root, "home")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
		writeDevinCreds(t, homeDir, "profile = \"local\"\n", 0600)
		t.Setenv("PATH", binDir)
		t.Setenv("HOME", homeDir)

		b := openCollectorTestBook(t, root)
		if err := b.Change(0, "operator_budget", func(x *book.Tx) error {
			x.Put(book.Signal{ID: "subscription:" + key(devinOpusSeat), Kind: "subscription", At: x.At, Ref: "40"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		seats := []runtime.Seat{devinSweSeat, devinOpusSeat}
		c := Collector{Book: b, Seats: seats}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		eng := Engine{B: b, Policy: Policy{Seats: seats}}
		q := eng.quota()
		if _, exists := q[key(devinOpusSeat)]; exists || q[key(devinSweSeat)] != 100 {
			t.Fatalf("legacy signal restored an omitted seat: %v", q)
		}
		legacy := dispatchState(t, b).Signals["subscription:"+key(devinOpusSeat)]
		history, err := b.View(legacy.At)
		if err != nil || history.Seq != 1 || telemetry.ReplayQuota(history, seats, legacy.At, quotaGrace.Milliseconds())[key(devinOpusSeat)] != 40 {
			t.Fatalf("historical observation lost: %v", err)
		}
	})
}

func TestDevinLimitCooldownRespected(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	homeDir := filepath.Join(root, "home")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeFakeBinary(t, binDir, "devin", "#!/bin/sh\nexit 1\n", 0700)
	writeDevinCreds(t, homeDir, "profile = \"local\"\n", 0600)
	t.Setenv("PATH", binDir)
	t.Setenv("HOME", homeDir)

	b := openCollectorTestBook(t, root)
	now := time.Now().UnixMilli()
	if err := b.Change(now, "rate_limited", func(x *book.Tx) error {
		x.Put(book.Signal{ID: "quota:" + key(devinSweSeat), Kind: "quota", Ref: "0", At: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	seats := []runtime.Seat{devinSweSeat, devinOpusSeat}
	c := Collector{Book: b, Seats: seats}
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	eng := Engine{B: b, Policy: Policy{Seats: seats}}
	q := eng.quota()
	if q[key(devinSweSeat)] != 0 {
		t.Fatalf("active LIMIT cooldown ignored: swe-2.1 = %d, want 0", q[key(devinSweSeat)])
	}
	if _, exists := q[key(devinOpusSeat)]; exists {
		t.Fatalf("paid opus seat unexpectedly granted during swe-2.1 cooldown: %v", q)
	}

	// Once cooldown expires (>5m old), swe-2.1 returns to observed 100.
	if err := b.Change(0, "cooldown_expired", func(x *book.Tx) error {
		x.Put(book.Signal{ID: "quota:" + key(devinSweSeat), Kind: "quota", Ref: "0", At: now - 305000})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	q = eng.quota()
	if q[key(devinSweSeat)] != 100 {
		t.Fatalf("after cooldown expiry: swe-2.1 = %d, want 100", q[key(devinSweSeat)])
	}
}

func TestAgyGroupQuotaIsolationAndNoBareFallback(t *testing.T) {
	divergentJSON := `{"command":{"data":{"groups":[
		{"name":"Gemini Models","buckets":[{"remaining_fraction":0.86},{"remaining_fraction":0.19}]},
		{"name":"Claude and GPT models","buckets":[{"remaining_fraction":0.68},{"remaining_fraction":0.91}]}
	]}}}`

	t.Run("divergent_groups_explicit_file_and_cli", func(t *testing.T) {
		root := t.TempDir()
		agyFile := filepath.Join(root, "agy.json")
		if err := os.WriteFile(agyFile, []byte(divergentJSON), 0600); err != nil {
			t.Fatal(err)
		}
		b := openCollectorTestBook(t, root)
		seats := []runtime.Seat{agyNeonSeat, agyOpusSeat}
		c := Collector{Book: b, Seats: seats, Probes: map[string]Probe{"agy": {File: agyFile}}}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		eng := Engine{B: b, Policy: Policy{Seats: seats}}
		q := eng.quota()
		if q[key(agyNeonSeat)] != 19 || q[key(agyOpusSeat)] != 68 {
			t.Fatalf("got AGY quotas %v, want neon=19 opus=68", q)
		}

		// Also verify default `agy usage --json` CLI path.
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(binDir, 0700); err != nil {
			t.Fatal(err)
		}
		writeFakeBinary(t, binDir, "agy", "#!/bin/sh\nif [ \"$1\" = \"usage\" ] && [ \"$2\" = \"--json\" ]; then /bin/cat "+agyFile+"; else exit 1; fi\n", 0700)
		t.Setenv("PATH", binDir)
		b2 := openCollectorTestBook(t, filepath.Join(root, "cli"))
		cCLI := Collector{Book: b2, Seats: seats}
		if err := cCLI.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		eng2 := Engine{B: b2, Policy: Policy{Seats: seats}}
		q2 := eng2.quota()
		if q2[key(agyNeonSeat)] != 19 || q2[key(agyOpusSeat)] != 68 {
			t.Fatalf("CLI AGY quotas %v, want neon=19 opus=68", q2)
		}
	})

	t.Run("never_fallback_bare_percent_or_cross_family_broadcast", func(t *testing.T) {
		root := t.TempDir()
		seats := []runtime.Seat{agyNeonSeat, agyOpusSeat}
		for _, tc := range []struct {
			name string
			body string
			want map[string]int
		}{
			{"bare_integer", "42", map[string]int{}},
			{"top_level_percent", fmt.Sprintf(`{"at":%d,"percent":85}`, time.Now().UnixMilli()), map[string]int{}},
			{"only_gemini_group", `{"command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"remaining_fraction":0.50}]}]}}}`, map[string]int{key(agyNeonSeat): 50}},
			{"only_claude_group", `{"command":{"data":{"groups":[{"name":"Claude and GPT models","buckets":[{"remaining_fraction":0.70}]}]}}}`, map[string]int{key(agyOpusSeat): 70}},
			{"invalid_claude_bucket_isolates_google", `{"command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"remaining_fraction":0.40}]},{"name":"Claude and GPT models","buckets":[{"remaining_fraction":null}]}]}}}`, map[string]int{key(agyNeonSeat): 40}},
			{"out_of_range_google_bucket_isolates_claude", `{"command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"remaining_fraction":1.2}]},{"name":"Claude and GPT models","buckets":[{"remaining_fraction":0.60}]}]}}}`, map[string]int{key(agyOpusSeat): 60}},
			{"negative_bucket_invalidates_group", `{"command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"remaining_fraction":-0.1}]},{"name":"Claude and GPT models","buckets":[{"remaining_fraction":0.60}]}]}}}`, map[string]int{key(agyOpusSeat): 60}},
			{"explicit_remaining_per_seat", `{"Remaining":{"agy/claude-opus-5.5":55}}`, map[string]int{key(agyOpusSeat): 55}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := filepath.Join(root, tc.name+".json")
				if err := os.WriteFile(f, []byte(tc.body), 0600); err != nil {
					t.Fatal(err)
				}
				c := Collector{Seats: seats, Probes: map[string]Probe{"agy": {File: f}}}
				got := c.collect(t.Context(), "agy")
				if len(got) != len(tc.want) {
					t.Fatalf("collect(%s) = %v, want %v", tc.name, got, tc.want)
				}
				for k, v := range tc.want {
					if got[k] != v {
						t.Fatalf("collect(%s)[%s] = %d, want %d", tc.name, k, got[k], v)
					}
				}
			})
		}
	})
}

func TestAgyScopedRefreshInvalidationBlocksEngineAndSpecReview(t *testing.T) {
	bothGroups := `{"command":{"data":{"groups":[
		{"name":"Gemini Models","buckets":[{"remaining_fraction":0.19}]},
		{"name":"Claude and GPT models","buckets":[{"remaining_fraction":0.68}]}
	]}}}`
	onlyGemini := `{"command":{"data":{"groups":[
		{"name":"Gemini Models","buckets":[{"remaining_fraction":0.25}]}
	]}}}`
	prodRoleProviders := map[string][]string{
		"teamlead":    {"agy/gemini-4-neon"},
		"worker":      {"codex", "agy/gemini-4-neon"},
		"critic":      {"codex", "agy/gemini-4-neon"},
		"spec_review": {"codex", "agy/gemini-4-neon"},
		"arbiter":     {"agy/claude-opus-5.5", "codex", "agy/gemini-4-neon"},
	}

	setup := func(t *testing.T) (string, *book.Book, Collector, *Engine, string, string) {
		t.Helper()
		root := t.TempDir()
		b := openCollectorTestBook(t, root)
		agyFile := filepath.Join(root, "agy.json")
		codexFile := filepath.Join(root, "codex.json")
		if err := os.WriteFile(agyFile, []byte(bothGroups), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(codexFile, []byte(`{"Remaining":{"codex/gpt-6.3-astra":82}}`), 0600); err != nil {
			t.Fatal(err)
		}
		seats := []runtime.Seat{agyNeonSeat, codexAstra, agyOpusSeat}
		c := Collector{
			Book:  b,
			Seats: seats,
			Probes: map[string]Probe{
				"agy":   {File: agyFile},
				"codex": {File: codexFile},
			},
		}
		eng := &Engine{B: b, Policy: Policy{Seats: seats, RoleProviders: prodRoleProviders}}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		return root, b, c, eng, agyFile, codexFile
	}

	t.Run("missing_claude_group_invalidates_only_opus", func(t *testing.T) {
		_, b, c, eng, agyFile, _ := setup(t)
		// Before invalidation, both engine D-137 and specreview D-137 route to Opus.
		auditTask := book.Task{Profile: book.ProfileFeature, SecurityAudit: true, Stage3Required: true}
		if seat, err := eng.routeReviewForTask("critic", auditTask, "", eng.quota(), agyNeonSeat.Family); err != nil || seat != agyOpusSeat {
			t.Fatalf("pre-invalidation engine D-137 = %+v err=%v, want Opus", seat, err)
		}
		stPre, _ := b.View(0)
		panel := specreview.Config{Book: b, Seats: eng.Seats}
		srQPre := panel.ResolveBookQuotaAt(t.Context(), stPre, time.Now().UnixMilli())
		if seat, err := specreview.SelectSeat(eng.Seats, prodRoleProviders, srQPre, []string{"google"}, true); err != nil || seat != agyOpusSeat {
			t.Fatalf("pre-invalidation specreview D-137 = %+v err=%v, want Opus", seat, err)
		}

		// Refresh with missing "Claude and GPT models" group.
		if err := os.WriteFile(agyFile, []byte(onlyGemini), 0600); err != nil {
			t.Fatal(err)
		}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}

		st, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{agyOpusSeat: -1, agyNeonSeat: 25, codexAstra: 82})
		// Engine routing blocks immediately.
		q := eng.quota()
		if _, known := q[key(agyOpusSeat)]; q[key(agyNeonSeat)] != 25 || known {
			t.Fatalf("post-invalidation engine quota = %v, want neon=25 opus=unknown", q)
		}
		if _, err := eng.routeReviewForTask("critic", auditTask, "", q, agyNeonSeat.Family); err != errQuota {
			t.Fatalf("engine D-137 must immediately fail with errQuota, got %v", err)
		}
		// Stage 3 specreview routing blocks immediately.
		srQ := panel.ResolveBookQuotaAt(t.Context(), st, time.Now().UnixMilli())
		if _, known := srQ[key(agyOpusSeat)]; known || srQ[key(agyNeonSeat)] != 25 {
			t.Fatalf("post-invalidation specreview quota = %v, want neon=25 opus=unknown", srQ)
		}
		if _, err := specreview.SelectSeat(eng.Seats, prodRoleProviders, srQ, []string{"google"}, true); err == nil {
			t.Fatalf("specreview D-137 must immediately fail closed after Opus invalidation")
		}
	})

	t.Run("malformed_agy_json_invalidates_all_agy_seats", func(t *testing.T) {
		_, b, c, eng, agyFile, _ := setup(t)
		if err := os.WriteFile(agyFile, []byte(`{malformed`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		st, _ := b.View(0)
		if st.Signals["probe:agy"].Ref != "QUOTA_UNAVAILABLE" {
			t.Fatalf("probe:agy = %q, want QUOTA_UNAVAILABLE", st.Signals["probe:agy"].Ref)
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{agyOpusSeat: -1, agyNeonSeat: -1, codexAstra: 82})
		q := eng.quota()
		if q[key(agyNeonSeat)] != 0 || q[key(agyOpusSeat)] != 0 || q[key(codexAstra)] != 82 {
			t.Fatalf("unexpected quota after malformed AGY: %v", q)
		}
		srQ := (specreview.Config{Book: b, Seats: eng.Seats}).ResolveBookQuotaAt(t.Context(), st, time.Now().UnixMilli())
		if _, err := specreview.SelectSeat(eng.Seats, prodRoleProviders, srQ, []string{"openai"}, false); err == nil {
			t.Fatalf("expected specreview to fail closed when both AGY seats invalidated")
		}
	})

	t.Run("stale_files_invalidate_all_omitted_seats", func(t *testing.T) {
		_, b, c, eng, agyFile, codexFile := setup(t)
		stale := time.Now().Add(-8 * time.Minute)
		if err := os.Chtimes(agyFile, stale, stale); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(codexFile, stale, stale); err != nil {
			t.Fatal(err)
		}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{agyOpusSeat: -1, agyNeonSeat: -1, codexAstra: -1})
		if q := eng.quota(); len(q) != 0 {
			t.Fatalf("unexpected quota after stale files: %v", q)
		}
	})

	t.Run("preserves_quota_zero_cooldown_receipt", func(t *testing.T) {
		_, b, c, eng, agyFile, _ := setup(t)
		now := time.Now().UnixMilli()
		if err := b.Change(now, "rate_limited", func(x *book.Tx) error {
			x.Put(book.Signal{ID: "quota:" + key(agyNeonSeat), Kind: "quota", At: x.At, Ref: "0"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Malformed refresh invalidates the probe but must not overwrite quota:<id>.
		if err := os.WriteFile(agyFile, []byte(`{bad`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Recovery refresh sets subscription back to 19, yet active 5m quota:<id>=0 receipt MUST still win.
		if err := os.WriteFile(agyFile, []byte(bothGroups), 0600); err != nil {
			t.Fatal(err)
		}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		st, _ := b.View(0)
		if st.Signals["quota:"+key(agyNeonSeat)].Ref != "0" {
			t.Fatalf("quota:<id> receipt was altered: %+v", st.Signals["quota:"+key(agyNeonSeat)])
		}
		q := eng.quota()
		if q[key(agyNeonSeat)] != 0 || q[key(agyOpusSeat)] != 68 {
			t.Fatalf("expected neon cooldown=0 and opus=68, got %v", q)
		}
		srQ := (specreview.Config{Book: b, Seats: eng.Seats}).ResolveBookQuotaAt(t.Context(), st, time.Now().UnixMilli())
		if srQ[key(agyNeonSeat)] != 0 || srQ[key(agyOpusSeat)] != 68 {
			t.Fatalf("expected specreview neon cooldown=0 and opus=68, got %v", srQ)
		}
	})
}

func TestPiDeepSeekFreeNeverInheritsGenericPiQuota(t *testing.T) {
	root := t.TempDir()
	seats := []runtime.Seat{piAstraSeat, piZenDeepSeek}

	// 1. Generic provider-level percent must populate pi/gpt-6.3-astra but NEVER pi/deepseek-v4.1-flash-free.
	genericFile := filepath.Join(root, "pi-generic.json")
	if err := os.WriteFile(genericFile, []byte(fmt.Sprintf(`{"at":%d,"percent":80}`, time.Now().UnixMilli())), 0600); err != nil {
		t.Fatal(err)
	}
	c := Collector{Seats: seats, Probes: map[string]Probe{"pi": {File: genericFile}}}
	got := c.collect(t.Context(), "pi")
	if got[key(piAstraSeat)] != 80 {
		t.Fatalf("expected pi/gpt-6.3-astra=80, got %v", got)
	}
	if _, exists := got[key(piZenDeepSeek)]; exists {
		t.Fatalf("pi/deepseek-v4.1-flash-free must NEVER inherit generic pi percent: %v", got)
	}

	// 2. Bare integer must also NOT populate pi/deepseek-v4.1-flash-free.
	bareFile := filepath.Join(root, "pi-bare.txt")
	if err := os.WriteFile(bareFile, []byte("75"), 0600); err != nil {
		t.Fatal(err)
	}
	cBare := Collector{Seats: seats, Probes: map[string]Probe{"pi": {File: bareFile}}}
	gotBare := cBare.collect(t.Context(), "pi")
	if gotBare[key(piAstraSeat)] != 75 {
		t.Fatalf("expected pi/gpt-6.3-astra=75, got %v", gotBare)
	}
	if _, exists := gotBare[key(piZenDeepSeek)]; exists {
		t.Fatalf("pi/deepseek-v4.1-flash-free must NEVER inherit bare pi percent: %v", gotBare)
	}

	// 3. Explicit per-seat Remaining and Headers ARE honored for pi/deepseek-v4.1-flash-free.
	remFile := filepath.Join(root, "pi-remaining.json")
	if err := os.WriteFile(remFile, []byte(fmt.Sprintf(`{"at":%d,"remaining":{"pi/deepseek-v4.1-flash-free":55}}`, time.Now().UnixMilli())), 0600); err != nil {
		t.Fatal(err)
	}
	cRem := Collector{Seats: seats, Probes: map[string]Probe{"pi": {File: remFile}}}
	if gotRem := cRem.collect(t.Context(), "pi"); gotRem[key(piZenDeepSeek)] != 55 {
		t.Fatalf("expected explicit remaining=55 for pi/deepseek-v4.1-flash-free, got %v", gotRem)
	}

	hdrFile := filepath.Join(root, "pi-headers.json")
	if err := os.WriteFile(hdrFile, []byte(fmt.Sprintf(`{"at":%d,"headers":{"pi/deepseek-v4.1-flash-free":{"x-remaining-7d-percent":"61"}}}`, time.Now().UnixMilli())), 0600); err != nil {
		t.Fatal(err)
	}
	cHdr := Collector{Seats: seats, Probes: map[string]Probe{"pi": {File: hdrFile}}}
	if gotHdr := cHdr.collect(t.Context(), "pi"); gotHdr[key(piZenDeepSeek)] != 61 {
		t.Fatalf("expected explicit header=61 for pi/deepseek-v4.1-flash-free, got %v", gotHdr)
	}
}

func openCodeFeedModernJSON(now time.Time, rolling, weekly, monthly float64) string {
	future := now.Add(time.Hour).Format(time.RFC3339)
	return fmt.Sprintf(`{"at":%d,"usage":{"rolling":{"percent":%g,"resetsAt":%q},"weekly":{"percent":%g,"resetsAt":%q},"monthly":{"percent":%g,"resetsAt":%q}}}`,
		now.UnixMilli(), rolling, future, weekly, future, monthly, future)
}

func openCodeFeedLegacyJSON(now time.Time, rolling, weekly, monthly float64) string {
	return fmt.Sprintf(`{"at":%d,"rollingUsage":{"usagePercent":%g},"weeklyUsage":{"usagePercent":%g},"monthlyUsage":{"usagePercent":%g}}`,
		now.UnixMilli(), rolling, weekly, monthly)
}

func TestUsagePercentOpenCodeGoRequiresAllThreeWindows(t *testing.T) {
	now := time.Now()
	future := now.Add(time.Hour).Format(time.RFC3339)
	past := now.Add(-time.Hour).Format(time.RFC3339)
	modernComplete := openCodeFeedModernJSON(now, 12, 28, 40)
	legacyComplete := openCodeFeedLegacyJSON(now, 12, 28, 40)

	cases := []struct {
		name   string
		raw    string
		want   int
		wantOK bool
	}{
		{"modern_complete_non_100", modernComplete, 60, true},
		{"legacy_complete_non_100", legacyComplete, 60, true},
		{"modern_envelope", fmt.Sprintf(`{"opencode-go":%s}`, modernComplete), 60, true},
		{"legacy_envelope_opencode", fmt.Sprintf(`{"opencode":%s}`, legacyComplete), 60, true},
		{"modern_rolling_only", fmt.Sprintf(`{"at":%d,"usage":{"rolling":{"percent":12}}}`, now.UnixMilli()), 0, false},
		{"modern_missing_monthly", fmt.Sprintf(`{"at":%d,"usage":{"rolling":{"percent":12},"weekly":{"percent":28}}}`, now.UnixMilli()), 0, false},
		{"legacy_missing_weekly", fmt.Sprintf(`{"at":%d,"rollingUsage":{"usagePercent":12},"monthlyUsage":{"usagePercent":40}}`, now.UnixMilli()), 0, false},
		{"quota_pct_and_windows_only", fmt.Sprintf(`{"at":%d,"quotaPct":40,"windows":[{"usedPercent":10}]}`, now.UnixMilli()), 0, false},
		{"quota_pct_plus_partial_rolling", fmt.Sprintf(`{"at":%d,"quotaPct":40,"usage":{"rolling":{"percent":12}}}`, now.UnixMilli()), 0, false},
		{"modern_out_of_range", openCodeFeedModernJSON(now, 12, 104, 40), 0, false},
		{"modern_negative", openCodeFeedModernJSON(now, -1, 28, 40), 0, false},
		{"modern_expired_reset", fmt.Sprintf(`{"usage":{"rolling":{"percent":12,"resetsAt":%q},"weekly":{"percent":28},"monthly":{"percent":40}}}`, past), 0, false},
		{"modern_future_reset", fmt.Sprintf(`{"usage":{"rolling":{"percent":12,"resetsAt":%q},"weekly":{"percent":28,"resetsAt":%q},"monthly":{"percent":40,"resetsAt":%q}}}`, future, future, future), 60, true},
		{"status_error", fmt.Sprintf(`{"status":"error","usage":{"rolling":{"percent":12},"weekly":{"percent":28},"monthly":{"percent":40}}}`), 0, false},
		{"stale_at", fmt.Sprintf(`{"at":%d,"usage":{"rolling":{"percent":12},"weekly":{"percent":28},"monthly":{"percent":40}}}`, now.Add(-10*time.Minute).UnixMilli()), 0, false},
		{"future_at", fmt.Sprintf(`{"at":%d,"usage":{"rolling":{"percent":12},"weekly":{"percent":28},"monthly":{"percent":40}}}`, now.Add(time.Minute).UnixMilli()), 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := usagePercent([]byte(tc.raw), "opencode-go", now)
			if ok != tc.wantOK || (ok && got != tc.want) {
				t.Fatalf("usagePercent(opencode-go) = (%d,%v), want (%d,%v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}

	// Generic provider=="opencode" keeps backward-compatible partial-subset behavior.
	genericCases := []struct {
		name   string
		raw    string
		want   int
		wantOK bool
	}{
		{"legacy_partial_rolling_weekly", `{"rollingUsage":{"usagePercent":85},"weeklyUsage":{"usagePercent":64}}`, 15, true},
		{"modern_partial_weekly_monthly", `{"usage":{"weekly":{"percent":17},"monthly":{"percent":31}}}`, 69, true},
		{"quota_pct_only", `{"quotaPct":90}`, 10, true},
		{"rolling_only", `{"at":0,"usage":{"rolling":{"percent":12}}}`, 88, true},
	}
	for _, tc := range genericCases {
		t.Run("generic_"+tc.name, func(t *testing.T) {
			got, ok := usagePercent([]byte(tc.raw), "opencode", now)
			if ok != tc.wantOK || (ok && got != tc.want) {
				t.Fatalf("usagePercent(opencode) = (%d,%v), want (%d,%v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestCollectorOpenCodeGoFeedBindingMatrix(t *testing.T) {
	setup := func(t *testing.T) (string, string, string, map[string]Probe) {
		t.Helper()
		root := t.TempDir()
		home := filepath.Join(root, "home")
		bin := filepath.Join(root, "bin")
		for _, d := range []string{home, bin} {
			if err := os.MkdirAll(d, 0700); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("HOME", home)
		t.Setenv("PATH", bin+":/usr/bin:/bin")
		piSrc := filepath.Join(root, "pi-src.json")
		if err := os.WriteFile(piSrc, []byte(fmt.Sprintf(`{"at":%d,"percent":80}`, time.Now().UnixMilli())), 0600); err != nil {
			t.Fatal(err)
		}
		return root, home, bin, map[string]Probe{"pi": {File: piSrc}}
	}

	seats := []runtime.Seat{piFlashSeat, piProSeat, piAstraSeat, piZenDeepSeek}

	t.Run("modern_three_windows_populates_both_paid_seats_without_pi_usage", func(t *testing.T) {
		root, _, _, probes := setup(t)
		feed := filepath.Join(root, "open.json")
		if err := os.WriteFile(feed, []byte(openCodeFeedModernJSON(time.Now(), 12, 28, 40)), 0600); err != nil {
			t.Fatal(err)
		}
		probes["opencode"] = Probe{File: feed}
		got := (Collector{Seats: seats, Probes: probes}).collect(t.Context(), "pi")
		if got[key(piFlashSeat)] != 60 || got[key(piProSeat)] != 60 || got[key(piAstraSeat)] != 80 {
			t.Fatalf("unexpected paid/generic map: %v", got)
		}
		if _, exists := got[key(piZenDeepSeek)]; exists {
			t.Fatalf("free Zen seat must stay isolated from opencode-go feed: %v", got)
		}
	})

	t.Run("legacy_three_windows_populates_both_paid_seats", func(t *testing.T) {
		root, _, _, probes := setup(t)
		feed := filepath.Join(root, "open.json")
		if err := os.WriteFile(feed, []byte(openCodeFeedLegacyJSON(time.Now(), 12, 28, 40)), 0600); err != nil {
			t.Fatal(err)
		}
		probes["opencode"] = Probe{File: feed}
		got := (Collector{Seats: seats, Probes: probes}).collect(t.Context(), "pi")
		if got[key(piFlashSeat)] != 60 || got[key(piProSeat)] != 60 {
			t.Fatalf("legacy paid seats not populated from 3 windows: %v", got)
		}
	})

	t.Run("plain_int_and_percent_feed_forms", func(t *testing.T) {
		root, _, _, probes := setup(t)
		feed := filepath.Join(root, "open.txt")
		if err := os.WriteFile(feed, []byte("63\n"), 0600); err != nil {
			t.Fatal(err)
		}
		probes["opencode"] = Probe{File: feed}
		got := (Collector{Seats: seats, Probes: probes}).collect(t.Context(), "pi")
		if got[key(piFlashSeat)] != 63 || got[key(piProSeat)] != 63 {
			t.Fatalf("plain integer feed failed: %v", got)
		}
		if err := os.WriteFile(feed, []byte(fmt.Sprintf(`{"at":%d,"percent":57}`, time.Now().UnixMilli())), 0600); err != nil {
			t.Fatal(err)
		}
		got = (Collector{Seats: seats, Probes: probes}).collect(t.Context(), "pi")
		if got[key(piFlashSeat)] != 57 || got[key(piProSeat)] != 57 {
			t.Fatalf("percent feed failed: %v", got)
		}
	})

	t.Run("explicit_per_seat_pi_headers_and_remaining_precedence", func(t *testing.T) {
		root, _, _, probes := setup(t)
		piSrc := filepath.Join(root, "pi-src.json")
		body := fmt.Sprintf(`{"at":%d,"percent":80,"remaining":{"pi/deepseek-v4.1-flash":44},"headers":{"pi/deepseek-v4-pro":{"x-remaining-7d-percent":"51"}}}`, time.Now().UnixMilli())
		if err := os.WriteFile(piSrc, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		feed := filepath.Join(root, "open.json")
		if err := os.WriteFile(feed, []byte(openCodeFeedModernJSON(time.Now(), 12, 28, 40)), 0600); err != nil {
			t.Fatal(err)
		}
		probes["opencode"] = Probe{File: feed}
		got := (Collector{Seats: seats, Probes: probes}).collect(t.Context(), "pi")
		if got[key(piFlashSeat)] != 44 || got[key(piProSeat)] != 51 || got[key(piAstraSeat)] != 80 {
			t.Fatalf("explicit per-seat precedence failed: %v", got)
		}
	})

	t.Run("opencode_usage_cli_and_absent_pi_usage_no_early_return", func(t *testing.T) {
		_, _, bin, _ := setup(t)
		script := "#!/bin/sh\ncat <<'EOF'\n" + openCodeFeedModernJSON(time.Now(), 12, 28, 40) + "\nEOF\n"
		writeFakeBinary(t, bin, "opencode-usage", script, 0700)
		got := (Collector{Seats: seats}).collect(t.Context(), "pi")
		if got[key(piFlashSeat)] != 60 || got[key(piProSeat)] != 60 {
			t.Fatalf("CLI feed with absent pi-usage failed: %v", got)
		}
		if _, exists := got[key(piZenDeepSeek)]; exists {
			t.Fatalf("free Zen seat unexpectedly populated: %v", got)
		}
	})

	t.Run("state_file_fresh_regular_rejects_symlink_and_stale", func(t *testing.T) {
		_, home, _, _ := setup(t)
		stateDir := filepath.Join(home, ".local", "state", "darkfactory")
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		stateFile := filepath.Join(stateDir, "opencode-usage.json")
		if err := os.WriteFile(stateFile, []byte(openCodeFeedModernJSON(time.Now(), 12, 28, 40)), 0600); err != nil {
			t.Fatal(err)
		}
		got := (Collector{Seats: seats}).collect(t.Context(), "pi")
		if got[key(piFlashSeat)] != 60 || got[key(piProSeat)] != 60 {
			t.Fatalf("fresh state file failed: %v", got)
		}
		target := filepath.Join(home, "target.json")
		if err := os.WriteFile(target, []byte(openCodeFeedModernJSON(time.Now(), 12, 28, 40)), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(stateFile); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, stateFile); err != nil {
			t.Fatal(err)
		}
		got = (Collector{Seats: seats}).collect(t.Context(), "pi")
		if len(got) != 0 {
			t.Fatalf("symlink state file must be rejected: %v", got)
		}
		if err := os.Remove(stateFile); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stateFile, []byte(openCodeFeedModernJSON(time.Now(), 12, 28, 40)), 0600); err != nil {
			t.Fatal(err)
		}
		stale := time.Now().Add(-8 * time.Minute)
		if err := os.Chtimes(stateFile, stale, stale); err != nil {
			t.Fatal(err)
		}
		got = (Collector{Seats: seats}).collect(t.Context(), "pi")
		if len(got) != 0 {
			t.Fatalf("stale state file must be rejected: %v", got)
		}
	})

	t.Run("partial_rolling_only_feed_fails_closed", func(t *testing.T) {
		root, _, _, probes := setup(t)
		feed := filepath.Join(root, "open.json")
		body := fmt.Sprintf(`{"at":%d,"usage":{"rolling":{"percent":12}}}`, time.Now().UnixMilli())
		if err := os.WriteFile(feed, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		probes["opencode"] = Probe{File: feed}
		got := (Collector{Seats: seats, Probes: probes}).collect(t.Context(), "pi")
		if _, exists := got[key(piFlashSeat)]; exists {
			t.Fatalf("partial feed must not populate paid Flash: %v", got)
		}
		if _, exists := got[key(piProSeat)]; exists {
			t.Fatalf("partial feed must not populate paid Pro: %v", got)
		}
		if got[key(piAstraSeat)] != 80 {
			t.Fatalf("generic pi seat must still be parsed independently: %v", got)
		}
	})
}

func TestOpenCodeGoAuthKeyWithoutFeedStaysUnknownUnroutable(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(root, "bin")
	authDir := filepath.Join(home, ".pi", "agent")
	for _, d := range []string{bin, authDir} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(authDir, "auth.json"), []byte(`{"opencode-go":{"type":"api_key","key":"placeholder"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)

	seats := []runtime.Seat{piFlashSeat, piProSeat}
	b := openCollectorTestBook(t, root)
	c := Collector{Book: b, Seats: seats}
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	st, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Signals["probe:pi"].Ref; got != "QUOTA_UNAVAILABLE" {
		t.Fatalf("probe:pi = %q, want QUOTA_UNAVAILABLE", got)
	}
	checkQuotaStore(t, b, map[runtime.Seat]int{piFlashSeat: -1, piProSeat: -1})
	eng := &Engine{B: b, Policy: Policy{
		Seats: seats,
		RoleProviders: map[string][]string{
			"worker":      {key(piFlashSeat), key(piProSeat)},
			"critic":      {key(piFlashSeat)},
			"spec_critic": {key(piFlashSeat)},
			"spec_review": {key(piFlashSeat)},
			"arbiter":     {key(piFlashSeat)},
		},
	}}
	q := eng.quota()
	if len(q) != 0 {
		t.Fatalf("expected empty quota from key-only auth.json, got %v", q)
	}
	for _, task := range []book.Task{{Profile: book.ProfileQuick}, {Profile: book.ProfileFeature}} {
		if seat, err := eng.routeWorkerForTask(task, q, nil); err != errQuota || seat != (runtime.Seat{}) {
			t.Fatalf("%s route = %+v err=%v, want errQuota", task.Profile, seat, err)
		}
	}
	if seat, err := specreview.SelectSeat(eng.Seats, eng.RoleProviders, q, []string{"openai"}, false); err == nil || seat != (runtime.Seat{}) {
		t.Fatalf("SelectSeat must fail closed without feed, got %+v err=%v", seat, err)
	}
}

func TestOpenCodeGoRefreshInvalidationTransitionsPreservePiAstra(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(root, "bin")
	for _, d := range []string{home, bin} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	b := openCollectorTestBook(t, root)
	piSrc := filepath.Join(root, "pi-src.json")
	if err := os.WriteFile(piSrc, []byte(fmt.Sprintf(`{"at":%d,"percent":80}`, time.Now().UnixMilli())), 0600); err != nil {
		t.Fatal(err)
	}
	feed := filepath.Join(root, "opencode-usage.json")
	writeFeed := func(body string) {
		t.Helper()
		if err := os.WriteFile(feed, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeFeed(openCodeFeedModernJSON(time.Now(), 12, 28, 40))

	agySrc := filepath.Join(root, "agy.json")
	if err := os.WriteFile(agySrc, []byte(`{"remaining":{"agy/claude-opus-5.5":90}}`), 0600); err != nil {
		t.Fatal(err)
	}
	collectorSeats := []runtime.Seat{piFlashSeat, piProSeat, piAstraSeat, agyOpusSeat}
	c := Collector{Book: b, Seats: collectorSeats, Probes: map[string]Probe{
		"agy":      {File: agySrc},
		"pi":       {File: piSrc},
		"opencode": {File: feed},
	}}
	eng := &Engine{B: b, Policy: Policy{
		Seats: []runtime.Seat{piFlashSeat, piProSeat, piAstraSeat, agyOpusSeat},
		RoleProviders: map[string][]string{
			"worker":      {key(piFlashSeat), key(piProSeat)},
			"critic":      {key(agyOpusSeat), key(piFlashSeat)},
			"spec_critic": {key(agyOpusSeat), key(piFlashSeat)},
			"spec_review": {key(piFlashSeat)},
			"arbiter":     {key(piFlashSeat)},
		},
	}}
	quick := book.Task{Profile: book.ProfileQuick}
	feature := book.Task{Profile: book.ProfileFeature}

	refresh := func(paid int) {
		t.Helper()
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{piFlashSeat: paid, piProSeat: paid, piAstraSeat: 80, agyOpusSeat: 90})
	}

	refresh(60)
	q := eng.quota()
	if q[key(piFlashSeat)] != 60 || q[key(piProSeat)] != 60 || q[key(piAstraSeat)] != 80 {
		t.Fatalf("initial engine quota = %v", q)
	}
	if seat, err := eng.routeWorkerForTask(quick, q, nil); err != nil || seat != piFlashSeat {
		t.Fatalf("quick worker healthy = %+v err=%v, want Flash", seat, err)
	}
	if seat, err := eng.routeWorkerForTask(feature, q, nil); err != nil || seat != piFlashSeat {
		t.Fatalf("feature worker (codex unknown) healthy = %+v err=%v, want Flash", seat, err)
	}
	if seat, err := specreview.SelectSeat(eng.Seats, eng.RoleProviders, q, []string{"openai"}, false); err != nil || seat != piFlashSeat {
		t.Fatalf("Stage 3 healthy = %+v err=%v, want Flash", seat, err)
	}

	// Complete -> partial (rolling-only without weekly/monthly) invalidates both paid seats immediately.
	writeFeed(fmt.Sprintf(`{"at":%d,"usage":{"rolling":{"percent":12}}}`, time.Now().UnixMilli()))
	refresh(-1)
	q = eng.quota()
	if q[key(piFlashSeat)] != 0 || q[key(piProSeat)] != 0 || q[key(piAstraSeat)] != 80 {
		t.Fatalf("engine quota after partial invalidation = %v", q)
	}
	if _, err := eng.routeWorkerForTask(quick, q, nil); err != errQuota {
		t.Fatalf("quick route must fail closed after invalidation, got %v", err)
	}
	if _, err := specreview.SelectSeat(eng.Seats, eng.RoleProviders, q, []string{"openai"}, false); err == nil {
		t.Fatalf("SelectSeat must fail closed after invalidation")
	}

	// Recovery with complete legacy three-window payload restores paid seats.
	writeFeed(openCodeFeedLegacyJSON(time.Now(), 12, 28, 40))
	refresh(60)
	q = eng.quota()
	if seat, err := eng.routeWorkerForTask(quick, q, nil); err != nil || seat != piFlashSeat {
		t.Fatalf("quick route after recovery = %+v err=%v", seat, err)
	}
	if seat, err := specreview.SelectSeat(eng.Seats, eng.RoleProviders, q, []string{"openai"}, false); err != nil || seat != piFlashSeat {
		t.Fatalf("SelectSeat after recovery = %+v err=%v", seat, err)
	}

	// Valid -> corrupt payload invalidates paid seats immediately without clearing pi/gpt-6.3-astra.
	writeFeed(`{malformed`)
	refresh(-1)
	q = eng.quota()
	if _, err := eng.routeWorkerForTask(feature, q, nil); err != errQuota {
		t.Fatalf("feature route must fail closed on corrupt feed, got %v", err)
	}
	if _, err := specreview.SelectSeat(eng.Seats, eng.RoleProviders, q, []string{"openai"}, false); err == nil {
		t.Fatalf("SelectSeat must fail closed on corrupt feed")
	}

	// Valid -> stale file invalidates paid seats again.
	writeFeed(openCodeFeedModernJSON(time.Now(), 12, 28, 40))
	refresh(60)
	stale := time.Now().Add(-8 * time.Minute)
	if err := os.Chtimes(feed, stale, stale); err != nil {
		t.Fatal(err)
	}
	refresh(-1)
	if q = eng.quota(); q[key(piAstraSeat)] != 80 {
		t.Fatalf("engine quota lost pi/gpt-6.3-astra after stale refresh: %v", q)
	}
}

func TestOpenCodeGoStructuredFieldsOverridePercentAndStatusFailsClosed(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(root, "bin")
	for _, d := range []string{home, bin} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	b := openCollectorTestBook(t, root)
	seats := []runtime.Seat{piFlashSeat, piProSeat}
	feed := filepath.Join(root, "opencode-usage.json")
	now := time.Now().UnixMilli()
	cases := []struct {
		name      string
		body      string
		wantKnown bool
		wantPct   int
	}{
		{
			name:      "status_error_with_percent_fails_closed",
			body:      fmt.Sprintf(`{"at":%d,"status":"error","percent":90}`, now),
			wantKnown: false,
		},
		{
			name:      "percent_with_partial_usage_fails_closed",
			body:      fmt.Sprintf(`{"at":%d,"percent":90,"usage":{"rolling":{"percent":12}}}`, now),
			wantKnown: false,
		},
		{
			name:      "percent_with_all_three_windows_uses_minimum_window",
			body:      fmt.Sprintf(`{"at":%d,"percent":90,"usage":{"rolling":{"percent":10},"weekly":{"percent":20},"monthly":{"percent":98}}}`, now),
			wantKnown: true,
			wantPct:   2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probes := map[string]Probe{"opencode": {File: feed}}
			c := Collector{Book: b, Seats: seats, Probes: probes}
			if err := os.WriteFile(feed, []byte("60"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := c.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(feed, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			if err := c.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			got := c.collect(t.Context(), "pi")
			if tc.wantKnown {
				checkQuotaStore(t, b, map[runtime.Seat]int{piFlashSeat: tc.wantPct, piProSeat: tc.wantPct})
				if got[key(piFlashSeat)] != tc.wantPct || got[key(piProSeat)] != tc.wantPct {
					t.Fatalf("collect = %v, want both %d", got, tc.wantPct)
				}
			} else {
				checkQuotaStore(t, b, map[runtime.Seat]int{piFlashSeat: -1, piProSeat: -1})
				if len(got) != 0 {
					t.Fatalf("expected unknown paid quota, got %v", got)
				}
			}
		})
	}

	t.Run("home_empty_unset_avoids_cwd_relative_feed", func(t *testing.T) {
		cwd := t.TempDir()
		stateDir := filepath.Join(cwd, ".local", "state", "darkfactory")
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "opencode-usage.json"), []byte(openCodeFeedModernJSON(time.Now(), 10, 20, 30)), 0600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(cwd)
		t.Setenv("HOME", "")
		t.Setenv("PATH", bin)
		got := (Collector{Seats: seats}).collect(t.Context(), "pi")
		if len(got) != 0 {
			t.Fatalf("empty HOME must fail closed instead of reading CWD-relative feed: %v", got)
		}
	})
}

// addValidMigrationReceipt appends a valid one-time 64-hex migration receipt
// at the current Book head, matching the reducer's predecessor invariants.
func addValidMigrationReceipt(t *testing.T, b *book.Book, generation string) {
	t.Helper()
	if len(generation) != 64 || strings.Trim(generation, "0123456789abcdef") != "" {
		t.Fatalf("invalid test generation %q", generation)
	}
	before := dispatchState(t, b)
	if len(before.MigrationReceipts) != 0 {
		t.Fatal("Book already has a migration receipt")
	}
	sourceSeq := max(before.Seq, 1)
	if err := b.Change(0, "migration_receipt", func(x *book.Tx) error {
		x.Put(book.MigrationReceipt{
			ID:                   generation,
			SourceHeadSHA256:     generation,
			SourceSeq:            sourceSeq,
			KeptRows:             before.Seq,
			DroppedTelemetryRows: sourceSeq - before.Seq,
			SplitMembers:         0,
			BackupSHA256:         strings.Repeat("b", 64),
			PolicyVersion:        "test",
			AtMs:                 x.At,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCollectorRefreshMigratedGeneration(t *testing.T) {
	t.Run("migrated", func(t *testing.T) {
		root := t.TempDir()
		b := openCollectorTestBook(t, root)
		generation := strings.Repeat("f", 64)
		addValidMigrationReceipt(t, b, generation)
		file := filepath.Join(root, "probe")
		if err := os.WriteFile(file, []byte("64"), 0600); err != nil {
			t.Fatal(err)
		}
		c := Collector{Book: b, Seats: []runtime.Seat{agentA}, Probes: map[string]Probe{"codex": {File: file}}}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{agentA: 64})
		if _, err := telemetry.OpenStoreReadOnly(pulsePath(t, b), ""); !errors.Is(err, telemetry.ErrGeneration) {
			t.Fatalf("migrated telemetry store accepted empty generation: %v", err)
		}
		state := dispatchState(t, b)
		if state.MigrationReceipts[generation].ID != generation {
			t.Fatal("migration receipt missing from verified state")
		}
		q := telemetry.RoutingQuota(t.Context(), b, state, []runtime.Seat{agentA}, time.Now().UnixMilli(), 900_000, nil)
		if q[key(agentA)] != 64 {
			t.Fatalf("routing quota on migrated Book = %v, want %d", q, 64)
		}
	})

	t.Run("unmigrated", func(t *testing.T) {
		root := t.TempDir()
		b := openCollectorTestBook(t, root)
		file := filepath.Join(root, "probe")
		if err := os.WriteFile(file, []byte("53"), 0600); err != nil {
			t.Fatal(err)
		}
		c := Collector{Book: b, Seats: []runtime.Seat{agentA}, Probes: map[string]Probe{"codex": {File: file}}}
		if err := c.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{agentA: 53})
		if _, err := telemetry.OpenStoreReadOnly(pulsePath(t, b), strings.Repeat("1", 64)); !errors.Is(err, telemetry.ErrGeneration) {
			t.Fatalf("unmigrated telemetry store accepted nonempty generation: %v", err)
		}
		state := dispatchState(t, b)
		if len(state.MigrationReceipts) != 0 {
			t.Fatal("unmigrated fixture gained a receipt")
		}
		q := telemetry.RoutingQuota(t.Context(), b, state, []runtime.Seat{agentA}, time.Now().UnixMilli(), 900_000, nil)
		if q[key(agentA)] != 53 {
			t.Fatalf("routing quota on unmigrated Book = %v, want %d", q, 53)
		}
	})

	t.Run("rejects_unpinned_store", func(t *testing.T) {
		root := t.TempDir()
		b := openCollectorTestBook(t, root)
		generation := strings.Repeat("f", 64)
		addValidMigrationReceipt(t, b, generation)
		path, err := telemetry.BookStorePath(b)
		if err != nil {
			t.Fatal(err)
		}
		store, err := telemetry.OpenStore(path, "")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		file := filepath.Join(root, "probe")
		if err := os.WriteFile(file, []byte("64"), 0600); err != nil {
			t.Fatal(err)
		}
		c := Collector{Book: b, Telemetry: store, Seats: []runtime.Seat{agentA}, Probes: map[string]Probe{"codex": {File: file}}}
		if err := c.Refresh(t.Context()); !errors.Is(err, telemetry.ErrGeneration) {
			t.Fatalf("collector accepted unpinned migrated store: %v", err)
		}
		if rev, err := store.Revision(t.Context()); err != nil || rev != 0 {
			t.Fatalf("unpinned store mutated: revision=%d err=%v", rev, err)
		}
	})
}

func TestQuotaRunnerRefreshMigratedGeneration(t *testing.T) {
	t.Run("migrated", func(t *testing.T) {
		root := t.TempDir()
		b := openCollectorTestBook(t, root)
		generation := strings.Repeat("a", 64)
		addValidMigrationReceipt(t, b, generation)
		file := filepath.Join(root, "probe")
		if err := os.WriteFile(file, []byte("58"), 0600); err != nil {
			t.Fatal(err)
		}
		q := &quotaRunner{book: b, probes: map[string]Probe{"codex": {File: file}}, seats: []runtime.Seat{agentA}, degradedState: new(atomic.Bool)}
		if err := q.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer q.close()
		if q.store == nil {
			t.Fatal("quotaRunner did not open a store")
		}
		state := dispatchState(t, b)
		if q.store.ForBook(state) == nil {
			t.Fatal("quotaRunner store is not pinned to the migrated generation")
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{agentA: 58})
		if _, err := telemetry.OpenStoreReadOnly(pulsePath(t, b), ""); !errors.Is(err, telemetry.ErrGeneration) {
			t.Fatalf("migrated quota store accepted empty generation: %v", err)
		}
		if got := telemetry.RoutingQuota(t.Context(), b, state, []runtime.Seat{agentA}, time.Now().UnixMilli(), 900_000, nil)[key(agentA)]; got != 58 {
			t.Fatalf("quotaRunner read migrated quota %d, want %d", got, 58)
		}
	})

	t.Run("unmigrated", func(t *testing.T) {
		root := t.TempDir()
		b := openCollectorTestBook(t, root)
		file := filepath.Join(root, "probe")
		if err := os.WriteFile(file, []byte("44"), 0600); err != nil {
			t.Fatal(err)
		}
		q := &quotaRunner{book: b, probes: map[string]Probe{"codex": {File: file}}, seats: []runtime.Seat{agentA}}
		if err := q.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer q.close()
		state := dispatchState(t, b)
		if q.store == nil || q.store.ForBook(state) == nil {
			t.Fatal("unmigrated quotaRunner store is not pinned to the empty generation")
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{agentA: 44})
		if _, err := telemetry.OpenStoreReadOnly(pulsePath(t, b), strings.Repeat("2", 64)); !errors.Is(err, telemetry.ErrGeneration) {
			t.Fatalf("unmigrated quota store accepted nonempty generation: %v", err)
		}
	})

	t.Run("book_error_fatal", func(t *testing.T) {
		root := t.TempDir()
		b := openCollectorTestBook(t, root)
		addValidMigrationReceipt(t, b, strings.Repeat("a", 64))
		file := filepath.Join(root, "probe")
		if err := os.WriteFile(file, []byte("58"), 0600); err != nil {
			t.Fatal(err)
		}
		q := &quotaRunner{book: b, probes: map[string]Probe{"codex": {File: file}}, seats: []runtime.Seat{agentA}, degradedState: new(atomic.Bool)}
		if err := q.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer q.close()
		b.Close()
		if err := q.refresh(t.Context()); err == nil {
			t.Fatal("Book view error was swallowed as advisory degradation")
		}
		if q.degradedState.Load() {
			t.Fatal("Book view error marked quota telemetry degraded")
		}
	})

	t.Run("book_maintenance_journal_fatal", func(t *testing.T) {
		root := t.TempDir()
		b := openCollectorTestBook(t, root)
		addValidMigrationReceipt(t, b, strings.Repeat("a", 64))
		file := filepath.Join(root, "probe")
		if err := os.WriteFile(file, []byte("58"), 0600); err != nil {
			t.Fatal(err)
		}
		q := &quotaRunner{book: b, probes: map[string]Probe{"codex": {File: file}}, seats: []runtime.Seat{agentA}, degradedState: new(atomic.Bool)}
		if err := q.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		q.close()
		bookPath := filepath.Join(root, "private", "book.db")
		if err := os.WriteFile(bookPath+".migration", []byte(`{"phase":"maintenance"}`), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := book.Open(bookPath); !errors.Is(err, book.ErrMaintenance) {
			t.Fatalf("migration journal did not fence Book open: %v", err)
		}
		b.Close()
		if err := q.refresh(t.Context()); err == nil {
			t.Fatal("durable Book maintenance error was swallowed as advisory degradation")
		}
		if q.degradedState.Load() {
			t.Fatal("durable Book maintenance error marked quota telemetry degraded")
		}
	})

	t.Run("generation_change_fails_closed_and_handover", func(t *testing.T) {
		root := t.TempDir()
		b := openCollectorTestBook(t, root)
		file := filepath.Join(root, "probe")
		if err := os.WriteFile(file, []byte("44"), 0600); err != nil {
			t.Fatal(err)
		}
		q := &quotaRunner{book: b, probes: map[string]Probe{"codex": {File: file}}, seats: []runtime.Seat{agentA}, degradedState: new(atomic.Bool)}
		if err := q.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if q.store == nil {
			t.Fatal("quotaRunner did not open the pre-migration store")
		}
		path, err := telemetry.BookStorePath(b)
		if err != nil {
			t.Fatal(err)
		}
		generation := strings.Repeat("a", 64)
		addValidMigrationReceipt(t, b, generation)
		afterReceipt := dispatchState(t, b)
		if err := q.refresh(t.Context()); err != nil {
			t.Fatalf("generation mismatch should degrade to empty quota, got %v", err)
		}
		if q.store != nil {
			t.Fatal("stale-generation quota store remained open")
		}
		if !q.degradedState.Load() {
			t.Fatal("generation change did not fail closed")
		}
		if state := dispatchState(t, b); state.Seq != afterReceipt.Seq || state.Last != afterReceipt.Last {
			t.Fatal("stale-generation refresh wrote Book")
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(file, []byte("63"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := q.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer q.close()
		if q.store == nil {
			t.Fatal("quota store did not reopen after generation handover")
		}
		state := dispatchState(t, b)
		if q.store.ForBook(state) == nil {
			t.Fatal("handover quota store is not pinned to the migrated generation")
		}
		if q.degradedState.Load() {
			t.Fatal("quota telemetry remained degraded after generation handover")
		}
		checkQuotaStore(t, b, map[runtime.Seat]int{agentA: 63})
	})

	t.Run("telemetry_error_advisory", func(t *testing.T) {
		root := t.TempDir()
		b := openCollectorTestBook(t, root)
		addValidMigrationReceipt(t, b, strings.Repeat("a", 64))
		path, err := telemetry.BookStorePath(b)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, "probe")
		if err := os.WriteFile(file, []byte("58"), 0600); err != nil {
			t.Fatal(err)
		}
		q := &quotaRunner{book: b, probes: map[string]Probe{"codex": {File: file}}, seats: []runtime.Seat{agentA}, degradedState: new(atomic.Bool)}
		if err := q.refresh(t.Context()); err != nil {
			t.Fatalf("telemetry open failure was fatal: %v", err)
		}
		if !q.degradedState.Load() {
			t.Fatal("telemetry open failure did not mark quota degraded")
		}
		if q.store != nil {
			t.Fatal("failed telemetry open left a store handle")
		}
	})
}
