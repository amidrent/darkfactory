package tracking

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"df3/internal/book"
	"df3/internal/usage"
	"golang.org/x/sys/unix"
)

const testProject = "lab"

func testStart(id string) []byte {
	return canonical(startRecord{ID: id, Project: testProject, Kind: "research", Provider: "pi", Family: "openai", Model: "gpt-6.3-astra", Start: 100})
}

func testFinish(id string) []byte {
	return canonical(finishRecord{ID: id, Project: testProject, End: 150, DurationMS: 50, Status: "ok", SummaryCode: "completed"})
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writeGrant(t *testing.T) (string, grant) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "reporter")
	g := grant{ID: "host", Transport: randomID(), SigningKey: randomID(), UsageKey: randomID(), Projects: []string{testProject}}
	check(t, os.WriteFile(path, canonical(g), 0600))
	return path, g
}

func newBook(t *testing.T) (*book.Book, string) {
	t.Helper()
	dir := t.TempDir()
	check(t, os.Chmod(dir, 0700))
	path := filepath.Join(dir, "book.db")
	b, err := book.Open(path)
	check(t, err)
	check(t, b.Change(1, "enroll", func(tx *book.Tx) error {
		tx.Put(book.Project{ID: testProject, Name: testProject})
		return nil
	}))
	return b, path
}

func remote(t *testing.T, dir, url, key string, now time.Time) *Outbox {
	t.Helper()
	o, err := Remote(dir, url, key)
	check(t, err)
	o.now = func() time.Time { return now }
	return o
}

func readPending(t *testing.T, dir, phase, id string) pending {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, phase, id))
	check(t, err)
	var p pending
	check(t, json.Unmarshal(data, &p))
	return p
}

func empty(t *testing.T, dir string, phases ...string) {
	t.Helper()
	for _, phase := range phases {
		names, err := os.ReadDir(filepath.Join(dir, phase))
		check(t, err)
		if len(names) != 0 {
			t.Fatalf("%s: %d records left", phase, len(names))
		}
	}
}

// Exercise a real TCP outage, restart, 503, lost ack after commit and an
// independent reopened SQLite projection. The endpoint uses the same public
// verifier and Tx adapter that the isolated bridge can consume.
func TestOutageRestartOrderedFlushAndDuplicate(t *testing.T) {
	ctx := t.Context()
	key, g := writeGrant(t)
	reporter, err := LoadReporter(key)
	check(t, err)
	b, path := newBook(t)
	dir, id := filepath.Join(t.TempDir(), "queue"), randomID()
	now := time.Now()
	offline := httptest.NewServer(http.NotFoundHandler())
	offline.Close()
	o := remote(t, dir, offline.URL, key, now)
	ack, stats, err := o.Submit(ctx, start, testProject, testStart(id))
	if err != ErrPending || ack.Status != "pending" || stats.Pending != 1 {
		t.Fatalf("offline start: %+v %+v %v", ack, stats, err)
	}
	first := readPending(t, dir, start, id)
	if first.Attempt != 1 || first.Next < now.Add(time.Second).UnixMilli() || first.Next >= now.Add(2*time.Second).UnixMilli() {
		t.Fatal("first backoff")
	}
	ack, stats, err = o.Submit(ctx, start, testProject, append([]byte("\n"), testStart(id)...))
	if err != ErrPending || !ack.Duplicate || stats.Pending != 1 {
		t.Fatalf("duplicate: %+v %+v %v", ack, stats, err)
	}
	if _, _, err := o.Submit(ctx, start, testProject, bytes.Replace(testStart(id), []byte("research"), []byte("colab"), 1)); err != book.ErrTrackConflict {
		t.Fatalf("overwrote pending record: %v", err)
	}
	ack, stats, err = o.Submit(ctx, finish, testProject, testFinish(id))
	if err != ErrPending || ack.Status != "pending" || stats.Pending != 2 {
		t.Fatalf("offline finish: %+v %+v %v", ack, stats, err)
	}
	last := readPending(t, dir, finish, id)
	if last.Attempt != 0 {
		t.Fatal("finish bypassed start")
	}
	for _, file := range []string{"", start, finish, quarantine, reserve, filepath.Join(start, id), filepath.Join(finish, id)} {
		st, err := os.Lstat(filepath.Join(dir, file))
		check(t, err)
		if st.IsDir() && st.Mode().Perm() != 0700 || !st.IsDir() && st.Mode() != 0600 {
			t.Fatal("nonprivate spool")
		}
	}
	for _, body := range [][]byte{canonical(first), canonical(last)} {
		for _, value := range []string{g.Transport, g.SigningKey, g.UsageKey} {
			if bytes.Contains(body, []byte(value)) {
				t.Fatal("credential in spool")
			}
		}
	}
	var mu sync.Mutex
	var phases []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method != http.MethodPost || req.URL.RequestURI() != "/api/track" || req.Header.Get("Content-Type") != "application/json" ||
			len(req.Header.Values("Authorization")) != 1 || !reporter.Authorize(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")) || req.Header.Get("Origin") != "" {
			t.Error("wrong transport contract")
			w.WriteHeader(403)
			return
		}
		body, err := io.ReadAll(req.Body)
		rec, verifyErr := reporter.Verify(body)
		if err != nil || verifyErr != nil || rec.ID() != id || rec.Project() != testProject {
			t.Error("invalid signed envelope")
			w.WriteHeader(400)
			return
		}
		want := first.Body
		if rec.Phase() == finish {
			want = last.Body
		}
		if !bytes.Equal(body, want) {
			t.Error("envelope changed between attempts")
		}
		mu.Lock()
		phases = append(phases, rec.Phase())
		n := len(phases)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(503)
			return
		}
		var ack Ack
		err = b.Change(0, "track_"+rec.Phase(), func(tx *book.Tx) error {
			var err error
			ack, err = rec.Apply(tx)
			return err
		})
		if err != nil {
			t.Errorf("Book rejected delivery: %v", err)
			w.WriteHeader(409)
			return
		}
		if n == 2 {
			w.WriteHeader(503)
			return
		}
		if !ack.Duplicate {
			w.WriteHeader(201)
		}
		_ = json.NewEncoder(w).Encode(ack)
	}))
	defer server.Close()
	for i, delta := range []time.Duration{0, 2, 6, 14} {
		o = remote(t, dir, server.URL, key, now.Add(delta*time.Second))
		stats, err = o.Flush(ctx)
		if i < 3 {
			if err != ErrPending || stats.Pending != 2 || stats.OldestAgeMS != (delta*time.Second).Milliseconds() {
				t.Fatalf("before recovery %d: %+v %v", i, stats, err)
			}
			if !bytes.Equal(first.Body, readPending(t, dir, start, id).Body) {
				t.Fatal("lost original signed bytes")
			}
		} else if err != nil || stats != (Stats{}) {
			t.Fatalf("drain: %+v %v", stats, err)
		}
	}
	for _, tc := range []struct {
		phase string
		raw   []byte
	}{{start, testStart(id)}, {finish, testFinish(id)}} {
		ack, stats, err = o.Submit(ctx, tc.phase, testProject, tc.raw)
		if err != nil || !ack.Duplicate || ack.Status != "ok" || stats != (Stats{}) {
			t.Fatalf("terminal duplicate: %+v %+v %v", ack, stats, err)
		}
	}
	server.Close()
	mu.Lock()
	got := slices.Clone(phases)
	mu.Unlock()
	if !slices.Equal(got, []string{start, start, start, finish, start, finish}) {
		t.Fatalf("order: %v", got)
	}
	empty(t, dir, start, finish, reserve, quarantine)
	b.Close()
	reopened, err := book.OpenExisting(path)
	check(t, err)
	defer reopened.Close()
	s, err := reopened.View(0)
	check(t, err)
	if len(s.TrackRuns) != 1 || s.Seq != 3 || s.TrackRuns[id].Status != "ok" || s.TrackRuns[id].Exit != nil || len(s.TrackRuns[id].PhaseDigests) != 2 || len(s.Tasks)+len(s.Proofs)+len(s.Runs) != 0 {
		t.Fatal("unexpected durable state")
	}
}

