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
	posts, after, e := c.Posts(0)
	if e != nil {
		t.Fatal(e)
	}
	seen := map[int64]bool{}
	var cb string
	for _, p := range posts {
		seen[p.Topic] = true
		if p.Topic == 5 {
			cb = p.Buttons[0].Data
		}
		if p.Topic == 6 && (p.Fact != "proof:P1" || !strings.HasPrefix(p.Text, "[agent-catalog] ") || !strings.Contains(p.Text, "39acafe ·")) {
			t.Fatal("wrong shipment", p)
		}
	}
	if len(seen) != 4 || !seen[6] || cb == "" {
		t.Fatal(seen)
	}
	if posts, _, _ := c.Posts(after); len(posts) > 0 {
		t.Fatal("flood")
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
	u = Update{ID: 3, Owner: 1, Chat: -1, Topic: 5, Callback: cb}
	if c.Receive(t.Context(), u) != nil || c.Receive(t.Context(), u) == nil {
		t.Fatal("replay")
	}
	s, _ := b.View(0)
	if len(s.Requests) != 5 || len(s.Decisions) != 2 || s.Requests["R5"].Project != c.Project || s.Requests["R5"].Raw != "speech" {
		t.Fatal("intake")
	}
	u.Owner = 2
	if c.Receive(t.Context(), u) == nil {
		t.Fatal("owner")
	}
}
