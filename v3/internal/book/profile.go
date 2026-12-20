package book

const (
	// ProfileQuick is a fast single-pass profile (gemini-4-neon medium/high + L1,
	// optional L2 skipped only for trivial docs/config fixes on non-published runs).
	ProfileQuick = "quick"
	// ProfileFeature is the default profile: Plan -> Implement (interactive agy -i
	// + persist_arm, gemini-4-neon high/xhigh) -> Rootless L1 -> Blind Cross-Family
	// L2 (gpt-6.3-astra high, max 4 repair rounds) -> Release Gate.
	ProfileFeature = "feature"
	// ProfileHardened is the high-assurance profile: Plan -> Implement (xhigh) ->
	// Rootless L1 + Security/PII Gate -> Strict Blind Cross-Family L2 (max 3 repair
	// rounds) -> Mandatory Owner Confirmation before Push/Deploy.
	ProfileHardened = "hardened"
	// ProfileResearch is the long-horizon exploration profile (xhigh, higher
	// wave/wall budget, artifact/report deliverables + reproducibility check +
	// blind methodology audit).
	ProfileResearch = "research"
)

// ProfileSpec declaratively describes execution, review, rework, wave budget,
// and release gates for one df3 execution profile.
type ProfileSpec struct {
	Name                             string
	SkipPlan                         bool
	L2OptionalForTrivial             bool
	RequireOwnerConfirmBeforeRelease bool
	StrictScope                      bool
	StrictSecurityGate               bool
	RequireDeliverables              bool
	PreferredWorker                  string
	PreferredCritic                  string
	WorkerEffort                     string
	CriticEffort                     string
	MaxRework                        int
	AgyMode                          string
	WaveTimeoutSeconds               int
	MaxWaves                         int
	WallBudgetSeconds                int
	MaxContinuations                 int
}

var profileRegistry = map[string]ProfileSpec{
	ProfileQuick: {
		Name:                 ProfileQuick,
		SkipPlan:             true,
		L2OptionalForTrivial: true,
		StrictSecurityGate:   true,
		PreferredWorker:      "agy/gemini-4-neon",
		PreferredCritic:      "codex/gpt-6.3-astra",
		WorkerEffort:         "medium",
		CriticEffort:         "medium",
		MaxRework:            1,
		AgyMode:              "interactive_persist",
		WaveTimeoutSeconds:   1800,
		MaxWaves:             4,
		WallBudgetSeconds:    3600,
		MaxContinuations:     4,
	},
	ProfileFeature: {
		Name:               ProfileFeature,
		StrictSecurityGate: true,
		PreferredWorker:    "agy/gemini-4-neon",
		PreferredCritic:    "codex/gpt-6.3-astra",
		WorkerEffort:       "high",
		CriticEffort:       "high",
		MaxRework:          4,
		AgyMode:            "interactive_persist",
		WaveTimeoutSeconds: 3600,
		MaxWaves:           10,
		WallBudgetSeconds:  14400,
		MaxContinuations:   5,
	},
	ProfileHardened: {
		Name:                             ProfileHardened,
		RequireOwnerConfirmBeforeRelease: true,
		StrictScope:                      true,
		StrictSecurityGate:               true,
		PreferredWorker:                  "agy/gemini-4-neon",
		PreferredCritic:                  "codex/gpt-6.3-astra",
		WorkerEffort:                     "persistent",
		CriticEffort:                     "high",
		MaxRework:                        3,
		AgyMode:                          "interactive_persist",
		WaveTimeoutSeconds:               3600,
		MaxWaves:                         12,
		WallBudgetSeconds:                18000,
		MaxContinuations:                 6,
	},
	ProfileResearch: {
		Name:                ProfileResearch,
		StrictSecurityGate:  true,
		RequireDeliverables: true,
		PreferredWorker:     "agy/gemini-4-neon",
		PreferredCritic:     "codex/gpt-6.3-astra",
		WorkerEffort:        "persistent",
		CriticEffort:        "high",
		MaxRework:           3,
		AgyMode:             "interactive_persist",
		WaveTimeoutSeconds:  3600,
		MaxWaves:            16,
		WallBudgetSeconds:   28800,
		MaxContinuations:    8,
	},
}

