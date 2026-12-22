package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"df3/internal/book"
	"df3/internal/demo"
	"df3/internal/htmlsnap"
	"df3/internal/notify"
	"df3/internal/scorecard"
	"df3/internal/telemetry"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

func TestPWAStatic(t *testing.T) {
	app := Server{Host: "127.0.0.1:17313", Assets: fstest.MapFS{
		"index.html":           {Data: []byte("<html></html>")},
		"manifest.webmanifest": {Data: []byte("{}")},
		"sw.js":                {Data: []byte("self.skipWaiting()")},
		"icons/icon-192.png":   {Data: []byte("icon")},
		"assets/app.js":        {Data: []byte("export {}")},
		"other.js":             {Data: []byte("not public")},
	}}
	for _, path := range []string{"/", "/manifest.webmanifest", "/sw.js", "/icons/icon-192.png", "/assets/app.js"} {
		for _, tc := range []struct {
			method, host, origin, site string
			want                       int
		}{
			{"GET", app.Host, "http://" + app.Host, "same-origin", 200},
			{"HEAD", app.Host, "", "same-origin", 200},
			{"GET", app.Host, "", "cross-site", 403},
			{"GET", app.Host, "https://other.test", "same-origin", 403},
			{"HEAD", "other.test", "", "same-origin", 403},
			{"POST", app.Host, "", "same-origin", 404},
		} {
			r := httptest.NewRequest(tc.method, path, nil)
			r.Host = tc.host
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("Sec-Fetch-Site", tc.site)
			w := httptest.NewRecorder()
			app.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Errorf("%s %s %s %s: got %d, want %d", tc.method, path, tc.host, tc.site, w.Code, tc.want)
			}
			if w.Code != http.StatusOK {
				continue
			}
			h := w.Header()
			if !strings.Contains(h.Get("Content-Security-Policy"), "manifest-src 'self'; worker-src 'self';") ||
				(tc.method == "HEAD") != (w.Body.Len() == 0) ||
				path == "/manifest.webmanifest" && h.Get("Content-Type") != "application/manifest+json; charset=utf-8" ||
				path == "/sw.js" && (h.Get("Content-Type") != "application/javascript; charset=utf-8" || h.Get("Cache-Control") != "no-cache") {
				t.Errorf("%s %s: headers %v, body length %d", tc.method, path, h, w.Body.Len())
			}
		}
	}
	for _, path := range []string{"/other.js", "/index.html", "/icons-missing.png", "/miniapp/other.js"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = app.Host
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", path, w.Code)
		}
	}
}

func TestMiniOrigin(t *testing.T) {
	const origin = "https://mini.example.test"
	for _, bad := range []string{"", "http://mini.example.test", "https://", "https://*.test", "https://a..test", "https://u@" + "mini.example.test", origin + "/", origin + "?", origin + "#", origin + ":65536", origin + ":"} {
		if ValidMiniOrigin(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	if !ValidMiniOrigin(origin + ":8443") {
		t.Fatal("explicit HTTPS port")
	}
	b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	app := Server{Host: "127.0.0.1:7315", MiniOnly: true, MiniOrigin: origin, Live: b, Owner: 1, Token: "1:" + rand.Text(),
		Assets: fstest.MapFS{"assets/app.js": {Data: []byte("export {}")}, "assets/app.css": {Data: []byte("body{}")}}}
	mac := func(key []byte, text string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(text))
		return h.Sum(nil)
	}
	now := time.Now().Unix()
	user := `{"id":1}`
	signature := mac(mac([]byte("WebAppData"), app.Token), fmt.Sprintf("auth_date=%d\nuser=%s", now, user))
	auth := fmt.Sprintf("tma auth_date=%d&user=%s&hash=%x", now, url.QueryEscape(user), signature)
	for _, tc := range []struct {
		path, origin, auth string
		code               int
	}{
		{"/miniapp/assets/app.js", origin, "", 200},
		{"/miniapp/assets/app.css", origin, "", 200},
		{"/miniapp/api/state", origin, auth, 200},
		{"/miniapp/api/state", origin, "", 403},
		{"/miniapp/api/state", origin + ".other", auth, 403},
		{"/miniapp/assets/app.js", "https://other.test", "", 403},
		{"/assets/app.js", origin, "", 403},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Host = app.Host
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Authorization", tc.auth)
		app.MiniOnly = strings.HasPrefix(tc.path, "/miniapp/")
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Errorf("%s %s got %d, want %d", tc.path, tc.origin, w.Code, tc.code)
		}
	}
}

func TestReplayEveryView(t *testing.T) {
	b, e := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	if e = demo.Seed(b); e != nil {
		t.Fatal(e)
	}
	live, e := b.View(0)
	if e != nil {
		t.Fatal(e)
	}
	if len(live.Tasks) != 14 || len(live.History) != 37 {
		t.Fatal("seed")
	}
	for n, m := range live.History {
		view := func() Snapshot {
			s, e := b.View(m.At)
			if e != nil {
				t.Fatal(e)
			}
			return Project(s, m.At, m.At-86400000, true, false)
		}
		a := view()
		if len(a.History) != n+1 || !reflect.DeepEqual(a.History, live.History[:n+1]) || !reflect.DeepEqual(a, view()) {
			t.Fatalf("prefix %d", n)
		}
		for _, r := range a.Runs {
			if r.Start > m.At || r.End > m.At {
				t.Fatal("future run")
			}
		}
		for _, p := range a.Proofs {
			if p.At > m.At {
				t.Fatal("future proof")
			}
		}
		for _, h := range a.Hosts {
			if h != nil && h.At > m.At {
				t.Fatal("future sample")
			}
		}
		if a.Diagnostics.Work+a.Diagnostics.Check+a.Diagnostics.Both+a.Diagnostics.Rework+a.Diagnostics.Wait > m.At-live.History[0].At {
			t.Fatal("overlap")
		}
		if n < 30 && a.Tasks["T11"].Verified != "" {
			t.Fatal("future release")
		}
	}
}
func TestIngress(t *testing.T) {
	b, e := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	if e = demo.Seed(b); e != nil {
		t.Fatal(e)
	}
	app := Server{Host: "127.0.0.1:7313", Demo: b, Live: b, Write: true, Secret: rand.Text() + rand.Text()}
	body := `{"Project":"sound","Text":"demo","Outcome":"ready"}`
	for _, v := range []struct {
		path, body, origin string
		auth               bool
		code               int
	}{{"/api/state?mode=live", "", "", false, 403}, {"/api/request", body, "", false, 403}, {"/api/request", body, "https://invalid", true, 403}, {"/api/request?mode=mistake", body, "", true, 403}, {"/api/request?at=", body, "", true, 403}, {"/api/request", body + "{}", "", true, 403}, {"/api/request", body + strings.Repeat(" ", 65536), "", true, 403}, {"/api/request", `{"Text":"1","text":"2","Project":"sound","Outcome":"ok"}`, "", true, 403}, {"/miniapp/api/request", body, "", true, 403}, {"/api/request", body, "", true, 204}, {"/api/state?at=bad", "", "", true, 403}, {"/api/state", "", "", false, 200}} {
		method := http.MethodGet
		if v.body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, v.path, strings.NewReader(v.body))
		r.Host = app.Host
		r.Header.Set("Content-Type", "application/json")
		if v.auth {
			r.Header.Set("Authorization", "Bearer "+app.Secret)
		}
		r.Header.Set("Origin", v.origin)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != v.code || !strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'self'; style-src 'self'") {
			t.Fatal(v.path, w.Code)
		}
		if strings.Contains(w.Body.String(), app.Secret) || strings.Contains(w.Body.String(), "Leases") {
			t.Fatal("leak")
		}
	}
	s, _ := b.View(0)
	if s.History[len(s.History)-1].At-s.History[0].At != 2160001 {
		t.Fatal("virtual clock")
	}
	app.MiniOnly = true
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/api/state", nil)
	r.Host = app.Host
	app.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("router escape")
	}
}
func TestOffline(t *testing.T) {
	s := book.State{Tasks: map[string]book.Task{"a": {Title: "<script>alert(1)</script>"}, "b": {Title: "https://example.invalid"}, "c": {Title: "token=" + rand.Text()}, "d": {Title: "javascript:alert(1)"}}}
	var b strings.Builder
	if e := htmlsnap.Render(&b, s, time.Now().UnixMilli()); e != nil {
		t.Fatal(e)
	}
	for _, x := range []string{"<script", "token=", "https:", "javascript:"} {
		if strings.Contains(b.String(), x) {
			t.Fatal("unsafe snapshot")
		}
	}
	if !strings.Contains(b.String(), "&lt;script&gt;") {
		t.Fatal("escaping")
	}
}

func TestIngressProfiles(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Change(1, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "sound", Name: "Sound", Rank: 1, Slots: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	app := Server{Host: "127.0.0.1:7313", Live: b, Write: true, Secret: rand.Text() + rand.Text()}
	send := func(body string) int {
		r := httptest.NewRequest(http.MethodPost, "/api/request?mode=live", strings.NewReader(body))
		r.Host = app.Host
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+app.Secret)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		return w.Code
	}
	if code := send(`{"Project":"sound","Text":"Hardened","Outcome":"Green","Profile":"hardened"}`); code != 204 {
		t.Fatalf("valid profile got %d, want 204", code)
	}
	if code := send(`{"Project":"sound","Text":"Bad","Outcome":"Green","Profile":"turbo"}`); code != 403 {
		t.Fatalf("invalid profile got %d, want 403", code)
	}
	s, _ := b.View(0)
	if s.Requests["R1"].Profile != book.ProfileHardened || len(s.Requests) != 1 {
		t.Fatalf("unexpected persisted request: %+v", s.Requests)
	}
}

func TestHeadRootAndHealthz(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	app := Server{
		Host:   "127.0.0.1:7313",
		Live:   b,
		Assets: fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>df3</title>")}},
	}
	for _, tc := range []struct {
		method, path string
		miniOnly     bool
		code         int
	}{
		{http.MethodHead, "/", false, http.StatusOK},
		{http.MethodGet, "/", false, http.StatusOK},
		{http.MethodGet, "/healthz", false, http.StatusOK},
		{http.MethodHead, "/healthz", false, http.StatusOK},
		{http.MethodPost, "/healthz", false, http.StatusNotFound},
		{http.MethodGet, "/healthz", true, http.StatusForbidden},
	} {
		app.MiniOnly = tc.miniOnly
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Host = app.Host
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Errorf("%s %s (miniOnly=%v) got %d, want %d", tc.method, tc.path, tc.miniOnly, w.Code, tc.code)
		}
		if tc.code == http.StatusOK && !strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'self'") {
			t.Errorf("%s %s missing strict CSP header", tc.method, tc.path)
		}
	}
}

