package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	localTestHost   = "worker.example.test:7313"
	localTestOrigin = "https://" + localTestHost
	localTestOwner  = "local-owner-login"
	localTestBody   = `{"Project":"lab","Text":"New work","Outcome":"Green"}`
)

func localOwnerRequest(method, path, body string) *http.Request {
	r := servedRequest(method, path, body) // test-only serveVerifiedKey, no TLS
	r.Host = localTestHost
	r.Header.Set(loginHeader, localTestOwner)
	r.Header.Set("Origin", localTestOrigin)
	return r
}

func localOwnerHandler(t *testing.T, s Server) http.Handler {
	t.Helper()
	h, err := NewLocalTailnetHandler(s, localTestOrigin, localTestOwner)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestLocalTailnetConfiguration(t *testing.T) {
	s := testOwnerServer(t)
	cfg := LocalTailnetConfig{ListenAddr: "127.0.0.1:17313", Origin: localTestOrigin, OwnerLogin: localTestOwner}
	for _, addr := range []string{"", "localhost:17313", "0.0.0.0:17313", "127.0.0.2:17313", "127.0.0.1:0", "127.0.0.1:017313", "127.0.0.1:65536", "[::1]:17313", "[::ffff:127.0.0.1]:17313"} {
		bad := cfg
		bad.ListenAddr = addr
		if srv, err := NewLocalTailnetServer(s, bad); err == nil || srv != nil || bad.Matches(nil, nil) {
			t.Errorf("accepted address %q", addr)
		}
	}
	for _, origin := range []string{"", "https://localhost", "https://127.0.0.1", "https://127.0.0.1:7313", "https://[::ffff:127.0.0.1]:7313", "http://" + localTestHost, localTestOrigin + "/", "https://*.example.test", "https://worker.example.test:0"} {
		if h, err := NewLocalTailnetHandler(s, origin, localTestOwner); err == nil || h != nil {
			t.Errorf("accepted origin %q", origin)
		}
	}
	for _, login := range []string{"", "one,two", " leading", "trailing "} {
		if h, err := NewLocalTailnetHandler(s, localTestOrigin, login); err == nil || h != nil {
			t.Errorf("accepted login %q", login)
		}
	}
	for _, bad := range []Server{{Demo: s.Live}, {Live: s.Live, MiniOnly: true}} {
		if h, err := NewLocalTailnetHandler(bad, cfg.Origin, cfg.OwnerLogin); err == nil || h != nil {
			t.Fatal("accepted non-private server")
		}
	}
	h, err := NewLocalTailnetHandler(s, "https://WORKER.EXAMPLE.TEST:443", localTestOwner)
	if err != nil {
		t.Fatal(err)
	}
	r := localOwnerRequest("GET", "/", "")
	r.Host = "worker.example.test"
	r.Header.Set("Origin", "https://"+r.Host)
	checkResponse(t, h, r, 200)
	r.Host += ":443"
	checkResponse(t, h, r, 403) // only the canonical authority

	srv, err := NewLocalTailnetServer(s, cfg)
	if _, statErr := os.Stat("/sys/fs/cgroup/system.slice/tailscaled.service"); os.IsNotExist(statErr) {
		if err == nil || srv != nil {
			t.Fatal("listener created without the service cgroup")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if srv.Addr != cfg.ListenAddr || srv.ConnContext == nil || srv.Handler == nil || srv.TLSConfig != nil ||
		srv.ReadHeaderTimeout != 4*time.Second || srv.ReadTimeout != 10*time.Second || srv.WriteTimeout != 30*time.Second ||
		srv.IdleTimeout != 45*time.Second || srv.MaxHeaderBytes != 16384 || !srv.DisableGeneralOptionsHandler || srv.ErrorLog.Writer() != io.Discard {
		t.Fatal("incorrect Serve listener settings")
	}
}

func TestLocalTailnetKernelPeer(t *testing.T) {
	// Pin this test process instead of the system service. Keep the real
	// loopback socket lookup, HTTP parsing and per-request identity checks.
	h := localOwnerHandler(t, testOwnerServer(t))
	srv := httptest.NewUnstartedServer(h)
	srv.Config = testServicePeer(t).server(srv.Listener.Addr().String(), h)
	srv.Start()
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 2 * time.Second
	for _, tc := range []struct {
		login string
		want  int
	}{{localTestOwner, 200}, {"other", 403}} {
		r, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = localTestHost
		r.Header.Set(loginHeader, tc.login)
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.want || tc.want == 200 && string(data) != "private shell" || tc.want == 403 && len(data) != 0 {
			t.Fatalf("unexpected owner response: %d, %d bytes, %v", resp.StatusCode, len(data), err)
		}
	}
}

func TestLocalTailnetIdentityAndHeaders(t *testing.T) {
	s := testOwnerServer(t)
	h := localOwnerHandler(t, s)
	request := func() *http.Request { return localOwnerRequest("GET", "/api/state", "") }
	denied := checkResponse(t, h, request().WithContext(t.Context()), 403)
	checkResponse(t, h, request().WithContext(context.WithValue(t.Context(), serveVerifiedKey{}, false)), 403)
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Host = s.Host },
		func(r *http.Request) { r.Host = "worker.example.test" },
		func(r *http.Request) { r.Host = strings.ToUpper(localTestHost) },
		func(r *http.Request) { r.Header.Set("Host", localTestHost) },
		func(r *http.Request) { r.Header.Del(loginHeader) },
		func(r *http.Request) { r.Header.Set(loginHeader, "other") },
		func(r *http.Request) { r.Header.Set("Authorization", "") },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+s.Secret) },
		func(r *http.Request) { r.Header.Set("Origin", testHubOrigin) },
		func(r *http.Request) { r.Header.Set("Content-Length", "1") },
		func(r *http.Request) { r.TransferEncoding = []string{"chunked"} },
		func(r *http.Request) { r.Trailer = http.Header{loginHeader: {localTestOwner}} },
		func(r *http.Request) { r.RequestURI = "//api/state" },
	} {
		r := request()
		change(r)
		checkResponse(t, h, r, 403)
	}
	for _, name := range []string{loginHeader, "Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Content-Type", "Content-Length", "Transfer-Encoding", "Trailer"} {
		t.Run(name, func(t *testing.T) {
			r := request()
			value := r.Header.Get(name)
			if value == "" {
				value = "0"
			}
			r.Header.Set(name, value)
			r.Header.Add(name, value)
			checkResponse(t, h, r, 403)
			r.Header.Set(name, value+", "+value)
			checkResponse(t, h, r, 403)
		})
	}
	for _, w := range []*httptest.ResponseRecorder{denied, checkResponse(t, h, localOwnerRequest("GET", "/", ""), 200)} {
		fields := w.Header()
		csp := fields.Get("Content-Security-Policy")
		if fields.Get("Strict-Transport-Security") != "max-age=31536000" || fields.Get("Cache-Control") != "no-store" ||
			fields.Get("X-Frame-Options") != "DENY" || !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "unsafe-inline") {
			t.Fatal("missing response protections")
		}
	}
}

