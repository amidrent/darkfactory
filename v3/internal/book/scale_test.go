package book

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSampleTail(t *testing.T) {
	n := 800
	if os.Getenv("DF3_WEEK_TEST") == "1" {
		n = 120960
	}
	path := filepath.Join(t.TempDir(), "store", "week.db")
	b, e := Open(path)
	if e != nil {
		t.Fatal(e)
	}
	tx, e := b.db.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	// Build the bulk fixture like an offline import: reduce every original
	// payload, then publish the exact snapshot in the same transaction.
	var snapshot State
	previous := ""
	for i := 1; i <= n; i++ {
		at := int64(i * 5000)
		id := fmt.Sprint(i)
		m := Mark{At: at, ID: id, Kind: "sample"}
		p, err := json.Marshal(State{Samples: map[string]Sample{id: {ID: id, At: at, Machine: fmt.Sprint(i % 3), Online: true, Total: 1024, Free: 900}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := reduceEvent(&snapshot, i, m, "book.Sample", p, reduceReplay); err != nil {
			t.Fatal(err)
		}
		h := digest(i, m, "book.Sample", previous, p)
		if _, e = tx.Exec(`INSERT INTO book_events VALUES(?,?,?,?,?,?,?,?)`, i, at, "book.Sample", id, m.Kind, p, previous, h); e != nil {
			t.Fatal(e)
		}
		previous = h
	}
	if _, e = advanceProjection(tx, b.verified, snapshot, previous); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	b.Close()
	b, e = Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	for _, cut := range []int{0, n - 2, n / 2, 0} {
		s, e := b.View(int64(cut * 5000))
		if cut == 0 {
			cut = n
		}
		if e != nil || s.Seq != cut || s.Last != int64(cut*5000) || len(s.History) != 2 || len(s.Samples) > 121 {
			t.Fatal(e, s.Seq, len(s.History), len(s.Samples))
		}
	}
	if e = b.Change(0, "intake", func(x *Tx) error { x.Put(Request{ID: "R"}); return nil }); e != nil {
		t.Fatal(e)
	}
	s, e := b.View(0)
	if e != nil || s.Seq != n+1 || s.Requests["R"].ID != "R" {
		t.Fatal(e)
	}
}
