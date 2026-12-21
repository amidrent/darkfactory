package main

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/notify"
	"df3/internal/release"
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
	return writeStatus(out, s, head, latestQueue(s), project)
}

// latestQueue returns the queue snapshot with the highest logical timestamp.
// Equal timestamps keep the first maximum in event history order, and fall
// back to the lexicographically smallest queue ID for an unknown order.
func latestQueue(s book.State) book.Queue {
	arrival := make(map[string]int, len(s.History))
	for i, mark := range s.History {
		if _, seen := arrival[mark.ID]; !seen {
			arrival[mark.ID] = i
		}
	}
	var best book.Queue
	bestID := ""
	bestRank, bestKnown := 0, false
	for _, id := range slices.Sorted(maps.Keys(s.Queues)) {
		q := s.Queues[id]
		if q.At <= 0 {
			continue
		}
		rank, known := arrival[id]
		if q.At > best.At {
			best, bestID, bestRank, bestKnown = q, id, rank, known
			continue
		}
		if q.At < best.At {
			continue
		}
		if known && bestKnown && rank != bestRank {
			if rank < bestRank {
				best, bestID, bestRank, bestKnown = q, id, rank, known
			}
			continue
		}
		if id < bestID {
			best, bestID, bestRank, bestKnown = q, id, rank, known
		}
	}
	return best
}

func writeStatus(out io.Writer, s book.State, head string, queue book.Queue, project string) error {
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
		projects = append(projects, map[string]any{"id": p.ID, "rank": p.Rank, "slots": p.Slots, "publish": p.Push, "heartbeat_ms": s.Signals["pulse:"+id].At})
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
	for _, id := range slices.Sorted(maps.Keys(s.Runs)) {
		r := s.Runs[id]
		if project != "" && s.Tasks[r.Task].Project != project {
			continue
		}
		if r.End == 0 || time.Since(time.UnixMilli(r.End)) < 24*time.Hour {
			runs = append(runs, map[string]any{"id": r.ID, "task": r.Task, "role": r.Role, "provider": r.Provider, "family": r.Family, "status": r.Status, "verdict": r.Verdict, "sha": r.SHA, "detail": fault.Summary(r.Error, 360)})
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
