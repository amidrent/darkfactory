package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"df3/internal/api"
	"df3/internal/fault"
	"df3/internal/strict"
	"golang.org/x/sys/unix"
)

var errTailnetConfig = fault.New("SERVE_TAILNET_CONFIG", "Check the private listener configuration, pins and assertions")

type tailnetFlags struct {
	files, origins, owners []string
	localAddrs, localUIDs  []string
}

func (o *tailnetFlags) register(f *flag.FlagSet) {
	// Keep every assertion, including repeated flags. No last-writer wins.
	collect := func(dst *[]string) func(string) error {
		return func(v string) error { *dst = append(*dst, v); return nil }
	}
	f.Func("tailnet-config", "private worker listener configuration", collect(&o.files))
	f.Func("local-tailscale-addr", "loopback backend for local Tailscale Serve", collect(&o.localAddrs))
	f.Func("local-tailscale-uid", "local tailscaled UID (default 0)", collect(&o.localUIDs))
	f.Func("public-origin", "assert the pinned HTTPS origin", collect(&o.origins))
	f.Func("tailscale-owner", "assert the pinned owner login", collect(&o.owners))
}

func (o tailnetFlags) worker(addr string, privateLive bool) (*tailnetEndpoint, error) {
	localServe := len(o.localAddrs)+len(o.localUIDs) != 0
	// Unlike envCompatStrict, never trim an identity or repair a malformed
	// origin. Check the aliases even if a flag already supplied a value.
	for _, pair := range []struct {
		name string
		dst  *[]string
	}{{"PUBLIC_ORIGIN", &o.origins}, {"TAILSCALE_OWNER", &o.owners}} {
		a, b := os.Getenv("DF_"+pair.name), os.Getenv("DF3_"+pair.name)
		if !localServe && a != "" && b != "" && a != b {
			return nil, fault.New("ENV_CONFLICT", "Conflicting values set for DF_"+pair.name+" and DF3_"+pair.name)
		}
		for _, value := range []string{a, b} {
			if value != "" {
				*pair.dst = append(*pair.dst, value)
			}
		}
	}
	ap, err := netip.ParseAddrPort(addr)
	local := err == nil && ap.Addr() == netip.MustParseAddr("127.0.0.1") && ap.String() == addr
	if localServe {
		if !privateLive || !local || ap.Port() == 0 || len(o.files) != 0 || len(o.localAddrs) != 1 || o.localAddrs[0] == addr ||
			len(o.origins) == 0 || len(o.owners) == 0 || len(o.localUIDs) > 1 {
			return nil, errTailnetConfig
		}
		cfg := api.LocalTailnetConfig{ListenAddr: o.localAddrs[0], Origin: o.origins[0], OwnerLogin: o.owners[0]}
		if !cfg.Matches(o.origins[1:], o.owners[1:]) {
			return nil, errTailnetConfig
		}
		if len(o.localUIDs) == 1 {
			uid, err := strconv.ParseUint(o.localUIDs[0], 10, 32)
			if err != nil {
				return nil, errTailnetConfig
			}
			cfg.ServeUID = uint32(uid)
		}
		return &tailnetEndpoint{localServe: &cfg}, nil
	}
	for _, origin := range o.origins {
		if !api.ValidMiniOrigin(origin) {
			return nil, fault.New("PUBLIC_ORIGIN", "Supply an HTTPS origin with an optional port and no path")
		}
	}
	if len(o.files)+len(o.origins)+len(o.owners) == 0 {
		if !local {
			return nil, fault.New("SERVE_LOOPBACK", "Use --addr 127.0.0.1:PORT")
		}
		return nil, nil
	}
	if len(o.files) != 1 || !privateLive || !local || ap.Port() == 0 {
		return nil, errTailnetConfig
	}
	endpoint, err := loadTailnet(o.files[0], false)
	if err != nil || !endpoint.route.Matches(o.origins, o.owners) {
		return nil, errTailnetConfig
	}
	return endpoint, nil
}

// Private JSON, with exactly one role per file. All material is read once;
// rotation requires a restart. Each peer_cert_files entry is one pinned PEM
// leaf with the exact peer's IP SAN. During rotation the second (old) pin
// additionally requires an explicit RFC3339 overlap_until, at most 24h out.
type tailnetFile struct {
	api.TailnetRoute
	CertFile      string    `json:"cert_file"`
	KeyFile       string    `json:"key_file"`
	PeerCertFiles []string  `json:"peer_cert_files"`
	OverlapUntil  time.Time `json:"overlap_until,omitzero"`

	AssetLinksFile string `json:"asset_links_file,omitempty"` // worker only

	// Hub only. Attest header replacement only after verifying Serve; the
	// independent kernel socket check remains mandatory on every connection.
	Listen                string  `json:"listen,omitempty"`
	ServeUID              *uint32 `json:"serve_uid,omitempty"`
	ServeReplacesIdentity bool    `json:"serve_replaces_identity,omitempty"`
}