func TestHostSignatureAndUsageBinding(t *testing.T) {
	key, g := writeGrant(t)
	r, err := LoadReporter(key)
	check(t, err)
	id := randomID()
	rec, err := r.parse(start, testStart(id))
	check(t, err)
	body := r.sign(rec)
	// An independent v1 vector: no reliance on Go struct field order.
	unsigned := `{"phase":"start","record":` + string(testStart(id)) + `,"reporter_id":"host","version":1}`
	h := hmac.New(sha256.New, []byte(g.SigningKey))
	h.Write([]byte(unsigned))
	if string(body) != `{"attestation":"`+hex.EncodeToString(h.Sum(nil))+`",`+unsigned[1:] {
		t.Fatal("noncanonical envelope")
	}
	if r.Authorize(g.SigningKey) || r.Authorize("") {
		t.Fatal("accepted non-transport key")
	}
	for _, bad := range [][]byte{bytes.Replace(body, []byte("research"), []byte("colab"), 1), bytes.Replace(body, []byte("host"), []byte("peer"), 1), append(body, '{', '}'), []byte(unsigned)} {
		if _, err := r.Verify(bad); err == nil {
			t.Fatal("unverified envelope accepted")
		}
	}
	signer, err := usage.NewSigner(g.ID, []byte(g.UsageKey))
	check(t, err)
	scope := usage.Scope{RunID: id, Attempt: 1, Session: hash([]byte("session")), LaunchNonce: hash([]byte("nonce")), StartMS: 100, EndMS: 150, Backend: "pi", Model: "gpt-6.3-astra"}
	a := usage.UnknownAccounting()
	a.Tokens = usage.Tokens{Known: true, In: 17, Out: 6, CacheKnown: true, Cached: 1}
	a.Charge.Known = true
	receipt, err := signer.SignRecord(hash([]byte("receipt")), scope, a)
	check(t, err)
	f := finishRecord{ID: id, Project: testProject, End: 150, DurationMS: 50, Status: "ok", SummaryCode: "completed", Usage: &receipt}
	done, err := r.parse(finish, canonical(f))
	check(t, err)
	done, err = r.Verify(r.sign(done))
	check(t, err)
	b, _ := newBook(t)
	defer b.Close()
	for _, p := range []Record{rec, done} {
		check(t, b.Change(0, "track_"+p.phase, func(tx *book.Tx) error { _, err := p.Apply(tx); return err }))
	}
	s, err := b.View(0)
	check(t, err)
	run := s.TrackRuns[id]
	if !run.TokensKnown || run.TokensIn != 17 || run.TokensOut != 6 || !run.CacheKnown || run.CachedTokens != 1 || !run.ChargeKnown || run.CostKnown {
		t.Fatal("missing authenticated usage")
	}
	for _, mutate := range []func(*usage.Record){
		func(m *usage.Record) { m.Accounting.Tokens.In++ },
		func(m *usage.Record) { m.Scope.RunID = randomID() },
		func(m *usage.Record) { m.Attestation.KeyID = "other" },
	} {
		bad := receipt
		mutate(&bad)
		f.Usage = &bad
		if _, err := r.parse(finish, canonical(f)); err == nil {
			t.Fatal("forged receipt accepted")
		}
	}
	f.Usage = &receipt
	f.ID = randomID()
	if _, err := r.parse(finish, canonical(f)); err == nil {
		t.Fatal("valid receipt for another run accepted")
	}
}

