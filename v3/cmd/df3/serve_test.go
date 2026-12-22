package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"df3/internal/api"
	"df3/internal/book"
	"df3/internal/telemetry/meter"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func clearServeEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"DF_OWNER_KEY", "DF3_OWNER_KEY",
		"DF_MINI_ORIGIN", "DF3_MINI_ORIGIN",
		"DF_PUBLIC_ORIGIN", "DF3_PUBLIC_ORIGIN",
		"DF_TAILSCALE_OWNER", "DF3_TAILSCALE_OWNER",
		"DF_METER_KEYS_FILE", "DF3_METER_KEYS_FILE",
		"DF_MACHINE_KEYS", "DF3_MACHINE_KEYS",
	} {
		t.Setenv(k, "")
	}
}

func TestServePublicOriginValidationAndWiring(t *testing.T) {
	clearServeEnv(t)
	root := t.TempDir()
	dbPath := filepath.Join(root, "private", "book.db")
	b, err := book.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	b.Close()

	for _, bad := range []string{
		"http://worker.example.test:7313",
		"https://worker.example.test:7313/",
		"https://worker.example.test:7313/api",
		"https://user@worker.example.test:7313",
		"https://*.example.test:7313",
		"not-a-url",
	} {
		err := run(t.Context(), []string{"serve", "--book", dbPath, "--addr", "127.0.0.1:17313", "--public-origin", bad})
		if err == nil || !strings.Contains(err.Error(), "PUBLIC_ORIGIN") {
			t.Fatalf("expected PUBLIC_ORIGIN fault for --public-origin %q, got %v", bad, err)
		}
	}

	// Invalid DF3_PUBLIC_ORIGIN env var is also rejected fail-closed.
	t.Setenv("DF3_PUBLIC_ORIGIN", "http://insecure.example.test:7313")
	if err := run(t.Context(), []string{"serve", "--book", dbPath, "--addr", "127.0.0.1:17313"}); err == nil || !strings.Contains(err.Error(), "PUBLIC_ORIGIN") {
		t.Fatalf("expected PUBLIC_ORIGIN fault for invalid DF3_PUBLIC_ORIGIN env, got %v", err)
	}

	// A loopback listener never authenticates a public Host or a proxy login.
	const publicHost = "hub.example.test"
	const publicOrigin = "https://" + publicHost
	ownerKey := rand.Text() + rand.Text()
	t.Setenv("DF3_OWNER_KEY", ownerKey)
	t.Setenv("DF3_PUBLIC_ORIGIN", "")

	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probeLn.Addr().String()
	probeLn.Close()

	serveCtx, serveCancel := context.WithCancel(t.Context())
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- run(serveCtx, []string{"serve", "--book", dbPath, "--addr", addr})
	}()
	defer func() {
		serveCancel()
		if err := <-serveErr; err != nil {
			t.Errorf("dfc serve exited with error: %v", err)
		}
	}()

	client := &http.Client{Timeout: 2 * time.Second}
	ready := false
	for range 50 {
		resp, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !ready {
		t.Fatal("dfc serve did not become ready")
	}

	for _, tc := range []struct {
		host, origin string
		key, login   bool
		want         int
	}{
		{publicHost, publicOrigin, true, false, http.StatusForbidden},
		{publicHost, publicOrigin, false, true, http.StatusForbidden},
		{addr, publicOrigin, true, false, http.StatusForbidden},
		{addr, "", false, true, http.StatusForbidden},
		{addr, "http://" + addr, true, false, http.StatusOK},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/api/state?mode=live", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.key {
			req.Header.Set("Authorization", "Bearer "+ownerKey)
		}
		if tc.login {
			req.Header.Set("Tailscale-User-Login", "owner-login")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("state host=%s key=%v login=%v: got %d, want %d", tc.host, tc.key, tc.login, resp.StatusCode, tc.want)
		}
	}
}

