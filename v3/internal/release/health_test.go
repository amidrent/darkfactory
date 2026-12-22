package release

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// Exercise the HTTP client and response checks without opening any sockets.
type probeResponse struct {
	t    *testing.T
	url  string
	code int
	body string
}

func (r probeResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.String() != r.url {
		r.t.Fatalf("unexpected probe: %s %s", req.Method, req.URL)
	}
	h := make(http.Header)
	if r.code == http.StatusFound {
		h.Set("Location", "https://redirect.invalid/")
	}
	return &http.Response{StatusCode: r.code, Header: h, Body: io.NopCloser(strings.NewReader(r.body))}, nil
}

func TestLocksAndProbe(t *testing.T) {
	p, _ := testPipeline(t, publishingProject, "main", "public")
	p.Fallback = nil
	p.Probe = "http://127.0.0.1:8080/version"
	if !p.Valid() {
		t.Fatal("enrolled version probe")
	}
	sha := strings.Repeat("a", 40)
	for _, healthy := range []string{`"healthy":true`, `"healthy":false,"HEALTHY":true`, `"healthy":true,"healthy":true`} {
		body := `{"sha":"` + sha + `",` + healthy + `}`
		got, err := p.probe(t.Context(), sha, probeResponse{t, p.Probe, http.StatusOK, body})
		if (got == sha && err == nil) != (healthy == `"healthy":true`) {
			t.Fatal("smoke", healthy, err)
		}
	}
	p.Probe = "http://invalid/version"
	if p.Valid() {
		t.Fatal("unsafe origin")
	}
}

func TestExplicitRepoAndHealth(t *testing.T) {
	p, spy := testPipeline(t, publishingProject, "main", "public")
	p.Fallback = nil
	p.HealthURL = "http://127.0.0.1:8080/health/ready"
	if !p.Valid() {
		t.Fatal("enrolled health probe")
	}
	sha := strings.Repeat("b", 40)
	for _, code := range []int{http.StatusOK, http.StatusNoContent, http.StatusFound, http.StatusBadGateway} {
		got, err := p.probe(t.Context(), sha, probeResponse{t, p.HealthURL, code, ""})
		if (got == sha && err == nil) != (code == http.StatusOK) {
			t.Fatal(code, err)
		}
	}
	for _, bad := range []string{"http://localhost:80", "http://127.0.0.1:80/../private", "https://example.invalid", "http://127.0.0.1:80/x?foo", "http://[::1]:80"} {
		p.HealthURL = bad
		if p.Valid() {
			t.Fatal(bad)
		}
	}
	p.HealthURL = ""
	p.Fallback = spy
	if got, err := p.Step(t.Context(), "smoke", sha); got != sha || err != nil || len(spy.stages) != 1 || spy.stages[0] != "smoke" {
		t.Fatal("smoke hook", spy.stages, err)
	}
}
