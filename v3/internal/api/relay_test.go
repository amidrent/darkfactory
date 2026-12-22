package api

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func relayTestRoute() TailnetRoute {
	return TailnetRoute{Origin: testHubOrigin, OwnerLogin: testOwner, HubIP: testPeerIP(), WorkerAddr: netip.AddrPortFrom(testPeerIP().Next(), 7313)}
}

type relayRoundTrip func(*http.Request) (*http.Response, error)

func (f relayRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func servedRequest(method, target, body string) *http.Request {
	r := testOwnerRequest(method, target, body)
	r.TLS, r.RemoteAddr = nil, "127.0.0.1:12345"
	return r.WithContext(context.WithValue(r.Context(), serveVerifiedKey{}, true))
}

func TestRelayDeniedBeforeProxy(t *testing.T) {
	h := relayHandler(relayTestRoute(), relayRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid request reached the worker")
		return nil, errors.New("unexpected")
	}))
	for _, path := range []string{"/", "/api/state", assetLinksPath} {
		r := servedRequest("GET", path, "")
		checkResponse(t, h, r.WithContext(t.Context()), 403) // ordinary process with every correct header
	}
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Host = RelayAddr },
		func(r *http.Request) { r.Host += ":7313" },
		func(r *http.Request) { r.Header.Set("Host", testHubHost) },
		func(r *http.Request) { r.Header.Del(loginHeader) },
		func(r *http.Request) { r.Header.Set(loginHeader, "Owner-Login") },
		func(r *http.Request) { r.Header.Set(loginHeader, testOwner+" ") },
		func(r *http.Request) { r.Header.Set(loginHeader, testOwner+","+testOwner) },
		func(r *http.Request) { r.Header.Add(loginHeader, testOwner) },
		func(r *http.Request) { r.Header.Add("Origin", testHubOrigin) },
		func(r *http.Request) { r.Header.Set("Origin", testHubOrigin+"/") },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		func(r *http.Request) { r.Header.Add("Sec-Fetch-Mode", "cors"); r.Header.Add("Sec-Fetch-Mode", "cors") },
		func(r *http.Request) { r.Header.Set("Connection", loginHeader) },
		func(r *http.Request) { r.Header.Set("Upgrade", "websocket") },
		func(r *http.Request) { r.Header.Set("Trailer", loginHeader) },
		func(r *http.Request) { r.Trailer = http.Header{loginHeader: []string{testOwner}} },
		func(r *http.Request) { r.TransferEncoding = []string{"chunked"} },
		func(r *http.Request) { r.RequestURI = "//api/state" },
	} {
		r := servedRequest("GET", "/api/state", "")
		change(r)
		checkResponse(t, h, r, 403)
	}
	for _, target := range []string{
		testHubOrigin + "/api/state", "/%61pi/state", "/api%2fstate", "//api/state", "/api/state?mode=demo", "/api/state?%6dode=demo",
		"/healthz", "/api/factory-events", "/api/snapshot", "/miniapp/", "/.well-known/other", assetLinksPath + "?",
		assetLinksPath + "?v=1", assetLinksPath + "/", "/%2ewell-known/assetlinks.json", "/.well-known/%61ssetlinks.json",
		"/.well-known/../.well-known/assetlinks.json", testHubOrigin + assetLinksPath,
	} {
		checkResponse(t, h, servedRequest("GET", target, ""), 403)
	}
	for _, path := range []string{assetLinksPath, "/api/sample", "/api/request?at=1", "/api/incidents/ack?mode=live"} {
		checkResponse(t, h, servedRequest("POST", path, "{}"), 403)
	}
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Del("Sec-Fetch-Site") },
		func(r *http.Request) { r.Header.Add("Content-Type", "application/json") },
		func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") },
		func(r *http.Request) { r.Header.Set("Content-Length", "1") },
		func(r *http.Request) { r.ContentLength = 65537 },
	} {
		r := servedRequest("POST", "/api/request", "{}")
		change(r)
		checkResponse(t, h, r, 403)
	}
	for _, method := range []string{"GET", "HEAD"} {
		r := servedRequest(method, assetLinksPath, "")
		r.Header.Del(loginHeader)
		r.Body = io.NopCloser(strings.NewReader("x"))
		checkResponse(t, h, r, 403)
	}
}

func TestRelayCanonicalHeadersNoFallback(t *testing.T) {
	p := relayTestRoute()
	var requests int
	const body = `{"Project":"lab","Text":"New work","Outcome":"Green"}`
	h := relayHandler(p, relayRoundTrip(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Host != testHubHost || r.URL.String() != "https://"+p.WorkerAddr.String()+"/api/request?mode=live" || r.Method != "POST" {
			t.Error("destination or raw target was not pinned")
		}
		for name, values := range r.Header {
			switch name {
			case loginHeader, "Origin", "Sec-Fetch-Site", "Content-Type", "User-Agent":
			default:
				t.Error("unexpected caller header forwarded", name)
			}
			if len(values) != 1 {
				t.Error("ambiguous header", name)
			}
		}
		if r.Header.Get(loginHeader) != testOwner || r.Header.Get("Origin") != testHubOrigin || r.Header.Get("Sec-Fetch-Site") != "same-origin" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("lost canonical authority or browser metadata")
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != body {
			t.Error("body changed")
		}
		return nil, errors.New("unavailable")
	}))
	r := servedRequest("POST", "/api/request?mode=live", body)
	r.Host = "HUB.EXAMPLE.TEST:443"
	r.Header.Set("Origin", "https://"+r.Host)
	for _, key := range []string{"Authorization", "Cookie", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Other", "Tailscale-User-Name", "X-Real-Ip", "X-Signature", "Idempotency-Key"} {
		r.Header.Set(key, "discard")
	}
	checkResponse(t, h, r, 503)
	if requests != 1 {
		t.Fatalf("POST attempts: %d", requests)
	}
	for _, status := range []int{302, 403, 500} {
		upstream := relayHandler(p, relayRoundTrip(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{"Location": []string{"/"}}, Body: io.NopCloser(strings.NewReader("private"))}, nil
		}))
		want := 503
		if status == 403 {
			want = 403
		}
		checkResponse(t, upstream, servedRequest("GET", assetLinksPath, ""), want)
	}
}