// AllProfiles returns the ordered list of supported execution profiles.
func AllProfiles() []string {
	return []string{ProfileQuick, ProfileFeature, ProfileHardened, ProfileResearch}
}

// DefaultSimplify is the non-FastTrack default for a resolved profile.
func DefaultSimplify(profile string) bool {
	return profile == ProfileFeature || profile == ProfileHardened
}

// ValidProfile reports whether name is an exact supported profile ID.
func ValidProfile(name string) bool {
	_, ok := profileRegistry[name]
	return ok
}

// EffectiveProfile maps empty (legacy Book records) to ProfileFeature and
// rejects unknown profile names by returning empty string.
func EffectiveProfile(name string) string {
	if name == "" {
		return ProfileFeature
	}
	if ValidProfile(name) {
		return name
	}
	return ""
}

// NormalizeProfile defaults empty input to ProfileFeature and fails closed
// with ErrDenied on any unknown profile name.
func NormalizeProfile(name string) (string, error) {
	if name == "" {
		return ProfileFeature, nil
	}
	if !ValidProfile(name) {
		return "", ErrDenied
	}
	return name, nil
}

// ResolveProfile resolves an intake profile against an optional per-project
// DefaultProfile, falling back to ProfileFeature only when both are empty.
// Any unknown requested or project-default profile fails closed with ErrDenied.
func ResolveProfile(requested, projectDefault string) (string, error) {
	if requested != "" {
		if !ValidProfile(requested) {
			return "", ErrDenied
		}
		return requested, nil
	}
	if projectDefault != "" {
		if !ValidProfile(projectDefault) {
			return "", ErrDenied
		}
		return projectDefault, nil
	}
	return ProfileFeature, nil
}

// LookupProfile returns the declarative specification for name (with empty
// mapping to ProfileFeature for backward compatibility with existing Books).
func LookupProfile(name string) (ProfileSpec, bool) {
	eff := EffectiveProfile(name)
	if eff == "" {
		return ProfileSpec{}, false
	}
	spec, ok := profileRegistry[eff]
	return spec, ok
}

// ReviewRow identifies one of the 6 mutually exclusive Stage 5 review matrix
// rows defined in docs/specs/wave1-df-sdlc-catalog.md (§2.4, R3-10).
type ReviewRow int

const (
	// ReviewRowPreCutover is row 1: legacy pre-cutover (!t.Stage3Required).
	ReviewRowPreCutover ReviewRow = 1
	// ReviewRowFastTrack is row 2: post-cutover FastTrack (SpecPath == "",
	// profile != hardened, review_mode != dual).
	ReviewRowFastTrack ReviewRow = 2
	// ReviewRowIntermediateCodeOnly is row 3: post-cutover non-FastTrack
	// intermediate worker (profile != hardened, review_mode in {"", "code_only"}).
	ReviewRowIntermediateCodeOnly ReviewRow = 3
	// ReviewRowIntermediateDual is row 4: post-cutover non-FastTrack
	// intermediate worker (profile != hardened, review_mode == "dual").
	ReviewRowIntermediateDual ReviewRow = 4
	// ReviewRowSingleOrFinal is row 5: post-cutover non-FastTrack single-task
	// OR final release/recovery (profile != hardened).
	ReviewRowSingleOrFinal ReviewRow = 5
	// ReviewRowHardened is row 6: post-cutover profile == "hardened"
	// (any non-FastTrack role; hardened + FastTrack is rejected).
	ReviewRowHardened ReviewRow = 6
)

// String returns a stable human-readable identifier for the review matrix row.
func (r ReviewRow) String() string {
	switch r {
	case ReviewRowPreCutover:
		return "pre_cutover"
	case ReviewRowFastTrack:
		return "fast_track"
	case ReviewRowIntermediateCodeOnly:
		return "intermediate_code_only"
	case ReviewRowIntermediateDual:
		return "intermediate_dual"
	case ReviewRowSingleOrFinal:
		return "single_or_final"
	case ReviewRowHardened:
		return "hardened"
	default:
		return "unknown"
	}
}

