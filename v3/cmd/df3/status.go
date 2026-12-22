package main

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/notify"
	"df3/internal/release"
	"df3/internal/scorecard"
	"df3/internal/telemetry"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// status must not initialize, migrate or acquire a write transaction on a Book.
// Delegate the verified read-only snapshot to book.ReadCurrent and project only
// operational facts without returning words, paths, leases or provider data.
func status(ctx context.Context, file string, out io.Writer) error {
	return projectStatus(ctx, file, "", out)
}

func projectStatus(ctx context.Context, file, project string, out io.Writer) error {
	abs, err := filepath.Abs(file)
	if err != nil {
		return fault.New("STATUS_PATH", "Supply an existing --book path")
	}
	fi, err := os.Lstat(abs)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 {
		return fault.New("STATUS_BOOK", "Select an existing 0600 Book")
	}
	s, head, err := book.ReadCurrent(ctx, abs)
	if err != nil {
		switch {
		case errors.Is(err, notify.ErrBookCorrupt):
			return fault.New("STATUS_CHAIN", "The Book event chain is incomplete or corrupt")
		case errors.Is(err, book.ErrDenied):
			return fault.New("STATUS_BOOK", "Select an existing 0600 Book")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return fault.New("STATUS_READ", "The Book read was canceled or timed out")
		default:
			return fault.New("STATUS_READ", "Check ledger schema and WAL access")
		}
	}
	// A failed read is not proof that a legacy pulse is still authoritative.
	// Only an absent or genuinely empty pre-migration store permits replay.
	asOf := time.Now().UnixMilli()
	path := filepath.Join(filepath.Dir(abs), "telemetry.db")
	store, err := telemetry.OpenForBook(path, s, false)
	var beats map[string]int64
	if err == nil {
		defer store.Close()
		beats, err = store.ReadHeartbeats(ctx, asOf)
	} else if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
		err = nil
	}
	if len(s.MigrationReceipts) == 0 && err == nil && len(beats) == 0 {
		return writeStatus(out, s, head, latestQueue(s), project)
	}
	return writeStatusWithHeartbeats(out, s, head, latestQueue(s), project, beats)
}

// latestQueue returns the queue snapshot with the highest logical timestamp.
// Ties on At are resolved strictly deterministically by the lexicographically
// smallest queue ID. Real book transactions use strictly monotonic timestamps
// and History intentionally evicts intermediate transient dispatch marks, so
// the winner must not depend on History order or Go map iteration order.
func latestQueue(s book.State) book.Queue {
	var best book.Queue
	bestID := ""
	have := false
	for id, q := range s.Queues {
		if q.At <= 0 {
			continue
		}
		if !have || q.At > best.At || (q.At == best.At && id < bestID) {
			best, bestID, have = q, id, true
		}
	}
	return best
}

// writeStatus preserves the legacy replay projection, including its zero
// sentinel. A live store supplies actual observations or explicit unknowns.
func writeStatus(out io.Writer, s book.State, head string, queue book.Queue, project string) error {
	beats := make(map[string]int64, len(s.Projects))
	for id := range s.Projects {
		beats[id] = s.Signals["pulse:"+id].At
	}
	return writeStatusWithHeartbeats(out, s, head, queue, project, beats)
}

