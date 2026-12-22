package api

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/telemetry"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func seedPrivateReleaseJournal(t *testing.T, b *book.Book, project string) (book.ReleaseBinding, book.ReleaseEvidence) {
	t.Helper()
	base, sha := strings.Repeat("2", 40), strings.Repeat("3", 40)
	target := strings.Repeat("4", 64)
	evidence := book.ReleaseEvidence{Outcome: book.ReleaseFailed, FailureCode: "RELEASE_MERGE",
		Observed: book.ReleaseHeads{Local: base, Remote: base, Deployed: base}, EvidenceSHA256: strings.Repeat("5", 64),
		FailureDigest: strings.Repeat("7", 64), LogSHA256: strings.Repeat("8", 64)}
	p := book.Proof{Task: "T01", AttemptID: "att-01", Branch: "main", Main: base, Base: base, SHA: sha, Hygiene: sha,
		Worker: "W1", L1: "C1", L2: "L2", Files: 1, ManifestSHA256: strings.Repeat("6", 64)}
	if err := b.Change(310, "seed", func(x *book.Tx) error {
		proj := x.Projects[project]
		proj.Push = true
		x.Put(proj)
		x.Put(book.Task{ID: p.Task, Project: project, Role: "release", Status: "releasing", SHA: sha})
		for i, r := range []book.Run{
			{ID: p.Worker, Role: "worker", Verdict: "DONE", Provider: "agy", Family: "google", Model: "gemini-4-neon"},
			{ID: p.L1, Role: "check", Verdict: "DONE"},
			{ID: p.L2, Role: "critic", Verdict: "APPROVE", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra"},
		} {
			r.Task, r.AttemptID, r.SHA, r.ManifestSHA256 = p.Task, p.AttemptID, sha, p.ManifestSHA256
			r.Status, r.Start, r.End = "ok", int64(301+i), int64(302+i)
			x.Put(r)
		}
		x.Put(book.Check{ID: p.L1, Run: p.L1, Path: "l1", SHA: sha, Passed: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var binding book.ReleaseBinding
	var intent book.ReleaseStep
	if err := b.Change(320, "release_step", func(x *book.Tx) (err error) {
		binding, err = release.AcceptCandidate(x, p, target)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(330, "release_step", func(x *book.Tx) (err error) {
		intent, err = release.BeginIntent(x, binding, book.ReleaseMerge)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(340, "release_step", func(x *book.Tx) error {
		return release.RecordEvidence(x, intent, evidence)
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(350, "release", func(x *book.Tx) error {
		failed, err := x.ReleaseProof(binding)
		if err != nil {
			return err
		}
		return release.Record(x, failed)
	}); err != nil {
		t.Fatal(err)
	}
	return binding, evidence
}

// Seed signed Book facts, not a hand-built HTTP DTO. The CLI's portfolio
// policy is tested separately; these are the Book's structural proof joins.
func seedPrivateMilestones(t *testing.T, b *book.Book, path string) map[string]book.Milestone {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	digest := func(label string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(label))) }
	var proofs []string
	if err := b.Change(410, "seed", func(x *book.Tx) error {
		for i := range 10 {
			project, task, id := fmt.Sprintf("project%d", i), fmt.Sprintf("task%d", i), fmt.Sprintf("P%d", i+2)
			sha := digest(task)[:40]
			x.Put(book.Project{ID: project})
			x.Put(book.Task{ID: task, Project: project, Status: "done", SHA: sha})
			x.Put(book.Proof{ID: id, Task: task, At: x.At, SHA: sha, ManifestSHA256: digest(project)})
			proofs = append(proofs, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	out := map[string]book.Milestone{}
	var parent string
	for _, phase := range []string{"M1", "M2"} {
		v, err := book.Verify(path)
		if err != nil {
			t.Fatal(err)
		}
		manifest := book.MilestoneManifest{Phase: phase, SourceHead: v.HeadSHA256, BuildSHA: digest(phase)[:40],
			ProofIDs: proofs, ObservedAtMS: v.State.Last + 1, Checks: []book.MilestoneCheck{
				{Name: "book.verify", Passed: true, SHA256: v.StateSHA256},
				{Name: "private.sentinel", Passed: true, SHA256: digest(phase + "sentinel")},
			}}
		if parent != "" {
			manifest.Checks = append(manifest.Checks, book.MilestoneCheck{Name: "m1.seal", Passed: true, SHA256: parent})
		}
		for _, id := range proofs {
			p := v.State.Proofs[id]
			tag := phase + id
			manifest.Artifacts = append(manifest.Artifacts, book.MilestoneArtifact{Project: v.State.Tasks[p.Task].Project,
				ProofID: id, SHA: p.SHA, ManifestSHA256: p.ManifestSHA256, DiffSHA256: digest(tag + "diff"),
				BeforeSHA256: digest(tag + "before"), AfterSHA256: digest(tag + "after"), Delivery: "native",
				DeliverySHA256: digest(tag + "delivery"), RollbackSHA256: digest(tag + "rollback"), OwnerSHA256: digest(tag + "owner")})
		}
		for _, slot := range []string{"hub", "worker", "peer1", "peer2"} {
			manifest.Hosts = append(manifest.Hosts, book.MilestoneHost{Slot: slot, FirstSHA256: digest(phase + slot + "first"), SecondSHA256: digest(phase + slot + "second")})
		}
		m, err := book.NewMilestone(manifest, fmt.Sprintf("%x", pub), fmt.Sprintf("%x", ed25519.Sign(key, manifest.SigningBytes())))
		if err != nil {
			t.Fatal(err)
		}
		m.AtMS = manifest.ObservedAtMS
		if err := b.Change(m.AtMS, "milestone", func(x *book.Tx) error { x.Put(m); return nil }); err != nil {
			t.Fatal(err)
		}
		parent, out[m.ID] = m.ManifestSHA256, m
	}
	return out
}

func TestRedactionTrackRunOwnerAllowlistAndPrivateReceipts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "book.db")
	b, err := book.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const (
		project   = "autoresearcher"
		trackID   = "0123456789abcdef0123456789abcdef"
		childID   = "0123456789abcdef0123456789abcdee"
		digestIn  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		digestOut = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		artifact  = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	)
	logDigest, tariff := strings.Repeat("f", 64), strings.Repeat("1", 64)
	const rate = "private-host-rate-version"
	if err := b.Change(100, "seed", func(x *book.Tx) error {
		x.Put(book.Project{ID: project, Name: project, Space: "private-space"})
		x.Put(book.Run{ID: "legacy", Start: 1, End: 2, TokensIn: 991, TokensOut: 992, CostMicro: 993})
		// Code machines independently populate the operational Hosts map.
		// Tracking metadata must not appear there or anywhere on the wire.
		x.Put(book.Run{ID: "measured", Start: 3, End: 4, Machine: "lab", Tab: "private-tab",
			TokensKnown: true, CacheKnown: true, CostKnown: true, CostMicro: 7, ChargeKnown: true,
			UsageSource: "tariff", RateVersion: rate, TariffDigest: tariff})
		_, _, err := x.StartTrack(book.TrackRun{
			ID: trackID, Project: project, Kind: book.TrackKindResearch,
			Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Start: 100,
		}, digestIn)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(200, "finish", func(x *book.Tx) error {
		_, _, err := x.FinishTrack(book.TrackRun{
			ID: trackID, Project: project, End: 200, DurationMS: 100,
			Status: book.TrackStatusOK, SummaryCode: book.TrackSummaryCompleted,
			Exit: new(0), ArtifactSHA256: artifact, LogSHA256: logDigest,
			TokensKnown: true, TokensIn: 23, TokensOut: 8, CacheKnown: true, CachedTokens: 3,
			CostKnown: true, CostMicro: 9, ChargeKnown: true, ChargeMicro: 0,
			UsageSource: "tariff", RateVersion: rate, TariffDigest: tariff,
		}, digestOut)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := b.Change(300, "continuation", func(x *book.Tx) error {
		_, _, err := x.StartTrack(book.TrackRun{
			ID: childID, ParentID: trackID, Project: project, Kind: book.TrackKindBenchmark,
			Provider: "none", Family: "none", Model: "none", Start: 300,
		}, digestIn)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	binding, evidence := seedPrivateReleaseJournal(t, b, project)
	head, backup := strings.Repeat("d", 64), strings.Repeat("e", 64)
	if err := b.Change(400, "migration_receipt", func(x *book.Tx) error {
		x.Put(book.MigrationReceipt{ID: head, SourceHeadSHA256: head, BackupSHA256: backup,
			SourceSeq: x.Seq + 1, KeptRows: x.Seq, DroppedTelemetryRows: 1, PolicyVersion: "private-policy", AtMs: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const miniOrigin = "https://mini.example.test"
	app := Server{
		Host: "127.0.0.1:7315", Live: b, Demo: b,
		AuthProbe: func(time.Time) []telemetry.AuthWarning { return nil },
		Secret:    rand.Text() + rand.Text(),
		Owner:     1, Token: "1:" + rand.Text(),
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
		for _, forbidden := range []string{`"PhaseDigests"`, `"ArtifactSHA256"`, `"LogSHA256"`, digestIn, digestOut, artifact, logDigest,
			`"TariffDigest"`, `"UsageSource"`, `"RateVersion"`, tariff, rate, "private-host", "private-tab", "private-space",
			`"ReleaseSteps"`, `"release_step"`, `"TargetManifestSHA256"`, `"CandidateSHA256"`, `"EvidenceSHA256"`,
			binding.StageKey(book.ReleaseAccepted), binding.StageKey(book.ReleaseMerge), binding.CandidateSHA256, binding.TargetManifestSHA256,
			`"FailureDigest"`, evidence.FailureDigest, evidence.EvidenceSHA256, evidence.LogSHA256,
			`"MigrationReceipts"`, `"migration_receipt"`, `"source_head_sha256"`, `"backup_sha256"`, head, backup, "private-policy"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("%s raw JSON leaked %q: %s", name, forbidden, body)
			}
		}
		if !strings.Contains(body, `"Projects"`) || !strings.Contains(body, project) {
			t.Fatalf("%s missing expected projection content: %s", name, body)
		}
	}

	owner := do("/api/state?mode=live", "", "Bearer "+app.Secret)
	assertRedacted("owner live", owner)
	var wire struct {
		TrackRuns, Runs map[string]map[string]any
	}
	if err := json.Unmarshal(owner.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	// Compare the entire object, including optional and null fields. Merely
	// decoding into the Go DTO would silently discard unexpected private keys.
	want := map[string]map[string]any{
		trackID: {
			"ID": trackID, "Project": project, "Kind": "research", "Provider": "codex", "Family": "openai", "Model": "gpt-6.3-astra",
			"Start": 100., "End": 200., "DurationMS": 100., "Status": "ok", "Exit": 0., "SummaryCode": "completed",
			"TokensKnown": true, "CacheKnown": true, "CostKnown": true, "ChargeKnown": true,
			"TokensIn": 23., "TokensOut": 8., "CachedTokens": 3., "CostMicro": 9., "ChargeMicro": 0.,
		},
		childID: {
			"ID": childID, "ParentID": trackID, "Project": project, "Kind": "benchmark", "Provider": "none", "Family": "none", "Model": "none",
			"Start": 300., "End": 0., "DurationMS": 0., "Status": "running", "Exit": nil,
			"TokensKnown": false, "CacheKnown": false, "CostKnown": false, "ChargeKnown": false,
			"TokensIn": nil, "TokensOut": nil, "CachedTokens": nil, "CostMicro": nil, "ChargeMicro": nil,
		},
	}
	if strings.Count(owner.Body.String(), `"TrackRuns":`) != 1 || !reflect.DeepEqual(wire.TrackRuns, want) {
		t.Fatalf("owner TrackRuns outside allowlist: %#v", wire.TrackRuns)
	}
	if wire.Runs["measured"]["Machine"] != "" || wire.Runs["measured"]["Tab"] != "" {
		t.Fatal("code run retained host bindings")
	}
	for k, measured := range map[string]float64{"TokensIn": 0, "TokensOut": 0, "CachedTokens": 0, "CostMicro": 7, "ChargeMicro": 0} {
		if value, ok := wire.Runs["legacy"][k]; !ok || value != nil || wire.Runs["measured"][k] != measured {
			t.Errorf("legacy/measured %s did not preserve null vs zero: %#v", k, wire.Runs)
		}
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"authenticated mini": do("/miniapp/api/state?mode=live", miniOrigin, miniAuth),
		"demo":               do("/api/state?mode=demo", "", "Bearer "+app.Secret),
	} {
		assertRedacted(name, w)
		if strings.Contains(w.Body.String(), `"TrackRuns"`) || strings.Contains(w.Body.String(), `"SummaryCode"`) {
			t.Fatalf("%s exposed owner tracking projection", name)
		}
	}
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
	t.Run("shared snapshot", func(t *testing.T) {
		for _, mode := range []struct{ demo, mini bool }{{}, {}, {mini: true}, {demo: true}, {demo: true, mini: true}} {
			t.Run(fmt.Sprintf("demo=%t/mini=%t", mode.demo, mode.mini), func(t *testing.T) {
				t.Parallel()
				v := Project(state, 400, 0, mode.demo, mode.mini)
				if v.State.TrackRuns != nil || v.State.MigrationReceipts != nil || v.State.ReleaseSteps != nil {
					t.Fatal("raw Book maps shadowed instead of cleared")
				}
				if mode.demo || mode.mini {
					if v.TrackRuns != nil {
						t.Fatal("owner exception present outside live owner view")
					}
					return
				}
				*v.TrackRuns[trackID].Exit = 17
				*v.TrackRuns[trackID].TokensIn = 99
				delete(v.TrackRuns, childID)
			})
		}
	})
	if len(state.ReleaseSteps) != 3 || state.ReleaseSteps[binding.StageKey(book.ReleaseAccepted)].ReleaseBinding != binding ||
		state.ReleaseSteps[binding.ResultKey(book.ReleaseMerge)].ReleaseEvidence != evidence || state.Proofs["P1"].FailureDigest != evidence.FailureDigest ||
		state.History[len(state.History)-3].ID != binding.ResultKey(book.ReleaseMerge) {
		t.Fatal("projection mutated the release journal or event marks")
	}
	if state.MigrationReceipts[head].BackupSHA256 != backup || state.History[len(state.History)-1].ID != head {
		t.Fatal("source receipt or history altered")
	}
	tr, ok := state.TrackRuns[trackID]
	if !ok || tr.Status != book.TrackStatusOK || tr.Project != project ||
		tr.PhaseDigests["start"] != digestIn || tr.PhaseDigests["finish"] != digestOut ||
		tr.ArtifactSHA256 != artifact || tr.LogSHA256 != logDigest || tr.TariffDigest != tariff || tr.RateVersion != rate ||
		tr.Exit == nil || *tr.Exit != 0 || tr.TokensIn != 23 || len(state.TrackRuns) != 2 || state.Runs["measured"].TariffDigest != tariff {
		t.Fatal("projection mutated private Book facts")
	}

	seals := seedPrivateMilestones(t, b, path)
	source, err := b.View(0)
	if err != nil || len(source.Milestones) != 2 || !reflect.DeepEqual(source.Milestones, seals) {
		t.Fatalf("both phases must be present before projection: %v", err)
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"owner live":         do("/api/state?mode=live", "", "Bearer "+app.Secret),
		"authenticated mini": do("/miniapp/api/state?mode=live", miniOrigin, miniAuth),
	} {
		assertRedacted(name, w)
		for _, m := range seals {
			for _, forbidden := range []string{`"Milestones"`, `"milestone"`, m.ID, m.ManifestSHA256, m.SignerKey, m.Signature,
				m.SourceHead, m.BuildSHA, m.Checks[0].SHA256, m.Checks[1].SHA256, m.Artifacts[0].OwnerSHA256, m.Hosts[0].FirstSHA256} {
				if strings.Contains(w.Body.String(), forbidden) {
					t.Fatalf("%s leaked private %s milestone data", name, m.Phase)
				}
			}
		}
		if view := Project(source, source.Last, 0, false, name == "authenticated mini"); view.State.Milestones != nil {
			t.Fatalf("%s retained hidden milestone map", name)
		}
	}
	after, err := b.View(0)
	if err != nil || !reflect.DeepEqual(source.Milestones, seals) || !reflect.DeepEqual(after.Milestones, seals) || !reflect.DeepEqual(source.History, after.History) {
		t.Fatalf("projection changed Book milestones or history: %v", err)
	}
	for _, mark := range after.History[len(after.History)-2:] {
		if mark.Kind != "milestone" || seals[mark.ID].AtMS != mark.At {
			t.Fatal("source milestone mark missing")
		}
	}
}

func TestProjectRedactsFailureDigestWithoutReleaseSteps(t *testing.T) {
	digest := strings.Repeat("7", 64)
	state := book.State{Proofs: map[string]book.Proof{
		"P1": {ID: "P1", Task: "T1", FailureDigest: digest, RollbackCommit: strings.Repeat("a", 40)},
	}}
	for _, demo := range []bool{false, true} {
		v := Project(state, 100, 0, demo, false)
		if got := v.State.Proofs["P1"].FailureDigest; got != "" {
			t.Fatalf("demo=%t leaked FailureDigest with empty ReleaseSteps: %q", demo, got)
		}
		if v.State.Proofs["P1"].ID != "P1" {
			t.Fatal("projection dropped an unrelated proof field")
		}
	}
	if state.Proofs["P1"].FailureDigest != digest {
		t.Fatal("projection mutated source proof")
	}
}
