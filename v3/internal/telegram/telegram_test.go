package telegram

import (
	"context"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/demo"
	"encoding/hex"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestInit(t *testing.T) {
	token := "1:" + rand.Text()
	for _, user := range []string{`{"id":1}`, `{"id":1,"id":1}`, `{"id":2}`, `{"ID":1}`, `{"id":1,"Id":2}`} {
		sig := hex.EncodeToString(mac(string(mac("WebAppData", token)), "auth_date=100\nuser="+user))
		raw := url.Values{"user": {user}, "auth_date": {"100"}, "hash": {sig}}.Encode()
		if Init(raw, token, 1, 400) != (user == `{"id":1}`) {
			t.Fatal("binding")
		}
		for _, v := range []bool{Init(raw, token, 1, 401), Init(raw, token, 1, 99), Init(raw+"&auth_date=100", token, 1, 100), Init(raw, token+"x", 1, 100)} {
			if v {
				t.Fatal("forgery")
			}
		}
	}
}
func TestForum(t *testing.T) {
	b, e := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	if e = demo.Seed(b); e != nil {
		t.Fatal(e)
	}
	c := Bridge{Config: Config{Owner: 1, Chat: -1, Intake: 2, Cockpit: 3, Alerts: 4, NeedsYou: 5, Shipped: 6, Project: "agent-catalog"}, B: b, Transcribe: func(context.Context, string) (string, error) { return "speech", nil }}
	if e = b.Change(0, "preference", func(x *book.Tx) error {
		return x.Ask(x.Tasks["T13"], "timer", "Снизить приоритет до 4?", false)
	}); e != nil {
		t.Fatal(e)
	}
	posts, after, e := c.Posts(0)
	if e != nil {
		t.Fatal(e)
	}
	seen := map[int64]int{}
	var cb, irreversible string
	for _, p := range posts {
		seen[p.Topic]++
		switch p.Topic {
		case 5:
			if len(p.Buttons) == 2 {
				cb = p.Buttons[0].Data
			} else if len(p.Buttons) == 0 && strings.Contains(p.Text, dashboard) {
				irreversible = strings.TrimPrefix(p.Fact, "question:") + ":0"
			}
		case 6:
			if p.Fact != "proof:P1" || !strings.HasPrefix(p.Text, "[agent-catalog] 39acafe ·") || !strings.Contains(p.Text, "smoke пройден · квитанция P1") || len(p.Buttons) != 0 {
				t.Fatal("wrong shipment", p)
			}
		default:
			t.Fatal("unexpected topic", p)
		}
	}
	if len(seen) != 2 || seen[5] != 2 || seen[6] != 1 || cb == "" || irreversible == "" {
		t.Fatal(posts)
	}
	if more, _, err := c.Posts(after); err != nil || len(more) > 0 {
		t.Fatal("flood", more, err)
	}
	if tail, end, err := c.Posts(-1); err != nil || len(tail) != 0 || end != after {
		t.Fatal("startup replay", tail, err)
	}
	u := Update{ID: 1, Owner: 1, Chat: -1, Topic: 2, Text: "text"}
	for range 2 {
		if e = c.Receive(t.Context(), u); e != nil {
			t.Fatal(e)
		}
	}
	u.ID++
	u.Voice = "audio"
	if e = c.Receive(t.Context(), u); e != nil {
		t.Fatal(e)
	}
	for _, denied := range []Update{
		{ID: 3, Owner: 2, Chat: -1, Topic: 5, Callback: cb},
		{ID: 3, Owner: 1, Chat: -2, Topic: 5, Callback: cb},
		{ID: 3, Owner: 1, Chat: -1, Topic: 6, Callback: cb},
		{ID: 3, Owner: 1, Chat: -1, Topic: 5, Callback: irreversible},
		{ID: 3, Owner: 1, Chat: -1, Topic: 5, Callback: strings.Replace(cb, "39acafe", "49acafe", 1)},
	} {
		if c.Receive(t.Context(), denied) != book.ErrDenied {
			t.Fatal("unauthorized callback", denied)
		}
	}
	u = Update{ID: 3, Owner: 1, Chat: -1, Topic: 5, Callback: cb}
	if c.Receive(t.Context(), u) != nil || c.Receive(t.Context(), u) == nil {
		t.Fatal("replay")
	}
	s, _ := b.View(0)
	if len(s.Requests) != 5 || len(s.Decisions) != 2 || s.Requests["R5"].Project != c.Project || s.Requests["R5"].Raw != "speech" {
		t.Fatal("intake")
	}
	if s.Questions["Q1"].Status != "open" || s.Questions["Q2"].Status != "answered" || s.Tasks["T13"].Priority != 4 {
		t.Fatal("wrong callback effect")
	}
	if more, _, err := c.Posts(after); err != nil || len(more) != 0 {
		t.Fatal("intake or answer chatter", more, err)
	}
}
