package api

import (
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
)

// LocalTailnetConfig pins a same-host Tailscale Serve backend. Only the
// public HTTPS authority may include a non-loopback hostname.
type LocalTailnetConfig struct {
	ListenAddr, Origin, OwnerLogin string
	ServeUID                       uint32
}

func validLocalTailnetAddr(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)
	return err == nil && ap.Addr() == netip.MustParseAddr("127.0.0.1") && ap.Port() != 0 && ap.String() == addr
}

func localTailnetOrigin(raw string) (string, string, bool) {
	origin, host, ok := canonicalHTTPSOrigin(raw)
	name, _, _ := strings.Cut(host, ":")
	_, ipErr := netip.ParseAddr(name)
	return origin, host, ok && strings.Contains(name, ".") && ipErr != nil
}

// Matches checks all CLI and environment assertions before opening the Book.
// The kernel pin itself is acquired only when constructing the listener.
func (cfg LocalTailnetConfig) Matches(origins, logins []string) bool {
	origin, _, ok := localTailnetOrigin(cfg.Origin)
	if !ok || !validLogin(cfg.OwnerLogin) || !validLocalTailnetAddr(cfg.ListenAddr) {
		return false
	}
	for _, assertion := range origins {
		if value, _, ok := canonicalHTTPSOrigin(assertion); !ok || value != origin {
			return false
		}
	}
	for _, login := range logins {
		if login != cfg.OwnerLogin {
			return false
		}
	}
	return true
}

// NewLocalTailnetServer accepts plaintext only from the pinned tailscaled
// client socket. There is no fallback to trusting a loopback source address.
func NewLocalTailnetServer(s Server, cfg LocalTailnetConfig) (*http.Server, error) {
	if !validLocalTailnetAddr(cfg.ListenAddr) {
		return nil, errors.New("invalid local tailnet address")
	}
	h, err := NewLocalTailnetHandler(s, cfg.Origin, cfg.OwnerLogin)
	if err != nil {
		return nil, err
	}
	peer, ok := tailscaledPeer(cfg.ServeUID)
	if !ok {
		return nil, errors.New("unavailable local tailnet service isolation")
	}
	return peer.server(cfg.ListenAddr, h), nil
}

// NewLocalTailnetHandler requires the private connection marker installed by
// NewLocalTailnetServer; a request header cannot establish peer identity.
func NewLocalTailnetHandler(s Server, origin, ownerLogin string) (http.Handler, error) {
	origin, host, ok := localTailnetOrigin(origin)
	if !ok || !validLogin(ownerLogin) || s.Live == nil || s.MiniOnly {
		return nil, errors.New("invalid local tailnet configuration")
	}
	profile := tailnetHandler{server: liveOwnerServer(s), origin: origin, login: ownerLogin}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w.Header(), true)
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		if r.Context().Value(serveVerifiedKey{}) != true || r.Host != host || !unambiguousTarget(r) ||
			!localTailnetHeaders(r) || r.Header.Get(loginHeader) != profile.login ||
			!profile.sameOrigin(r) && !localShellNavigation(r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		profile.serveOwner(w, r)
	}), nil
}

func localTailnetHeaders(r *http.Request) bool {
	// net/http consumes transfer framing and declared trailers while parsing.
	if len(r.TransferEncoding) != 0 || len(r.Trailer) != 0 {
		return false
	}
	for _, key := range []string{"Host", "Authorization", "Transfer-Encoding", "Trailer"} {
		if len(r.Header.Values(key)) != 0 {
			return false
		}
	}
	for _, key := range []string{loginHeader, "Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Content-Type", "Content-Length"} {
		if values := r.Header.Values(key); len(values) > 1 || len(values) == 1 && strings.Contains(values[0], ",") {
			return false
		}
	}
	lengths := r.Header.Values("Content-Length")
	return len(lengths) == 0 || lengths[0] == strconv.FormatInt(r.ContentLength, 10)
}

// After checking header cardinality, allow external links to open the shell,
// never to load a subresource, embed it in a frame or invoke an API.
func localShellNavigation(r *http.Request) bool {
	dest := r.Header.Get("Sec-Fetch-Dest")
	return r.Method == http.MethodGet && r.URL.Path == "/" && len(r.Header.Values("Origin")) == 0 &&
		r.Header.Get("Sec-Fetch-Site") == "cross-site" && r.Header.Get("Sec-Fetch-Mode") == "navigate" &&
		(dest == "" || dest == "document")
}
