package book

import (
	"encoding/json"
	"errors"
	"maps"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestLegacyRunUsageWire(t *testing.T) {
	// Pin both pre-measurement encodings independently of the current Go type.
	const event = `{"Runs":{"old":{"Reserved":0,"ID":"old","Task":"","Role":"","Provider":"","Model":"","Family":"","Machine":"","Tab":"","Status":"ok","Error":"","SHA":"","Verdict":"DONE","Attempt":0,"Exit":0,"TokensIn":17,"TokensOut":3,"CostMicro":23,"Start":0,"End":1,"Rework":false,"Limit":false,"TokensKnown":true,"CostKnown":true}}}`
	const projection = `{"changes":null,"state":{"History":[{"At":1,"ID":"old","Kind":"finish"}],"Runs":{"old":{"Attempt":0,"CostKnown":true,"CostMicro":23,"End":1,"Error":"","Exit":0,"Family":"","ID":"old","Limit":false,"Machine":"","Model":"","Provider":"","Reserved":0,"Rework":false,"Role":"","SHA":"","Start":0,"Status":"ok","Tab":"","Task":"","TokensIn":17,"TokensKnown":true,"TokensOut":3,"Verdict":"DONE"}}},"transient":false}`
	b, path := openTestBook(t)
	if err := appendRawEvent(t, b, "book.Run", "old", "finish", []byte(event)); err != nil {
		t.Fatal(err)
	}
	s, _, err := ReadCurrent(t.Context(), path)
	want := Run{ID: "old", End: 1, Status: "ok", Verdict: "DONE", TokensIn: 17, TokensOut: 3, CostMicro: 23, TokensKnown: true, CostKnown: true}
	if err != nil || s.Runs["old"] != want {
		t.Fatalf("legacy run changed: %+v, %v", s.Runs["old"], err)
	}
	if p, err := marshalPatch(State{Runs: s.Runs}); err != nil || string(p) != event {
		t.Fatalf("legacy event changed: %s, %v", p, err)
	}
	if p, err := marshalProjection(s); err != nil || string(p) != projection {
		t.Fatalf("format-1 projection changed: %s, %v", p, err)
	}
}

func TestRunUsageProjectionAndReplay(t *testing.T) {
	b, path := openTestBook(t)
	started := Run{ID: "prepaid", Start: 1}
	if err := b.Change(1, "start", func(x *Tx) error { x.Put(started); return nil }); err != nil {
		t.Fatal(err)
	}
	want := map[string]Run{
		"unflagged": {ID: "unflagged", End: 2, TokensIn: 7, TokensOut: 2, CostMicro: 5},
		"zero": {ID: "zero", End: 2, TokensKnown: true, CacheKnown: true,
			CostKnown: true, UsageSource: "provider", ChargeKnown: true},
		"partial": {ID: "partial", End: 2, TokensKnown: true, TokensIn: 12, UsageSource: "unknown"},
		"paid": {ID: "paid", End: 2, CostKnown: true, CostMicro: 30, UsageSource: "provider",
			ChargeKnown: true, ChargeMicro: 30, RateVersion: "billed-v1"},
		"prepaid": {ID: "prepaid", Start: 1, End: 2, Status: "timeout", TokensKnown: true, TokensIn: 12, TokensOut: 3,
			CacheKnown: true, CachedTokens: 7, CostKnown: true, CostMicro: 15, ChargeKnown: true,
			UsageSource: "tariff", RateVersion: "rates-v2", TariffDigest: strings.Repeat("ab", 32)},
	}
	if err := b.Change(2, "finish", func(x *Tx) error {
		for _, id := range []string{"unflagged", "zero", "partial", "paid", "prepaid"} {
			x.Put(want[id])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertProjection(t, b, 2)
	var p []byte
	if err := b.db.QueryRow(`SELECT payload_json FROM book_events WHERE seq=2`).Scan(&p); err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Runs map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(p, &wire); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"TokensKnown", "CacheKnown", "CostKnown", "ChargeKnown"} {
		if string(wire.Runs["zero"][key]) != "true" || wire.Runs["unflagged"][key] != nil {
			t.Fatalf("lost zero vs unknown for %s: %s", key, p)
		}
	}
	for _, key := range []string{"CachedTokens", "ChargeMicro", "RateVersion", "TariffDigest"} {
		if wire.Runs["zero"][key] != nil {
			t.Fatalf("did not omit %s: %s", key, p)
		}
	}
	cold, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	if s, err := cold.View(1); err != nil || len(s.Runs) != 1 || s.Runs[started.ID] != started {
		t.Fatalf("measurements backfilled into start: %+v, %v", s.Runs, err)
	}
	var wg sync.WaitGroup
	for _, reader := range []*Book{b, cold} {
		for _, at := range []int64{0, 2} {
			wg.Go(func() {
				s, err := reader.View(at)
				if err != nil || !maps.Equal(s.Runs, want) {
					t.Errorf("view(%d): %+v, %v", at, s.Runs, err)
					return
				}
				clear(s.Runs)
			})
		}
	}
	wg.Wait()
	if err := b.Change(3, "reprice", func(x *Tx) error {
		r := x.Runs[started.ID]
		r.RateVersion = "rates-v3"
		x.Put(r)
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("accepted repricing: %v", err)
	}
	if s, _, err := ReadCurrent(t.Context(), path); err != nil || s.Seq != 2 || !maps.Equal(s.Runs, want) {
		t.Fatalf("changed immutable run measurements: %+v, %v", s.Runs, err)
	}
}

func TestRunUsageInvalid(t *testing.T) {
	b, _ := openTestBook(t)
	for name, r := range map[string]Run{
		"negative input":       {TokensKnown: true, TokensIn: -1},
		"negative output":      {TokensKnown: true, TokensOut: -1},
		"negative cost":        {CostKnown: true, CostMicro: -1},
		"negative cache":       {TokensKnown: true, CacheKnown: true, CachedTokens: -1},
		"extra cache":          {TokensKnown: true, TokensIn: 1, CacheKnown: true, CachedTokens: 2},
		"cache without tokens": {CacheKnown: true},
		"unflagged cache":      {TokensKnown: true, TokensIn: 2, CachedTokens: 1},
		"unflagged charge":     {ChargeMicro: 1},
		"negative charge":      {ChargeMicro: -1, ChargeKnown: true},
		"unflagged cost":       {UsageSource: "unknown", CostMicro: 1},
		"unflagged input":      {UsageSource: "unknown", TokensIn: 1},
		"invalid source":       {UsageSource: "message"},
		"unmeasured provider":  {UsageSource: "provider"},
		"unknown known cost":   {UsageSource: "unknown", CostKnown: true},
		"missing rates":        {UsageSource: "tariff", CostKnown: true, TokensKnown: true},
		"missing digest":       {UsageSource: "tariff", CostKnown: true, TokensKnown: true, RateVersion: "v1"},
		"invalid digest":       {UsageSource: "tariff", CostKnown: true, TokensKnown: true, RateVersion: "v1", TariffDigest: strings.Repeat("A", 64)},
		"missing cache":        {UsageSource: "tariff", CostKnown: true, TokensKnown: true, TokensIn: 2, RateVersion: "v1", TariffDigest: strings.Repeat("a", 64)},
		"digest on provider":   {UsageSource: "provider", CostKnown: true, TariffDigest: strings.Repeat("a", 64)},
		"path as version":      {UsageSource: "provider", CostKnown: true, RateVersion: "/private/data"},
		"oversized version":    {UsageSource: "provider", CostKnown: true, RateVersion: strings.Repeat("v", 257)},
	} {
		t.Run(name, func(t *testing.T) {
			r.ID = "run"
			if err := b.Change(1, "finish", func(x *Tx) error { x.Put(r); return nil }); !errors.Is(err, ErrDenied) {
				t.Fatalf("write: %v", err)
			}
			p, err := marshalPatch(State{Runs: map[string]Run{r.ID: r}})
			if err != nil {
				t.Fatal(err)
			}
			if err := reduceEvent(&State{}, 1, Mark{At: 1}, "book.Run", p, reduceReplay); !errors.Is(err, ErrDenied) {
				t.Fatalf("replay: %v", err)
			}
		})
	}
	if n, err := b.Count(); err != nil || n != 0 {
		t.Fatalf("invalid facts committed: %d, %v", n, err)
	}
	for _, n := range []string{"0.5", `"1"`, strconv.FormatUint(uint64(math.MaxInt)+1, 10)} {
		p := []byte(`{"Runs":{"R":{"ChargeKnown":true,"ChargeMicro":` + n + `}}}`)
		if err := reduceEvent(&State{}, 1, Mark{At: 1}, "book.Run", p, reduceReplay); !errors.Is(err, ErrDenied) {
			t.Fatalf("accepted non-platform integer %s: %v", n, err)
		}
	}
	if err := appendRawEvent(t, b, "book.Run", "R", "finish", []byte(`{"Runs":{"R":{"CacheKnown":true}}}`)); err == nil {
		t.Fatal("replayed cache without input")
	}
	if _, err := b.EventsSince(0, 0, 1); err == nil {
		t.Fatal("notification index accepted an invalid run")
	}
}

func TestRunUsageRejectsInvalidColdProjection(t *testing.T) {
	b, path := openTestBook(t)
	if err := b.Change(1, "finish", func(x *Tx) error {
		x.Put(Run{ID: "R", End: 1, TokensKnown: true, CacheKnown: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := assertProjection(t, b, 1)
	r := s.Runs["R"]
	r.CachedTokens = 1 // not a subset of the measured zero input
	s.Runs["R"] = r
	p, err := marshalProjection(s)
	if err != nil {
		t.Fatal(err)
	}
	sum := projectionDigest(projectionFormat, s.Seq, b.verified.hash, s.Last, p)
	if _, err := b.db.Exec(`UPDATE book_state SET state_json=?,state_sha256=?`, p, sum); err != nil {
		t.Fatal(err)
	}
	rejectProjectionOpen(t, path)
	if _, _, err := ReadCurrent(t.Context(), path); err == nil {
		t.Fatal("accepted invalid measurements in checksummed projection")
	}
}

func TestRunUsageRejectsRetroactiveReplay(t *testing.T) {
	legacy := Run{ID: "R", End: 1}
	measured := Run{ID: "R", End: 1, ChargeKnown: true}
	for _, pair := range [][2]Run{{legacy, measured}, {measured, legacy}, {measured, measured}} {
		s := State{Runs: map[string]Run{"R": pair[0]}}
		if err := applyPatch(&s, State{Runs: map[string]Run{"R": pair[1]}}); !errors.Is(err, ErrDenied) || s.Runs["R"] != pair[0] {
			t.Fatalf("rewrote a completed run: %+v, %v", s.Runs["R"], err)
		}
	}
}