type tailnetEndpoint struct {
	route      api.TailnetRoute
	tls        *tls.Config
	worker     api.TailnetConfig
	serveUID   uint32
	localServe *api.LocalTailnetConfig
}

func tailnetBytes(path string) ([]byte, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errTailnetConfig
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
			return nil, errTailnetConfig
		}
		if dir == "/" {
			break
		}
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, errTailnetConfig
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode != unix.S_IFREG|0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Size < 1 || st.Size > 65536 {
		return nil, errTailnetConfig
	}
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || int64(len(data)) != st.Size {
		return nil, errTailnetConfig
	}
	return data, nil
}

func loadTailnet(path string, relay bool) (*tailnetEndpoint, error) {
	raw, err := tailnetBytes(path)
	if err != nil {
		return nil, err
	}
	var cfg tailnetFile
	fields, ok := strict.Object(raw)
	if !ok || json.Unmarshal(raw, &cfg) != nil || !cfg.Matches(nil, nil) {
		return nil, errTailnetConfig
	}
	required := []string{"origin", "owner_login", "hub_ip", "worker_addr", "cert_file", "key_file", "peer_cert_files"}
	if relay {
		required = append(required, "listen", "serve_uid", "serve_replaces_identity")
		if cfg.Listen != api.RelayAddr || cfg.ServeUID == nil || !cfg.ServeReplacesIdentity {
			return nil, errTailnetConfig
		}
	} else {
		required = append(required, "asset_links_file")
	}
	now := time.Now()
	switch len(cfg.PeerCertFiles) {
	case 1:
	case 2:
		required = append(required, "overlap_until")
		if !cfg.OverlapUntil.After(now) || cfg.OverlapUntil.After(now.Add(24*time.Hour)) {
			return nil, errTailnetConfig
		}
	default:
		return nil, errTailnetConfig
	}
	if len(fields) != len(required) {
		return nil, errTailnetConfig
	}
	for _, name := range required {
		if fields[name] == nil {
			return nil, errTailnetConfig
		}
	}
	tlsConfig, pins, err := cfg.mutualTLS(relay)
	if err != nil {
		return nil, err
	}
	ep := &tailnetEndpoint{route: cfg.TailnetRoute, tls: tlsConfig}
	if relay {
		ep.serveUID = *cfg.ServeUID
	} else {
		dal, err := tailnetBytes(cfg.AssetLinksFile)
		if err != nil {
			return nil, err
		}
		ep.worker = api.TailnetConfig{Origin: cfg.Origin, OwnerLogin: cfg.OwnerLogin, PeerIP: cfg.HubIP, PeerCertSHA256: pins, AssetLinks: dal}
	}
	return ep, nil
}

func serviceLeaf(path string, ip netip.Addr, usage x509.ExtKeyUsage) (*x509.Certificate, error) {
	raw, err := tailnetBytes(path)
	block, rest := pem.Decode(raw)
	if err != nil || block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errTailnetConfig
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil || leaf.IsCA {
		return nil, errTailnetConfig
	}
	// A leaf, not a general issuer, is the private trust anchor. Check time,
	// service use and address before opening even the loopback socket.
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: ip.String(), KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
		return nil, errTailnetConfig
	}
	return leaf, nil
}

func (cfg tailnetFile) mutualTLS(relay bool) (*tls.Config, [][sha256.Size]byte, error) {
	localIP, peerIP := cfg.WorkerAddr.Addr(), cfg.HubIP
	localUse, peerUse := x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth
	if relay {
		localIP, peerIP, localUse, peerUse = peerIP, localIP, peerUse, localUse
	}
	local, err := serviceLeaf(cfg.CertFile, localIP, localUse)
	if err != nil {
		return nil, nil, err
	}
	key, err := tailnetBytes(cfg.KeyFile)
	if err != nil {
		return nil, nil, err
	}
	pair, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: local.Raw}), key)
	if err != nil {
		return nil, nil, errTailnetConfig
	}
	roots := x509.NewCertPool()
	var pins [][sha256.Size]byte
	for _, path := range cfg.PeerCertFiles {
		peer, err := serviceLeaf(path, peerIP, peerUse)
		if err != nil || bytes.Equal(peer.RawSubjectPublicKeyInfo, local.RawSubjectPublicKeyInfo) {
			return nil, nil, errTailnetConfig
		}
		pin := sha256.Sum256(peer.Raw)
		if len(pins) > 0 && pins[0] == pin {
			return nil, nil, errTailnetConfig
		}
		pins = append(pins, pin)
		roots.AddCert(peer)
	}
	t := &tls.Config{MinVersion: tls.VersionTLS13, SessionTicketsDisabled: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.VerifiedChains) == 0 || len(cs.PeerCertificates) == 0 {
				return errTailnetConfig
			}
			pin := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if pin == pins[0] || len(pins) == 2 && pin == pins[1] && time.Now().Before(cfg.OverlapUntil) {
				return nil
			}
			return errTailnetConfig
		},
	}
	if relay {
		t.RootCAs, t.ServerName = roots, peerIP.String()
		t.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
	} else {
		t.Certificates = []tls.Certificate{pair}
		t.ClientAuth, t.ClientCAs = tls.RequireAndVerifyClientCert, roots
		t.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			peer, err := netip.ParseAddrPort(hello.Conn.RemoteAddr().String())
			if err != nil || peer.Addr() != peerIP || peer.Port() == 0 {
				return nil, errTailnetConfig
			}
			return nil, nil // use this same pinned configuration
		}
	}
	return t, pins, nil
}

