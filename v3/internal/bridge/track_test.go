package bridge

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"df3/internal/api"
	"df3/internal/book"
	"df3/internal/scheduler"
	"df3/internal/telemetry"
	"df3/internal/tracking"
	"df3/internal/usage"
)

const (
	trackID      = "00112233445566778899aabbccddeeff"
	trackProject = "darkfactory"
	trackStart   = `{"id":"` + trackID + `","project":"darkfactory","kind":"research","provider":"pi","family":"openai","model":"gpt-6.3-astra","start_ms":100}`
	trackFinish  = `{"id":"` + trackID + `","project":"darkfactory","end_ms":150,"duration_ms":50,"status":"ok","exit":null,"summary_code":"completed"}`
)

type trackHost struct {
	ID        string   `json:"reporter_id"`
	Transport string   `json:"bearer"`
	Signing   string   `json:"signing_key"`
	Usage     string   `json:"usage_key,omitempty"`
	Projects  []string `json:"projects"`
}

func trackSecret() string { return rand.Text() + rand.Text() }

func trackOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (g trackHost) file(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "grant")
	raw, err := json.Marshal(g)
	trackOK(t, err)
	trackOK(t, os.WriteFile(path, raw, 0600))
	return path
}

func (g trackHost) remote(t *testing.T, base string) *tracking.Outbox {
	t.Helper()
	o, err := tracking.Remote(filepath.Join(t.TempDir(), "queue"), base, g.file(t))
	trackOK(t, err)
	return o
}

func trackServer(t *testing.T, withUsage bool) (Server, trackHost, string) {
	t.Helper()
	b, path := openTestBook(t)
	seedProjects(t, b)
	g := trackHost{ID: "reporter-a", Transport: trackSecret(), Signing: trackSecret(), Projects: []string{trackProject, "mo-grader", "not-in-book"}}
	if withUsage {
		g.Usage = trackSecret()
	}
	s := Server{Book: b, Token: trackSecret(), Write: true}
	trackOK(t, s.EnableTracking(g.file(t), []string{trackProject, "autoresearcher", "not-in-book"}))
	return s, g, path
}

func TestTrackGrantAdmissionAndRotation(t *testing.T) {
	s, g, _ := trackServer(t, true)
	path := g.file(t)
	fleet := []string{trackProject}
	for _, bad := range []Server{s, {Write: false, Token: s.Token}, {Write: true}, {Write: true, Token: g.Transport}, {Write: true, Token: g.Signing}, {Write: true, Token: g.Usage}} {
		if bad.EnableTracking(path, fleet) == nil {
			t.Fatal("accepted missing write authority, second grant or shared operator credential")
		}
	}
	fresh := Server{Write: true, Token: s.Token}
	for _, ids := range [][]string{nil, {trackProject, trackProject}, {"other"}, {trackProject, "*"}} {
		if fresh.EnableTracking(path, ids) == nil {
			t.Fatal("accepted empty, duplicate, disjoint or invalid fleet")
		}
	}
	trackOK(t, os.Symlink(path, path+".link"))
	if fresh.EnableTracking(path+".link", fleet) == nil {
		t.Fatal("accepted a linked grant")
	}
	trackOK(t, os.Chmod(path, 0640))
	if fresh.EnableTracking(path, fleet) == nil {
		t.Fatal("accepted a readable grant")
	}
	trackOK(t, os.Chmod(path, 0600))
	// Perform a real key rotation between pinning the descriptor and reading
	// the named grant. Even an unchanged transport must not join two files.
	pinned, err := os.Open(path)
	trackOK(t, err)
	defer pinned.Close()
	trackOK(t, os.Rename(path, path+".old"))
	g.Signing = trackSecret()
	trackOK(t, os.Rename(g.file(t), path))
	if loadTrackReporter(pinned, s.Token) != nil || fresh.track != nil {
		t.Fatal("accepted mixed credential snapshots")
	}
	trackOK(t, fresh.EnableTracking(path, fleet))
}

func trackState(t *testing.T, b *book.Book) book.State {
	t.Helper()
	state, err := b.View(0)
	trackOK(t, err)
	return state
}

func trackUnchanged(t *testing.T, b *book.Book, before book.State) {
	t.Helper()
	if after := trackState(t, b); !reflect.DeepEqual(before, after) {
		t.Fatalf("Book mutated: seq %d -> %d", before.Seq, after.Seq)
	}
}

