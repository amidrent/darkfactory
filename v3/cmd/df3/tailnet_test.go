package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"df3/internal/api"
	"df3/internal/book"
)

func tailnetMaterial(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeTailnetConfig(t *testing.T, cfg tailnetFile) string {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return tailnetMaterial(t, raw)
}

func tailnetCert(t *testing.T, ip netip.Addr, use x509.ExtKeyUsage) (string, string) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1), IPAddresses: []net.IP{ip.AsSlice()}, ExtKeyUsage: []x509.ExtKeyUsage{use},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(2 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return tailnetMaterial(t, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		tailnetMaterial(t, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}))
}

func tailnetFixtures(t *testing.T) (worker, relay tailnetFile) {
	t.Helper()
	hub := netip.AddrFrom4([4]byte{100, 64, 0, 1})
	worker.TailnetRoute = api.TailnetRoute{Origin: "https://hub.example.test", OwnerLogin: "owner-login", HubIP: hub, WorkerAddr: netip.AddrPortFrom(hub.Next(), 7313)}
	relay.TailnetRoute = worker.TailnetRoute
	worker.CertFile, worker.KeyFile = tailnetCert(t, worker.WorkerAddr.Addr(), x509.ExtKeyUsageServerAuth)
	relay.CertFile, relay.KeyFile = tailnetCert(t, hub, x509.ExtKeyUsageClientAuth)
	worker.PeerCertFiles, relay.PeerCertFiles = []string{relay.CertFile}, []string{worker.CertFile}
	worker.AssetLinksFile = tailnetMaterial(t, []byte(`[{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":"test.example.app","sha256_cert_fingerprints":["`+strings.Repeat("AB:", 31)+`CD"]}}]`))
	relay.Listen, relay.ServeUID, relay.ServeReplacesIdentity = api.RelayAddr, new(uint32), true
	return worker, relay
}

