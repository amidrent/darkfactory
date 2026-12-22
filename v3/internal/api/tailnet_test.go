package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"df3/internal/book"
	"df3/internal/telemetry"
)

const (
	testHubHost   = "hub.example.test"
	testHubOrigin = "https://" + testHubHost
	testOwner     = "owner-login"
	testRelayLeaf = "synthetic relay certificate"
)

func testPeerIP() netip.Addr { return netip.AddrFrom4([4]byte{100, 64, 0, 1}) }

func testTailnetConfig() TailnetConfig {
	return TailnetConfig{Origin: testHubOrigin, OwnerLogin: testOwner, PeerIP: testPeerIP(),
		PeerCertSHA256: [][sha256.Size]byte{sha256.Sum256([]byte(testRelayLeaf))}, AssetLinks: testAssetLinks()}
}

func testOwnerServer(t *testing.T) Server {
	t.Helper()
	live, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { live.Close() })
	if err := live.Change(1, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: "lab", Name: "Lab", Rank: 1, Slots: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return Server{Host: "127.0.0.1:7313", Live: live, Write: true, Secret: rand.Text() + rand.Text(),
		PublicOrigin: testHubOrigin, TailscaleOwner: testOwner,
		AuthProbe: func(time.Time) []telemetry.AuthWarning { return nil },
		Assets: fstest.MapFS{
			"index.html": {Data: []byte("private shell")}, "assets/app.js": {Data: []byte("private app")},
			"icons/app.svg": {Data: []byte("private icon")}, "sw.js": {Data: []byte("private worker")},
			"manifest.webmanifest": {Data: []byte("{}")}, ".well-known/other": {Data: []byte("private sibling")},
		}}
}

func testTailnet(t *testing.T, s Server) http.Handler {
	t.Helper()
	h, err := NewTailnetHandler(s, testTailnetConfig())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func setTestPeer(r *http.Request) {
	leaf := &x509.Certificate{Raw: []byte(testRelayLeaf)}
	r.RemoteAddr = netip.AddrPortFrom(testPeerIP(), 12345).String()
	r.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
}

func testOwnerRequest(method, target, body string) *http.Request {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	setTestPeer(r)
	r.Host = testHubHost
	r.Header.Set(loginHeader, testOwner)
	r.Header.Set("Origin", testHubOrigin)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func checkResponse(t *testing.T, h http.Handler, r *http.Request, want int) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want || (want == 403 || want == 503) && w.Body.Len() != 0 || w.Header().Get("Location") != "" || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("%s %s: HTTP %d, %d bytes, want %d without redirect or CORS", r.Method, r.RequestURI, w.Code, w.Body.Len(), want)
	}
	return w
}

func TestLoopbackSocketAndBrowserWriteBoundary(t *testing.T) {
	s := testOwnerServer(t)
	local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7313}
	other := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 7313}
	for _, tc := range []struct {
		listener, peer *net.TCPAddr
		origin, site   string
		want           int
	}{
		{other, local, "", "", 403},
		{local, other, "", "", 403},
		{local, local, testHubOrigin, "same-origin", 403},
		{local, local, "http://" + s.Host, "same-site", 403},
		{local, local, "", "same-origin", 403},
		{local, local, "http://" + s.Host, "same-origin", 204},
	} {
		ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, tc.listener)
		r := httptest.NewRequestWithContext(ctx, "POST", "/api/request", strings.NewReader(`{"Project":"lab","Text":"Local work","Outcome":"Green"}`))
		r.Host, r.RemoteAddr = s.Host, tc.peer.String()
		r.Header.Set("Authorization", "Bearer "+s.Secret)
		r.Header.Set("Content-Type", "application/json")
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if tc.site != "" {
			r.Header.Set("Sec-Fetch-Site", tc.site)
		}
		checkResponse(t, s, r, tc.want)
	}
}