func testServicePeer(t *testing.T) servePeer {
	t.Helper()
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	path, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "0::/")
	var st unix.Stat_t
	if !ok || unix.Stat(filepath.Join("/sys/fs/cgroup", path), &st) != nil {
		t.Fatal("cgroup v2 identity unavailable")
	}
	return servePeer{uint32(os.Geteuid()), st.Ino}
}

func TestRelaySocketIsolation(t *testing.T) {
	// A separate process sends the very same owner headers for each policy.
	if args := flag.Args(); len(args) == 3 && args[0] == "relay-client" {
		addr, err := netip.ParseAddrPort(args[1])
		if err != nil || !addr.Addr().IsLoopback() {
			t.Fatal("expected a local test socket")
		}
		r, err := http.NewRequestWithContext(t.Context(), "GET", "http://"+addr.String()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = testHubHost
		r.Header.Set(loginHeader, testOwner)
		client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{}}
		resp, err := client.Do(r)
		if resp != nil {
			resp.Body.Close()
		}
		if errors.Is(err, context.DeadlineExceeded) || (err == nil) != (args[2] == "true") {
			t.Fatalf("unexpected connection outcome: %v", err)
		}
		return
	}
	me := testServicePeer(t)
	for _, allowed := range []servePeer{me, {me.uid + 1, me.cgroup}, {me.uid, me.cgroup + 1}} {
		var seen atomic.Bool
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen.Store(true)
			if r.Context().Value(serveVerifiedKey{}) != true {
				t.Error("request admitted without kernel identity")
			}
			w.WriteHeader(204)
		}))
		s.Config.ConnContext = allowed.connContext
		s.Start()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRelaySocketIsolation$", "--", "relay-client", s.Listener.Addr().String(), strconv.FormatBool(allowed == me))
		out, err := cmd.CombinedOutput()
		s.Close()
		if err != nil || (allowed == me) != seen.Load() {
			t.Fatalf("socket policy mismatch: admitted=%t, err=%v: %s", seen.Load(), err, out)
		}
	}
}

func TestRelayStreamingAndAssociation(t *testing.T) {
	// Real loopback+TLS exchanges. The paired CLI test covers the issued
	// mTLS leaves; here substitute that verified identity at the HTTP edge.
	s := testOwnerServer(t)
	owner := testTailnet(t, s)
	worker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == assetLinksPath && len(r.Header.Values(loginHeader)) != 0 {
			t.Error("relay synthesized an identity for DAL")
		}
		setTestPeer(r)
		owner.ServeHTTP(w, r)
	}))
	defer worker.Close()
	p := relayTestRoute()
	p.WorkerAddr = worker.Listener.Addr().(*net.TCPAddr).AddrPort()
	p.HubIP = p.WorkerAddr.Addr()
	tr := relayTransport(p, worker.Client().Transport.(*http.Transport).TLSClientConfig)
	if tr.Proxy != nil || !tr.DisableKeepAlives || !tr.DisableCompression {
		t.Fatal("ambient proxy, connection reuse or compression enabled")
	}
	if conn, err := tr.DialContext(t.Context(), "tcp", RelayAddr); err == nil {
		conn.Close()
		t.Fatal("alternate destination permitted")
	}
	defer tr.CloseIdleConnections()
	hub := httptest.NewUnstartedServer(relayHandler(p, tr))
	hub.Config.ConnContext = testServicePeer(t).connContext
	hub.Start()
	defer hub.Close()
	client := hub.Client()
	client.Timeout = 3 * time.Second
	fetch := func(method, path, login string) *http.Response {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, hub.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = testHubHost + ":443"
		if login != "" {
			r.Header.Set(loginHeader, login)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, method := range []string{"GET", "HEAD"} {
		resp := fetch(method, assetLinksPath, "")
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || resp.ContentLength != int64(len(testAssetLinks())) || resp.Header.Get("Content-Type") != "application/json" ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" || method == "HEAD" && len(data) != 0 || method == "GET" && string(data) != string(testAssetLinks()) {
			t.Error("wrong DAL response through relay", method)
		}
	}
	resp := fetch("GET", "/api/events?mode=live", testOwner)
	// No second event or EOF is available to force a buffered proxy to flush.
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	resp.Body.Close()
	if err != nil || line != "data: 1\n" || resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("first live event was not streamed", err)
	}
	resp = fetch("GET", "/api/events", "other")
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatal("reconnected without reauthentication")
	}
}
