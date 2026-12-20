package workitems

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	fleet = `projects:
  - project: darkfactory
    enabled: true
  - project: personal-intel
`
	uuidKey = "00000000-0000-4000-8000-000000000001"
	settled = `{"worker_id":"w1","task_outcome":"settled_ok","process_liveness":"exited_confirmed"}`
	prURL   = "https://github.com/example/project/pull/7"
)

type fixture struct {
	Config
	t   *testing.T
	now time.Time
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newHub(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, now: time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)}
	f.Config = Config{
		Hostname: "cloud-hub", HomeDir: t.TempDir(),
		Now: func() time.Time { return f.now },
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			t.Errorf("unexpected external command: %s %q", name, args)
			return nil, errors.New("unexpected command")
		},
	}
	must(t, os.MkdirAll(filepath.Dir(f.fleetPath()), 0700))
	must(t, os.WriteFile(f.fleetPath(), []byte(fleet), 0600))
	return f
}

func (f *fixture) fleetPath() string { return filepath.Join(f.HomeDir, ".config/df3/fleet-prod.yaml") }
func (f *fixture) stateDir() string  { return filepath.Join(f.HomeDir, ".local/state/darkfactory") }

func decode[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return v
}

func (f *fixture) ok(r Request) []byte {
	f.t.Helper()
	raw, err := f.Execute(f.t.Context(), r)
	if err != nil {
		f.t.Fatalf("%+v: %v", r, err)
	}
	return raw
}

func checkError(t *testing.T, err error, exit int, code string) []byte {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %d/%s, got success", exit, code)
	}
	raw, got := ErrorJSON(err)
	body := decode[struct {
		Error struct {
			Code     string `json:"code"`
			Message  string `json:"message"`
			ExitCode int    `json:"exit_code"`
		} `json:"error"`
	}](t, raw).Error
	if got != exit || body.ExitCode != exit || body.Code != code || body.Message == "" {
		t.Fatalf("expected %d/%s, got %d %s (%v)", exit, code, got, raw, err)
	}
	return raw
}

func (f *fixture) fail(r Request, exit int, code string) []byte {
	f.t.Helper()
	_, err := f.Execute(f.t.Context(), r)
	return checkError(f.t, err, exit, code)
}

func addRequest() Request {
	return Request{Command: "add", Project: "personal-intel", Title: "Review report", DoneMeans: "Report approved"}
}

func (f *fixture) add() Item {
	f.t.Helper()
	i := decode[Item](f.t, f.ok(addRequest()))
	if i.ID < 1 || i.Version != 1 || i.Status != "open" || i.CreatedUTC != f.now.Format(time.RFC3339Nano) {
		f.t.Fatalf("new item: %+v", i)
	}
	return i
}

func (f *fixture) show(id int64) Detail {
	f.t.Helper()
	return decode[Detail](f.t, f.ok(Request{Command: "show", ID: id}))
}

func (f *fixture) unchanged(before Detail) {
	f.t.Helper()
	if after := f.show(before.ID); !reflect.DeepEqual(before, after) {
		f.t.Fatalf("item, links or events changed: before=%+v after=%+v", before, after)
	}
}

func (f *fixture) wantList(r Request, ids ...int64) {
	f.t.Helper()
	items := decode[[]Item](f.t, f.ok(r))
	var got []int64
	for _, i := range items {
		got = append(got, i.ID)
	}
	if items == nil || !slices.Equal(got, ids) {
		f.t.Fatalf("%+v: want IDs %v, got %+v", r, ids, items)
	}
}

func atVersion(i Item, r Request) Request {
	r.ID, r.ExpectedVersion = i.ID, i.Version
	return r
}

func (f *fixture) checkChange(before Item, reply []byte) Item {
	f.t.Helper()
	got := decode[Item](f.t, reply)
	if got.ID != before.ID || got.Version != before.Version+1 || got.UpdatedUTC != f.now.Format(time.RFC3339Nano) {
		f.t.Fatalf("expected one version bump at %v: before=%+v after=%+v", f.now, before, got)
	}
	return got
}

func (f *fixture) change(i Item, r Request) Item {
	f.t.Helper()
	return f.checkChange(i, f.ok(atVersion(i, r)))
}

func setTo(status string) Request {
	return Request{Command: "set", Status: status, Note: "status update"}
}

func linkTo(kind, ref string) Request { return Request{Command: "link", Kind: kind, Ref: ref} }

func wantText(t *testing.T, field string, got *string, want string) {
	t.Helper()
	if got == nil {
		if want != "" {
			t.Fatalf("%s is null, want %q", field, want)
		}
	} else if want == "" || *got != want {
		t.Fatalf("%s = %q, want %q (empty means null)", field, *got, want)
	}
}