func TestTailnetConfigSnapshot(t *testing.T) {
	s := testOwnerServer(t)
	for _, change := range []func(*Server, *TailnetConfig){
		func(s *Server, _ *TailnetConfig) { s.Demo, s.Live = s.Live, nil },
		func(s *Server, _ *TailnetConfig) { s.MiniOnly = true },
		func(s *Server, _ *TailnetConfig) { s.PublicOrigin = "https://elsewhere.example.test" },
		func(s *Server, _ *TailnetConfig) { s.TailscaleOwner = "Owner-Login" },
		func(_ *Server, c *TailnetConfig) { c.OwnerLogin = "" },
		func(s *Server, c *TailnetConfig) { s.TailscaleOwner, c.OwnerLogin = "", "one,two" },
		func(s *Server, c *TailnetConfig) { s.TailscaleOwner, c.OwnerLogin = "", " bad" },
		func(s *Server, c *TailnetConfig) { s.PublicOrigin, c.Origin = "", "http://"+testHubHost },
		func(s *Server, c *TailnetConfig) { s.PublicOrigin, c.Origin = "", testHubOrigin+":7313" },
		func(_ *Server, c *TailnetConfig) { c.PeerIP = netip.Addr{} },
		func(_ *Server, c *TailnetConfig) { c.PeerIP = netip.MustParseAddr("192.0.2.1") },
		func(_ *Server, c *TailnetConfig) { c.PeerCertSHA256 = nil },
		func(_ *Server, c *TailnetConfig) { c.PeerCertSHA256[0] = [32]byte{} },
		func(_ *Server, c *TailnetConfig) { c.AssetLinks = nil },
	} {
		app, cfg := s, testTailnetConfig()
		change(&app, &cfg)
		if h, err := NewTailnetHandler(app, cfg); err == nil || h != nil {
			t.Fatal("accepted incomplete or conflicting profile")
		}
	}
	cfg := testTailnetConfig()
	cfg.Origin = "https://HUB.EXAMPLE.TEST:443"
	cfg.PeerCertSHA256 = append(cfg.PeerCertSHA256, sha256.Sum256([]byte("rotating")))
	s.Demo = s.Live
	h, err := NewTailnetHandler(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	clear(cfg.PeerCertSHA256)
	clear(cfg.AssetLinks)
	s.Live, s.Write, s.TailscaleOwner = nil, false, "changed"
	r := testOwnerRequest("GET", "/api/state", "")
	r.Host = "HUB.EXAMPLE.TEST:443"
	r.Header.Set("Origin", "https://HUB.EXAMPLE.TEST:443")
	w := checkResponse(t, h, r, 200)
	var snapshot Snapshot
	if json.Unmarshal(w.Body.Bytes(), &snapshot) != nil || snapshot.Demo || !snapshot.Writable {
		t.Fatal("mutable profile or implicit demo")
	}
	if w := checkResponse(t, h, testOwnerRequest("GET", assetLinksPath, ""), 200); w.Body.String() != string(testAssetLinks()) {
		t.Fatal("mutable deployment bytes")
	}
}

func TestTailnetPeerLoginAndAllowlist(t *testing.T) {
	s := testOwnerServer(t)
	h := testTailnet(t, s)
	for _, path := range []string{"/", "/sw.js", "/manifest.webmanifest", "/assets/app.js", "/icons/app.svg", "/api/state", "/api/scorecard"} {
		t.Run(path, func(t *testing.T) {
			r := testOwnerRequest("GET", path, "")
			r.Header.Del("Origin")
			r.Header.Del("Sec-Fetch-Site")
			w := checkResponse(t, h, r, 200)
			head := w.Header()
			if !strings.Contains(head.Get("Content-Security-Policy"), "frame-ancestors 'none'") || strings.Contains(head.Get("Content-Security-Policy"), "unsafe-inline") ||
				head.Get("X-Frame-Options") != "DENY" || head.Get("Cache-Control") != "no-store" || head.Get("X-Content-Type-Options") != "nosniff" || head.Get("Referrer-Policy") != "no-referrer" {
				t.Fatal("missing owner response protections")
			}
			for _, change := range []func(*http.Request){
				func(r *http.Request) { r.TLS = nil },
				func(r *http.Request) { r.TLS.VerifiedChains = nil },
				func(r *http.Request) { r.TLS.PeerCertificates[0].Raw = []byte("another relay") },
				func(r *http.Request) { r.RemoteAddr = netip.AddrPortFrom(testPeerIP().Next(), 12345).String() },
				func(r *http.Request) { r.Host = s.Host },
				func(r *http.Request) { r.Host += ":7313" },
				func(r *http.Request) { r.Header.Del(loginHeader) },
				func(r *http.Request) { r.Header.Set(loginHeader, "") },
				func(r *http.Request) { r.Header.Set(loginHeader, "Owner-Login") },
				func(r *http.Request) { r.Header.Set(loginHeader, testOwner+" ") },
				func(r *http.Request) { r.Header.Set(loginHeader, "\t"+testOwner) },
				func(r *http.Request) { r.Header.Set(loginHeader, testOwner+","+testOwner) },
				func(r *http.Request) { r.Header.Add(loginHeader, testOwner) },
				func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+s.Secret) },
				func(r *http.Request) { r.Header.Del(loginHeader); r.Header.Set("Authorization", "Bearer "+s.Secret) },
				func(r *http.Request) { r.Header.Set("Origin", "http://"+s.Host) },
				func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
			} {
				r := testOwnerRequest("GET", path, "")
				change(r)
				checkResponse(t, h, r, 403)
			}
		})
	}
	for _, path := range []string{
		"/miniapp/", "/miniapp/api/state", "/healthz", "/?mode=demo", "/?m%6fde=demo", "/api/state?mode=demo",
		"/api/state?mode=live&mode=demo", "/api/state?%6dode=live", "/api/snapshot", "/api/sample", "/api/track",
		"/api/factory-events", "/api/factory-events/ack", "/api/incidents", "/api/request", "/api/unknown",
		"/assets/../index.html", "//api/state", "/%61pi/state", "/api%2fstate", "/api/state?", "/index.html",
	} {
		checkResponse(t, h, testOwnerRequest("GET", path, ""), 403)
	}
	for _, path := range []string{"/api/sample", "/api/factory-events/ack", "/api/track", "/api/state", "/healthz", "/miniapp/api/request"} {
		checkResponse(t, h, testOwnerRequest("POST", path, `{}`), 403)
	}
	for _, method := range []string{"OPTIONS", "HEAD", "DELETE", "PUT"} {
		checkResponse(t, h, testOwnerRequest(method, "/api/state", ""), 403)
	}
	for _, host := range []string{testHubHost, s.Host} {
		r := testOwnerRequest("GET", "/api/state", "")
		r.Host = host
		r.Header.Del(loginHeader)
		r.Header.Set("Authorization", "Bearer "+s.Secret)
		checkResponse(t, s, r, 403)
	}
}

