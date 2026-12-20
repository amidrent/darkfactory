package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"df3/internal/workitems"
)

// The shell fixture invokes this test executable through a temporary hub's
// ~/.local/bin/df-items. Only the test binary has a way to inject a hub role.
func TestMain(m *testing.M) {
	if strings.HasSuffix(os.Args[0], "/.local/bin/df-items") {
		home := filepath.Join(filepath.Dir(os.Args[0]), "../..")
		os.Exit(run(hubConfig(home), os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func hubConfig(home string) workitems.Config {
	return workitems.Config{Hostname: "cloud-hub", HomeDir: home,
		Run: func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("closure probe unavailable in fixture")
		},
	}
}

func fixtureHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "df3")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fleet := []byte("projects:\n  - project: personal-intel\n")
	if err := os.WriteFile(filepath.Join(dir, "fleet-prod.yaml"), fleet, 0600); err != nil {
		t.Fatal(err)
	}
	return home
}

type client struct {
	t   *testing.T
	cfg workitems.Config
}

func worker(t *testing.T) client {
	t.Helper()
	home := fixtureHome(t) // A mistaken local fallback would have a valid fleet.
	t.Cleanup(func() {
		if _, err := os.Lstat(filepath.Join(home, ".local")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("worker created local state or could not verify its absence: %v", err)
		}
	})
	return client{t, workitems.Config{Hostname: "cloud-worker", HomeDir: home,
		Run: func(context.Context, string, ...string) ([]byte, error) {
			t.Fatal("unexpected SSH dispatch")
			return nil, nil
		},
	}}
}

func shellWorker(t *testing.T, hub client) client {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(hub.cfg.HomeDir, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(bin, "df-items")); err != nil {
		t.Fatal(err)
	}
	w := worker(t)
	w.cfg.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		want := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "cloud-hub"}
		if name != "ssh" || len(args) != 6 || !slices.Equal(args[:5], want) ||
			!strings.HasPrefix(args[5], "~/.local/bin/df-items --json ") {
			t.Fatalf("unexpected transport: %s %q", name, args)
		}
		// Pass the actual single SSH command string through POSIX tokenization.
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", args[5])
		cmd.Env = []string{"HOME=" + hub.cfg.HomeDir, "GORACE=atexit_sleep_ms=0"}
		return cmd.Output()
	}
	return w
}

func (c client) call(exit int, args ...string) []byte {
	c.t.Helper()
	var out, diag bytes.Buffer
	got := run(c.cfg, args, &out, &diag)
	if got != exit || diag.Len() != 0 || !jsontext.Value(out.Bytes()).IsValid() {
		c.t.Fatalf("%q: want %d and one JSON value, got %d stdout=%q stderr=%q", args, exit, got, &out, &diag)
	}
	return out.Bytes()
}

func decode[T any](t *testing.T, data []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return v
}

func (c client) failure(exit int, code string, args ...string) []byte {
	c.t.Helper()
	out := c.call(exit, args...)
	body := decode[struct {
		Error struct {
			Code     string `json:"code"`
			Message  string `json:"message"`
			ExitCode int    `json:"exit_code"`
		} `json:"error"`
	}](c.t, out).Error
	if body.Code != code || body.Message == "" || body.ExitCode != exit {
		c.t.Fatalf("%q: want %d/%s, got %s", args, exit, code, out)
	}
	return out
}

func TestHubLifecycleJSONPlacement(t *testing.T) {
	for _, placement := range []string{"before", "after"} {
		t.Run(placement, func(t *testing.T) {
			h := client{t, hubConfig(fixtureHome(t))}
			invoke := func(args ...string) []byte {
				t.Helper()
				if placement == "before" {
					return h.call(0, append([]string{"--json"}, args...)...)
				}
				return h.call(0, append(args, "--json")...)
			}
			invoke("add", "--project", "personal-intel", "--title", "Publish report", "--done-means", "Report visible")
			invoke("link", "1", "artifact_path:reports/a:b", "--expected-version", "1")
			invoke("set", "1", "--status", "waiting", "--note", "check back", "--wake-ref", "timer:20000101T000000Z", "--expected-version", "2")
			due := decode[[]workitems.Item](t, invoke("list", "--project", "personal-intel", "--status", "open,waiting", "--due-waiting"))
			if len(due) != 1 || due[0].Version != 3 || due[0].Status != "waiting" {
				t.Fatalf("due: %+v", due)
			}
			invoke("ack-checkback", "1", "--expected-version", "3")
			if got := string(invoke("list", "--due-waiting")); got != "[]" {
				t.Fatalf("acknowledged item still due: %s", got)
			}
			invoke("done", "1", "--expected-version", "4")
			invoke("comment", "1", "--text", "after closure")
			invoke("reopen", "1", "--expected-version", "5", "--reason", "new evidence")
			d := checkShow(t, invoke("show", "1"))
			if d.Status != "in_progress" || d.Version != 6 || d.ClosedUTC != nil || d.CloseReason != nil {
				t.Fatalf("reopened item: %+v", d.Item)
			}
			if len(d.Links) != 1 || d.Links[0].Ref != "reports/a:b" || len(d.Events) != 7 || d.Events[5].EventKind != "comment" {
				t.Fatalf("missing link or event: %+v", d)
			}
		})
	}
}

