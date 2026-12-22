package scheduler

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/release"
	"encoding/json/v2"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"time"
)

const LeaseDuration = 30 * time.Second

// A dispatch hands a fresh grant to work only after Change commits. Keep the
// monotonic origin across that handoff (including a slow commit or a paused
// launcher). A replayed Book row alone can never recreate this capability.
// Aborted/unused grants expire without a Book write.
type grant struct {
	lease book.Lease
	at    time.Time
	timer *time.Timer
}

var grants sync.Map // token -> *grant; consumed once, never a renewal cache

// In-process attempt holds prevent the scheduler from minting a fresh lease
// for a task whose writer pin or work goroutine has not finished unwinding.
// The canonical Book directory scopes each hold, so independent Books running
// the same (Project, ID) never fence each other while multiple handles to one
// Book share the same identity.
type taskHold struct {
	Book, Project, ID string
}

var taskHolds struct {
	sync.Mutex
	m map[taskHold]int
}

func HoldTask(book, project, id string) {
	if book == "" || project == "" || id == "" {
		return
	}
	taskHolds.Lock()
	if taskHolds.m == nil {
		taskHolds.m = make(map[taskHold]int)
	}
	taskHolds.m[taskHold{book, project, id}]++
	taskHolds.Unlock()
}

func ReleaseTask(book, project, id string) {
	if book == "" || project == "" || id == "" {
		return
	}
	taskHolds.Lock()
	k := taskHold{book, project, id}
	if taskHolds.m[k] <= 1 {
		delete(taskHolds.m, k)
	} else {
		taskHolds.m[k]--
	}
	taskHolds.Unlock()
}

// TaskHeld reports an exact in-process writer hold for one Book identity.
func TaskHeld(book, project, id string) bool {
	if book == "" || project == "" || id == "" {
		return false
	}
	taskHolds.Lock()
	held := taskHolds.m[taskHold{book, project, id}] > 0
	taskHolds.Unlock()
	return held
}

func taskBusy(l Limits, project, id string) bool {
	if project == "" || id == "" {
		return false
	}
	taskHolds.Lock()
	defer taskHolds.Unlock()
	if l.BookDir != "" {
		return taskHolds.m[taskHold{l.BookDir, project, id}] > 0
	}
	// Portfolio assembles Limits from the fleet manifest without a Book key.
	// An unknown Book on a live dispatcher (readiness callbacks present) fails
	// closed against any matching in-process hold; observational projections
	// carry no callbacks and never consult runtime holds.
	if l.ProjectReady == nil && l.Stage3Ready == nil && l.QuotaReady == nil {
		return false
	}
	for k, n := range taskHolds.m {
		if n > 0 && k.Project == project && k.ID == id {
			return true
		}
	}
	return false
}

func TakeGrant(l book.Lease) (time.Time, error) {
	value, ok := grants.Load(l.Token)
	if !ok {
		return time.Time{}, book.ErrDenied
	}
	g := value.(*grant)
	if l.ID != g.lease.ID || l.Project != g.lease.Project || l.Branch != g.lease.Branch || l.Until != g.lease.Until ||
		l.Run != "" || len(l.Runs) != 0 || !grants.CompareAndDelete(l.Token, g) {
		return time.Time{}, book.ErrDenied
	}
	if g.timer != nil {
		g.timer.Stop()
	}
	now := time.Now()
	deadline := g.at.Add(min(LeaseDuration, time.UnixMilli(l.Until).Sub(g.at)))
	if now.Before(g.at) || now.UnixMilli() >= l.Until || !now.Before(deadline) {
		return time.Time{}, book.ErrDenied
	}
	return deadline, nil
}

// FenceGrant discards an unclaimed handoff on controller takeover.
func FenceGrant(l book.Lease) {
	if g, ok := grants.Load(l.Token); ok && g.(*grant).lease.ID == l.ID {
		if grants.CompareAndDelete(l.Token, g) && g.(*grant).timer != nil {
			g.(*grant).timer.Stop()
		}
	}
}

type Limits struct {
	Slots, FreeMiB, SlotMiB int
	Killed                  bool
	Quota                   map[string]int
	BookDir                 string                           `json:"-" yaml:"-"`
	ProjectReady            func(string) bool                `json:"-" yaml:"-"`
	QuotaReady              func(book.Task) bool             `json:"-" yaml:"-"`
	Stage3Ready             func(book.State, book.Task) bool `json:"-" yaml:"-"`
}