func TestStateAuthWarningsMemGuardsAndStatusSince(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	nowMs := time.Now().UnixMilli()
	if err := b.Change(nowMs-5000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		x.Put(book.Task{ID: "T01", Project: "darkfactory", Title: "Queue check", Role: "worker", Priority: 1, Status: "queued", Created: nowMs - 5000, Branch: "df3/T01"})
		x.Put(book.Sample{ID: "cloud-worker:1", Machine: "cloud-worker", Role: "worker", At: nowMs - 2000, Heartbeat: nowMs - 2000, Online: true, Free: 900, Total: 32000, CPU: 45, Disk: 30, Runs: map[string]book.Usage{}})
		x.Put(book.Queue{ID: "q1", At: nowMs - 2000, Slots: 2, Free: 900, SlotMiB: 1536, Quota: map[string]int{"codex/gpt-6.3-astra": 100}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	secret := rand.Text() + rand.Text()
	app := Server{
		Host:   "127.0.0.1:7313",
		Live:   b,
		Secret: secret,
		AuthProbe: func(now time.Time) []telemetry.AuthWarning {
			return []telemetry.AuthWarning{
				{
					Provider:   "codex",
					Severity:   "warn",
					Code:       "AUTH_EXPIRING_SOON",
					ExpiresAt:  now.Add(12 * time.Hour).UnixMilli(),
					RemainingS: 12 * 3600,
					HasRefresh: true,
					CheckedAt:  now.UnixMilli(),
					Message:    "Доступ Codex истекает через 12 ч",
				},
			}
		},
	}

	r := httptest.NewRequest(http.MethodGet, "/api/state?mode=live", nil)
	r.Host = app.Host
	r.Header.Set("Authorization", "Bearer "+secret)
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/state got %d: %s", w.Code, w.Body.String())
	}
	var snap Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if len(snap.AuthWarnings) != 1 || snap.AuthWarnings[0].Provider != "codex" || snap.AuthWarnings[0].Code != "AUTH_EXPIRING_SOON" {
		t.Fatalf("unexpected auth_warnings: %+v", snap.AuthWarnings)
	}
	if len(snap.MemGuards) != 1 || snap.MemGuards[0].Machine != "cloud-worker" || snap.MemGuards[0].Severity != "crit" {
		t.Fatalf("unexpected mem_guards: %+v", snap.MemGuards)
	}
	if snap.StatusSince["T01"] != nowMs-5000 {
		t.Fatalf("unexpected status_since for T01: got %d want %d", snap.StatusSince["T01"], nowMs-5000)
	}
}

func TestPublicOrigin(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Change(1, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "sound", Name: "Sound", Rank: 1, Slots: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	const publicHost = "worker.example.test:7313"
	const publicOrigin = "https://" + publicHost
	secret := rand.Text() + rand.Text()
	app := Server{
		Host:         "127.0.0.1:7313",
		PublicOrigin: publicOrigin,
		Live:         b,
		Write:        true,
		Secret:       secret,
		Assets: fstest.MapFS{
			"index.html":    {Data: []byte("<!doctype html><title>df3</title>")},
			"assets/app.js": {Data: []byte("export const ok = true;")},
		},
	}

	reqBody := `{"Project":"sound","Text":"Tailscale request","Outcome":"Green"}`
	for _, tc := range []struct {
		name     string
		method   string
		path     string
		host     string
		origin   string
		auth     bool
		site     string
		mode     string
		dest     string
		body     string
		wantCode int
	}{
		{name: "public GET /", method: http.MethodGet, path: "/", host: publicHost, wantCode: http.StatusOK},
		{name: "public GET /assets/app.js", method: http.MethodGet, path: "/assets/app.js", host: publicHost, site: "same-origin", wantCode: http.StatusOK},
		{name: "public GET / cross-site navigate (empty dest)", method: http.MethodGet, path: "/", host: publicHost, site: "cross-site", mode: "navigate", wantCode: http.StatusOK},
		{name: "public GET / cross-site navigate document", method: http.MethodGet, path: "/", host: publicHost, site: "cross-site", mode: "navigate", dest: "document", wantCode: http.StatusOK},
		{name: "public GET / cross-site iframe denied", method: http.MethodGet, path: "/", host: publicHost, site: "cross-site", mode: "navigate", dest: "iframe", wantCode: http.StatusForbidden},
		{name: "public GET / cross-site non-navigate denied", method: http.MethodGet, path: "/", host: publicHost, site: "cross-site", mode: "cors", wantCode: http.StatusForbidden},
		{name: "public GET /assets cross-site denied", method: http.MethodGet, path: "/assets/app.js", host: publicHost, site: "cross-site", mode: "navigate", wantCode: http.StatusForbidden},
		{name: "public GET /api/state?mode=live with bearer + origin", method: http.MethodGet, path: "/api/state?mode=live", host: publicHost, origin: publicOrigin, auth: true, site: "same-origin", wantCode: http.StatusOK},
		{name: "public GET /api/state?mode=live without bearer denied", method: http.MethodGet, path: "/api/state?mode=live", host: publicHost, origin: publicOrigin, auth: false, wantCode: http.StatusForbidden},
		{name: "public GET /api/state?mode=live cross-site denied", method: http.MethodGet, path: "/api/state?mode=live", host: publicHost, origin: publicOrigin, auth: true, site: "cross-site", mode: "navigate", wantCode: http.StatusForbidden},
		{name: "public POST /api/request with bearer + matching origin", method: http.MethodPost, path: "/api/request?mode=live", host: publicHost, origin: publicOrigin, auth: true, site: "same-origin", body: reqBody, wantCode: http.StatusNoContent},
		{name: "public POST /api/request with wrong origin denied", method: http.MethodPost, path: "/api/request?mode=live", host: publicHost, origin: "https://evil.example.test", auth: true, body: reqBody, wantCode: http.StatusForbidden},
		{name: "public POST /api/request cross-site denied", method: http.MethodPost, path: "/api/request?mode=live", host: publicHost, origin: publicOrigin, auth: true, site: "cross-site", mode: "navigate", body: reqBody, wantCode: http.StatusForbidden},
		{name: "wrong Host header denied", method: http.MethodGet, path: "/", host: "evil.example.test:7313", wantCode: http.StatusForbidden},
		{name: "public Host cannot hit /miniapp/", method: http.MethodGet, path: "/miniapp/", host: publicHost, wantCode: http.StatusForbidden},
		{name: "loopback Host still works", method: http.MethodGet, path: "/api/state?mode=live", host: app.Host, origin: "http://" + app.Host, auth: true, wantCode: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bodyReader *strings.Reader
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
			} else {
				bodyReader = strings.NewReader("")
			}
			r := httptest.NewRequest(tc.method, tc.path, bodyReader)
			r.Host = tc.host
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.auth {
				r.Header.Set("Authorization", "Bearer "+secret)
			}
			if tc.site != "" {
				r.Header.Set("Sec-Fetch-Site", tc.site)
			}
			if tc.mode != "" {
				r.Header.Set("Sec-Fetch-Mode", tc.mode)
			}
			if tc.dest != "" {
				r.Header.Set("Sec-Fetch-Dest", tc.dest)
			}
			if tc.method == http.MethodPost {
				r.Header.Set("Content-Type", "application/json")
			}
			w := httptest.NewRecorder()
			app.ServeHTTP(w, r)
			if w.Code != tc.wantCode {
				t.Fatalf("got %d, want %d (body=%q)", w.Code, tc.wantCode, w.Body.String())
			}
			if !strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'self'") {
				t.Fatalf("missing strict CSP header")
			}
			if w.Header().Get("Referrer-Policy") != "no-referrer" {
				t.Fatalf("missing Referrer-Policy header")
			}
		})
	}

	// Invalid PublicOrigin fails closed even if configured directly on Server struct.
	for _, badOrigin := range []string{"http://worker.example.test:7313", "https://worker.example.test:7313/", "https://user@worker.example.test:7313"} {
		badApp := app
		badApp.PublicOrigin = badOrigin
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = publicHost
		w := httptest.NewRecorder()
		badApp.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("invalid PublicOrigin %q accepted with status %d", badOrigin, w.Code)
		}
	}
}

func TestPublicOriginCanonicalization(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	secret := rand.Text() + rand.Text()
	baseApp := Server{
		Host:   "127.0.0.1:7313",
		Live:   b,
		Write:  true,
		Secret: secret,
		Assets: fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>df3</title>")}},
	}

	for _, tc := range []struct {
		name         string
		publicOrigin string
		reqHost      string
		reqOrigin    string
		wantCode     int
	}{
		{
			name:         "uppercase DNS + explicit :443 matches normalized browser Host/Origin",
			publicOrigin: "https://Worker.Example.TEST:443",
			reqHost:      "worker.example.test",
			reqOrigin:    "https://worker.example.test",
			wantCode:     http.StatusOK,
		},
		{
			name:         "lowercase DNS without port matches incoming uppercase Host/Origin with :443",
			publicOrigin: "https://worker.example.test",
			reqHost:      "WORKER.EXAMPLE.TEST:443",
			reqOrigin:    "https://WORKER.EXAMPLE.TEST:443",
			wantCode:     http.StatusOK,
		},
		{
			name:         "uppercase DNS with custom port matches lowercase browser Host/Origin",
			publicOrigin: "https://Worker.Example.TEST:7313",
			reqHost:      "worker.example.test:7313",
			reqOrigin:    "https://worker.example.test:7313",
			wantCode:     http.StatusOK,
		},
		{
			name:         "uncompressed uppercase IPv6 + :443 matches compressed browser Host/Origin",
			publicOrigin: "https://[2001:0DB8:0000:0000:0000:0000:0000:0001]:443",
			reqHost:      "[2001:db8::1]",
			reqOrigin:    "https://[2001:db8::1]",
			wantCode:     http.StatusOK,
		},
		{
			name:         "uncompressed IPv6 with custom port matches compressed browser Host/Origin",
			publicOrigin: "https://[FD7A:115C:A1E0:0000:0000:0000:0000:0001]:7313",
			reqHost:      "[fd7a:115c:a1e0::1]:7313",
			reqOrigin:    "https://[fd7a:115c:a1e0::1]:7313",
			wantCode:     http.StatusOK,
		},
		{
			name:         "mismatched port still denied",
			publicOrigin: "https://Worker.Example.TEST:443",
			reqHost:      "worker.example.test:7313",
			reqOrigin:    "https://worker.example.test:7313",
			wantCode:     http.StatusForbidden,
		},
		{
			name:         "cleartext http Origin still denied",
			publicOrigin: "https://Worker.Example.TEST:443",
			reqHost:      "worker.example.test",
			reqOrigin:    "http://worker.example.test",
			wantCode:     http.StatusForbidden,
		},
		{
			name:         "different IPv6 address denied",
			publicOrigin: "https://[2001:0db8::1]:443",
			reqHost:      "[2001:db8::2]",
			reqOrigin:    "https://[2001:db8::2]",
			wantCode:     http.StatusForbidden,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := baseApp
			app.PublicOrigin = tc.publicOrigin
			r := httptest.NewRequest(http.MethodGet, "/api/state?mode=live", nil)
			r.Host = tc.reqHost
			r.Header.Set("Origin", tc.reqOrigin)
			r.Header.Set("Authorization", "Bearer "+secret)
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			w := httptest.NewRecorder()
			app.ServeHTTP(w, r)
			if w.Code != tc.wantCode {
				t.Fatalf("got %d, want %d (body=%q)", w.Code, tc.wantCode, w.Body.String())
			}
		})
	}
}

func TestSecFetchSiteMultiValueAndMultiHeader(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const publicHost = "worker.example.test:7313"
	const publicOrigin = "https://" + publicHost
	secret := rand.Text() + rand.Text()
	app := Server{
		Host:         "127.0.0.1:7313",
		PublicOrigin: publicOrigin,
		Live:         b,
		Write:        true,
		Secret:       secret,
		Assets:       fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>df3</title>")}},
	}

	for _, tc := range []struct {
		name     string
		method   string
		path     string
		sites    []string
		mode     string
		dest     string
		wantCode int
	}{
		{
			name:     "comma-joined same-origin, cross-site denied on /api/state",
			method:   http.MethodGet,
			path:     "/api/state?mode=live",
			sites:    []string{"same-origin, cross-site"},
			wantCode: http.StatusForbidden,
		},
		{
			name:     "comma-joined uppercase CROSS-SITE denied on /api/state",
			method:   http.MethodGet,
			path:     "/api/state?mode=live",
			sites:    []string{"same-site, CROSS-SITE"},
			wantCode: http.StatusForbidden,
		},
		{
			name:     "multi-header Sec-Fetch-Site denied on /api/state",
			method:   http.MethodGet,
			path:     "/api/state?mode=live",
			sites:    []string{"same-origin", "cross-site"},
			wantCode: http.StatusForbidden,
		},
		{
			name:     "duplicate same-origin Sec-Fetch-Site headers denied on /api/state",
			method:   http.MethodGet,
			path:     "/api/state?mode=live",
			sites:    []string{"same-origin", "same-origin"},
			wantCode: http.StatusForbidden,
		},
		{
			name:     "multi-header Sec-Fetch-Site denied even on GET / navigate",
			method:   http.MethodGet,
			path:     "/",
			sites:    []string{"same-origin", "cross-site"},
			mode:     "navigate",
			dest:     "document",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "comma-joined cross-site denied on GET / non-navigate",
			method:   http.MethodGet,
			path:     "/",
			sites:    []string{"same-origin, cross-site"},
			mode:     "cors",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "comma-joined cross-site denied on GET / iframe dest",
			method:   http.MethodGet,
			path:     "/",
			sites:    []string{"same-origin, cross-site"},
			mode:     "navigate",
			dest:     "document, iframe",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "comma-joined cross-site allowed ONLY on safe top-level GET / navigate document",
			method:   http.MethodGet,
			path:     "/",
			sites:    []string{"same-origin, cross-site"},
			mode:     "navigate",
			dest:     "document",
			wantCode: http.StatusOK,
		},
		{
			name:     "single same-origin allowed on /api/state with bearer",
			method:   http.MethodGet,
			path:     "/api/state?mode=live",
			sites:    []string{"same-origin"},
			wantCode: http.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Host = publicHost
			r.Header.Set("Origin", publicOrigin)
			r.Header.Set("Authorization", "Bearer "+secret)
			for _, site := range tc.sites {
				r.Header.Add("Sec-Fetch-Site", site)
			}
			if tc.mode != "" {
				r.Header.Set("Sec-Fetch-Mode", tc.mode)
			}
			if tc.dest != "" {
				r.Header.Set("Sec-Fetch-Dest", tc.dest)
			}
			w := httptest.NewRecorder()
			app.ServeHTTP(w, r)
			if w.Code != tc.wantCode {
				t.Fatalf("got %d, want %d (body=%q)", w.Code, tc.wantCode, w.Body.String())
			}
		})
	}
}