func (g trackHost) measuredFinish(t *testing.T, model string) []byte {
	t.Helper()
	signer, err := usage.NewSigner(g.ID, []byte(g.Usage))
	trackOK(t, err)
	scope := usage.Scope{RunID: trackID, Attempt: 1, Session: strings.Repeat("a", 64), LaunchNonce: strings.Repeat("b", 64), Backend: "pi", Model: model, StartMS: 100, EndMS: 150}
	a := usage.UnknownAccounting()
	a.Tokens = usage.Tokens{Known: true, In: 17, Out: 6, CacheKnown: true, Cached: 3}
	a.Charge.Known = true
	receipt, err := signer.SignRecord(strings.Repeat("c", 64), scope, a)
	trackOK(t, err)
	raw, err := json.Marshal(receipt)
	trackOK(t, err)
	return []byte(strings.TrimSuffix(trackFinish, "}") + `,"usage_receipt":` + string(raw) + `}`)
}

// Each rejected client has its own private grant and fresh spool. Thus the
// client's own checks pass, and it is the actual bridge that denies delivery.
func TestTrackRemoteBookRoundTrip(t *testing.T) {
	s, g, path := trackServer(t, true)
	server := httptest.NewServer(s)
	defer server.Close()
	ctx := t.Context()
	start := []byte(trackStart)
	finish := g.measuredFinish(t, "gpt-6.3-astra")
	o := g.remote(t, server.URL)
	initial := trackState(t, s.Book)
	accept := func(phase, status string, raw []byte, duplicate bool) {
		t.Helper()
		ack, stats, err := o.Submit(ctx, phase, trackProject, raw)
		want := tracking.Ack{ID: trackID, Phase: phase, Status: status, Duplicate: duplicate}
		if err != nil || ack != want || stats != (tracking.Stats{}) {
			t.Fatalf("%s: %+v %+v %v, want %+v", phase, ack, stats, err, want)
		}
	}
	accept("start", "running", start, false)
	running := trackState(t, s.Book)
	if running.Seq != initial.Seq+1 || running.TrackRuns[trackID].Project != trackProject || running.TrackRuns[trackID].Status != "running" {
		t.Fatal("missing start")
	}
	accept("start", "running", start, true)
	trackUnchanged(t, s.Book, running)

	wide, otherID, wrongKey, otherUsage, wrongBearer, operator := g, g, g, g, g, g
	wide.Projects = []string{"autoresearcher"}
	otherID.ID = "reporter-b"
	wrongKey.Signing, otherUsage.Usage, wrongBearer.Transport, operator.Transport = trackSecret(), trackSecret(), trackSecret(), s.Token
	for _, tc := range []struct {
		name           string
		host           trackHost
		phase, project string
		raw            []byte
		want           error
	}{
		{"outside grant", wide, "start", "autoresearcher", nil, tracking.ErrRejected},
		{"outside fleet", g, "start", "mo-grader", nil, tracking.ErrRejected},
		{"outside Book", g, "start", "not-in-book", nil, tracking.ErrRejected},
		{"foreign reporter", otherID, "finish", trackProject, []byte(trackFinish), tracking.ErrRejected},
		{"wrong bearer", wrongBearer, "finish", trackProject, []byte(trackFinish), tracking.ErrRejected},
		{"operator", operator, "finish", trackProject, []byte(trackFinish), tracking.ErrRejected},
		{"bad signature", wrongKey, "finish", trackProject, []byte(trackFinish), tracking.ErrRejected},
		{"untrusted usage", otherUsage, "finish", trackProject, otherUsage.measuredFinish(t, "gpt-6.3-astra"), tracking.ErrRejected},
		{"different launch model", g, "finish", trackProject, g.measuredFinish(t, "gemini-helium"), book.ErrTrackConflict},
		{"changed start", g, "start", trackProject, bytes.Replace(start, []byte("research"), []byte("colab"), 1), book.ErrTrackConflict},
		{"end before start", g, "finish", trackProject, []byte(strings.Replace(trackFinish, "150", "99", 1)), tracking.ErrRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.raw == nil {
				tc.raw = []byte(strings.NewReplacer(trackProject, tc.project, trackID, strings.Repeat("d", 32)).Replace(trackStart))
			}
			ack, stats, err := tc.host.remote(t, server.URL).Submit(ctx, tc.phase, tc.project, tc.raw)
			if err != tc.want || ack != (tracking.Ack{}) || stats.Pending != 0 || stats.Gaps != 1 {
				t.Fatalf("denial: %+v %+v %v, want quarantine with %v", ack, stats, err, tc.want)
			}
			trackUnchanged(t, s.Book, running)
		})
	}
	accept("finish", "ok", finish, false)
	terminal := trackState(t, s.Book)
	accept("start", "ok", start, true)
	accept("finish", "ok", finish, true)
	trackUnchanged(t, s.Book, terminal)
	server.Close()
	s.Book.Close()
	reopened, err := book.OpenExisting(path)
	trackOK(t, err)
	defer reopened.Close()
	trackOK(t, reopened.ValidateCurrent(ctx))
	state := trackState(t, reopened)
	run := state.TrackRuns[trackID]
	if state.Seq != initial.Seq+2 || len(state.TrackRuns) != 1 || len(state.Tasks)+len(state.Runs)+len(state.Signals)+len(state.Decisions)+len(state.Proofs) != 0 ||
		run.Status != "ok" || run.Project != trackProject || len(run.PhaseDigests) != 2 || !run.TokensKnown || run.TokensIn != 17 || run.TokensOut != 6 ||
		!run.CacheKnown || run.CachedTokens != 3 || !run.ChargeKnown || run.ChargeMicro != 0 || run.CostKnown {
		t.Fatal("unexpected durable projection or measurement provenance")
	}
}

