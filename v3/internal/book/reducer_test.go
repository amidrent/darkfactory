package book

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func allFacts() State {
	s, sr := panelFixture()
	auto := int64(30)
	s.Requests = map[string]Request{"R": {ID: "R", Project: "df"}}
	s.Tasks = map[string]Task{
		"T2":  {ID: "T2", Status: "queued", Deps: []string{"T1"}, AllowedPaths: []string{"a.go"}},
		"T10": {ID: "T10", Status: "running"},
	}
	s.Words = map[string]Word{"W": {ID: "W", Text: "a < b"}}
	s.Questions = map[string]Question{"Q": {ID: "Q", Auto: &auto, Options: []Option{{Text: "wait"}}}}
	s.Decisions = map[string]Decision{"D": {ID: "D", Actor: "owner"}}
	s.Checks = map[string]Check{"C": {ID: "C", Run: "r1"}}
	s.Samples = map[string]Sample{"S": {ID: "S", At: 2, Machine: "lab", Runs: map[string]Usage{"r1": {MiB: 7}}}}
	s.Queues = map[string]Queue{"K": {
		ID: "K", At: 2, Quota: map[string]int{"seat": 42}, DecisionSHA256: strings.Repeat("ab", 32),
		Rows: []Candidate{{ID: "T2", Needs: []string{"T1"}}},
	}}
	s.Leases = map[string]Lease{"T10": {ID: "T10", Until: 30002, Runs: []string{"r1", "r2"}}}
	s.Proofs = map[string]Proof{"P": {ID: "P", Task: "T10"}}
	id := DecisionConsumedSignalID("D")
	s.Signals = map[string]Signal{id: {ID: id, Kind: SignalDecisionConsumed, Ref: "plan", At: 2}}
	s.SpecReviews = map[string]SpecReview{sr.ID: sr}
	return s
}

func mutateFacts(s State) {
	s.Tasks["T2"].Deps[0] = "changed"
	s.Tasks["T2"].AllowedPaths[0] = "changed"
	s.Questions["Q"].Options[0].Text = "changed"
	*s.Questions["Q"].Auto = -1
	s.Samples["S"].Runs["r1"] = Usage{}
	s.Queues["K"].Quota["seat"] = 0
	s.Queues["K"].Rows[0].ID = "changed"
	s.Queues["K"].Rows[0].Needs[0] = "changed"
	s.Leases["T10"].Runs[0] = "changed"
	sr := s.SpecReviews["SR1"]
	sr.AuthorFamilies[0] = "changed"
	sr.Members[0].Status = "changed"
	sr.Findings[0].ID = "changed"
	sr.Findings[0].FoundBy[0] = "changed"
	sr.Findings[0].RunIDs[0] = "changed"
	// Exercise top-level map ownership even for value-only facts.
	v := reflect.ValueOf(s)
	for i := range v.NumField() {
		if f := v.Field(i); f.Kind() == reflect.Map {
			f.Clear()
		}
	}
}

func TestReducerAllFactsAndDetachedReaders(t *testing.T) {
	patch := allFacts()
	payload, err := marshalPatch(patch)
	legacy, legacyErr := json.Marshal(patch)
	if err != nil || legacyErr != nil || !bytes.Equal(payload, legacy) {
		t.Fatalf("wire format changed: %v / %v", err, legacyErr)
	}
	var applied State
	if err := applyPatch(&applied, patch); err != nil || !reflect.DeepEqual(applied, patch) {
		t.Fatalf("map application lost a fact: %v", err)
	}
	mutateFacts(applied)
	if again, err := marshalPatch(patch); err != nil || !bytes.Equal(again, payload) {
		t.Fatal("applied facts alias the input patch")
	}
	m := Mark{At: 2, Kind: "heartbeat", ID: "S"}
	want := patch
	want.Seq, want.Last, want.History = 1, m.At, []Mark{m}
	want.Changes = []Transition{{"T10", "running", 2}, {"T2", "queued", 2}}
	for _, mode := range []reductionMode{reduceWrite, reduceReplay} {
		var got State
		if err := reduceEvent(&got, 1, m, "book.Sample", payload, mode); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("write=%t did not preserve the complete transaction: %v", mode, err)
		}
	}

	b, _ := openTestBook(t)
	if err := b.Change(m.At, m.Kind, func(x *Tx) error {
		x.Put(patch.Projects["df"])
		x.Put(patch.Requests["R"])
		x.Put(patch.Tasks["T2"])
		x.Put(patch.Tasks["T10"])
		x.Put(patch.Words["W"])
		x.Put(patch.Questions["Q"])
		x.Put(patch.Decisions["D"])
		x.Put(patch.Signals[DecisionConsumedSignalID("D")])
		x.Put(patch.Runs["r1"])
		x.Put(patch.Runs["r2"])
		x.Put(patch.SpecReviews["SR1"])
		x.Put(patch.Checks["C"])
		x.Put(patch.Proofs["P"])
		x.Put(patch.Leases["T10"])
		x.Put(patch.Queues["K"])
		x.Put(patch.Samples["S"])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			got, err := b.View(0)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("incomplete or aliased view: %v", err)
				return
			}
			got.Changes[0].Status = "changed"
			got.History[0].Kind = "changed"
			mutateFacts(got)
		})
	}
	wg.Wait()
	for _, cut := range []int64{0, m.At} {
		if got, err := b.View(cut); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("view(%d) changed after reader mutation: %v", cut, err)
		}
	}
}

