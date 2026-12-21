package book

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openTestBook(t *testing.T) (*Book, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "private", "book.db")
	b, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b, p
}

func insertRawEvent(t *testing.T, tx *sql.Tx, typ, id, kind string, payload []byte) projectionHead {
	t.Helper()
	var old projectionHead
	if err := tx.QueryRow(`SELECT seq,head_sha256,updated_at_ms FROM book_state WHERE singleton=1`).Scan(&old.seq, &old.hash, &old.last); err != nil {
		t.Fatal(err)
	}
	m := Mark{At: old.last + 1, Kind: kind, ID: id}
	h := digest(old.seq+1, m, typ, old.hash, payload)
	if err := execOne(tx, `INSERT INTO book_events VALUES(?,?,?,?,?,?,?,?)`, old.seq+1, m.At, typ, id, kind, payload, old.hash, h); err != nil {
		t.Fatal(err)
	}
	return old
}

// Historical facts bypass live admission, not replay. Commit a matching snapshot
// for valid imports, but leave deliberately invalid tails unprojected.
func appendRawEvent(t *testing.T, b *Book, typ, id, kind string, payload []byte) error {
	t.Helper()
	tx, err := b.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	old := insertRawEvent(t, tx, typ, id, kind, payload)
	s, head, replayErr := replayFrom(tx, State{}, "", 0)
	if replayErr == nil {
		if _, err := advanceProjection(tx, old, s, head); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return replayErr
}

func TestCleanDocument(t *testing.T) {
	// Real repo-local Wave 1 spec documents must pass CleanDocument with default 512 KiB limit.
	for _, rel := range []string{
		filepath.Join("..", "..", "..", "docs", "specs", "wave1-df-sdlc-catalog.md"),
		filepath.Join("..", "..", "..", "docs", "specs", "wave1-tickets.md"),
	} {
		data, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if !CleanDocument(string(data), 0) {
			t.Fatalf("expected repo-local spec %s (%d bytes) to pass CleanDocument", rel, len(data))
		}
	}

	// Negative fixtures.
	secret := "sk-" + rand.Text()
	cases := []struct {
		name string
		text string
		max  int
	}{
		{"empty", "", 0},
		{"whitespace", "   \n\t  ", 0},
		{"invalid_utf8", string([]byte{0xff, 0xfe, 'a'}), 0},
		{"nul_byte", "hello\x00world", 0},
		{"exceeds_explicit_max", "0123456789a", 10},
		{"exceeds_default_512k", strings.Repeat("a", DefaultMaxDocumentBytes+1), 0},
		{"sensitive_api_key", "key = " + secret, 0},
		{"sensitive_email", "contact user" + "@example.invalid for info", 0},
		{"sensitive_home_path", "path /home/" + "alice/secret", 0},
	}
	for _, tc := range cases {
		if CleanDocument(tc.text, tc.max) {
			t.Errorf("case %s: expected CleanDocument to return false", tc.name)
		}
	}
	if !CleanDocument(strings.Repeat("a", DefaultMaxDocumentBytes), 0) {
		t.Fatal("exact 512 KiB clean document should pass")
	}
}

func TestOwnerDecisionAndSignals(t *testing.T) {
	b, _ := openTestBook(t)
	if err := b.Change(1000, "project", func(x *Tx) error {
		x.Put(Project{ID: "df", Name: "Darkfactory"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Non-empty d.ID must be rejected with ErrDenied.
	if err := b.Change(1001, "decide", func(x *Tx) error {
		_, err := x.RecordOwnerDecision(Decision{
			ID:         "D99",
			Project:    "df",
			Kind:       "spec_finding",
			CaseID:     "case1",
			Ref:        "F1",
			Outcome:    "approved",
			Reason:     "looks good",
			AuthSource: "cli_owner_key",
		})
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("expected ErrDenied for non-empty ID, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Record a valid spec_finding decision (auto-allocates D1).
	var d1 Decision
	if err := b.Change(1002, "decide", func(x *Tx) error {
		var err error
		d1, err = x.RecordOwnerDecision(Decision{
			Project:    "df",
			Kind:       "spec_finding",
			CaseID:     "case1",
			Ref:        "F1",
			Outcome:    "selected_option",
			ChoiceText: "Use option B",
			Reason:     "owner selected option B",
			AuthSource: "api_tailscale",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if d1.ID != "D1" || d1.Actor != "owner" || d1.At != 1002 {
		t.Fatalf("unexpected D1: %+v", d1)
	}

	// Duplicate active decision for (project, kind, caseID, ref) must be rejected.
	if err := b.Change(1003, "decide", func(x *Tx) error {
		_, err := x.RecordOwnerDecision(Decision{
			Project:    "df",
			Kind:       "spec_finding",
			CaseID:     "case1",
			Ref:        "F1",
			Outcome:    "rejected",
			Reason:     "conflicting",
			AuthSource: "api_owner_key",
		})
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("expected ErrDenied for duplicate active decision, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Decision immutability (book.go:157): overwriting D1 via Tx.Put must fail.
	if err := b.Change(1004, "mutate", func(x *Tx) error {
		x.Put(Decision{ID: "D1", Reason: "tampered", Actor: "owner"})
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied on Decision overwrite, got %v", err)
	}

	// Revoke D1 via append-only Signal; double revocation must fail.
	if err := b.Change(1005, "revoke", func(x *Tx) error {
		if err := x.RevokeOwnerDecision("D1", "superseded by new requirement"); err != nil {
			return err
		}
		if err := x.RevokeOwnerDecision("D1", "second revoke"); !errors.Is(err, ErrDenied) {
			t.Fatalf("expected ErrDenied on double revoke, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	revoked, expired, consumedBy := s.DecisionStatus("D1", 1005)
	if !revoked || expired || consumedBy != "" {
		t.Fatalf("unexpected status for D1: revoked=%v expired=%v consumedBy=%q", revoked, expired, consumedBy)
	}
	// D1 itself must remain intact and unmutated.
	if s.Decisions["D1"].Outcome != "selected_option" || s.Decisions["D1"].ChoiceText != "Use option B" {
		t.Fatalf("D1 was mutated: %+v", s.Decisions["D1"])
	}

	// After revocation, recording a new decision for the same (project, kind, caseID, ref) succeeds as D2.
	var d2 Decision
	if err := b.Change(1006, "decide", func(x *Tx) error {
		var err error
		d2, err = x.RecordOwnerDecision(Decision{
			Project:    "df",
			Kind:       "spec_finding",
			CaseID:     "case1",
			Ref:        "F1",
			Outcome:    "approved",
			Reason:     "approved after revocation",
			AuthSource: "cli_owner_key",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if d2.ID != "D2" {
		t.Fatalf("expected D2, got %s", d2.ID)
	}

	// urgent_fast_track requires finite ExpiresAt within (x.At, x.At + 72h].
	if err := b.Change(2000, "decide", func(x *Tx) error {
		for _, exp := range []int64{0, 1999, 2000, 2000 + MaxUrgentDecisionTTL + 1} {
			_, err := x.RecordOwnerDecision(Decision{
				Project:    "df",
				Kind:       "urgent_fast_track",
				Ref:        "plan-1",
				Outcome:    "approved",
				Reason:     "urgent fix",
				AuthSource: "cli_owner_key",
				ExpiresAt:  exp,
			})
			if !errors.Is(err, ErrDenied) {
				t.Fatalf("expected ErrDenied for expiresAt=%d, got %v", exp, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var d3 Decision
	if err := b.Change(2001, "decide", func(x *Tx) error {
		var err error
		d3, err = x.RecordOwnerDecision(Decision{
			Project:    "df",
			Kind:       "urgent_fast_track",
			Ref:        "plan-1",
			Outcome:    "approved",
			Reason:     "urgent prod hotfix",
			AuthSource: "api_owner_key",
			ExpiresAt:  2001 + DefaultUrgentDecisionTTL,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if d3.ID != "D3" {
		t.Fatalf("expected D3, got %s", d3.ID)
	}

	// Consume D3 via immutable decision_consumed Signal.
	if err := b.Change(2002, "enqueue", func(x *Tx) error {
		x.Put(Signal{
			ID:   DecisionConsumedSignalID(d3.ID),
			Kind: SignalDecisionConsumed,
			Ref:  "plan-1",
			At:   x.At,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Overwriting decision_consumed:D3 or decision_revoked:D1 via Tx.Put must fail.
	if err := b.Change(2003, "mutate", func(x *Tx) error {
		x.Put(Signal{ID: DecisionConsumedSignalID(d3.ID), Kind: SignalDecisionConsumed, Ref: "plan-2", At: x.At})
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied overwriting decision_consumed, got %v", err)
	}
	if err := b.Change(2004, "mutate", func(x *Tx) error {
		x.Put(Signal{ID: DecisionRevokedSignalID(d1.ID), Kind: SignalDecisionRevoked, Ref: "other", At: x.At})
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied overwriting decision_revoked, got %v", err)
	}
	// Forging reserved signal for non-existent decision must fail.
	if err := b.Change(2005, "mutate", func(x *Tx) error {
		x.Put(Signal{ID: DecisionConsumedSignalID("D999"), Kind: SignalDecisionConsumed, Ref: "plan-x", At: x.At})
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for missing decision signal, got %v", err)
	}

	s, err = b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	revoked, expired, consumedBy = s.DecisionStatus(d3.ID, 2001+DefaultUrgentDecisionTTL-1)
	if revoked || expired || consumedBy != "plan-1" {
		t.Fatalf("unexpected pre-expiry status: revoked=%v expired=%v consumedBy=%q", revoked, expired, consumedBy)
	}
	revoked, expired, consumedBy = s.DecisionStatus(d3.ID, 2001+DefaultUrgentDecisionTTL)
	if revoked || !expired || consumedBy != "plan-1" {
		t.Fatalf("unexpected post-expiry status: revoked=%v expired=%v consumedBy=%q", revoked, expired, consumedBy)
	}

	// nextDecisionID must skip gaps (e.g. D10 -> D11).
	if err := b.Change(2006, "gap", func(x *Tx) error {
		x.Put(Decision{ID: "D10", Actor: "default", Reason: "auto"})
		// Revoking non-owner decision must fail.
		if err := x.RevokeOwnerDecision("D10", "nope"); !errors.Is(err, ErrDenied) {
			t.Fatalf("expected ErrDenied revoking non-owner decision, got %v", err)
		}
		dNext, err := x.RecordOwnerDecision(Decision{
			Project:    "df",
			Kind:       "spec_finding",
			CaseID:     "case2",
			Ref:        "F2",
			Outcome:    "approved",
			Reason:     "ok",
			AuthSource: "cli_owner_key",
		})
		if err != nil {
			return err
		}
		if dNext.ID != "D11" {
			t.Fatalf("expected D11 after D10, got %s", dNext.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSpecReviewLifecycleAndAntiReset(t *testing.T) {
	b, _ := openTestBook(t)
	if err := b.Change(100, "init", func(x *Tx) error {
		x.Put(Project{ID: "df", Name: "Darkfactory"})
		x.Put(Project{ID: "other", Name: "Other"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Canonical CaseID matches sha256(project + "\x00" + clean(spec_path))[:16].
	wantSum := sha256.Sum256([]byte("df\x00docs/specs/feature.md"))
	wantCase := fmt.Sprintf("%x", wantSum)[:16]
	if got := SpecReviewCaseID("df", "./docs//specs/feature.md"); got != wantCase {
		t.Fatalf("canonical CaseID mismatch: got %q want %q", got, wantCase)
	}

	// Non-empty sr.ID must be rejected with ErrDenied.
	if err := b.Change(101, "sr", func(x *Tx) error {
		_, err := x.RecordSpecReview(SpecReview{
			ID:       "SR1",
			Project:  "df",
			Round:    1,
			SpecPath: "docs/specs/feature.md",
			Status:   "pass",
		})
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("expected ErrDenied for non-empty sr.ID, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// still_open finding must force non-pass.
	if err := b.Change(102, "sr", func(x *Tx) error {
		_, err := x.RecordSpecReview(SpecReview{
			Project:  "df",
			Round:    1,
			SpecPath: "docs/specs/feature.md",
			Status:   "pass",
			Findings: []SpecFinding{{ID: "F1", Status: "still_open"}},
		})
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("expected ErrDenied for pass with still_open finding, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Record Round 1 revise on canonical case.
	var sr1 SpecReview
	if err := b.Change(103, "sr", func(x *Tx) error {
		var err error
		sr1, err = x.RecordSpecReview(SpecReview{
			Project:        "df",
			Round:          1,
			SpecPath:       "./docs//specs/feature.md",
			Status:         "revise",
			AuthorFamilies: []string{"anthropic"},
			Findings:       []SpecFinding{{ID: "F1", Category: "ambiguity", ResolutionMarker: "User decision needed", Status: "open"}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if sr1.ID != "SR1" || sr1.CaseID != wantCase || sr1.SpecPath != "docs/specs/feature.md" || sr1.OpenFindings != 1 {
		t.Fatalf("unexpected SR1: %+v", sr1)
	}

	// Open-case anti-reset: opening a fresh CaseID for the same (project, spec_path) must fail.
	if err := b.Change(104, "sr", func(x *Tx) error {
		_, err := x.RecordSpecReview(SpecReview{
			CaseID:   "fresh-reset-attempt",
			Project:  "df",
			Round:    1,
			SpecPath: "docs/specs/feature.md",
			Status:   "pass",
		})
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("expected ErrDenied on fresh-case anti-reset, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Continuation binding: changing Project or SpecPath on Round 2 must fail.
	if err := b.Change(105, "sr", func(x *Tx) error {
		_, err := x.RecordSpecReview(SpecReview{
			CaseID:     sr1.CaseID,
			PreviousID: sr1.ID,
			Project:    "other",
			Round:      2,
			SpecPath:   "docs/specs/feature.md",
			Status:     "pass",
		})
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("expected ErrDenied on project change in continuation, got %v", err)
		}
		_, err = x.RecordSpecReview(SpecReview{
			CaseID:     sr1.CaseID,
			PreviousID: sr1.ID,
			Project:    "df",
			Round:      2,
			SpecPath:   "docs/specs/other.md",
			Status:     "pass",
		})
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("expected ErrDenied on SpecPath change in continuation, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Close canonical case at Round 2 pass.
	var sr2 SpecReview
	if err := b.Change(106, "sr", func(x *Tx) error {
		var err error
		sr2, err = x.RecordSpecReview(SpecReview{
			CaseID:     sr1.CaseID,
			PreviousID: sr1.ID,
			Project:    "df",
			Round:      2,
			SpecPath:   "docs/specs/feature.md",
			Status:     "pass",
			Findings:   []SpecFinding{{ID: "F1", Status: "fixed", EvidenceRef: "D1"}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if sr2.ID != "SR2" || sr2.OpenFindings != 0 {
		t.Fatalf("unexpected SR2: %+v", sr2)
	}

	// Now open Case B for the same (project, spec_path) with status revise (OPEN).
	if err := b.Change(107, "sr", func(x *Tx) error {
		_, err := x.RecordSpecReview(SpecReview{
			CaseID:   "case-b",
			Project:  "df",
			Round:    1,
			SpecPath: "docs/specs/feature.md",
			Status:   "revise",
			Findings: []SpecFinding{{ID: "F2", Status: "open"}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Open-case anti-reset on CONTINUATION: continuing closed Case A (sr2) while Case B is open must fail!
	if err := b.Change(108, "sr", func(x *Tx) error {
		_, err := x.RecordSpecReview(SpecReview{
			CaseID:     sr1.CaseID,
			PreviousID: sr2.ID,
			Project:    "df",
			Round:      3,
			SpecPath:   "docs/specs/feature.md",
			Status:     "pass",
		})
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("expected ErrDenied on continuation while another case is open, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSpecReviewNumericOrderAndMultiCaseSingleTx(t *testing.T) {
	b, path := openTestBook(t)
	if err := b.Change(1, "init", func(x *Tx) error {
		x.Put(Project{ID: "df", Name: "Darkfactory"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Cross SR9 -> SR10 on one legal two-round case in the same patch,
	// then open Case B at SR11 for the same spec.
	if err := b.Change(2, "multi_sr", func(x *Tx) error {
		for i := range 8 {
			if _, err := x.RecordSpecReview(SpecReview{
				Project: "df", Round: 1, SpecPath: fmt.Sprintf("seed-%d.md", i), Status: "pass",
			}); err != nil {
				return err
			}
		}
		var prev SpecReview
		for round := 1; round <= 2; round++ {
			status := "revise"
			findings := []SpecFinding{{ID: "F9", Status: "open"}}
			if round == 2 {
				status = "pass"
				findings[0].Status = "fixed"
			}
			var err error
			prev, err = x.RecordSpecReview(SpecReview{
				CaseID:     "case-a",
				PreviousID: prev.ID,
				Project:    "df",
				Round:      round,
				SpecPath:   "docs/specs/multi.md",
				Status:     status,
				Findings:   findings,
			})
			if err != nil {
				return err
			}
		}
		if prev.ID != "SR10" {
			t.Fatalf("expected SR10, got %s", prev.ID)
		}
		sr11, err := x.RecordSpecReview(SpecReview{
			CaseID:   "case-b",
			Project:  "df",
			Round:    1,
			SpecPath: "docs/specs/multi.md",
			Status:   "revise",
			Findings: []SpecFinding{{ID: "B1", Status: "open"}},
		})
		if err != nil {
			return err
		}
		if sr11.ID != "SR11" {
			t.Fatalf("expected SR11, got %s", sr11.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// View(0) and cold reopen + View(0) must replay cleanly in numeric SR1..SR11 order.
	s, err := b.View(0)
	if err != nil {
		t.Fatalf("View(0) after multi-case single-Tx failed: %v", err)
	}
	if len(s.SpecReviews) != 11 || s.SpecReviews["SR10"].Status != "pass" || s.SpecReviews["SR11"].CaseID != "case-b" {
		t.Fatalf("unexpected replayed spec reviews: len=%d", len(s.SpecReviews))
	}
	b2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	s2, err := b2.View(0)
	if err != nil {
		t.Fatalf("cold replay View(0) failed: %v", err)
	}
	if len(s2.SpecReviews) != 11 {
		t.Fatalf("cold replay count mismatch: %d", len(s2.SpecReviews))
	}
}

// Exercise the API, direct Put and serialized commit guard independently. In
// the last case simulate a patch bypassing Put's validation in this package.
func assertDeniedReviewWrite(t *testing.T, b *Book, at int64, sr SpecReview) {
	t.Helper()
	for _, route := range []string{"record", "put", "commit"} {
		err := b.Change(at, "review", func(x *Tx) error {
			if route == "record" {
				_, err := x.RecordSpecReview(sr)
				if !errors.Is(err, ErrDenied) {
					t.Fatalf("RecordSpecReview returned %v for %+v", err, sr)
				}
				return err
			}
			fact := sr
			fact.ID = x.nextSpecReviewID()
			if route == "put" {
				x.Put(fact)
				if !x.invalid {
					t.Fatalf("Put accepted %+v", fact)
				}
			} else {
				x.Put(x.Projects[sr.Project])
				put(&x.patch.SpecReviews, fact.ID, fact)
			}
			return nil
		})
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("%s: expected ErrDenied for %+v, got %v", route, sr, err)
		}
	}
}

func TestSpecReviewLegacyReplayAndLiveWriteFence(t *testing.T) {
	b, path := openTestBook(t)
	if err := b.Change(1, "init", func(x *Tx) error {
		x.Put(Project{ID: "df"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Historical facts bypass today's writer, not the reducer or hash chain.
	for _, chain := range []struct {
		lastID, rounds int
		finding        string
	}{{34, 17, "F1"}, {46, 4, "F2"}, {68, 4, "F3"}, {71, 3, "ROUND_CAP"}, {74, 3, "F4"}} {
		prev := ""
		for round := 1; round <= chain.rounds; round++ {
			id := fmt.Sprintf("SR%d", chain.lastID-chain.rounds+round)
			sr := SpecReview{
				ID: id, Project: "df", CaseID: chain.finding, PreviousID: prev, Round: round,
				SpecPath: chain.finding + ".md", Status: "revise", OpenFindings: 1,
				Findings: []SpecFinding{{ID: chain.finding, Status: "open", ResolutionMarker: "User decision needed"}},
			}
			payload, err := json.Marshal(State{SpecReviews: map[string]SpecReview{id: sr}})
			if err != nil {
				t.Fatal(err)
			}
			if err := appendRawEvent(t, b, "book.SpecReview", id, "legacy", payload); err != nil {
				t.Fatal(err)
			}
			prev = id
		}
	}
	b.Close()
	reopen := func() (*Book, State) {
		t.Helper()
		cold, err := OpenExisting(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cold.Close)
		s, err := cold.View(0)
		if err != nil || s.SpecReviews["SR34"].Round != 17 || s.SpecReviews["SR46"].Round != 4 || s.SpecReviews["SR68"].Round != 4 {
			t.Fatalf("legacy replay failed: %v, reviews=%d", err, len(s.SpecReviews))
		}
		return cold, s
	}
	b, s := reopen()
	legacy := s.SpecReviews["SR71"]
	if err := b.Change(100, "owner", func(x *Tx) error {
		_, err := x.RecordOwnerDecision(Decision{Kind: "spec_finding", Project: "df", CaseID: legacy.CaseID,
			Ref: RoundCapResetRef, Outcome: "approved", Reason: "reopen", AuthSource: "cli_owner_key"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s, err := b.View(0)
	if err != nil || legacy.Round != 3 || HasApprovedRoundCapReset(s, "df", legacy.CaseID, legacy, 100) {
		t.Fatalf("legacy collision must not authorize reset: %v, %+v", err, legacy)
	}
	// A pre-D-152 case without a successor can now continue at round four.
	legal := SpecReview{At: 101, Project: "df", CaseID: "F4", SpecPath: "F4.md", Round: 4, PreviousID: "SR74", Status: "pass"}
	for _, id := range []string{"ROUND_CAP", "round_cap", " Round_Cap "} {
		reserved := legal
		reserved.Findings = []SpecFinding{{ID: id, Status: "fixed"}}
		assertDeniedReviewWrite(t, b, 101, reserved)
	}
	legal.At = 0
	if err := b.Change(101, "direct", func(x *Tx) error {
		fact := legal
		fact.ID = x.nextSpecReviewID()
		x.Put(fact)
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("direct Put must require transaction time: %v", err)
	}
	if err := b.Change(101, "review", func(x *Tx) error {
		_, err := x.RecordSpecReview(legal)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	b.Close()
	_, s = reopen()
	if sr := s.SpecReviews["SR75"]; sr.CaseID != legal.CaseID || sr.Round != 4 || sr.At != 101 {
		t.Fatalf("legal write after replay: %+v", sr)
	}
}

func TestSpecReviewLegacyThreeRoundHandoffIsReplayOnly(t *testing.T) {
	b, path := openTestBook(t)
	if err := b.Change(1, "legacy", func(x *Tx) error {
		x.Put(Project{ID: "df"})
		prev := ""
		for r := 1; r <= 3; r++ {
			sr, err := x.RecordSpecReview(SpecReview{Project: "df", CaseID: "A", SpecPath: "spec.md",
				Round: r, PreviousID: prev, Status: "revise", Findings: []SpecFinding{{ID: "F", Status: "open"}}})
			if err != nil {
				return err
			}
			prev = sr.ID
		}
		_, err := x.RecordOwnerDecision(Decision{Project: "df", CaseID: "A", Kind: "spec_finding", Ref: RoundCapResetRef,
			Outcome: "approved", AuthSource: "cli_owner_key", Reason: "legacy reset", ExpiresAt: 3})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	first := SpecReview{Project: "df", CaseID: "B", SpecPath: "spec.md", Round: 1, At: 2, Status: "revise"}
	assertDeniedReviewWrite(t, b, 2, first)
	first.ID = "SR4"
	raw, err := json.Marshal(State{SpecReviews: map[string]SpecReview{first.ID: first}})
	if err != nil {
		t.Fatal(err)
	}
	if err := appendRawEvent(t, b, "book.SpecReview", first.ID, "legacy", raw); err != nil {
		t.Fatal(err)
	}
	b.Close()
	cold, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	if err := cold.Change(3, "continue", func(x *Tx) error {
		_, err := x.RecordSpecReview(SpecReview{Project: "df", CaseID: "B", SpecPath: "spec.md",
			Round: 2, PreviousID: first.ID, Status: "pass"})
		return err
	}); err != nil {
		t.Fatalf("legacy handoff must survive replay and reset expiry: %v", err)
	}
	if s, err := cold.View(0); err != nil || s.SpecReviews["SR5"].Status != "pass" {
		t.Fatalf("replay after continuation: %v", err)
	}
}

func TestSpecReviewBackdatingCannotReuseExpiredReset(t *testing.T) {
	b, path := openTestBook(t)
	if err := b.Change(100, "cap", func(x *Tx) error {
		x.Put(Project{ID: "df"})
		prev := ""
		for r := 1; r <= MaxSpecReviewRounds; r++ {
			sr, err := x.RecordSpecReview(SpecReview{Project: "df", CaseID: "A", SpecPath: "spec.md", Round: r,
				PreviousID: prev, Status: "revise", Findings: []SpecFinding{{ID: "F", Status: "open"}}})
			if err != nil {
				return err
			}
			prev = sr.ID
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(110, "reset", func(x *Tx) error {
		_, err := x.RecordOwnerDecision(Decision{Project: "df", CaseID: "A", Kind: "spec_finding", Ref: RoundCapResetRef,
			Outcome: "approved", AuthSource: "cli_owner_key", Reason: "restart review", ExpiresAt: 150})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Even an active reset never authorizes a sixth round on the same case.
	assertDeniedReviewWrite(t, b, 120, SpecReview{Project: "df", CaseID: "A", SpecPath: "spec.md", Round: 6, PreviousID: "SR5", At: 120, Status: "pass"})
	backdated := SpecReview{Project: "df", CaseID: "B", SpecPath: "spec.md", Round: 1, At: 120, Status: "pass"}
	assertDeniedReviewWrite(t, b, 200, backdated)
	if err := b.Change(200, "mutate_tx_clock", func(x *Tx) error {
		x.At = 120
		_, err := x.RecordSpecReview(backdated)
		if err != nil {
			t.Fatalf("control: valid as of 120: %v", err)
		}
		return nil
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("commit trusted modified Tx.At: %v", err)
	}
	b.Close()
	cold, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	if s, err := cold.View(0); err != nil || len(s.SpecReviews) != 5 || s.SpecReviews["SR5"].Round != 5 || s.Last != 110 {
		t.Fatalf("rejected writes leaked into cold replay: last=%d, err=%v", s.Last, err)
	}
}

func TestRoundCapResetAsOfRequiresAllOwnerChoices(t *testing.T) {
	capped := SpecReview{ID: "SR9", SpecPath: "spec.md", Round: MaxSpecReviewRounds, Status: "block", At: 100, Findings: []SpecFinding{
		{ID: "F1", Status: "open", ResolutionMarker: "User decision needed"},
		{ID: "F2", Status: "still_open", ResolutionMarker: "User decision needed"},
		{ID: "F3", Status: "fixed", ResolutionMarker: "User decision needed"},
		{ID: "F4", Status: "open", ResolutionMarker: "Author fix"},
	}}
	reset := Decision{ID: "D1", Actor: "owner", Kind: "spec_finding", Project: "df", CaseID: "A", Ref: RoundCapResetRef, Outcome: "approved", At: 110, ExpiresAt: 150}
	f1, f2 := reset, reset
	f1.ID, f1.Ref = "D2", "F1"
	f2.ID, f2.Ref, f2.Outcome = "D3", "F2", "selected_option"
	s := State{Decisions: map[string]Decision{"D1": reset, "D2": f1, "D3": f2}, Signals: map[string]Signal{}}
	for _, at := range []int64{109, 110, 149, 150} {
		if HasApprovedRoundCapReset(s, "df", "A", capped, at) != (at >= 110 && at < 150) {
			t.Fatalf("wrong decision lifetime at %d", at)
		}
	}
	for _, invalid := range []SpecReview{
		{Round: 3, Status: "revise"}, {Round: 4, Status: "revise"}, {Round: 5, Status: "pass"},
		{Round: 5, Status: "revise", Findings: []SpecFinding{{ID: " round_cap ", Status: "still_open"}}},
	} {
		if HasApprovedRoundCapReset(s, "df", "A", invalid, 120) || IsSupersededCappedCase(s, "df", "A", invalid, "B", 1, 120) {
			t.Errorf("invalid handoff: %+v", invalid)
		}
	}
	for id, d := range s.Decisions {
		for name, mutate := range map[string]func(*Decision){
			"actor":    func(d *Decision) { d.Actor = "worker" },
			"kind":     func(d *Decision) { d.Kind = "urgent_fast_track" },
			"project":  func(d *Decision) { d.Project = "other" },
			"case":     func(d *Decision) { d.CaseID = "other" },
			"ref":      func(d *Decision) { d.Ref = "other" },
			"rejected": func(d *Decision) { d.Outcome = "rejected" },
			"future":   func(d *Decision) { d.At = 121 },
			"expired":  func(d *Decision) { d.ExpiresAt = 120 },
		} {
			bad := d
			mutate(&bad)
			s.Decisions[id] = bad
			if HasApprovedRoundCapReset(s, "df", "A", capped, 120) {
				t.Errorf("accepted %s with invalid %s", id, name)
			}
		}
		s.Decisions[id] = d
		revID := DecisionRevokedSignalID(id)
		s.Signals[revID] = Signal{ID: revID, At: 120}
		if HasApprovedRoundCapReset(s, "df", "A", capped, 120) || !HasApprovedRoundCapReset(s, "df", "A", capped, 119) {
			t.Errorf("wrong revocation boundary for %s", id)
		}
		delete(s.Signals, revID)
	}
	// Keep approvals valid on both sides of the cap timestamp so a bad SR
	// sequence or a backdated handoff independently fails the ordering check.
	capped.At = 115
	first := SpecReview{CaseID: "B", Project: "df", SpecPath: capped.SpecPath, Round: 1}
	for _, tc := range []struct {
		id   string
		at   int64
		want bool
	}{{"SR10", 115, true}, {"SR8", 120, false}, {"SR10", 114, false}, {"SR10", 150, false}} {
		first.ID, first.At = tc.id, tc.at
		s.SpecReviews = map[string]SpecReview{first.ID: first}
		if got := IsSupersededCappedCase(s, "df", "A", capped, "B", 3, 200); got != tc.want {
			t.Errorf("handoff via %s at %d = %v", tc.id, tc.at, got)
		}
	}
}

func panelFixture() (State, SpecReview) {
	s := State{Projects: map[string]Project{"df": {ID: "df"}}, Runs: map[string]Run{}}
	sr := SpecReview{
		ID: "SR1", CaseID: "case", Project: "df", Round: 1, SpecPath: "spec.md", At: 2,
		AuthorFamilies: []string{"google"}, ManifestSHA256: strings.Repeat("a", 64),
		RunID: "r1", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "pass",
		PanelSize: 2, Members: []SpecReviewMember{
			{RunID: "r1", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "pass"},
			{RunID: "r2", Provider: "pi", Family: "deepseek", Model: "deepseek-v4.1-flash", Status: "pass", Summary: "verified"},
		},
		Findings: []SpecFinding{{ID: "F1", Status: "fixed", RunIDs: []string{"r1", "r2"},
			FoundBy: []string{"openai/gpt-6.3-astra", "deepseek/deepseek-v4.1-flash"}}},
	}
	for _, m := range sr.Members {
		s.Runs[m.RunID] = Run{ID: m.RunID, Provider: m.Provider, Family: m.Family, Model: m.Model,
			Role: "spec_review", Status: "ok", Verdict: "PASS", End: sr.At, ManifestSHA256: sr.ManifestSHA256}
	}
	return s, sr
}

func TestPanelBookReplayAndIsolation(t *testing.T) {
	b, path := openTestBook(t)
	s, sr := panelFixture()
	legacy := SpecReview{ID: "SR1", Project: "df", CaseID: "legacy", Round: 1, SpecPath: "old.md",
		Status: "pass", RunID: "historical", Findings: []SpecFinding{{ID: "F0", Status: "fixed"}}, At: 1}
	raw, err := json.Marshal(State{Projects: s.Projects, SpecReviews: map[string]SpecReview{"SR1": legacy}})
	if err != nil || strings.Contains(string(raw), "Panel") || strings.Contains(string(raw), "Members") ||
		strings.Contains(string(raw), "FoundBy") || strings.Contains(string(raw), "RunIDs") {
		t.Fatal("legacy wire format changed", err, string(raw))
	}
	if err := appendRawEvent(t, b, "book.SpecReview", "SR1", "legacy", raw); err != nil {
		t.Fatal(err)
	}
	mutate := func(v SpecReview) {
		v.Members[0].Model = "other"
		v.Findings[0].FoundBy[0] = "other"
		v.Findings[0].RunIDs[0] = "other"
	}
	sr.ID = ""
	if err := b.Change(2, "review", func(x *Tx) error {
		for _, r := range s.Runs {
			x.Put(r)
		}
		got, err := x.RecordSpecReview(sr)
		if err != nil {
			return err
		}
		mutate(sr)
		mutate(got)
		mutate(x.SpecReviews[got.ID])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	for range 2 {
		view, err := reopened.View(0)
		if err != nil || view.SpecReviews["SR1"].RunID != "historical" {
			t.Fatalf("legacy replay: %v", err)
		}
		got := view.SpecReviews["SR2"]
		if got.PanelSize != 2 || got.Members[0].Model != "gpt-6.3-astra" ||
			got.Findings[0].FoundBy[0] != "openai/gpt-6.3-astra" || got.Findings[0].RunIDs[0] != "r1" {
			t.Fatalf("panel alias or replay failure: %+v", got)
		}
		mutate(got)
	}
}

func TestPanelProvenance(t *testing.T) {
	s, sr := panelFixture()
	sr.PanelSize, sr.Members = 1, sr.Members[:1]
	f := &sr.Findings[0]
	f.FoundBy, f.RunIDs = f.FoundBy[:1], f.RunIDs[:1]
	for _, degraded := range []bool{false, true} {
		sr.PanelDegraded = degraded
		if !validateSpecReviewWrite(s, sr, sr.At) || !validateSpecReview(s, sr) {
			t.Fatalf("single-member review rejected (degraded=%t)", degraded)
		}
	}
	sr.Status, sr.OpenFindings, f.Status = "block", 1, "open"
	sr.Members[0].Status, sr.Members[0].OpenFindings = "block", 1
	r := s.Runs["r1"]
	r.Verdict = "BLOCK"
	s.Runs[r.ID] = r
	if !validateSpecReview(s, sr) {
		t.Fatal("non-passing panel rejected")
	}

	for name, change := range map[string]func(*SpecReview, *Run){
		"negative size":        func(v *SpecReview, _ *Run) { v.PanelSize = -1 },
		"oversized":            func(v *SpecReview, _ *Run) { v.PanelSize = 3; v.Members = append(v.Members, v.Members[0]) },
		"empty members":        func(v *SpecReview, _ *Run) { v.Members = nil },
		"short panel":          func(v *SpecReview, _ *Run) { v.Members = v.Members[:1] },
		"legacy with members":  func(v *SpecReview, _ *Run) { v.PanelSize = 0 },
		"legacy degraded":      func(v *SpecReview, _ *Run) { v.PanelSize, v.Members, v.PanelDegraded = 0, nil, true },
		"full degraded":        func(v *SpecReview, _ *Run) { v.PanelDegraded = true },
		"primary run":          func(v *SpecReview, _ *Run) { v.RunID = "r2" },
		"primary provider":     func(v *SpecReview, _ *Run) { v.Provider = "other" },
		"primary family":       func(v *SpecReview, _ *Run) { v.Family = "other" },
		"primary model":        func(v *SpecReview, _ *Run) { v.Model = "other" },
		"author":               func(v *SpecReview, _ *Run) { v.AuthorFamilies = []string{"deepseek"} },
		"duplicate run":        func(v *SpecReview, _ *Run) { v.Members[1] = v.Members[0]; v.Findings = nil },
		"same family":          func(v *SpecReview, r *Run) { v.Members[1].Family, r.Family = v.Family, v.Family; v.Findings = nil },
		"bad summary":          func(v *SpecReview, _ *Run) { v.Members[1].Summary = "\x00" },
		"dirty member":         func(v *SpecReview, r *Run) { v.Members[1].Provider, r.Provider = " ", " " },
		"negative count":       func(v *SpecReview, _ *Run) { v.Status = "revise"; v.Members[1].OpenFindings = -1 },
		"invalid status":       func(v *SpecReview, r *Run) { v.Status, v.Members[1].Status, r.Verdict = "revise", "foo", "foo" },
		"nonunanimous pass":    func(v *SpecReview, r *Run) { v.Members[1].Status, r.Verdict = "revise", "REVISE" },
		"member open":          func(v *SpecReview, _ *Run) { v.Members[1].OpenFindings = 1 },
		"missing run":          func(v *SpecReview, _ *Run) { v.Members[1].RunID = "missing"; v.Findings = nil },
		"wrong run id":         func(_ *SpecReview, r *Run) { r.ID = "other" },
		"wrong role":           func(_ *SpecReview, r *Run) { r.Role = "critic" },
		"failed":               func(_ *SpecReview, r *Run) { r.Status = "failed" },
		"provider":             func(_ *SpecReview, r *Run) { r.Provider = "other" },
		"model":                func(_ *SpecReview, r *Run) { r.Model = "other" },
		"family":               func(_ *SpecReview, r *Run) { r.Family = "other" },
		"manifest":             func(_ *SpecReview, r *Run) { r.ManifestSHA256 = "" },
		"verdict":              func(_ *SpecReview, r *Run) { r.Verdict = "REVISE" },
		"no sources":           func(v *SpecReview, _ *Run) { v.Findings[0].RunIDs, v.Findings[0].FoundBy = nil, nil },
		"missing label":        func(v *SpecReview, _ *Run) { v.Findings[0].FoundBy = nil },
		"unknown source":       func(v *SpecReview, _ *Run) { v.Findings[0].RunIDs[0] = "fake" },
		"swapped labels":       func(v *SpecReview, _ *Run) { a := v.Findings[0].FoundBy; a[0], a[1] = a[1], a[0] },
		"duplicate sources":    func(v *SpecReview, _ *Run) { f := v.Findings[0]; f.FoundBy[1], f.RunIDs[1] = f.FoundBy[0], f.RunIDs[0] },
		"dirty legacy label":   func(v *SpecReview, _ *Run) { v.PanelSize, v.Members = 0, nil; v.Findings[0].FoundBy[0] = " " },
		"duplicate legacy run": func(v *SpecReview, _ *Run) { v.PanelSize, v.Members = 0, nil; v.Findings[0].RunIDs[1] = "r1" },
	} {
		t.Run(name, func(t *testing.T) {
			s, candidate := panelFixture()
			r := s.Runs["r2"]
			change(&candidate, &r)
			s.Runs["r2"] = r
			if validateSpecReviewWrite(s, candidate, candidate.At) || validateSpecReview(s, candidate) {
				t.Fatal("accepted invalid panel")
			}
		})
	}
}

func TestDeepCloneAndZeroAliasing(t *testing.T) {
	b, _ := openTestBook(t)
	if err := b.Change(1, "init", func(x *Tx) error {
		x.Put(Project{ID: "df", Name: "Darkfactory"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Test Tx.Put slice aliasing: caller mutates input slices AND mutates x.State slices after Put.
	allowed := []string{"v3/internal/book/book.go"}
	deps := []string{"T0"}
	runs := []string{"run-1"}
	families := []string{"anthropic"}
	findings := []SpecFinding{{ID: "F1", Status: "fixed"}}

	var returnedSR SpecReview
	if err := b.Change(2, "put_alias", func(x *Tx) error {
		task := Task{
			ID:           "T1",
			Project:      "df",
			Status:       "queued",
			Deps:         deps,
			AllowedPaths: allowed,
		}
		lease := Lease{ID: "L1", Project: "df", Runs: runs}
		x.Put(task)
		x.Put(lease)

		var err error
		returnedSR, err = x.RecordSpecReview(SpecReview{
			Project:        "df",
			Round:          1,
			SpecPath:       "docs/specs/a.md",
			Status:         "pass",
			AuthorFamilies: families,
			Findings:       findings,
		})
		if err != nil {
			return err
		}

		// Mutate caller slices.
		allowed[0] = "MUTATED_CALLER"
		deps[0] = "MUTATED_CALLER"
		runs[0] = "MUTATED_CALLER"
		families[0] = "MUTATED_CALLER"
		findings[0].Status = "open"

		// Mutate x.State slices directly (must not affect x.patch!).
		x.State.Tasks["T1"].AllowedPaths[0] = "MUTATED_STATE"
		x.State.Tasks["T1"].Deps[0] = "MUTATED_STATE"
		x.State.Leases["L1"].Runs[0] = "MUTATED_STATE"
		x.State.SpecReviews["SR1"].AuthorFamilies[0] = "MUTATED_STATE"
		x.State.SpecReviews["SR1"].Findings[0].Status = "open"

		// Mutate RecordSpecReview return value slices.
		returnedSR.AuthorFamilies[0] = "MUTATED_RETURN"
		returnedSR.Findings[0].Status = "still_open"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if s.Tasks["T1"].AllowedPaths[0] != "v3/internal/book/book.go" || s.Tasks["T1"].Deps[0] != "T0" {
		t.Fatalf("Task slices aliased: %+v", s.Tasks["T1"])
	}
	if s.Leases["L1"].Runs[0] != "run-1" {
		t.Fatalf("Lease.Runs aliased: %+v", s.Leases["L1"])
	}
	if s.SpecReviews["SR1"].AuthorFamilies[0] != "anthropic" || s.SpecReviews["SR1"].Findings[0].Status != "fixed" {
		t.Fatalf("SpecReview slices aliased: %+v", s.SpecReviews["SR1"])
	}

	// Mutating View(0) result must not affect subsequent View(0).
	s.Tasks["T1"].AllowedPaths[0] = "MUTATED_VIEW"
	s.Leases["L1"].Runs[0] = "MUTATED_VIEW"
	s.SpecReviews["SR1"].AuthorFamilies[0] = "MUTATED_VIEW"
	s.SpecReviews["SR1"].Findings[0].Status = "open"

	s2, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	if s2.Tasks["T1"].AllowedPaths[0] != "v3/internal/book/book.go" ||
		s2.Leases["L1"].Runs[0] != "run-1" ||
		s2.SpecReviews["SR1"].AuthorFamilies[0] != "anthropic" ||
		s2.SpecReviews["SR1"].Findings[0].Status != "fixed" {
		t.Fatalf("View(0) aliased b.live")
	}
}

func TestExtendedFieldsOmitemptyAndRoundTrip(t *testing.T) {
	// Zero new fields must be omitted in JSON for backward compatibility.
	rawTask, err := json.Marshal(Task{ID: "T1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"SpecPath", "PlanPath", "SpecReviewID", "AllowedPaths", "Stage3Required"} {
		if strings.Contains(string(rawTask), key) {
			t.Errorf("zero Task should omit %s: %s", key, rawTask)
		}
	}
	rawProof, err := json.Marshal(Proof{ID: "P1"})
	if err != nil || strings.Contains(string(rawProof), "Simplif") || strings.Contains(string(rawTask), "Simplif") {
		t.Fatalf("zero Simplify fields not omitted: task=%s proof=%s err=%v", rawTask, rawProof, err)
	}
	rawRun, err := json.Marshal(Run{ID: "R1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"AttemptID", "ArbiterTargetRunID", "ManifestSHA256", "TokensKnown", "CostKnown"} {
		if strings.Contains(string(rawRun), key) {
			t.Errorf("zero Run should omit %s: %s", key, rawRun)
		}
	}

	b, path := openTestBook(t)
	if err := b.Change(1, "ext", func(x *Tx) error {
		x.Put(Task{
			ID:               "T1",
			SpecPath:         "docs/specs/a.md",
			PlanPath:         "docs/plans/a.json",
			SpecReviewID:     "SR1",
			ReviewMode:       "dual",
			DoD:              "tests pass",
			UrgentDecisionID: "D1",
			BaseAfterDeps:    "abc123",
			Simplify:         true, SimplificationAttempted: true, SimplifyApplyStarted: true,
			Simplification: "done", SimplifyReason: "verified", SimplifiedFromSHA: "before",
			SimplifyDiffSHA256: "diff", SimplifyHunkSummary: "hunks",
			SimplifyFinderRunID: "finder", SimplifyApplyRunID: "apply", SimplifyCheckRunID: "check",
			RequireSpecReview: true,
			SecurityAudit:     true,
			FastTrack:         true,
			UrgentIncident:    true,
			Stage3Required:    true,
			AllowedPaths:      []string{"v3/internal/book/book.go"},
		})
		x.Put(Run{
			ID:                 "RUN1",
			AttemptID:          "att-1",
			ArbiterTargetRunID: "RUN0",
			ManifestSHA256:     "deadbeef",
			TokensKnown:        true,
			CostKnown:          true,
		})
		x.Put(Lease{ID: "L1", Runs: []string{"RUN1", "RUN2"}})
		x.Put(Proof{
			ID:                 "P1",
			AttemptID:          "att-1",
			L2Spec:             "RUN2",
			SpecArbiter:        "RUN3",
			ManifestSHA256:     "deadbeef",
			FastTrack:          true,
			SharedCriticFamily: true,
			SimplifiedFrom:     "before", SimplifyFinder: "finder", SimplifyApply: "apply",
			SimplifyL1: "l1", SimplifyCheck: "check", SimplifyDiffSHA256: "diff",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	b2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	s, err := b2.View(0)
	if err != nil {
		t.Fatal(err)
	}
	task, proof := s.Tasks["T1"], s.Proofs["P1"]
	if !task.Simplify || !task.SimplificationAttempted || !task.SimplifyApplyStarted || task.Simplification != "done" ||
		task.SimplifyReason != "verified" || task.SimplifyHunkSummary != "hunks" || proof.SimplifyL1 != "l1" ||
		task.SimplifiedFromSHA != "before" || proof.SimplifiedFrom != task.SimplifiedFromSHA ||
		task.SimplifyDiffSHA256 != "diff" || proof.SimplifyDiffSHA256 != task.SimplifyDiffSHA256 ||
		task.SimplifyFinderRunID != "finder" || proof.SimplifyFinder != task.SimplifyFinderRunID ||
		task.SimplifyApplyRunID != "apply" || proof.SimplifyApply != task.SimplifyApplyRunID ||
		task.SimplifyCheckRunID != "check" || proof.SimplifyCheck != task.SimplifyCheckRunID {
		t.Fatalf("Simplify fields did not round-trip: task=%+v proof=%+v", task, proof)
	}
	if !s.Tasks["T1"].Stage3Required || !s.Runs["RUN1"].TokensKnown || !s.Runs["RUN1"].CostKnown ||
		len(s.Leases["L1"].Runs) != 2 || !s.Proofs["P1"].SharedCriticFamily || s.Proofs["P1"].L2Spec != "RUN2" {
		t.Fatalf("extended fields did not round-trip cleanly: task=%+v run=%+v lease=%+v proof=%+v",
			s.Tasks["T1"], s.Runs["RUN1"], s.Leases["L1"], s.Proofs["P1"])
	}
}

func TestReplaySafetyAlternateCaseAndNullMaps(t *testing.T) {
	setupBase := func(t *testing.T) *Book {
		t.Helper()
		b, _ := openTestBook(t)
		if err := b.Change(10, "setup", func(x *Tx) error {
			x.Put(Project{ID: "df", Name: "Darkfactory"})
			d, err := x.RecordOwnerDecision(Decision{
				Project:    "df",
				Kind:       "spec_finding",
				CaseID:     "c1",
				Ref:        "F1",
				Outcome:    "approved",
				Reason:     "ok",
				AuthSource: "cli_owner_key",
			})
			if err != nil {
				return err
			}
			if err := x.RevokeOwnerDecision(d.ID, "revoked once"); err != nil {
				return err
			}
			if _, err := x.RecordSpecReview(SpecReview{
				Project:  "df",
				Round:    1,
				SpecPath: "docs/specs/s.md",
				Status:   "revise",
				Findings: []SpecFinding{{ID: "F1", Status: "open"}},
			}); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return b
	}

	badPayloads := []struct {
		name    string
		payload string
	}{
		{
			name:    "alt_case_decisions_overwrite",
			payload: `{"decisions":{"D1":{"ID":"D1","Reason":"overwritten","Actor":"owner"}}}`,
		},
		{
			name:    "alt_case_signals_overwrite_revoked",
			payload: `{"signals":{"decision_revoked:D1":{"ID":"decision_revoked:D1","Kind":"decision_revoked","Ref":"overwritten"}}}`,
		},
		{
			name:    "alt_case_signals_forged_consumed",
			payload: `{"signals":{"decision_consumed:D999":{"ID":"decision_consumed:D999","Kind":"decision_consumed","Ref":"plan-x"}}}`,
		},
		{
			name:    "alt_case_specReviews_overwrite",
			payload: `{"specReviews":{"SR1":{"ID":"SR1","CaseID":"c2","Project":"df","Round":1,"SpecPath":"docs/specs/s.md","Status":"pass"}}}`,
		},
		{
			name:    "alt_case_specReviews_anti_reset_bypass",
			payload: `{"specReviews":{"SR2":{"ID":"SR2","CaseID":"bypass-case","Project":"df","Round":1,"SpecPath":"docs/specs/s.md","Status":"pass"}}}`,
		},
		{
			name:    "explicit_null_Signals",
			payload: `{"Signals":null}`,
		},
		{
			name:    "explicit_null_lowercase_signals",
			payload: `{"signals":null}`,
		},
		{
			name:    "explicit_null_Decisions",
			payload: `{"Decisions":null}`,
		},
		{
			name:    "explicit_null_SpecReviews",
			payload: `{"SpecReviews":null}`,
		},
		{
			name:    "explicit_null_Tasks",
			payload: `{"Tasks":null}`,
		},
	}

	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			b := setupBase(t)
			if err := appendRawEvent(t, b, "book.State", "tamper", "tamper", []byte(tc.payload)); err == nil {
				t.Fatal("full replay accepted invalid payload")
			}
			if _, err := b.View(0); err == nil {
				t.Fatalf("expected replay to reject %s (%s)", tc.name, tc.payload)
			}
		})
	}

	// Verify alternate-case "tasks" still records transition in s.Changes (no bytes.Contains gating).
	b := setupBase(t)
	if err := appendRawEvent(t, b, "book.Task", "T1", "task", []byte(`{"tasks":{"T1":{"ID":"T1","Status":"queued"}}}`)); err != nil {
		t.Fatal(err)
	}
	s, err := b.View(0)
	if err != nil {
		t.Fatalf("valid alt-case tasks payload should replay: %v", err)
	}
	if len(s.Changes) != 1 || s.Changes[0].ID != "T1" || s.Changes[0].Status != "queued" {
		t.Fatalf("expected transition for alt-case tasks, got %+v", s.Changes)
	}
}

func TestChangeValidatesReplayOrderBeforeCommit(t *testing.T) {
	b, _ := openTestBook(t)

	// Regression: in one Change, put project df, then SR2 (case a, round 1, pass),
	// then SR1 (case b, round 1, revise) for df/spec.md. Insertion order passes Tx.Put,
	// but numeric replay order opens case b (SR1) before case a (SR2) and must fail
	// BEFORE committing so View(0) and subsequent writes remain healthy.
	err := b.Change(100, "out_of_order_sr", func(x *Tx) error {
		x.Put(Project{ID: "df", Name: "Darkfactory"})
		x.Put(SpecReview{
			ID:       "SR2",
			At:       x.At,
			CaseID:   "case-a",
			Project:  "df",
			Round:    1,
			SpecPath: "spec.md",
			Status:   "pass",
		})
		x.Put(SpecReview{
			ID:           "SR1",
			At:           x.At,
			CaseID:       "case-b",
			Project:      "df",
			Round:        1,
			SpecPath:     "spec.md",
			Status:       "revise",
			Findings:     []SpecFinding{{ID: "F1", Status: "open"}},
			OpenFindings: 1,
		})
		return nil
	})
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for out-of-order SR2/SR1 in single Change, got %v", err)
	}

	// View(0) must still succeed and book must remain empty.
	s, err := b.View(0)
	if err != nil {
		t.Fatalf("View(0) after rejected Change must succeed, got %v", err)
	}
	if len(s.Projects) != 0 || len(s.SpecReviews) != 0 {
		t.Fatalf("rejected Change leaked state: projects=%d specReviews=%d", len(s.Projects), len(s.SpecReviews))
	}

	// Out-of-order continuation (SR2 round 1, then SR1 round 2 referencing SR2) must also be rejected.
	err = b.Change(101, "out_of_order_chain", func(x *Tx) error {
		x.Put(Project{ID: "df", Name: "Darkfactory"})
		x.Put(SpecReview{
			ID:           "SR2",
			At:           x.At,
			CaseID:       "case-a",
			Project:      "df",
			Round:        1,
			SpecPath:     "spec.md",
			Status:       "revise",
			Findings:     []SpecFinding{{ID: "F1", Status: "open"}},
			OpenFindings: 1,
		})
		x.Put(SpecReview{
			ID:         "SR1",
			At:         x.At,
			CaseID:     "case-a",
			PreviousID: "SR2",
			Project:    "df",
			Round:      2,
			SpecPath:   "spec.md",
			Status:     "pass",
		})
		return nil
	})
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for out-of-order SR2->SR1 continuation, got %v", err)
	}

	// Direct mutation of x.State without x.Put must not allow committing an unreplayable patch.
	err = b.Change(102, "unpersisted_state", func(x *Tx) error {
		if x.State.Projects == nil {
			x.State.Projects = map[string]Project{}
		}
		x.State.Projects["ghost"] = Project{ID: "ghost", Name: "Ghost"}
		x.Put(SpecReview{
			ID:       "SR1",
			At:       x.At,
			CaseID:   "case-g",
			Project:  "ghost",
			Round:    1,
			SpecPath: "spec.md",
			Status:   "pass",
		})
		return nil
	})
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for SpecReview referencing unpersisted x.State project, got %v", err)
	}

	// Subsequent valid Change and View(0) must succeed cleanly.
	if err := b.Change(103, "valid_after_reject", func(x *Tx) error {
		x.Put(Project{ID: "df", Name: "Darkfactory"})
		_, err := x.RecordSpecReview(SpecReview{
			CaseID:   "case-ok",
			Project:  "df",
			Round:    1,
			SpecPath: "spec.md",
			Status:   "pass",
		})
		return err
	}); err != nil {
		t.Fatalf("valid Change after rejected Changes failed: %v", err)
	}
	s, err = b.View(0)
	if err != nil {
		t.Fatalf("View(0) after valid Change failed: %v", err)
	}
	if s.SpecReviews["SR1"].CaseID != "case-ok" || s.SpecReviews["SR1"].Status != "pass" {
		t.Fatalf("unexpected SR1 after valid Change: %+v", s.SpecReviews["SR1"])
	}
}