func TestTailnetWriteContract(t *testing.T) {
	s := testOwnerServer(t)
	h := testTailnet(t, s)
	const path = "/api/request"
	const body = `{"Project":"lab","Text":"New work","Outcome":"Green"}`
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Origin", "") },
		func(r *http.Request) { r.Header.Set("Origin", "null") },
		func(r *http.Request) { r.Header.Set("Origin", testHubOrigin+"/") },
		func(r *http.Request) { r.Header.Set("Origin", "http://"+testHubHost) },
		func(r *http.Request) { r.Header.Add("Origin", testHubOrigin) },
		func(r *http.Request) { r.Header.Set("Origin", testHubOrigin+", "+testHubOrigin) },
		func(r *http.Request) { r.Header.Del("Sec-Fetch-Site") },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") },
		func(r *http.Request) { r.Header.Add("Sec-Fetch-Site", "same-origin") },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin, cross-site") },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Mode", "navigate") },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Dest", "iframe") },
		func(r *http.Request) { r.Header.Add("Content-Type", "application/json") },
		func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
		func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") },
		func(r *http.Request) { r.Header.Del(loginHeader) },
		func(r *http.Request) { r.TLS = nil },
	} {
		r := testOwnerRequest("POST", path, body)
		change(r)
		checkResponse(t, h, r, 403)
	}
	for _, suffix := range []string{"?mode=demo", "?at=", "?from=1", "?mode=live&mode=live", "?", "?m%6fde=live", "/"} {
		checkResponse(t, h, testOwnerRequest("POST", path+suffix, body), 403)
	}
	for _, raw := range []string{body + "{}", body + strings.Repeat(" ", 65537-len(body)), `{"Profile":null,` + body[1:], `{"extra":1,` + body[1:], `{"project":"lab",` + body[1:]} {
		checkResponse(t, h, testOwnerRequest("POST", path, raw), 403)
	}
	s.Write = false
	checkResponse(t, testTailnet(t, s), testOwnerRequest("POST", path, body), 403)
	r := testOwnerRequest("POST", path, body+strings.Repeat(" ", 65536-len(body)))
	r.Header.Set("Sec-Fetch-Mode", "cors")
	r.Header.Set("Sec-Fetch-Dest", "empty")
	checkResponse(t, h, r, 204)
	st, err := s.Live.View(0)
	if err != nil || len(st.Requests) != 1 || st.Seq != 2 {
		t.Fatal("denied write reached Book or valid write was replayed")
	}
}

