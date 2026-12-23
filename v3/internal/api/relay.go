package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const RelayAddr = "127.0.0.1:17314"

// TailnetRoute is the shared, private pin set. Host is HTTP authority only:
// it never participates in DNS resolution or selects the TLS destination.
type TailnetRoute struct {
	Origin     string         `json:"origin"`
	OwnerLogin string         `json:"owner_login"`
	HubIP      netip.Addr     `json:"hub_ip"`
	WorkerAddr netip.AddrPort `json:"worker_addr"`
}

func (p TailnetRoute) Matches(origins, logins []string) bool {
	origin, host, ok := canonicalHTTPSOrigin(p.Origin)
	_, ipErr := netip.ParseAddr(host)
	worker := p.WorkerAddr.Addr()
	if !ok || !strings.Contains(host, ".") || strings.Contains(host, ":") || ipErr == nil || !validLogin(p.OwnerLogin) ||
		!tailnetIP(p.HubIP) || !tailnetIP(worker) || p.HubIP == worker || p.HubIP.BitLen() != worker.BitLen() || p.WorkerAddr.Port() != 7313 {
		return false
	}
	for _, assertion := range origins {
		if value, _, ok := canonicalHTTPSOrigin(assertion); !ok || value != origin {
			return false
		}
	}
	for _, assertion := range logins {
		if assertion != p.OwnerLogin {
			return false
		}
	}
	return true
}

// SO_PEERCRED does not authenticate TCP. Query the kernel for the *client*
// socket of this exact established loopback connection, not the listening UID.
// Refuse kernels/namespaces without socket cgroup v2 attribution.
type servePeer struct {
	uid    uint32
	cgroup uint64
}

func loopbackPeer(c net.Conn) (servePeer, bool) {
	src, err := netip.ParseAddrPort(c.RemoteAddr().String())
	dst, dstErr := netip.ParseAddrPort(c.LocalAddr().String())
	if err != nil || dstErr != nil || src.Addr() != netip.MustParseAddr("127.0.0.1") || dst.Addr() != src.Addr() || src.Port() == 0 || dst.Port() == 0 {
		return servePeer{}, false
	}
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return servePeer{}, false
	}
	defer unix.Close(fd)
	// linux/inet_diag.h: inet_diag_req_v2 and inet_diag_msg both carry
	// inet_diag_sockid. Only ports and addresses are in network order.
	const header, request, response = unix.NLMSG_HDRLEN, 56, 72
	var msg [header + request]byte
	order := binary.NativeEndian
	order.PutUint32(msg[:], uint32(len(msg)))
	order.PutUint16(msg[4:], unix.SOCK_DIAG_BY_FAMILY)
	order.PutUint16(msg[6:], unix.NLM_F_REQUEST)
	order.PutUint32(msg[8:], 1)
	q := msg[header:]
	q[0], q[1] = unix.AF_INET, unix.IPPROTO_TCP
	order.PutUint32(q[4:], 1<<1) // TCP_ESTABLISHED
	binary.BigEndian.PutUint16(q[8:], src.Port())
	binary.BigEndian.PutUint16(q[10:], dst.Port())
	copy(q[12:], src.Addr().AsSlice())
	copy(q[28:], dst.Addr().AsSlice())
	order.PutUint64(q[48:], ^uint64(0)) // INET_DIAG_NOCOOKIE
	if unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 1}) != nil ||
		unix.Sendto(fd, msg[:], 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}) != nil {
		return servePeer{}, false
	}
	var buf [4096]byte
	n, from, err := unix.Recvfrom(fd, buf[:], 0)
	kernel, ok := from.(*unix.SockaddrNetlink)
	if err != nil || !ok || kernel.Pid != 0 || n < header+response || int(order.Uint32(buf[:])) != n ||
		order.Uint16(buf[4:]) != unix.SOCK_DIAG_BY_FAMILY || order.Uint32(buf[8:]) != 1 {
		return servePeer{}, false
	}
	r := buf[header:n]
	if r[0] != unix.AF_INET || r[1] != 1 || !bytes.Equal(r[4:40], q[8:44]) || order.Uint32(r[68:]) == 0 {
		return servePeer{}, false
	}
	for attrs := r[response:]; len(attrs) >= 4; {
		size := int(order.Uint16(attrs))
		aligned := (size + 3) &^ 3
		if size < 4 || aligned > len(attrs) {
			break
		}
		const inetDiagCgroupID = 21
		if order.Uint16(attrs[2:]) == inetDiagCgroupID && size == 12 {
			id := order.Uint64(attrs[4:])
			return servePeer{order.Uint32(r[64:]), id}, id != 0
		}
		attrs = attrs[aligned:]
	}
	return servePeer{}, false
}

type serveVerifiedKey struct{}

func (p servePeer) connContext(ctx context.Context, c net.Conn) context.Context {
	if peer, ok := loopbackPeer(c); !ok || peer != p {
		_ = c.Close() // reject before even reading a request line
		return ctx
	}
	return context.WithValue(ctx, serveVerifiedKey{}, true)
}

// Pin the system service, not a shared UID or a caller's assertion. Restart
// either kind of Serve listener when tailscaled's cgroup is recreated.
func tailscaledPeer(uid uint32) (servePeer, bool) {
	const service = "/sys/fs/cgroup/system.slice/tailscaled.service"
	var fs unix.Statfs_t
	var st unix.Stat_t
	if unix.Statfs(service, &fs) != nil || fs.Type != unix.CGROUP2_SUPER_MAGIC || unix.Lstat(service, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Ino == 0 {
		return servePeer{}, false
	}
	return servePeer{uid, st.Ino}, true
}

func (p servePeer) server(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr: addr, ConnContext: p.connContext, Handler: handler,
		ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 45 * time.Second, MaxHeaderBytes: 16384, DisableGeneralOptionsHandler: true,
		ErrorLog: log.New(io.Discard, "", 0),
	}
}