func TestActiveTransitions(t *testing.T) {
	active := []string{"open", "in_progress", "waiting", "needs_you"}
	for _, from := range active {
		t.Run(from, func(t *testing.T) {
			h := newHub(t)
			for _, to := range append(active, "cancelled", "done") {
				i := h.change(h.add(), setTo(from))
				if i.Status != from {
					t.Fatalf("wanted %s, got %s", from, i.Status)
				}
				r := setTo(to)
				if to == "done" {
					h.fail(atVersion(i, r), 2, "invalid_argument")
					r = Request{Command: "done"}
				}
				got := h.change(i, r)
				if got.Status != to || (got.ClosedUTC != nil) != (to == "done" || to == "cancelled") {
					t.Fatalf("%s -> %s: %+v", from, to, got)
				}
				if to != "waiting" {
					wantNoWaiting(t, got)
				}
			}
		})
	}
}

func TestInvalidActiveMutations(t *testing.T) {
	h := newHub(t)
	i := h.add()
	before := h.show(i.ID)
	for _, r := range []Request{
		{Command: "ack-checkback"}, {Command: "reopen", Reason: "not closed"},
		{Command: "set", Status: "waiting", Note: " "}, setTo("other"),
		linkTo("unknown", "x"), linkTo("bb_thread", "thr_X"), linkTo("owner_interaction", "pint_1"),
		linkTo("pr_url", "http://github.com/example/project/pull/7"), linkTo("artifact_path", "file\x00"),
		linkTo("df3_task", " T1"), linkTo("handoff_id", strings.Repeat("x", 513)),
	} {
		h.fail(atVersion(i, r), 2, "invalid_argument")
	}
	h.unchanged(before)
}

func TestTerminalCommentAndExplicitReopen(t *testing.T) {
	for _, status := range []string{"done", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			h := newHub(t)
			closeItem := setTo(status)
			if status == "done" {
				closeItem = Request{Command: "done", Force: true, Reason: "status update"}
			}
			i := h.change(h.add(), closeItem)
			before := h.show(i.ID)
			wantText(t, "closed_utc", i.ClosedUTC, h.now.Format(time.RFC3339))
			wantText(t, "close_reason", i.CloseReason, "status update")
			for _, r := range []Request{setTo("open"), linkTo("df3_task", "T7"), {Command: "ack-checkback"}, {Command: "done"}} {
				h.fail(atVersion(i, r), 2, "item_terminal")
			}
			h.fail(atVersion(i, Request{Command: "reopen", Reason: " "}), 2, "invalid_argument")
			h.unchanged(before)
			h.now = h.now.Add(time.Hour)
			h.ok(Request{Command: "comment", ID: i.ID, Text: "post-closure note"})
			d := h.show(i.ID)
			if !reflect.DeepEqual(d.Item, i) || len(d.Events) != 3 || d.Events[2].EventKind != "comment" {
				t.Fatalf("comment must only append an audit event: %+v", d)
			}
			h.change(i, Request{Command: "reopen", Reason: "new evidence"})
			d = h.show(i.ID)
			if d.Status != "in_progress" || d.Version != i.Version+1 || d.ClosedUTC != nil || d.CloseReason != nil {
				t.Fatalf("reopen: %+v", d.Item)
			}
			if len(d.Events) != 4 || d.Events[3].EventKind != "reopen" || decode[Request](t, d.Events[3].PayloadJSON).Reason != "new evidence" {
				t.Fatalf("missing reopen audit: %+v", d.Events)
			}
		})
	}
}