func TestTrackRemoteOrderAndOptionalUsage(t *testing.T) {
	s, g, _ := trackServer(t, false)
	server := httptest.NewServer(s)
	defer server.Close()
	o := g.remote(t, server.URL)
	before := trackState(t, s.Book)
	ack, stats, err := o.Submit(t.Context(), "finish", trackProject, []byte(trackFinish))
	if err != book.ErrTrackOrder || ack.Status != "pending" || stats.Pending != 1 || stats.Gaps != 0 {
		t.Fatalf("finish before start: %+v %+v %v", ack, stats, err)
	}
	trackUnchanged(t, s.Book, before)
	// A late start drains the original signed pending finish in the same pass.
	ack, stats, err = o.Submit(t.Context(), "start", trackProject, []byte(trackStart))
	if err != nil || ack.Status != "running" || stats != (tracking.Stats{}) {
		t.Fatalf("ordered recovery: %+v %+v %v", ack, stats, err)
	}
	after := trackState(t, s.Book)
	if run := after.TrackRuns[trackID]; run.Status != "ok" || run.TokensKnown || after.Seq != before.Seq+2 {
		t.Fatal("missing finish or fabricated usage")
	}
	g.Usage = trackSecret()
	_, stats, err = g.remote(t, server.URL).Submit(t.Context(), "finish", trackProject, g.measuredFinish(t, "gpt-6.3-astra"))
	if err != tracking.ErrRejected || stats.Gaps != 1 {
		t.Fatalf("accepted unconfigured signer: %+v %v", stats, err)
	}
	trackUnchanged(t, s.Book, after)
}

func TestTrackOperatorIsolation(t *testing.T) {
	s, g, _ := trackServer(t, true)
	server := httptest.NewServer(s)
	defer server.Close()
	before := trackState(t, s.Book)
	pause := makeOperatorBody(t, "pause_slot", pauseSlotParams{RepoID: trackProject, Reason: "maintenance"}, "fa_"+trackID)
	handoff := []byte(`{"target_topic":"darkfactory","kind":"idea","title":"Check","summary":"Check","body":"Check","owner_confirmed":true,"idempotency_key":"hf_` + trackID + `"}`)
	for _, tc := range []struct {
		method, path string
		body         []byte
	}{
		{"GET", "/api/factory-status", nil}, {"GET", "/api/factory-events", nil},
		{"POST", "/api/factory-events/ack", []byte(`{"consumer":"reader","cursor":"1:0"}`)},
		{"POST", "/api/hilbert-handoff", handoff}, {"POST", "/api/factory-operator-action", pause},
		{"GET", "/api/state?mode=live", nil}, {"POST", "/api/request", []byte(`{}`)}, {"POST", "/api/decide", []byte(`{}`)},
		{"GET", "/api/incidents", nil}, {"POST", "/api/incidents/ack", []byte(`{}`)},
		{"GET", "/api/track", nil}, {"POST", "/api/track/", []byte(trackStart)}, {"POST", "/api/other", nil},
	} {
		for _, credential := range []string{g.Transport, g.Signing, g.Usage} {
			req, err := http.NewRequestWithContext(t.Context(), tc.method, server.URL+tc.path, bytes.NewReader(tc.body))
			trackOK(t, err)
			req.Header.Set("Authorization", "Bearer "+credential)
			req.Header.Set("Content-Type", "application/json")
			resp, err := server.Client().Do(req)
			trackOK(t, err)
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			trackOK(t, err)
			if resp.StatusCode != 401 && resp.StatusCode != 403 || bytes.Contains(raw, []byte(credential)) {
				t.Fatalf("%s %s: unsafe response %d", tc.method, tc.path, resp.StatusCode)
			}
			trackUnchanged(t, s.Book, before)
		}
	}
	// Positive control: the exact same operator action is authorized and live.
	if rec := doReq(s, "POST", "/api/factory-operator-action", s.Token, pause, nil); rec.Code != 201 || trackState(t, s.Book).Projects[trackProject].Slots != 0 {
		t.Fatalf("operator route regressed: %d", rec.Code)
	}
}

