package telegram

import (
	"df3/internal/book"
	"df3/internal/demo"
	"path/filepath"
	"strings"
	"testing"
)

func TestPortfolio(t *testing.T) {
	b, e := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	if e = demo.Seed(b); e != nil {
		t.Fatal(e)
	}
	c := Bridge{Config: Config{Owner: 1, Chat: -1, Intake: 2, Cockpit: 3, Alerts: 4, NeedsYou: 5, Shipped: 6, Project: "alpha", Projects: []string{"beta", "agent-catalog"}}, B: b}
	if e = b.Change(0, "seed", func(x *book.Tx) error {
		for _, id := range []string{"alpha", "beta", "other"} {
			x.Put(book.Project{ID: id})
			t := book.Task{ID: id, Project: id, Status: "queued", SHA: strings.Repeat("a", 40)}
			x.Put(t)
			kind, text := "red_stop", "Остановить?"
			if id == "beta" {
				kind, text = "timer", "Снизить приоритет до 4?"
			}
			if err := x.Ask(t, kind, text, false); err != nil {
				return err
			}
		}
		for _, id := range []string{"a", "b"} {
			x.Put(book.Run{ID: id, Task: "beta", End: x.At, Status: "fail"})
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	u := Update{ID: 1, Chat: -1, Owner: 1, Topic: 2}
	for _, text := range []string{"[other] denied", "[beta] [alpha] invalid", "[alpha]", "[beta]no-space", " [unknown"} {
		u.Text = text
		if c.Receive(t.Context(), u) == nil {
			t.Fatal(text)
		}
	}
	u.Text = "[beta] exact\nwords"
	if e = c.Receive(t.Context(), u); e != nil {
		t.Fatal(e)
	}
	u.Text = "conflict"
	if c.Receive(t.Context(), u) == nil {
		t.Fatal("update replay")
	}
	u.ID++
	if e = c.Receive(t.Context(), u); e != nil {
		t.Fatal(e)
	}
	s, _ := b.View(0)
	if s.Words["W4"].Text != "[beta] exact\nwords" || s.Requests["R4"].Project != "beta" || s.Requests["R5"].Project != "alpha" {
		t.Fatal("routing")
	}
	posts, after, e := c.Posts(0)
	if e != nil {
		t.Fatal(e)
	}
	seen := map[int64]int{}
	var callback, stop string
	for _, p := range posts {
		seen[p.Topic]++
		switch {
		case p.Topic == 5 && strings.HasPrefix(p.Text, "[beta] ") && len(p.Buttons) == 2:
			callback = p.Buttons[0].Data
		case p.Topic == 5 && strings.HasPrefix(p.Text, "[alpha] ") && len(p.Buttons) == 0 && strings.Contains(p.Text, dashboard):
			stop = strings.TrimPrefix(p.Fact, "question:") + ":0"
		case p.Topic == 5 && strings.HasPrefix(p.Text, "[agent-catalog] Q1 "):
		case p.Topic == 6 && p.Fact == "proof:P1" && strings.HasPrefix(p.Text, "[agent-catalog] 39acafe ·"):
		default:
			t.Fatal("out-of-scope project, topic or card", p)
		}
	}
	if len(seen) != 2 || seen[5] != 3 || seen[6] != 1 || callback == "" || stop == "" {
		t.Fatal(posts)
	}
	if more, _, err := c.Posts(after); err != nil || len(more) != 0 {
		t.Fatal("flood", more, err)
	}
	u.ID++
	u.Topic = 5
	u.Callback = stop
	if c.Receive(t.Context(), u) != book.ErrDenied {
		t.Fatal("red stop bypassed private confirmation")
	}
	u.Callback = callback
	denied := c
	denied.Projects = nil
	if denied.Receive(t.Context(), u) == nil || c.Receive(t.Context(), u) != nil {
		t.Fatal("unauthorized answer")
	}
	denied.Chat--
	if c.cursor() == denied.cursor() {
		t.Fatal("chat drift")
	}
}