// Each contender opens its own SQLite connection to the same hub. Neither
// request has a replay key: one must commit and the other must conflict.
func (f *fixture) contend(i Item, r Request) Item {
	f.t.Helper()
	type result struct {
		reply []byte
		err   error
	}
	start, results := make(chan struct{}), make(chan result, 2)
	ctx := f.t.Context()
	for range 2 {
		go func() {
			<-start
			reply, err := f.Execute(ctx, r)
			results <- result{reply, err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil {
		f.t.Fatalf("neither %s committed: %v, %v", r.Command, a.err, b.err)
	}
	checkError(f.t, b.err, 4, "version_conflict")
	return f.checkChange(i, a.reply)
}

func TestAtomicGuardedMutations(t *testing.T) {
	h := newHub(t)
	i := h.change(h.add(), setTo("in_progress"))
	for _, op := range []Request{
		setTo("waiting"), linkTo("df3_task", "T7"), {Command: "ack-checkback"},
		{Command: "done"}, {Command: "reopen", Reason: "more work"},
	} {
		h.now = h.now.Add(time.Hour)
		before := h.show(i.ID)
		r := atVersion(i, op)
		r.ExpectedVersion = 0
		h.fail(r, 2, "invalid_argument")
		r.ExpectedVersion = i.Version - 1
		h.fail(r, 4, "version_conflict")
		h.unchanged(before)
		i = h.contend(i, atVersion(i, op))
		d := h.show(i.ID)
		if !reflect.DeepEqual(d.Item, i) || len(d.Events) != len(before.Events)+1 ||
			d.Events[len(d.Events)-1].EventKind != strings.ReplaceAll(op.Command, "-", "_") {
			t.Fatalf("%s did not commit exactly one change and event: %+v", op.Command, d)
		}
	}
}

func TestLinkCommitsWhileDoneProbes(t *testing.T) {
	h := newHub(t)
	i := h.change(h.add(), linkTo("hc_worker", "w1"))
	done := atVersion(i, Request{Command: "done"})
	probing, resume := make(chan struct{}), make(chan struct{})
	closer := h.Config
	closer.Run = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		close(probing) // done has read its snapshot but must not hold a write lock
		select {
		case <-resume:
			return []byte(settled), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := closer.Execute(ctx, done)
		result <- err
	}()
	select {
	case <-probing:
	case err := <-result:
		t.Fatalf("done returned without probing: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	link := atVersion(i, linkTo("owner_interaction", "thr_1:pint_2"))
	reply, err := h.Execute(ctx, link)
	close(resume)
	doneErr := <-result
	must(t, err)
	i = h.checkChange(i, reply)
	checkError(t, doneErr, 4, "version_conflict")
	d := h.show(i.ID)
	if d.Version != i.Version || d.Status != "open" || len(d.Links) != 2 || len(d.Events) != 3 {
		t.Fatalf("expected only link to commit: %+v", d)
	}
	var checkedNewLink bool
	h.Run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "bb" {
			checkedNewLink = true
			return []byte(`[{"interaction_id":"pint_2","status":"open"}]`), nil
		}
		return []byte(settled), nil
	}
	h.fail(atVersion(i, done), 4, "closure_blocked")
	if !checkedNewLink {
		t.Fatal("refreshed done skipped the new blocker")
	}
	h.unchanged(d)
}

func wantNoWaiting(t *testing.T, i Item) {
	t.Helper()
	if i.WaitingNote != nil || i.WaitingSinceUTC != nil || i.WaitingWakeRef != nil || i.WaitingCheckbackAckedUTC != nil {
		t.Fatalf("stale waiting fields: %+v", i)
	}
}

func TestWaitingEpisodesAndStaleAck(t *testing.T) {
	h := newHub(t)
	start := h.now
	i := h.change(h.add(), setTo("waiting"))
	wake := "checkback:" + start.Add(72*time.Hour).Format(time.RFC3339)
	wantText(t, "since", i.WaitingSinceUTC, start.Format(time.RFC3339))
	wantText(t, "wake", i.WaitingWakeRef, wake)
	wantText(t, "ack", i.WaitingCheckbackAckedUTC, "")
	due := Request{Command: "list", DueWaiting: true}
	h.now = start.Add(73 * time.Hour)
	h.wantList(due, i.ID)
	ack := atVersion(i, Request{Command: "ack-checkback"})
	i = h.change(i, ack)
	acked := h.now.Format(time.RFC3339)
	checkEpisode := func(item Item) {
		t.Helper()
		wantText(t, "since", item.WaitingSinceUTC, start.Format(time.RFC3339))
		wantText(t, "wake", item.WaitingWakeRef, wake)
		wantText(t, "ack", item.WaitingCheckbackAckedUTC, acked)
		h.wantList(due)
	}
	checkEpisode(i)
	h.now = h.now.Add(time.Hour)
	h.ok(Request{Command: "comment", ID: i.ID, Text: "still waiting"})
	checkEpisode(h.show(i.ID).Item)
	i = h.change(i, linkTo("handoff_id", "handoff-1"))
	checkEpisode(i)
	r := Request{Command: "set", Status: "waiting", Note: "revised note"}
	i = h.change(i, r)
	wantText(t, "note", i.WaitingNote, r.Note)
	checkEpisode(i)
	wake = "timer:" + start.Format(time.RFC3339)
	r.WakeRef = wake
	i = h.change(i, r)
	checkEpisode(i)
	i = h.change(i, setTo("needs_you"))
	wantNoWaiting(t, i)
	h.now = h.now.Add(time.Hour)
	i = h.change(i, setTo("waiting"))
	wantText(t, "since", i.WaitingSinceUTC, h.now.Format(time.RFC3339))
	wantText(t, "wake", i.WaitingWakeRef, "checkback:"+h.now.Add(72*time.Hour).Format(time.RFC3339))
	wantText(t, "ack", i.WaitingCheckbackAckedUTC, "")
	before := h.show(i.ID)
	h.fail(ack, 4, "version_conflict")
	h.unchanged(before)
	h.wantList(due)
	h.now = h.now.Add(72 * time.Hour)
	h.wantList(due, i.ID)
}

func TestDueWaitingDeadlines(t *testing.T) {
	for _, tc := range []struct {
		ref   string
		delay time.Duration
	}{
		{"checkback:2030-05-02T12:00:00Z", 24 * time.Hour},
		{"checkback:20300505T120000Z", 96 * time.Hour},
		{"timer:2030-05-05T12:00:00Z", 96 * time.Hour},
		{"timer:20300502T120000Z", 24 * time.Hour},
		{"timer:2030-05-02T12:00:00.125Z", 24*time.Hour + 125*time.Millisecond},
		{"handoff:later", 72 * time.Hour}, {"pr:20300502T120000Z", 72 * time.Hour},
		{"timer:not-a-time", 72 * time.Hour}, {"checkback:2030-05-02T12:00:00+02:00", 72 * time.Hour},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			h := newHub(t)
			r := setTo("waiting")
			r.WakeRef = tc.ref
			i := h.change(h.add(), r)
			deadline := h.now.Add(tc.delay)
			due := Request{Command: "list", DueWaiting: true}
			h.now = deadline.Add(-time.Second)
			h.wantList(due)
			if deadline.Nanosecond() != 0 {
				h.now = deadline.Add(-time.Nanosecond)
				h.wantList(due)
			}
			h.now = deadline
			h.wantList(due, i.ID)
			h.change(i, Request{Command: "ack-checkback"})
			h.wantList(due)
		})
	}
}

func TestNightWatchdogLists(t *testing.T) {
	h := newHub(t)
	open := h.add()
	progress := h.change(h.add(), setTo("in_progress"))
	owner := h.change(h.add(), setTo("needs_you"))
	waiting := h.change(h.add(), setTo("waiting"))
	h.change(h.add(), setTo("cancelled"))
	h.change(h.add(), Request{Command: "done"})
	h.now = h.now.Add(72 * time.Hour)
	future := h.change(h.add(), setTo("waiting"))
	// list --status open,in_progress,needs_you,waiting --json includes acknowledged items.
	active := Request{Command: "list", Status: "open,in_progress,needs_you,waiting"}
	// list --due-waiting --json excludes future and acknowledged reminders.
	due := Request{Command: "list", DueWaiting: true}
	h.wantList(active, open.ID, progress.ID, owner.ID, waiting.ID, future.ID)
	h.wantList(due, waiting.ID)
	h.change(waiting, Request{Command: "ack-checkback"})
	h.wantList(active, open.ID, progress.ID, owner.ID, waiting.ID, future.ID)
	h.wantList(due)
	h.now = h.now.Add(72 * time.Hour)
	h.wantList(due, future.ID)
}

func TestWorkerIDAndCircuitKeyAlphabet(t *testing.T) {
	for _, tc := range []struct {
		id string
		ok bool
	}{
		{"1", true}, {"W1_a-b", true}, {strings.Repeat("w", 120), true},
		{strings.Repeat("w", 121), false}, {"build.1", false}, {"", false},
		{"_build", false}, {"-build", false}, {"a:b", false}, {"build 1", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			h := newHub(t)
			i := h.add()
			link := atVersion(i, linkTo("hc_worker", tc.id))
			comment := Request{Command: "comment", ID: i.ID, Text: "audit", IdempotencyKey: "circuit:" + tc.id}
			if !tc.ok {
				before := h.show(i.ID)
				h.fail(link, 2, "invalid_argument")
				h.fail(comment, 2, "invalid_argument")
				h.unchanged(before)
				return
			}
			h.change(i, link)
			h.ok(comment)
			d := h.show(i.ID)
			if len(d.Links) != 1 || d.Links[0].Ref != tc.id || len(d.Events) != 3 {
				t.Fatalf("worker ID did not round trip: %+v", d)
			}
		})
	}
}

func TestCommittedKeyReplayAndConflicts(t *testing.T) {
	for _, key := range []string{uuidKey, "circuit:w1"} {
		t.Run(key, func(t *testing.T) {
			h := newHub(t)
			add := addRequest()
			add.IdempotencyKey = key
			original := h.ok(add)
			i := decode[Item](t, original)
			h.now = h.now.Add(time.Hour)
			h.change(i, setTo("in_progress")) // A replay must not reconstruct the current row.
			before := h.show(i.ID)
			if replay := h.ok(add); !bytes.Equal(replay, original) {
				t.Fatalf("replayed %s, want original %s", replay, original)
			}
			changed := add
			changed.Title = "another report"
			h.fail(changed, 4, "idempotency_conflict")
			h.fail(Request{Command: "comment", ID: i.ID, Text: "another command", IdempotencyKey: key}, 4, "idempotency_conflict")
			h.wantList(Request{Command: "list"}, i.ID)
			h.unchanged(before)
		})
	}
}

func TestCircuitEscalationRefreshAndRetry(t *testing.T) {
	h := newHub(t)
	i := h.add()
	first := h.show(i.ID)
	h.change(i, linkTo("hc_worker", "w1"))
	escalate := atVersion(first.Item, Request{Command: "set", Status: "needs_you", Note: "circuit_broken: w1", IdempotencyKey: "circuit:w1"})
	h.fail(escalate, 4, "version_conflict")
	fresh := h.show(i.ID)
	if fresh.Version != 2 || fresh.Status != "open" || len(fresh.Events) != 2 {
		t.Fatalf("stale escalation mutated the item: %+v", fresh)
	}
	escalate.ExpectedVersion = fresh.Version
	committed := h.ok(escalate)
	if !bytes.Equal(committed, h.ok(escalate)) {
		t.Fatal("escalation replay changed the response")
	}
	d := h.show(i.ID)
	if d.Status != "needs_you" || d.Version != 3 || len(d.Events) != 3 || decode[Request](t, d.Events[2].PayloadJSON).Note != escalate.Note {
		t.Fatalf("expected a single escalation: %+v", d)
	}
}

func newWorker(t *testing.T) *fixture {
	t.Helper()
	w := newHub(t) // Valid local fleet so an erroneous local fallback is observable.
	w.Hostname = "cloud-worker"
	t.Cleanup(func() {
		if _, err := os.Lstat(filepath.Join(w.HomeDir, ".local")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("worker local state should not exist: %v", err)
		}
	})
	return w
}

func TestRemoteMutationsRequireValidKeyBeforeSSH(t *testing.T) {
	w := newWorker(t) // Its default runner fails the test on any dispatch.
	for _, r := range []Request{
		addRequest(), {Command: "comment", ID: 1, Text: "note"},
		{Command: "link", ID: 1, ExpectedVersion: 1, Kind: "hc_worker", Ref: "w1"},
		{Command: "set", ID: 1, ExpectedVersion: 1, Status: "open"},
		{Command: "ack-checkback", ID: 1, ExpectedVersion: 1},
		{Command: "reopen", ID: 1, ExpectedVersion: 1, Reason: "review"},
		{Command: "done", ID: 1, ExpectedVersion: 1},
	} {
		for _, key := range []string{"", "short", "circuit:build.1", "circuit:" + strings.Repeat("x", 121)} {
			r.IdempotencyKey = key
			w.fail(r, 2, "invalid_argument")
		}
	}
}

func TestRemoteLostReplyRetriesOneCommittedAdd(t *testing.T) {
	h, w := newHub(t), newWorker(t)
	r := addRequest()
	r.Title, r.IdempotencyKey = "Owner's report", uuidKey
	want := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "cloud-hub",
		`~/.local/bin/df-items --json 'add' '--project' 'personal-intel' '--title' 'Owner'"'"'s report' '--done-means' 'Report approved' '--idempotency-key' '` + uuidKey + `'`}
	var lost []byte
	w.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name != "ssh" || !slices.Equal(args, want) {
			t.Fatalf("unexpected SSH request: %s %q", name, args)
		}
		out, err := h.Execute(ctx, r)
		must(t, err)
		if lost == nil {
			lost = out
			return nil, errors.New("lost connection after commit")
		}
		return out, nil
	}
	w.fail(r, 3, "hub_unreachable")
	h.now = h.now.Add(time.Hour)
	if retry := w.ok(r); !bytes.Equal(retry, lost) {
		t.Fatalf("retry %s differs from lost response %s", retry, lost)
	}
	h.wantList(Request{Command: "list"}, 1)
	d := h.show(1)
	if d.Title != r.Title || d.Version != 1 || len(d.Events) != 1 || d.Events[0].EventKind != "add" {
		t.Fatalf("wanted one add and event: %+v", d)
	}
}