func TestTailscaleOwnerAuthOverPublicOrigin(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0700)
	live, err := book.Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	srv := Server{
		Host:           "127.0.0.1:7313",
		PublicOrigin:   "https://worker.example.ts.net:7313",
		TailscaleOwner: "owner@example.test",
		Live:           live,
		Write:          true,
		Secret:         "0123456789abcdef0123456789abcdef",
	}

	req := httptest.NewRequest(http.MethodGet, "/api/state?mode=live", nil)
	req.Host = "worker.example.ts.net:7313"
	req.Header.Set("Tailscale-User-Login", "Owner@Example.Test")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 with matching Tailscale-User-Login, got %d", w.Code)
	}

	reqWrong := httptest.NewRequest(http.MethodGet, "/api/state?mode=live", nil)
	reqWrong.Host = "worker.example.ts.net:7313"
	reqWrong.Header.Set("Tailscale-User-Login", "stranger@example.test")
	wWrong := httptest.NewRecorder()
	srv.ServeHTTP(wWrong, reqWrong)
	if wWrong.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong Tailscale user, got %d", wWrong.Code)
	}

	reqMulti := httptest.NewRequest(http.MethodGet, "/api/state?mode=live", nil)
	reqMulti.Host = "worker.example.ts.net:7313"
	reqMulti.Header.Add("Tailscale-User-Login", "owner@example.test")
	reqMulti.Header.Add("Tailscale-User-Login", "owner@example.test")
	wMulti := httptest.NewRecorder()
	srv.ServeHTTP(wMulti, reqMulti)
	if wMulti.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for multi-header Tailscale-User-Login, got %d", wMulti.Code)
	}

	reqLoop := httptest.NewRequest(http.MethodGet, "/api/state?mode=live", nil)
	reqLoop.Host = "127.0.0.1:7313"
	reqLoop.Header.Set("Tailscale-User-Login", "owner@example.test")
	wLoop := httptest.NewRecorder()
	srv.ServeHTTP(wLoop, reqLoop)
	if wLoop.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on loopback Host without Bearer, got %d", wLoop.Code)
	}

	reqCS := httptest.NewRequest(http.MethodGet, "/api/state?mode=live", nil)
	reqCS.Host = "worker.example.ts.net:7313"
	reqCS.Header.Set("Tailscale-User-Login", "owner@example.test")
	reqCS.Header.Set("Sec-Fetch-Site", "cross-site")
	wCS := httptest.NewRecorder()
	srv.ServeHTTP(wCS, reqCS)
	if wCS.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-site /api/state, got %d", wCS.Code)
	}
}

func TestAPIDecideAndRevokeAuthSources(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0700)
	live, err := book.Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err := live.Change(0, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	k := rand.Text() + rand.Text()
	srv := Server{
		Host:           "127.0.0.1:7313",
		PublicOrigin:   "https://worker.example.test:7313",
		TailscaleOwner: "owner-login",
		Live:           live,
		Write:          true,
		Secret:         k,
	}

	// 1. api_owner_key on loopback records spec_finding with AuthSource="api_owner_key".
	r1 := httptest.NewRequest(http.MethodPost, "/api/decide?mode=live", strings.NewReader(`{"Project":"darkfactory","Kind":"spec_finding","CaseID":"case01","Ref":"F-01","Outcome":"selected_option","ChoiceText":"Use strict fence","Reason":"Owner decision via API key"}`))
	r1.Host = srv.Host
	r1.Header.Set("Content-Type", "application/json")
	r1.Header.Set("Authorization", "Bearer "+srv.Secret)
	w1 := httptest.NewRecorder()
	srv.ServeHTTP(w1, r1)
	if w1.Code != http.StatusOK {
		t.Fatalf("api_owner_key decide got %d, want 200 (body=%q)", w1.Code, w1.Body.String())
	}
	var d1 book.Decision
	if err := json.Unmarshal(w1.Body.Bytes(), &d1); err != nil {
		t.Fatal(err)
	}
	if d1.ID != "D1" || d1.AuthSource != "api_owner_key" || d1.Actor != "owner" || d1.Outcome != "selected_option" || d1.ChoiceText != "Use strict fence" || d1.ExpiresAt != 0 {
		t.Fatalf("unexpected d1: %+v", d1)
	}

	// 2. api_tailscale on PublicOrigin records urgent_fast_track with default 24h TTL and AuthSource="api_tailscale".
	r2 := httptest.NewRequest(http.MethodPost, "/api/decide?mode=live", strings.NewReader(`{"Project":"darkfactory","Kind":"urgent_fast_track","Ref":"plan-urgent-1","Outcome":"approved","Reason":"Emergency fix via Tailscale"}`))
	r2.Host = "worker.example.test:7313"
	r2.Header.Set("Origin", srv.PublicOrigin)
	r2.Header.Set("Content-Type", "application/json")
	r2.Header.Set("Tailscale-User-Login", "Owner-Login")
	r2.Header.Set("Sec-Fetch-Site", "same-origin")
	w2 := httptest.NewRecorder()
	srv.ServeHTTP(w2, r2)
	if w2.Code != http.StatusOK {
		t.Fatalf("api_tailscale decide got %d, want 200 (body=%q)", w2.Code, w2.Body.String())
	}
	var d2 book.Decision
	if err := json.Unmarshal(w2.Body.Bytes(), &d2); err != nil {
		t.Fatal(err)
	}
	if d2.ID != "D2" || d2.AuthSource != "api_tailscale" || d2.Kind != "urgent_fast_track" || d2.ExpiresAt != d2.At+book.DefaultUrgentDecisionTTL {
		t.Fatalf("unexpected d2: %+v", d2)
	}

	// 3. Explicit 72h max TTL succeeds; >72h fails closed.
	r3 := httptest.NewRequest(http.MethodPost, "/api/decide?mode=live", strings.NewReader(`{"Project":"darkfactory","Kind":"urgent_fast_track","Ref":"plan-urgent-72h","Outcome":"approved","Reason":"Max TTL","TTL":"72h"}`))
	r3.Host = srv.Host
	r3.Header.Set("Content-Type", "application/json")
	r3.Header.Set("Authorization", "Bearer "+srv.Secret)
	w3 := httptest.NewRecorder()
	srv.ServeHTTP(w3, r3)
	if w3.Code != http.StatusOK {
		t.Fatalf("72h TTL decide got %d, want 200", w3.Code)
	}
	var d3 book.Decision
	if err := json.Unmarshal(w3.Body.Bytes(), &d3); err != nil {
		t.Fatal(err)
	}
	if d3.ExpiresAt != d3.At+book.MaxUrgentDecisionTTL {
		t.Fatalf("expected 72h expiry %d, got %d", d3.At+book.MaxUrgentDecisionTTL, d3.ExpiresAt)
	}

	for _, badTTL := range []string{"73h", "72h1s", "0s", "-10m", "bogus"} {
		rb := httptest.NewRequest(http.MethodPost, "/api/decide?mode=live", strings.NewReader(`{"Project":"darkfactory","Kind":"urgent_fast_track","Ref":"plan-bad","Outcome":"approved","Reason":"Bad TTL","TTL":"`+badTTL+`"}`))
		rb.Host = srv.Host
		rb.Header.Set("Content-Type", "application/json")
		rb.Header.Set("Authorization", "Bearer "+srv.Secret)
		wb := httptest.NewRecorder()
		srv.ServeHTTP(wb, rb)
		if wb.Code != http.StatusForbidden {
			t.Fatalf("bad TTL %q got %d, want 403", badTTL, wb.Code)
		}
	}

	// 4. Signal-based revocation via api_owner_key and api_tailscale.
	rev1 := httptest.NewRequest(http.MethodPost, "/api/decide/revoke?mode=live", strings.NewReader(`{"ID":"D1","Reason":"Revoked by owner key"}`))
	rev1.Host = srv.Host
	rev1.Header.Set("Content-Type", "application/json")
	rev1.Header.Set("Authorization", "Bearer "+srv.Secret)
	wRev1 := httptest.NewRecorder()
	srv.ServeHTTP(wRev1, rev1)
	if wRev1.Code != http.StatusOK {
		t.Fatalf("revoke D1 got %d, want 200", wRev1.Code)
	}
	var rev1Resp struct {
		ID         string `json:"ID"`
		Revoked    bool   `json:"Revoked"`
		AuthSource string `json:"AuthSource"`
	}
	if err := json.Unmarshal(wRev1.Body.Bytes(), &rev1Resp); err != nil {
		t.Fatal(err)
	}
	if rev1Resp.ID != "D1" || !rev1Resp.Revoked || rev1Resp.AuthSource != "api_owner_key" {
		t.Fatalf("unexpected revoke response: %+v", rev1Resp)
	}

	rev2 := httptest.NewRequest(http.MethodPost, "/api/decide/revoke?mode=live", strings.NewReader(`{"ID":"D2","Reason":"Revoked by Tailscale"}`))
	rev2.Host = "worker.example.test:7313"
	rev2.Header.Set("Origin", srv.PublicOrigin)
	rev2.Header.Set("Content-Type", "application/json")
	rev2.Header.Set("Tailscale-User-Login", "owner-login")
	wRev2 := httptest.NewRecorder()
	srv.ServeHTTP(wRev2, rev2)
	if wRev2.Code != http.StatusOK {
		t.Fatalf("revoke D2 via Tailscale got %d, want 200", wRev2.Code)
	}

	// Duplicate revoke and unknown ID revoke must fail closed.
	revDup := httptest.NewRequest(http.MethodPost, "/api/decide/revoke?mode=live", strings.NewReader(`{"ID":"D1","Reason":"Duplicate"}`))
	revDup.Host = srv.Host
	revDup.Header.Set("Content-Type", "application/json")
	revDup.Header.Set("Authorization", "Bearer "+srv.Secret)
	wDup := httptest.NewRecorder()
	srv.ServeHTTP(wDup, revDup)
	if wDup.Code != http.StatusForbidden {
		t.Fatalf("duplicate revoke got %d, want 403", wDup.Code)
	}

	// Verify Book state: Signals recorded, original Decisions immutable, expiry boundary accurate.
	st, err := live.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if st.Decisions["D1"] != d1 || st.Decisions["D2"] != d2 {
		t.Fatal("revocation mutated original immutable Decision")
	}
	if revoked, _, _ := st.DecisionStatus("D1", d1.At+1000); !revoked {
		t.Fatal("D1 should be revoked")
	}
	if revoked, _, _ := st.DecisionStatus("D2", d2.At+1000); !revoked {
		t.Fatal("D2 should be revoked")
	}
	if _, expired, _ := st.DecisionStatus("D3", d3.ExpiresAt-1); expired {
		t.Fatal("D3 should not be expired before ExpiresAt")
	}
	if _, expired, _ := st.DecisionStatus("D3", d3.ExpiresAt); !expired {
		t.Fatal("D3 should be expired at ExpiresAt")
	}
}

