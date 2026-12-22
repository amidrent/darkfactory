package telegram

import (
	"context"
	"df3/internal/book"
	"df3/internal/demo"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func testForum(t *testing.T) Bridge {
	t.Helper()
	b, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	// The polling fixture uses index for local intake only, without a commit link.
	cfg := Config{Owner: 2, Chat: -3, Intake: 4, NeedsYou: 5, Cockpit: 6, Shipped: 7, Alerts: 8, Project: "index", TopicProjects: map[int64]string{11: "beta"}}
	return Bridge{botID: "1", Config: cfg, B: b}
}

func deliveryForum(t *testing.T) Bridge {
	t.Helper()
	c := testForum(t)
	c.Project = "agent-catalog"
	c.CommitBases = map[string]string{c.Project: "https://git.example.org/group/agent-catalog/commit/"}
	return c
}

func TestPanelRestart(t *testing.T) {
	c := deliveryForum(t)
	if err := c.B.Change(1, "enroll", func(x *book.Tx) error {
		x.Put(book.Project{ID: c.Project})
		x.Put(book.Project{ID: "beta"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var calls []string
	send := func(_ context.Context, m string, data any) (json.RawMessage, error) {
		calls = append(calls, m)
		payload := data.(map[string]any)
		if payload["chat_id"] != c.Chat {
			t.Fatal("chat")
		}
		switch m {
		case "sendMessage":
			if payload["message_thread_id"] != c.Cockpit || !strings.Contains(payload["text"].(string), "[beta]") || !strings.Contains(payload["text"].(string), "[agent-catalog]") {
				t.Fatal("expected one combined panel")
			}
			return json.RawMessage(`{"message_id":23}`), nil
		case "pinChatMessage":
			if payload["message_id"] != int64(23) || payload["disable_notification"] != true {
				t.Fatal("pin target")
			}
			if len(calls) == 2 {
				return nil, errors.New("pin unavailable")
			}
		case "editMessageText":
			if payload["message_id"] != int64(23) || payload["message_thread_id"] != nil {
				t.Fatal("wrong edit")
			}
		default:
			t.Fatal("unexpected request")
		}
		return json.RawMessage("true"), nil
	}
	run := func() error {
		s, err := c.B.View(0)
		if err != nil {
			t.Fatal(err)
		}
		return c.deliver(t.Context(), send, s, c.cockpit(s))
	}
	if run() == nil {
		t.Fatal("first pin must fail")
	}
	for range 2 {
		if err := run(); err != nil {
			t.Fatal("restart could not recover pin", err)
		}
	}
	u := Update{ID: 1, Chat: c.Chat, Owner: c.Owner, Topic: 11, Text: "Work on beta"}
	if err := c.Receive(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := run(); err != nil {
			t.Fatal("edit", err)
		}
	}
	s, err := c.B.View(0)
	if err != nil || s.Requests["R1"].Project != "beta" || s.Words["W1"].Text != u.Text {
		t.Fatal("lost words")
	}
	if err = c.B.Change(0, "closed", func(x *book.Tx) error { r := x.Requests["R1"]; r.Status = "done"; x.Put(r); return nil }); err != nil || run() != nil {
		t.Fatal("return to original status")
	}
	if want := []string{"sendMessage", "pinChatMessage", "pinChatMessage", "editMessageText", "editMessageText"}; !slices.Equal(calls, want) {
		t.Fatal(calls)
	}
}

func TestTopicAndLinkPolicy(t *testing.T) {
	c := deliveryForum(t)
	if !c.Valid() {
		t.Fatal("valid")
	}
	for _, project := range []string{"demo", "lab", "index", "personal-intel", "optimization", "moml-course", "unlisted"} {
		bad := c
		bad.Project = project
		bad.CommitBases = map[string]string{project: c.CommitBases[c.Project]}
		if bad.Valid() {
			t.Fatalf("commit link for %q", project)
		}
	}
	for _, base := range []string{"http://host/path", "https://user@host/path", "https://host/../path", "https://host/path?auth=abc", "https://host/path#fragment"} {
		bad := c
		bad.CommitBases = map[string]string{c.Project: base}
		if bad.Valid() {
			t.Fatal("unsafe link")
		}
	}
	for _, bad := range []map[int64]string{{-1: "beta"}, {5: "beta"}, {8: "beta"}, {9: "../other"}} {
		v := c
		v.TopicProjects = bad
		if v.Valid() {
			t.Fatal("overlap")
		}
	}
	if err := c.B.Change(1, "enroll", func(x *book.Tx) error {
		for _, id := range []string{c.Project, "beta"} {
			x.Put(book.Project{ID: id})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []Update{
		{Chat: c.Chat, Owner: c.Owner, ID: 1, Topic: 11, Text: "[agent-catalog] change route"},
		{Chat: c.Chat, Owner: 3, ID: 1, Topic: 11, Text: "forged"},
		{Chat: c.Chat, Owner: c.Owner, ID: 1, Topic: 12, Text: "unknown"},
	} {
		if c.Receive(t.Context(), u) == nil {
			t.Fatal("accepted invalid routing")
		}
	}
	c.Transcribe = func(context.Context, string) (string, error) { return "Exact voice", nil }
	if err := c.Receive(t.Context(), Update{Chat: c.Chat, Owner: c.Owner, ID: 2, Topic: 11, Voice: "test"}); err != nil {
		t.Fatal(err)
	}
	s, _ := c.B.View(0)
	if s.Requests["R1"].Project != "beta" || s.Words["W1"].Text != "Exact voice" {
		t.Fatal("voice route")
	}
}

func TestShippedAndPreviews(t *testing.T) {
	c := deliveryForum(t)
	if err := demo.Seed(c.B); err != nil {
		t.Fatal(err)
	}
	posts, after, err := c.Posts(0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range posts {
		if p.Topic != c.Shipped {
			continue
		}
		found = true
		for _, part := range []string{"[agent-catalog]", "39acafe ·", "L2", "smoke", "https://git.example.org/group/agent-catalog/commit/39acafe"} {
			if !strings.Contains(p.Text, part) {
				t.Fatalf("missing %s", part)
			}
		}
	}
	if !found {
		t.Fatal("missing shipping card")
	}
	sha := strings.Repeat("b", 40)
	err = c.B.Change(0, "result", func(x *book.Tx) error {
		task := book.Task{ID: "T99", Project: "beta", SHA: sha, Status: "queued"}
		x.Put(task)
		x.Put(book.Run{ID: "visual", Task: task.ID, SHA: sha, Role: "check", End: x.At, Status: "ok", Error: "L3 · https://preview.example.org/review/mobile.png"})
		x.Put(book.Check{ID: "visual", Run: "visual", Path: "L3", SHA: sha, Passed: 1})
		x.Put(book.Run{ID: "failed", Task: task.ID, Role: "check", Status: "fail", End: x.At, Error: "L1_EXIT · exit 2 failed boundary"})
		x.Put(book.Proof{ID: "local", Task: task.ID, SHA: sha, At: x.At})
		return x.Ask(task, "red_stop", "RELEASE_CI · Проверить результат?", false)
	})
	if err != nil {
		t.Fatal(err)
	}
	posts, _, err = c.Posts(after)
	if err != nil {
		t.Fatal(err)
	}
	var q, alert bool
	for _, p := range posts {
		if p.Fact == "proof:local" {
			t.Fatal("unpublished acceptance was called a release error")
		}
		if p.Topic == c.NeedsYou && strings.Contains(p.Text, "/mobile.png") && strings.Contains(p.Text, "RELEASE_CI") {
			q = true
		}
		if p.Topic == c.Alerts && strings.Contains(p.Text, "L1_EXIT") {
			alert = true
		}
	}
	if !q || !alert {
		t.Fatal("missing stage or evidence")
	}
	state, _ := c.B.View(0)
	if preview(state, "T99", strings.Repeat("c", 40)) != "" {
		t.Fatal("cross-SHA preview")
	}
}