func TestRemotePostConnectDeadline(t *testing.T) {
	w := newWorker(t)
	w.SSHTimeout = 25 * time.Millisecond
	var stalled bool
	w.Run = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > w.SSHTimeout {
			t.Fatal("SSH execution lacks the configured deadline")
		}
		<-ctx.Done()
		stalled = errors.Is(ctx.Err(), context.DeadlineExceeded)
		return []byte(`[]`), nil // Even a late well-formed reply must not be trusted.
	}
	w.fail(Request{Command: "list"}, 3, "hub_unreachable")
	if !stalled {
		t.Fatal("SSH runner was not cancelled by deadline")
	}
}

func TestRemoteErrorPreservedVerbatim(t *testing.T) {
	w := newWorker(t)
	wire := []byte(`{ "error": {"exit_code":4,"code":"version_conflict","message":"refresh"}, "extra":true }`)
	w.Run = func(context.Context, string, ...string) ([]byte, error) {
		return wire, errors.New("remote command failed")
	}
	r := Request{Command: "done", ID: 1, ExpectedVersion: 2, IdempotencyKey: uuidKey}
	if out := w.fail(r, 4, "version_conflict"); !bytes.Equal(out, wire) {
		t.Fatalf("changed remote error: %s", out)
	}
}

type probeCase struct {
	name, output string
	err          error
	allow        bool
}