func TestSpecReviewTailscaleResetWithoutOwnerKey(t *testing.T) {
	live, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	var latest book.SpecReview
	if err := live.Change(1, "review", func(x *book.Tx) error {
		x.Put(book.Project{ID: "demo"})
		for r := 1; r <= book.MaxSpecReviewRounds; r++ {
			latest, err = x.RecordSpecReview(book.SpecReview{Project: "demo", CaseID: "case-a", SpecPath: "spec.md",
				Round: r, PreviousID: latest.ID, Status: "revise", Findings: []book.SpecFinding{
					{ID: "F1", Status: "open", ResolutionMarker: "User decision needed"},
				}})
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const host = "worker.example.test:7313"
	srv := Server{Live: live, Write: true, PublicOrigin: "https://" + host, TailscaleOwner: "owner-login"}
	call := func(method, path, body string, result any) {
		t.Helper()
		r := httptest.NewRequest(method, "/api/"+path+"?mode=live", strings.NewReader(body))
		r.Host = host
		r.Header.Set("Origin", srv.PublicOrigin)
		r.Header.Set("Tailscale-User-Login", srv.TailscaleOwner)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), result) != nil {
			t.Fatalf("%s %s: HTTP %d or invalid JSON", method, path, w.Code)
		}
	}
	for i, body := range []string{
		`{"Project":"demo","Kind":"spec_finding","CaseID":"case-a","Ref":"ROUND_CAP","Outcome":"approved","Reason":"Owner approved round-cap reset via Observatory"}`,
		`{"Project":"demo","Kind":"spec_finding","CaseID":"case-a","Ref":"F1","Outcome":"selected_option","ChoiceText":"B","Reason":"Owner decision via Herdr Book"}`,
	} {
		var d book.Decision
		call("POST", "decide", body, &d)
		var snap Snapshot
		call("GET", "state", "", &snap)
		if d.AuthSource != "api_tailscale" || !snap.Writable || snap.Decisions[d.ID] != d || snap.MaxSpecReviewRounds != latest.Round {
			t.Fatal("owner action or live snapshot did not preserve Tailscale access and review state")
		}
		if book.HasApprovedRoundCapReset(snap.State, "demo", "case-a", snap.SpecReviews[latest.ID], snap.At) != (i == 1) {
			t.Fatal("reset must also require the outstanding product choice")
		}
	}
}

func TestAPIDecideRejections(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0700)
	live, err := book.Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err := live.Change(0, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	k := rand.Text() + rand.Text()
	wrongKey := rand.Text() + rand.Text()
	validDecide := `{"Project":"darkfactory","Kind":"spec_finding","CaseID":"c1","Ref":"F1","Outcome":"approved","Reason":"ok"}`
	validRevoke := `{"ID":"D1","Reason":"undo"}`

	cases := []struct {
		name        string
		write       bool
		path        string
		host        string
		origin      string
		auth        string
		tsUser      string
		contentType string
		body        string
	}{
		{"unauthenticated_decide", true, "/api/decide?mode=live", "127.0.0.1:7313", "", "", "", "application/json", validDecide},
		{"unauthenticated_revoke", true, "/api/decide/revoke?mode=live", "127.0.0.1:7313", "", "", "", "application/json", validRevoke},
		{"wrong_bearer", true, "/api/decide?mode=live", "127.0.0.1:7313", "", "Bearer " + wrongKey, "", "application/json", validDecide},
		{"wrong_tailscale_user", true, "/api/decide?mode=live", "worker.example.test:7313", "https://worker.example.test:7313", "", "stranger-login", "application/json", validDecide},
		{"tailscale_on_loopback", true, "/api/decide?mode=live", "127.0.0.1:7313", "", "", "owner-login", "application/json", validDecide},
		{"miniapp_decide", true, "/miniapp/api/decide", "127.0.0.1:7313", "https://mini.example.test", "Bearer " + k, "", "application/json", validDecide},
		{"miniapp_revoke", true, "/miniapp/api/decide/revoke", "127.0.0.1:7313", "https://mini.example.test", "Bearer " + k, "", "application/json", validRevoke},
		{"readonly_server", false, "/api/decide?mode=live", "127.0.0.1:7313", "", "Bearer " + k, "", "application/json", validDecide},
		{"malformed_json", true, "/api/decide?mode=live", "127.0.0.1:7313", "", "Bearer " + k, "", "application/json", `{"Project":`},
		{"trailing_json", true, "/api/decide?mode=live", "127.0.0.1:7313", "", "Bearer " + k, "", "application/json", validDecide + `{}`},
		{"duplicate_case_insensitive_key", true, "/api/decide?mode=live", "127.0.0.1:7313", "", "Bearer " + k, "", "application/json", `{"Project":"darkfactory","project":"other","Kind":"spec_finding","CaseID":"c1","Ref":"F1","Outcome":"approved","Reason":"ok"}`},
		{"unknown_field_decide", true, "/api/decide?mode=live", "127.0.0.1:7313", "", "Bearer " + k, "", "application/json", `{"Project":"darkfactory","Kind":"spec_finding","CaseID":"c1","Ref":"F1","Outcome":"approved","Reason":"ok","Extra":"nope"}`},
		{"unknown_field_revoke", true, "/api/decide/revoke?mode=live", "127.0.0.1:7313", "", "Bearer " + k, "", "application/json", `{"ID":"D1","Reason":"undo","Extra":"nope"}`},
		{"null_required_field", true, "/api/decide?mode=live", "127.0.0.1:7313", "", "Bearer " + k, "", "application/json", `{"Project":null,"Kind":"spec_finding","CaseID":"c1","Ref":"F1","Outcome":"approved","Reason":"ok"}`},
		{"wrong_content_type", true, "/api/decide?mode=live", "127.0.0.1:7313", "", "Bearer " + k, "", "text/plain", validDecide},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := Server{
				Host:           "127.0.0.1:7313",
				PublicOrigin:   "https://worker.example.test:7313",
				MiniOrigin:     "https://mini.example.test",
				TailscaleOwner: "owner-login",
				Live:           live,
				Write:          tc.write,
				Secret:         k,
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			if tc.tsUser != "" {
				req.Header.Set("Tailscale-User-Login", tc.tsUser)
			}
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("%s got %d, want 403 (body=%q)", tc.name, w.Code, w.Body.String())
			}
		})
	}
}