func TestRemoteTargetAndPrivateGrant(t *testing.T) {
	path, g := writeGrant(t)
	for _, url := range []string{"http://127.0.0.1:18741", "https://[::1]:443"} {
		_, err := Remote(t.TempDir(), url, path)
		check(t, err)
	}
	for _, url := range []string{"http://localhost:80", "http://127.0.0.1", "https://example.org:443", "http://127.0.0.1:0", "http://127.0.0.1:65536", "http://127.0.0.1:080", "http://127.0.0.2:80", "http://127.0.0.1:80/", "http://127.0.0.1:80/api/track", "http://127.0.0.1:80?query", "http://127.0.0.1:80#", "http://user@127.0.0.1:80", "ftp://127.0.0.1:80", "http://[::ffff:127.0.0.1]:80"} {
		if _, err := Remote(t.TempDir(), url, path); err != ErrTarget {
			t.Fatalf("accepted %s", url)
		}
	}
	reject := func(name string) {
		t.Helper()
		if _, err := LoadReporter(name); err != ErrTarget {
			t.Fatal("unsafe grant accepted")
		}
	}
	check(t, os.Chmod(path, 0644))
	reject(path)
	check(t, os.Chmod(path, 0600))
	check(t, os.Symlink(path, path+"-link"))
	reject(path + "-link")
	check(t, os.Symlink(filepath.Dir(path), path+"-dir"))
	reject(filepath.Join(path+"-dir", filepath.Base(path)))
	check(t, unix.Mkfifo(path+"-pipe", 0600))
	reject(path + "-pipe")
	check(t, os.Link(path, path+"-hard"))
	reject(path)
	check(t, os.Remove(path+"-hard"))
	for _, mutate := range []func(*grant){
		func(v *grant) { v.ID = "bad/id" }, func(v *grant) { v.Transport = "short" }, func(v *grant) { v.Transport += "\r\n" },
		func(v *grant) { v.SigningKey = v.Transport }, func(v *grant) { v.UsageKey = v.SigningKey }, func(v *grant) { v.Projects = []string{testProject, testProject} },
		func(v *grant) { v.Projects = nil }, func(v *grant) { v.Projects = []string{"../"} },
	} {
		bad := g
		mutate(&bad)
		check(t, os.WriteFile(path, canonical(bad), 0600))
		reject(path)
	}
	for _, raw := range [][]byte{make([]byte, MaxInput+1), []byte("null"), append([]byte(`{"bearer":null,`), canonical(g)[1:]...), append([]byte(`{"extra":true,`), canonical(g)[1:]...)} {
		check(t, os.WriteFile(path, raw, 0600))
		reject(path)
	}
}

func TestResponseContractAndNoRedirect(t *testing.T) {
	id := randomID()
	key, _ := writeGrant(t)
	a := string(canonical(Ack{id, start, "running", false}))
	dup := strings.Replace(a, "false", "true", 1)
	var redirected atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	defer sink.Close()
	for i, tc := range []struct {
		code int
		body string
		want error
	}{
		{201, a, nil}, {200, dup, nil}, {201, dup, ErrProtocol}, {200, a, ErrProtocol}, {202, a, ErrProtocol}, {204, "", ErrProtocol},
		{201, strings.Replace(a, id, randomID(), 1), ErrProtocol}, {201, strings.Replace(a, "running", "failed", 1), ErrProtocol},
		{201, strings.Replace(a, start, finish, 1), ErrProtocol}, {201, strings.Replace(a, `"duplicate":false,`, "", 1), ErrProtocol},
		{201, strings.Replace(a, "false", "null", 1), ErrProtocol}, {201, `{"duplicate":false,` + a[1:], ErrProtocol},
		{201, `{"debug":true,` + a[1:], ErrProtocol}, {201, a + " {}", ErrProtocol}, {201, a + strings.Repeat(" ", 4097), ErrProtocol},
		{201, "text", ErrProtocol}, {307, a, ErrProtocol}, {400, "", ErrRejected}, {401, "", ErrRejected}, {403, "", ErrRejected},
		{409, `{"ok":false,"error":"TRACK_ORDER"}`, book.ErrTrackOrder}, {409, `{"error":"TRACK_CONFLICT"}`, book.ErrTrackConflict},
		{409, `{"error":"TRACK_ORDER","extra":true}`, ErrRejected}, {409, `{"error":"TRACK_ORDER","ok":true}`, ErrRejected},
		{503, "", ErrPending}, {502, "", ErrPending},
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.body != "text" {
					w.Header().Set("Content-Type", "application/json")
				}
				w.Header().Set("Location", sink.URL)
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			dir := filepath.Join(t.TempDir(), "spool")
			o := remote(t, dir, server.URL, key, time.Now())
			_, stats, err := o.Submit(t.Context(), start, testProject, testStart(id))
			if err != tc.want {
				t.Fatalf("%d: %v, want %v", tc.code, err, tc.want)
			}
			if err == ErrProtocol {
				if ack, _, err := o.Submit(t.Context(), start, testProject, testStart(id)); err != ErrTarget || ack.ID != "" {
					t.Fatal("retry window laundered failed admission into success")
				}
			}
			switch err {
			case ErrRejected, book.ErrTrackConflict:
				if stats.Gaps != 1 || stats.Pending != 0 {
					t.Fatalf("permanent response: %+v", stats)
				}
				empty(t, dir, reserve, start)
			case nil:
				if stats != (Stats{}) {
					t.Fatalf("ack: %+v", stats)
				}
			default:
				if stats.Gaps != 0 || stats.Pending != 1 {
					t.Fatalf("unconfirmed: %+v", stats)
				}
			}
		})
	}
	if redirected.Load() != 0 {
		t.Fatal("followed a redirect")
	}
}