// Proven is also used to inspect completed, pre-journal recoveries. Their
// historical decision can explain a past run, never qualify for a new grant.
func Proven(s book.State, t book.Task) bool {
	if t.Role != "recovery" || t.Parent == "" {
		return false
	}
	if slices.Contains([]string{"queued", "waiting_deps", "rework"}, t.Status) {
		_, ok := release.PendingRecovery(s, t)
		return ok
	}
	if _, ok := release.RecoveryProof(s, t); ok {
		return true
	}
	parent := s.Tasks[t.Parent]
	if parent.Status != "failed" || parent.Project != t.Project || parent.Request != t.Request || parent.Role != "release" || t.Request == "" {
		return false
	}
	for _, d := range s.Decisions {
		if d.Actor != "recovery" || d.Task != t.ID || d.Kind != "" || d.Ref != "" {
			continue
		}
		p := s.Proofs[d.Failure]
		key := book.ReleaseBinding{Project: t.Project, Task: p.Task, AttemptID: p.AttemptID, SHA: p.SHA}
		if p.RollbackCommit == "" && p.FailureDigest == "" && s.ReleaseSteps[key.StageKey(book.ReleaseAccepted)].ID == "" &&
			p.ID == d.Failure && p.At > 0 && p.At <= d.At && d.At <= t.Created && p.Task == t.Parent && p.SHA == parent.SHA && p.SHA == d.SHA &&
			p.Merge == p.SHA && p.Push == p.SHA && p.CI == p.SHA && (p.Failed == "deploy" || p.Failed == "smoke") &&
			p.Rollback == p.Base && release.SHA.MatchString(p.Base) && release.Green(s, p) {
			return true
		}
	}
	return false
}

