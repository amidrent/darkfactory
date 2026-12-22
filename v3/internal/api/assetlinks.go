package api

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"df3/internal/strict"
)

const assetLinksPath = "/.well-known/assetlinks.json"

var (
	androidPackage  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$`)
	certFingerprint = regexp.MustCompile(`(?i)^([0-9a-f]{2}:){31}[0-9a-f]{2}$`)
)

// Validate the single private release statement without re-encoding it. In
// particular, encoding/json's case-insensitive field matching is not enough.
func validAssetLinks(raw []byte) bool {
	var statements []map[string]json.RawMessage
	if len(raw) > 65536 || strict.Decode(raw, &statements) != nil || len(statements) != 1 || len(statements[0]) != 2 {
		return false
	}
	var relations, fingerprints []string
	var target map[string]json.RawMessage
	var namespace, pkg string
	return json.Unmarshal(statements[0]["relation"], &relations) == nil && len(relations) == 1 &&
		relations[0] == "delegate_permission/common.handle_all_urls" &&
		json.Unmarshal(statements[0]["target"], &target) == nil && len(target) == 3 &&
		json.Unmarshal(target["namespace"], &namespace) == nil && namespace == "android_app" &&
		json.Unmarshal(target["package_name"], &pkg) == nil && len(pkg) <= 255 && androidPackage.MatchString(pkg) &&
		!strings.Contains(strings.ToLower(pkg), "l1test") &&
		json.Unmarshal(target["sha256_cert_fingerprints"], &fingerprints) == nil && len(fingerprints) == 1 &&
		certFingerprint.MatchString(fingerprints[0])
}

// Check the original target, not a cleaned path from a mux or file server.
// The relay must perform this same check before constructing its upstream URL.
func isAssetLinksRequest(r *http.Request) bool {
	lengths := r.Header.Values("Content-Length")
	if r.Method != http.MethodGet && r.Method != http.MethodHead ||
		r.RequestURI != assetLinksPath || r.URL.Path != assetLinksPath || r.URL.RawPath != "" ||
		r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.IsAbs() || r.URL.Host != "" ||
		r.ContentLength != 0 || len(lengths) > 1 || len(lengths) == 1 && lengths[0] != "0" ||
		len(r.TransferEncoding) != 0 || len(r.Trailer) != 0 || len(r.Header.Values("Trailer")) != 0 ||
		len(r.Header.Values("Transfer-Encoding")) != 0 || len(r.Header.Values("Content-Encoding")) != 0 {
		return false
	}
	if r.Body == nil || r.Body == http.NoBody {
		return true
	}
	var b [1]byte
	n, err := r.Body.Read(b[:])
	return n == 0 && err == io.EOF
}

func (t *tailnetHandler) serveAssetLinks(w http.ResponseWriter, r *http.Request) {
	if !isAssetLinksRequest(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(t.assetLinks)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, t.assetLinks)
	}
}
