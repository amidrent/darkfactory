package book

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestProfilesDeclarativeAndFailClosed(t *testing.T) {
	if !slices.Equal(AllProfiles(), []string{"quick", "feature", "hardened", "research"}) {
		t.Fatalf("unexpected profiles: %v", AllProfiles())
	}
	if EffectiveProfile("") != ProfileFeature {
		t.Fatalf("legacy empty profile must default to feature, got %q", EffectiveProfile(""))
	}
	if p, err := NormalizeProfile(""); err != nil || p != ProfileFeature {
		t.Fatalf("NormalizeProfile('') = (%q, %v)", p, err)
	}
	for _, bad := range []string{"fast", "FEATURE", "quick ", "admin", "default"} {
		if ValidProfile(bad) || EffectiveProfile(bad) != "" {
			t.Errorf("accepted invalid profile %q", bad)
		}
		if _, err := NormalizeProfile(bad); err != ErrDenied {
			t.Errorf("NormalizeProfile(%q) err=%v, want ErrDenied", bad, err)
		}
		if _, ok := LookupProfile(bad); ok {
			t.Errorf("LookupProfile(%q) succeeded", bad)
		}
	}

	quick, ok := LookupProfile(ProfileQuick)
	if !ok || !quick.SkipPlan || !quick.L2OptionalForTrivial || quick.MaxRework != 1 {
		t.Fatalf("bad quick spec: %+v", quick)
	}
	feat, ok := LookupProfile(ProfileFeature)
	if !ok || feat.SkipPlan || feat.L2OptionalForTrivial || feat.MaxRework != 4 || feat.CriticEffort != "high" || feat.PreferredCritic != "codex/gpt-6.3-astra" {
		t.Fatalf("bad feature spec: %+v", feat)
	}
	hard, ok := LookupProfile(ProfileHardened)
	if !ok || !hard.RequireOwnerConfirmBeforeRelease || !hard.StrictScope || hard.MaxRework != 3 || hard.CriticEffort != "high" || hard.WorkerEffort != "persistent" {
		t.Fatalf("bad hardened spec: %+v", hard)
	}
	res, ok := LookupProfile(ProfileResearch)
	if !ok || !res.RequireDeliverables || res.WorkerEffort != "persistent" || res.MaxWaves <= feat.MaxWaves || res.WallBudgetSeconds <= feat.WallBudgetSeconds {
		t.Fatalf("bad research spec: %+v", res)
	}
}

func TestDefaultSimplify(t *testing.T) {
	for profile, want := range map[string]bool{
		ProfileFeature: true, ProfileHardened: true, ProfileQuick: false, ProfileResearch: false,
		"": false, "unknown": false,
	} {
		if got := DefaultSimplify(profile); got != want {
			t.Errorf("DefaultSimplify(%q) = %v, want %v", profile, got, want)
		}
	}
}

func TestReworkLimitOwnerChoices(t *testing.T) {
	const text = "REWORK_LIMIT · Исчерпаны возвраты. Дать ещё 2 попытки или остановить задачу?"
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		kind, text string
		choice     int
		wantStatus string
	}{
		{"decision", text, 0, "rework"},
		{"decision", text, 1, "stopped"},
		{"red_stop", text, 0, "failed"},
		{"decision", "Other decision: " + text, 0, "failed"},
	} {
		x := &Tx{At: 1000}
		task := Task{ID: "T01", Project: "demo", SHA: sha, Status: "checking", Max: 4, Rework: 4, Feedback: "P1 failing test", ResumeCheckSHA: sha}
		x.Put(task)
		if err := x.Ask(task, tc.kind, tc.text, true); err != nil {
			t.Fatal(err)
		}
		q := x.Questions["Q1"]
		if q.Auto != nil || q.Reversible || x.Answer(q.ID, sha, 0, "default", true) != ErrDenied {
			t.Fatalf("rework requires an explicit owner decision: %+v", q)
		}
		if tc.kind == "decision" && tc.text == text && !slices.Equal(q.Options, []Option{{"Дать ещё 2 попытки", true}, {"Остановить задачу", false}}) {
			t.Fatalf("unexpected options: %+v", q.Options)
		}
		if err := x.Answer(q.ID, sha, tc.choice, "owner choice", false); err != nil {
			t.Fatal(err)
		}
		got := x.Tasks[task.ID]
		if got.Status != tc.wantStatus || got.Feedback != task.Feedback {
			t.Fatalf("%+v: unexpected task: %+v", tc, got)
		}
		if tc.wantStatus == "rework" {
			if got.Max != 6 || got.Rework != 5 || got.ResumeCheckSHA != "" {
				t.Fatalf("invalid rework grant: %+v", got)
			}
		} else if got.Max != 4 || got.Rework != 4 {
			t.Fatalf("unexpected rework grant: %+v", got)
		}
	}
}

