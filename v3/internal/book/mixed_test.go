package book

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestMixedScrub(t *testing.T) {
	b, e := Open(filepath.Join(t.TempDir(), "private", "mix.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	for i := 1; i <= 390; i++ {
		if err := b.Change(int64(i), "sample", func(x *Tx) error {
			if i%30 == 0 {
				id := fmt.Sprint(i)
				x.Put(Task{ID: id, Status: "queued"})
			}
			x.Put(Sample{ID: "sample", At: x.At, Machine: "lab"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, cut := range []int64{0, 389, 180} {
		s, e := b.View(cut)
		if cut == 0 {
			cut = 390
		}
		if e != nil || len(s.Changes) != int(cut/30) {
			t.Fatal("missing changes")
		}
		wantMarks := 1 + len(s.Changes)
		if cut%30 != 0 {
			wantMarks++
		}
		if s.Seq != int(cut) || s.Last != cut || s.transient != (cut%30 != 0) || len(s.History) != wantMarks ||
			s.History[0].At != 1 || s.History[wantMarks-1].At != cut {
			t.Fatalf("incorrect scrubber at %d: %+v", cut, s.History)
		}
		marks := map[int64]bool{}
		for _, m := range s.History {
			marks[m.At] = true
		}
		for i := int64(30); i <= cut; i += 30 {
			if !marks[i] {
				t.Fatal("suppressed fact", i)
			}
			if s.Changes[i/30-1] != (Transition{fmt.Sprint(i), "queued", i}) {
				t.Fatal("wrong transition", i)
			}
		}
	}
}

func TestMixedReducerPrefixes(t *testing.T) {
	b, path := openTestBook(t)
	steps := []struct {
		at        int64
		kind      string
		facts     []any
		transient bool
		marks     []int64
	}{
		{1, "sample", []any{Sample{ID: "old", Machine: "a", At: 1}, Sample{ID: "solo", Machine: "b", At: 1}}, true, []int64{1}},
		{2, "dispatch", []any{Queue{ID: "idle", At: 2}}, true, []int64{1, 2}},
		{3, "dispatch", []any{
			Task{ID: "T", Status: "running"}, Lease{ID: "T", Run: "R", Until: 30003},
			Queue{ID: "grant", At: 3, Chosen: "T", Expected: "other"},
		}, false, []int64{1, 3}},
		{4, "heartbeat", []any{
			Signal{ID: "miss:T", Kind: "miss"}, Lease{ID: "T", Run: "R", Until: 30004}, Signal{ID: "pulse"},
		}, false, []int64{1, 3, 4}},
		{5, "heartbeat", []any{Lease{ID: "T", Run: "R", Until: 30005}}, true, []int64{1, 3, 4, 5}},
		{6, "cursor", []any{Signal{ID: "position"}}, true, []int64{1, 3, 4, 6}},
		{7, "delivery", []any{Signal{ID: "sent"}}, true, []int64{1, 3, 4, 7}},
		{8, "reconcile", []any{Run{ID: "R", End: 8}, Question{ID: "Q", Task: "T"}, Lease{ID: "T"}}, false, []int64{1, 3, 4, 8}},
		{9, "dispatch", []any{Queue{ID: "latest", At: 9}, Queue{ID: "tie", At: 9}}, true, []int64{1, 3, 4, 8, 9}},
		{600001, "sample", []any{Sample{ID: "fresh", Machine: "a", At: 600001}}, true, []int64{1, 3, 4, 8, 600001}},
		{600002, "finish", []any{Task{ID: "T", Status: "done"}}, false, []int64{1, 3, 4, 8, 600002}},
	}
	var prefixes []State
	for i, step := range steps {
		if err := b.Change(step.at, step.kind, func(x *Tx) error {
			for _, fact := range step.facts {
				x.Put(fact)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		s, err := b.View(0)
		var marks []int64
		for _, m := range s.History {
			marks = append(marks, m.At)
		}
		if err != nil || s.Seq != i+1 || s.Last != step.at || s.transient != step.transient || !slices.Equal(marks, step.marks) {
			t.Fatalf("prefix %d: transient=%t, marks=%v, err=%v", i+1, s.transient, marks, err)
		}
		prefixes = append(prefixes, s)
	}
	boundary, last := prefixes[len(prefixes)-2], prefixes[len(prefixes)-1]
	if len(boundary.Samples) != 3 || len(last.Samples) != 2 || last.Samples["solo"].At != 1 || last.Samples["fresh"].At != 600001 {
		t.Fatal("sample cutoff or last sample per machine lost")
	}
	if len(last.Queues) != 3 || last.Queues["grant"].Chosen != "T" || last.Queues["latest"].At != 9 || last.Queues["tie"].At != 9 {
		t.Fatal("queue trim lost a deviation or a latest tie")
	}
	if prefixes[4].Leases["T"].Until != 30005 || last.Leases["T"].Until != 0 || last.Runs["R"].End != 8 ||
		last.Questions["Q"].Task != "T" || last.Signals["miss:T"].Kind != "miss" || len(last.Signals) != 4 ||
		!slices.Equal(last.Changes, []Transition{{"T", "running", 3}, {"T", "done", 600002}}) {
		t.Fatal("mixed patch member lost")
	}
	cold, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	for _, want := range prefixes {
		if got, err := cold.View(want.Last); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("historical prefix %d differs from incremental projection: %v", want.Seq, err)
		}
	}
	if got, err := cold.View(0); err != nil || !reflect.DeepEqual(got, last) {
		t.Fatalf("cold projection differs from incremental projection: %v", err)
	}
}