// ReviewPolicy describes the resolved Stage 5 review obligations for a Task
// under the 6-row mutually exclusive review matrix (spec §2.4, R3-10).
type ReviewPolicy struct {
	Row               ReviewRow
	RequireCritic     bool // 5B (critic) required
	RequireSpecCritic bool // 5A (spec_critic) required in parallel with 5B
	AllowL2Skipped    bool // whether legacy L2Skipped is allowed (pre-cutover quick rule only)
}

// ResolveReviewPolicy classifies t into exactly one of the 6 mutually exclusive
// Stage 5 review matrix rows and returns its 5B, 5A, and L2Skipped obligations.
func ResolveReviewPolicy(t Task) ReviewPolicy {
	// Row 1: Legacy pre-cutover (!t.Stage3Required).
	if !t.Stage3Required {
		spec, ok := LookupProfile(t.Profile)
		return ReviewPolicy{
			Row:               ReviewRowPreCutover,
			RequireCritic:     true,
			RequireSpecCritic: t.RequireSpecReview,
			AllowL2Skipped:    ok && spec.L2OptionalForTrivial,
		}
	}

	// Row 6: Post-cutover profile == "hardened" (any non-FastTrack role;
	// hardened + FastTrack is rejected at enqueue and fails closed here).
	if EffectiveProfile(t.Profile) == ProfileHardened {
		return ReviewPolicy{
			Row:               ReviewRowHardened,
			RequireCritic:     true,
			RequireSpecCritic: true,
			AllowL2Skipped:    false,
		}
	}

	// Row 2: Post-cutover FastTrack (SpecPath == "", profile != hardened,
	// review_mode != dual).
	if t.FastTrack {
		return ReviewPolicy{
			Row:               ReviewRowFastTrack,
			RequireCritic:     true,
			RequireSpecCritic: false,
			AllowL2Skipped:    false,
		}
	}

	// Row 5: Post-cutover non-FastTrack single-task OR final release/recovery
	// (profile != hardened).
	if t.Role == "release" || t.Role == "recovery" || t.Release == "unverified" {
		return ReviewPolicy{
			Row:               ReviewRowSingleOrFinal,
			RequireCritic:     true,
			RequireSpecCritic: true,
			AllowL2Skipped:    false,
		}
	}

	// Row 4: Post-cutover non-FastTrack intermediate worker with explicit
	// review_mode == "dual" (profile != hardened).
	if t.ReviewMode == "dual" {
		return ReviewPolicy{
			Row:               ReviewRowIntermediateDual,
			RequireCritic:     true,
			RequireSpecCritic: true,
			AllowL2Skipped:    false,
		}
	}

	// Row 5 fallback: an intermediate-shaped non-FastTrack task carrying
	// immutable RequireSpecReview == true (e.g. single-task worker without
	// Release == "unverified" set in synthetic/legacy state).
	if t.RequireSpecReview {
		return ReviewPolicy{
			Row:               ReviewRowSingleOrFinal,
			RequireCritic:     true,
			RequireSpecCritic: true,
			AllowL2Skipped:    false,
		}
	}

	// Row 3: Post-cutover non-FastTrack intermediate worker (profile != hardened,
	// review_mode in {"", "code_only"}).
	return ReviewPolicy{
		Row:               ReviewRowIntermediateCodeOnly,
		RequireCritic:     true,
		RequireSpecCritic: false,
		AllowL2Skipped:    false,
	}
}

// ComputeRequireSpecReview computes the immutable Task.RequireSpecReview flag
// at enqueue time according to the 6-row Stage 5 review matrix.
func ComputeRequireSpecReview(profile, role, reviewMode string, fastTrack, singleTask bool) bool {
	if EffectiveProfile(profile) == ProfileHardened {
		return !fastTrack
	}
	if fastTrack {
		return false
	}
	return reviewMode == "dual" || singleTask || role == "release" || role == "recovery"
}

// CanSkipL2 reports whether t is eligible for the legacy pre-cutover quick
// L2Skipped rule on a project with the given publish setting.
func CanSkipL2(t Task, publish bool) bool {
	return ResolveReviewPolicy(t).AllowL2Skipped && !publish
}