func testClosure(t *testing.T, link Request, command []string, cases []probeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHub(t)
			i := h.change(h.add(), link)
			before := h.show(i.ID)
			calls := 0
			h.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
				calls++
				if got := append([]string{name}, args...); !slices.Equal(got, command) {
					t.Fatalf("probe %q, want %q", got, command)
				}
				return []byte(tc.output), tc.err
			}
			done := atVersion(i, Request{Command: "done"})
			if tc.allow {
				h.change(i, done)
				d := h.show(i.ID)
				if d.Status != "done" || d.Version != i.Version+1 || d.ClosedUTC == nil || len(d.Events) != 3 {
					t.Fatalf("expected successful closure: %+v", d)
				}
			} else {
				code := "closure_blocked"
				if link.Kind == "pr_url" {
					code = "unverifiable_pr"
				}
				h.fail(done, 4, code)
				h.unchanged(before)
			}
			if calls != 1 {
				t.Fatalf("got %d probes, want one", calls)
			}
		})
	}
}

func TestWorkerClosure(t *testing.T) {
	worker := func(id, outcome, liveness string) string {
		return fmt.Sprintf(`{"worker_id":%q,"task_outcome":%q,"process_liveness":%q}`, id, outcome, liveness)
	}
	command := []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "cloud-worker", "~/.local/bin/hc-space worker status 'w1' --json"}
	testClosure(t, linkTo("hc_worker", "w1"), command, []probeCase{
		{"settled_ok", settled, nil, true},
		{"settled_failed", worker("w1", "settled_failed", "exited_confirmed"), nil, true},
		{"abandoned", worker("w1", "abandoned", "exited_confirmed"), nil, true},
		{"missing_id", `{"task_outcome":"settled_ok","process_liveness":"exited_confirmed"}`, nil, false},
		{"wrong_id", worker("w2", "settled_ok", "exited_confirmed"), nil, false},
		{"wrong_case", worker("W1", "settled_ok", "exited_confirmed"), nil, false},
		{"launching", worker("w1", "launching", "exited_confirmed"), nil, false},
		{"running", worker("w1", "running", "exited_confirmed"), nil, false},
		{"infra_live", worker("w1", "infra_failed", "live"), nil, false},
		{"infra_unverifiable", worker("w1", "infra_failed", "unverifiable"), nil, false},
		{"infra_exited", worker("w1", "infra_failed", "exited_confirmed"), nil, false},
		{"live", worker("w1", "settled_ok", "live"), nil, false},
		{"unverifiable", worker("w1", "settled_ok", "unverifiable"), nil, false},
		{"absent", `null`, nil, false}, {"malformed", settled + "!", nil, false},
		{"ssh_error", settled, errors.New("ssh failed"), false},
	})
}