// Independent v1 wire vector, also used to exercise requests the strict client
// will never send (including correctly signed invalid records).
func (g trackHost) wire(t *testing.T, phase, record string) []byte {
	t.Helper()
	unsigned := jsontext.Value(`{"version":1,"reporter_id":"` + g.ID + `","phase":"` + phase + `","record":` + record + `}`)
	trackOK(t, unsigned.Canonicalize(jsontext.CanonicalizeRawInts(false)))
	h := hmac.New(sha256.New, []byte(g.Signing))
	h.Write(unsigned)
	return append([]byte(`{"attestation":"`+hex.EncodeToString(h.Sum(nil))+`",`), unsigned[1:]...)
}

func TestTrackRequestBoundary(t *testing.T) {
	s, g, _ := trackServer(t, false)
	s.Host = DefaultAddr
	before := trackState(t, s.Book)
	wire := g.wire(t, "start", trackStart)
	for _, tc := range []struct {
		name   string
		status int
		mutate func(*http.Request)
	}{
		{"no auth", 401, func(r *http.Request) { r.Header.Del("Authorization") }},
		{"operator", 401, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+s.Token) }},
		{"signing key", 401, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+g.Signing) }},
		{"duplicate auth", 401, func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+s.Token) }},
		{"wrong scheme", 401, func(r *http.Request) { r.Header.Set("Authorization", "Basic "+g.Transport) }},
		{"wrong host", 403, func(r *http.Request) { r.Host = "127.0.0.1:1" }},
		{"origin", 403, func(r *http.Request) { r.Header.Set("Origin", "") }},
		{"cross site", 403, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }},
		{"query", 400, func(r *http.Request) { r.URL.RawQuery = "project=darkfactory" }},
		{"empty query", 400, func(r *http.Request) { r.URL.ForceQuery = true }},
		{"escaped", 400, func(r *http.Request) { r.URL.RawPath = "/api/%74rack" }},
		{"type missing", 400, func(r *http.Request) { r.Header.Del("Content-Type") }},
		{"type repeated", 400, func(r *http.Request) { r.Header.Add("Content-Type", "application/json") }},
		{"wrong type", 400, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }},
		{"content encoding", 400, func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/api/track", bytes.NewReader(wire))
			r.Host = s.Host
			r.Header.Set("Authorization", "Bearer "+g.Transport)
			r.Header.Set("Content-Type", "application/json")
			tc.mutate(r)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != tc.status || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" || w.Code == 401 && w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("status or headers: %d, want %d", w.Code, tc.status)
			}
			trackUnchanged(t, s.Book, before)
		})
	}
	for name, raw := range map[string][]byte{
		"unsigned": []byte(trackStart), "oversized": append(bytes.Repeat([]byte(" "), tracking.MaxInput), wire...),
		"trailing": append(bytes.Clone(wire), '{', '}'), "duplicate": append([]byte(`{"version":1,`), wire[1:]...),
		"unknown": append([]byte(`{"extra":true,`), wire[1:]...), "tampered": bytes.Replace(wire, []byte("research"), []byte("colab"), 1),
		"phase": g.wire(t, "other", trackStart), "missing exit": g.wire(t, "finish", strings.Replace(trackFinish, `"exit":null,`, "", 1)),
		"extra field": g.wire(t, "start", `{"decision":true,`+trackStart[1:]),
		"null field":  g.wire(t, "start", `{"parent_id":null,`+trackStart[1:]),
		"raw usage":   g.wire(t, "finish", `{"tokens_in":42,`+trackFinish[1:]),
	} {
		w := doReq(s, "POST", "/api/track", g.Transport, raw, nil)
		if w.Code != 400 || strings.TrimSpace(w.Body.String()) != `{"error":"TRACK_INVALID","ok":false}` {
			t.Fatalf("%s: invalid response %d", name, w.Code)
		}
		trackUnchanged(t, s.Book, before)
	}
	for _, project := range []string{"autoresearcher", "mo-grader", "not-in-book"} {
		raw := g.wire(t, "start", strings.Replace(trackStart, trackProject, project, 1))
		if w := doReq(s, "POST", "/api/track", g.Transport, raw, nil); w.Code != 403 {
			t.Fatalf("scope %s: %d", project, w.Code)
		}
		trackUnchanged(t, s.Book, before)
	}
}