func writeStatusWithHeartbeats(out io.Writer, s book.State, head string, queue book.Queue, project string, beats map[string]int64) error {
	projects := []any{}
	tasks := []any{}
	requests := []any{}
	questions := []any{}
	runs := []any{}
	proofs := []any{}
	for _, id := range slices.Sorted(maps.Keys(s.Projects)) {
		p := s.Projects[id]
		if project != "" && id != project {
			continue
		}
		var heartbeat *int64
		if at, ok := beats[id]; ok {
			heartbeat = &at
		}
		projects = append(projects, map[string]any{"id": p.ID, "rank": p.Rank, "slots": p.Slots, "publish": p.Push, "heartbeat_ms": heartbeat})
	}
	for _, id := range slices.Sorted(maps.Keys(s.Requests)) {
		r := s.Requests[id]
		if project != "" && r.Project != project {
			continue
		}
		requests = append(requests, map[string]any{"id": r.ID, "project": r.Project, "profile": book.EffectiveProfile(r.Profile), "status": r.Status, "title": fault.Summary(r.Title, 100)})
	}
	for _, id := range slices.Sorted(maps.Keys(s.Tasks)) {
		t := s.Tasks[id]
		if project != "" && t.Project != project {
			continue
		}
		tasks = append(tasks, map[string]any{"id": id, "project": t.Project, "request": t.Request, "profile": book.EffectiveProfile(t.Profile), "title": fault.Summary(t.Title, 140), "role": t.Role, "status": t.Status, "sha": t.SHA, "release": t.Release, "priority": t.Priority, "rework": t.Rework, "deps": t.Deps})
	}
	for _, id := range slices.Sorted(maps.Keys(s.Questions)) {
		q := s.Questions[id]
		if q.Status == "open" && (project == "" || q.Project == project) {
			questions = append(questions, map[string]any{"id": q.ID, "task": q.Task, "project": q.Project, "kind": q.Kind, "text": fault.Summary(q.Text, 320), "sha": q.SHA, "auto_ms": q.Auto})
		}
	}
	var runProjects map[string]string
	if project != "" {
		runProjects = scorecard.RunProjects(s)
	}
	// Pin one inclusive recent window, using the same clock as scorecard.
	cut := max(time.Now().UnixMilli(), s.Last)
	from := cut - (24 * time.Hour).Milliseconds()
	for _, id := range slices.Sorted(maps.Keys(s.Runs)) {
		r := s.Runs[id]
		if project != "" && runProjects[id] != project {
			continue
		}
		if r.End == 0 || r.End >= from && r.End <= cut {
			u := scorecard.RunUsage(r)
			runs = append(runs, map[string]any{
				"id": r.ID, "task": r.Task, "role": r.Role, "provider": r.Provider, "family": r.Family,
				"status": r.Status, "verdict": r.Verdict, "sha": r.SHA, "detail": fault.Summary(r.Error, 360),
				"tokens_known": u.TokensIn != nil, "cache_known": u.CachedTokens != nil,
				"cost_known": u.CostMicro != nil, "charge_known": u.ChargeMicro != nil,
				"tokens_in": u.TokensIn, "tokens_out": u.TokensOut, "cached_tokens": u.CachedTokens,
				"cost_micro": u.CostMicro, "charge_micro": u.ChargeMicro,
			})
		}
	}
	// Snapshot counts cover all invocations, including still-running ones.
	// Never append tracking records to the recent code runs or proof list.
	trackCounts := map[string]int{
		"total": 0, book.TrackStatusRunning: 0, book.TrackStatusOK: 0, book.TrackStatusFailed: 0,
		book.TrackStatusCancelled: 0, book.TrackStatusInfraFailed: 0, book.TrackStatusUnknown: 0,
	}
	for _, r := range s.TrackRuns {
		if project == "" || project == r.Project {
			trackCounts["total"]++
			trackCounts[r.Status]++
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.Proofs)) {
		p := s.Proofs[id]
		if project != "" && s.Tasks[p.Task].Project != project {
			continue
		}
		proofs = append(proofs, map[string]any{"id": id, "task": p.Task, "sha": p.SHA, "accepted": release.Green(s, p), "published": release.Verified(s, p), "checks": p.Files, "l2": p.L2})
	}
	probes := map[string]any{}
	for id, v := range s.Signals {
		if strings.HasPrefix(id, "probe:") {
			probes[strings.TrimPrefix(id, "probe:")] = map[string]any{"at_ms": v.At, "state": v.Ref}
		}
	}
	result := map[string]any{"seq": s.Seq, "at_ms": s.Last, "head": head, "projects": projects, "requests": requests, "tasks": tasks, "runs": runs, "open_questions": questions, "proofs": proofs, "queue": queue.Rows, "slots": queue.Slots, "free_mib": queue.Free, "quota": queue.Quota, "probes": probes}
	result["track_counts"] = trackCounts
	if project != "" {
		rows := []book.Candidate{}
		for _, row := range queue.Rows {
			if s.Tasks[row.ID].Project == project {
				rows = append(rows, row)
			}
		}
		result["queue"] = rows
		result["project_filter"] = project
	}
	return json.NewEncoder(out).Encode(result)
}