func TestSpoolQuarantineAndPrivatePaths(t *testing.T) {
	key, _ := writeGrant(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); w.WriteHeader(503) }))
	defer server.Close()
	dir, id := filepath.Join(t.TempDir(), "queue"), randomID()
	o := remote(t, dir, server.URL, key, time.Now())
	_, _, err := o.Submit(t.Context(), start, testProject, testStart(id))
	if err != ErrPending {
		t.Fatal(err)
	}
	original := filepath.Join(dir, start, id)
	p := readPending(t, dir, start, id)
	p.Body = bytes.Replace(p.Body, []byte("research"), []byte("colab"), 1)
	// Even a valid retry seal cannot legitimize a forged inner signature.
	s := &spool{Outbox: o}
	check(t, os.WriteFile(original, s.encode(p), 0600))
	victim := filepath.Join(t.TempDir(), "untouched")
	check(t, os.WriteFile(victim, []byte("evidence"), 0600))
	check(t, os.Symlink(victim, filepath.Join(dir, finish, randomID())))
	check(t, os.Link(victim, filepath.Join(dir, finish, randomID())))
	check(t, os.WriteFile(filepath.Join(dir, start, ".tmp-interrupted"), []byte("{"), 0600))
	check(t, os.WriteFile(filepath.Join(dir, start, randomID()), testStart(randomID()), 0600))
	check(t, os.WriteFile(filepath.Join(dir, finish, randomID()), make([]byte, slotSize+1), 0600))
	for range 2 {
		stats, err := o.Flush(t.Context())
		if err != ErrGap || stats.Pending != 0 || stats.Gaps != 6 || requests.Load() != 1 {
			t.Fatalf("quarantine: %+v %v calls=%d", stats, err, requests.Load())
		}
	}
	b, err := os.ReadFile(victim)
	check(t, err)
	if string(b) != "evidence" {
		t.Fatal("followed spool link")
	}
	empty(t, dir, start, finish)
	for _, bad := range []string{"root mode", "parent link", "root link", "phase link", "phase mode", "lock link", "reservation link"} {
		t.Run(bad, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "private")
			check(t, os.Mkdir(root, 0700))
			switch bad {
			case "root mode":
				check(t, os.Chmod(root, 0755))
			case "parent link":
				check(t, os.Symlink(root, root+"-link"))
				root = filepath.Join(root+"-link", "other")
			case "root link":
				check(t, os.Symlink(root, root+"-link"))
				root += "-link"
			case "phase link":
				check(t, os.Symlink(base, filepath.Join(root, start)))
			case "phase mode":
				check(t, os.Mkdir(filepath.Join(root, start), 0755))
			case "lock link":
				check(t, os.Symlink(victim, filepath.Join(root, ".locks")))
			case "reservation link":
				check(t, os.Mkdir(filepath.Join(root, reserve), 0700))
				check(t, os.Symlink(victim, filepath.Join(root, reserve, id)))
			}
			o := remote(t, root, server.URL, key, time.Now())
			if _, _, err := o.Submit(t.Context(), start, testProject, testStart(id)); err != ErrSpool {
				t.Fatalf("unsafe spool: %v", err)
			}
		})
	}
	if requests.Load() != 1 {
		t.Fatal("sent before durable admission")
	}
}

func TestReserveAndQueueCap(t *testing.T) {
	if room(maxSlots+1, 2, 1<<30) || room(maxSlots, 2, 3*slotSize-1) || !room(maxSlots, 2, 3*slotSize) {
		t.Fatal("capacity boundary")
	}
	for i := 0; i < 20; i++ {
		d := backoff(i)
		base := min(300*time.Second, time.Second<<i)
		if d < base || d >= base+time.Second || d > 300*time.Second {
			t.Fatalf("backoff(%d)=%v", i, d)
		}
	}
	key, _ := writeGrant(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
	defer server.Close()
	dir, id := filepath.Join(t.TempDir(), "queue"), randomID()
	o := remote(t, dir, server.URL, key, time.Now())
	_, _, err := o.Submit(t.Context(), start, testProject, testStart(id))
	if err != ErrPending {
		t.Fatal(err)
	}
	var before, after unix.Stat_t
	check(t, unix.Stat(filepath.Join(dir, reserve, id), &before))
	if before.Size != slotSize || before.Blocks*512 < slotSize {
		t.Fatal("completion was not physically allocated")
	}
	// Fill the slot budget without using 64 MiB of host storage.
	for i := 2; i < maxSlots; i++ {
		check(t, os.WriteFile(filepath.Join(dir, reserve, fmt.Sprintf("%032x", i)), nil, 0600))
	}
	if _, _, err := o.Submit(t.Context(), start, testProject, testStart(randomID())); err != ErrSpace {
		t.Fatalf("overcommitted queue: %v", err)
	}
	if _, stats, err := o.Submit(t.Context(), finish, testProject, testFinish(id)); err != ErrPending || stats.Pending != 2 {
		t.Fatalf("reserve unavailable: %+v %v", stats, err)
	}
	check(t, unix.Stat(filepath.Join(dir, finish, id), &after))
	if before.Ino != after.Ino {
		t.Fatal("finish did not consume preallocated slot")
	}
}

func TestTimeoutAndConcurrentPhaseSerialization(t *testing.T) {
	key, _ := writeGrant(t)
	dir, id := filepath.Join(t.TempDir(), "queue"), randomID()
	started, release := make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		if attempts.Add(1) == 1 {
			close(started)
			<-release
		}
		w.WriteHeader(503)
	}))
	defer server.Close()
	defer close(release)
	o := remote(t, dir, server.URL, key, time.Now())
	result := make(chan error, 1)
	before := time.Now()
	go func() { _, _, err := o.Submit(t.Context(), start, testProject, testStart(id)); result <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("missing start")
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Go(func() {
			phase, body := start, testStart(id)
			if i%2 == 1 {
				phase, body = finish, testFinish(id)
			}
			ack, _, err := o.Submit(t.Context(), phase, testProject, body)
			if err != ErrPending || ack.Status != "pending" {
				t.Errorf("concurrent admission: %+v %v", ack, err)
			}
		})
	}
	wg.Wait()
	if err := <-result; err != ErrPending || time.Since(before) > 2*time.Second {
		t.Fatalf("timeout: %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatal("parallel delivery of one ID")
	}
	stats, err := o.Flush(t.Context())
	if err != ErrPending || stats.Pending != 2 || stats.Gaps != 0 {
		t.Fatalf("lost concurrent intent: %+v %v", stats, err)
	}
}