func TestServeTailnetAssertionsBeforeBinding(t *testing.T) {
	worker, _ := tailnetFixtures(t)
	file := writeTailnetConfig(t, worker)
	const configFault = "SERVE_TAILNET_CONFIG"
	const origin = "https://HUB.EXAMPLE.TEST:443"
	const other = "https://other.example.test"
	login := worker.OwnerLogin
	// A missing existing-only Book is a sentinel: only a compatible private
	// profile may reach Book admission. No test depends on a real tailnet.
	root := t.TempDir()
	base := []string{"serve", "--book", filepath.Join(root, "absent.db"), "--head-receipt", filepath.Join(root, "receipt")}
	pinned := append(slices.Clone(base), "--tailnet-config", file)
	check := func(want string, args []string, env ...string) {
		t.Helper()
		clearServeEnv(t)
		t.Setenv("DF_BOOK_HEAD_RECEIPT", "")
		for i := 0; i < len(env); i += 2 {
			t.Setenv(env[i], env[i+1])
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		err := run(ctx, args)
		if err == nil || !strings.HasPrefix(err.Error(), want+" · ") || strings.Contains(err.Error(), login) || strings.Contains(err.Error(), file) {
			t.Fatalf("want %s before bind, got %v", want, err)
		}
	}
	check("BOOK_OPEN", pinned)
	check("BOOK_OPEN", append(pinned, "--public-origin", origin, "--tailscale-owner", login),
		"DF_PUBLIC_ORIGIN", worker.Origin, "DF3_PUBLIC_ORIGIN", worker.Origin, "DF_TAILSCALE_OWNER", login, "DF3_TAILSCALE_OWNER", login)
	check(configFault, append(base, "--public-origin", origin))
	check(configFault, append(base, "--tailscale-owner", login))
	check(configFault, append(base, "--tailnet-config"))
	check(configFault, append(base, "--tailnet-config="))
	check(configFault, append(base, "--tailnet-config", filepath.Join(root, "missing")))
	check(configFault, []string{"serve", "--demo", "--tailnet-config", file})
	check(configFault, []string{"serve", "--tailscale-owner", login})
	check(configFault, append(pinned, "--mini-only"))
	check(configFault, append(pinned, "--mini-origin", other))
	check(configFault, pinned, "DF3_MINI_ORIGIN", other)
	check(configFault, append(pinned, "--addr", "0.0.0.0:7313"))
	check(configFault, append(pinned, "--addr", "127.0.0.1:0"))
	check(configFault, append(pinned, "--tailnet-config", file))
	check(configFault, append(pinned, "--tailscale-owner="))
	check(configFault, append(pinned, "--tailscale-owner", "other", "--tailscale-owner", login))
	check(configFault, append(pinned, "--public-origin", other, "--public-origin", origin))
	check("SERVE_LOOPBACK", append(base, "--addr", "[::]:7313"))
	check("ENV_CONFLICT", append(pinned, "--public-origin", origin), "DF_PUBLIC_ORIGIN", origin, "DF3_PUBLIC_ORIGIN", other)
	check("ENV_CONFLICT", append(pinned, "--tailscale-owner", login), "DF_TAILSCALE_OWNER", login, "DF3_TAILSCALE_OWNER", login+" ")
	for _, prefix := range []string{"DF_", "DF3_"} {
		p, o := prefix+"PUBLIC_ORIGIN", prefix+"TAILSCALE_OWNER"
		check("BOOK_OPEN", pinned, p, origin, o, login)
		check(configFault, base, p, origin)
		check(configFault, base, o, login)
		check(configFault, append(pinned, "--public-origin", origin), p, other)
		check(configFault, append(pinned, "--public-origin", other), p, origin)
		check(configFault, append(pinned, "--tailscale-owner", login), o, login+" ")
		check(configFault, append(pinned, "--tailscale-owner", strings.ToUpper(login)), o, login)
		check("PUBLIC_ORIGIN", append(pinned, "--public-origin", origin), p, origin+"/")
		check("PUBLIC_ORIGIN", append(pinned, "--public-origin", origin+"/"), p, origin)
	}
}

func TestEnvCompatStrictAndServeCompat(t *testing.T) {
	t.Run("envCompatStrict_matrix", func(t *testing.T) {
		secA := rand.Text() + rand.Text()
		secB := rand.Text() + rand.Text()

		t.Setenv("DF_TEST_VAR", "")
		t.Setenv("DF3_TEST_VAR", "")
		if v, err := envCompatStrict("DF_TEST_VAR", "DF3_TEST_VAR"); err != nil || v != "" {
			t.Fatalf("empty: got (%q, %v)", v, err)
		}

		t.Setenv("DF_TEST_VAR", secA)
		t.Setenv("DF3_TEST_VAR", "")
		if v, err := envCompatStrict("DF_TEST_VAR", "DF3_TEST_VAR"); err != nil || v != secA {
			t.Fatalf("canonical-only: got (%q, %v)", v, err)
		}

		t.Setenv("DF_TEST_VAR", "")
		t.Setenv("DF3_TEST_VAR", secA)
		if v, err := envCompatStrict("DF_TEST_VAR", "DF3_TEST_VAR"); err != nil || v != secA {
			t.Fatalf("legacy-only: got (%q, %v)", v, err)
		}

		t.Setenv("DF_TEST_VAR", secA)
		t.Setenv("DF3_TEST_VAR", secA)
		if v, err := envCompatStrict("DF_TEST_VAR", "DF3_TEST_VAR"); err != nil || v != secA {
			t.Fatalf("equal: got (%q, %v)", v, err)
		}

		t.Setenv("DF_TEST_VAR", secA)
		t.Setenv("DF3_TEST_VAR", secB)
		v, err := envCompatStrict("DF_TEST_VAR", "DF3_TEST_VAR")
		if err == nil || !strings.Contains(err.Error(), "ENV_CONFLICT") || v != "" {
			t.Fatalf("divergent: expected ENV_CONFLICT, got (%q, %v)", v, err)
		}
		if strings.Contains(err.Error(), secA) || strings.Contains(err.Error(), secB) {
			t.Fatalf("secret leaked in envCompatStrict error: %v", err)
		}
	})

	t.Run("mergeEnvMachineKeys_matrix", func(t *testing.T) {
		secA := rand.Text() + rand.Text()
		secB := rand.Text() + rand.Text()
		secC := rand.Text() + rand.Text()

		if m, err := mergeEnvMachineKeys("", ""); err != nil || len(m) != 0 {
			t.Fatalf("empty: got (%v, %v)", m, err)
		}
		m, err := mergeEnvMachineKeys(`{"box-a":"`+secA+`"}`, "")
		if err != nil || m["box-a"] != secA || len(m) != 1 {
			t.Fatalf("canonical-only: got (%v, %v)", m, err)
		}
		m, err = mergeEnvMachineKeys("", `{"box-b":"`+secB+`"}`)
		if err != nil || m["box-b"] != secB || len(m) != 1 {
			t.Fatalf("legacy-only: got (%v, %v)", m, err)
		}
		m, err = mergeEnvMachineKeys(`{"box-a":"`+secA+`"}`, `{"box-a":"`+secA+`"}`)
		if err != nil || m["box-a"] != secA || len(m) != 1 {
			t.Fatalf("equal: got (%v, %v)", m, err)
		}
		m, err = mergeEnvMachineKeys(`{"box-a":"`+secA+`","box-c":"`+secC+`"}`, `{"box-b":"`+secB+`","box-c":"`+secC+`"}`)
		if err != nil || len(m) != 3 || m["box-a"] != secA || m["box-b"] != secB || m["box-c"] != secC {
			t.Fatalf("disjoint+equal merge: got (%v, %v)", m, err)
		}
		_, err = mergeEnvMachineKeys(`{"box-a":"`+secA+`"}`, `{"box-a":"`+secB+`"}`)
		if err == nil || !strings.Contains(err.Error(), "METER_KEYS") {
			t.Fatalf("divergent per-machine: expected METER_KEYS, got %v", err)
		}
		if strings.Contains(err.Error(), secA) || strings.Contains(err.Error(), secB) {
			t.Fatalf("secret leaked in METER_KEYS error: %v", err)
		}
		_, err = mergeEnvMachineKeys(`not-json`, "")
		if err == nil || !strings.Contains(err.Error(), "METER_KEYS") {
			t.Fatalf("invalid JSON: expected METER_KEYS, got %v", err)
		}
	})

	t.Run("serve_divergent_env_fail_closed", func(t *testing.T) {
		root := t.TempDir()
		dbPath := filepath.Join(root, "private", "book.db")
		b, err := book.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		b.Close()

		secA := rand.Text() + rand.Text()
		secB := rand.Text() + rand.Text()

		cases := []struct {
			name     string
			primary  string
			legacy   string
			valA     string
			valB     string
			wantCode string
		}{
			{"owner_key", "DF_OWNER_KEY", "DF3_OWNER_KEY", secA, secB, "ENV_CONFLICT"},
			{"mini_origin", "DF_MINI_ORIGIN", "DF3_MINI_ORIGIN", "https://mini-a.example.test", "https://mini-b.example.test", "ENV_CONFLICT"},
			{"public_origin", "DF_PUBLIC_ORIGIN", "DF3_PUBLIC_ORIGIN", "https://pub-a.example.test", "https://pub-b.example.test", "ENV_CONFLICT"},
			{"tailscale_owner", "DF_TAILSCALE_OWNER", "DF3_TAILSCALE_OWNER", "owner-a", "owner-b", "ENV_CONFLICT"},
			{"meter_keys_file", "DF_METER_KEYS_FILE", "DF3_METER_KEYS_FILE", filepath.Join(root, "a.json"), filepath.Join(root, "b.json"), "ENV_CONFLICT"},
			{"machine_keys_conflict", "DF_MACHINE_KEYS", "DF3_MACHINE_KEYS", `{"box-a":"` + secA + `"}`, `{"box-a":"` + secB + `"}`, "METER_KEYS"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearServeEnv(t)
				t.Setenv(tc.primary, tc.valA)
				t.Setenv(tc.legacy, tc.valB)
				err := run(t.Context(), []string{"serve", "--write", "--book", dbPath, "--addr", "127.0.0.1:17313"})
				if err == nil || !strings.Contains(err.Error(), tc.wantCode) {
					t.Fatalf("expected %s for %s, got %v", tc.wantCode, tc.name, err)
				}
				if strings.Contains(err.Error(), secA) || strings.Contains(err.Error(), secB) || strings.Contains(err.Error(), tc.valA) || strings.Contains(err.Error(), tc.valB) {
					t.Fatalf("value leaked in error for %s: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("serve_canonical_and_disjoint_machine_keys_live", func(t *testing.T) {
		clearServeEnv(t)
		root := t.TempDir()
		dbPath := filepath.Join(root, "private", "book.db")
		b, err := book.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		b.Close()

		ownerKey := rand.Text() + rand.Text()
		keyA := rand.Text() + rand.Text()
		keyB := rand.Text() + rand.Text()

		t.Setenv("DF_OWNER_KEY", ownerKey)
		t.Setenv("DF_MACHINE_KEYS", `{"box-a":"`+keyA+`"}`)
		t.Setenv("DF3_MACHINE_KEYS", `{"box-b":"`+keyB+`"}`)

		probeLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := probeLn.Addr().String()
		probeLn.Close()

		serveCtx, serveCancel := context.WithCancel(t.Context())
		serveErr := make(chan error, 1)
		go func() {
			serveErr <- run(serveCtx, []string{"serve", "--write", "--book", dbPath, "--addr", addr})
		}()
		defer func() {
			serveCancel()
			if err := <-serveErr; err != nil {
				t.Errorf("dfc serve exited with error: %v", err)
			}
		}()

		client := &http.Client{Timeout: 2 * time.Second}
		ready := false
		for range 50 {
			resp, err := client.Get("http://" + addr + "/healthz")
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					ready = true
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
		}
		if !ready {
			t.Fatal("dfc serve did not become ready")
		}

		// Both disjoint machines (from DF_MACHINE_KEYS and DF3_MACHINE_KEYS) must authenticate.
		now := time.Now().UnixMilli()
		for _, tc := range []struct {
			host string
			key  string
		}{
			{"box-a", keyA},
			{"box-b", keyB},
		} {
			sample := meter.Sample{
				Machine:   tc.host,
				Role:      "worker",
				Online:    true,
				At:        now,
				CPU:       12,
				Free:      2048,
				Total:     4096,
				Disk:      25,
				Heartbeat: now,
			}
			if err := meter.Send(t.Context(), "http://"+addr+"/api/sample", tc.key, sample); err != nil {
				t.Fatalf("meter.Send for %s failed: %v", tc.host, err)
			}
		}

		// Canonical DF_OWNER_KEY on loopback must show both authenticated machines.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/api/state?mode=live", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", "http://"+addr)
		req.Header.Set("Authorization", "Bearer "+ownerKey)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/state got %d, want 200", resp.StatusCode)
		}
		var snap api.Snapshot
		if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
			t.Fatal(err)
		}
		if snap.Hosts["box-a"] == nil || snap.Hosts["box-b"] == nil {
			t.Fatalf("expected both box-a and box-b in snapshot hosts, got %+v", snap.Hosts)
		}
	})
}

func TestRequestExistingOnly(t *testing.T) {
	root := t.TempDir()

	// 1. Missing Book and missing parent dir must fail closed with BOOK_OPEN without creating anything.
	missingDir := filepath.Join(root, "never-created")
	missingDB := filepath.Join(missingDir, "book.db")
	err := run(t.Context(), []string{
		"request", "--write", "--existing-only",
		"--book", missingDB,
		"--project", "darkfactory",
		"--text", "Should not create book",
		"--outcome", "Fail closed",
	})
	if err == nil || !strings.Contains(err.Error(), "BOOK_OPEN") {
		t.Fatalf("expected BOOK_OPEN for missing Book with --existing-only, got %v", err)
	}
	if _, statErr := os.Lstat(missingDB); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("missing book.db should not exist, got %v", statErr)
	}
	if _, statErr := os.Lstat(missingDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("missing parent dir should not be created, got %v", statErr)
	}

	// 2. Empty uninitialized 0600 file in 0700 dir must fail closed without initializing book_events.
	uninitDir := filepath.Join(root, "uninit")
	if err := os.MkdirAll(uninitDir, 0700); err != nil {
		t.Fatal(err)
	}
	uninitDB := filepath.Join(uninitDir, "book.db")
	if err := os.WriteFile(uninitDB, nil, 0600); err != nil {
		t.Fatal(err)
	}
	err = run(t.Context(), []string{
		"request", "--write", "--existing-only",
		"--book", uninitDB,
		"--project", "darkfactory",
		"--text", "Should not initialize",
		"--outcome", "Fail closed",
	})
	if err == nil || !strings.Contains(err.Error(), "BOOK_OPEN") {
		t.Fatalf("expected BOOK_OPEN for uninitialized file, got %v", err)
	}
	if fi, statErr := os.Lstat(uninitDB); statErr != nil || fi.Size() != 0 {
		t.Fatalf("expected uninitialized file to remain 0 bytes, got size=%v err=%v", fi, statErr)
	}

	// 3. Valid initialized Book succeeds with --existing-only and records the request.
	liveDir := filepath.Join(root, "live")
	liveDB := filepath.Join(liveDir, "book.db")
	b, err := book.Open(liveDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		return nil
	}); err != nil {
		b.Close()
		t.Fatal(err)
	}
	b.Close()

	if err := run(t.Context(), []string{
		"request", "--write", "--existing-only",
		"--book", liveDB,
		"--project", "darkfactory",
		"--text", "Add existing-only safety",
		"--outcome", "Request recorded in existing Book",
	}); err != nil {
		t.Fatalf("request --existing-only on valid Book failed: %v", err)
	}
	b, err = book.OpenExisting(liveDB)
	if err != nil {
		t.Fatal(err)
	}
	st, err := b.View(0)
	b.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Requests) != 1 {
		t.Fatalf("expected 1 request in Book, got %d", len(st.Requests))
	}

	// 4. --existing-only is rejected on unsupported commands and when combined with --demo.
	for _, args := range [][]string{
		{"serve", "--existing-only", "--book", liveDB},
		{"snapshot", "--existing-only", "--book", liveDB},
		{"request", "--write", "--existing-only", "--demo", "--project", "darkfactory", "--text", "a", "--outcome", "b"},
	} {
		if err := run(t.Context(), args); err == nil || !strings.Contains(err.Error(), "CLI_MODE") {
			t.Fatalf("expected CLI_MODE for args %v, got %v", args, err)
		}
	}
}

