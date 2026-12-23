package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"df3/internal/book"
)

const (
	tailnetAuth           = "api_tailscale"
	loginHeader           = "Tailscale-User-Login"
	tailnetStreamLifetime = 5 * time.Minute
)

// TailnetConfig comes from the private listener configuration, never from
// HTTP headers. Pins are SHA-256 of the relay's DER leaf (two during rotation).
type TailnetConfig struct {
	Origin, OwnerLogin string
	PeerIP             netip.Addr
	PeerCertSHA256     [][sha256.Size]byte
	AssetLinks         []byte
}

type tailnetHandler struct {
	server                    Server
	origin, login, assetLinks string
	peer                      netip.Addr
	pins                      [][sha256.Size]byte
}

// Tailscale's shared IPv4 space (RFC 6598) and IPv6 ULA prefix. Membership
// alone is never authority: each request must also match the exact peer pins.
func tailnetIP(ip netip.Addr) bool {
	v4 := netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64}), 10)
	v6 := netip.MustParsePrefix("fd7a:115c:a1e0::/48")
	return v4.Contains(ip) || v6.Contains(ip)
}

func validLogin(login string) bool {
	if login == "" {
		return false
	}
	for _, c := range login {
		if c <= ' ' || c > '~' || c == ',' {
			return false
		}
	}
	return true
}

func liveOwnerServer(s Server) Server {
	return Server{Live: s.Live, Assets: s.Assets, Telemetry: s.Telemetry, Write: s.Write, AuthProbe: s.AuthProbe}
}

// NewTailnetHandler snapshots only the live owner capabilities. Neither a
// public Host on Server.ServeHTTP nor a bearer on this listener switches the
// profile. The TLS listener must require and verify client certificates.
func NewTailnetHandler(s Server, cfg TailnetConfig) (http.Handler, error) {
	origin, host, ok := canonicalHTTPSOrigin(cfg.Origin)
	asserted, _, _ := canonicalHTTPSOrigin(s.PublicOrigin)
	pins := cfg.PeerCertSHA256
	_, ipErr := netip.ParseAddr(host)
	hubDNS := ok && strings.Contains(host, ".") && !strings.Contains(host, ":") && ipErr != nil
	assertionsMatch := (s.PublicOrigin == "" || asserted == origin) && (s.TailscaleOwner == "" || s.TailscaleOwner == cfg.OwnerLogin)
	validPins := (len(pins) == 1 || len(pins) == 2 && pins[0] != pins[1]) && !slices.Contains(pins, [sha256.Size]byte{})
	if s.Live == nil || s.MiniOnly || !hubDNS || !assertionsMatch || !validLogin(cfg.OwnerLogin) ||
		!tailnetIP(cfg.PeerIP) || !validPins || !validAssetLinks(cfg.AssetLinks) {
		return nil, errors.New("invalid tailnet configuration")
	}
	return &tailnetHandler{
		server: liveOwnerServer(s),
		origin: origin, login: cfg.OwnerLogin, peer: cfg.PeerIP, pins: slices.Clone(pins), assetLinks: string(cfg.AssetLinks),
	}, nil
}

func (t *tailnetHandler) verifiedPeer(r *http.Request) bool {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	cs := r.TLS
	if err != nil || peer.Port() == 0 || peer.Addr() != t.peer || cs == nil || !cs.HandshakeComplete ||
		len(cs.PeerCertificates) == 0 || len(cs.VerifiedChains) == 0 || len(cs.VerifiedChains[0]) == 0 {
		return false
	}
	leaf := cs.PeerCertificates[0]
	return leaf != nil && len(leaf.Raw) != 0 && leaf.Equal(cs.VerifiedChains[0][0]) &&
		slices.Contains(t.pins, sha256.Sum256(leaf.Raw))
}

func unambiguousTarget(r *http.Request) bool {
	u := r.URL
	return !u.IsAbs() && u.Host == "" && u.User == nil && u.Opaque == "" && u.Fragment == "" && u.RawFragment == "" &&
		u.RawPath == "" && !u.ForceQuery && u.EscapedPath() == u.Path && r.RequestURI == u.RequestURI() &&
		strings.HasPrefix(u.Path, "/") && !strings.ContainsAny(u.Path, `\%`) && !strings.Contains(u.Path, "..") &&
		(u.Path == "/" || u.Path != "/." && fs.ValidPath(u.Path[1:]))
}