// NewRelayServer requires both the pinned mTLS route and the local Serve peer.
func NewRelayServer(p TailnetRoute, client *tls.Config, serveUID uint32) (*http.Server, error) {
	if !p.Matches(nil, nil) || client == nil || client.InsecureSkipVerify || client.RootCAs == nil || client.VerifyConnection == nil ||
		client.GetClientCertificate == nil || client.ServerName != p.WorkerAddr.Addr().String() {
		return nil, errors.New("unavailable relay pins or service isolation")
	}
	peer, ok := tailscaledPeer(serveUID)
	if !ok {
		return nil, errors.New("unavailable relay pins or service isolation")
	}
	return peer.server(RelayAddr, relayHandler(p, relayTransport(p, client))), nil
}

func relayTransport(p TailnetRoute, client *tls.Config) *http.Transport {
	dialer := net.Dialer{Timeout: 5 * time.Second, LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(p.HubIP, 0))}
	return &http.Transport{
		// No environment proxy, DNS, alternate destination or connection reuse
		// across rotation/reauthentication. In particular, never replay writes.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != p.WorkerAddr.String() {
				return nil, errors.New("unexpected relay destination")
			}
			return dialer.DialContext(ctx, network, addr)
		},
		TLSClientConfig: client.Clone(), DisableKeepAlives: true, DisableCompression: true,
		TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 15 * time.Second, MaxResponseHeaderBytes: 16384,
	}
}

func relayError(w http.ResponseWriter, status int) {
	securityHeaders(w.Header(), true)
	w.WriteHeader(status)
}

func relayHandler(p TailnetRoute, transport http.RoundTripper) http.Handler {
	origin, host, _ := canonicalHTTPSOrigin(p.Origin)
	profile := tailnetHandler{origin: origin, login: p.OwnerLogin}
	denied := errors.New("worker denied request")
	proxy := &httputil.ReverseProxy{
		Transport: transport, FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if err == denied {
				relayError(w, http.StatusForbidden)
				return
			}
			relayError(w, http.StatusServiceUnavailable)
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			in, out := pr.In, pr.Out
			out.URL = &url.URL{Scheme: "https", Host: p.WorkerAddr.String(), Path: in.URL.Path, RawQuery: in.URL.RawQuery}
			out.Host = host
			// Construct, don't filter. Neither forwarding/identity headers nor
			// credentials, signatures, cookies or replay hints cross this hop.
			out.Header = make(http.Header)
			if in.URL.Path != assetLinksPath {
				out.Header.Set(loginHeader, in.Header.Get(loginHeader))
				if len(in.Header.Values("Origin")) != 0 {
					out.Header.Set("Origin", origin)
				}
				for _, key := range []string{"Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Content-Type"} {
					if value := in.Header.Get(key); value != "" {
						out.Header.Set(key, value)
					}
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusForbidden {
				return denied
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 && resp.StatusCode < 400 || resp.StatusCode >= 500 || resp.Header.Get("Location") != "" {
				return errors.New("unexpected worker response")
			}
			return nil
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(serveVerifiedKey{}) != true || !profile.relayRequest(r) {
			relayError(w, http.StatusForbidden)
			return
		}
		if r.URL.Path == "/api/events" {
			deadline := time.Now().Add(tailnetStreamLifetime)
			ctx, cancel := context.WithDeadline(r.Context(), deadline)
			defer cancel()
			_ = http.NewResponseController(w).SetWriteDeadline(deadline)
			r = r.WithContext(ctx)
		}
		proxy.ServeHTTP(w, r)
	})
}

func (t *tailnetHandler) relayRequest(r *http.Request) bool {
	origin, _, ok := canonicalHTTPSOrigin("https://" + r.Host)
	if !ok || origin != t.origin || !unambiguousTarget(r) || len(r.TransferEncoding) != 0 || len(r.Trailer) != 0 {
		return false
	}
	for _, key := range []string{"Host", "Trailer", "Transfer-Encoding", "Content-Encoding", "Upgrade", "Expect"} {
		if len(r.Header.Values(key)) != 0 {
			return false
		}
	}
	for _, key := range []string{loginHeader, "Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Content-Type", "Content-Length", "Authorization", "Connection"} {
		if values := r.Header.Values(key); len(values) > 1 || len(values) == 1 && strings.Contains(values[0], ",") {
			return false
		}
	}
	if lengths := r.Header.Values("Content-Length"); len(lengths) == 1 && lengths[0] != strconv.FormatInt(r.ContentLength, 10) {
		return false
	}
	if v := r.Header.Get("Connection"); v != "" && !strings.EqualFold(v, "close") && !strings.EqualFold(v, "keep-alive") {
		return false
	}
	path := r.URL.Path
	if path == assetLinksPath {
		return isAssetLinksRequest(r)
	}
	if r.Header.Get(loginHeader) != t.login || !t.sameOrigin(r) || !tailnetQuery(r.URL) {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return r.ContentLength == 0 && (ownerAsset(path) || r.Method == http.MethodGet &&
			(path == "/api/state" || path == "/api/scorecard" || path == "/api/events"))
	case http.MethodPost:
		if r.ContentLength <= 0 || r.ContentLength > 65536 || r.Header.Get("Content-Type") != "application/json" ||
			r.URL.RawQuery != "" && (path == "/api/incidents/ack" || r.URL.RawQuery != "mode=live") {
			return false
		}
		switch path {
		case "/api/request", "/api/answer", "/api/decide", "/api/decide/revoke", "/api/incidents/ack":
			return true
		}
	}
	return false
}
