package book

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

const (
	trackTestID1   = "0123456789abcdef0123456789abcdef"
	trackTestID2   = "fedcba9876543210fedcba9876543210"
	trackTestProj  = "autoresearcher"
	trackTestProj2 = "hilbert-agent"
)

var (
	trackDigestStart  = strings.Repeat("a", 64)
	trackDigestFinish = strings.Repeat("b", 64)
	trackDigestAlt    = strings.Repeat("c", 64)
)

func intPtr(v int) *int { return &v }

func seedTrackProjects(t *testing.T, b *Book, projects ...string) {
	t.Helper()
	if err := b.Change(1, "seed", func(x *Tx) error {
		for _, p := range projects {
			x.Put(Project{ID: p, Name: p})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func trackStartFixture(id, parent string) TrackRun {
	return TrackRun{
		ID: id, Project: trackTestProj, Kind: TrackKindResearch,
		Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
		ParentID: parent, Start: 100,
		PhaseDigests: map[string]string{TrackPhaseStart: trackDigestStart},
	}
}

func trackFinishFixture(id string) TrackRun {
	return TrackRun{
		ID: id, Project: trackTestProj,
		End: 250, DurationMS: 150, Status: TrackStatusOK,
		SummaryCode:  TrackSummaryCompleted,
		PhaseDigests: map[string]string{TrackPhaseFinish: trackDigestFinish},
	}
}

func startTrack(t *testing.T, b *Book, at int64, r TrackRun) TrackRun {
	t.Helper()
	var got TrackRun
	if err := b.Change(at, "track_start", func(x *Tx) error {
		rec, dup, err := x.StartTrack(r, trackDigestStart)
		if err != nil {
			return err
		}
		if dup {
			t.Fatal("unexpected duplicate start")
		}
		got = rec
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

func startedTrackBook(t *testing.T) (*Book, string) {
	t.Helper()
	b, path := openTestBook(t)
	seedTrackProjects(t, b, trackTestProj, trackTestProj2)
	startTrack(t, b, 10, trackStartFixture(trackTestID1, ""))
	return b, path
}

func TestTrackRunResearchRestartAndDuplicateResubmission(t *testing.T) {
	b, path := openTestBook(t)
	seedTrackProjects(t, b, trackTestProj)
	start := trackStartFixture(trackTestID1, "")
	startTrack(t, b, 10, start)
	if n, err := b.Count(); err != nil || n != 2 {
		t.Fatalf("count after start: %d, %v", n, err)
	}

	// Exact resubmission is a no-op: no new event, seq or history entry.
	if err := b.Change(20, "track_start", func(x *Tx) error {
		rec, dup, err := x.StartTrack(start, trackDigestStart)
		if err != nil || !dup || rec.ID != trackTestID1 {
			t.Fatalf("start replay: %+v dup=%v err=%v", rec, dup, err)
		}
		if _, _, err := x.StartTrack(trackStartFixture(trackTestID1, ""), trackDigestStart); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The second call above used same ID/start but a nil parent and matching
	// identity; both are no-ops, so no event was written.
	if n, err := b.Count(); err != nil || n != 2 {
		t.Fatalf("duplicate start wrote event: %d, %v", n, err)
	}

	finish := trackFinishFixture(trackTestID1)
	finish.Start = start.Start
	finish.ArtifactSHA256 = trackDigestAlt
	finish.LogSHA256 = strings.Repeat("d", 64)
	finish.TokensKnown = true
	finish.TokensIn = 100
	finish.TokensOut = 25
	finish.CacheKnown = true
	finish.CachedTokens = 40
	finish.CostKnown = true
	finish.CostMicro = 17
	finish.UsageSource = "provider"
	finish.ChargeKnown = true
	finish.ChargeMicro = 11
	if err := b.Change(30, "track_finish", func(x *Tx) error {
		rec, dup, err := x.FinishTrack(finish, trackDigestFinish)
		if err != nil || dup || rec.Status != TrackStatusOK {
			t.Fatalf("finish: %+v dup=%v err=%v", rec, dup, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := b.Count(); err != nil || n != 3 {
		t.Fatalf("count after finish: %d, %v", n, err)
	}

	// Exact finish resubmission after terminal is a no-op.
	if err := b.Change(40, "track_finish", func(x *Tx) error {
		rec, dup, err := x.FinishTrack(finish, trackDigestFinish)
		if err != nil || !dup || rec.Status != TrackStatusOK || rec.End != 250 {
			t.Fatalf("finish replay: %+v dup=%v err=%v", rec, dup, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := b.Count(); err != nil || n != 3 {
		t.Fatalf("duplicate finish wrote event: %d, %v", n, err)
	}

	want, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	wantRun := want.TrackRuns[trackTestID1]
	if wantRun.Status != TrackStatusOK || wantRun.Exit != nil ||
		wantRun.PhaseDigests[TrackPhaseStart] != trackDigestStart ||
		wantRun.PhaseDigests[TrackPhaseFinish] != trackDigestFinish {
		t.Fatalf("unexpected stored run: %+v", wantRun)
	}
	b.Close()

	for _, open := range []func(string) (*Book, error){Open, OpenExisting} {
		reopened, err := open(path)
		if err != nil {
			t.Fatal(err)
		}
		got, err := reopened.View(0)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.TrackRuns, want.TrackRuns) {
			t.Fatalf("restart lost TrackRuns: %+v, want %+v", got.TrackRuns, want.TrackRuns)
		}
		// Duplicate resubmission after restart remains a no-op.
		if err := reopened.Change(50, "track_finish", func(x *Tx) error {
			_, dup, err := x.FinishTrack(finish, trackDigestFinish)
			if err != nil || !dup {
				t.Fatalf("post-restart replay: dup=%v err=%v", dup, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if n, err := reopened.Count(); err != nil || n != 3 {
			t.Fatalf("post-restart duplicate wrote event: %d, %v", n, err)
		}
		reopened.Close()
	}
	if state, _, err := ReadCurrent(t.Context(), path); err != nil || !reflect.DeepEqual(state.TrackRuns, want.TrackRuns) {
		t.Fatalf("ReadCurrent TrackRuns: %+v, %v", state.TrackRuns, err)
	}
}

func TestTrackRunStartValidation(t *testing.T) {
	b, _ := startedTrackBook(t)
	before, _ := b.Count()
	cases := map[string]struct {
		mutate func(*TrackRun)
		digest string
	}{
		"short id":              {func(r *TrackRun) { r.ID = "abc" }, trackDigestStart},
		"uppercase id":          {func(r *TrackRun) { r.ID = strings.ToUpper(trackTestID2) }, trackDigestStart},
		"unregistered project":  {func(r *TrackRun) { r.Project = "ghost" }, trackDigestStart},
		"empty project":         {func(r *TrackRun) { r.Project = "" }, trackDigestStart},
		"bad kind":              {func(r *TrackRun) { r.Kind = "deploy" }, trackDigestStart},
		"bad model":             {func(r *TrackRun) { r.Model = "retired-model" }, trackDigestStart},
		"mismatched seat":       {func(r *TrackRun) { r.Family = "google"; r.Model = "gemini-4-neon" }, trackDigestStart},
		"dirty provider":        {func(r *TrackRun) { r.Provider = "codex x" }, trackDigestStart},
		"missing parent":        {func(r *TrackRun) { r.ParentID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" }, trackDigestStart},
		"self parent":           {func(r *TrackRun) { r.ParentID = r.ID }, trackDigestStart},
		"zero start":            {func(r *TrackRun) { r.Start = 0 }, trackDigestStart},
		"negative start":        {func(r *TrackRun) { r.Start = -1 }, trackDigestStart},
		"far future start":      {func(r *TrackRun) { r.Start = maxTrackTimestampMS + 1 }, trackDigestStart},
		"end on start":          {func(r *TrackRun) { r.End = r.Start + 1 }, trackDigestStart},
		"duration on start":     {func(r *TrackRun) { r.DurationMS = 1 }, trackDigestStart},
		"exit on start":         {func(r *TrackRun) { r.Exit = intPtr(0) }, trackDigestStart},
		"summary on start":      {func(r *TrackRun) { r.SummaryCode = TrackSummaryCompleted }, trackDigestStart},
		"artifact on start":     {func(r *TrackRun) { r.ArtifactSHA256 = trackDigestAlt }, trackDigestStart},
		"usage on start":        {func(r *TrackRun) { r.TokensKnown = true; r.TokensIn = 1 }, trackDigestStart},
		"terminal status":       {func(r *TrackRun) { r.Status = TrackStatusOK }, trackDigestStart},
		"bad digest":            {func(r *TrackRun) {}, "ABC"},
		"uppercase digest":      {func(r *TrackRun) {}, strings.ToUpper(trackDigestStart)},
		"extra phase digest":    {func(r *TrackRun) { r.PhaseDigests[TrackPhaseFinish] = trackDigestFinish }, trackDigestStart},
		"finish phase on start": {func(r *TrackRun) { r.PhaseDigests = map[string]string{TrackPhaseFinish: trackDigestFinish} }, trackDigestStart},
		"unknown phase digest":  {func(r *TrackRun) { r.PhaseDigests["other"] = trackDigestStart }, trackDigestStart},
		"mismatched digest":     {func(r *TrackRun) { r.PhaseDigests[TrackPhaseStart] = trackDigestFinish }, trackDigestStart},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := trackStartFixture(trackTestID2, "")
			tc.mutate(&r)
			err := b.Change(100, "track_start", func(x *Tx) error {
				_, _, err := x.StartTrack(r, tc.digest)
				return err
			})
			if !errors.Is(err, ErrTrackInvalid) {
				t.Fatalf("StartTrack error = %v, want ErrTrackInvalid", err)
			}
		})
	}
	if after, err := b.Count(); err != nil || after != before {
		t.Fatalf("invalid starts wrote events: %d -> %d (%v)", before, after, err)
	}

	// Explicit non-model sentinel and every kind are accepted.
	for _, tc := range []struct {
		id, kind string
	}{
		{trackTestID2, TrackKindColab},
		{"11111111111111111111111111111111", TrackKindBenchmark},
		{"22222222222222222222222222222222", TrackKindExperiment},
	} {
		r := TrackRun{
			ID: tc.id, Project: trackTestProj, Kind: tc.kind,
			Provider: TrackNonModelProvider, Family: TrackNonModelFamily, Model: TrackNonModelModel,
			Start: 200,
		}
		startTrack(t, b, 200, r)
	}
}

func TestTrackRunFinishBeforeStartAndConflicts(t *testing.T) {
	b, _ := openTestBook(t)
	seedTrackProjects(t, b, trackTestProj)
	finish := trackFinishFixture(trackTestID1)
	err := b.Change(10, "track_finish", func(x *Tx) error {
		_, _, err := x.FinishTrack(finish, trackDigestFinish)
		return err
	})
	if !errors.Is(err, ErrTrackOrder) {
		t.Fatalf("finish before start = %v, want ErrTrackOrder", err)
	}
	if n, err := b.Count(); err != nil || n != 1 {
		t.Fatalf("ordering failure wrote event: %d, %v", n, err)
	}
	start := trackStartFixture(trackTestID1, "")
	startTrack(t, b, 20, start)

	// Conflicting start duplicate: same ID, differing digest or identity.
	for _, tc := range []struct {
		name   string
		mutate func(*TrackRun)
		digest string
	}{
		{"different digest", func(r *TrackRun) { r.PhaseDigests = nil }, trackDigestFinish},
		{"different start", func(r *TrackRun) { r.Start = 101 }, trackDigestStart},
		{"different model", func(r *TrackRun) { r.Model = "gemini-4-neon"; r.Family = "google"; r.Provider = "agy" }, trackDigestStart},
		{"different kind", func(r *TrackRun) { r.Kind = TrackKindColab }, trackDigestStart},
	} {
		t.Run("start "+tc.name, func(t *testing.T) {
			r := trackStartFixture(trackTestID1, "")
			tc.mutate(&r)
			err := b.Change(30, "track_start", func(x *Tx) error {
				_, _, err := x.StartTrack(r, tc.digest)
				return err
			})
			if !errors.Is(err, ErrTrackConflict) {
				t.Fatalf("error = %v, want ErrTrackConflict", err)
			}
		})
	}

	// Immutable identity mismatches on finish are conflicts.
	for _, tc := range []struct {
		name   string
		mutate func(*TrackRun)
	}{
		{"project", func(r *TrackRun) { r.Project = trackTestProj2 }},
		{"kind", func(r *TrackRun) { r.Kind = TrackKindColab }},
		{"provider", func(r *TrackRun) { r.Provider = "agy" }},
		{"family", func(r *TrackRun) { r.Family = "google" }},
		{"model", func(r *TrackRun) { r.Model = "gemini-4-neon" }},
		{"parent", func(r *TrackRun) { r.ParentID = trackTestID2 }},
		{"start", func(r *TrackRun) { r.Start = 101 }},
	} {
		t.Run("finish "+tc.name, func(t *testing.T) {
			r := trackFinishFixture(trackTestID1)
			tc.mutate(&r)
			err := b.Change(30, "track_finish", func(x *Tx) error {
				_, _, err := x.FinishTrack(r, trackDigestFinish)
				return err
			})
			if !errors.Is(err, ErrTrackConflict) {
				t.Fatalf("error = %v, want ErrTrackConflict", err)
			}
		})
	}
	// Start digest supplied with finish must match the durable start digest.
	r := trackFinishFixture(trackTestID1)
	r.PhaseDigests[TrackPhaseStart] = trackDigestAlt
	if err := b.Change(30, "track_finish", func(x *Tx) error {
		_, _, err := x.FinishTrack(r, trackDigestFinish)
		return err
	}); !errors.Is(err, ErrTrackConflict) {
		t.Fatalf("start digest mismatch = %v, want ErrTrackConflict", err)
	}

	// Finish after the running start succeeds.
	if err := b.Change(40, "track_finish", func(x *Tx) error {
		_, _, err := x.FinishTrack(trackFinishFixture(trackTestID1), trackDigestFinish)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTrackRunFinishValidation(t *testing.T) {
	cases := map[string]struct {
		mutate func(*TrackRun)
	}{
		"end before start":    {func(r *TrackRun) { r.End = 50 }},
		"negative duration":   {func(r *TrackRun) { r.DurationMS = -1 }},
		"huge duration":       {func(r *TrackRun) { r.DurationMS = MaxTrackDurationMS + 1 }},
		"huge wall duration":  {func(r *TrackRun) { r.Start = 100; r.End = 100 + MaxTrackDurationMS + 1 }},
		"end past max":        {func(r *TrackRun) { r.End = maxTrackTimestampMS + 1 }},
		"running status":      {func(r *TrackRun) { r.Status = TrackStatusRunning }},
		"empty status":        {func(r *TrackRun) { r.Status = "" }},
		"unknown status":      {func(r *TrackRun) { r.Status = "done" }},
		"bad summary":         {func(r *TrackRun) { r.SummaryCode = "success" }},
		"empty summary":       {func(r *TrackRun) { r.SummaryCode = "" }},
		"ok nonzero exit":     {func(r *TrackRun) { r.Exit = intPtr(1) }},
		"ok failed summary":   {func(r *TrackRun) { r.SummaryCode = TrackSummaryLost }},
		"failed without exit": {func(r *TrackRun) { r.Status = TrackStatusFailed; r.SummaryCode = TrackSummaryNonzero }},
		"failed zero exit": {func(r *TrackRun) {
			r.Status = TrackStatusFailed
			r.SummaryCode = TrackSummaryNonzero
			r.Exit = intPtr(0)
		}},
		"failed completed": {func(r *TrackRun) {
			r.Status = TrackStatusFailed
			r.SummaryCode = TrackSummaryCompleted
			r.Exit = intPtr(1)
		}},
		"cancelled completed": {func(r *TrackRun) { r.Status = TrackStatusCancelled; r.SummaryCode = TrackSummaryCompleted }},
		"cancelled abandoned exit": {func(r *TrackRun) {
			r.Status = TrackStatusCancelled
			r.SummaryCode = TrackSummaryAbandoned
			r.Exit = intPtr(0)
		}},
		"cancelled signal nil": {func(r *TrackRun) { r.Status = TrackStatusCancelled; r.SummaryCode = TrackSummarySignal }},
		"infra completed":      {func(r *TrackRun) { r.Status = TrackStatusInfraFailed; r.SummaryCode = TrackSummaryCompleted }},
		"launch with exit": {func(r *TrackRun) {
			r.Status = TrackStatusInfraFailed
			r.SummaryCode = TrackSummaryLaunchFailed
			r.Exit = intPtr(0)
		}},
		"unknown with exit":    {func(r *TrackRun) { r.Status = TrackStatusUnknown; r.SummaryCode = TrackSummaryLost; r.Exit = intPtr(0) }},
		"unknown completed":    {func(r *TrackRun) { r.Status = TrackStatusUnknown; r.SummaryCode = TrackSummaryCompleted }},
		"exit too high":        {func(r *TrackRun) { r.Exit = intPtr(256) }},
		"exit too low":         {func(r *TrackRun) { r.Exit = intPtr(-256) }},
		"bad artifact digest":  {func(r *TrackRun) { r.ArtifactSHA256 = "short" }},
		"uppercase log digest": {func(r *TrackRun) { r.LogSHA256 = strings.ToUpper(trackDigestAlt) }},
		"negative tokens":      {func(r *TrackRun) { r.TokensKnown = true; r.TokensIn = -1 }},
		"cache over input":     {func(r *TrackRun) { r.TokensKnown = true; r.TokensIn = 2; r.CacheKnown = true; r.CachedTokens = 3 }},
		"unflagged cache":      {func(r *TrackRun) { r.TokensKnown = true; r.TokensIn = 2; r.CachedTokens = 1 }},
		"unflagged charge":     {func(r *TrackRun) { r.ChargeMicro = 1 }},
		"unknown known cost":   {func(r *TrackRun) { r.UsageSource = "unknown"; r.CostKnown = true }},
		"tariff missing cache": {func(r *TrackRun) {
			r.UsageSource = "tariff"
			r.CostKnown = true
			r.TokensKnown = true
			r.TokensIn = 2
			r.RateVersion = "v1"
			r.TariffDigest = trackDigestAlt
		}},
		"bad rate path": {func(r *TrackRun) { r.UsageSource = "provider"; r.CostKnown = true; r.RateVersion = "/private/data" }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b, _ := startedTrackBook(t)
			r := trackFinishFixture(trackTestID1)
			tc.mutate(&r)
			err := b.Change(30, "track_finish", func(x *Tx) error {
				_, _, err := x.FinishTrack(r, trackDigestFinish)
				return err
			})
			if !errors.Is(err, ErrTrackInvalid) {
				t.Fatalf("FinishTrack error = %v, want ErrTrackInvalid", err)
			}
			if n, err := b.Count(); err != nil || n != 2 {
				t.Fatalf("invalid finish wrote event: %d, %v", n, err)
			}
			state, err := b.View(0)
			if err != nil || state.TrackRuns[trackTestID1].Status != TrackStatusRunning {
				t.Fatalf("running record changed: %+v, %v", state.TrackRuns[trackTestID1], err)
			}
		})
	}
}

func TestTrackRunTerminalOutcomesAndNullableExit(t *testing.T) {
	cases := []struct {
		name    string
		status  string
		summary string
		exit    *int
	}{
		{"ok settled turn", TrackStatusOK, TrackSummaryCompleted, nil},
		{"ok proven exit zero", TrackStatusOK, TrackSummaryCompleted, intPtr(0)},
		{"failed nonzero", TrackStatusFailed, TrackSummaryNonzero, intPtr(2)},
		{"failed signal", TrackStatusFailed, TrackSummarySignal, intPtr(-9)},
		{"cancelled abandoned", TrackStatusCancelled, TrackSummaryAbandoned, nil},
		{"cancelled signal", TrackStatusCancelled, TrackSummarySignal, intPtr(-15)},
		{"infra launch failed", TrackStatusInfraFailed, TrackSummaryLaunchFailed, nil},
		{"infra signal", TrackStatusInfraFailed, TrackSummarySignal, intPtr(-9)},
		{"unknown unconfirmed", TrackStatusUnknown, TrackSummaryTurnUnconfirmed, nil},
		{"unknown lost", TrackStatusUnknown, TrackSummaryLost, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := startedTrackBook(t)
			r := trackFinishFixture(trackTestID1)
			r.Status, r.SummaryCode, r.Exit = tc.status, tc.summary, tc.exit
			r.ArtifactSHA256 = trackDigestAlt
			r.LogSHA256 = strings.Repeat("d", 64)
			r.TokensKnown = true
			r.TokensIn = 10
			r.TokensOut = 4
			if err := b.Change(30, "track_finish", func(x *Tx) error {
				_, _, err := x.FinishTrack(r, trackDigestFinish)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			state, err := b.View(0)
			if err != nil {
				t.Fatal(err)
			}
			got := state.TrackRuns[trackTestID1]
			if got.Status != tc.status || got.SummaryCode != tc.summary ||
				(got.Exit == nil) != (tc.exit == nil) || got.Exit != nil && *got.Exit != *tc.exit {
				t.Fatalf("exit presence/value lost: %+v want exit=%v", got, tc.exit)
			}
			// Terminal record is immutable even via direct Put.
			mutated := got
			mutated.SummaryCode = TrackSummaryLost
			if err := b.Change(40, "track_finish", func(x *Tx) error {
				x.Put(mutated)
				return nil
			}); !errors.Is(err, ErrDenied) {
				t.Fatalf("terminal rewrite accepted: %v", err)
			}
		})
	}
}

func TestTrackRunConflictingTerminalReplayAndDirectPut(t *testing.T) {
	b, _ := startedTrackBook(t)
	finish := trackFinishFixture(trackTestID1)
	if err := b.Change(30, "track_finish", func(x *Tx) error {
		_, _, err := x.FinishTrack(finish, trackDigestFinish)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Same phase with a different digest is a conflict, not a rewrite.
	withoutDigest := finish
	withoutDigest.PhaseDigests = nil
	if err := b.Change(40, "track_finish", func(x *Tx) error {
		_, _, err := x.FinishTrack(withoutDigest, trackDigestAlt)
		return err
	}); !errors.Is(err, ErrTrackConflict) {
		t.Fatalf("conflicting finish digest = %v, want ErrTrackConflict", err)
	}
	// Same digest but altered finish payload is also a conflict.
	altered := finish
	altered.End = 300
	if err := b.Change(40, "track_finish", func(x *Tx) error {
		_, _, err := x.FinishTrack(altered, trackDigestFinish)
		return err
	}); !errors.Is(err, ErrTrackConflict) {
		t.Fatalf("conflicting finish payload = %v, want ErrTrackConflict", err)
	}
	if n, err := b.Count(); err != nil || n != 3 {
		t.Fatalf("conflicts wrote event: %d, %v", n, err)
	}

	// Direct Tx.Put supports the same start then finish transitions.
	b2, _ := openTestBook(t)
	seedTrackProjects(t, b2, trackTestProj)
	start := trackStartFixture(trackTestID1, "")
	start.Status = TrackStatusRunning
	if err := b2.Change(10, "put_start", func(x *Tx) error { x.Put(start); return nil }); err != nil {
		t.Fatal(err)
	}
	directFinish := TrackRun{
		ID: trackTestID1, Project: trackTestProj, Kind: TrackKindResearch,
		Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
		Start: 100, End: 250, DurationMS: 150, Status: TrackStatusOK,
		SummaryCode:  TrackSummaryCompleted,
		PhaseDigests: map[string]string{TrackPhaseStart: trackDigestStart, TrackPhaseFinish: trackDigestFinish},
	}
	if err := b2.Change(20, "put_finish", func(x *Tx) error { x.Put(directFinish); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := b2.Change(30, "put_terminal", func(x *Tx) error { x.Put(directFinish); return nil }); !errors.Is(err, ErrDenied) {
		t.Fatalf("direct terminal rewrite = %v, want ErrDenied", err)
	}
}

func TestTrackRunLinkedContinuation(t *testing.T) {
	b, _ := openTestBook(t)
	seedTrackProjects(t, b, trackTestProj, trackTestProj2)
	parent := trackStartFixture(trackTestID1, "")
	startTrack(t, b, 10, parent)
	child := trackStartFixture(trackTestID2, trackTestID1)
	startTrack(t, b, 20, child)
	state, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if state.TrackRuns[trackTestID2].ParentID != trackTestID1 {
		t.Fatalf("parent link lost: %+v", state.TrackRuns[trackTestID2])
	}
	// Parent and child must share a registered project.
	cross := TrackRun{
		ID: "33333333333333333333333333333333", Project: trackTestProj2, Kind: TrackKindResearch,
		Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
		ParentID: trackTestID1, Start: 300,
		PhaseDigests: map[string]string{TrackPhaseStart: trackDigestStart},
	}
	if err := b.Change(30, "track_start", func(x *Tx) error {
		_, _, err := x.StartTrack(cross, trackDigestStart)
		return err
	}); !errors.Is(err, ErrTrackInvalid) {
		t.Fatalf("cross-project continuation = %v, want ErrTrackInvalid", err)
	}
	// Finish cannot silently change or erase the continuation link.
	fin := trackFinishFixture(trackTestID2)
	fin.ParentID = trackTestID1
	if err := b.Change(40, "track_finish", func(x *Tx) error {
		_, _, err := x.FinishTrack(fin, trackDigestFinish)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	changed := trackFinishFixture(trackTestID2)
	changed.ParentID = ""
	// Empty ParentID is omitted by wire finish and preserves existing identity.
	if err := b.Change(50, "track_finish", func(x *Tx) error {
		_, dup, err := x.FinishTrack(changed, trackDigestFinish)
		if err != nil || !dup {
			t.Fatalf("idempotent finish after parent preserved: dup=%v err=%v", dup, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTrackRunCloneHistoryAndReplayValidation(t *testing.T) {
	b, _ := startedTrackBook(t)
	finish := trackFinishFixture(trackTestID1)
	finish.Status = TrackStatusFailed
	finish.SummaryCode = TrackSummaryNonzero
	finish.Exit = intPtr(7)
	if err := b.Change(30, "track_finish", func(x *Tx) error {
		_, _, err := x.FinishTrack(finish, trackDigestFinish)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Historical cuts replay running and terminal phases.
	atStart, err := b.View(10)
	if err != nil || atStart.TrackRuns[trackTestID1].Status != TrackStatusRunning ||
		len(atStart.TrackRuns[trackTestID1].PhaseDigests) != 1 {
		t.Fatalf("start cut: %+v, %v", atStart.TrackRuns, err)
	}
	terminal, err := b.View(30)
	if err != nil || terminal.TrackRuns[trackTestID1].Status != TrackStatusFailed ||
		terminal.TrackRuns[trackTestID1].Exit == nil || *terminal.TrackRuns[trackTestID1].Exit != 7 {
		t.Fatalf("terminal cut: %+v, %v", terminal.TrackRuns, err)
	}

	// Reader mutation cannot alias the cached pointer or digest map.
	tr := terminal.TrackRuns[trackTestID1]
	*tr.Exit = 99
	tr.PhaseDigests[TrackPhaseFinish] = trackDigestAlt
	terminal.TrackRuns[trackTestID1] = tr
	terminal.TrackRuns["ghost"] = tr
	fresh, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	got := fresh.TrackRuns[trackTestID1]
	if got.Exit == nil || *got.Exit != 7 || got.PhaseDigests[TrackPhaseFinish] != trackDigestFinish || len(fresh.TrackRuns) != 1 {
		t.Fatalf("view aliased stored state: %+v", fresh.TrackRuns)
	}

	// Mutating a cached current View(0) snapshot must not alias the cache.
	current, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	ctr := current.TrackRuns[trackTestID1]
	if ctr.Exit == nil || *ctr.Exit != 7 {
		t.Fatalf("current view lost exit: %+v", ctr)
	}
	*ctr.Exit = 77
	ctr.PhaseDigests[TrackPhaseFinish] = trackDigestAlt
	current.TrackRuns[trackTestID1] = ctr
	current.TrackRuns["ghost"] = ctr
	freshCurrent, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	curGot := freshCurrent.TrackRuns[trackTestID1]
	if curGot.Exit == nil || *curGot.Exit != 7 || curGot.PhaseDigests[TrackPhaseFinish] != trackDigestFinish || len(freshCurrent.TrackRuns) != 1 {
		t.Fatalf("cached current view aliased stored state: %+v", freshCurrent.TrackRuns)
	}

	// Direct replay validation: valid start and finish events succeed; rewrites
	// and malformed transitions fail with ErrDenied.
	s := State{Projects: map[string]Project{trackTestProj: {ID: trackTestProj, Name: trackTestProj}}}
	start := trackStartFixture(trackTestID1, "")
	start.Status = TrackStatusRunning
	p, err := marshalPatch(State{TrackRuns: map[string]TrackRun{start.ID: start}})
	if err != nil {
		t.Fatal(err)
	}
	if err := reduceEvent(&s, 1, Mark{At: 1}, "book.TrackRun", p, reduceReplay); err != nil {
		t.Fatal(err)
	}
	directFinish := TrackRun{
		ID: trackTestID1, Project: trackTestProj, Kind: TrackKindResearch,
		Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
		Start: 100, End: 250, DurationMS: 150, Status: TrackStatusOK,
		SummaryCode:  TrackSummaryCompleted,
		PhaseDigests: map[string]string{TrackPhaseStart: trackDigestStart, TrackPhaseFinish: trackDigestFinish},
	}
	p, err = marshalPatch(State{TrackRuns: map[string]TrackRun{trackTestID1: directFinish}})
	if err != nil {
		t.Fatal(err)
	}
	if err := reduceEvent(&s, 2, Mark{At: 2}, "book.TrackRun", p, reduceReplay); err != nil {
		t.Fatal(err)
	}
	rewrite := directFinish
	rewrite.Status = TrackStatusFailed
	rewrite.SummaryCode = TrackSummaryNonzero
	rewrite.Exit = intPtr(1)
	p, _ = marshalPatch(State{TrackRuns: map[string]TrackRun{trackTestID1: rewrite}})
	if err := reduceEvent(&s, 3, Mark{At: 3}, "book.TrackRun", p, reduceReplay); !errors.Is(err, ErrDenied) {
		t.Fatalf("accepted terminal replay rewrite: %v", err)
	}

	// A start rewrite on a running state, and a direct finish without start.
	running := State{Projects: s.Projects, TrackRuns: map[string]TrackRun{trackTestID1: cloneTrackRun(start)}}
	changedStart := start
	changedStart.Start = 101
	p, _ = marshalPatch(State{TrackRuns: map[string]TrackRun{trackTestID1: changedStart}})
	if err := reduceEvent(&running, 1, Mark{At: 1}, "book.TrackRun", p, reduceReplay); !errors.Is(err, ErrDenied) {
		t.Fatalf("accepted start rewrite: %v", err)
	}
	empty := State{Projects: s.Projects}
	p, _ = marshalPatch(State{TrackRuns: map[string]TrackRun{trackTestID1: directFinish}})
	if err := reduceEvent(&empty, 1, Mark{At: 1}, "book.TrackRun", p, reduceReplay); !errors.Is(err, ErrDenied) {
		t.Fatalf("accepted finish without start: %v", err)
	}
	badPhase := directFinish
	badPhase.PhaseDigests = map[string]string{TrackPhaseStart: trackDigestStart, TrackPhaseFinish: trackDigestFinish, "extra": trackDigestAlt}
	p, _ = marshalPatch(State{TrackRuns: map[string]TrackRun{trackTestID1: badPhase}})
	if err := reduceEvent(&running, 1, Mark{At: 1}, "book.TrackRun", p, reduceReplay); !errors.Is(err, ErrDenied) {
		t.Fatalf("accepted unknown phase digest: %v", err)
	}

	// Invalid raw event is rejected by the full Book replay and notification index.
	raw := State{TrackRuns: map[string]TrackRun{trackTestID2: {
		ID: trackTestID2, Project: trackTestProj, Kind: TrackKindResearch,
		Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Start: 100,
		PhaseDigests: map[string]string{TrackPhaseStart: "bad"},
	}}}
	p, err = marshalPatch(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := appendRawEvent(t, b, "book.TrackRun", trackTestID2, "start", p); err == nil {
		t.Fatal("Book replay accepted invalid TrackRun")
	}
}

func TestTrackRunRejectsInvalidColdProjection(t *testing.T) {
	b, path := startedTrackBook(t)
	finish := trackFinishFixture(trackTestID1)
	if err := b.Change(30, "track_finish", func(x *Tx) error {
		_, _, err := x.FinishTrack(finish, trackDigestFinish)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s := assertProjection(t, b, 3)
	tr := s.TrackRuns[trackTestID1]
	tr.Status = TrackStatusFailed // completed summary no longer matches status
	s.TrackRuns[trackTestID1] = tr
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
		t.Fatal("ReadCurrent accepted invalid TrackRun projection")
	}
}

func TestTrackRunProcessCompletionRequiresObservedExit(t *testing.T) {
	processStart := func(id string) TrackRun {
		return TrackRun{
			ID: id, Project: trackTestProj, Kind: TrackKindExperiment,
			Provider: TrackNonModelProvider, Family: TrackNonModelFamily, Model: TrackNonModelModel,
			Start: 100,
		}
	}
	t.Run("reject process success without observed exit", func(t *testing.T) {
		b, _ := openTestBook(t)
		seedTrackProjects(t, b, trackTestProj)
		startTrack(t, b, 10, processStart(trackTestID1))
		fin := trackFinishFixture(trackTestID1)
		fin.Exit = nil
		err := b.Change(30, "track_finish", func(x *Tx) error {
			_, _, err := x.FinishTrack(fin, trackDigestFinish)
			return err
		})
		if !errors.Is(err, ErrTrackInvalid) {
			t.Fatalf("process success with nil exit = %v, want ErrTrackInvalid", err)
		}
		if n, err := b.Count(); err != nil || n != 2 {
			t.Fatalf("rejected process finish wrote event: %d, %v", n, err)
		}
		state, err := b.View(0)
		if err != nil || state.TrackRuns[trackTestID1].Status != TrackStatusRunning {
			t.Fatalf("process record changed: %+v, %v", state.TrackRuns[trackTestID1], err)
		}
	})
	t.Run("accept process success with observed zero exit", func(t *testing.T) {
		b, _ := openTestBook(t)
		seedTrackProjects(t, b, trackTestProj)
		startTrack(t, b, 10, processStart(trackTestID1))
		fin := trackFinishFixture(trackTestID1)
		fin.Exit = intPtr(0)
		if err := b.Change(30, "track_finish", func(x *Tx) error {
			_, _, err := x.FinishTrack(fin, trackDigestFinish)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		state, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		got := state.TrackRuns[trackTestID1]
		if got.Exit == nil || *got.Exit != 0 || got.Status != TrackStatusOK {
			t.Fatalf("process finish lost exit: %+v", got)
		}
	})
	t.Run("accept settled model turn without process exit", func(t *testing.T) {
		b, _ := openTestBook(t)
		seedTrackProjects(t, b, trackTestProj)
		startTrack(t, b, 10, trackStartFixture(trackTestID1, ""))
		fin := trackFinishFixture(trackTestID1)
		fin.Exit = nil
		if err := b.Change(30, "track_finish", func(x *Tx) error {
			_, _, err := x.FinishTrack(fin, trackDigestFinish)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		state, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		got := state.TrackRuns[trackTestID1]
		if got.Exit != nil || got.Status != TrackStatusOK || got.SummaryCode != TrackSummaryCompleted {
			t.Fatalf("model turn finish: %+v", got)
		}
	})
}

func TestTrackRunValidUsageRejectsUnprovenMeasurements(t *testing.T) {
	cases := map[string]func(*TrackRun){
		"unflagged tokens": func(r *TrackRun) {
			r.TokensKnown = false
			r.TokensIn = 100
			r.TokensOut = 25
		},
		"unknown cost with micro": func(r *TrackRun) {
			r.CostKnown = false
			r.CostMicro = 500
		},
		"known cost without source": func(r *TrackRun) {
			r.CostKnown = true
			r.CostMicro = 500
			r.UsageSource = ""
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			b, _ := startedTrackBook(t)
			fin := trackFinishFixture(trackTestID1)
			mutate(&fin)
			err := b.Change(30, "track_finish", func(x *Tx) error {
				_, _, err := x.FinishTrack(fin, trackDigestFinish)
				return err
			})
			if !errors.Is(err, ErrTrackInvalid) {
				t.Fatalf("write error = %v, want ErrTrackInvalid", err)
			}
			if n, err := b.Count(); err != nil || n != 2 {
				t.Fatalf("invalid usage wrote event: %d, %v", n, err)
			}
			// Replay rejects the same payload.
			s := State{Projects: map[string]Project{trackTestProj: {ID: trackTestProj, Name: trackTestProj}}}
			start := trackStartFixture(trackTestID1, "")
			start.Status = TrackStatusRunning
			start.PhaseDigests = map[string]string{TrackPhaseStart: trackDigestStart}
			p, err := marshalPatch(State{TrackRuns: map[string]TrackRun{trackTestID1: start}})
			if err != nil {
				t.Fatal(err)
			}
			if err := reduceEvent(&s, 1, Mark{At: 1}, "book.TrackRun", p, reduceReplay); err != nil {
				t.Fatal(err)
			}
			bad := TrackRun{
				ID: trackTestID1, Project: trackTestProj, Kind: TrackKindResearch,
				Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
				Start: 100, End: 250, DurationMS: 150, Status: TrackStatusOK,
				SummaryCode:  TrackSummaryCompleted,
				PhaseDigests: map[string]string{TrackPhaseStart: trackDigestStart, TrackPhaseFinish: trackDigestFinish},
			}
			mutate(&bad)
			p, err = marshalPatch(State{TrackRuns: map[string]TrackRun{trackTestID1: bad}})
			if err != nil {
				t.Fatal(err)
			}
			if err := reduceEvent(&s, 2, Mark{At: 2}, "book.TrackRun", p, reduceReplay); !errors.Is(err, ErrDenied) {
				t.Fatalf("replay error = %v, want ErrDenied", err)
			}
		})
	}
	t.Run("accept unknown cost and measured tokens without provenance", func(t *testing.T) {
		b, _ := startedTrackBook(t)
		fin := trackFinishFixture(trackTestID1)
		fin.TokensKnown = true
		fin.TokensIn = 10
		fin.TokensOut = 5
		fin.CostKnown = false
		fin.CostMicro = 0
		fin.UsageSource = ""
		if err := b.Change(30, "track_finish", func(x *Tx) error {
			_, _, err := x.FinishTrack(fin, trackDigestFinish)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTrackRunContinuationIntraPatchAndCycle(t *testing.T) {
	t.Run("same-tx parent and child start regardless of map order", func(t *testing.T) {
		b, _ := openTestBook(t)
		seedTrackProjects(t, b, trackTestProj)
		const (
			parentID = "ffffffffffffffffffffffffffffffff"
			childID  = "00000000000000000000000000000001"
		)
		parent := trackStartFixture(parentID, "")
		child := trackStartFixture(childID, parentID)
		if err := b.Change(10, "track_start", func(x *Tx) error {
			if _, _, err := x.StartTrack(parent, trackDigestStart); err != nil {
				return err
			}
			_, _, err := x.StartTrack(child, trackDigestStart)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		state, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		if state.TrackRuns[childID].ParentID != parentID || state.TrackRuns[parentID].ParentID != "" {
			t.Fatalf("continuation links lost: %+v", state.TrackRuns)
		}
	})
	t.Run("reject cyclic intra-patch starts", func(t *testing.T) {
		a := trackStartFixture(trackTestID1, trackTestID2)
		b := trackStartFixture(trackTestID2, trackTestID1)
		a.Status, b.Status = TrackStatusRunning, TrackStatusRunning
		a.PhaseDigests = map[string]string{TrackPhaseStart: trackDigestStart}
		b.PhaseDigests = map[string]string{TrackPhaseStart: trackDigestStart}
		s := State{Projects: map[string]Project{trackTestProj: {ID: trackTestProj, Name: trackTestProj}}}
		p, err := marshalPatch(State{TrackRuns: map[string]TrackRun{trackTestID1: a, trackTestID2: b}})
		if err != nil {
			t.Fatal(err)
		}
		if err := reduceEvent(&s, 1, Mark{At: 1}, "book.TrackRun", p, reduceReplay); !errors.Is(err, ErrDenied) {
			t.Fatalf("cyclic patch replay = %v, want ErrDenied", err)
		}
		if len(s.TrackRuns) != 0 {
			t.Fatalf("rejected cyclic patch published state: %+v", s.TrackRuns)
		}
	})
}

func TestTrackRunColdProjectionRejectsContinuationCycle(t *testing.T) {
	b, path := openTestBook(t)
	seedTrackProjects(t, b, trackTestProj)
	startTrack(t, b, 10, trackStartFixture(trackTestID1, ""))
	startTrack(t, b, 20, trackStartFixture(trackTestID2, ""))
	s := assertProjection(t, b, 3)
	a := s.TrackRuns[trackTestID1]
	c := s.TrackRuns[trackTestID2]
	a.ParentID = trackTestID2
	c.ParentID = trackTestID1
	s.TrackRuns[trackTestID1] = a
	s.TrackRuns[trackTestID2] = c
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
		t.Fatal("ReadCurrent accepted cyclic TrackRun continuation")
	}
}

func TestTrackRunReplayRequiresExitMember(t *testing.T) {
	const (
		missing = ``
		null    = `,"Exit":null`
		zero    = `,"Exit":0`
		nonzero = `,"Exit":2`
	)
	finishPayload := func(exitMember, status, summary string) []byte {
		return []byte(`{"TrackRuns":{"` + trackTestID1 + `":{"ID":"` + trackTestID1 +
			`","Project":"` + trackTestProj + `","Kind":"research","Provider":"codex","Family":"openai",` +
			`"Model":"gpt-6.3-astra","Start":100,"End":250,"DurationMS":150,"Status":"` + status +
			`","SummaryCode":"` + summary + `"` + exitMember +
			`,"PhaseDigests":{"start":"` + trackDigestStart + `","finish":"` + trackDigestFinish + `"}}}}`)
	}
	startState := func(t *testing.T) State {
		t.Helper()
		s := State{Projects: map[string]Project{trackTestProj: {ID: trackTestProj, Name: trackTestProj}}}
		start := trackStartFixture(trackTestID1, "")
		start.Status = TrackStatusRunning
		start.PhaseDigests = map[string]string{TrackPhaseStart: trackDigestStart}
		p, err := marshalPatch(State{TrackRuns: map[string]TrackRun{trackTestID1: start}})
		if err != nil {
			t.Fatal(err)
		}
		if err := reduceEvent(&s, 1, Mark{At: 1}, "book.TrackRun", p, reduceReplay); err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Run("missing Exit rejected", func(t *testing.T) {
		s := startState(t)
		err := reduceEvent(&s, 2, Mark{At: 2}, "book.TrackRun", finishPayload(missing, TrackStatusOK, TrackSummaryCompleted), reduceReplay)
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("missing Exit = %v, want ErrDenied", err)
		}
	})
	t.Run("explicit null Exit accepted for settled model turn", func(t *testing.T) {
		s := startState(t)
		if err := reduceEvent(&s, 2, Mark{At: 2}, "book.TrackRun", finishPayload(null, TrackStatusOK, TrackSummaryCompleted), reduceReplay); err != nil {
			t.Fatal(err)
		}
		got := s.TrackRuns[trackTestID1]
		if got.Exit != nil || got.Status != TrackStatusOK {
			t.Fatalf("explicit null exit: %+v", got)
		}
	})
	t.Run("observed zero Exit accepted", func(t *testing.T) {
		s := startState(t)
		if err := reduceEvent(&s, 2, Mark{At: 2}, "book.TrackRun", finishPayload(zero, TrackStatusOK, TrackSummaryCompleted), reduceReplay); err != nil {
			t.Fatal(err)
		}
		got := s.TrackRuns[trackTestID1]
		if got.Exit == nil || *got.Exit != 0 {
			t.Fatalf("observed zero exit: %+v", got)
		}
	})
	t.Run("nonzero Exit preserved", func(t *testing.T) {
		s := startState(t)
		if err := reduceEvent(&s, 2, Mark{At: 2}, "book.TrackRun", finishPayload(nonzero, TrackStatusFailed, TrackSummaryNonzero), reduceReplay); err != nil {
			t.Fatal(err)
		}
		got := s.TrackRuns[trackTestID1]
		if got.Exit == nil || *got.Exit != 2 || got.Status != TrackStatusFailed {
			t.Fatalf("nonzero exit: %+v", got)
		}
	})
	// Full Book replay also rejects an omitted Exit member.
	b, _ := openTestBook(t)
	seedTrackProjects(t, b, trackTestProj)
	startTrack(t, b, 10, trackStartFixture(trackTestID1, ""))
	if err := appendRawEvent(t, b, "book.TrackRun", trackTestID1, "finish", finishPayload(missing, TrackStatusOK, TrackSummaryCompleted)); err == nil {
		t.Fatal("Book replay accepted terminal TrackRun without Exit member")
	}
}

func TestTrackRunSameTxStartFinishRejected(t *testing.T) {
	b, _ := openTestBook(t)
	seedTrackProjects(t, b, trackTestProj)
	err := b.Change(10, "track_same_tx", func(x *Tx) error {
		if _, _, err := x.StartTrack(trackStartFixture(trackTestID1, ""), trackDigestStart); err != nil {
			return err
		}
		_, _, err := x.FinishTrack(trackFinishFixture(trackTestID1), trackDigestFinish)
		return err
	})
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("same-tx start+finish = %v, want ErrDenied", err)
	}
	if n, err := b.Count(); err != nil || n != 1 {
		t.Fatalf("rejected same-tx start+finish wrote event: %d, %v", n, err)
	}
	state, err := b.View(0)
	if err != nil || len(state.TrackRuns) != 0 {
		t.Fatalf("rejected same-tx start+finish published state: %+v, %v", state.TrackRuns, err)
	}
}