// A syntactically valid address in shared space is not proof this node owns
// it. Never fall through to an unspecified bind or the default outbound IP.
func onTailnet(ip netip.Addr) bool {
	dev, err := net.InterfaceByName("tailscale0")
	if err != nil || dev.Flags&net.FlagUp == 0 {
		return false
	}
	addrs, err := dev.Addrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		if prefix, err := netip.ParsePrefix(addr.String()); err == nil && prefix.Addr() == ip {
			return true
		}
	}
	return false
}

func runTailnetRelay(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("tailnet-relay", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var paths []string
	f.Func("config", "private hub relay configuration", func(v string) error { paths = append(paths, v); return nil })
	if f.Parse(args) != nil || f.NArg() != 0 || len(paths) != 1 {
		return errTailnetConfig
	}
	ep, err := loadTailnet(paths[0], true)
	if err != nil || !onTailnet(ep.route.HubIP) {
		return errTailnetConfig
	}
	srv, err := api.NewRelayServer(ep.route, ep.tls, ep.serveUID)
	if err != nil {
		return errTailnetConfig
	}
	err = serveWithWarmup(ctx, srv, nil)
	if err == http.ErrServerClosed {
		return nil
	}
	return fault.Wrap("SERVE_LISTEN", "Check the pinned hub loopback port", err)
}

type workerListeners struct {
	local, remote *http.Server
	app           *api.Server
	ep            *tailnetEndpoint
	mu            sync.Mutex // Close may race with post-admission listener setup.
	closed        bool
}

func (ep *tailnetEndpoint) listeners(local *http.Server, app *api.Server) *workerListeners {
	pair := &workerListeners{local: local, app: app, ep: ep}
	if ep.localServe != nil {
		return pair
	}
	pair.remote = &http.Server{
		Addr: ep.route.WorkerAddr.String(), TLSConfig: ep.tls, DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second,
		MaxHeaderBytes: 16384, ErrorLog: log.New(io.Discard, "", 0),
	}
	pair.remote.SetKeepAlivesEnabled(false)
	return pair
}

func (s *workerListeners) Close() error {
	s.mu.Lock()
	s.closed = true
	remote := s.remote
	s.mu.Unlock()
	if remote != nil {
		_ = remote.Close()
	}
	return s.local.Close()
}

func (s *workerListeners) ListenAndServe() error {
	if s.ep.localServe == nil && !onTailnet(s.ep.route.WorkerAddr.Addr()) {
		return errTailnetConfig
	}
	return s.serveBoth(net.Listen)
}

// Snapshot after serveVerified has admitted the Book and attached the
// matching telemetry store, but before either listener is bound.
func (s *workerListeners) prepareRemote() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return http.ErrServerClosed
	}
	var err error
	if cfg := s.ep.localServe; cfg != nil {
		s.remote, err = api.NewLocalTailnetServer(*s.app, *cfg)
	} else {
		s.remote.Handler, err = api.NewTailnetHandler(*s.app, s.ep.worker)
	}
	if err != nil {
		return errTailnetConfig
	}
	return nil
}

func (s *workerListeners) serveBoth(listen func(string, string) (net.Listener, error)) error {
	if err := s.prepareRemote(); err != nil {
		return err
	}
	// Acquire both exact sockets before serving either. A bind failure or
	// unexpected exit on either side tears the whole pair down.
	network := "tcp"
	if s.ep.localServe != nil {
		network = "tcp4"
	}
	remote, err := listen(network, s.remote.Addr)
	if err != nil {
		return err
	}
	defer remote.Close()
	local, err := listen("tcp4", s.local.Addr)
	if err != nil {
		return err
	}
	defer local.Close()
	if s.ep.localServe == nil {
		remote = tls.NewListener(remote, s.remote.TLSConfig)
	}
	done := make(chan error, 2)
	go func() { done <- s.remote.Serve(remote) }()
	go func() { done <- s.local.Serve(local) }()
	err = <-done
	_ = s.Close()
	<-done
	return err
}