func TestTrackWriteFencesAndWithdrawal(t *testing.T) {
	s, g, path := trackServer(t, false)
	s.Host = DefaultAddr
	wire := g.wire(t, "start", trackStart)
	check := func(app Server, want int) {
		t.Helper()
		if w := doReq(app, "POST", "/api/track", g.Transport, wire, nil); w.Code != want {
			t.Fatalf("write fence: %d, want %d", w.Code, want)
		}
	}
	before := trackState(t, s.Book)
	readonly := s
	readonly.Write = false
	check(readonly, 403)
	readonly.Write, readonly.ReadOnlyPath = true, path
	check(readonly, 403)
	offline := s
	offline.Book = nil
	check(offline, 503)
	unbound := s
	unbound.Host = ""
	check(unbound, 403) // httptest's non-loopback Host
	disabled := Server{Book: s.Book, Token: s.Token, Write: true}
	server := httptest.NewServer(disabled)
	defer server.Close()
	ack, stats, err := g.remote(t, server.URL).Submit(t.Context(), "start", trackProject, []byte(trackStart))
	if err != tracking.ErrPending || ack.Status != "pending" || stats.Pending != 1 || stats.Gaps != 0 {
		t.Fatalf("withdrawn grant: %+v %+v %v", ack, stats, err)
	}
	trackUnchanged(t, s.Book, before)
	trackOK(t, s.Book.FreezeDeliveries(t.Context(), nil))
	frozen := trackState(t, s.Book)
	check(s, 503)
	trackUnchanged(t, s.Book, frozen)
	trackOK(t, s.Book.ResumeDeliveries(t.Context()))
	before = trackState(t, s.Book)
	// A real competing writer outlives the reporting deadline. Once the lock
	// clears, the timed-out request must not become a deferred mutation.
	locked, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- s.Book.Change(0, "hold", func(*book.Tx) error {
			close(locked)
			select {
			case <-release:
			case <-time.After(3 * time.Second):
				return book.ErrBookBusy
			}
			return nil
		})
	}()
	select {
	case <-locked:
	case err := <-done:
		t.Fatalf("writer not admitted: %v", err)
	}
	check(s, 503)
	check(s, 503) // the single writer is still waiting; bound admission too
	close(release)
	trackOK(t, <-done)
	// Drain the single admitted attempt before inspecting its final state.
	s.track.writer <- struct{}{}
	<-s.track.writer
	trackUnchanged(t, s.Book, before)
	check(s, 201)
	s.Book.Close()
	guard, err := book.LockMaintenance(path)
	trackOK(t, err)
	check(s, 503)
	trackOK(t, guard.Close())
}

func TestTrackAfterBookCutover(t *testing.T) {
	s, g, path := trackServer(t, false)
	trackOK(t, s.Book.FreezeDeliveries(t.Context(), nil))
	s.Book.Close()
	result, err := book.Migrate(t.Context(), book.MigrationOptions{
		Book: path, Telemetry: filepath.Join(filepath.Dir(path), "telemetry.db"),
		BackupDir: filepath.Join(t.TempDir(), "backups"), Write: true,
		DecisionSHA256: scheduler.DecisionSHA256,
		CheckEquality: func(before, after book.State) error {
			if !reflect.DeepEqual(before.Projects, after.Projects) {
				return book.ErrMigrationDiff
			}
			return nil
		},
		OpenStore: func(path, generation string, at time.Time) (book.MigrationStore, error) {
			return telemetry.OpenStoreWithOptions(path, telemetry.StoreOptions{Generation: generation, Now: func() time.Time { return at }})
		},
	})
	trackOK(t, err)
	s.Book, err = book.OpenExisting(path)
	trackOK(t, err)
	defer s.Book.Close()
	s.Host = DefaultAddr
	w := doReq(s, "POST", "/api/track", g.Transport, g.wire(t, "start", trackStart), nil)
	state := trackState(t, s.Book)
	if w.Code != 201 || state.Seq != result.NewSeq+1 || state.MigrationReceipts[result.SourceHeadSHA256].ID == "" || state.TrackRuns[trackID].Project != trackProject {
		t.Fatalf("post-cutover write failed: %d", w.Code)
	}
}