func checkShow(t *testing.T, raw []byte) workitems.Detail {
	t.Helper()
	fields := decode[map[string]jsontext.Value](t, raw)
	for _, key := range strings.Fields(`id project title done_means status version waiting_note waiting_since_utc
		waiting_wake_ref waiting_checkback_acked_utc created_utc updated_utc closed_utc close_reason links events`) {
		if _, ok := fields[key]; !ok {
			t.Fatalf("show missing %s: %s", key, raw)
		}
	}
	if fields["links"].Kind() != '[' || fields["events"].Kind() != '[' {
		t.Fatalf("links and events must be arrays: %s", raw)
	}
	return decode[workitems.Detail](t, raw)
}

func TestShellEscalationRefreshAndReplay(t *testing.T) {
	h := client{t, hubConfig(fixtureHome(t))}
	w := shellWorker(t, h)
	h.call(0, "add", "--project", "pi-persistent", "--title", "Watch worker", "--done-means", "Settled", "--json")
	before := checkShow(t, w.call(0, "--json", "show", "1"))
	h.call(0, "link", "1", "hc_worker:w1", "--expected-version", "1", "--json")
	escalate := func(version int64, note string) []string {
		return []string{"set", "1", "--expected-version", strconv.FormatInt(version, 10), "--status", "needs_you",
			"--note", note, "--idempotency-key", "circuit:w1", "--json"}
	}
	const note = "circuit_broken: w1"
	stale := escalate(before.Version, note)
	local := h.failure(4, "version_conflict", stale...)
	if got := w.failure(4, "version_conflict", stale...); !bytes.Equal(got, local) {
		t.Fatalf("SSH changed error: %q != %q", got, local)
	}
	fresh := checkShow(t, w.call(0, "show", "1", "--json"))
	retry := escalate(fresh.Version, note)
	committed := w.call(0, retry...)
	if replay := w.call(0, retry...); !bytes.Equal(committed, replay) {
		t.Fatalf("replay changed reply: %q != %q", replay, committed)
	}
	w.failure(4, "idempotency_conflict", escalate(fresh.Version, "different")...)
	d := checkShow(t, w.call(0, "--json", "show", "1"))
	if d.ID != 1 || d.Version != 3 || d.Status != "needs_you" || len(d.Events) != 3 {
		t.Fatalf("escalation: %+v", d)
	}
	if got := decode[workitems.Request](t, d.Events[2].PayloadJSON).Note; got != note {
		t.Fatalf("note = %q, want %q", got, note)
	}
	const quoted = `circuit_broken: w1; worker's "status" & $HOME $(printf changed) | *`
	out := w.call(0, "--json", "set", "1", "--status", "waiting", "--note", quoted, "--expected-version", "3", "--idempotency-key", "wait-key")
	if i := decode[workitems.Item](t, out); i.WaitingNote == nil || *i.WaitingNote != quoted {
		t.Fatalf("shell changed quoted note: %s", out)
	}
}

func TestLostSSHReplyReplaysOriginalAdd(t *testing.T) {
	h := client{t, hubConfig(fixtureHome(t))}
	w := shellWorker(t, h)
	ssh := w.cfg.Run
	var lost []byte
	w.cfg.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := ssh(ctx, name, args...)
		if err == nil && lost == nil {
			lost = out
			return nil, errors.New("connection lost after commit")
		}
		return out, err
	}
	args := []string{"add", "--project", "north-star-hub", "--title", "--json", "--done-means", "one item",
		"--idempotency-key", "e860c6ab-9fe5-4d27-b15d-4ba1ed9ef5b7", "--json"}
	w.failure(3, "hub_unreachable", args...)
	if retry := w.call(0, args...); !bytes.Equal(retry, lost) {
		t.Fatalf("retry %q differs from lost reply %q", retry, lost)
	}
	items := decode[[]workitems.Item](t, w.call(0, "--json", "list"))
	if len(items) != 1 || items[0].Title != "--json" || items[0].DoneMeans != "one item" {
		t.Fatalf("retried add: %+v", items)
	}
	d := checkShow(t, w.call(0, "--json", "show", "1"))
	if len(d.Events) != 1 || d.Events[0].EventKind != "add" || d.Version != 1 {
		t.Fatalf("expected exactly one add event: %+v", d)
	}
}

