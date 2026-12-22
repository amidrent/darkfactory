package api

import (
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/telemetry"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSignedIngress(t *testing.T) {
	b, e := book.Open(filepath.Join(t.TempDir(), "private", "b.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	key := rand.Text() + rand.Text()
	s := Server{Host: "127.0.0.1:7000", Live: b, MeterKeys: map[string]string{"m": key}}
	body := fmt.Sprintf(`{"At":%d,"Machine":"m","Role":"worker","Total":8,"Online":true}`, time.Now().UnixMilli())
	send := func(raw string, n int) int {
		r := httptest.NewRequest("POST", "/api/sample", strings.NewReader(raw))
		r.Host = s.Host
		for range n {
			r.Header.Add("X-Signature", telemetry.Sign(key, []byte(raw)))
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	if send(body, 1) != http.StatusForbidden {
		t.Fatal("write authority")
	}
	s.Write = true
	if send(body, 1) != http.StatusServiceUnavailable {
		t.Fatal("nil store must fail closed")
	}
	path, err := telemetry.BookStorePath(b)
	if err != nil {
		t.Fatal(err)
	}
	s.Telemetry, err = telemetry.OpenStore(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Telemetry.Close()
	for _, c := range []struct {
		raw string
		n   int
	}{{body, 2}, {body, 0}, {body + "{}", 1}, {`{"machine":"m",` + body[1:], 1}, {body + strings.Repeat(" ", 65536), 1}} {
		if send(c.raw, c.n) != http.StatusForbidden {
			t.Fatal("ambiguous signed input")
		}
	}
	if send(body, 1) != http.StatusNoContent || send(body, 1) != http.StatusForbidden {
		t.Fatal("expected one commit and a denied replay")
	}
	if rev, err := s.Telemetry.Revision(t.Context()); err != nil || rev != 1 {
		t.Fatalf("revision=%d err=%v", rev, err)
	}
	if n, err := b.Count(); err != nil || n != 0 {
		t.Fatalf("meter wrote to Book: count=%d err=%v", n, err)
	}
}
func TestRollingClock(t *testing.T) {
	b, e := book.Open(filepath.Join(t.TempDir(), "private", "b.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	s := Server{Host: "127.0.0.1:7000", Live: b, Secret: rand.Text() + rand.Text()}
	now := time.Now().UTC().Truncate(time.Second)
	end := now.Add(-48 * time.Hour).UnixMilli()
	if e = b.Change(end, "run", func(x *book.Tx) error {
		x.Put(book.Run{ID: "r", Start: end - 60000, End: end, Role: "worker"})
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		path string
		work int64
	}{{"", 0}, {"window=7d", 60000}, {"window=7d&at=" + now.Add(-49*time.Hour).Format(time.RFC3339), 0}, {"window=7d&from=" + now.Add(-time.Hour).Format(time.RFC3339), -1}, {"window=8d", -1}} {
		r := httptest.NewRequest("GET", "/api/state?mode=live&"+tc.path, nil)
		r.Host = s.Host
		r.Header.Set("Authorization", "Bearer "+s.Secret)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if tc.work < 0 {
			if w.Code != http.StatusForbidden {
				t.Fatal(tc.path)
			}
			continue
		}
		var out Snapshot
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Diagnostics.Work != tc.work {
			t.Fatal(tc.path, w.Code, out.Diagnostics)
		}
	}
}
