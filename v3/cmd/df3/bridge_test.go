package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/tracking"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func reserveLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestBridgeCLIFlagsFailClosed(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "token")
	if err := os.WriteFile(tokPath, []byte("cli_test_bearer_token_123456"), 0600); err != nil {
		t.Fatal(err)
	}
	badPerm := filepath.Join(dir, "world-token")
	if err := os.WriteFile(badPerm, []byte("cli_test_bearer_token_123456"), 0644); err != nil {
		t.Fatal(err)
	}
	missingBook := filepath.Join(dir, "missing.db")

	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"bridge"}, "BRIDGE_FLAGS"},
		{[]string{"bridge", "--book", missingBook}, "BRIDGE_FLAGS"},
		{[]string{"bridge", "--book", missingBook, "--token-file", tokPath, "--addr", "0.0.0.0:18741"}, "BRIDGE_ADDR"},
		{[]string{"bridge", "--book", missingBook, "--token-file", tokPath, "--addr", "localhost:18741"}, "BRIDGE_ADDR"},
		{[]string{"bridge", "--book", missingBook, "--token-file", badPerm}, "BRIDGE_TOKEN"},
		{[]string{"bridge", "--book", missingBook, "--token-file", tokPath}, "BRIDGE_BOOK"},
		{[]string{"status", "--book", missingBook, "--json", "--token-file", tokPath}, "CLI_MODE"},
	} {
		err := run(t.Context(), tc.args)
		detail := fault.Text(err, "DENIED")
		if err == nil || !strings.HasPrefix(detail, tc.code+" · ") || book.Sensitive(detail) {
			t.Errorf("args=%v: got %q, want prefix %q", tc.args, detail, tc.code+" · ")
		}
	}
	if _, err := os.Stat(missingBook); !os.IsNotExist(err) {
		t.Fatal("read-only bridge created missing Book")
	}
}

