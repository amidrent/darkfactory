package telegram

import (
	"context"
	"df3/internal/book"
	"df3/internal/demo"
	"df3/internal/fault"
	"df3/internal/release"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func openBook(t *testing.T, path string) *book.Book {
	t.Helper()
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func testForum(t *testing.T) Bridge {
	t.Helper()
	// The polling fixture uses index for local intake only, without a commit link.
	cfg := Config{Owner: 2, Chat: -3, Intake: 4, NeedsYou: 5, Shipped: 6, Cockpit: 7, Alerts: 8, Project: "index", TopicProjects: map[int64]string{11: "beta"}}
	return Bridge{botID: "1", Config: cfg, B: openBook(t, filepath.Join(t.TempDir(), "private", "book.db"))}
}

func deliveryForum(t *testing.T) Bridge {
	t.Helper()
	c := testForum(t)
	c.Project = "agent-catalog"
	c.CommitBases = map[string]string{c.Project: "https://git.example.org/group/agent-catalog/commit/"}
	return c
}

func snapshot(t *testing.T, c Bridge) book.State {
	t.Helper()
	s, err := c.B.View(0)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func noSend(t *testing.T) transport {
	t.Helper()
	return func(_ context.Context, method string, _ any) (json.RawMessage, error) {
		t.Fatalf("unexpected outbound %s", method)
		return nil, book.ErrDenied
	}
}

func TestTopicAndLinkPolicy(t *testing.T) {
	c := deliveryForum(t)
	if !c.Valid() {
		t.Fatal("valid")
	}
	for _, topics := range [][2]int64{{6, 5}, {9, 6}, {5, 9}, {5, 5}} {
		bad := c
		bad.NeedsYou, bad.Shipped = topics[0], topics[1]
		if bad.Valid() || bad.poll(t.Context(), noSend(t)) != book.ErrDenied {
			t.Fatal("remapped allowlist", topics)
		}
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
	for _, bad := range []map[int64]string{{-1: "beta"}, {5: "beta"}, {6: "beta"}, {8: "beta"}, {9: "../other"}} {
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
	s := snapshot(t, c)
	if s.Requests["R1"].Project != "beta" || s.Words["W1"].Text != "Exact voice" {
		t.Fatal("voice route")
	}
}

func TestQuietPollAndPrivateConfirmation(t *testing.T) {
	c := deliveryForum(t)
	c.CockpitMessage = 42
	if err := demo.Seed(c.B); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	polls, sends, acks := 0, 0, 0
	call := func(_ context.Context, method string, data any) (json.RawMessage, error) {
		switch method {
		case "getUpdates":
			polls++
			switch polls {
			case 1:
				// Startup tails old facts; only this new owner question is live.
				err := c.B.Change(0, "question", func(x *book.Tx) error {
					task := x.Tasks["T13"]
					x.Put(book.Run{ID: "visual", Task: task.ID, SHA: task.SHA, Role: "check", End: x.At, Status: "ok", Error: "L3 · https://preview.example.org/review/mobile.png"})
					x.Put(book.Check{ID: "visual", Run: "visual", Path: "L3", SHA: task.SHA, Passed: 1})
					return x.Ask(task, "release_confirm", "Private release https://example.org/secret", false)
				})
				return json.RawMessage(`[]`), err
			case 2:
				cb := "Q2:" + snapshot(t, c).Questions["Q2"].SHA + ":0"
				return json.RawMessage(`[
					{"update_id":1,"callback_query":{"id":"other","from":{"id":3},"message":{"chat":{"id":-3},"message_thread_id":5},"data":"` + cb + `"}},
					{"update_id":2,"callback_query":{"id":"owner","from":{"id":2},"message":{"chat":{"id":-3},"message_thread_id":5},"data":"` + cb + `"}}
				]`), nil
			default:
				cancel()
				return json.RawMessage(`[]`), nil
			}
		case "sendMessage":
			sends++
			body := data.(map[string]any)
			text := body["text"].(string)
			if body["message_thread_id"] != int64(5) || body["chat_id"] != c.Chat || body["reply_markup"] != nil ||
				!strings.Contains(text, "Q2") || !strings.Contains(text, dashboard) || strings.Contains(text, "http") || strings.Contains(text, "Private") {
				t.Fatal(body)
			}
			return json.RawMessage(`{"message_id":23}`), nil
		case "answerCallbackQuery":
			acks++
			ack := data.(map[string]string)
			if ack["callback_query_id"] != "owner" || ack["text"] != dashboard {
				t.Fatal(ack)
			}
			return json.RawMessage(`true`), nil
		default:
			t.Fatal("retired method", method)
			return nil, book.ErrDenied
		}
	}
	if err := c.poll(ctx, call); err != nil || polls != 3 || sends != 1 || acks != 1 || snapshot(t, c).Questions["Q2"].Status != "open" {
		t.Fatal("unexpected poll effects", polls, sends, acks, err)
	}
}

func TestVerifiedOnceAndLegacyReceipt(t *testing.T) {
	c := deliveryForum(t)
	if err := demo.Seed(c.B); err != nil {
		t.Fatal(err)
	}
	posts, _, err := c.Posts(0)
	if err != nil || len(posts) != 2 {
		t.Fatal(posts, err)
	}
	var proof, question Post
	for _, p := range posts {
		if p.Topic == 6 {
			proof = p
		} else if p.Topic == 5 {
			question = p
		}
	}
	if proof.Text != "[agent-catalog] 39acafe · L2 принято · smoke пройден · квитанция P1" || question.Fact == "" {
		t.Fatal(posts)
	}
	s := snapshot(t, c)
	for _, topic := range []int64{c.Cockpit, c.Alerts, 5, 99} {
		bad := proof
		bad.Topic = topic
		if err := c.deliver(t.Context(), noSend(t), s, bad); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	send := func(ctx context.Context, method string, data any) (json.RawMessage, error) {
		calls++
		body := data.(map[string]any)
		if method != "sendMessage" || body["message_thread_id"] != int64(6) || body["text"] != proof.Text || body["reply_markup"] != nil {
			t.Fatal("trusted a cached payload", data)
		}
		// Another poller holding the very same stale snapshot loses the claim.
		if err := c.deliver(ctx, noSend(t), s, proof); err != nil {
			t.Fatal(err)
		}
		return json.RawMessage(`{"message_id":31,"message_thread_id":6,"chat":{"id":-3}}`), nil
	}
	forged := proof
	forged.Text, forged.Buttons = "https://example.org/private", []Button{{"untrusted", "data"}}
	if err := c.deliver(t.Context(), send, s, forged); err != nil || calls != 1 {
		t.Fatal(calls, err)
	}
	if sig := snapshot(t, c).Signals[c.receipt(proof)]; sig.Kind != "sent" || sig.Ref != "31" {
		t.Fatal("missing durable message ID", sig)
	}
	if err := c.B.Change(0, "delivery", func(x *book.Tx) error {
		x.Put(book.Signal{ID: c.receipt(question), Kind: "sent", At: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if more, _, err := c.Posts(0); err != nil || len(more) != 0 {
		t.Fatal("replayed existing receipts", more, err)
	}
	c.Cockpit = 9 // A retired route is not a new shipment destination.
	if err := c.deliver(t.Context(), noSend(t), s, proof); err != nil {
		t.Fatal(err)
	}
}

func TestUncertainSendRequiresReconciliation(t *testing.T) {
	for _, outcome := range []string{"timeout", "malformed", "wrong topic"} {
		t.Run(outcome, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "private", "book.db")
			c := Bridge{botID: "3", Config: Config{Owner: 1, Chat: -1, Intake: 2, NeedsYou: 5, Shipped: 6, Project: "beta"}, B: openBook(t, path)}
			if err := c.B.Change(1, "question", func(x *book.Tx) error {
				x.Put(book.Project{ID: c.Project})
				task := book.Task{ID: "T1", Project: c.Project, SHA: strings.Repeat("a", 40)}
				x.Put(task)
				return x.Ask(task, "auth", "Restore access?", false)
			}); err != nil {
				t.Fatal(err)
			}
			posts, _, err := c.Posts(0)
			if err != nil || len(posts) != 1 {
				t.Fatal(posts, err)
			}
			s, p := snapshot(t, c), posts[0]
			send := func(context.Context, string, any) (json.RawMessage, error) {
				switch outcome {
				case "timeout":
					return nil, context.DeadlineExceeded
				case "malformed":
					return json.RawMessage(`{"message_id":22,"message_id":23}`), nil
				default:
					return json.RawMessage(`{"message_id":22,"message_thread_id":6}`), nil
				}
			}
			var f *fault.Fault
			if err := c.deliver(t.Context(), send, s, p); !errors.As(err, &f) || f.Code != "TELEGRAM_RECONCILE" {
				t.Fatal(err)
			}
			c.B.Close()
			c.B = openBook(t, path)
			live := snapshot(t, c)
			claim := live.Signals[c.outbox(p)]
			if claim.Ref != p.pending() || !strings.HasPrefix(claim.Ref, "reconcile:5:") || live.Signals[c.receipt(p)].ID != "" {
				t.Fatal("unknown outcome treated as a receipt", claim)
			}
			if err := c.deliver(t.Context(), noSend(t), s, p); err != nil {
				t.Fatal(err)
			}
			if more, _, err := c.Posts(0); err != nil || len(more) != 0 {
				t.Fatal("uncertain replay", more, err)
			}
			original := message{ID: 22, Date: claim.At / 1000, Chat: identity{ID: c.Chat}, Topic: 5, From: identity{ID: 3, Bot: true}, Text: p.Text}
			reply := message{Chat: original.Chat, Topic: 5, From: identity{ID: c.Owner}, Reply: &original}
			forged := original
			forged.ID, forged.From.ID = 99, 4
			invalid := reply
			invalid.Reply = &forged
			if err := c.recoverReply(invalid); err != nil || snapshot(t, c).Signals[c.outbox(p)] != claim {
				t.Fatal("wrong sender settled the hold", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err = c.poll(ctx, func(_ context.Context, method string, _ any) (json.RawMessage, error) {
				if method != "getUpdates" {
					t.Fatal("reconciliation sent a message", method)
				}
				cancel()
				return json.Marshal([]event{{ID: 1, Message: reply}})
			})
			if err != nil || c.reconcile(p, claim, 0) != book.ErrDenied || snapshot(t, c).Signals[c.receipt(p)].Ref != "22" {
				t.Fatal("lost observed receipt", err)
			}
		})
	}
}

func TestRejectedSendRechecksQuestionAndProof(t *testing.T) {
	c := deliveryForum(t)
	if err := demo.Seed(c.B); err != nil {
		t.Fatal(err)
	}
	s := snapshot(t, c)
	posts, _, err := c.Posts(0)
	if err != nil || len(posts) != 2 {
		t.Fatal(posts, err)
	}
	rejected := fault.New("TELEGRAM_API", "rejected")
	for _, p := range posts {
		if err := c.deliver(t.Context(), func(context.Context, string, any) (json.RawMessage, error) {
			return nil, rejected
		}, s, p); err != rejected {
			t.Fatal(err)
		}
	}
	if retry, _, err := c.Posts(0); err != nil || len(retry) != 2 {
		t.Fatal("no retry after definite rejection", retry, err)
	}
	if err := c.B.Change(0, "answer", func(x *book.Tx) error {
		task := x.Tasks["T11"]
		task.Release, task.Verified = "unverified", ""
		x.Put(task)
		return x.Answer("Q1", x.Questions["Q1"].SHA, 0, "owner answered privately", false)
	}); err != nil {
		t.Fatal(err)
	}
	for _, p := range posts {
		if err := c.deliver(t.Context(), noSend(t), s, p); err != nil {
			t.Fatal(err)
		}
	}
	if more, _, err := c.Posts(0); err != nil || len(more) != 0 {
		t.Fatal("closed or revoked", more, err)
	}
}

func TestNewerVerifiedProofSupersedesQueuedCard(t *testing.T) {
	c := deliveryForum(t)
	if err := demo.Seed(c.B); err != nil {
		t.Fatal(err)
	}
	s := snapshot(t, c)
	old := c.shipment(s, s.Proofs["P1"])
	if old.Topic != 6 {
		t.Fatal("missing original shipment")
	}
	if err := c.B.Change(0, "release", func(x *book.Tx) error {
		p := x.Proofs["P1"]
		task := x.Tasks[p.Task]
		task.ID, task.SHA = "T99", strings.Repeat("c", 40)
		x.Put(task)
		for _, id := range []*string{&p.Worker, &p.L1, &p.L2} {
			r := x.Runs[*id]
			r.ID, r.Task, r.SHA = "next-"+r.ID, task.ID, task.SHA
			x.Put(r)
			if r.Role == "check" {
				f := x.Checks[*id]
				f.ID, f.Run, f.SHA = r.ID, r.ID, task.SHA
				x.Put(f)
			}
			*id = r.ID
		}
		p.ID, p.At, p.Task, p.Base, p.Main = "", 0, task.ID, p.SHA, p.SHA
		p.SHA, p.Hygiene, p.Merge, p.Push, p.CI, p.Deploy, p.Smoke = task.SHA, task.SHA, task.SHA, task.SHA, task.SHA, task.SHA, task.SHA
		return release.Record(x, p)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.deliver(t.Context(), noSend(t), s, old); err != nil {
		t.Fatal(err)
	}
	if posts, _, err := c.Posts(s.Last); err != nil || len(posts) != 1 || posts[0].Topic != 6 || !strings.Contains(posts[0].Text, "ccccccc ·") {
		t.Fatal(posts, err)
	}
}

func TestOwnerFindingsOnlyWhileUnresolved(t *testing.T) {
	c := testForum(t)
	if err := c.B.Change(1, "enroll", func(x *book.Tx) error {
		x.Put(book.Project{ID: c.Project})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const marker = "User decision needed"
	if err := c.B.Change(2, "review", func(x *book.Tx) error {
		_, err := x.RecordSpecReview(book.SpecReview{Project: c.Project, CaseID: "case", SpecPath: "spec.md", Round: 1, Status: "block", Findings: []book.SpecFinding{
			{ID: "internal", Status: "open", ResolutionMarker: "Verify fact"},
			{ID: "old", Status: "fixed", ResolutionMarker: marker},
			{ID: "private", Status: "still_open", ResolutionMarker: marker, EvidenceRef: "https://example.org/private"},
		}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	posts, _, err := c.Posts(0)
	if err != nil || len(posts) != 1 || posts[0].Topic != 5 || posts[0].Fact != "finding:SR1:3" ||
		len(posts[0].Buttons) > 0 || strings.Contains(posts[0].Text, "private") || !strings.Contains(posts[0].Text, dashboard) {
		t.Fatal(posts, err)
	}
	s := snapshot(t, c)
	if err := c.B.Change(3, "decision", func(x *book.Tx) error {
		_, err := x.RecordOwnerDecision(book.Decision{Project: c.Project, Kind: "spec_finding", CaseID: "case", Ref: "private", AuthSource: "api_tailscale", Reason: "resolved", Outcome: "approved"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.deliver(t.Context(), noSend(t), s, posts[0]); err != nil {
		t.Fatal(err)
	}
	if err := c.B.Change(4, "review", func(x *book.Tx) error {
		if err := x.RevokeOwnerDecision("D1", "superseded"); err != nil {
			return err
		}
		_, err := x.RecordSpecReview(book.SpecReview{Project: c.Project, CaseID: "case", SpecPath: "spec.md", PreviousID: "SR1", Round: 2, Status: "pass"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if more, _, err := c.Posts(0); err != nil || len(more) != 0 {
		t.Fatal("superseded finding", more, err)
	}
}

func TestLocalProofRecoveryAndRoutineEventsSilent(t *testing.T) {
	c := deliveryForum(t)
	c.Projects = []string{"atlas"} // demo includes a real failed deploy with a recovery child.
	if err := demo.Seed(c.B); err != nil {
		t.Fatal(err)
	}
	posts, after, err := c.Posts(0)
	if err != nil || len(posts) != 2 {
		t.Fatal(posts, err)
	}
	if err := c.B.Change(0, "dispatch", func(x *book.Tx) error {
		local := x.Proofs["P1"]
		local.ID, local.At = "P3", x.At
		local.Merge, local.Push, local.CI, local.Deploy, local.Smoke = "", "", "", "", ""
		if !release.Green(x.State, local) || release.Verified(x.State, local) {
			return book.ErrDenied
		}
		x.Put(local)
		parent := book.Task{ID: "T99", Project: c.Project, Role: "release", SHA: strings.Repeat("b", 40), Status: "failed"}
		x.Put(parent)
		x.Put(book.Proof{ID: "P4", Task: parent.ID, SHA: parent.SHA, Merge: parent.SHA, Failed: book.ReleaseSmoke, At: x.At})
		x.Put(book.Task{ID: "T100", Project: c.Project, Parent: parent.ID, Role: "recovery", Status: "queued"})
		for _, status := range []string{"timeout", "fail", "rate_limited"} {
			x.Put(book.Run{ID: status, Task: parent.ID, End: x.At, Status: status, Limit: status == "rate_limited"})
		}
		for _, kind := range []string{"probe_change", "intake_error", "pulse", "digest"} {
			x.Put(book.Signal{ID: kind + ":" + c.Project, Kind: kind, Ref: "QUOTA_UNAVAILABLE", At: x.At})
		}
		x.Put(book.Queue{ID: "stop", At: x.At, Killed: true})
		if err := x.Ask(x.Tasks["T13"], "heartbeat", "routine", false); err != nil {
			return err
		}
		return x.Ask(parent, "red_stop", "RELEASE_FAILED", false)
	}); err != nil {
		t.Fatal(err)
	}
	if more, end, err := c.Posts(after); err != nil || end <= after || len(more) != 0 {
		t.Fatal("routine chatter", more, err)
	}
}