func Rank(s book.State, l Limits) []book.Candidate {
	priority := map[string]int{}
	boost := map[string]string{}
	ids := []string{}
	for id, t := range s.Tasks {
		if !slices.Contains([]string{"done", "stopped", "failed"}, t.Status) {
			priority[id] = t.Priority
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for range len(ids) {
		changed := false
		for _, id := range ids {
			for _, dep := range s.Tasks[id].Deps {
				if priority[dep] > priority[id] {
					priority[dep] = priority[id]
					boost[dep] = id
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}
	used := map[string]int{}
	locked := map[[2]string]bool{}
	n := 0
	for _, v := range s.Leases {
		if v.Token != "" {
			used[v.Project]++
			locked[[2]string{v.Project, v.Branch}] = true
			n++
		}
	}
	var rows []book.Candidate
	for _, id := range ids {
		t := s.Tasks[id]
		if !slices.Contains([]string{"queued", "waiting_deps", "rework"}, t.Status) {
			continue
		}
		r := book.Candidate{ID: id, Priority: priority[id], Boost: boost[id], Recovery: Proven(s, t)}
		for _, d := range t.Deps {
			if s.Tasks[d].Status != "done" {
				r.Needs = append(r.Needs, d)
			}
		}
		switch {
		case len(r.Needs) > 0:
			r.Blocked = "deps"
		case t.Source != "":
			r.Blocked = "shadow"
		case t.Role == "recovery" && !r.Recovery:
			r.Blocked = "proof"
		case l.Stage3Ready != nil && !l.Stage3Ready(s, t):
			r.Blocked = "spec_review"
		case l.Killed:
			r.Blocked = "stop"
		case l.ProjectReady != nil && !l.ProjectReady(t.Project):
			r.Blocked = "stopped"
		case l.SlotMiB <= 0 || l.FreeMiB < (n+1)*l.SlotMiB:
			r.Blocked = "ram"
		case n >= l.Slots || used[t.Project] >= s.Projects[t.Project].Slots:
			r.Blocked = "slots"
		case t.Branch == "" || locked[[2]string{t.Project, t.Branch}] || s.Leases[id].Token != "" || taskBusy(l, t.Project, t.ID):
			r.Blocked = "writer"
		case l.QuotaReady != nil && !l.QuotaReady(t):
			r.Blocked = "quota"
		}
		rows = append(rows, r)
	}
	slices.SortFunc(rows, func(a, b book.Candidate) int {
		if a.Recovery != b.Recovery {
			if a.Recovery {
				return -1
			}
			return 1
		}
		u, v := s.Tasks[a.ID], s.Tasks[b.ID]
		return cmp.Or(cmp.Compare(a.Priority, b.Priority), cmp.Compare(s.Projects[u.Project].Rank, s.Projects[v.Project].Rank), cmp.Compare(u.Created, v.Created), cmp.Compare(a.ID, b.ID))
	})
	rank := 0
	for i := range rows {
		if len(rows[i].Needs) == 0 {
			rank++
			rows[i].Rank = rank
		}
	}
	return rows
}

// DecisionSHA256 takes the state after allocation, including all lease changes
// in the transaction. Replay can use the same projection before trimming it.
func DecisionSHA256(s book.State, q book.Queue) (string, error) {
	d := struct {
		Rows             []book.Candidate
		Expected, Chosen string
		Killed           bool
		Slots, SlotMiB   int
		ProjectSlots     map[string]int
		Occupied         [][3]string
	}{
		Rows: q.Rows, Expected: q.Expected, Chosen: q.Chosen,
		Killed: q.Killed, Slots: q.Slots, SlotMiB: q.SlotMiB,
		ProjectSlots: make(map[string]int, len(s.Projects)),
	}
	for id, p := range s.Projects {
		d.ProjectSlots[id] = p.Slots
	}
	for id, lease := range s.Leases {
		if lease.Token != "" {
			d.Occupied = append(d.Occupied, [3]string{lease.Project, lease.Branch, id})
		}
	}
	slices.SortFunc(d.Occupied, func(a, b [3]string) int { return slices.Compare(a[:], b[:]) })
	// JSON v2 encodes nil slices (including Needs) as [], and Deterministic
	// sorts map keys without disturbing the scheduler's row or dependency order.
	data, err := json.Marshal(d, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func unchangedDecision(s book.State, q book.Queue) bool {
	if len(s.Queues) == 0 {
		// An initial stop or an occupied slot is not empty idle.
		if q.Killed || len(q.Rows) != 0 {
			return false
		}
		for _, lease := range s.Leases {
			if lease.Token != "" {
				return false
			}
		}
		return true
	}
	// Older deviations survive trim. Never fall back to one of them when
	// the latest snapshot has no digest, or a latest tie is ambiguous.
	latest := int64(-1)
	same := false
	for _, prev := range s.Queues {
		if prev.At > latest {
			latest, same = prev.At, prev.DecisionSHA256 == q.DecisionSHA256
		} else if prev.At == latest && prev.DecisionSHA256 != q.DecisionSHA256 {
			same = false
		}
	}
	return same
}

func Tick(x *book.Tx, l Limits, actual string) (book.Lease, error) {
	return tick(x, l, actual, "")
}

// TickProject may claim only the global winner, and only for this project.
func TickProject(x *book.Tx, l Limits, project string) (book.Lease, error) {
	if project == "" {
		return book.Lease{}, book.ErrDenied
	}
	return tick(x, l, "", project)
}

func tick(x *book.Tx, l Limits, actual, project string) (book.Lease, error) {
	q := book.Queue{ID: fmt.Sprint(x.At), Rows: Rank(x.State, l), At: x.At, Slots: l.Slots, Free: l.FreeMiB, SlotMiB: l.SlotMiB, Killed: l.Killed, Quota: l.Quota}
	valid := false
	for _, r := range q.Rows {
		if r.Blocked == "" {
			if q.Expected == "" {
				q.Expected = r.ID
			}
			if actual == r.ID {
				valid = true
			}
		}
	}
	if actual != "" && !valid {
		return book.Lease{}, book.ErrDenied
	}
	if project != "" && q.Expected != "" && x.Tasks[q.Expected].Project != project {
		// The ordered rows identify the foreign winner. Yielding is not a
		// local allocation or a queue deviation.
		q.Expected = ""
	}
	q.Chosen = cmp.Or(actual, q.Expected)
	var task book.Task
	var lease book.Lease
	after := x.State
	if q.Chosen != "" {
		if x.At > math.MaxInt64-LeaseDuration.Milliseconds() {
			return book.Lease{}, book.ErrDenied
		}
		task = x.Tasks[q.Chosen]
		lease = book.Lease{ID: task.ID, Token: rand.Text(), Branch: task.Branch, Project: task.Project, Until: x.At + LeaseDuration.Milliseconds()}
		// Include the pending grant without changing the patch's last fact.
		after.Leases = make(map[string]book.Lease, len(x.Leases)+1)
		maps.Copy(after.Leases, x.Leases)
		after.Leases[lease.ID] = lease
	}
	var err error
	q.DecisionSHA256, err = DecisionSHA256(after, q)
	if err != nil {
		return book.Lease{}, err
	}
	// A grant is a new audit fact even when a retry has the same decision.
	if q.Chosen == "" && unchangedDecision(x.State, q) {
		return book.Lease{}, nil
	}
	x.Put(q)
	if q.Chosen != "" {
		task.Status = "running"
		x.Put(task)
		x.Put(lease)
		g := &grant{lease: lease, at: time.Now()}
		g.timer = time.AfterFunc(LeaseDuration, func() { grants.CompareAndDelete(lease.Token, g) })
		grants.Store(lease.Token, g)
	}
	return lease, nil
}

// Renew is the non-extending check/release for a synchronous grant. Only
// the owning controller can extend a deadline, and only in memory.
func Renew(x *book.Tx, l book.Lease, finish bool) error {
	v := x.Leases[l.ID]
	if v.Token == "" || v.Token != l.Token || l.ID == "" || v.ID != l.ID || v.Project != l.Project ||
		v.Branch != l.Branch || v.Until != l.Until || v.Until <= x.At {
		return book.ErrDenied
	}
	if finish {
		v.Token = ""
		v.Until = 0
		x.Put(v)
	}
	return nil
}