func TestOwnerInteractionClosure(t *testing.T) {
	const resolved = `[{"interaction_id":"pint_2","status":"resolved"}]`
	command := []string{"bb", "thread", "interactions", "list", "thr_1", "--json"}
	testClosure(t, linkTo("owner_interaction", "thr_1:pint_2"), command, []probeCase{
		{"resolved", resolved, nil, true},
		{"answered", `{"thread_id":"thr_1","interactions":[{"interaction_id":"pint_2","status":"answered"}]}`, nil, true},
		{"dismissed", `[{"interaction_id":"pint_2","status":"dismissed"}]`, nil, true},
		{"open", `[{"interaction_id":"pint_2","status":"open"}]`, nil, false},
		{"missing", `[{"interaction_id":"pint_3","status":"resolved"}]`, nil, false},
		{"wrong_thread", `{"thread_id":"thr_3","interactions":` + resolved + `}`, nil, false},
		{"ambiguous", `[{"interaction_id":"pint_2","status":"resolved"},{"interaction_id":"pint_2","status":"open"}]`, nil, false},
		{"malformed", `[`, nil, false}, {"bb_error", resolved, errors.New("bb failed"), false},
	})
}

func TestPullRequestClosure(t *testing.T) {
	const merged = `{"state":"MERGED"}`
	command := []string{"gh", "pr", "view", prURL, "--json", "state"}
	testClosure(t, linkTo("pr_url", prURL), command, []probeCase{
		{"merged", merged, nil, true}, {"closed", `{"state":"CLOSED"}`, nil, true},
		{"open", `{"state":"OPEN"}`, nil, false}, {"missing_state", `{}`, nil, false},
		{"missing_gh", "", exec.ErrNotFound, false}, {"malformed", `{`, nil, false},
		{"gh_error", merged, errors.New("not authenticated"), false},
	})
}