// The shell can carry project and historical deep links. Allow URL-encoded
// timestamps, but never an aliased parameter name or a hidden mode switch.
func tailnetQuery(u *url.URL) bool {
	if u.RawQuery == "" {
		return true
	}
	for field := range strings.SplitSeq(u.RawQuery, "&") {
		key, value, ok := strings.Cut(field, "=")
		if !ok || key == "" || strings.ContainsAny(key, "%+") || key == "mode" && value != "live" {
			return false
		}
	}
	if u.Path == "/api/events" {
		return u.RawQuery == "mode=live"
	}
	if !strings.HasPrefix(u.Path, "/api/") {
		q, err := url.ParseQuery(u.RawQuery)
		return err == nil && len(q["mode"]) <= 1
	}
	return true // serveAPI validates the endpoint's exact query schema.
}

func (t *tailnetHandler) sameOrigin(r *http.Request) bool {
	write := r.Method == http.MethodPost
	if write {
		modes, dests := r.Header.Values("Sec-Fetch-Mode"), r.Header.Values("Sec-Fetch-Dest")
		if len(modes) > 1 || len(modes) == 1 && modes[0] != "cors" && modes[0] != "same-origin" ||
			len(dests) > 1 || len(dests) == 1 && dests[0] != "empty" {
			return false
		}
	}
	if origins := r.Header.Values("Origin"); write || len(origins) != 0 {
		if len(origins) != 1 {
			return false
		}
		if origin, _, ok := canonicalHTTPSOrigin(origins[0]); !ok || origin != t.origin {
			return false
		}
	}
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(sites) == 0 {
		return !write
	}
	// A direct launch from the home screen has no referring site.
	return len(sites) == 1 && (sites[0] == "same-origin" || sites[0] == "none" && r.Method == http.MethodGet && r.URL.Path == "/")
}

func (t *tailnetHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	securityHeaders(w.Header(), true)
	origin, _, ok := canonicalHTTPSOrigin("https://" + r.Host)
	if !t.verifiedPeer(r) || !ok || origin != t.origin || !unambiguousTarget(r) || len(r.Header.Values("Authorization")) != 0 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	path := r.URL.Path
	if path == assetLinksPath {
		t.serveAssetLinks(w, r)
		return
	}
	if logins := r.Header.Values(loginHeader); len(logins) != 1 || logins[0] != t.login || !t.sameOrigin(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	t.serveOwner(w, r)
}

// Both authenticated tailnet profiles share this positive route list. The
// relay's public asset association is intentionally outside it.
func (t *tailnetHandler) serveOwner(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !tailnetQuery(r.URL) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if ownerAsset(path) {
			t.server.serveAsset(w, r, path, true)
			return
		}
		if r.Method != http.MethodGet || path != "/api/state" && path != "/api/scorecard" && path != "/api/events" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if path == "/api/events" {
			deadline := time.Now().Add(tailnetStreamLifetime)
			ctx, cancel := context.WithDeadline(r.Context(), deadline)
			defer cancel()
			_ = http.NewResponseController(w).SetWriteDeadline(deadline)
			r = r.WithContext(ctx)
		}
	case http.MethodPost:
		switch path {
		case "/api/request", "/api/answer", "/api/decide", "/api/decide/revoke", "/api/incidents/ack":
		default:
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.RawQuery != "" && (path == "/api/incidents/ack" || r.URL.RawQuery != "mode=live") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	default:
		w.WriteHeader(http.StatusForbidden)
		return
	}
	t.server.serveAPI(w, r, path, false, tailnetAuth)
}

// Recheck the dashboard's actionable finding under the Book writer lock. A
// stale page cannot reopen an old review, reject at cap or use a finding as
// the separate approval required to start a new cycle.
func actionableFinding(s book.State, d book.Decision) bool {
	var latest book.SpecReview
	for _, review := range s.SpecReviews {
		if review.Project == d.Project && review.CaseID == d.CaseID && review.Round > latest.Round {
			latest = review
		}
	}
	if latest.ID == "" || latest.Status == "pass" {
		return false
	}
	atCap := latest.Round >= book.MaxSpecReviewRounds
	if atCap {
		if d.Outcome == "rejected" {
			return false
		}
		for _, other := range s.SpecReviews {
			if other.Project == d.Project && other.SpecPath == latest.SpecPath && other.CaseID != d.CaseID && other.Round == 1 && other.At >= latest.At {
				return false
			}
		}
	}
	for _, f := range latest.Findings {
		if f.Status != "open" && f.Status != "still_open" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(f.ID), book.RoundCapResetRef) {
			return false
		}
		if f.ID == d.Ref && f.ResolutionMarker == "User decision needed" {
			return true
		}
	}
	return atCap && d.Ref == book.RoundCapResetRef && d.Outcome == "approved"
}