func TestProfileMigrationAndReleaseConfirm(t *testing.T) {
	b, err := Open(filepath.Join(t.TempDir(), "priv", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	sha := strings.Repeat("a", 40)
	err = b.Change(1000, "seed", func(x *Tx) error {
		x.Put(Project{ID: "demo", Name: "Demo", Rank: 1, Slots: 1, Push: true})
		// Legacy request without Profile field.
		rLegacy, err := x.Intake("demo", "Legacy request", "Tests pass", "", 3)
		if err != nil || rLegacy.Profile != "" || EffectiveProfile(rLegacy.Profile) != ProfileFeature {
			t.Fatalf("legacy intake mismatch: %+v err=%v", rLegacy, err)
		}
		// Invalid profile fails closed.
		if _, err := x.IntakeWithProfile("demo", "Bad", "Outcome", "", "turbo", 3); err != ErrDenied {
			t.Fatalf("invalid profile err=%v, want ErrDenied", err)
		}
		// Valid explicit profile persists.
		rHard, err := x.IntakeWithProfile("demo", "Hardened change", "Verified", "", ProfileHardened, 2)
		if err != nil || rHard.Profile != ProfileHardened {
			t.Fatalf("hardened intake mismatch: %+v err=%v", rHard, err)
		}
		x.Put(Task{ID: "T01", Project: "demo", Request: rHard.ID, Profile: ProfileHardened, Role: "release", Status: "running", SHA: sha})
		return x.Ask(x.Tasks["T01"], "release_confirm", "HARDENED_RELEASE · confirm push", false)
	})
	if err != nil {
		t.Fatal(err)
	}

	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	q := s.Questions["Q1"]
	if q.Kind != "release_confirm" || q.Reversible || q.Auto != nil || len(q.Options) != 2 {
		t.Fatalf("unexpected release_confirm question: %+v", q)
	}
	// Wrong SHA fails closed; auto-accept fails closed.
	if err := b.Change(2000, "bad_sha", func(x *Tx) error {
		return x.Answer("Q1", strings.Repeat("b", 40), 0, "ok", false)
	}); err != ErrDenied {
		t.Fatalf("wrong sha accepted: %v", err)
	}
	if err := b.Change(2001, "auto", func(x *Tx) error {
		return x.Answer("Q1", sha, 0, "auto", true)
	}); err != ErrDenied {
		t.Fatalf("auto-accept allowed on release_confirm: %v", err)
	}
	// Owner confirmation requeues task cleanly.
	if err := b.Change(2002, "confirm", func(x *Tx) error {
		return x.Answer("Q1", sha, 0, "Owner approved push and deploy", false)
	}); err != nil {
		t.Fatal(err)
	}
	s, _ = b.View(0)
	if s.Tasks["T01"].Status != "queued" || s.Questions["Q1"].Status != "answered" {
		t.Fatalf("unexpected state after confirm: task=%+v q=%+v", s.Tasks["T01"], s.Questions["Q1"])
	}
}

func TestResolveProfileAndProjectDefaults(t *testing.T) {
	if got, err := ResolveProfile("", ""); err != nil || got != ProfileFeature {
		t.Fatalf("ResolveProfile('', '') = (%q, %v), want feature", got, err)
	}
	if got, err := ResolveProfile("", ProfileHardened); err != nil || got != ProfileHardened {
		t.Fatalf("ResolveProfile('', hardened) = (%q, %v), want hardened", got, err)
	}
	if got, err := ResolveProfile(ProfileQuick, ProfileHardened); err != nil || got != ProfileQuick {
		t.Fatalf("ResolveProfile(quick, hardened) = (%q, %v), want quick", got, err)
	}
	if _, err := ResolveProfile("bogus", ProfileHardened); err != ErrDenied {
		t.Fatalf("ResolveProfile(bogus, hardened) err=%v, want ErrDenied", err)
	}
	if _, err := ResolveProfile("", "bogus"); err != ErrDenied {
		t.Fatalf("ResolveProfile('', bogus) err=%v, want ErrDenied", err)
	}

	b, err := Open(filepath.Join(t.TempDir(), "priv", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Change(1000, "seed", func(x *Tx) error {
		x.Put(Project{ID: "hilbert-agent", Name: "Hilbert", DefaultProfile: ProfileHardened, Rank: 1, Slots: 2})
		x.Put(Project{ID: "legacy", Name: "Legacy", Rank: 2, Slots: 1})
		r1, err := x.Intake("hilbert-agent", "Harden auth", "Tests pass", "", 2)
		if err != nil || r1.Profile != ProfileHardened {
			t.Fatalf("project default intake got %+v err=%v", r1, err)
		}
		r2, err := x.Intake("legacy", "Legacy task", "Tests pass", "", 3)
		if err != nil || r2.Profile != "" || EffectiveProfile(r2.Profile) != ProfileFeature {
			t.Fatalf("legacy project intake got %+v err=%v", r2, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