func TestDoneChecksEveryBlockerButDoesNotReprobeOnReplay(t *testing.T) {
	h := newHub(t)
	i := h.change(h.add(), linkTo("hc_worker", "w1"))
	i = h.change(i, linkTo("owner_interaction", "thr_1:pint_2"))
	i = h.change(i, linkTo("pr_url", prURL))
	done := atVersion(i, Request{Command: "done", IdempotencyKey: uuidKey})
	replies := map[string]string{
		"ssh": `{"worker_id":"w1","task_outcome":"running","process_liveness":"live"}`,
		"bb":  `[{"interaction_id":"pint_2","status":"resolved"}]`,
		"gh":  `{"state":"MERGED"}`,
	}
	var probes []string
	h.Run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		probes = append(probes, name)
		return []byte(replies[name]), nil
	}
	checkProbes := func() {
		t.Helper()
		slices.Sort(probes)
		if !slices.Equal(probes, []string{"bb", "gh", "ssh"}) {
			t.Fatalf("expected every blocker to be checked once, got %v", probes)
		}
		probes = nil
	}
	before := h.show(i.ID)
	h.fail(done, 4, "closure_blocked")
	checkProbes()
	h.unchanged(before)
	replies["ssh"] = settled
	committed := h.ok(done)
	checkProbes()
	after := h.show(i.ID)
	if after.Status != "done" || after.Version != i.Version+1 || len(after.Events) != len(before.Events)+1 {
		t.Fatalf("unexpected closure after worker settled: %+v", after)
	}
	if replay := h.ok(done); !bytes.Equal(replay, committed) || len(probes) != 0 {
		t.Fatalf("expected stored reply without probes, got %s with %v", replay, probes)
	}
	h.unchanged(after)
}

func TestForcedClosureAuditsOnlyBlockers(t *testing.T) {
	h := newHub(t)
	i := h.add()
	for _, link := range []Request{linkTo("bb_thread", "thr_1"), linkTo("df3_task", "T1"), linkTo("artifact_path", "a/b"), linkTo("handoff_id", "handoff-1")} {
		i = h.change(i, link)
	}
	i = h.change(i, Request{Command: "done"}) // Informational links never trigger probes.
	i = h.change(i, Request{Command: "reopen", Reason: "check dependencies"})
	for _, link := range []Request{linkTo("hc_worker", "w1"), linkTo("owner_interaction", "thr_1:pint_2"), linkTo("pr_url", prURL)} {
		i = h.change(i, link)
	}
	before := h.show(i.ID)
	for _, r := range []Request{{Command: "done", Force: true}, {Command: "done", Force: true, Reason: " "}, {Command: "done", Reason: "no force"}} {
		h.fail(atVersion(i, r), 2, "invalid_argument")
	}
	h.unchanged(before)
	const reason = "manually verified"
	h.change(i, Request{Command: "done", Force: true, Reason: reason})
	d := h.show(i.ID)
	wantText(t, "close_reason", d.CloseReason, reason)
	if d.Status != "done" || len(d.Events) != len(before.Events)+1 || d.Events[len(d.Events)-1].EventKind != "done" {
		t.Fatalf("missing forced closure event: %+v", d)
	}
	audit := decode[struct {
		Force    bool     `json:"force"`
		Reason   string   `json:"reason"`
		Bypassed []string `json:"bypassed"`
	}](t, d.Events[len(d.Events)-1].PayloadJSON)
	want := []string{"hc_worker:w1", "owner_interaction:thr_1:pint_2", "pr_url:" + prURL}
	slices.Sort(audit.Bypassed)
	if !audit.Force || audit.Reason != reason || !slices.Equal(audit.Bypassed, want) {
		t.Fatalf("incomplete bypass audit: %+v", audit)
	}
}

func TestFleetSequenceAndHubProjects(t *testing.T) {
	h := newHub(t)
	r := addRequest()
	for _, project := range []string{"darkfactory", "personal-intel", "north-star-hub", "pi-persistent"} {
		r.Project = project
		if got := decode[Item](t, h.ok(r)); got.Project != project {
			t.Fatalf("stored project %q, want %q", got.Project, project)
		}
	}
	r.Project = "not-listed"
	h.fail(r, 2, "unknown_project")
	h.wantList(Request{Command: "list"}, 1, 2, 3, 4)
}