func bridgeConfigFile(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func bridgeGrantJSON(project string) string {
	return fmt.Sprintf(`{"reporter_id":"reporter-a","projects":[%q],"bearer":%q,"signing_key":%q,"usage_key":%q}`,
		project, rand.Text()+rand.Text(), rand.Text()+rand.Text(), rand.Text()+rand.Text())
}

func TestBridgeTrackConfiguration(t *testing.T) {
	db, fleet := trackFixture(t)
	token := rand.Text() + rand.Text()
	op := bridgeConfigFile(t, token)
	raw := bridgeGrantJSON("demo")
	grant := bridgeConfigFile(t, raw)
	missing := filepath.Join(t.TempDir(), "absent", "book.db")
	base := []string{"bridge", "--book", missing, "--token-file", op, "--addr", reserveLoopbackAddr(t)}
	check := func(want string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		err := run(ctx, args)
		detail := fault.Text(err, "DENIED")
		if err == nil || !strings.HasPrefix(detail, want+" · ") || book.Sensitive(detail) || strings.Contains(detail, token) || strings.Contains(detail, t.Name()) {
			t.Fatalf("unexpected or unsafe diagnostic, want %s", want)
		}
	}
	check("CLI_MODE", "status", "--book", db, "--json", "--track-key-file", grant)
	for _, flags := range [][]string{
		{"--track-key-file", grant, "--fleet", fleet}, {"--write", "--track-key-file", grant}, {"--write", "--fleet", fleet},
		{"--write", "--track-key-file", grant, "--fleet="},
	} {
		check("BRIDGE_FLAGS", append(base, flags...)...)
	}
	check("CLI_FLAGS", append(base, "--write", "--track-key-file=", "--fleet", fleet)...)
	check("CLI_FLAGS", append(base, "--write", "--track-key-file", grant, "--track-key-file", grant, "--fleet", fleet)...)
	config := func(key, manifest string) []string {
		return append(base, "--write", "--track-key-file", key, "--fleet", manifest)
	}
	for _, field := range []string{"bearer", "signing_key", "usage_key"} {
		var values map[string]any
		if err := json.Unmarshal([]byte(raw), &values); err != nil {
			t.Fatal(err)
		}
		values[field] = token
		invalid, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		check("BRIDGE_TRACK", config(bridgeConfigFile(t, string(invalid)), fleet)...)
	}
	for _, invalid := range []string{
		"{}", bridgeGrantJSON("other"), `{"extra":1,` + raw[1:], `{"bearer":null,` + raw[1:],
		strings.Replace(raw, `["demo"]`, `[]`, 1), strings.Replace(raw, `["demo"]`, `["demo","demo"]`, 1),
	} {
		check("BRIDGE_TRACK", config(bridgeConfigFile(t, invalid), fleet)...)
	}
	for _, invalid := range []string{"projects: []", "projects: [{project: demo}, {project: demo}]", "projects: [{project: ../demo}]"} {
		check("BRIDGE_TRACK", config(grant, bridgeConfigFile(t, invalid))...)
	}
	for _, invalid := range []string{"unknown: yes", "projects: [{project: demo, policy: {project: other}}]", "projects: [{project: demo}]\n---\n{}"} {
		check("BRIDGE_FLEET", config(grant, bridgeConfigFile(t, invalid))...)
	}
	for _, tc := range []struct{ path, code string }{{grant, "BRIDGE_TRACK"}, {fleet, "BRIDGE_FLEET"}} {
		bad := func(path string) {
			if tc.path == grant {
				check(tc.code, config(path, fleet)...)
			} else {
				check(tc.code, config(grant, path)...)
			}
		}
		bad(tc.path + ".missing")
		if err := os.Chmod(tc.path, 0640); err != nil {
			t.Fatal(err)
		}
		bad(tc.path)
		if err := os.Chmod(tc.path, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(tc.path, tc.path+".link"); err != nil {
			t.Fatal(err)
		}
		bad(tc.path + ".link")
		if err := os.Link(tc.path, tc.path+".hard"); err != nil {
			t.Fatal(err)
		}
		bad(tc.path)
		if err := os.Remove(tc.path + ".hard"); err != nil {
			t.Fatal(err)
		}
	}
	check("BOOK_OPEN", config(grant, fleet)...)
	if _, err := os.Stat(filepath.Dir(missing)); !os.IsNotExist(err) {
		t.Fatal("reporter bridge initialized a missing Book")
	}
	guard, err := book.LockMaintenance(db)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	base[2] = db
	check("BOOK_OPEN", config(grant, fleet)...)
}

func TestBridgeCLILoopbackRoundTrip(t *testing.T) {
	t.Run("operator only", func(t *testing.T) { bridgeRoundTrip(t, false) })
	t.Run("reporter opt-in", func(t *testing.T) { bridgeRoundTrip(t, true) })
}

func bridgeRoundTrip(t *testing.T, reporting bool) {
	root := t.TempDir()
	bookDir := filepath.Join(root, "private")
	if err := os.MkdirAll(bookDir, 0700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(bookDir, "book.db")
	b, err := book.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(1000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.Close()

	token := "cli_roundtrip_bearer_token_987654321"
	tokPath := filepath.Join(root, "bridge.token")
	if err := os.WriteFile(tokPath, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	addr := reserveLoopbackAddr(t)

	grant := bridgeConfigFile(t, bridgeGrantJSON("darkfactory"))
	args := []string{"bridge", "--write", "--book", dbPath, "--addr", addr, "--token-file", tokPath}
	if reporting {
		fleet := bridgeConfigFile(t, "projects: [{policy: {project: darkfactory}}]")
		args = append(args, "--track-key-file", grant, "--fleet", fleet)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, args) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("bridge shutdown error: %v", err)
		}
	})
	defer stop()

	client := &http.Client{Timeout: 2 * time.Second}
	baseURL := "http://" + addr

	// Wait for listener ready via unauthorized probe (must return 401).
	deadline := time.Now().Add(3 * time.Second)
	var unauthCode int
	for time.Now().Before(deadline) {
		resp, err := client.Get(baseURL + "/api/factory-status")
		if err == nil {
			unauthCode = resp.StatusCode
			_ = resp.Body.Close()
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if unauthCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthorized probe, got %d", unauthCode)
	}

	// Authorized status
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/factory-status", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status got %d", resp.StatusCode)
	}

	// Authorized handoff
	payload := `{"target_topic":"darkfactory","kind":"idea","title":"CLI bridge proof","summary":"End-to-end check","body":"Verify verbatim R and W persistence.","owner_confirmed":true,"idempotency_key":"hf_00112233445566778899aabbccddeeff"}`
	postReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/hilbert-handoff", strings.NewReader(payload))
	postReq.Header.Set("Authorization", "Bearer "+token)
	postReq.Header.Set("Content-Type", "application/json")
	postResp, err := client.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusCreated {
		t.Fatalf("handoff got %d, want 201", postResp.StatusCode)
	}

	o, err := tracking.Remote(filepath.Join(root, "queue"), baseURL, grant)
	if err != nil {
		t.Fatal(err)
	}
	ack, stats, err := o.Submit(t.Context(), "start", "darkfactory", []byte(strings.Replace(cliTrackStart, "demo", "darkfactory", 1)))
	if reporting {
		if err != nil || ack.ID != cliTrackID || ack.Status != "running" || stats != (tracking.Stats{}) {
			t.Fatalf("bridge opt-in: %+v %+v %v", ack, stats, err)
		}
	} else if err != tracking.ErrPending || stats.Pending != 1 || stats.Gaps != 0 {
		t.Fatalf("disabled reporting did not spool: %+v %v", stats, err)
	}

	stop()
	// Verify persisted in Book via df3 status --json
	var out bytes.Buffer
	if err := status(t.Context(), dbPath, &out); err != nil {
		t.Fatal(err)
	}
	var summary struct {
		Requests []struct {
			ID      string `json:"id"`
			Project string `json:"project"`
			Title   string `json:"title"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if len(summary.Requests) != 1 || summary.Requests[0].Project != "darkfactory" || !strings.Contains(summary.Requests[0].Title, "CLI bridge proof") {
		t.Fatalf("unexpected persisted status: %s", fmt.Sprintf("%+v", summary.Requests))
	}
}