func TestTrackConcurrentIdempotence(t *testing.T) {
	s, g, _ := trackServer(t, false)
	s.Host = DefaultAddr
	before := trackState(t, s.Book)
	for _, tc := range []struct{ phase, raw, status string }{{"start", trackStart, "running"}, {"finish", trackFinish, "ok"}} {
		wire := g.wire(t, tc.phase, tc.raw)
		var wg sync.WaitGroup
		responses := make(chan *httptest.ResponseRecorder, 5)
		for range cap(responses) {
			wg.Go(func() { responses <- doReq(s, "POST", "/api/track", g.Transport, wire, nil) })
		}
		wg.Wait()
		close(responses)
		created := 0
		for w := range responses {
			if w.Code == 201 {
				created++
			} else if w.Code != 200 {
				t.Fatalf("concurrent %s: %d", tc.phase, w.Code)
			}
			want, err := json.Marshal(tracking.Ack{ID: trackID, Phase: tc.phase, Status: tc.status, Duplicate: w.Code == 200})
			trackOK(t, err)
			if !bytes.Equal(bytes.TrimSpace(w.Body.Bytes()), want) || !reflect.DeepEqual(w.Header().Values("Content-Type"), []string{"application/json"}) {
				t.Fatal("inexact acknowledgment")
			}
		}
		if created != 1 {
			t.Fatalf("committed %d times", created)
		}
	}
	if state := trackState(t, s.Book); state.Seq != before.Seq+2 || len(state.TrackRuns) != 1 || state.TrackRuns[trackID].Status != "ok" {
		t.Fatal("duplicate Book event")
	}
}

const circuitID = "cc00112233445566778899aabbccddee"

func circuitBody(leaf string) string {
	return fmt.Sprintf(`{"id":%q,"project":"darkfactory","track_id":%q,"attempts":3}`, circuitID, leaf)
}

// Create the evidence through the same signed start/finish ingress as a real
// reporter. A counter supplied by the launcher alone must never be sufficient.
func failTrack(t *testing.T, s Server, g trackHost, index int, parent, status string) string {
	t.Helper()
	id := fmt.Sprintf("%032x", index)
	start := strings.NewReplacer(trackID, id, `"start_ms":100`, fmt.Sprintf(`"start_ms":%d`, 100*index)).Replace(trackStart)
	if parent != "" {
		start = strings.TrimSuffix(start, "}") + `,"parent_id":"` + parent + `"}`
	}
	post := func(phase, raw string) {
		t.Helper()
		if w := doReq(s, "POST", "/api/track", g.Transport, g.wire(t, phase, raw), nil); w.Code != 201 {
			t.Fatalf("%s %d: %d %s", phase, index, w.Code, w.Body)
		}
	}
	post("start", start)
	if status != "running" {
		outcome := map[string]string{
			"infra_failed": `"infra_failed","exit":null,"summary_code":"launch_failed"`,
			"failed":       `"failed","exit":2,"summary_code":"nonzero"`,
			"ok":           `"ok","exit":null,"summary_code":"completed"`,
			"unknown":      `"unknown","exit":null,"summary_code":"lost"`,
		}[status]
		post("finish", fmt.Sprintf(`{"id":%q,"project":"darkfactory","end_ms":%d,"duration_ms":50,"status":%s}`, id, 100*index+50, outcome))
	}
	return id
}

