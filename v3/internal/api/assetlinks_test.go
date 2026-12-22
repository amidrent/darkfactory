package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func testAssetLinks() []byte {
	return []byte(`[{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":"test.example.privateapp","sha256_cert_fingerprints":["` + strings.Repeat("AB:", 31) + `CD"]}}]` + "\n")
}

func TestAssetLinksRejectInvalidDeployment(t *testing.T) {
	s := testOwnerServer(t)
	valid := string(testAssetLinks())
	for _, raw := range []string{
		"", "[]", "null", "{}", valid + "[]", strings.Repeat(" ", 65536) + valid,
		"[" + strings.TrimSpace(valid)[1:len(strings.TrimSpace(valid))-1] + "," + valid[1:],
		strings.Replace(valid, `"relation"`, `"Relation"`, 1),
		strings.Replace(valid, `"target"`, `"other":true,"target"`, 1),
		strings.Replace(valid, `"namespace"`, `"namespace":"android_app","namespace"`, 1),
		strings.Replace(valid, `"namespace"`, `"extra":null,"namespace"`, 1),
		strings.Replace(valid, "android_app", "web", 1),
		strings.Replace(valid, "handle_all_urls", "other", 1),
		strings.Replace(valid, `"delegate_permission`, `"other","delegate_permission`, 1),
		strings.Replace(valid, "test.example.privateapp", "bad", 1),
		strings.Replace(valid, "privateapp", "l1test", 1),
		strings.Replace(valid, "AB:", "", 1), strings.Replace(valid, "AB:", "XX:", 1),
		strings.Replace(valid, `"AB:`, `null,"AB:`, 1),
	} {
		cfg := testTailnetConfig()
		cfg.AssetLinks = []byte(raw)
		if h, err := NewTailnetHandler(s, cfg); h != nil || err == nil {
			t.Fatal("invalid association enabled tailnet handler")
		}
	}
}

func testAssociation(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	setTestPeer(r)
	r.Host = testHubHost + ":443"
	return r
}

func TestAssetLinksOnlyExactRequest(t *testing.T) {
	s := testOwnerServer(t)
	h := testTailnet(t, s)
	want := testAssetLinks()
	get := checkResponse(t, h, testAssociation("GET", assetLinksPath), 200)
	head := checkResponse(t, h, testAssociation("HEAD", assetLinksPath), 200)
	if !bytes.Equal(get.Body.Bytes(), want) || head.Body.Len() != 0 || !reflect.DeepEqual(get.Header(), head.Header()) ||
		get.Header().Get("Content-Type") != "application/json" || get.Header().Get("Content-Length") != strconv.Itoa(len(want)) ||
		get.Header().Get("X-Content-Type-Options") != "nosniff" || get.Header().Get("Cache-Control") != "no-store" || get.Header().Get("Set-Cookie") != "" {
		t.Fatal("DAL response differs from deployed bytes or GET/HEAD contract")
	}
	for _, target := range []string{
		assetLinksPath + "?", assetLinksPath + "?v=1", assetLinksPath + "/", assetLinksPath + ".bak",
		"/.well-known", "/.well-known/", "/.well-known/other", "/.well-known/../.well-known/assetlinks.json",
		"//.well-known/assetlinks.json", "/.well-known//assetlinks.json", "/.well-known/./assetlinks.json",
		"/%2ewell-known/assetlinks.json", "/.well-known/%61ssetlinks.json", "/.well-known%2Fassetlinks.json",
		"/.well-known/assetlinks%2ejson", "/.well-known/%2561ssetlinks.json", "/.well-known/ASSETLINKS.JSON",
		testHubOrigin + assetLinksPath, "/miniapp" + assetLinksPath,
	} {
		for _, method := range []string{"GET", "HEAD"} {
			checkResponse(t, h, testAssociation(method, target), 403)
			checkResponse(t, h, testOwnerRequest(method, target, ""), 403)
		}
	}
	for _, method := range []string{"OPTIONS", "POST", "DELETE", "PUT", "PATCH"} {
		checkResponse(t, h, testAssociation(method, assetLinksPath), 403)
	}
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Host = s.Host },
		func(r *http.Request) { r.Host = "other.example.test" },
		func(r *http.Request) { r.TLS = nil },
		func(r *http.Request) { r.TLS.VerifiedChains = nil },
		func(r *http.Request) { r.TLS.PeerCertificates[0].Raw = []byte("not pinned") },
		func(r *http.Request) { r.RemoteAddr = "127.0.0.1:12345" },
		func(r *http.Request) { r.RequestURI += "?" },
		func(r *http.Request) { r.URL.RawPath = assetLinksPath },
		func(r *http.Request) { r.URL.Path = "/" },
		func(r *http.Request) { r.URL.ForceQuery = true },
		func(r *http.Request) { r.URL.RawQuery = "v=1" },
		func(r *http.Request) { r.ContentLength = -1 },
		func(r *http.Request) { r.ContentLength = 1 },
		func(r *http.Request) { r.TransferEncoding = []string{"chunked"} },
		func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("x")) },
	} {
		r := testAssociation("GET", assetLinksPath)
		change(r)
		checkResponse(t, h, r, 403)
	}
	for _, path := range []string{"/", "/assets/app.js", "/icons/app.svg", "/manifest.webmanifest", "/sw.js", "/healthz", "/api/state", "/api/events", "/api/incidents"} {
		checkResponse(t, h, testAssociation("GET", path), 403)
	}
	r := testAssociation("GET", assetLinksPath)
	r.Host = s.Host
	r.Header.Set("Authorization", "Bearer "+s.Secret)
	if w := checkResponse(t, s, r, 404); bytes.Contains(w.Body.Bytes(), want) {
		t.Fatal("loopback served DAL")
	}
}