func TestReducerUsesOnlySerializedFacts(t *testing.T) {
	b, path := openTestBook(t)
	if err := b.Change(10, "seed", func(x *Tx) error {
		x.Put(Task{ID: "T", Status: "queued", Deps: []string{}, AllowedPaths: []string{}})
		x.Put(Queue{ID: "old", At: 10})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := b.db.QueryRow(`SELECT payload_json FROM book_events WHERE seq=1`).Scan(&raw); err != nil || bytes.Contains(raw, []byte("DecisionSHA256")) {
		t.Fatalf("legacy queue format changed: %v", err)
	}
	if err := b.Change(1, "dispatch", func(x *Tx) error {
		x.Put(Task{ID: "z", Status: "queued"})
		x.Put(Task{ID: "z", Status: "running"})
		x.Put(Task{ID: "a", Status: "queued"})
		x.Put(x.Tasks["T"]) // No additional transition for the same status.
		x.At, x.Seq, x.Last = 99, 99, 99
		x.Changes[0].Status, x.History[0].Kind = "fake", "fake"
		x.Tasks["ghost"] = Task{ID: "ghost"}
		delete(x.Tasks, "T")
		delete(x.Queues, "old")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(20, "empty", func(x *Tx) error { clear(x.Tasks); return nil }); err != nil {
		t.Fatal(err)
	}
	want := State{
		Seq: 2, Last: 11, History: []Mark{{10, "seed", "old"}, {11, "dispatch", "T"}},
		Changes: []Transition{{"T", "queued", 10}, {"a", "queued", 11}, {"z", "running", 11}},
		Tasks: map[string]Task{
			"T": {ID: "T", Status: "queued", Deps: []string{}}, // AllowedPaths omitted on the wire.
			"a": {ID: "a", Status: "queued"}, "z": {ID: "z", Status: "running"},
		},
		Queues: map[string]Queue{"old": {ID: "old", At: 10}},
	}
	cold, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	for _, reader := range []*Book{b, cold} {
		for _, cut := range []int64{0, want.Last} {
			if got, err := reader.View(cut); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("view(%d) is not the serialized projection: %+v, %v", cut, got, err)
			}
		}
	}
}

func TestReducerRejectsUnsupportedPatches(t *testing.T) {
	for name, payload := range map[string]string{
		"null":          `null`,
		"no facts":      `{"Tasks":{}}`,
		"mismatched ID": `{"Tasks":{"T":{"ID":"X"}}}`,
		"null fact":     `{"Tasks":{"T":null}}`,
		"null map":      `{"Leases":null}`,
		"projection":    `{"History":[]}`,
		"derived":       `{"Changes":{}}`,
		"sequence":      `{"Seq":1}`,
		"unknown map":   `{"Tasks":{"T":{"ID":"T"}},"Future":{"f":{"ID":"f"}}}`,
		"unknown field": `{"Tasks":{"T":{"ID":"T","Future":true}}}`,
		"nested":        `{"Queues":{"K":{"ID":"K","Rows":[{"Future":true}]}}}`,
		"map alias":     `{"Tasks":{"T":{"ID":"T"}},"tasks":{"X":{"ID":"X"}}}`,
		"key alias":     `{"Tasks":{"T":{"ID":"T"},"\u0054":{"ID":"T"}}}`,
		"field alias":   `{"Tasks":{"T":{"ID":"T","id":"X"}}}`,
		"delimiter":     `{"T-asks":{"T":{"ID":"T"}}}`,
		"trailing":      `{"Tasks":{"T":{"ID":"T"}}} {}`,
		"bad digest":    `{"Queues":{"K":{"ID":"K","DecisionSHA256":"bad"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var s State
			if err := reduceEvent(&s, 1, Mark{At: 1}, "book.Task", []byte(payload), reduceReplay); err == nil {
				t.Fatal("accepted a lossy patch")
			}
		})
	}
	// Struct field aliases are legacy-compatible; fact IDs remain case-sensitive.
	var s State
	p := []byte(`{"tasks":{"t":{"id":"t","status":"new"},"T":{"ID":"T","Status":"done"}}}`)
	if err := reduceEvent(&s, 1, Mark{At: 1}, "book.Task", p, reduceReplay); err != nil ||
		!reflect.DeepEqual(s.Changes, []Transition{{"T", "done", 1}, {"t", "new", 1}}) {
		t.Fatalf("legacy map order: %v, %v", s.Changes, err)
	}
	for _, pos := range []struct {
		seq int
		at  int64
	}{{1, 2}, {3, 2}, {2, 1}, {2, 0}} {
		if err := reduceEvent(&s, pos.seq, Mark{At: pos.at}, "book.Task", p, reduceReplay); err == nil {
			t.Fatalf("accepted discontinuity: %+v", pos)
		}
	}
}

func TestReducerRejectsEntireInvalidTail(t *testing.T) {
	start := func(t *testing.T) (*Book, State) {
		t.Helper()
		b, _ := openTestBook(t)
		if err := b.Change(1, "start", func(x *Tx) error { x.Put(Task{ID: "T", Status: "queued"}); return nil }); err != nil {
			t.Fatal(err)
		}
		before, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		return b, before
	}
	t.Run("valid tail", func(t *testing.T) {
		b, before := start(t)
		if err := b.Change(2, "finish", func(x *Tx) error { x.Put(Task{ID: "T", Status: "done"}); return nil }); err != nil {
			t.Fatal(err)
		}
		if got, err := b.View(1); err != nil || !reflect.DeepEqual(got, before) {
			t.Fatalf("valid second event changed earlier prefix: %v", err)
		}
	})
	for name, payload := range map[string]string{
		"unknown":         `{"Tasks":{"T":{"ID":"T","Status":"done"}},"Future":{"F":{}}}`,
		"late validation": `{"Tasks":{"T":{"ID":"T","Status":"done"}},"Signals":{"decision_consumed:D":{"ID":"decision_consumed:D","Kind":"decision_consumed","Ref":"plan"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := start(t)
			if err := appendRawEvent(t, b, "book.Task", "T", "heartbeat", []byte(payload)); err == nil {
				t.Fatal("full replay accepted invalid tail")
			}
			for _, cut := range []int64{0, 2, 0} {
				if got, err := b.View(cut); err == nil || !reflect.DeepEqual(got, State{}) {
					t.Fatalf("view(%d) exposed a partial transaction: %v", cut, err)
				}
			}
			if _, err := b.EventsSince(0, 0, 1); err == nil {
				t.Fatal("notification index accepted invalid tail")
			}
			if err := b.Change(3, "after", func(*Tx) error { t.Fatal("callback saw a corrupt prefix"); return nil }); err == nil {
				t.Fatal("writer accepted invalid tail")
			}
			if got, err := b.View(1); err == nil || !reflect.DeepEqual(got, State{}) {
				t.Fatalf("historical view exposed a prefix despite corrupt tail: %v", err)
			}
		})
	}
}

func TestReducerWriteFencesAndRollback(t *testing.T) {
	b, _ := openTestBook(t)
	if err := b.Change(1, "seed", func(x *Tx) error {
		x.Put(Word{ID: "W"})
		x.Put(Proof{ID: "P"})
		x.Put(Check{ID: "C"})
		x.Put(Run{ID: "R", End: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(2, "unknown", func(x *Tx) error { x.Put(struct{}{}); return nil }); !errors.Is(err, ErrDenied) {
		t.Fatalf("unsupported fact treated as an empty patch: %v", err)
	}
	for _, fact := range []any{
		struct{}{}, Word{ID: "W"}, Proof{ID: "P"}, Check{ID: "C"}, Run{ID: "R"},
		Queue{ID: "K", DecisionSHA256: strings.Repeat("A", 64)},
	} {
		err := b.Change(2, "rewrite", func(x *Tx) error {
			x.State = State{}
			x.Put(Task{ID: "ghost", Status: "done"})
			x.Put(fact)
			return nil
		})
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("accepted invalid %T: %v", fact, err)
		}
	}
	if err := b.Change(2, "lossy", func(x *Tx) error { x.Put(Task{ID: "\xff"}); return nil }); err == nil {
		t.Fatal("silently replaced invalid UTF-8 in a fact ID")
	}
	// Reject an insert-suppressing trigger before it can hide a write.
	if _, err := b.db.Exec(`CREATE TRIGGER skip BEFORE INSERT ON book_events BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(2, "skip", func(*Tx) error { t.Fatal("callback ran with altered schema"); return nil }); !errors.Is(err, errBookSchema) {
		t.Fatalf("expected schema rejection: %v", err)
	}
	if _, err := b.db.Exec(`DROP TRIGGER skip`); err != nil {
		t.Fatal(err)
	}
	if got, err := b.View(0); err != nil || !reflect.DeepEqual(got, before) {
		t.Fatalf("rejected state escaped: %v", err)
	}
	if n, err := b.Count(); err != nil || n != 1 {
		t.Fatalf("rejected state committed: %d, %v", n, err)
	}
}