func TestCircuitSignedThresholdAndIsolation(t *testing.T) {
	s, g, _ := trackServer(t, true)
	s.Host = DefaultAddr
	one := failTrack(t, s, g, 1, "", "infra_failed")
	two := failTrack(t, s, g, 2, one, "infra_failed")
	three := failTrack(t, s, g, 3, two, "infra_failed")
	running := failTrack(t, s, g, 4, two, "running")
	wrong := failTrack(t, s, g, 5, one, "failed")
	broken := failTrack(t, s, g, 6, wrong, "infra_failed")
	success := failTrack(t, s, g, 7, two, "ok")
	unknown := failTrack(t, s, g, 8, two, "unknown")
	raw := circuitBody(three)
	wire := g.wire(t, "circuit", raw)
	before := trackState(t, s.Book)
	check := func(name, auth string, b []byte, want int) {
		t.Helper()
		w := doReq(s, "POST", "/api/track", auth, b, nil)
		if w.Code != want || strings.Contains(w.Body.String(), three) || strings.Contains(w.Body.String(), g.ID) {
			t.Fatalf("%s: unsafe response or status %d, want %d", name, w.Code, want)
		}
		trackUnchanged(t, s.Book, before)
	}
	for name, body := range map[string]string{
		"one": circuitBody(one), "two": circuitBody(two), "broken": circuitBody(broken), "ordinary failure": circuitBody(wrong),
		"success": circuitBody(success), "unconfirmed": circuitBody(unknown),
		"count low": strings.Replace(raw, `:3}`, `:2}`, 1), "count high": strings.Replace(raw, `:3}`, `:4}`, 1),
		"string count": strings.Replace(raw, `:3}`, `:"3"}`, 1), "null": strings.Replace(raw, `:3}`, `:null}`, 1),
		"alias": strings.Replace(raw, "attempts", "Attempts", 1), "missing": strings.Replace(raw, `,"attempts":3`, "", 1),
		"non-opaque": strings.Replace(raw, circuitID, "item:7", 1), "bad ref": strings.Replace(raw, three, "user-input", 1),
		"action": `{"action":"reset",` + raw[1:], "text": `{"text":"private",` + raw[1:], "status": `{"status":"ok",` + raw[1:],
	} {
		check(name, g.Transport, g.wire(t, "circuit", body), 400)
	}
	for _, id := range []string{running, trackID} {
		check("pending dependency", g.Transport, g.wire(t, "circuit", circuitBody(id)), 409)
	}
	for _, project := range []string{"mo-grader", "autoresearcher", "not-in-book"} {
		check("project", g.Transport, g.wire(t, "circuit", strings.Replace(raw, trackProject, project, 1)), 403)
	}
	// Even when both projects are granted, the track evidence is not
	// transferable across them.
	wide := Server{Book: s.Book, Token: s.Token, Write: true, Host: DefaultAddr}
	trackOK(t, wide.EnableTracking(g.file(t), []string{trackProject, "mo-grader"}))
	cross := g.wire(t, "circuit", strings.Replace(raw, trackProject, "mo-grader", 1))
	if w := doReq(wide, "POST", "/api/track", g.Transport, cross, nil); w.Code != 400 {
		t.Fatalf("cross-project circuit: %d", w.Code)
	}
	trackUnchanged(t, s.Book, before)
	bad := g
	bad.ID = "another"
	check("foreign reporter", g.Transport, bad.wire(t, "circuit", raw), 400)
	bad = g
	bad.Signing = g.Usage
	check("usage signer", g.Transport, bad.wire(t, "circuit", raw), 400)
	check("tampered", g.Transport, bytes.Replace(wire, []byte(three), []byte(two), 1), 400)
	check("duplicate", g.Transport, bytes.Replace(wire, []byte(`"attempts":3`), []byte(`"attempts":3,"attempts":3`), 1), 400)
	check("extra envelope", g.Transport, append([]byte(`{"action":1,`), wire[1:]...), 400)
	for _, token := range []string{"", s.Token, g.Signing, g.Usage} {
		check("not reporter", token, wire, 401)
	}
	trackOK(t, s.Book.FreezeDeliveries(t.Context(), nil))
	before = trackState(t, s.Book)
	check("frozen", g.Transport, wire, 503)
	trackOK(t, s.Book.ResumeDeliveries(t.Context()))
}

func incidentRequest(s api.Server, method, path, auth, body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = s.Host
	if auth != "" {
		r.Header.Set("Authorization", "Bearer "+auth)
	}
	if method == "POST" {
		r.Header.Set("Origin", "http://"+s.Host)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Content-Type", "application/json")
	}
	if mutate != nil {
		mutate(r)
	}
	w := httptest.NewRecorder()
	s.ServeIncidents(w, r)
	return w
}

