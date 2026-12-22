package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"df3/internal/book"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTrackRunsAndMigrationReceiptsRedactedFromLiveAndMiniStateViews(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "private", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const (
		project   = "autoresearcher"
		trackID   = "0123456789abcdef0123456789abcdef"
		digestIn  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		digestOut = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		artifact  = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	)
	if err := b.Change(10, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: project, Name: project})
		_, _, err := x.StartTrack(book.TrackRun{
			ID: trackID, Project: project, Kind: book.TrackKindResearch,
			Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Start: 100,
		}, digestIn)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(20, "finish", func(x *book.Tx) error {
		_, _, err := x.FinishTrack(book.TrackRun{
			ID: trackID, Project: project, End: 200, DurationMS: 100,
			Status: book.TrackStatusOK, SummaryCode: book.TrackSummaryCompleted,
			ArtifactSHA256: artifact,
		}, digestOut)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	head, backup := strings.Repeat("d", 64), strings.Repeat("e", 64)
	if err := b.Change(30, "migration_receipt", func(x *book.Tx) error {
		x.Put(book.MigrationReceipt{ID: head, SourceHeadSHA256: head, BackupSHA256: backup,
			SourceSeq: 3, KeptRows: 2, DroppedTelemetryRows: 1, PolicyVersion: "private-policy", AtMs: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const miniOrigin = "https://mini.example.test"
	app := Server{
		Host: "127.0.0.1:7315", Live: b,
		Secret: rand.Text() + rand.Text(),
		Owner:  1, Token: "1:" + rand.Text(),
		MiniOrigin: miniOrigin,
	}
	mac := func(key []byte, text string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(text))
		return h.Sum(nil)
	}
	now := time.Now().Unix()
	user := `{"id":1}`
	signature := mac(mac([]byte("WebAppData"), app.Token), fmt.Sprintf("auth_date=%d\nuser=%s", now, user))
	miniAuth := fmt.Sprintf("tma auth_date=%d&user=%s&hash=%x", now, url.QueryEscape(user), signature)

	do := func(path, origin, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Host = app.Host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		return w
	}
	assertRedacted := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("%s got %d: %s", name, w.Code, w.Body.String())
		}
		body := w.Body.String()
		if !json.Valid(w.Body.Bytes()) {
			t.Fatalf("%s response is not valid JSON", name)
		}
		// The event-history IDs are intentionally part of the existing projection;
		// raw TrackRun fields, phase digests and artifact digests must be absent.
		for _, forbidden := range []string{`"TrackRuns"`, `"PhaseDigests"`, digestIn, digestOut, artifact,
			`"MigrationReceipts"`, `"migration_receipt"`, `"source_head_sha256"`, `"backup_sha256"`, head, backup, "private-policy"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("%s raw JSON leaked %q: %s", name, forbidden, body)
			}
		}
		if !strings.Contains(body, `"Projects"`) || !strings.Contains(body, project) {
			t.Fatalf("%s missing expected projection content: %s", name, body)
		}
	}

	// Live owner view succeeds and omits raw TrackRuns entirely.
	owner := do("/api/state?mode=live", "", "Bearer "+app.Secret)
	assertRedacted("owner live", owner)
	// Mini view through the authenticated Telegram route also omits the key.
	mini := do("/miniapp/api/state?mode=live", miniOrigin, miniAuth)
	assertRedacted("authenticated mini", mini)
	// A denied invalid literal mode is not redaction evidence, and the
	// owner-only route still requires authentication.
	if w := do("/api/state?mode=mini", "", "Bearer "+app.Secret); w.Code != http.StatusForbidden {
		t.Fatalf("/api/state?mode=mini got %d, want 403", w.Code)
	}
	if w := do("/api/state?mode=live", "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated owner live got %d, want 403", w.Code)
	}

	// The detached projection must not erase or mutate the source state.
	state, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if state.MigrationReceipts[head].BackupSHA256 != backup || state.History[len(state.History)-1].ID != head {
		t.Fatal("source receipt or history altered")
	}
	tr, ok := state.TrackRuns[trackID]
	if !ok || tr.Status != book.TrackStatusOK || tr.Project != project ||
		tr.PhaseDigests["start"] != digestIn || tr.PhaseDigests["finish"] != digestOut ||
		tr.ArtifactSHA256 != artifact {
		t.Fatalf("source TrackRuns altered: %+v", state.TrackRuns)
	}
	// Positive owner-only exception: the full owner live view still exposes
	// ordinary project facts while mini also keeps the project projection.
	if !strings.Contains(owner.Body.String(), `"autoresearcher"`) {
		t.Fatalf("owner live lost ordinary project data: %s", owner.Body.String())
	}
}