func TestTailnetPrivateConfigAndPins(t *testing.T) {
	worker, relay := tailnetFixtures(t)
	for _, tc := range []struct {
		cfg   tailnetFile
		relay bool
	}{{worker, false}, {relay, true}} {
		file := writeTailnetConfig(t, tc.cfg)
		if ep, err := loadTailnet(file, tc.relay); err != nil || ep == nil {
			t.Fatal("valid role refused", err)
		}
		reject := func(path string, role bool) {
			t.Helper()
			if ep, err := loadTailnet(path, role); ep != nil || err != errTailnetConfig {
				t.Fatalf("invalid config did not fail closed: %v", err)
			}
		}
		reject(file, !tc.relay)
		for i, mutate := range []func(*tailnetFile){
			func(c *tailnetFile) { c.OwnerLogin = "" },
			func(c *tailnetFile) { c.OwnerLogin += " " },
			func(c *tailnetFile) { c.Origin = "https://*.example.test" },
			func(c *tailnetFile) { c.Origin += ":7313" },
			func(c *tailnetFile) { c.HubIP = netip.MustParseAddr("192.0.2.1") },
			func(c *tailnetFile) { c.HubIP = c.WorkerAddr.Addr() },
			func(c *tailnetFile) { c.WorkerAddr = netip.MustParseAddrPort("0.0.0.0:7313") },
			func(c *tailnetFile) { c.WorkerAddr = netip.MustParseAddrPort("[::]:7313") },
			func(c *tailnetFile) { c.WorkerAddr = netip.MustParseAddrPort("127.0.0.1:7313") },
			func(c *tailnetFile) { c.WorkerAddr = netip.AddrPortFrom(c.WorkerAddr.Addr(), 443) },
			func(c *tailnetFile) { c.HubIP = c.WorkerAddr.Addr().Next() }, // wrong IP SAN
			func(c *tailnetFile) { c.KeyFile = c.CertFile },
			func(c *tailnetFile) { c.PeerCertFiles = nil },
			func(c *tailnetFile) { c.PeerCertFiles = []string{c.CertFile} },
			func(c *tailnetFile) {
				c.PeerCertFiles = append(c.PeerCertFiles, c.PeerCertFiles[0])
				c.OverlapUntil = time.Now().Add(time.Minute)
			},
			func(c *tailnetFile) { c.OverlapUntil = time.Now().Add(time.Minute) },
			func(c *tailnetFile) { c.Listen = "0.0.0.0:17314" },
			func(c *tailnetFile) { c.Listen = "127.0.0.1:17313" },
		} {
			cfg := tc.cfg
			mutate(&cfg)
			if ep, err := loadTailnet(writeTailnetConfig(t, cfg), tc.relay); err != errTailnetConfig || ep != nil {
				t.Fatalf("accepted invalid config %d (relay: %v)", i, tc.relay)
			}
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, prefix := range []string{`{"unknown":0,`, `{"origin":"",`, `{"OWNER_LOGIN":"",`} {
			reject(tailnetMaterial(t, append([]byte(prefix), raw[1:]...)), tc.relay)
		}
		if err := os.Symlink(file, file+".link"); err != nil {
			t.Fatal(err)
		}
		reject(file+".link", tc.relay)
		if err := os.Chmod(file, 0644); err != nil {
			t.Fatal(err)
		}
		reject(file, tc.relay)
	}
	for _, change := range []func(*tailnetFile){
		func(c *tailnetFile) { c.ServeUID = nil },
		func(c *tailnetFile) { c.ServeReplacesIdentity = false },
		func(c *tailnetFile) { c.Listen = "" },
		func(c *tailnetFile) { c.AssetLinksFile = worker.AssetLinksFile },
	} {
		bad := relay
		change(&bad)
		if _, err := loadTailnet(writeTailnetConfig(t, bad), true); err != errTailnetConfig {
			t.Fatal("relay enabled without isolation or with a mixed profile")
		}
	}
	inside := writeTailnetConfig(t, relay)
	if err := os.Mkdir(filepath.Join(filepath.Dir(inside), ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTailnet(inside, true); err != errTailnetConfig {
		t.Fatal("accepted in-tree material")
	}
	if err := os.Chmod(worker.KeyFile, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTailnet(writeTailnetConfig(t, worker), false); err != errTailnetConfig {
		t.Fatal("accepted readable key")
	}
}

// Replace only the network addresses at the edge of real ephemeral sockets.
// Handshakes, connection state and the actual worker handlers are unmodified.
type peerListener struct {
	net.Listener
	peer netip.Addr
}

type peerConn struct {
	net.Conn
	peer net.Addr
}

func (c peerConn) RemoteAddr() net.Addr { return c.peer }

func (l peerListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return peerConn{c, net.TCPAddrFromAddrPort(netip.AddrPortFrom(l.peer, 12345))}, nil
}

func tailnetSocket(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func TestTailnetPinnedWorkerPair(t *testing.T) {
	worker, relay := tailnetFixtures(t)
	load := func(cfg tailnetFile, hub bool) *tailnetEndpoint {
		t.Helper()
		ep, err := loadTailnet(writeTailnetConfig(t, cfg), hub)
		if err != nil {
			t.Fatal(err)
		}
		return ep
	}
	client := load(relay, true).tls
	untrustedHub := relay
	untrustedHub.CertFile, untrustedHub.KeyFile = tailnetCert(t, relay.HubIP, x509.ExtKeyUsageClientAuth)
	untrustedWorker := relay
	otherCert, _ := tailnetCert(t, worker.WorkerAddr.Addr(), x509.ExtKeyUsageServerAuth)
	untrustedWorker.PeerCertFiles = []string{otherCert}
	noCert := client.Clone()
	noCert.GetClientCertificate = nil
	db, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, peer := range []netip.Addr{relay.HubIP, relay.HubIP.Next()} {
		local, remote := tailnetSocket(t), tailnetSocket(t)
		app := &api.Server{Host: local.Addr().String(), Live: db, Secret: rand.Text() + rand.Text(), Write: true}
		pair := load(worker, false).listeners(&http.Server{Handler: app, Addr: app.Host}, app)
		done := make(chan error, 1)
		go func() {
			done <- pair.serveBoth(func(network, addr string) (net.Listener, error) {
				switch {
				case network == "tcp" && addr == worker.WorkerAddr.String():
					return peerListener{remote, peer}, nil
				case network == "tcp4" && addr == app.Host:
					return local, nil
				}
				return nil, errors.New("unexpected bind")
			})
		}()
		check := func(cfg *tls.Config, path, login, host, origin string, key bool, want int) {
			t.Helper()
			base := "https://" + remote.Addr().String()
			if cfg == nil {
				base = "http://" + local.Addr().String()
			}
			r, err := http.NewRequestWithContext(t.Context(), "GET", base+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			r.Host = host
			if login != "" {
				r.Header.Set("Tailscale-User-Login", login)
			}
			if origin != "" {
				r.Header.Set("Origin", origin)
			}
			if key {
				r.Header.Set("Authorization", "Bearer "+app.Secret)
			}
			hc := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}, Timeout: 3 * time.Second}
			resp, err := hc.Do(r)
			if err != nil {
				if want != 0 || errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("request failed (want %d): %v", want, err)
				}
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("%s: got %d, want %d", path, resp.StatusCode, want)
			}
			if path == "/.well-known/assetlinks.json" && want == 200 {
				data, _ := io.ReadAll(resp.Body)
				if string(data) != string(pair.ep.worker.AssetLinks) {
					t.Error("DAL bytes changed")
				}
			}
		}
		const host = "hub.example.test:443"
		if peer != relay.HubIP {
			check(client, "/api/state", worker.OwnerLogin, host, "", false, 0)
		} else {
			check(client, "/api/state", worker.OwnerLogin, host, worker.Origin, false, 200)
			check(client, "/.well-known/assetlinks.json", "", host, "", false, 200)
			check(client, "/api/state", "other", host, "", false, 403)
			check(client, "/api/state", "", host, "", true, 403)
			check(client, "/api/sample", worker.OwnerLogin, host, "", false, 403)
			check(nil, "/api/state", "", app.Host, "", true, 200)
			check(nil, "/api/state", worker.OwnerLogin, app.Host, "", true, 403)
			check(nil, "/", "", host, "", false, 403)
			check(nil, "/healthz", "", app.Host, worker.Origin, false, 403)
			for _, bad := range []*tls.Config{noCert, load(untrustedHub, true).tls, load(untrustedWorker, true).tls} {
				check(bad, "/.well-known/assetlinks.json", "", host, "", false, 0)
			}
		}
		// Losing just one listener must close its sibling too.
		_ = pair.remote.Close()
		select {
		case err := <-done:
			if err != http.ErrServerClosed {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("listener pair did not stop")
		}
		if conn, err := net.DialTimeout("tcp4", app.Host, time.Second); err == nil {
			conn.Close()
			t.Fatal("loopback left serving after peer shutdown")
		}
	}
}

func TestTailnetAtomicBindAndRotation(t *testing.T) {
	worker, relay := tailnetFixtures(t)
	old, _ := tailnetCert(t, relay.HubIP, x509.ExtKeyUsageClientAuth)
	worker.PeerCertFiles = append(worker.PeerCertFiles, old)
	for _, until := range []time.Time{{}, time.Now().Add(-time.Minute), time.Now().Add(25 * time.Hour)} {
		worker.OverlapUntil = until
		if _, err := loadTailnet(writeTailnetConfig(t, worker), false); err != errTailnetConfig {
			t.Fatal("accepted missing, expired or unbounded overlap")
		}
	}
	worker.OverlapUntil = time.Now().Add(time.Hour)
	ep, err := loadTailnet(writeTailnetConfig(t, worker), false)
	if err != nil || len(ep.worker.PeerCertSHA256) != 2 {
		t.Fatal("bounded rotation not admitted", err)
	}
	// Exercise the handshake callback after the cutoff without sleeping or
	// relying on a restart to remove the secondary certificate from the pool.
	worker.OverlapUntil = time.Now().Add(-time.Minute)
	after, _, err := worker.mutualTLS(false)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range worker.PeerCertFiles {
		leaf, err := serviceLeaf(path, relay.HubIP, x509.ExtKeyUsageClientAuth)
		if err != nil {
			t.Fatal(err)
		}
		cs := tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
		if ep.tls.VerifyConnection(cs) != nil || (after.VerifyConnection(cs) == nil) != (i == 0) {
			t.Fatal("rotation did not expire just the secondary pin")
		}
	}
	db, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	busy := tailnetSocket(t)
	app := &api.Server{Live: db, Host: busy.Addr().String()}
	for _, first := range []bool{true, false} {
		pair := ep.listeners(&http.Server{Addr: app.Host}, app)
		ln := tailnetSocket(t)
		calls := 0
		err := pair.serveBoth(func(network, addr string) (net.Listener, error) {
			calls++
			if first || calls == 2 {
				return net.Listen("tcp4", app.Host) // real collision
			}
			return ln, nil
		})
		if err == nil || first && calls != 1 || !first && calls != 2 {
			t.Fatal("partial start or fallback on bind collision")
		}
		if !first && !errors.Is(ln.Close(), net.ErrClosed) {
			t.Fatal("first socket left open after second bind failed")
		}
	}
	ep.worker.AssetLinks = []byte("[]")
	if err := ep.listeners(&http.Server{}, app).serveBoth(func(_, _ string) (net.Listener, error) {
		t.Fatal("bound with invalid DAL")
		return nil, nil
	}); err != errTailnetConfig {
		t.Fatal(err)
	}
}

const (
	localServeOrigin = "https://worker.example.test:7313"
	localServeOwner  = "local-owner-login"
)

func TestServeLocalTailnetFlags(t *testing.T) {
	clearServeEnv(t)
	t.Setenv("DF_BOOK_HEAD_RECEIPT", "")
	// A valid configuration reaches Book admission, never the bind, on any host.
	root := t.TempDir()
	base := []string{"serve", "--book", filepath.Join(root, "absent.db"), "--head-receipt", filepath.Join(root, "receipt")}
	const addr = "127.0.0.1:17313"
	const alt = "https://WORKER.EXAMPLE.TEST:7313"
	const other = "https://other.example.test"
	identity := []string{"--public-origin", localServeOrigin, "--tailscale-owner", localServeOwner}
	pinned := append(slices.Clone(base), "--local-tailscale-addr", addr)
	valid := append(slices.Clone(pinned), identity...)
	check := func(args []string, accepted bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		err := run(ctx, args)
		if accepted {
			if err == nil || !strings.HasPrefix(err.Error(), "BOOK_OPEN · ") {
				t.Fatalf("valid flags did not reach Book admission: %v", err)
			}
		} else if err != errTailnetConfig {
			t.Fatalf("expected listener configuration error for %v, got %v", args, err)
		}
	}
	check(valid, true)
	check(append(valid, "--public-origin", alt, "--tailscale-owner", localServeOwner, "--local-tailscale-uid", "4294967295"), true)
	check(append(base, "--local-tailscale-addr"), false)
	check(append(base, "--local-tailscale-uid", "0"), false)
	check(append(pinned, "--public-origin", localServeOrigin), false)
	check(append(pinned, "--tailscale-owner", localServeOwner), false)
	check(append([]string{"serve", "--demo", "--local-tailscale-addr", addr}, identity...), false)
	for _, bad := range []string{"", "localhost:17313", "127.0.0.1:7313", "0.0.0.0:17313", "[::1]:17313", "127.0.0.1:017313", "127.0.0.1:0"} {
		check(append(append(slices.Clone(base), identity...), "--local-tailscale-addr", bad), false)
	}
	for _, extra := range [][]string{
		{"--addr", addr}, {"--addr", "0.0.0.0:7313"}, {"--addr", "127.0.0.1:0"}, {"--addr", "127.0.0.1:07313"},
		{"--mini-only"}, {"--mini-origin", other}, {"--tailnet-config", "missing"}, {"--local-tailscale-addr", addr},
		{"--local-tailscale-uid"}, {"--local-tailscale-uid="}, {"--local-tailscale-uid", "-1"}, {"--local-tailscale-uid", "4294967296"},
		{"--local-tailscale-uid", "abc"}, {"--local-tailscale-uid", "1", "--local-tailscale-uid", "1"},
		{"--public-origin"}, {"--public-origin="}, {"--public-origin", other, "--public-origin", localServeOrigin}, {"--public-origin", localServeOrigin + "/"},
		{"--tailscale-owner"}, {"--tailscale-owner="}, {"--tailscale-owner", "other", "--tailscale-owner", localServeOwner},
	} {
		check(append(valid, extra...), false)
	}
	for _, prefix := range []string{"DF_", "DF3_"} {
		origin, owner := prefix+"PUBLIC_ORIGIN", prefix+"TAILSCALE_OWNER"
		t.Setenv(origin, alt)
		t.Setenv(owner, localServeOwner)
		check(pinned, true)
		check(valid, true)
		t.Setenv(origin, other)
		check(valid, false)
		t.Setenv(origin, "https://127.0.0.1:7313")
		check(pinned, false)
		t.Setenv(origin, localServeOrigin)
		t.Setenv(owner, "bad,login")
		check(pinned, false)
		check(valid, false)
		t.Setenv(origin, "")
		t.Setenv(owner, "")
	}
	t.Setenv("DF_PUBLIC_ORIGIN", alt)
	t.Setenv("DF3_PUBLIC_ORIGIN", localServeOrigin)
	t.Setenv("DF_TAILSCALE_OWNER", localServeOwner)
	t.Setenv("DF3_TAILSCALE_OWNER", localServeOwner)
	check(pinned, true)
	t.Setenv("DF3_PUBLIC_ORIGIN", other)
	check(pinned, false)
	t.Setenv("DF3_PUBLIC_ORIGIN", alt)
	t.Setenv("DF3_TAILSCALE_OWNER", "other")
	check(pinned, false)
}

func TestLocalTailnetWorkerPair(t *testing.T) {
	clearServeEnv(t)
	local, remote := tailnetSocket(t), tailnetSocket(t)
	app := &api.Server{Host: local.Addr().String()}
	cfg := api.LocalTailnetConfig{ListenAddr: remote.Addr().String(), Origin: localServeOrigin, OwnerLogin: localServeOwner}
	endpoint := func(extra ...string) *tailnetEndpoint {
		t.Helper()
		f := flag.NewFlagSet("serve", flag.ContinueOnError)
		var opts tailnetFlags
		opts.register(f)
		args := []string{"--local-tailscale-addr", cfg.ListenAddr, "--public-origin", cfg.Origin, "--tailscale-owner", cfg.OwnerLogin}
		if err := f.Parse(append(args, extra...)); err != nil {
			t.Fatal(err)
		}
		ep, err := opts.worker(app.Host, true)
		if err != nil || ep == nil || ep.localServe == nil || ep.tls != nil || *ep.localServe != cfg {
			t.Fatal("wrong local Serve profile", err)
		}
		return ep
	}
	ep := endpoint() // UID defaults to 0.
	cfg.ServeUID = 1234
	endpoint("--local-tailscale-uid", "1234")
	newPair := func() *workerListeners { return ep.listeners(&http.Server{Addr: app.Host, Handler: app}, app) }
	noBind := func(_, _ string) (net.Listener, error) {
		t.Fatal("listener bound before admission or after cancellation")
		return nil, nil
	}
	if err := newPair().serveBoth(noBind); err != errTailnetConfig {
		t.Fatal("started without a live Book", err)
	}
	closed := newPair()
	_ = closed.Close()
	if err := closed.serveBoth(noBind); err != http.ErrServerClosed {
		t.Fatal("lost early shutdown", err)
	}
	pair := newPair()
	db, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	app.Live = db // like telemetry, only available after listener pair creation
	if _, err := os.Stat("/sys/fs/cgroup/system.slice/tailscaled.service"); os.IsNotExist(err) {
		if err := pair.serveBoth(noBind); err != errTailnetConfig {
			t.Fatal("accepted missing service pin", err)
		}
		return
	}
	// A busy first socket must report a bind failure, not require tailscale0.
	if err := newPair().ListenAndServe(); err == nil || err == errTailnetConfig {
		t.Fatal("expected local bind collision", err)
	}
	first := tailnetSocket(t)
	err = newPair().serveBoth(func(network, addr string) (net.Listener, error) {
		if addr == cfg.ListenAddr {
			return first, nil
		}
		return net.Listen(network, addr) // primary socket is busy
	})
	if err == nil || !errors.Is(first.Close(), net.ErrClosed) {
		t.Fatal("failed second bind did not release the first socket", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- pair.serveBoth(func(network, addr string) (net.Listener, error) {
			switch {
			case network == "tcp4" && addr == cfg.ListenAddr:
				verify := pair.remote.ConnContext
				pair.remote.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
					if _, ok := c.(*net.TCPConn); !ok {
						t.Error("unexpected TLS wrapper on local Serve socket")
					}
					return verify(ctx, c)
				}
				return remote, nil
			case network == "tcp4" && addr == app.Host:
				return local, nil
			}
			return nil, errors.New("unexpected local bind")
		})
	}()
	defer pair.Close()
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get("http://" + app.Host + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal("primary loopback unavailable")
	}
	r, err := http.NewRequestWithContext(t.Context(), "GET", "http://"+cfg.ListenAddr+"/api/state", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Host = strings.TrimPrefix(cfg.Origin, "https://")
	r.Header.Set("Tailscale-User-Login", cfg.OwnerLogin)
	resp, err = client.Do(r)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("ordinary loopback client was not dropped before HTTP", err)
	}
	_ = pair.local.Close()
	select {
	case err := <-done:
		if err != http.ErrServerClosed || !errors.Is(remote.Close(), net.ErrClosed) {
			t.Fatal("secondary listener survived primary shutdown", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("listener pair did not stop")
	}
}

func TestRelayCommandAndUserUnit(t *testing.T) {
	worker, _ := tailnetFixtures(t)
	file := writeTailnetConfig(t, worker)
	for _, args := range [][]string{nil, {"--config", file}, {"--addr", "0.0.0.0:17314", "--config", file}, {"--config", file, "--config", file}} {
		if err := run(t.Context(), append([]string{"tailnet-relay"}, args...)); err != errTailnetConfig {
			t.Fatalf("bad relay flags: %v", err)
		}
	}
	data, err := os.ReadFile("../../ops/cutover/systemd/df-tailnet-relay.service")
	if err != nil {
		t.Fatal(err)
	}
	unit := string(data)
	if !strings.Contains(unit, "\nUMask=0077\n") || !strings.Contains(unit, "\nNoNewPrivileges=true\n") ||
		!strings.Contains(unit, "\nExecStart=%h/.local/bin/dfc tailnet-relay --config %h/") ||
		strings.Contains(unit, "CapabilityBoundingSet=") || strings.Contains(unit, "PrivateDevices=") || strings.Contains(unit, "EnvironmentFile=") {
		t.Fatal("relay must run unprivileged without local credentials")
	}
}
