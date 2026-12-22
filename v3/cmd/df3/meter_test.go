package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"df3/cmd/df3/internal/agent"
	"df3/internal/api"
	"df3/internal/book"
	"df3/internal/telemetry"
	"df3/internal/telemetry/meter"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMeterKeysFilePermissionsAndFormats(t *testing.T) {
	dir := t.TempDir()
	secretA := rand.Text() + rand.Text()
	secretB := rand.Text() + rand.Text()

	jsonPath := filepath.Join(dir, "keys.json")
	if err := os.WriteFile(jsonPath, []byte(`{"cloud-worker":"`+secretA+`","cloud-hub":"`+secretB+`"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := telemetry.LoadKeysFile(jsonPath); err == nil {
		t.Fatal("expected 0644 key file to be rejected")
	}
	if err := os.Chmod(jsonPath, 0600); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(dir, "keys-link.json")
	if err := os.Symlink(jsonPath, symPath); err != nil {
		t.Fatal(err)
	}
	if _, err := telemetry.LoadKeysFile(symPath); err == nil {
		t.Fatal("expected symlink key file to be rejected")
	}

	keys, err := telemetry.LoadKeysFile(jsonPath)
	if err != nil {
		t.Fatalf("LoadKeysFile JSON: %v", err)
	}
	if keys["cloud-worker"] != secretA || keys["cloud-hub"] != secretB {
		t.Fatalf("unexpected keys: %+v", keys)
	}
	got, err := telemetry.LoadMachineKey(jsonPath, "cloud-worker")
	if err != nil || got != secretA {
		t.Fatalf("LoadMachineKey JSON: got=%q err=%v", got, err)
	}

	envPath := filepath.Join(dir, "keys.env")
	if err := os.WriteFile(envPath, []byte("# comment\ncloud-worker="+secretA+"\ncloud-hub=\""+secretB+"\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	envKeys, err := telemetry.LoadKeysFile(envPath)
	if err != nil || envKeys["cloud-worker"] != secretA || envKeys["cloud-hub"] != secretB {
		t.Fatalf("LoadKeysFile env: keys=%+v err=%v", envKeys, err)
	}
	rawPath := filepath.Join(dir, "worker.key")
	if err := os.WriteFile(rawPath, []byte(secretA+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := telemetry.LoadMachineKey(rawPath, "cloud-worker"); err != nil || got != secretA {
		t.Fatalf("LoadMachineKey raw: got=%q err=%v", got, err)
	}
}

func TestMeterOncePostsSignedSampleToLiveServe(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "private", "book.db")
	b, err := book.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()

	ownerKey := rand.Text() + rand.Text()
	machineKey := rand.Text() + rand.Text()
	keysPath := filepath.Join(root, "meter-keys.json")
	if err := os.WriteFile(keysPath, []byte(`{"cloud-worker":"`+machineKey+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	spoolsDir := filepath.Join(root, "spools")
	if err := os.MkdirAll(filepath.Join(spoolsDir, "darkfactory"), 0700); err != nil {
		t.Fatal(err)
	}
	herdrFile := filepath.Join(root, "docs.json")
	if err := os.WriteFile(herdrFile, []byte(`{"spaces":[]}`), 0600); err != nil {
		t.Fatal(err)
	}

	before, head, err := book.ReadCurrent(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Reserve a free loopback port, then let `df3 serve --write --meter-keys-file` listen on it.
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probeLn.Addr().String()
	probeLn.Close()

	clearServeEnv(t)
	t.Setenv("DF_METER_KEY_FILE", "")
	t.Setenv("DF3_METER_KEY_FILE", "")
	t.Setenv("DF_MACHINE_KEY", "")
	t.Setenv("DF3_MACHINE_KEY", "")
	t.Setenv("DF3_OWNER_KEY", ownerKey)

	serveCtx, serveCancel := context.WithCancel(t.Context())
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- run(serveCtx, []string{"serve", "--write", "--book", dbPath, "--addr", addr, "--meter-keys-file", keysPath})
	}()
	defer func() {
		serveCancel()
		if err := <-serveErr; err != nil {
			t.Errorf("df3 serve exited with error: %v", err)
		}
		// Both the Book and telemetry writer hold shared lifecycle locks.
		guard, err := book.LockMaintenance(dbPath)
		if err != nil {
			t.Errorf("serve leaked a lifecycle lock: %v", err)
		} else {
			guard.Close()
		}
	}()

	// Wait for df3 serve to listen cleanly.
	client := &http.Client{Timeout: 2 * time.Second}
	ready := false
	for range 50 {
		resp, err := client.Get("http://" + addr + "/")
		if err == nil {
			resp.Body.Close()
			ready = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !ready {
		t.Fatal("df3 serve did not become ready in time")
	}

	// Verify `df3 meter --help` succeeds.
	if err := run(t.Context(), []string{"meter", "--help"}); err != nil {
		t.Fatalf("df3 meter --help failed: %v", err)
	}

	// Run `df3 meter --once` posting a signed sample to `df3 serve`.
	if err := run(t.Context(), []string{
		"meter",
		"--once",
		"--url", "http://" + addr + "/api/sample",
		"--machine", "cloud-worker",
		"--role", "worker",
		"--key-file", keysPath,
		"--spools-dir", spoolsDir,
		"--herdr",
		"--herdr-registry", herdrFile,
	}); err != nil {
		t.Fatalf("df3 meter --once failed: %v", err)
	}

	// Verify the signed sample is immediately visible in GET /api/state?mode=live.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/api/state?mode=live", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+ownerKey)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/state?mode=live got %d, want 200", resp.StatusCode)
	}
	var snap api.Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	after, afterHead, err := book.ReadCurrent(t.Context(), dbPath)
	if err != nil || after.Seq != before.Seq || afterHead != head || len(after.Samples) != 0 {
		t.Fatalf("signed meter wrote Book: before=%d after=%d err=%v", before.Seq, after.Seq, err)
	}
	reader, err := telemetry.OpenForBook(filepath.Join(filepath.Dir(dbPath), "telemetry.db"), after, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if rev, err := reader.Revision(t.Context()); err != nil || rev != 1 || snap.Revision != rev || snap.Stale || snap.Lost != 0 {
		t.Fatalf("meter revision=%d state=%+v err=%v", rev, snap.Freshness, err)
	}
	host := snap.Hosts["cloud-worker"]
	if host == nil {
		t.Fatalf("expected cloud-worker sample in Hosts, got %+v", snap.Hosts)
	}
	if !host.Online || host.Role != "worker" || host.Total <= 0 || host.Free < 0 || host.Free > host.Total || host.Disk < 0 || host.Disk > 100 || host.Heartbeat <= 0 {
		t.Fatalf("unexpected sample values: %+v", host)
	}
}

func TestStatusTelemetryHeartbeatAndLegacyReplay(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	file, path := filepath.Join(dir, "book.db"), filepath.Join(dir, "telemetry.db")
	b, err := book.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	now := time.Now().UnixMilli()
	if err := b.Change(now-60_000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "one"})
		x.Put(book.Project{ID: "two"})
		x.Put(book.Signal{ID: "pulse:one", Kind: "pulse", At: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check := func(want int64) {
		t.Helper()
		var out bytes.Buffer
		if err := runWithOut(ctx, []string{"status", "--book", file, "--project", "one", "--json"}, &out); err != nil {
			t.Fatal(err)
		}
		var result struct {
			Projects []struct {
				ID   string `json:"id"`
				Beat *int64 `json:"heartbeat_ms"`
			} `json:"projects"`
		}
		if err := json.Unmarshal(out.Bytes(), &result); err != nil || len(result.Projects) != 1 || result.Projects[0].ID != "one" {
			t.Fatalf("bad filtered status: %s", out.Bytes())
		}
		got := result.Projects[0].Beat
		if want == 0 && got != nil || want != 0 && (got == nil || *got != want) {
			t.Fatalf("want heartbeat_ms=%d (0 means unknown), got %s", want, out.Bytes())
		}
	}
	check(now - 60_000)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("status initialized the absent telemetry store")
	}
	store, err := telemetry.OpenStore(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	check(now - 60_000) // empty unmigrated store
	if err := store.AddHeartbeat(ctx, "one", now-100); err != nil {
		t.Fatal(err)
	}
	if err := store.AddHeartbeat(ctx, "one", now+600_000); err != nil {
		t.Fatal(err)
	}
	check(now - 100)
	generation := strings.Repeat("e", 64)
	if err := b.Change(now-1, "migration_receipt", func(x *book.Tx) error {
		x.Put(book.MigrationReceipt{ID: generation, SourceHeadSHA256: generation, BackupSHA256: strings.Repeat("c", 64),
			SourceSeq: 2, KeptRows: 1, DroppedTelemetryRows: 1, PolicyVersion: "test", AtMs: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(0) // neither mismatched observations nor legacy pulses authorize a fallback
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	check(0)
	migrated, err := telemetry.OpenStore(path, generation)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	check(0)
	if err := migrated.AddHeartbeat(ctx, "one", now); err != nil {
		t.Fatal(err)
	}
	check(now)
	if n, err := b.Count(); err != nil || n != 2 {
		t.Fatalf("status mutated the Book: seq=%d err=%v", n, err)
	}
}

func TestMeterEnvCompatAndConflicts(t *testing.T) {
	dir := t.TempDir()
	keyA := rand.Text() + rand.Text()
	keyB := rand.Text() + rand.Text()
	keyFileA := filepath.Join(dir, "key-a.key")
	keyFileB := filepath.Join(dir, "key-b.key")
	if err := os.WriteFile(keyFileA, []byte(keyA+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFileB, []byte(keyB+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	spoolsDir := filepath.Join(dir, "spools")
	if err := os.MkdirAll(filepath.Join(spoolsDir, "darkfactory"), 0700); err != nil {
		t.Fatal(err)
	}

	var received atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("X-Signature") != meter.Sign(keyA, body) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		received.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	baseArgs := []string{
		"--once",
		"--url", srv.URL + "/api/sample",
		"--machine", "cloud-worker",
		"--role", "worker",
		"--spools-dir", spoolsDir,
	}

	positiveCases := []struct {
		name       string
		dfKeyFile  string
		df3KeyFile string
		dfMachKey  string
		df3MachKey string
	}{
		{"machine_key_canonical_only", "", "", keyA, ""},
		{"machine_key_legacy_only", "", "", "", keyA},
		{"machine_key_equal", "", "", keyA, keyA},
		{"key_file_canonical_only", keyFileA, "", "", ""},
		{"key_file_legacy_only", "", keyFileA, "", ""},
		{"key_file_equal", keyFileA, keyFileA, "", ""},
	}
	for _, tc := range positiveCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DF_METER_KEY_FILE", tc.dfKeyFile)
			t.Setenv("DF3_METER_KEY_FILE", tc.df3KeyFile)
			t.Setenv("DF_MACHINE_KEY", tc.dfMachKey)
			t.Setenv("DF3_MACHINE_KEY", tc.df3MachKey)

			before := received.Load()
			if err := runMeter(t.Context(), baseArgs); err != nil {
				t.Fatalf("runMeter %s failed: %v", tc.name, err)
			}
			if received.Load() != before+1 {
				t.Fatalf("expected 1 sample delivered for %s, got %d", tc.name, received.Load()-before)
			}
		})
	}

	negativeCases := []struct {
		name       string
		dfKeyFile  string
		df3KeyFile string
		dfMachKey  string
		df3MachKey string
		secrets    []string
	}{
		{"divergent_machine_key", "", "", keyA, keyB, []string{keyA, keyB}},
		{"divergent_key_file", keyFileA, keyFileB, "", "", []string{keyFileA, keyFileB, keyA, keyB}},
	}
	for _, tc := range negativeCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DF_METER_KEY_FILE", tc.dfKeyFile)
			t.Setenv("DF3_METER_KEY_FILE", tc.df3KeyFile)
			t.Setenv("DF_MACHINE_KEY", tc.dfMachKey)
			t.Setenv("DF3_MACHINE_KEY", tc.df3MachKey)

			err := runMeter(t.Context(), baseArgs)
			if err == nil || !strings.Contains(err.Error(), "ENV_CONFLICT") {
				t.Fatalf("expected ENV_CONFLICT for %s, got %v", tc.name, err)
			}
			for _, s := range tc.secrets {
				if strings.Contains(err.Error(), s) {
					t.Fatalf("secret/path leaked in runMeter error for %s: %v", tc.name, err)
				}
			}
		})
	}
}

func TestAgentEntryCompatAndConflicts(t *testing.T) {
	for _, arg := range []string{"agent", "df-agent", "df3-agent"} {
		if !agent.IsAgentCommand(arg) {
			t.Fatalf("expected IsAgentCommand(%q) == true", arg)
		}
	}
	for _, arg := range []string{"", "meter", "serve", "df2-agent"} {
		if agent.IsAgentCommand(arg) {
			t.Fatalf("expected IsAgentCommand(%q) == false", arg)
		}
	}

	keyA := rand.Text() + rand.Text()
	keyB := rand.Text() + rand.Text()

	t.Setenv("DF_MACHINE_KEY", keyA)
	t.Setenv("DF3_MACHINE_KEY", "")
	if got, ok := agent.ResolveMachineKey(); !ok || got != keyA {
		t.Fatalf("canonical-only: got (%q, %v)", got, ok)
	}

	t.Setenv("DF_MACHINE_KEY", "")
	t.Setenv("DF3_MACHINE_KEY", keyA)
	if got, ok := agent.ResolveMachineKey(); !ok || got != keyA {
		t.Fatalf("legacy-only: got (%q, %v)", got, ok)
	}

	t.Setenv("DF_MACHINE_KEY", keyA)
	t.Setenv("DF3_MACHINE_KEY", keyA)
	if got, ok := agent.ResolveMachineKey(); !ok || got != keyA {
		t.Fatalf("equal: got (%q, %v)", got, ok)
	}

	t.Setenv("DF_MACHINE_KEY", keyA)
	t.Setenv("DF3_MACHINE_KEY", keyB)
	if got, ok := agent.ResolveMachineKey(); ok || got != "" {
		t.Fatalf("divergent: expected (\"\", false), got (%q, %v)", got, ok)
	}

	// Subprocess check using the test binary (which imports df3/cmd/df3/internal/agent)
	// verifies all three command names dispatch to agent.init() and fail closed without leaking secrets.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cleanEnv := func(extra ...string) []string {
		base := os.Environ()
		out := make([]string, 0, len(base)+len(extra))
		for _, kv := range base {
			if strings.HasPrefix(kv, "DF_MACHINE_KEY=") || strings.HasPrefix(kv, "DF3_MACHINE_KEY=") {
				continue
			}
			out = append(out, kv)
		}
		return append(out, extra...)
	}

	for _, cmdName := range []string{"agent", "df-agent", "df3-agent"} {
		t.Run("subprocess_"+cmdName+"_help", func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), exe, cmdName, "--help")
			cmd.Env = cleanEnv()
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s --help failed: %v\n%s", cmdName, err, string(out))
			}
			if !strings.Contains(string(out), "dfc agent") {
				t.Fatalf("expected dfc agent usage for %s --help, got: %s", cmdName, string(out))
			}
		})

		t.Run("subprocess_"+cmdName+"_conflict", func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), exe, cmdName, "--write", "--endpoint", "http://127.0.0.1:7313/api/sample", "--host", "box1")
			cmd.Env = cleanEnv("DF_MACHINE_KEY="+keyA, "DF3_MACHINE_KEY="+keyB)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected non-zero exit for conflicting keys on %s, output=%s", cmdName, string(out))
			}
			text := string(out)
			if !strings.Contains(text, "ENV_CONFLICT") {
				t.Fatalf("expected ENV_CONFLICT in stderr for %s, got: %s", cmdName, text)
			}
			if strings.Contains(text, keyA) || strings.Contains(text, keyB) {
				t.Fatalf("machine key leaked in %s output: %s", cmdName, text)
			}
		})
	}
}