func TestTailnetAnswerRequiresCurrentSHAAndExplicitChoice(t *testing.T) {
	s := testOwnerServer(t)
	h := testTailnet(t, s)
	task := book.Task{ID: "T1", Project: "lab", SHA: strings.Repeat("1", 40)}
	if err := s.Live.Change(2, "ask", func(x *book.Tx) error {
		x.Put(task)
		return x.Ask(task, "red_stop", "Confirm outcome", false)
	}); err != nil {
		t.Fatal(err)
	}
	answer := func(raw string, status int) {
		t.Helper()
		checkResponse(t, h, testOwnerRequest("POST", "/api/answer?mode=live", raw), status)
	}
	valid := fmt.Sprintf(`{"ID":"Q1","SHA":%q,"Choice":1,"Reason":"Stop"}`, task.SHA)
	answer(strings.Replace(valid, task.SHA, strings.Repeat("2", 40), 1), 403)
	answer(strings.Replace(valid, `"Choice":1`, `"Choice":null`, 1), 403)
	answer(strings.Replace(valid, `"Choice":1,`, "", 1), 403)
	answer(valid, 204)
	answer(valid, 403)
	if state, err := s.Live.View(0); err != nil || state.Tasks[task.ID].Status != "stopped" || len(state.Decisions) != 1 {
		t.Fatal("not exactly one SHA-bound answer")
	}
}