func TestAPIScorecardEndpoint(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0700)
	live, err := book.Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()

	nowMs := time.Now().UTC().Truncate(time.Second).UnixMilli()
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	base := strings.Repeat("a", 40)

	const publishedProject = "agent-catalog"
	// Ancient task (45 days ago -> only in "all").
	ancientAt := nowMs - 45*86400000
	if err := live.Change(ancientAt, "seed-old", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2, Push: false})
		x.Put(book.Project{ID: publishedProject, Name: "Catalog", Rank: 2, Slots: 2, Push: true})
		x.Put(book.Task{ID: "T_OLD", Project: "darkfactory", Role: "worker", Status: "done", SHA: sha1, Created: ancientAt - 5000})
		x.Put(book.Run{
			ID: "r_old", Task: "T_OLD", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
			Status: "ok", Verdict: "DONE", SHA: sha1, Start: ancientAt - 4000, End: ancientAt - 1000,
			TokensKnown: true, TokensIn: 500, TokensOut: 200, CostKnown: true, CostMicro: 0,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Recent tasks inside 24h:
	// - T_PUB: published (Push: true, release.Verified == true)
	// - T_STOP: stopped with Rework=1 (overlapping stopped + reworked), metered worker + unmetered critic
	// - T_UNATTR: failed with zero worker DONE runs (unattributed)
	recentAt := nowMs - 2*3600*1000
	if err := live.Change(recentAt, "recent", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T_PUB", Project: publishedProject, Role: "release", Status: "done", SHA: sha1, Created: recentAt - 10000})
		x.Put(book.Run{
			ID: "w_pub", Task: "T_PUB", Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon",
			Status: "ok", Verdict: "DONE", SHA: sha1, Start: recentAt - 9000, End: recentAt - 7000,
			TokensKnown: true, TokensIn: 1000, TokensOut: 300, CostKnown: true, CostMicro: 0,
		})
		x.Put(book.Run{
			ID: "l_pub", Task: "T_PUB", Role: "check", Provider: "local", Model: "go",
			Status: "ok", Verdict: "DONE", SHA: sha1, Start: recentAt - 6500, End: recentAt - 5000,
		})
		x.Put(book.Check{ID: "l_pub", Run: "l_pub", Path: "ok_test.go", SHA: sha1, Passed: 3, Exit: 0})
		x.Put(book.Run{
			ID: "c_pub", Task: "T_PUB", Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra",
			Status: "ok", Verdict: "APPROVE", SHA: sha1, Start: recentAt - 4500, End: recentAt - 2000,
			TokensKnown: false, CostKnown: false,
		})
		x.Put(book.Proof{
			ID: "P1", Task: "T_PUB", SHA: sha1, Hygiene: sha1, Base: base, Main: base, Branch: "main",
			Worker: "w_pub", L1: "l_pub", L2: "c_pub", Files: 1,
			Merge: sha1, Push: sha1, CI: sha1, Deploy: sha1, Smoke: sha1, At: recentAt,
		})

		x.Put(book.Task{ID: "T_STOP", Project: "darkfactory", Role: "worker", Status: "stopped", Rework: 1, SHA: sha2, Created: recentAt - 8000})
		x.Put(book.Run{
			ID: "w_stop", Task: "T_STOP", Role: "worker", Provider: "devin", Family: "devin", Model: "swe-2.1",
			Status: "ok", Verdict: "DONE", SHA: sha2, Start: recentAt - 7500, End: recentAt - 6000,
			TokensKnown: false, CostKnown: false,
		})

		x.Put(book.Task{ID: "T_UNATTR", Project: "darkfactory", Role: "worker", Status: "failed", Created: recentAt - 5000})

		// Metered non-ModelRow runs (teamlead + spec_review) must enter WindowSummary
		// runs/telemetry while remaining excluded from per-model ModelRow buckets.
		x.Put(book.Run{
			ID: "tl_recent", Task: "", Role: "teamlead", Provider: "agy", Family: "google", Model: "gemini-4-neon",
			Status: "ok", Verdict: "DONE", Start: recentAt - 1800, End: recentAt - 1500,
			TokensKnown: true, TokensIn: 250, TokensOut: 50, CostKnown: true, CostMicro: 1500,
		})
		x.Put(book.Run{
			ID: "sr_recent", Task: "", Role: "spec_review", Provider: "devin", Family: "anthropic", Model: "claude-opus-5.5",
			Status: "ok", Verdict: "PASS", Start: recentAt - 1400, End: recentAt - 1000,
			TokensKnown: true, TokensIn: 350, TokensOut: 100, CostKnown: true, CostMicro: 2500,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	key := rand.Text() + rand.Text()
	srv := Server{
		Host:           "127.0.0.1:7313",
		PublicOrigin:   "https://worker.example.test:7313",
		TailscaleOwner: "owner-login",
		Live:           live,
		Secret:         key,
	}

	doReq := func(method, target, host, origin, auth, tsUser string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if tsUser != "" {
			req.Header.Set("Tailscale-User-Login", tsUser)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	// 1. Auth & method & query enforcement (403).
	for _, tc := range []struct {
		name, method, target, host, origin, auth, tsUser string
	}{
		{"unauth_live", http.MethodGet, "/api/scorecard?mode=live", srv.Host, "", "", ""},
		{"unauth_invalid_window", http.MethodGet, "/api/scorecard?mode=live&window=bogus", srv.Host, "", "", ""},
		{"unauth_invalid_project", http.MethodGet, "/api/scorecard?mode=live&project=missing", srv.Host, "", "", ""},
		{"state_project", http.MethodGet, "/api/state?mode=live&project=darkfactory", srv.Host, "", "Bearer " + key, ""},
		{"events_project", http.MethodGet, "/api/factory-events?mode=live&project=darkfactory", srv.Host, "", "Bearer " + key, ""},
		{"post_project", http.MethodPost, "/api/scorecard?mode=live&project=darkfactory", srv.Host, "", "Bearer " + key, ""},
		{"post_forbidden", http.MethodPost, "/api/scorecard?mode=live", srv.Host, "", "Bearer " + key, ""},
		{"from_forbidden", http.MethodGet, "/api/scorecard?mode=live&from=" + time.UnixMilli(recentAt).UTC().Format(time.RFC3339), srv.Host, "", "Bearer " + key, ""},
		{"unknown_param_forbidden", http.MethodGet, "/api/scorecard?mode=live&extra=1", srv.Host, "", "Bearer " + key, ""},
	} {
		w := doReq(tc.method, tc.target, tc.host, tc.origin, tc.auth, tc.tsUser)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s got %d, want 403 (body=%q)", tc.name, w.Code, w.Body.String())
		}
	}

	// 2. Invalid window values fail closed with HTTP 400 {"error":"INVALID_WINDOW"}.
	for _, target := range []string{
		"/api/scorecard?mode=live&window=",
		"/api/scorecard?mode=live&window=14d",
		"/api/scorecard?mode=live&window=7D",
		"/api/scorecard?mode=live&window=ALL",
		"/api/scorecard?mode=live&window=bogus",
		"/api/scorecard?mode=live&window=24h&window=7d",
	} {
		w := doReq(http.MethodGet, target, srv.Host, "", "Bearer "+key, "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("GET %s got %d, want 400 (body=%q)", target, w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("GET %s Content-Type = %q, want application/json", target, ct)
		}
		var errBody map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("GET %s invalid JSON: %v", target, err)
		}
		if len(errBody) != 1 || errBody["error"] != "INVALID_WINDOW" {
			t.Fatalf("GET %s body = %v, want {error: INVALID_WINDOW}", target, errBody)
		}
	}

	for _, project := range []string{"", "missing", "Darkfactory", "darkfactory%20", "darkfactory&project=darkfactory", "darkfactory&project=agent-catalog"} {
		w := doReq(http.MethodGet, "/api/scorecard?mode=live&project="+project, srv.Host, "", "Bearer "+key, "")
		if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != `{"error":"INVALID_PROJECT"}` {
			t.Errorf("invalid project %q: %d %s", project, w.Code, w.Body.String())
		}
	}

	// 3. Omitted window defaults to 7d and works via owner key and Tailscale-User-Login.
	wDefault := doReq(http.MethodGet, "/api/scorecard?mode=live", srv.Host, "", "Bearer "+key, "")
	if wDefault.Code != http.StatusOK {
		t.Fatalf("default GET /api/scorecard got %d (body=%q)", wDefault.Code, wDefault.Body.String())
	}
	var rep7 scorecard.Report
	if err := json.Unmarshal(wDefault.Body.Bytes(), &rep7); err != nil {
		t.Fatalf("decode 7d scorecard: %v", err)
	}
	if rep7.Window != scorecard.Window7d || rep7.FromMs != rep7.AtMs-604800000 {
		t.Fatalf("unexpected default window metadata: %+v", rep7)
	}
	if rep7.Summary.AcceptedInBook != 1 || rep7.Summary.Published != 1 || rep7.Summary.AttributedTerminal != 2 || rep7.Summary.Unattributed != 1 {
		t.Fatalf("unexpected 7d summary: %+v", rep7.Summary)
	}
	if rep7.Summary.DoneFirstPass != 1 || rep7.Summary.Reworked != 1 || rep7.Summary.Stopped != 1 || rep7.Summary.FailedWithoutRework != 0 {
		t.Fatalf("unexpected 7d outcome counters: %+v", rep7.Summary)
	}
	// 7d WindowSummary counts ALL completed runs in [from_ms, at_ms]:
	// w_pub, l_pub (check), c_pub, w_stop, tl_recent (teamlead), sr_recent (spec_review) = 6.
	if rep7.Summary.TotalRuns != 6 || rep7.Summary.KnownTokenRuns != 3 || rep7.Summary.KnownCostRuns != 3 {
		t.Fatalf("unexpected 7d telemetry counts: %+v", rep7.Summary)
	}
	if rep7.Summary.TokensIn == nil || *rep7.Summary.TokensIn != 1600 || rep7.Summary.TokensOut == nil || *rep7.Summary.TokensOut != 450 {
		t.Fatalf("unexpected 7d summary tokens: in=%v out=%v, want 1600/450", rep7.Summary.TokensIn, rep7.Summary.TokensOut)
	}
	if rep7.Summary.CostMicro == nil || *rep7.Summary.CostMicro != 4000 {
		t.Fatalf("expected 7d summary cost_micro=4000 (w_pub=0 + tl_recent=1500 + sr_recent=2500), got %v", rep7.Summary.CostMicro)
	}
	// Per-model ModelRow list stays strictly filtered to worker/critic/spec_critic/arbiter
	// (no local/go from check, no devin/claude-opus-5.5 from spec_review, and agy worker
	// bucket excludes tl_recent so its measured zero cost_micro=0 stays intact).
	if len(rep7.Models) != 3 || rep7.Models[0].Provider != "agy" || rep7.Models[1].Provider != "codex" || rep7.Models[2].Provider != "devin" || rep7.Models[2].Model != "swe-2.1" {
		t.Fatalf("unexpected 7d models order: %+v", rep7.Models)
	}
	agyW := rep7.Models[0].Worker
	if agyW.TotalRuns != 1 || agyW.KnownTokenRuns != 1 || agyW.KnownCostRuns != 1 {
		t.Fatalf("unexpected agy worker runs/known (must exclude tl_recent): %+v", agyW)
	}
	if agyW.TokensIn == nil || *agyW.TokensIn != 1000 || agyW.TokensOut == nil || *agyW.TokensOut != 300 || agyW.CostMicro == nil || *agyW.CostMicro != 0 {
		t.Fatalf("expected agy worker tokens=1000/300 cost_micro=0, got %+v", agyW)
	}

	// Tailscale-User-Login over PublicOrigin succeeds.
	wTS := doReq(http.MethodGet, "/api/scorecard?mode=live&window=24h", "worker.example.test:7313", srv.PublicOrigin, "", "owner-login")
	if wTS.Code != http.StatusOK {
		t.Fatalf("Tailscale GET /api/scorecard?window=24h got %d (body=%q)", wTS.Code, wTS.Body.String())
	}
	var rep24 scorecard.Report
	if err := json.Unmarshal(wTS.Body.Bytes(), &rep24); err != nil {
		t.Fatal(err)
	}
	if rep24.Window != scorecard.Window24h || rep24.FromMs != rep24.AtMs-86400000 {
		t.Fatalf("unexpected 24h metadata: %+v", rep24)
	}

	// 4. window=30d excludes 45d-old T_OLD; window=all sets from_ms=0 and includes T_OLD while summary_24h/summary_7d stay scoped.
	w30 := doReq(http.MethodGet, "/api/scorecard?mode=live&window=30d", srv.Host, "", "Bearer "+key, "")
	if w30.Code != http.StatusOK {
		t.Fatalf("30d got %d", w30.Code)
	}
	var rep30 scorecard.Report
	if err := json.Unmarshal(w30.Body.Bytes(), &rep30); err != nil {
		t.Fatal(err)
	}
	if rep30.Window != scorecard.Window30d || rep30.FromMs != rep30.AtMs-2592000000 || rep30.Summary.AttributedTerminal != 2 {
		t.Fatalf("unexpected 30d report: %+v", rep30)
	}

	wAll := doReq(http.MethodGet, "/api/scorecard?mode=live&window=all", srv.Host, "", "Bearer "+key, "")
	if wAll.Code != http.StatusOK {
		t.Fatalf("all got %d", wAll.Code)
	}
	var repAll scorecard.Report
	if err := json.Unmarshal(wAll.Body.Bytes(), &repAll); err != nil {
		t.Fatal(err)
	}
	if repAll.Window != scorecard.WindowAll || repAll.FromMs != 0 {
		t.Fatalf("unexpected all metadata: window=%q from_ms=%d", repAll.Window, repAll.FromMs)
	}
	if repAll.Summary.AttributedTerminal != 3 || repAll.Summary.IntermediateWorkersDone != 1 || repAll.Summary.TotalRuns != 7 {
		t.Fatalf("unexpected all summary: %+v", repAll.Summary)
	}
	if repAll.Summary.KnownTokenRuns != 4 || repAll.Summary.KnownCostRuns != 4 || repAll.Summary.TokensIn == nil || *repAll.Summary.TokensIn != 2100 || repAll.Summary.TokensOut == nil || *repAll.Summary.TokensOut != 650 || repAll.Summary.CostMicro == nil || *repAll.Summary.CostMicro != 4000 {
		t.Fatalf("unexpected all summary telemetry: %+v", repAll.Summary)
	}
	if repAll.Summary24h.AttributedTerminal != 2 || repAll.Summary7d.AttributedTerminal != 2 || repAll.Summary24h.TotalRuns != 6 || repAll.Summary7d.TotalRuns != 6 {
		t.Fatalf("all summary_24h/summary_7d should stay windowed: 24h=%+v 7d=%+v", repAll.Summary24h, repAll.Summary7d)
	}

	// 5. Scope every denominator, historical cut, model, proof and group.
	trackIDs := []string{strings.Repeat("a", 32), strings.Repeat("b", 32)}
	if err := live.Change(recentAt+1000, "track_start", func(x *book.Tx) error {
		for i, p := range []string{"darkfactory", publishedProject} {
			_, _, err := x.StartTrack(book.TrackRun{ID: trackIDs[i], Project: p, Kind: book.TrackKindResearch,
				Provider: "pi", Family: "google", Model: "gemini-helium", Start: x.At}, strings.Repeat("c", 64))
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := live.Change(recentAt+2000, "track_finish", func(x *book.Tx) error {
		_, _, err := x.FinishTrack(book.TrackRun{ID: trackIDs[0], Project: "darkfactory", End: x.At, DurationMS: 1000,
			Status: book.TrackStatusUnknown, SummaryCode: book.TrackSummaryLost, ChargeKnown: true}, strings.Repeat("d", 64))
		if err != nil {
			return err
		}
		_, _, err = x.FinishTrack(book.TrackRun{ID: trackIDs[1], Project: publishedProject, End: x.At, DurationMS: 1000,
			Status: book.TrackStatusOK, SummaryCode: book.TrackSummaryCompleted, TokensKnown: true, TokensIn: 24, TokensOut: 2,
			CacheKnown: true, CachedTokens: 9, CostKnown: true, CostMicro: 50, UsageSource: "tariff", RateVersion: "private-price",
			TariffDigest: strings.Repeat("e", 64)}, strings.Repeat("f", 64))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var after scorecard.Report
	body := observatoryGet(t, srv, "/api/scorecard?mode=live", &after)
	if after.FinOps.Combined.TotalRuns != 8 || after.FinOps.Track.TotalRuns != 2 || after.FinOps.Track.UnresolvedRuns != 1 ||
		after.FinOps.Combined.KnownChargeRuns != 1 || after.FinOps.Combined.KnownCacheRuns != 1 ||
		!reflect.DeepEqual(after.FinOps.Code.Telemetry, rep7.Summary.Telemetry) || !reflect.DeepEqual(after.Summary, rep7.Summary) ||
		!reflect.DeepEqual(after.Models, rep7.Models) {
		t.Fatalf("tracking changed code quality or proofs: %+v", after)
	}
	for _, forbidden := range []string{trackIDs[0], trackIDs[1], "private-price", strings.Repeat("e", 64), strings.Repeat("f", 64), "TrackRuns", "PhaseDigests"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("scorecard exposed raw tracking fact %q", forbidden)
		}
	}
	cut := time.UnixMilli(recentAt + 2000).UTC().Format(time.RFC3339Nano)
	for _, tc := range []struct {
		project, other                             string
		code, recent, accepted, rework, unresolved int
	}{
		{"darkfactory", publishedProject, 2, 1, 0, 1, 1},
		{publishedProject, "darkfactory", 3, 3, 1, 0, 0},
	} {
		path := "/api/scorecard?mode=live&window=all&at=" + cut + "&project=" + tc.project
		var scoped scorecard.Report
		body := observatoryGet(t, srv, path, &scoped)
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &raw); err != nil || strings.Contains(body, tc.other) {
			t.Fatalf("scoped response %s: %v %s", tc.project, err, body)
		}
		for _, k := range strings.Fields("window project at_ms from_ms summary summary_24h summary_7d models finops as_of_ms telemetry_as_of_ms revision stale lost quota_series") {
			if _, ok := raw[k]; !ok {
				t.Fatalf("missing scorecard key %s", k)
			}
			delete(raw, k)
		}
		if len(raw) != 0 {
			t.Fatalf("unexpected scorecard keys: %v", raw)
		}
		f := scoped.FinOps
		if scoped.Project != tc.project || scoped.AtMs != recentAt+2000 || scoped.Summary.TotalRuns != tc.code ||
			scoped.Summary24h.TotalRuns != tc.recent || scoped.Summary7d.TotalRuns != tc.recent ||
			scoped.Summary.AcceptedInBook != tc.accepted || scoped.Summary.Published != tc.accepted || scoped.Summary.Reworked != tc.rework ||
			scoped.Summary24h.AttributedTerminal != 1 || scoped.Summary7d.Unattributed != tc.rework ||
			f.Code.TotalRuns != tc.code || f.Track.TotalRuns != 1 || f.Combined.TotalRuns != tc.code+1 ||
			f.Track.UnresolvedRuns != tc.unresolved || len(f.Track.Groups) != 1 || f.Track.Groups[0].Kind != "research" || f.Track.Groups[0].Project != tc.project {
			t.Fatalf("mixed scoped/global denominator: %+v", scoped)
		}
		if tc.project == publishedProject {
			if f.Combined.CostMicro == nil || *f.Combined.CostMicro != 50 || f.Combined.ChargeMicro != nil ||
				f.Combined.CachedTokens == nil || *f.Combined.CachedTokens != 9 || f.Combined.TokensIn == nil || *f.Combined.TokensIn != 1024 {
				t.Fatalf("published project measurements: %+v", f)
			}
		} else if f.Track.CostMicro != nil || f.Track.TokensIn != nil || f.Track.ChargeMicro == nil || *f.Track.ChargeMicro != 0 {
			t.Fatalf("unresolved charge-only evidence lost: %+v", f)
		}
	}
	past := time.UnixMilli(recentAt + 1000).UTC().Format(time.RFC3339Nano)
	var running scorecard.Report
	observatoryGet(t, srv, "/api/scorecard?mode=live&project=darkfactory&at="+past, &running)
	if running.FinOps.Track.TotalRuns != 0 || running.FinOps.Combined.TotalRuns != 1 || running.FinOps.Combined.ChargeMicro != nil {
		t.Fatalf("running track or future measurements reached historical cut: %+v", running)
	}

	// 6. Demo mode serves GET /api/scorecard without owner credentials.
	demoBook, err := book.Open(filepath.Join(t.TempDir(), "priv", "demo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer demoBook.Close()
	if err := demo.Seed(demoBook); err != nil {
		t.Fatal(err)
	}
	demoSrv := Server{Host: "127.0.0.1:7313", Demo: demoBook}
	reqDemo := httptest.NewRequest(http.MethodGet, "/api/scorecard", nil)
	reqDemo.Host = demoSrv.Host
	wDemo := httptest.NewRecorder()
	demoSrv.ServeHTTP(wDemo, reqDemo)
	if wDemo.Code != http.StatusOK {
		t.Fatalf("demo /api/scorecard got %d (body=%q)", wDemo.Code, wDemo.Body.String())
	}
	var demoRep scorecard.Report
	if err := json.Unmarshal(wDemo.Body.Bytes(), &demoRep); err != nil {
		t.Fatal(err)
	}
	if demoRep.Window != scorecard.Window7d || demoRep.Summary.AcceptedInBook != 1 || demoRep.Summary.Published != 1 || demoRep.Summary.IntermediateWorkersDone != 3 || demoRep.Summary.TotalRuns != 14 {
		t.Fatalf("unexpected demo scorecard summary: %+v", demoRep.Summary)
	}
	if demoRep.Summary.TokensIn != nil || demoRep.Summary.CostMicro != nil {
		t.Fatalf("demo unmetered runs must have nil tokens/cost, got %+v", demoRep.Summary)
	}
}

func TestAPIFactoryEventsGoldenReplaySuppressionAndRedaction(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0700)
	dbPath := filepath.Join(dir, "live.db")
	live, err := book.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()

	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	sha4 := strings.Repeat("4", 40)
	sha5 := strings.Repeat("5", 40)
	secretVal := rand.Text()

	// seq 1: projects (0 events).
	if err := live.Change(1000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// seq 2: spec_review_completed.
	if err := live.Change(2000, "spec-review", func(x *book.Tx) error {
		_, err := x.RecordSpecReview(book.SpecReview{
			Project:       "darkfactory",
			CaseID:        "w1-a4b",
			Round:         1,
			SpecPath:      "docs/specs/wave1-a4b-spec.md",
			Status:        "pass",
			Summary:       "Stage 3 approved",
			ReportRelPath: "darkfactory/SR1.md",
			LogSource:     "/home/" + "owner/session.jsonl",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// seq 3: fast_track_submitted.
	if err := live.Change(3000, "fast-track", func(x *book.Tx) error {
		x.Put(book.Task{
			ID:           "T1",
			Project:      "darkfactory",
			Request:      "R1",
			SpecReviewID: "SR1",
			Title:        "Small hotfix",
			Role:         "worker",
			Status:       "queued",
			SHA:          sha1,
			FastTrack:    true,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// seq 4: task_done.
	if err := live.Change(4000, "done", func(x *book.Tx) error {
		tk := x.Tasks["T1"]
		tk.Status = "done"
		tk.SHA = sha2
		x.Put(tk)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// seq 5: seed running tasks (0 events).
	if err := live.Change(5000, "seed-tasks", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T2", Project: "darkfactory", Request: "R2", SpecReviewID: "SR1", Title: "Worker fail", Role: "worker", Status: "running", SHA: sha2})
		x.Put(book.Task{ID: "T3", Project: "darkfactory", Request: "R3", SpecReviewID: "SR1", Title: "Rework task", Role: "worker", Status: "running", SHA: sha3})
		x.Put(book.Task{ID: "T4", Project: "darkfactory", Request: "R4", SpecReviewID: "SR1", Title: "Release confirm task", Role: "release", Status: "releasing", SHA: sha4})
		x.Put(book.Task{ID: "T5", Project: "darkfactory", Request: "R5", SpecReviewID: "SR1", Title: "Wait owner task", Role: "worker", Status: "running", SHA: sha5})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// seq 6: task_failed (suppresses rework_limit & red_stop on T2).
	if err := live.Change(6000, "failed", func(x *book.Tx) error {
		tk := x.Tasks["T2"]
		tk.Status = "failed"
		tk.Feedback = "Unit tests failed"
		x.Put(tk)
		x.Put(book.Question{ID: "Q_SUP1", Task: "T2", Project: "darkfactory", Kind: "decision", Text: "REWORK_LIMIT · suppressed", SHA: sha2, Status: "open", At: 6000})
		x.Put(book.Question{ID: "Q_SUP2", Task: "T2", Project: "darkfactory", Kind: "red_stop", Text: "Suppressed stop", SHA: sha2, Status: "open", At: 6000})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// seq 7: rework_limit (suppresses waiting_owner on T3).
	if err := live.Change(7000, "rework-limit", func(x *book.Tx) error {
		return x.Ask(x.Tasks["T3"], "decision", "REWORK_LIMIT · Max retries reached", false)
	}); err != nil {
		t.Fatal(err)
	}
	// seq 8: release_confirm + waiting_owner -> red_stop with status "open" & summary q.Text.
	if err := live.Change(8000, "release-confirm", func(x *book.Tx) error {
		return x.Ask(x.Tasks["T4"], "release_confirm", "HARDENED_RELEASE · Confirm deploy?", false)
	}); err != nil {
		t.Fatal(err)
	}
	// seq 9: task_waiting_owner (sensitive feedback redacted without dropping event or shifting cursor; plus 200-rune title on T6 in same tx).
	if err := live.Change(9000, "wait-and-redact", func(x *book.Tx) error {
		tk := x.Tasks["T5"]
		tk.Status = "waiting_owner"
		tk.Feedback = "Auth failed with Bearer " + secretVal
		x.Put(tk)
		x.Put(book.Task{ID: "T6", Project: "darkfactory", Request: "R6", SpecReviewID: "SR1", Title: strings.Repeat("Я", 210), Role: "worker", Status: "done", SHA: sha5})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	key := rand.Text() + rand.Text()
	srv := Server{Host: "127.0.0.1:7313", Live: live, Secret: key}
	fetch := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Host = srv.Host
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	w1 := fetch("/api/factory-events?mode=live&after=1:0&limit=50")
	if w1.Code != http.StatusOK {
		t.Fatalf("GET /api/factory-events got %d: %s", w1.Code, w1.Body.String())
	}
	var resp1 notify.Response
	if err := json.Unmarshal(w1.Body.Bytes(), &resp1); err != nil {
		t.Fatal(err)
	}

	want180 := strings.Repeat("Я", 179) + "…"
	if utf8.RuneCountInString(want180) != 180 {
		t.Fatal("sanity check")
	}
	wantGolden := []string{
		`{"cursor":"2:0","seq":2,"idx":0,"at_ms":2000,"kind":"spec_review_completed","project":"darkfactory","task":"","request":"","spec_review":"SR1","sha":"","status":"pass","summary":"Stage 3 approved"}`,
		`{"cursor":"3:0","seq":3,"idx":0,"at_ms":3000,"kind":"fast_track_submitted","project":"darkfactory","task":"T1","request":"R1","spec_review":"SR1","sha":"` + sha1 + `","status":"queued","summary":"Small hotfix"}`,
		`{"cursor":"4:0","seq":4,"idx":0,"at_ms":4000,"kind":"task_done","project":"darkfactory","task":"T1","request":"R1","spec_review":"SR1","sha":"` + sha2 + `","status":"done","summary":"Small hotfix"}`,
		`{"cursor":"6:0","seq":6,"idx":0,"at_ms":6000,"kind":"task_failed","project":"darkfactory","task":"T2","request":"R2","spec_review":"SR1","sha":"` + sha2 + `","status":"failed","summary":"Unit tests failed"}`,
		`{"cursor":"7:0","seq":7,"idx":0,"at_ms":7000,"kind":"rework_limit","project":"darkfactory","task":"T3","request":"R3","spec_review":"SR1","sha":"` + sha3 + `","status":"open","summary":"REWORK_LIMIT · Max retries reached"}`,
		`{"cursor":"8:0","seq":8,"idx":0,"at_ms":8000,"kind":"red_stop","project":"darkfactory","task":"T4","request":"R4","spec_review":"SR1","sha":"` + sha4 + `","status":"open","summary":"HARDENED_RELEASE · Confirm deploy?"}`,
		`{"cursor":"9:0","seq":9,"idx":0,"at_ms":9000,"kind":"task_done","project":"darkfactory","task":"T6","request":"R6","spec_review":"SR1","sha":"` + sha5 + `","status":"done","summary":"` + want180 + `"}`,
		`{"cursor":"9:1","seq":9,"idx":1,"at_ms":9000,"kind":"task_waiting_owner","project":"darkfactory","task":"T5","request":"R5","spec_review":"SR1","sha":"` + sha5 + `","status":"waiting_owner","summary":"[redacted]"}`,
	}
	if len(resp1.Events) != len(wantGolden) {
		t.Fatalf("got %d events, want %d: %s", len(resp1.Events), len(wantGolden), w1.Body.String())
	}
	if strings.Contains(w1.Body.String(), secretVal) {
		t.Fatal("secret leaked in /api/factory-events body")
	}
	for i, want := range wantGolden {
		gotRaw, _ := json.Marshal(resp1.Events[i])
		if string(gotRaw) != want {
			t.Fatalf("golden[%d] mismatch:\ngot:  %s\nwant: %s", i, string(gotRaw), want)
		}
	}

	// seq 10: mutate tasks & close questions later, then confirm earlier cursors replay identically.
	if err := live.Change(10000, "later-mutation", func(x *book.Tx) error {
		for _, id := range []string{"T1", "T2", "T3", "T4", "T5", "T6"} {
			tk := x.Tasks[id]
			tk.Title = "POST-SEQ-MUTATION " + id
			tk.Feedback = "POST-SEQ-FEEDBACK"
			tk.SHA = strings.Repeat("e", 40)
			x.Put(tk)
		}
		for _, q := range x.Questions {
			q.Status = "answered"
			q.Text = "CLOSED"
			x.Put(q)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	w2 := fetch("/api/factory-events?mode=live&after=1:0&limit=50")
	if w2.Code != http.StatusOK {
		t.Fatalf("replay after mutation got %d: %s", w2.Code, w2.Body.String())
	}
	var resp2 notify.Response
	if err := json.Unmarshal(w2.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resp2.Events, resp1.Events) {
		t.Fatalf("replayed events changed after later mutation:\nbefore: %+v\nafter:  %+v", resp1.Events, resp2.Events)
	}
}

func TestAPIFactoryEventsTamperReturns500BookCorrupt(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0700)
	dbPath := filepath.Join(dir, "live.db")
	live, err := book.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()

	for i := 1; i <= 4; i++ {
		tid := fmt.Sprintf("T%d", i)
		if err := live.Change(int64(i*1000), "step", func(x *book.Tx) error {
			x.Put(book.Task{ID: tid, Project: "df", Title: "Task " + tid, Status: "done"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Warm book cache before tampering seq 1 (< afterSeq=3).
	if _, err := live.View(0); err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`DROP TRIGGER immutable; UPDATE book_events SET ts = ts + 1 WHERE seq = 1`); err != nil {
		t.Fatal(err)
	}

	key := rand.Text() + rand.Text()
	srv := Server{Host: "127.0.0.1:7313", Live: live, Secret: key}
	for _, target := range []string{
		"/api/factory-events?mode=live&after=3:0&limit=10",
		"/api/factory-events?mode=live",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Host = srv.Host
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("GET %s on tampered book got %d, want 500 (body=%q)", target, w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("GET %s Content-Type=%q, want application/json", target, ct)
		}
		var errBody map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("GET %s invalid JSON: %v", target, err)
		}
		if len(errBody) != 1 || errBody["error"] != "BOOK_CORRUPT" {
			t.Fatalf("GET %s body=%v, want {error: BOOK_CORRUPT}", target, errBody)
		}
	}
}

func TestAPIFactoryEventsGeneration(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Change(10, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "df"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const header = "X-Book-Generation"
	gen, wrong := strings.Repeat("a", 64), strings.Repeat("b", 64)
	srv := Server{Host: "127.0.0.1:7313", Live: b, Secret: rand.Text() + rand.Text(), Write: true}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	request := func(after string, values []string, status int, generation string) notify.Response {
		t.Helper()
		url := ts.URL + "/api/factory-events?mode=live"
		if after != "" {
			url += "&after=" + after
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = srv.Host
		req.Header.Set("Authorization", "Bearer "+srv.Secret)
		for _, v := range values {
			req.Header.Add(header, v)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("GET after=%q headers=%q: %v %d %s", after, values, err, resp.StatusCode, body)
		}
		got := resp.Header.Values(header)
		if generation == "" && len(got) != 0 || generation != "" && !reflect.DeepEqual(got, []string{generation}) {
			t.Fatalf("generation %q want %q", got, generation)
		}
		var page notify.Response
		if status == http.StatusConflict {
			if strings.TrimSpace(string(body)) != `{"error":"CURSOR_GENERATION"}` {
				t.Fatalf("conflict leaked a page: %s", body)
			}
		} else if json.Unmarshal(body, &page) != nil || strings.Contains(string(body), gen) {
			t.Fatalf("unexpected page %s", body)
		}
		return page
	}
	for _, after := range []string{"", "0:0", "1:0"} {
		request(after, nil, 200, "")
		request(after, []string{""}, 200, "")
		request(after, []string{gen}, 409, "")
		request(after, []string{"", ""}, 409, "")
	}
	if err := b.Change(20, "migration_receipt", func(x *book.Tx) error {
		x.Put(book.MigrationReceipt{ID: gen, SourceHeadSHA256: gen, BackupSHA256: wrong, SourceSeq: 3, KeptRows: 1, DroppedTelemetryRows: 2, AtMs: x.At, PolicyVersion: "split-v1"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, after := range []string{"", "0:0"} {
		if got := request(after, nil, 200, gen); got.NextCursor != "2:0" {
			t.Fatalf("bootstrap: %+v", got)
		}
		request(after, []string{gen}, 200, gen)
	}
	if err := b.Change(30, "task", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T1", Project: "df", Status: "done"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, after := range []string{"", "0:0", "1:0", "2:0", "99:0"} {
		for _, values := range [][]string{{""}, {wrong}, {gen, gen}, {gen, ""}, {gen + "," + gen}} {
			request(after, values, 409, "")
		}
		if after != "" && after != "0:0" {
			request(after, nil, 409, "")
		}
	}
	for range 2 {
		page := request("1:0", []string{gen}, 200, gen)
		if len(page.Events) != 1 || page.Events[0].Task != "T1" || page.NextCursor != "3:0" {
			t.Fatalf("retry: %+v", page)
		}
	}
	// The loopback API must not acquire a writable ACK endpoint.
	req := httptest.NewRequest(http.MethodPost, "/api/factory-events/ack", strings.NewReader(`{"consumer":"reader","cursor":"3:0"}`))
	req.Host = srv.Host
	req.Header.Set("Authorization", "Bearer "+srv.Secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(header, gen)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code < 400 {
		t.Fatalf("loopback ACK: %d", rr.Code)
	}
	if st, err := b.View(0); err != nil || st.Seq != 3 || len(st.Signals) != 0 {
		t.Fatalf("GET mutated state: %d %v", st.Seq, err)
	}
}

func TestAPIFactoryEventsValidationAuthAndPagination(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0700)
	live, err := book.Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()

	key := rand.Text() + rand.Text()
	srv := Server{
		Host:           "127.0.0.1:7313",
		PublicOrigin:   "https://worker.example.test:7313",
		MiniOrigin:     "https://mini.example.test",
		TailscaleOwner: "owner-login",
		Live:           live,
		Secret:         key,
	}

	doReq := func(method, target, host, origin, auth, tsUser string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if tsUser != "" {
			req.Header.Set("Tailscale-User-Login", tsUser)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	// 1. Empty-book bootstrap returns 0:0, head_seq=0, empty slices (never null).
	wEmpty := doReq(http.MethodGet, "/api/factory-events?mode=live", srv.Host, "", "Bearer "+key, "")
	if wEmpty.Code != http.StatusOK {
		t.Fatalf("empty bootstrap got %d: %s", wEmpty.Code, wEmpty.Body.String())
	}
	if wEmpty.Body.String() != `{"cursor":"0:0","next_cursor":"0:0","head_seq":0,"has_more":false,"events":[],"recent_events":[]}` {
		t.Fatalf("unexpected empty bootstrap JSON: %s", wEmpty.Body.String())
	}

	// Seed seq 1 (empty tx: project), seq 2 (3 events in one tx), seq 3 (empty tx: heartbeat).
	if err := live.Change(1000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "df", Name: "DF", Rank: 1, Slots: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := live.Change(2000, "triple", func(x *book.Tx) error {
		x.Put(book.Task{ID: "T1", Project: "df", Title: "One", Status: "done"})
		x.Put(book.Task{ID: "T2", Project: "df", Title: "Two", Status: "done"})
		x.Put(book.Task{ID: "T3", Project: "df", Title: "Three", Status: "done"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := live.Change(3000, "heartbeat", func(x *book.Tx) error {
		x.Put(book.Signal{ID: "hb", Kind: "heartbeat", Ref: "ok", At: 3000})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Auth, method, miniapp, and unknown/disallowed query checks -> 403.
	for _, tc := range []struct {
		name, method, target, host, origin, auth string
	}{
		{"unauth_live", http.MethodGet, "/api/factory-events?mode=live", srv.Host, "", ""},
		{"unauth_bad_consumer", http.MethodGet, "/api/factory-events?mode=live&consumer=webhook", srv.Host, "", ""},
		{"post_forbidden", http.MethodPost, "/api/factory-events?mode=live", srv.Host, "", "Bearer " + key},
		{"miniapp_forbidden", http.MethodGet, "/miniapp/api/factory-events", srv.Host, srv.MiniOrigin, "Bearer " + key},
		{"at_forbidden", http.MethodGet, "/api/factory-events?mode=live&at=2026-01-01T00:00:00Z", srv.Host, "", "Bearer " + key},
		{"from_forbidden", http.MethodGet, "/api/factory-events?mode=live&from=2026-01-01T00:00:00Z", srv.Host, "", "Bearer " + key},
		{"window_forbidden", http.MethodGet, "/api/factory-events?mode=live&window=7d", srv.Host, "", "Bearer " + key},
		{"extra_param_forbidden", http.MethodGet, "/api/factory-events?mode=live&extra=1", srv.Host, "", "Bearer " + key},
		{"state_after_forbidden", http.MethodGet, "/api/state?mode=live&after=0:0", srv.Host, "", "Bearer " + key},
	} {
		w := doReq(tc.method, tc.target, tc.host, tc.origin, tc.auth, "")
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s got %d, want 403 (body=%q)", tc.name, w.Code, w.Body.String())
		}
	}

	// 3. Strict 400 validation errors: INVALID_CONSUMER, INVALID_LIMIT, INVALID_CURSOR.
	badCases := []struct {
		query    string
		wantCode string
	}{
		// consumer
		{"consumer=", "INVALID_CONSUMER"},
		{"consumer=webhook", "INVALID_CONSUMER"},
		{"consumer=Webhook", "INVALID_CONSUMER"},
		{"consumer=-bad", "INVALID_CONSUMER"},
		{"consumer=bad/id", "INVALID_CONSUMER"},
		{"consumer=" + strings.Repeat("a", 65), "INVALID_CONSUMER"},
		{"consumer=a&consumer=b", "INVALID_CONSUMER"},
		// limit
		{"limit=", "INVALID_LIMIT"},
		{"limit=0", "INVALID_LIMIT"},
		{"limit=-1", "INVALID_LIMIT"},
		{"limit=%2B5", "INVALID_LIMIT"},
		{"limit=abc", "INVALID_LIMIT"},
		{"limit=1.5", "INVALID_LIMIT"},
		{"limit=10&limit=20", "INVALID_LIMIT"},
		// cursor
		{"after=", "INVALID_CURSOR"},
		{"after=0:1", "INVALID_CURSOR"},
		{"after=0:9", "INVALID_CURSOR"},
		{"after=1:1", "INVALID_CURSOR"},  // k=0 at seq 1 -> idx 1 invalid
		{"after=2:3", "INVALID_CURSOR"},  // k=3 at seq 2 -> idx 3 (seq:k) invalid
		{"after=3:1", "INVALID_CURSOR"},  // k=0 at seq 3 -> idx 1 invalid
		{"after=4:0", "INVALID_CURSOR"},  // head_seq+1:0 invalid
		{"after=01:0", "INVALID_CURSOR"}, // non-canonical leading zero
		{"after=2:00", "INVALID_CURSOR"}, // non-canonical leading zero
		{"after=-1:0", "INVALID_CURSOR"},
		{"after=2:-1", "INVALID_CURSOR"},
		{"after=malformed", "INVALID_CURSOR"},
		{"after=0:0&after=1:0", "INVALID_CURSOR"},
	}
	for _, tc := range badCases {
		target := "/api/factory-events?mode=live&" + tc.query
		w := doReq(http.MethodGet, target, srv.Host, "", "Bearer "+key, "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("GET %s got %d, want 400 (body=%q)", target, w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("GET %s Content-Type=%q, want application/json", target, ct)
		}
		var errBody map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("GET %s bad JSON: %v", target, err)
		}
		if len(errBody) != 1 || errBody["error"] != tc.wantCode {
			t.Fatalf("GET %s got %v, want {error: %s}", target, errBody, tc.wantCode)
		}
	}

	// 4. Empty-tx head bootstrap (seq 3 has k=0 -> next_cursor="3:0", recent_events=[2:0,2:1,2:2]), also via Tailscale-User-Login.
	wBoot := doReq(http.MethodGet, "/api/factory-events?mode=live&consumer=herdr-1.0_a&limit=500", "worker.example.test:7313", srv.PublicOrigin, "", "owner-login")
	if wBoot.Code != http.StatusOK {
		t.Fatalf("Tailscale bootstrap got %d: %s", wBoot.Code, wBoot.Body.String())
	}
	var boot notify.Response
	if err := json.Unmarshal(wBoot.Body.Bytes(), &boot); err != nil {
		t.Fatal(err)
	}
	if boot.Cursor != "0:0" || boot.NextCursor != "3:0" || boot.HeadSeq != 3 || boot.HasMore || len(boot.Events) != 0 || len(boot.RecentEvents) != 3 {
		t.Fatalf("unexpected empty-tx head bootstrap: %+v", boot)
	}

	// 5. Caught-up non-bootstrap keeps next_cursor == after.
	wCaught := doReq(http.MethodGet, "/api/factory-events?mode=live&after=2:2&limit=50", srv.Host, "", "Bearer "+key, "")
	if wCaught.Code != http.StatusOK {
		t.Fatalf("caught-up got %d: %s", wCaught.Code, wCaught.Body.String())
	}
	var caught notify.Response
	if err := json.Unmarshal(wCaught.Body.Bytes(), &caught); err != nil {
		t.Fatal(err)
	}
	if caught.Cursor != "2:2" || caught.NextCursor != "2:2" || caught.HeadSeq != 3 || caught.HasMore || len(caught.Events) != 0 || len(caught.RecentEvents) != 0 {
		t.Fatalf("unexpected caught-up response: %+v", caught)
	}

	// 6. limit=1 pagination across 3 events in a single transaction (seq 2: 2:0, 2:1, 2:2).
	expectedSteps := []struct {
		after, wantCursor, wantNext string
		wantMore                    bool
	}{
		{"1:0", "2:0", "2:0", true},
		{"2:0", "2:1", "2:1", true},
		{"2:1", "2:2", "2:2", false},
	}
	for _, st := range expectedSteps {
		w := doReq(http.MethodGet, "/api/factory-events?mode=live&after="+st.after+"&limit=1", srv.Host, "", "Bearer "+key, "")
		if w.Code != http.StatusOK {
			t.Fatalf("after=%s got %d: %s", st.after, w.Code, w.Body.String())
		}
		var r notify.Response
		if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if len(r.Events) != 1 || r.Events[0].Cursor != st.wantCursor || r.NextCursor != st.wantNext || r.HasMore != st.wantMore || len(r.RecentEvents) != 0 {
			t.Fatalf("after=%s got %+v, want cursor=%s next=%s more=%v", st.after, r, st.wantCursor, st.wantNext, st.wantMore)
		}
	}

	// 7. Demo mode serves GET /api/factory-events without owner auth.
	demoBook, err := book.Open(filepath.Join(t.TempDir(), "priv", "demo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer demoBook.Close()
	if err := demo.Seed(demoBook); err != nil {
		t.Fatal(err)
	}
	demoSrv := Server{Host: "127.0.0.1:7313", Demo: demoBook}
	reqDemo := httptest.NewRequest(http.MethodGet, "/api/factory-events", nil)
	reqDemo.Host = demoSrv.Host
	wDemo := httptest.NewRecorder()
	demoSrv.ServeHTTP(wDemo, reqDemo)
	if wDemo.Code != http.StatusOK {
		t.Fatalf("demo /api/factory-events got %d: %s", wDemo.Code, wDemo.Body.String())
	}
	var demoResp notify.Response
	if err := json.Unmarshal(wDemo.Body.Bytes(), &demoResp); err != nil {
		t.Fatal(err)
	}
	if demoResp.Cursor != "0:0" || demoResp.HeadSeq == 0 || demoResp.HasMore || len(demoResp.Events) != 0 {
		t.Fatalf("unexpected demo /api/factory-events response: %+v", demoResp)
	}
}

func TestAPIFactoryEvents64KiBTruncationAndLosslessResume(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0700)
	live, err := book.Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()

	if err := live.Change(1000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const total = 100
	prefix := strings.Repeat("🔥", 174)
	for i := range total {
		tid := fmt.Sprintf("T%03d", i+1)
		title := fmt.Sprintf("%s#%04d", prefix, i+1)
		if err := live.Change(int64(2000+i), "bulk", func(x *book.Tx) error {
			x.Put(book.Task{
				ID:           tid,
				Project:      "darkfactory",
				Request:      "R1",
				SpecReviewID: "SR1",
				SHA:          strings.Repeat("b", 40),
				Title:        title,
				Status:       "done",
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	key := rand.Text() + rand.Text()
	srv := Server{Host: "127.0.0.1:7313", Live: live, Secret: key}

	after := "1:0"
	var seen []notify.Event
	pages := 0
	for {
		req := httptest.NewRequest(http.MethodGet, "/api/factory-events?mode=live&after="+after+"&limit=100", nil)
		req.Host = srv.Host
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("page %d after=%s got %d: %s", pages, after, w.Code, w.Body.String())
		}
		if w.Body.Len() > notify.MaxPayloadBytes {
			t.Fatalf("page %d HTTP body exceeded 64 KiB: %d bytes", pages, w.Body.Len())
		}
		var resp notify.Response
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("page %d invalid JSON: %v", pages, err)
		}
		if len(resp.Events) == 0 {
			t.Fatalf("page %d returned 0 events before has_more=false", pages)
		}
		seen = append(seen, resp.Events...)
		pages++
		after = resp.NextCursor
		if !resp.HasMore {
			break
		}
		if pages > 10 {
			t.Fatalf("unexpectedly high page count %d", pages)
		}
	}

	if pages < 2 {
		t.Fatalf("expected >=2 pages under 64 KiB cap, got %d", pages)
	}
	if len(seen) != total {
		t.Fatalf("got %d events across %d pages, want %d", len(seen), pages, total)
	}
	for i, ev := range seen {
		wantCur := fmt.Sprintf("%d:0", i+2)
		if ev.Cursor != wantCur {
			t.Fatalf("event[%d] cursor=%q, want %q", i, ev.Cursor, wantCur)
		}
	}
}

func TestAPIStateScrubsSpecReviewsReportRelPathAndLogSource(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0700)
	live, err := book.Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()

	if err := live.Change(1000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		_, err := x.RecordSpecReview(book.SpecReview{
			Project:       "darkfactory",
			CaseID:        "w1-a4b",
			Round:         1,
			SpecPath:      "docs/specs/wave1-a4b-spec.md",
			Status:        "pass",
			Summary:       "Clean Stage 3 pass",
			ReportRelPath: "darkfactory/private-report-SR1.md",
			ReportSHA256:  strings.Repeat("c", 64),
			LogSource:     "/home/" + "private-owner/.local/state/transcript_full.jsonl",
			LogSHA256:     strings.Repeat("d", 64),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := live.Change(1001, "owner", func(x *book.Tx) error {
		d, err := x.RecordOwnerDecision(book.Decision{Project: "darkfactory", CaseID: "w1-a4b", Kind: "spec_finding",
			Ref: book.RoundCapResetRef, Outcome: "approved", Reason: "restart", AuthSource: "api_owner_key"})
		if err != nil {
			return err
		}
		x.Put(book.Signal{ID: "unrelated", Kind: "diagnostic", Ref: "other signal", At: x.At})
		x.Put(book.Signal{ID: book.DecisionConsumedSignalID(d.ID), Kind: book.SignalDecisionConsumed, Ref: "private consumer", At: x.At})
		return x.RevokeOwnerDecision(d.ID, "private revocation")
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Direct api.Project call scrubs ReportRelPath & LogSource without mutating caller's input map.
	st, err := live.View(0)
	if err != nil {
		t.Fatal(err)
	}
	snap := Project(st, 2000, 1000, false, false)
	if snap.SpecReviews["SR1"].ReportRelPath != "" || snap.SpecReviews["SR1"].LogSource != "" {
		t.Fatalf("Project did not scrub SpecReviews: %+v", snap.SpecReviews["SR1"])
	}
	if snap.SpecReviews["SR1"].ReportSHA256 != strings.Repeat("c", 64) || snap.SpecReviews["SR1"].LogSHA256 != strings.Repeat("d", 64) || snap.SpecReviews["SR1"].Summary != "Clean Stage 3 pass" {
		t.Fatalf("Project unexpectedly cleared non-sensitive SpecReview fields: %+v", snap.SpecReviews["SR1"])
	}
	if st.SpecReviews["SR1"].ReportRelPath == "" || st.SpecReviews["SR1"].LogSource == "" {
		t.Fatal("Project mutated caller's input SpecReviews map")
	}

	if len(st.Signals) != 3 || st.Signals[book.DecisionRevokedSignalID("D1")].Ref == "" || len(Project(st, 2000, 1000, false, true).Signals) != 0 {
		t.Fatal("projection changed source signals or exposed them to the miniapp")
	}

	// 2. HTTP GET /api/state?mode=live omits ReportRelPath and LogSource completely from JSON.
	key := rand.Text() + rand.Text()
	srv := Server{Host: "127.0.0.1:7313", Live: live, Secret: key}
	req := httptest.NewRequest(http.MethodGet, "/api/state?mode=live", nil)
	req.Host = srv.Host
	req.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/state got %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, forbidden := range []string{"ReportRelPath", "LogSource", "private-report-SR1.md", "transcript_full.jsonl", "private consumer", "private revocation", "other signal"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("/api/state leaked %q in body: %s", forbidden, body)
		}
	}
	var got Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.MaxSpecReviewRounds != book.MaxSpecReviewRounds || got.Decisions["D1"].Ref != book.RoundCapResetRef || len(got.Signals) != 2 ||
		got.Signals["decision_revoked:D1"].ID == "" || got.Signals["decision_consumed:D1"].ID == "" {
		t.Fatalf("missing round cap or decision markers: cap=%d signals=%v", got.MaxSpecReviewRounds, got.Signals)
	}
	if got.SpecReviews["SR1"].ID != "SR1" || got.SpecReviews["SR1"].Status != "pass" || got.SpecReviews["SR1"].ReportSHA256 != strings.Repeat("c", 64) {
		t.Fatalf("unexpected SpecReviews in /api/state: %+v", got.SpecReviews)
	}
}

type sseRecorder struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
}

func (r *sseRecorder) Flush() {
	r.ResponseRecorder.Flush()
	select {
	case r.flushed <- struct{}{}:
	default:
	}
}

func TestAPIEventsSSEUntouched(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0700)
	live, err := book.Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()

	if err := live.Change(1000, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "df", Name: "DF", Rank: 1, Slots: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	key := rand.Text() + rand.Text()
	srv := Server{Host: "127.0.0.1:7313", Live: live, Secret: key}
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/events?mode=live", nil).WithContext(ctx)
	req.Host = srv.Host
	req.Header.Set("Authorization", "Bearer "+key)
	w := &sseRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		flushed:          make(chan struct{}, 1),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.ServeHTTP(w, req)
	}()
	select {
	case <-w.flushed:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for initial SSE frame")
	}
	cancel()
	<-done
	if ct := w.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("GET /api/events Content-Type=%q, want text/event-stream", ct)
	}
	if !strings.Contains(w.Body.String(), "data: 1\n\n") {
		t.Fatalf("GET /api/events body=%q, want data: 1", w.Body.String())
	}
}