func TestStatusExistingOnlyReadOnlyAndGuards(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(stateDir, "book.db")

	// Seed a real 0600 Book inside a 0700 directory and keep the writer handle open so
	// readable WAL sidecars (-wal/-shm) exist on disk while status reads read-only.
	b, err := book.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		_, rErr := x.Intake("darkfactory", "Verify status read-only", "Expected head returned", "test", 1)
		return rErr
	}); err != nil {
		b.Close()
		t.Fatal(err)
	}

	// Query the expected head hash and seq directly from book_events.
	readExpectedHead := func(path string) (int, string) {
		t.Helper()
		db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=query_only(1)")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var seq int
		var head string
		if err := db.QueryRow("SELECT seq, sha256 FROM book_events ORDER BY seq DESC LIMIT 1").Scan(&seq, &head); err != nil {
			t.Fatal(err)
		}
		return seq, head
	}
	wantSeq, wantHead := readExpectedHead(dbPath)

	type fileSnap struct {
		size  int64
		mtime time.Time
		hash  string
	}
	snapshotDir := func(dir string) map[string]fileSnap {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		out := make(map[string]fileSnap, len(entries))
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			fi, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(raw)
			out[e.Name()] = fileSnap{size: fi.Size(), mtime: fi.ModTime(), hash: hex.EncodeToString(sum[:])}
		}
		return out
	}

	// (a) Positive test: valid 0600 Book inside 0700 dir with active WAL sidecars;
	// assert expected head/seq and zero writes on both --existing-only and plain status.
	before := snapshotDir(stateDir)
	if _, hasWAL := before["book.db-wal"]; !hasWAL {
		b.Close()
		t.Fatalf("expected active WAL sidecar book.db-wal in fixture, found %v", before)
	}

	// Make directory temporarily read-only (0500) with readable 0600 Book and WAL sidecars
	// to prove status never creates files or writes to the directory.
	if err := os.Chmod(stateDir, 0500); err != nil {
		b.Close()
		t.Fatal(err)
	}
	defer os.Chmod(stateDir, 0700)

	for _, args := range [][]string{
		{"status", "--book", dbPath, "--existing-only", "--json"},
		{"status", "--book", dbPath, "--json"},
	} {
		var out bytes.Buffer
		if err := runWithOut(t.Context(), args, &out); err != nil {
			t.Fatalf("status %v on read-only dir with WAL failed: %v", args, err)
		}
		var payload struct {
			Seq      int    `json:"seq"`
			Head     string `json:"head"`
			Projects []any  `json:"projects"`
			Requests []any  `json:"requests"`
		}
		if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
			t.Fatalf("invalid status JSON %q: %v", out.String(), err)
		}
		if payload.Seq != wantSeq || payload.Head != wantHead {
			t.Fatalf("status %v mismatch: got seq=%d head=%q, want seq=%d head=%q", args, payload.Seq, payload.Head, wantSeq, wantHead)
		}
		if len(payload.Projects) != 1 || len(payload.Requests) != 1 {
			t.Fatalf("status %v unexpected counts: projects=%d requests=%d", args, len(payload.Projects), len(payload.Requests))
		}
	}

	after := snapshotDir(stateDir)
	beforeNames := make([]string, 0, len(before))
	for k := range before {
		beforeNames = append(beforeNames, k)
	}
	afterNames := make([]string, 0, len(after))
	for k := range after {
		afterNames = append(afterNames, k)
	}
	slices.Sort(beforeNames)
	slices.Sort(afterNames)
	if !slices.Equal(beforeNames, afterNames) {
		t.Fatalf("status altered directory entries: before=%v after=%v", beforeNames, afterNames)
	}
	for _, name := range beforeNames {
		if before[name].size != after[name].size || !before[name].mtime.Equal(after[name].mtime) || before[name].hash != after[name].hash {
			t.Fatalf("status modified %s: before=%+v after=%+v", name, before[name], after[name])
		}
	}

	// Restore 0700 dir and close writer handle cleanly for negative guard tests.
	if err := os.Chmod(stateDir, 0700); err != nil {
		b.Close()
		t.Fatal(err)
	}
	b.Close()

	// (b) Negative test: 0400 file MUST be rejected with STATUS_BOOK (preserving exact 0600 guard).
	if err := os.Chmod(dbPath, 0400); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dbPath, 0600)
	for _, args := range [][]string{
		{"status", "--book", dbPath, "--existing-only", "--json"},
		{"status", "--book", dbPath, "--json"},
	} {
		var out bytes.Buffer
		err := runWithOut(t.Context(), args, &out)
		if err == nil || !strings.Contains(err.Error(), "STATUS_BOOK") {
			t.Fatalf("expected STATUS_BOOK for 0400 Book (%v), got %v", args, err)
		}
	}
	if err := os.Chmod(dbPath, 0600); err != nil {
		t.Fatal(err)
	}

	// (c) Negative test: missing Book fails without creating any file or directory.
	missingDir := filepath.Join(root, "absent-status")
	missingDB := filepath.Join(missingDir, "book.db")
	for _, args := range [][]string{
		{"status", "--book", missingDB, "--existing-only", "--json"},
		{"status", "--book", missingDB, "--json"},
	} {
		var out bytes.Buffer
		err := runWithOut(t.Context(), args, &out)
		if err == nil || !strings.Contains(err.Error(), "STATUS_BOOK") {
			t.Fatalf("expected STATUS_BOOK for missing Book (%v), got %v", args, err)
		}
	}
	if _, statErr := os.Lstat(missingDB); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("status created missing book.db: %v", statErr)
	}
	if _, statErr := os.Lstat(missingDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("status created missing parent dir: %v", statErr)
	}

	// (d) Negative test: corrupt hash chain fails closed with STATUS_CHAIN.
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec("DROP TRIGGER IF EXISTS immutable"); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	if _, err := rawDB.Exec("UPDATE book_events SET sha256 = 'deadbeef' WHERE seq = ?", wantSeq); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()
	if err := os.Chmod(dbPath, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"status", "--book", dbPath, "--existing-only", "--json"},
		{"status", "--book", dbPath, "--json"},
	} {
		var out bytes.Buffer
		err := runWithOut(t.Context(), args, &out)
		if err == nil || !strings.Contains(err.Error(), "STATUS_CHAIN") {
			t.Fatalf("expected STATUS_CHAIN for corrupt chain (%v), got %v", args, err)
		}
	}
}