func TestIncidentOwnerAckReplayAndRestart(t *testing.T) {
	s, g, path := trackServer(t, false)
	s.Host = DefaultAddr
	var leaf string
	for i := 1; i <= 3; i++ {
		leaf = failTrack(t, s, g, i, leaf, "infra_failed")
	}
	before := trackState(t, s.Book)
	wire := g.wire(t, "circuit", circuitBody(leaf))
	report := func(want int) {
		t.Helper()
		w := doReq(s, "POST", "/api/track", g.Transport, wire, nil)
		ack, err := json.Marshal(tracking.Ack{ID: circuitID, Phase: "circuit", Status: "reported", Duplicate: want == 200})
		trackOK(t, err)
		if w.Code != want || !bytes.Equal(bytes.TrimSpace(w.Body.Bytes()), ack) {
			t.Fatalf("report: %d %s", w.Code, w.Body)
		}
	}
	report(201)
	s.Book.Close()
	var err error
	s.Book, err = book.OpenExisting(path)
	trackOK(t, err)
	defer s.Book.Close()
	report(200)
	state := trackState(t, s.Book)
	opened := state.Signals["circuit:"+circuitID]
	if state.Seq != before.Seq+1 || opened.Ref != leaf || opened.Kind != "circuit" || len(state.Signals) != 1 || len(state.Questions)+len(state.Decisions)+len(state.Tasks) != 0 {
		t.Fatal("not one isolated incident")
	}
	for _, conflict := range []string{strings.Replace(circuitBody(leaf), circuitID, trackID, 1), circuitBody(trackID)} {
		if w := doReq(s, "POST", "/api/track", g.Transport, g.wire(t, "circuit", conflict), nil); w.Code != 409 {
			t.Fatalf("conflict: %d", w.Code)
		}
	}
	owner := api.Server{Host: "127.0.0.1:7313", Secret: trackSecret(), Live: s.Book, Write: true}
	get, post := "/api/incidents", "/api/incidents/ack"
	body := fmt.Sprintf(`{"id":%q,"expected_at_ms":%d}`, circuitID, opened.At)
	want := api.OwnerIncident{ID: circuitID, Project: trackProject, TrackID: leaf, Attempts: 3, AtMS: opened.At}
	if api.OwnerIncidents(state, opened.At, false, true) != nil || api.OwnerIncidents(state, opened.At, true, false) != nil || len(api.OwnerIncidents(state, opened.At-1, false, false)) != 0 {
		t.Fatal("projected outside owner cut")
	}
	w := incidentRequest(owner, "GET", get, owner.Secret, "", nil)
	projection, err := json.Marshal(map[string]map[string]api.OwnerIncident{"Incidents": {circuitID: want}})
	trackOK(t, err)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !bytes.Equal(bytes.TrimSpace(w.Body.Bytes()), projection) {
		t.Fatalf("unsafe projection: %d %s", w.Code, w.Body)
	}
	deny := func(srv api.Server, method, target, key, raw string, mutate func(*http.Request)) {
		t.Helper()
		w := incidentRequest(srv, method, target, key, raw, mutate)
		if w.Code != 403 || w.Body.Len() != 0 {
			t.Fatalf("not denied: %s %s: %d", method, target, w.Code)
		}
	}
	mini, ro := owner, owner
	mini.MiniOnly, ro.Write = true, false
	for _, key := range []string{"", g.Transport, g.Signing, s.Token} {
		deny(owner, "GET", get, key, "", nil)
		deny(owner, "POST", post, key, body, nil)
	}
	deny(mini, "GET", get, owner.Secret, "", nil)
	deny(mini, "POST", post, owner.Secret, body, nil)
	deny(ro, "POST", post, owner.Secret, body, nil)
	for _, target := range []string{"/miniapp" + post, post + "?mode=demo", post + "?at=1", post + "?", post + "/", "/api/incidents/%61ck"} {
		deny(owner, "POST", target, owner.Secret, body, nil)
	}
	for _, raw := range []string{body + "{}", `{"status":"ok",` + body[1:], `{"id":"x",` + body[1:], strings.Replace(body, "id", "ID", 1), strings.Replace(body, circuitID, trackID, 1), strings.Replace(body, fmt.Sprint(opened.At), "1", 1), strings.Repeat(" ", 65536) + body} {
		deny(owner, "POST", post, owner.Secret, raw, nil)
	}
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Host = "localhost" }, func(r *http.Request) { r.Header.Del("Origin") }, func(r *http.Request) { r.Header.Add("Origin", "http://"+owner.Host) },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
		func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+owner.Secret) }, func(r *http.Request) { r.Header.Set("Tailscale-User-Login", "owner") },
	} {
		deny(owner, "POST", post, owner.Secret, body, mutate)
	}
	trackUnchanged(t, s.Book, state)
	trackOK(t, s.Book.FreezeDeliveries(t.Context(), nil))
	frozen := trackState(t, s.Book)
	if w := incidentRequest(owner, "POST", post, owner.Secret, body, nil); w.Code != 503 || w.Body.Len() != 0 {
		t.Fatalf("ack during freeze: %d", w.Code)
	}
	trackUnchanged(t, s.Book, frozen)
	trackOK(t, s.Book.ResumeDeliveries(t.Context()))
	state = trackState(t, s.Book)
	var wg sync.WaitGroup
	codes := make(chan int, 4)
	for range cap(codes) {
		wg.Go(func() { codes <- incidentRequest(owner, "POST", post, owner.Secret, body, nil).Code })
	}
	wg.Wait()
	close(codes)
	accepted := 0
	for code := range codes {
		if code == 204 {
			accepted++
		} else if code != 403 {
			t.Fatalf("ack status: %d", code)
		}
	}
	report(200)
	after := trackState(t, s.Book)
	ack := after.Signals["circuit_ack:"+circuitID]
	if accepted != 1 || after.Seq != state.Seq+1 || ack.Kind != "circuit_ack" || ack.Ref != opened.ID || ack.At <= opened.At || after.Signals[opened.ID] != opened ||
		len(api.OwnerIncidents(after, ack.At, false, false)) != 0 || api.OwnerIncidents(after, opened.At, false, false)[circuitID] != want ||
		!reflect.DeepEqual(state.TrackRuns, after.TrackRuns) || !reflect.DeepEqual(state.Projects, after.Projects) || len(after.Tasks)+len(after.Questions)+len(after.Decisions) != 0 {
		t.Fatal("ack is not an isolated immutable link")
	}
	trackOK(t, s.Book.ValidateCurrent(t.Context()))
}