func TestLocalTailnetShellNavigation(t *testing.T) {
	s := testOwnerServer(t)
	h := localOwnerHandler(t, s)
	for _, tc := range []struct {
		method, path, site, mode, dest string
		want                           int
	}{
		{"GET", "/", "none", "", "", 200},
		{"GET", "/", "cross-site", "navigate", "document", 200},
		{"GET", "/?mode=live", "cross-site", "navigate", "", 200},
		{"GET", "/", "cross-site", "navigate", "iframe", 403},
		{"GET", "/", "cross-site", "", "document", 403},
		{"GET", "/", "cross-site", "cors", "document", 403},
		{"GET", "/", "same-site", "navigate", "document", 403},
		{"HEAD", "/", "cross-site", "navigate", "document", 403},
		{"GET", "/assets/app.js", "cross-site", "navigate", "document", 403},
		{"GET", "/api/state", "cross-site", "navigate", "document", 403},
		{"GET", "/?mode=demo", "cross-site", "navigate", "document", 403},
	} {
		r := localOwnerRequest(tc.method, tc.path, "")
		r.Header.Del("Origin")
		r.Header.Set("Sec-Fetch-Site", tc.site)
		if tc.mode != "" {
			r.Header.Set("Sec-Fetch-Mode", tc.mode)
		}
		if tc.dest != "" {
			r.Header.Set("Sec-Fetch-Dest", tc.dest)
		}
		checkResponse(t, h, r, tc.want)
	}
	r := localOwnerRequest("GET", "/", "")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	r.Header.Set("Sec-Fetch-Dest", "document")
	checkResponse(t, h, r, 403)
	r.Header.Set("Origin", "")
	checkResponse(t, h, r, 403)
	r.Header.Del("Origin")
	for _, key := range []string{"Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest"} {
		dup := r.Clone(r.Context())
		dup.Header.Add(key, r.Header.Get(key))
		checkResponse(t, h, dup, 403)
	}
	// The navigation exception must not apply to the mTLS listener.
	setTestPeer(r)
	r.Host = testHubHost
	r.Header.Set(loginHeader, testOwner)
	checkResponse(t, testTailnet(t, s), r, 403)
}