func TestMissingOrMalformedFleetFailsClosed(t *testing.T) {
	h := newHub(t)
	r := addRequest()
	r.Project = "north-star-hub" // Static entries cannot hide a broken fleet.
	must(t, os.Rename(h.fleetPath(), h.fleetPath()+".bak"))
	h.fail(r, 2, "invalid_argument")
	for _, data := range []string{
		"projects: [", "projects: {personal-intel: {}}", "projects: [null]", "projects: [{}]",
		"projects: [{project: ''}]", "projects: [{project: 42}]", "projects: [{project: true}]",
		"projects: [{project: ' trailing '}]", fleet + "---\n" + fleet,
	} {
		must(t, os.WriteFile(h.fleetPath(), []byte(data), 0600))
		h.fail(r, 2, "invalid_argument")
	}
	must(t, os.WriteFile(h.fleetPath(), []byte(fleet), 0600))
	h.wantList(Request{Command: "list"})
}

func TestPrivateWALStore(t *testing.T) {
	h := newHub(t)
	h.add()
	dir, err := openDir(h.stateDir())
	must(t, err)
	s := store{path: h.stateDir(), dir: dir, pin: -1}
	defer s.close()
	must(t, s.open(t.Context())) // Inspect the live connection and sidecars before SQLite closes them.
	for pragma, want := range map[string]string{"journal_mode": "wal", "foreign_keys": "1", "busy_timeout": "5000"} {
		var got string
		must(t, s.db.QueryRowContext(t.Context(), "PRAGMA "+pragma).Scan(&got))
		if got != want {
			t.Fatalf("PRAGMA %s = %q, want %q", pragma, got, want)
		}
	}
	for name, mode := range map[string]os.FileMode{
		".": os.ModeDir | 0700, "work-items.db": 0600, "work-items.db-wal": 0600, "work-items.db-shm": 0600,
	} {
		st, err := os.Lstat(filepath.Join(h.stateDir(), name))
		must(t, err)
		if st.Mode() != mode {
			t.Fatalf("%s: mode %v, want %v", name, st.Mode(), mode)
		}
	}
}

func TestUnsafeStateDirectory(t *testing.T) {
	for _, kind := range []string{"permissive", "symlink", "ancestor_symlink"} {
		t.Run(kind, func(t *testing.T) {
			h := newHub(t)
			dir := h.stateDir()
			if kind == "ancestor_symlink" {
				dir = filepath.Dir(dir)
			}
			must(t, os.MkdirAll(filepath.Dir(dir), 0700))
			if kind == "permissive" {
				must(t, os.Mkdir(dir, 0700))
				must(t, os.Chmod(dir, 0755))
			} else {
				target := t.TempDir()
				must(t, os.Chmod(target, 0700)) // Only the symlink makes this path unsafe.
				must(t, os.Symlink(target, dir))
			}
			before, err := os.Lstat(dir)
			must(t, err)
			h.fail(addRequest(), 5, "unsafe_path")
			after, err := os.Lstat(dir)
			must(t, err)
			entries, err := os.ReadDir(dir)
			must(t, err)
			if before.Mode() != after.Mode() || !os.SameFile(before, after) || len(entries) != 0 {
				t.Fatal("unsafe state path was repaired or populated")
			}
		})
	}
}

func TestUnsafeDatabaseAndSidecars(t *testing.T) {
	for _, name := range []string{"work-items.db", "work-items.db-wal", "work-items.db-shm", "work-items.db-journal"} {
		for _, kind := range []string{"permissive", "symlink", "hardlink"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				h := newHub(t)
				must(t, os.MkdirAll(h.stateDir(), 0700))
				path := filepath.Join(h.stateDir(), name)
				target := filepath.Join(h.HomeDir, "outside")
				must(t, os.WriteFile(target, nil, 0600))
				switch kind {
				case "permissive":
					must(t, os.WriteFile(path, nil, 0600))
					must(t, os.Chmod(path, 0644))
				case "symlink":
					must(t, os.Symlink(target, path))
				case "hardlink":
					must(t, os.Link(target, path))
				}
				before, err := os.Lstat(path)
				must(t, err)
				h.fail(addRequest(), 5, "unsafe_path")
				after, err := os.Lstat(path)
				must(t, err)
				outside, err := os.Stat(target)
				must(t, err)
				if before.Mode() != after.Mode() || !os.SameFile(before, after) || before.Size() != after.Size() || outside.Size() != 0 {
					t.Fatal("unsafe file was changed")
				}
			})
		}
	}
}