func TestShellHubErrorsAndForcedClosure(t *testing.T) {
	h := client{t, hubConfig(fixtureHome(t))}
	w := shellWorker(t, h)
	w.failure(2, "unknown_project", "--json", "add", "--project", "other", "--title", "x", "--done-means", "y", "--idempotency-key", "other-key")
	for _, tc := range []struct{ id, link, code string }{
		{"1", "hc_worker:w1", "closure_blocked"},
		{"2", "pr_url:https://github.com/example/project/pull/1", "unverifiable_pr"},
	} {
		h.call(0, "--json", "add", "--project", "personal-intel", "--title", "x", "--done-means", "y")
		h.call(0, "--json", "link", tc.id, tc.link, "--expected-version", "1")
		w.failure(4, tc.code, "done", tc.id, "--expected-version", "2", "--idempotency-key", "done-key-"+tc.id, "--json")
	}
	w.call(0, "--json", "done", "1", "--expected-version", "2", "--force", "--reason", "manually checked", "--idempotency-key", "force-key")
	w.failure(2, "item_terminal", "--json", "set", "1", "--status", "open", "--expected-version", "3", "--idempotency-key", "open-key")
	if err := os.Chmod(filepath.Join(h.cfg.HomeDir, ".local/state/darkfactory"), 0755); err != nil {
		t.Fatal(err)
	}
	w.failure(5, "unsafe_path", "list", "--json")
}

func TestStalledSSHDeadline(t *testing.T) {
	w := worker(t)
	w.cfg.SSHTimeout = 250 * time.Millisecond
	var stalled bool
	w.cfg.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := exec.CommandContext(ctx, "/bin/sh", "-c", "printf connected; exec sleep 3").Output()
		stalled = string(out) == "connected" && errors.Is(ctx.Err(), context.DeadlineExceeded)
		return out, err
	}
	w.failure(3, "hub_unreachable", "--json", "list")
	if !stalled {
		t.Fatal("post-connect SSH execution was not stopped by its deadline")
	}
}

func TestWorkerRejectsMissingOrInvalidKeysBeforeSSH(t *testing.T) {
	w := worker(t)
	for _, args := range [][]string{
		{"add", "--project", "personal-intel", "--title", "x", "--done-means", "y"},
		{"link", "1", "hc_worker:w1", "--expected-version", "1"},
		{"comment", "1", "--text", "--idempotency-key"},
		{"set", "1", "--status", "needs_you", "--expected-version", "1"},
		{"ack-checkback", "1", "--expected-version", "1"},
		{"reopen", "1", "--reason", "audit", "--expected-version", "1"},
		{"done", "1", "--expected-version", "1"},
		{"comment", "1", "--text", "audit", "--idempotency-key", "circuit:build.1"},
	} {
		w.failure(2, "invalid_argument", append(args, "--json")...)
	}
}

func TestInvalidArgumentsAndHostFailClosed(t *testing.T) {
	t.Setenv("HOSTNAME", "cloud-hub")
	t.Setenv("DF_ITEMS_HOST", "cloud-hub")
	w := worker(t)
	t.Setenv("HOME", w.cfg.HomeDir)
	host, err := os.Hostname()
	if err != nil || workitems.ProductionConfig().Hostname != host {
		t.Fatalf("production routing did not use os.Hostname: %v", err)
	}
	for _, host := range []string{"", "other", "cloud-hub.example"} {
		w.cfg.Hostname = host
		w.failure(2, "invalid_argument", "--json", "list")
	}
	w.cfg.Hostname = "cloud-hub"
	for _, args := range [][]string{
		{}, {"unknown"}, {"--host", "cloud-hub", "list"}, {"list", "--db", "alternate"}, {"list", "--ssh-target", "other"},
		{"show"}, {"show", "-1"}, {"show", "xyz"}, {"show", "1", "extra"}, {"show", "1", "--idempotency-key", "show-key"},
		{"list", "--project", ""}, {"list", "--project", "one", "--project", "two"}, {"list", "--status", "oops"},
		{"link", "1", "no-kind", "--expected-version", "1"}, {"comment", "1", "--text", "hi", "--idempotency-key", ""},
		{"set", "1", "--status", "done", "--expected-version", "1"}, {"set", "1", "--status", "open"},
		{"done", "1", "--expected-version", "1", "--force"}, {"done", "1", "--expected-version", "0"},
		{"done", "1", "--expected-version", "1", "--expected-version", "2"},
	} {
		w.failure(2, "invalid_argument", append(args, "--json")...)
	}
}

func TestInteractiveOutput(t *testing.T) {
	cfg := hubConfig(fixtureHome(t))
	var out, diag bytes.Buffer
	if code := run(cfg, []string{"list"}, &out, &diag); code != 0 || out.String() != "[]\n" || diag.Len() != 0 {
		t.Fatalf("list: exit %d, stdout=%q stderr=%q", code, &out, &diag)
	}
	out.Reset()
	if code := run(cfg, nil, &out, &diag); code != 2 || out.Len() != 0 || !strings.Contains(diag.String(), "invalid_argument") {
		t.Fatalf("usage: exit %d, stdout=%q stderr=%q", code, &out, &diag)
	}
}