func TestLocalBusyRestartAndAuthenticatedCompletion(t *testing.T) {
	b, db := newBook(t)
	b.Close()
	dir, id := filepath.Join(t.TempDir(), "queue"), randomID()
	key := randomID()
	check(t, os.WriteFile(db+".track-usage-key", []byte(key+"\n"), 0600))
	now := time.Now()
	open := func(at time.Time) *Outbox {
		o, err := Local(dir, db, []string{testProject})
		check(t, err)
		o.now = func() time.Time { return at }
		return o
	}
	// Hold the actual maintenance fence, not a stubbed database error.
	fence, err := os.Open(filepath.Dir(db))
	check(t, err)
	defer fence.Close()
	check(t, unix.Flock(int(fence.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	o := open(now)
	ack, stats, err := o.Submit(t.Context(), start, testProject, testStart(id))
	if err != ErrPending || ack.Status != "pending" || stats.Pending != 1 {
		t.Fatalf("busy: %+v %+v %v", ack, stats, err)
	}
	check(t, unix.Flock(int(fence.Fd()), unix.LOCK_UN))
	o = open(now.Add(3 * time.Second))
	stats, err = o.Flush(t.Context())
	if err != nil || stats != (Stats{}) {
		t.Fatalf("restart: %+v %v", stats, err)
	}
	if _, _, err := o.Submit(t.Context(), start, testProject, bytes.Replace(testStart(id), []byte("research"), []byte("colab"), 1)); err != book.ErrTrackConflict {
		t.Fatal("changed start was not fenced")
	}
	if _, _, err := o.Submit(t.Context(), finish, testProject, bytes.Replace(testFinish(id), []byte("150"), []byte("99"), 1)); err != book.ErrTrackInvalid {
		t.Fatal("end before start consumed the reserve")
	}
	signer, err := usage.NewSigner("track-host-v1", []byte(key))
	check(t, err)
	scope := usage.Scope{RunID: id, Attempt: 1, Session: hash([]byte("s")), LaunchNonce: hash([]byte("n")), Backend: "pi", Model: "gpt-6.3-astra", StartMS: 100, EndMS: 150}
	a := usage.UnknownAccounting()
	a.Tokens.Known = true // measured zero, not missing
	m, err := signer.SignRecord(hash([]byte("sample")), scope, a)
	check(t, err)
	body := canonical(finishRecord{ID: id, Project: testProject, Status: "ok", End: 150, DurationMS: 50, SummaryCode: "completed", Usage: &m, Artifact: hash([]byte("artifact")), Log: hash([]byte("log"))})
	ack, stats, err = o.Submit(t.Context(), finish, testProject, body)
	if err != nil || ack.Status != "ok" || stats != (Stats{}) {
		t.Fatalf("local finish: %+v %+v %v", ack, stats, err)
	}
	empty(t, dir, start, finish, reserve, quarantine)
	b, err = book.OpenExisting(db)
	check(t, err)
	defer b.Close()
	s, err := b.View(0)
	check(t, err)
	r := s.TrackRuns[id]
	if s.Seq != 3 || !r.TokensKnown || r.TokensIn != 0 || r.ArtifactSHA256 != hash([]byte("artifact")) || r.LogSHA256 != hash([]byte("log")) {
		t.Fatal("incorrect terminal projection")
	}
	check(t, os.Chmod(db+".track-usage-key", 0644))
	if _, err := Local(dir, db, []string{testProject}); err != ErrTarget {
		t.Fatal("unsafe local usage key")
	}
}

func TestNextInvocationRetriesDueWorkAndContinuation(t *testing.T) {
	b, db := newBook(t)
	b.Close()
	parent, child := randomID(), randomID()
	dir := filepath.Join(t.TempDir(), "queue")
	o, err := Local(dir, db, []string{testProject})
	check(t, err)
	now := time.Now()
	o.now = func() time.Time { return now }
	body := append([]byte(`{"parent_id":"`+parent+`",`), testStart(child)[1:]...)
	if _, stats, err := o.Submit(t.Context(), start, testProject, body); err != book.ErrTrackOrder || stats.Pending != 1 {
		t.Fatalf("child before parent: %+v %v", stats, err)
	}
	now = now.Add(time.Hour)
	if _, stats, err := o.Submit(t.Context(), start, testProject, testStart(parent)); err != nil || stats != (Stats{}) {
		t.Fatalf("next invocation: %+v %v", stats, err)
	}
	b, err = book.OpenExisting(db)
	check(t, err)
	defer b.Close()
	s, err := b.View(0)
	check(t, err)
	if len(s.TrackRuns) != 2 || s.TrackRuns[child].ParentID != parent {
		t.Fatal("lost continuation")
	}
}

func TestProcessCompletionNeedsProof(t *testing.T) {
	key, _ := writeGrant(t)
	id := randomID()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "queue")
	o := remote(t, dir, server.URL, key, time.Now())
	body := canonical(startRecord{ID: id, Project: testProject, Kind: "benchmark", Provider: "none", Family: "none", Model: "none", Start: 100})
	if _, _, err := o.Submit(t.Context(), start, testProject, body); err != ErrPending {
		t.Fatal(err)
	}
	if _, _, err := o.Submit(t.Context(), finish, testProject, testFinish(id)); err != book.ErrTrackInvalid {
		t.Fatal("fabricated process success accepted offline")
	}
	for _, tc := range []struct {
		status, summary string
		exit            *int
		valid           bool
	}{
		{"ok", "completed", new(int), true}, {"failed", "nonzero", new(3), true}, {"cancelled", "signal", new(-9), true},
		{"cancelled", "abandoned", nil, true}, {"infra_failed", "launch_failed", nil, true}, {"unknown", "turn_unconfirmed", nil, true},
		{"unknown", "lost", new(int), false}, {"failed", "nonzero", nil, false}, {"infra_failed", "signal", nil, false}, {"cancelled", "completed", nil, false},
	} {
		f := finishRecord{ID: id, Project: testProject, End: 150, DurationMS: 50, Status: tc.status, SummaryCode: tc.summary, Exit: tc.exit}
		if _, err := o.reporter.parse(finish, canonical(f)); (err == nil) != tc.valid {
			t.Fatalf("outcome %s/%s: %v", tc.status, tc.summary, err)
		}
	}
	path := filepath.Join(dir, reserve, id)
	check(t, os.WriteFile(path, bytes.Repeat([]byte{'x'}, slotSize), 0600))
	if _, stats, err := o.Submit(t.Context(), finish, testProject, testFinish(id)); err != ErrGap || stats.Gaps != 1 {
		t.Fatalf("untrusted reservation: %+v %v", stats, err)
	}
}

func TestTLSDoesNotTrustUnenrolledCertificate(t *testing.T) {
	key, _ := writeGrant(t)
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	o := remote(t, filepath.Join(t.TempDir(), "queue"), server.URL, key, time.Now())
	if _, stats, err := o.Submit(t.Context(), start, testProject, testStart(randomID())); err != ErrPending || stats.Pending != 1 || hits.Load() != 0 {
		t.Fatalf("TLS certificate bypass: %+v %v", stats, err)
	}
}

func TestChangedCopyNotUnlinkedAfterAck(t *testing.T) {
	key, _ := writeGrant(t)
	dir, id := filepath.Join(t.TempDir(), "queue"), randomID()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := os.WriteFile(filepath.Join(dir, start, id), []byte("replacement"), 0600); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(Ack{id, start, "running", false})
	}))
	defer server.Close()
	o := remote(t, dir, server.URL, key, time.Now())
	if _, _, err := o.Submit(t.Context(), start, testProject, testStart(id)); !errors.Is(err, ErrSpool) {
		t.Fatalf("wrong ack: %v", err)
	}
	names, err := os.ReadDir(filepath.Join(dir, quarantine))
	check(t, err)
	if len(names) != 1 {
		t.Fatal("replacement lost")
	}
	data, err := os.ReadFile(filepath.Join(dir, quarantine, names[0].Name()))
	check(t, err)
	if string(data) != "replacement" {
		t.Fatal("wrong evidence")
	}
}