func TestTailnetStaleReview(t *testing.T) {
	s := testOwnerServer(t)
	h := testTailnet(t, s)
	if err := s.Live.Change(2, "reviews", func(x *book.Tx) error {
		first, err := x.RecordSpecReview(book.SpecReview{CaseID: "case", Project: "lab", SpecPath: "spec.md", Round: 1, Status: "revise",
			Findings: []book.SpecFinding{{ID: "F1", Status: "open", ResolutionMarker: "User decision needed"}}})
		if err != nil {
			return err
		}
		_, err = x.RecordSpecReview(book.SpecReview{CaseID: "case", Project: "lab", SpecPath: "spec.md", Round: 2, PreviousID: first.ID, Status: "pass"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"F1", "ROUND_CAP"} {
		body := fmt.Sprintf(`{"Project":"lab","Kind":"spec_finding","CaseID":"case","Ref":%q,"Outcome":"approved","Reason":"Old page"}`, ref)
		checkResponse(t, h, testOwnerRequest("POST", "/api/decide", body), 403)
	}
}

func TestTailnetUnavailable(t *testing.T) {
	s := testOwnerServer(t)
	h := testTailnet(t, s)
	s.Live.Close()
	for _, path := range []string{"/api/state", "/api/scorecard", "/api/events"} {
		checkResponse(t, h, testOwnerRequest("GET", path, ""), 503)
	}
	checkResponse(t, h, testOwnerRequest("POST", "/api/request", `{"Project":"lab","Text":"Work","Outcome":"Green"}`), 503)
}

func TestIncidentServerRoutes(t *testing.T) {
	for _, profile := range []string{"loopback", "tailnet"} {
		t.Run(profile, func(t *testing.T) {
			s := testOwnerServer(t)
			id, track := strings.Repeat("a", 32), strings.Repeat("b", 32)
			if err := s.Live.Change(100, "start", func(x *book.Tx) error {
				_, _, err := x.StartTrack(book.TrackRun{ID: track, Project: "lab", Kind: book.TrackKindBenchmark, Provider: "none", Family: "none", Model: "none", Start: 100}, strings.Repeat("c", 64))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.Live.Change(200, "finish", func(x *book.Tx) error {
				_, _, err := x.FinishTrack(book.TrackRun{ID: track, Project: "lab", End: 200, DurationMS: 100, Status: book.TrackStatusInfraFailed, SummaryCode: book.TrackSummaryLaunchFailed}, strings.Repeat("d", 64))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.Live.Change(300, "report", func(x *book.Tx) error {
				x.Put(book.Signal{ID: "circuit:" + id, Kind: "circuit", Ref: track, At: x.At})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var h http.Handler = s
			read := "/api/incidents"
			if profile == "tailnet" {
				h, read = testTailnet(t, s), "/api/state"
			}
			request := func(method, path, body string) *http.Request {
				r := testOwnerRequest(method, path, body)
				if profile == "loopback" {
					r.Host, r.TLS = s.Host, nil
					r.Header.Del(loginHeader)
					r.Header.Set("Authorization", "Bearer "+s.Secret)
					r.Header.Set("Origin", "http://"+s.Host)
				}
				return r
			}
			get := func(path string) map[string]OwnerIncident {
				w := checkResponse(t, h, request("GET", path, ""), 200)
				var v Snapshot
				if json.Unmarshal(w.Body.Bytes(), &v) != nil || strings.Contains(w.Body.String(), "circuit:") || strings.Contains(w.Body.String(), "circuit_ack:") {
					t.Fatal("bad incident projection")
				}
				return v.Incidents
			}
			want := OwnerIncident{ID: id, Project: "lab", TrackID: track, Attempts: 3, AtMS: 300}
			if got := get(read); len(got) != 1 || got[id] != want {
				t.Fatal("missing owner incident")
			}
			const ack = "/api/incidents/ack"
			body := fmt.Sprintf(`{"id":%q,"expected_at_ms":300}`, id)
			for _, suffix := range []string{"?", "?mode=demo", "?mode=live", "?at=300"} {
				checkResponse(t, h, request("POST", ack+suffix, body), 403)
			}
			r := request("POST", ack, body)
			r.Header.Del("Origin")
			checkResponse(t, h, r, 403)
			checkResponse(t, h, request("POST", ack, strings.Replace(body, "300", "299", 1)), 403)
			checkResponse(t, h, request("POST", ack, body), 204)
			checkResponse(t, h, request("POST", ack, body), 403)
			if len(get(read)) != 0 || get("/api/state?at=1970-01-01T00:00:00.300Z")[id] != want {
				t.Fatal("ack changed the historical cut or failed to close incident")
			}
			st, err := s.Live.View(0)
			if err != nil || st.Seq != 5 || st.Signals["circuit_ack:"+id].Ref != "circuit:"+id || len(st.Decisions) != 0 {
				t.Fatal("wrong ack binding or replay")
			}
		})
	}
}

type boundedRecorder struct {
	*sseRecorder
	deadline time.Time
}

func (w *boundedRecorder) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func TestTailnetSSEReauth(t *testing.T) {
	h := testTailnet(t, testOwnerServer(t))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := testOwnerRequest("GET", "/api/events?mode=live", "").WithContext(ctx)
	w := &boundedRecorder{sseRecorder: &sseRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}}
	start := time.Now()
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(w, r) }()
	select {
	case <-w.flushed:
	case <-time.After(2 * time.Second):
		t.Fatal("no SSE flush")
	}
	cancel()
	<-done
	if w.Body.String() != "data: 1\n\n" || !w.deadline.After(start) || w.deadline.After(time.Now().Add(5*time.Minute)) {
		t.Fatal("unexpected SSE payload or unbounded connection")
	}
	r.Header.Set(loginHeader, "other")
	checkResponse(t, h, r.WithContext(t.Context()), 403)
}

func TestTailnetMutualTLS(t *testing.T) {
	// Exercise a real TLS handshake over an ephemeral local socket. Only the
	// network address is substituted; the verified chain comes from net/http.
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	cfg := testTailnetConfig()
	cfg.PeerCertSHA256[0] = sha256.Sum256(der)
	h, err := NewTailnetHandler(testOwnerServer(t), cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = netip.AddrPortFrom(cfg.PeerIP, 12345).String()
		h.ServeHTTP(w, r)
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	client.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}
	for _, tc := range []struct {
		path, login string
		want        int
	}{{"/", testOwner, 200}, {"/", "other", 403}, {assetLinksPath, "", 200}, {assetLinksPath + "?", "", 403}, {"/.well-known/other", "", 403}} {
		r, err := http.NewRequestWithContext(t.Context(), "GET", server.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = testHubHost
		if tc.login != "" {
			r.Header.Set(loginHeader, tc.login)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s: got %d, want %d", tc.path, resp.StatusCode, tc.want)
		}
	}
}