func TestLocalTailnetOwnerRoutes(t *testing.T) {
	s := testOwnerServer(t)
	s.Demo = s.Live
	h := localOwnerHandler(t, s)
	s.Write = false
	for _, path := range []string{"/", "/assets/app.js", "/icons/app.svg", "/manifest.webmanifest", "/sw.js"} {
		for _, method := range []string{"GET", "HEAD"} {
			checkResponse(t, h, localOwnerRequest(method, path, ""), 200)
		}
	}
	for _, path := range []string{"/api/state", "/api/state?mode=live"} {
		w := checkResponse(t, h, localOwnerRequest("GET", path, ""), 200)
		var state Snapshot
		if json.Unmarshal(w.Body.Bytes(), &state) != nil || state.Demo || !state.Writable {
			t.Fatal("not a snapshot of live owner capabilities")
		}
	}
	checkResponse(t, h, localOwnerRequest("GET", "/api/scorecard", ""), 200)
	for _, path := range []string{"/miniapp/", "/miniapp/api/state", assetLinksPath, "/api/sample", "/api/factory-events", "/healthz", "/api/incidents", "/?mode=demo", "/api/state?mode=demo", "/api/state?m%6fde=live", "/api/events?at=0", "/%61pi/state", "//api/state"} {
		checkResponse(t, h, localOwnerRequest("GET", path, ""), 403)
	}
	checkResponse(t, h, localOwnerRequest("HEAD", "/api/state", ""), 403)
	for _, path := range []string{"/api/sample", "/api/factory-events/ack", "/api/request?mode=demo", "/api/request?at=1", "/api/incidents/ack?mode=live"} {
		checkResponse(t, h, localOwnerRequest("POST", path, localTestBody), 403)
	}
	post := func() *http.Request { return localOwnerRequest("POST", "/api/request", localTestBody) }
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		func(r *http.Request) { r.Header.Del("Sec-Fetch-Site") },
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Origin", testHubOrigin) },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Mode", "navigate") },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Dest", "iframe") },
	} {
		r := post()
		change(r)
		checkResponse(t, h, r, 403)
	}
	checkResponse(t, localOwnerHandler(t, s), post(), 403)
	checkResponse(t, h, post(), 204)
	if st, err := s.Live.View(0); err != nil || st.Seq != 2 || len(st.Requests) != 1 {
		t.Fatal("expected exactly one live write", err)
	}
}

func TestLocalTailnetEvents(t *testing.T) {
	h := localOwnerHandler(t, testOwnerServer(t))
	r := localOwnerRequest("GET", "/api/events", "")
	ctx, cancel := context.WithCancel(r.Context())
	w := &boundedRecorder{sseRecorder: &sseRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}}
	start := time.Now()
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(w, r.WithContext(ctx)) }()
	select {
	case <-w.flushed:
	case <-time.After(2 * time.Second):
		t.Error("no initial event")
	}
	cancel()
	<-done
	if w.Code != 200 || w.Body.String() != "data: 1\n\n" || w.deadline.Before(start.Add(tailnetStreamLifetime)) || w.deadline.After(time.Now().Add(tailnetStreamLifetime)) {
		t.Fatal("unexpected event stream or write deadline")
	}
}