func writeSlot(t *testing.T, path string, data []byte, since int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0600)
	check(t, err)
	check(t, writeAndSync(f, data, since))
}

// Reproduce the durable state left when the process dies right after
// enqueue(finish) fsyncs the sealed finish wrapper over reserve/<id> and
// before moving it to finish/<id>. The start record is already committed.
func crashedFinish(t *testing.T) (*Outbox, string, string, string, []byte, pending) {
	t.Helper()
	b, db := newBook(t)
	b.Close()
	dir, id := filepath.Join(t.TempDir(), "queue"), randomID()
	o, err := Local(dir, db, []string{testProject})
	check(t, err)
	ack, stats, err := o.Submit(t.Context(), start, testProject, testStart(id))
	if err != nil || ack.Status != book.TrackStatusRunning || stats != (Stats{}) {
		t.Fatalf("start: %+v %+v %v", ack, stats, err)
	}
	// Load the persisted local signing key into the Outbox reporter so the
	// simulated crash writes the same sealed bytes enqueue(finish) would.
	keyed := &spool{Outbox: o}
	check(t, keyed.open())
	keyed.close()
	rec, err := o.reporter.parse(finish, testFinish(id))
	check(t, err)
	body := o.reporter.sign(rec)
	since := time.Now().Add(-time.Second).UnixMilli()
	p := pending{Body: body, Since: since}
	sp := &spool{Outbox: o}
	data := sp.encode(p)
	if len(data) == 0 || len(data) > slotSize {
		t.Fatal("finish wrapper too large")
	}
	writeSlot(t, filepath.Join(dir, reserve, id), padded(data), since)
	if _, err := os.Stat(filepath.Join(dir, finish, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("finish unexpectedly present: %v", err)
	}
	return o, dir, id, db, body, p
}

func TestInterruptedFinishReservationRecovery(t *testing.T) {
	checkBook := func(t *testing.T, db, id string, want string) {
		t.Helper()
		b, err := book.OpenExisting(db)
		check(t, err)
		defer b.Close()
		s, err := b.View(0)
		check(t, err)
		if len(s.TrackRuns) != 1 || s.TrackRuns[id].ID != id || s.TrackRuns[id].Status != want {
			t.Fatalf("book state: %+v", s.TrackRuns)
		}
	}
	t.Run("flush", func(t *testing.T) {
		o, dir, id, db, _, _ := crashedFinish(t)
		stats, err := o.Flush(t.Context())
		if err != nil || stats != (Stats{}) {
			t.Fatalf("flush recovery: %+v %v", stats, err)
		}
		empty(t, dir, start, finish, reserve, quarantine)
		checkBook(t, db, id, book.TrackStatusOK)
		ack, stats, err := o.Submit(t.Context(), finish, testProject, testFinish(id))
		if err != nil || !ack.Duplicate || ack.ID != id || ack.Status != book.TrackStatusOK || stats != (Stats{}) {
			t.Fatalf("finish replay: %+v %+v %v", ack, stats, err)
		}
		checkBook(t, db, id, book.TrackStatusOK)
	})
	t.Run("retry", func(t *testing.T) {
		o, dir, id, db, _, _ := crashedFinish(t)
		ack, stats, err := o.Submit(t.Context(), finish, testProject, testFinish(id))
		if err != nil || ack.Duplicate || ack.ID != id || ack.Status != book.TrackStatusOK || stats != (Stats{}) {
			t.Fatalf("retry recovery: %+v %+v %v", ack, stats, err)
		}
		empty(t, dir, start, finish, reserve, quarantine)
		checkBook(t, db, id, book.TrackStatusOK)
		if stats, err := o.Flush(t.Context()); err != nil || stats != (Stats{}) {
			t.Fatalf("post-recovery flush: %+v %v", stats, err)
		}
	})
	t.Run("equivalent finish exists", func(t *testing.T) {
		o, dir, id, db, _, p := crashedFinish(t)
		sp := &spool{Outbox: o}
		other := sp.encode(pending{Body: p.Body, Since: p.Since + 5000})
		writeSlot(t, filepath.Join(dir, finish, id), padded(other), p.Since+5000)
		stats, err := o.Flush(t.Context())
		if err != nil || stats != (Stats{}) {
			t.Fatalf("duplicate finish recovery: %+v %v", stats, err)
		}
		empty(t, dir, start, finish, reserve, quarantine)
		checkBook(t, db, id, book.TrackStatusOK)
	})
	// A valid wrapper seal over a forged inner signature, as well as a plain
	// corrupted wrapper, must still be quarantined with ErrGap.
	for _, tc := range []struct {
		name string
		bad  func(*spool, []byte, pending) []byte
	}{
		{"tampered inner", func(sp *spool, body []byte, p pending) []byte {
			forged := bytes.Replace(body, []byte(`"status":"ok"`), []byte(`"status":"failed"`), 1)
			if bytes.Equal(forged, body) {
				panic("tamper anchor missing")
			}
			return padded(sp.encode(pending{Body: forged, Since: p.Since}))
		}},
		{"tampered wrapper", func(_ *spool, _ []byte, p pending) []byte {
			data := []byte(`{"attempt":0,`)
			return padded(data)
		}},
	} {
		t.Run(tc.name+"/flush", func(t *testing.T) {
			o, dir, id, db, body, p := crashedFinish(t)
			sp := &spool{Outbox: o}
			writeSlot(t, filepath.Join(dir, reserve, id), tc.bad(sp, body, p), p.Since)
			stats, err := o.Flush(t.Context())
			if err != ErrGap || stats.Gaps != 1 || stats.Pending != 0 {
				t.Fatalf("tampered flush: %+v %v", stats, err)
			}
			empty(t, dir, start, finish, reserve)
			names, err := os.ReadDir(filepath.Join(dir, quarantine))
			check(t, err)
			if len(names) != 1 {
				t.Fatalf("quarantine: %d", len(names))
			}
			checkBook(t, db, id, book.TrackStatusRunning)
		})
		t.Run(tc.name+"/retry", func(t *testing.T) {
			o, dir, id, db, body, p := crashedFinish(t)
			sp := &spool{Outbox: o}
			writeSlot(t, filepath.Join(dir, reserve, id), tc.bad(sp, body, p), p.Since)
			if _, stats, err := o.Submit(t.Context(), finish, testProject, testFinish(id)); err != ErrGap || stats.Gaps != 1 || stats.Pending != 0 {
				t.Fatalf("tampered retry: %+v %v", stats, err)
			}
			empty(t, dir, start, finish, reserve)
			names, err := os.ReadDir(filepath.Join(dir, quarantine))
			check(t, err)
			if len(names) != 1 {
				t.Fatalf("quarantine: %d", len(names))
			}
			checkBook(t, db, id, book.TrackStatusRunning)
		})
	}
}

func TestDuplicateFinishRetryQuarantinesTamperedReserve(t *testing.T) {
	checkRunning := func(t *testing.T, db, id string) {
		t.Helper()
		b, err := book.OpenExisting(db)
		check(t, err)
		defer b.Close()
		s, err := b.View(0)
		check(t, err)
		if len(s.TrackRuns) != 1 || s.TrackRuns[id].Status != book.TrackStatusRunning {
			t.Fatalf("book state: %+v", s.TrackRuns)
		}
	}
	for _, tc := range []struct {
		name string
		bad  func(*testing.T, *Outbox, string, int64) []byte
	}{
		{"tampered", func(_ *testing.T, _ *Outbox, _ string, _ int64) []byte {
			return padded([]byte(`{"malformed":true}`))
		}},
		{"wrong-ID", func(t *testing.T, o *Outbox, _ string, since int64) []byte {
			rec, err := o.reporter.parse(finish, testFinish(randomID()))
			check(t, err)
			sp := &spool{Outbox: o}
			return padded(sp.encode(pending{Body: o.reporter.sign(rec), Since: since}))
		}},
		{"wrong-phase", func(t *testing.T, o *Outbox, id string, since int64) []byte {
			rec, err := o.reporter.parse(start, testStart(id))
			check(t, err)
			sp := &spool{Outbox: o}
			return padded(sp.encode(pending{Body: o.reporter.sign(rec), Since: since}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, dir, id, db, _, p := crashedFinish(t)
			// Simulate a pending finish already written to finish/<id>; the
			// duplicate retry must still inspect reserve/<id> before accepting.
			check(t, os.Rename(filepath.Join(dir, reserve, id), filepath.Join(dir, finish, id)))
			writeSlot(t, filepath.Join(dir, reserve, id), tc.bad(t, o, id, p.Since), p.Since)
			_, stats, err := o.Submit(t.Context(), finish, testProject, testFinish(id))
			if err != ErrGap || stats.Gaps != 1 || stats.Pending != 1 {
				t.Fatalf("duplicate finish retry: %+v %v", stats, err)
			}
			empty(t, dir, start, reserve)
			names, err := os.ReadDir(filepath.Join(dir, quarantine))
			check(t, err)
			if len(names) != 1 {
				t.Fatalf("quarantine: %d", len(names))
			}
			names, err = os.ReadDir(filepath.Join(dir, finish))
			check(t, err)
			if len(names) != 1 {
				t.Fatalf("pending finish lost: %d", len(names))
			}
			checkRunning(t, db, id)
		})
	}
}

func TestTruncatedReserveWrapperQuarantinedConsistently(t *testing.T) {
	checkRunning := func(t *testing.T, db, id string) {
		t.Helper()
		b, err := book.OpenExisting(db)
		check(t, err)
		defer b.Close()
		s, err := b.View(0)
		check(t, err)
		if len(s.TrackRuns) != 1 || s.TrackRuns[id].Status != book.TrackStatusRunning {
			t.Fatalf("book state: %+v", s.TrackRuns)
		}
	}
	for _, tc := range []struct {
		name string
		body func(*spool, pending) []byte
	}{
		{"sealed", func(sp *spool, p pending) []byte { return sp.encode(p) }},
		{"malformed", func(*spool, pending) []byte { return []byte(`{"malformed":true}`) }},
	} {
		for _, action := range []string{"retry", "flush"} {
			t.Run(tc.name+"/"+action, func(t *testing.T) {
				o, dir, id, db, _, p := crashedFinish(t)
				sp := &spool{Outbox: o}
				data := tc.body(sp, p)
				if len(data) >= slotSize {
					t.Fatal("test fixture not truncated")
				}
				check(t, os.Remove(filepath.Join(dir, reserve, id)))
				writeSlot(t, filepath.Join(dir, reserve, id), data, p.Since)
				var stats Stats
				var err error
				if action == "retry" {
					_, stats, err = o.Submit(t.Context(), finish, testProject, testFinish(id))
				} else {
					stats, err = o.Flush(t.Context())
				}
				if err != ErrGap || stats.Gaps != 1 || stats.Pending != 0 {
					t.Fatalf("truncated reserve %s: %+v %v", action, stats, err)
				}
				empty(t, dir, start, finish, reserve)
				names, err := os.ReadDir(filepath.Join(dir, quarantine))
				check(t, err)
				if len(names) != 1 {
					t.Fatalf("quarantine: %d", len(names))
				}
				checkRunning(t, db, id)
			})
		}
	}
}

func TestReserveSecurityViolationsRemainUntouched(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "mode"} {
		for _, action := range []string{"flush", "finish"} {
			t.Run(kind+"/"+action, func(t *testing.T) {
				key, _ := writeGrant(t)
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					requests.Add(1)
					w.WriteHeader(503)
				}))
				defer server.Close()
				dir, id := filepath.Join(t.TempDir(), "queue"), randomID()
				o := remote(t, dir, server.URL, key, time.Now())
				if _, _, err := o.Submit(t.Context(), start, testProject, testStart(id)); err != ErrPending {
					t.Fatal(err)
				}
				path := filepath.Join(dir, reserve, id)
				victim := filepath.Join(t.TempDir(), "victim")
				check(t, os.WriteFile(victim, []byte("evidence"), 0600))
				switch kind {
				case "symlink":
					check(t, os.Remove(path))
					check(t, os.Symlink(victim, path))
				case "hardlink":
					check(t, os.Link(path, filepath.Join(t.TempDir(), "peer")))
				case "mode":
					check(t, os.Chmod(path, 0644))
				}
				var before, after unix.Stat_t
				check(t, unix.Lstat(path, &before))
				var stats Stats
				var err error
				if action == "flush" {
					stats, err = o.Flush(t.Context())
				} else {
					_, stats, err = o.Submit(t.Context(), finish, testProject, testFinish(id))
				}
				if err != ErrSpool || stats != (Stats{}) || requests.Load() != 1 {
					t.Fatalf("reserve %s/%s: %+v %v calls=%d", kind, action, stats, err, requests.Load())
				}
				empty(t, dir, quarantine)
				check(t, unix.Lstat(path, &after))
				if before.Ino != after.Ino || before.Mode != after.Mode || before.Nlink != after.Nlink || before.Size != after.Size || before.Uid != after.Uid || before.Mtim != after.Mtim {
					t.Fatal("reserve security violation was mutated")
				}
				if kind == "symlink" {
					target, err := os.Readlink(path)
					check(t, err)
					data, err := os.ReadFile(victim)
					check(t, err)
					if target != victim || string(data) != "evidence" {
						t.Fatal("symlink victim was followed or modified")
					}
				}
			})
		}
	}
}
