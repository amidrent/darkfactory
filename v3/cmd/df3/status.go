package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/notify"
	"df3/internal/release"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// status must not initialize, migrate or acquire a write transaction on a Book.
// Fold only operational facts from one read-only WAL snapshot, checking every
// link in the ledger without returning words, paths, leases or provider data.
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
		// The shared reader requires a 0700 directory, while status historically
		// supports readable read-only (for example 0500) private directories with
		// an already-materialized WAL. Keep that contract with a full verified scan.
		if readableLegacyStatusDir(filepath.Dir(abs)) {
			return projectStatusScan(ctx, abs, project, out)
		}
		if errors.Is(err, notify.ErrBookCorrupt) {
			return fault.New("STATUS_CHAIN", "The Book event chain is incomplete or corrupt")
		}
		if errors.Is(err, book.ErrDenied) {
			return fault.New("STATUS_BOOK", "Select an existing 0600 Book")
		}
		return fault.New("STATUS_READ", "Check ledger schema and WAL access")
	}
	return writeStatus(out, s, head, latestQueue(s), project)
}

func readableLegacyStatusDir(dir string) bool {
	fi, err := os.Lstat(dir)
	return err == nil && fi.IsDir() && fi.Mode().Perm() != 0700 && fi.Mode().Perm()&0500 == 0500
}

