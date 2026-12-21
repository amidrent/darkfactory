package engine

import (
	"df3/internal/book"
	"df3/internal/scheduler"
	"fmt"
	"path/filepath"
	"testing"
)

func dispatchState(t *testing.T, b *book.Book) book.State {
	t.Helper()
	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func dispatchDecision(t *testing.T, s book.State) book.Queue {
	t.Helper()
	q := s.Queues[fmt.Sprint(s.Last)]
	if got, err := scheduler.DecisionSHA256(s, q); err != nil || got != q.DecisionSHA256 {
		t.Fatalf("dispatch at %d: recomputed digest %q, stored %q: %v", s.Last, got, q.DecisionSHA256, err)
	}
	return q
}

func TestDispatchForeignWinner(t *testing.T) {
	root, base, b := setupProfileEnv(t, false)
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "peer", Slots: 1})
		for i, id := range []string{"first", "second", "local"} {
			project := "peer"
			if id == "local" {
				project = "demo"
			}
			x.Put(book.Task{ID: id, Branch: id, Project: project, Status: "queued", Priority: i + 3})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	other, err := book.OpenExisting(filepath.Join(root, "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	a := makeProfileEngine(root, base, b, &profileHarness{}, false)
	c := makeProfileEngine(root, base, other, &profileHarness{}, false)
	a.Limits.Slots, c.Limits.Slots = 1, 1
	c.Limits.Quota[key(agentB)] = 25
	yield := func(winner string, writes int) {
		t.Helper()
		before := dispatchState(t, b)
		// Separate connections must compare against the preceding commit,
		// not independent views taken before entering the writer transaction.
		start := make(chan struct{})
		results := make(chan error, 2)
		for i, e := range []*Engine{&a, &c} {
			go func() {
				<-start
				results <- e.dispatch(10+i, func(book.Lease) { t.Error("claimed while yielding") })
			}()
		}
		close(start)
		for range 2 {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
		s := dispatchState(t, b)
		q := dispatchDecision(t, s)
		if s.Seq != before.Seq+writes || len(s.Leases) != 0 || q.Chosen != "" || q.Expected != "" ||
			len(q.Rows) != 3 || q.Rows[0].ID != winner || q.Rows[0].Blocked != "" {
			t.Fatalf("yield to %s: wrote %d events, queue=%+v", winner, s.Seq-before.Seq, q)
		}
	}
	yield("first", 1)
	yield("first", 0)
	promote := func(id string, priority int) {
		t.Helper()
		if err := b.Change(0, "priority", func(x *book.Tx) error {
			task := x.Tasks[id]
			task.Priority = priority
			x.Put(task)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	promote("second", 2)
	yield("second", 1)
	promote("local", 1)
	before := dispatchState(t, b)
	var grant book.Lease
	if err := a.dispatch(10, func(l book.Lease) { grant = l }); err != nil {
		t.Fatal(err)
	}
	s := dispatchState(t, other)
	q := dispatchDecision(t, s)
	if s.Seq != before.Seq+1 || grant.ID != "local" || grant.Token == "" || s.Leases[grant.ID].Token != grant.Token ||
		s.Tasks[grant.ID].Status != "running" || q.Expected != grant.ID || q.Chosen != grant.ID {
		t.Fatalf("local winner not granted exactly once: seq=%d queue=%+v", s.Seq, q)
	}
}