func projectStatusScan(ctx context.Context, file, project string, out io.Writer) error {
	uri := url.URL{Scheme: "file", Path: file, RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return fault.New("STATUS_OPEN", "Cannot open Book read-only")
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT seq,ts,entity_type,entity_id,event_kind,payload_json,sha256_prev,sha256 FROM book_events ORDER BY seq")
	if err != nil {
		return fault.New("STATUS_READ", "Check ledger schema and WAL access")
	}
	defer rows.Close()
	var s book.State
	var head string
	var fold statusFold
	var seq int
	var at int64
	var typ, id, kind, prev, hash string
	var payload sql.RawBytes
	h := sha256.New()
	var digest [sha256.Size]byte
	var encoded [sha256.Size * 2]byte
	bad := fault.New("STATUS_CHAIN", "The Book event chain is incomplete or corrupt")
	for rows.Next() {
		if rows.Scan(&seq, &at, &typ, &id, &kind, &payload, &prev, &hash) != nil || prev != head || seq != s.Seq+1 || at <= s.Last {
			return bad
		}
		h.Reset()
		fmt.Fprintf(h, "%d:%d:%q:%q:%q:%s:", seq, at, typ, id, kind, prev)
		h.Write(payload)
		hex.Encode(encoded[:], h.Sum(digest[:0]))
		if hash != string(encoded[:]) {
			return bad
		}
		s.Seq = seq
		s.Last = at
		head = hash
		if !fold.fast(kind, payload) && !fold.full(&s, payload) {
			return bad
		}
	}
	if rows.Err() != nil || !fold.finish(&s) {
		return bad
	}
	return writeStatus(out, s, head, fold.queue, project)
}

// statusFold holds only the winning queue and the last value per signal key.
// Rows.Scan's RawBytes expire at Next; all retained JSON is copied before then.
type statusFold struct {
	buf         bytes.Buffer
	dec         jsontext.Decoder
	queue       book.Queue
	queueJSON   []byte
	signals     map[string][]byte
	signalBatch []statusSignal
}

type statusSignal struct {
	id  string
	raw []byte
}

// Stream one object, consuming each value in the visitor. ReadValue validates
// nested JSON directly in the bytes.Buffer without walking individual tokens.
func statusObject(d *jsontext.Decoder, visit func(jsontext.Token) bool) bool {
	if tok, err := d.ReadToken(); err != nil || tok.Kind() != jsontext.KindBeginObject {
		return false
	}
	for d.PeekKind() == jsontext.KindString {
		key, err := d.ReadToken()
		if err != nil || !visit(key) {
			return false
		}
	}
	end, err := d.ReadToken()
	return err == nil && end.Kind() == jsontext.KindEndObject
}

// Queue.At can be backdated. Compare actual timestamps across both folds;
// leave multi-queue transactions to the original map reducer.
func statusQueue(d *jsontext.Decoder, payload []byte) (raw []byte, at int64, ok bool) {
	ok = statusObject(d, func(jsontext.Token) bool {
		if raw != nil {
			return false
		}
		start := d.InputOffset()
		if !statusObject(d, func(field jsontext.Token) bool {
			if !strings.EqualFold(field.String(), "At") {
				_, err := d.ReadValue()
				return err == nil
			}
			tok, err := d.ReadToken()
			if err != nil || tok.Kind() != jsontext.KindNumber {
				return false
			}
			at, err = tok.Int()
			return err == nil
		}) {
			return false
		}
		raw = bytes.TrimLeft(payload[start:d.InputOffset()], ": \t\r\n")
		return true
	})
	return raw, at, ok
}

// entity_id is just the last Put: a heartbeat can update many projects,
// and successive rows can overlap only partially. Stage the actual map keys
// until the entire payload (including any following fields) is validated.
func (f *statusFold) scanSignals(kind string, payload []byte) bool {
	switch kind {
	case "heartbeat", "subscription", "cursor", "delivery":
	default:
		return false
	}
	return statusObject(&f.dec, func(key jsontext.Token) bool {
		id := key.String()
		if strings.HasPrefix(id, "decision_") || f.dec.PeekKind() != jsontext.KindBeginObject {
			return false
		}
		v, err := f.dec.ReadValue()
		if err != nil {
			return false
		}
		end := int(f.dec.InputOffset())
		f.signalBatch = append(f.signalBatch, statusSignal{id, payload[end-len(v) : end]})
		return true
	})
}

func (f *statusFold) fast(kind string, payload []byte) bool {
	f.buf = *bytes.NewBuffer(payload)
	d := &f.dec
	// Match encoding/json's syntax rules without building a name index for
	// every nested telemetry object. Repeat maps use the full merge below.
	d.Reset(&f.buf, jsontext.AllowDuplicateNames(true))
	var queue []byte
	var at int64
	f.signalBatch = f.signalBatch[:0]
	ok := statusObject(d, func(key jsontext.Token) bool {
		switch key.String() {
		case "Samples", "Words", "Leases":
			v, err := d.ReadValue()
			return err == nil && v.Kind() == jsontext.KindBeginObject
		case "Queues":
			if queue != nil {
				return false
			}
			var single bool
			queue, at, single = statusQueue(d, payload)
			return single
		case "Signals":
			return len(f.signalBatch) == 0 && f.scanSignals(kind, payload)
		default:
			return false
		}
	})
	if !ok {
		return false
	}
	if _, err := d.ReadToken(); err != io.EOF {
		return false
	}
	if at > f.queue.At {
		f.queue.At = at
		f.queueJSON = append(f.queueJSON[:0], queue...)
	}
	for _, sig := range f.signalBatch {
		if f.signals == nil {
			f.signals = make(map[string][]byte)
		}
		f.signals[sig.id] = append(f.signals[sig.id][:0], sig.raw...)
	}
	return true
}

func (f *statusFold) full(s *book.State, payload []byte) bool {
	// Ignore sample bodies even in mixed transactions. Decode signals in a
	// separate map so only keys overwritten by this row lose deferred values.
	delta := struct {
		*book.State
		Samples struct{}
		Signals map[string]book.Signal
	}{State: s, Signals: make(map[string]book.Signal)}
	if json.Unmarshal(payload, &delta) != nil {
		return false
	}
	if delta.Signals == nil { // explicit null resets the map
		clear(f.signals)
		s.Signals = nil
	}
	for id, sig := range delta.Signals {
		delete(f.signals, id)
		if s.Signals == nil {
			s.Signals = make(map[string]book.Signal)
		}
		s.Signals[id] = sig
	}
	for _, q := range s.Queues {
		if q.At > f.queue.At {
			f.queue = q
			f.queueJSON = nil
		}
	}
	s.Queues = nil
	return true
}

func (f *statusFold) finish(s *book.State) bool {
	if f.queueJSON != nil {
		f.queue = book.Queue{}
		if json.Unmarshal(f.queueJSON, &f.queue) != nil {
			return false
		}
	}
	for id, raw := range f.signals {
		var sig book.Signal
		if json.Unmarshal(raw, &sig) != nil {
			return false
		}
		if s.Signals == nil {
			s.Signals = make(map[string]book.Signal)
		}
		s.Signals[id] = sig
	}
	return true
}

// latestQueue returns the queue snapshot with the highest logical timestamp.
// Equal timestamps resolve deterministically by descending queue ID, never by
// Go map iteration order.
func latestQueue(s book.State) book.Queue {
	var best book.Queue
	bestID := ""
	for _, id := range slices.Sorted(maps.Keys(s.Queues)) {
		q := s.Queues[id]
		if q.At <= 0 {
			continue
		}
		if q.At > best.At || q.At == best.At && id > bestID {
			best, bestID = q, id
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
