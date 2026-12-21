package engine

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"df3/internal/book"
	"errors"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/specreview"
	"df3/internal/strict"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	maxEnqueueFileBytes       = 8 << 20 // 8 MiB
	maxEnqueueDraftInputBytes = 1 << 20 // 1 MiB
)

const (
	enqueueDraftFix            = "rebuild with dfc enqueue --draft --fleet FLEET --project ID --input - --json"
	enqueueReplayFix           = "reuse the exact original enqueue flags or choose a new plan_id"
	enqueuePublishFix          = "split publication into one plan containing exactly one release ticket"
	enqueueSpecReviewStaleFix  = "rerun dfc spec-review on the exact current spec, plan, tickets, and profile then retry with the new --spec-review-id"
	enqueueSpecReviewLatestFix = "use the latest SpecReview round ID or rerun dfc spec-review"
	enqueueUrgentDecisionFix   = "record a fresh owner-approved urgent_fast_track decision for this project and plan_id via dfc decide"
)

func specReviewCommandFix(ticketsPath string) string {
	tickets := ""
	if ticketsPath != "" {
		tickets = " --tickets " + ticketsPath
	}
	return "run dfc spec-review --write --book DB --fleet FLEET --project ID --spec SPEC --plan PLAN" + tickets + " --session-id SESSION --json then retry with --spec-review-id SR_ID"
}

func enqueueFault(code, detail, fix string) error {
	if fix != "" {
		return fault.New(code, detail+" · "+fix)
	}
	return fault.New(code, detail)
}

var (
	planIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`)
	idRefPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
)

// EnqueueConfig carries verified enrolled project settings and controller dependencies
// for `dfc enqueue`. Callers must resolve Repo, Seats, and RoleProviders strictly from
// the verified 0600 fleet enrollment YAML cross-checked against book.State.Projects.
type EnqueueConfig struct {
	Book               *book.Book
	Project            string
	DefaultProfile     string
	Repo               string
	Branch             string
	Publish            bool
	ProjectScope       []string
	Seats              []runtime.Seat
	RoleProviders      map[string][]string
	StoreDir           string
	AllowTempStoreTest bool
	Now                func() int64
}

// DraftConfig carries verified enrolled project settings for `dfc enqueue --draft`.
type DraftConfig struct {
	Project        string
	DefaultProfile string
	Seats          []runtime.Seat
	RoleProviders  map[string][]string
	Publish        bool
	ProjectScope   []string
	Simplify       bool
}

// DraftRequest carries the bounded strict JSON input and optional --profile flag.
type DraftRequest struct {
	Input   []byte
	Profile string
}

// DraftResult returns the complete strict plan plus resolved diagnostics.
type DraftResult struct {
	Plan        EnqueuePlan
	Diagnostics EnqueueDiagnostics
}

// EnqueueGate describes the resolved Stage 3/5 and Simplify gates for one ticket.
type EnqueueGate struct {
	IDRef             string `json:"id_ref"`
	Role              string `json:"role"`
	ReviewMode        string `json:"review_mode,omitempty"`
	RequireSpecReview bool   `json:"require_spec_review"`
	SecurityAudit     bool   `json:"security_audit"`
	Stage3Required    bool   `json:"stage3_required"`
	FastTrack         bool   `json:"fast_track"`
	UrgentIncident    bool   `json:"urgent_incident"`
	Simplify          bool   `json:"simplify"`
}

// EnqueueDiagnostics is emitted by read-only preflight validation.
type EnqueueDiagnostics struct {
	Valid            bool          `json:"valid"`
	Idempotent       bool          `json:"idempotent"`
	Project          string        `json:"project"`
	PlanID           string        `json:"plan_id"`
	Profile          string        `json:"profile"`
	Simplify         bool          `json:"simplify"`
	FastTrack        bool          `json:"fast_track"`
	SpecReviewID     string        `json:"spec_review_id,omitempty"`
	FastTrackReason  string        `json:"fast_track_reason,omitempty"`
	UrgentDecisionID string        `json:"urgent_decision_id,omitempty"`
	ManifestSHA256   string        `json:"manifest_sha256"`
	Digest           string        `json:"digest"`
	Stage3Required   bool          `json:"stage3_required"`
	Gates            []EnqueueGate `json:"gates"`
}

// EnqueueRequest carries per-invocation parameters for `dfc enqueue`.
type EnqueueRequest struct {
	PlanFile         string
	SpecReviewID     string
	Simplify         bool
	FastTrack        bool
	FastTrackReason  string
	UrgentDecisionID string
	RequestID        string
}

// EnqueuePlan is the strict JSON schema accepted by `dfc enqueue --plan-file`.
type EnqueuePlan struct {
	PlanID      string          `json:"plan_id"`
	Project     string          `json:"project"`
	Profile     string          `json:"profile"`
	Outcome     string          `json:"outcome"`
	SpecPath    string          `json:"spec_path,omitempty"`
	TicketsPath string          `json:"tickets_path,omitempty"`
	Simplify    *bool           `json:"simplify,omitempty"`
	Tickets     []EnqueueTicket `json:"tickets"`
}

// EnqueueTicket is one atomic worktree ticket inside EnqueuePlan.
type EnqueueTicket struct {
	IDRef          string   `json:"id_ref"`
	Title          string   `json:"title"`
	DoD            string   `json:"dod"`
	Deps           []string `json:"deps"`
	AllowedPaths   []string `json:"allowed_paths"`
	Priority       int      `json:"priority"`
	Stack          string   `json:"stack"`
	Field          string   `json:"field"`
	NewService     bool     `json:"new_service,omitempty"`
	Exception      string   `json:"exception,omitempty"`
	PreferredModel string   `json:"preferred_model,omitempty"`
	ReviewMode     string   `json:"review_mode,omitempty"`
	SecurityAudit  bool     `json:"security_audit,omitempty"`
	Simplify       *bool    `json:"simplify,omitempty"`
}

// EnqueueTaskSummary describes one task created (or returned idempotently) by Enqueue.
type EnqueueTaskSummary struct {
	IDRef             string   `json:"id_ref"`
	TaskID            string   `json:"task_id"`
	Title             string   `json:"title"`
	Role              string   `json:"role"`
	Status            string   `json:"status"`
	Deps              []string `json:"deps,omitempty"`
	AllowedPaths      []string `json:"allowed_paths"`
	Effort            string   `json:"effort"`
	Priority          int      `json:"priority"`
	Preferred         string   `json:"preferred,omitempty"`
	ReviewMode        string   `json:"review_mode,omitempty"`
	RequireSpecReview bool     `json:"require_spec_review"`
	SecurityAudit     bool     `json:"security_audit"`
	Stage3Required    bool     `json:"stage3_required"`
	FastTrack         bool     `json:"fast_track"`
	UrgentIncident    bool     `json:"urgent_incident"`
	Simplify          bool     `json:"simplify"`
}

// EnqueueResult is returned by Enqueue and emitted by `dfc enqueue --json`.
type EnqueueResult struct {
	Idempotent       bool                 `json:"idempotent"`
	Project          string               `json:"project"`
	PlanID           string               `json:"plan_id"`
	Profile          string               `json:"profile"`
	RequestID        string               `json:"request_id"`
	SpecReviewID     string               `json:"spec_review_id,omitempty"`
	ManifestSHA256   string               `json:"manifest_sha256"`
	Digest           string               `json:"digest"`
	FastTrack        bool                 `json:"fast_track"`
	FastTrackReason  string               `json:"fast_track_reason,omitempty"`
	UrgentDecisionID string               `json:"urgent_decision_id,omitempty"`
	Tasks            []EnqueueTaskSummary `json:"tasks"`
}

// enqueueIdempotencyKey uses exact RFC 8785 lexicographical key ordering.
type enqueueIdempotencyKey struct {
	FastTrackReason  string `json:"fast_track_reason"`
	ManifestSHA256   string `json:"manifest_sha256"`
	RequestID        string `json:"request_id"`
	Simplify         bool   `json:"simplify,omitempty"`
	SpecReviewID     string `json:"spec_review_id"`
	UrgentDecisionID string `json:"urgent_decision_id"`
}

type enqueueReceipt struct {
	Digest    string            `json:"digest"`
	RequestID string            `json:"request_id"`
	PlanID    string            `json:"plan_id"`
	Profile   string            `json:"profile"`
	Manifest  string            `json:"manifest_sha256"`
	Simplify  bool              `json:"simplify,omitempty"`
	TaskRefs  []enqueueTaskPair `json:"task_refs"`
}

type enqueueTaskPair struct {
	IDRef  string `json:"id_ref"`
	TaskID string `json:"task_id"`
}

// EnqueueDigest computes the canonical RFC 8785 / sorted-key SHA-256 digest binding
// (RequestID, SpecReviewID, ManifestSHA256, FastTrackReason, UrgentDecisionID).
func EnqueueDigest(requestID, specReviewID, manifestSHA256, fastTrackReason, urgentDecisionID string) string {
	return enqueueDigest(requestID, specReviewID, manifestSHA256, fastTrackReason, urgentDecisionID, false)
}

// Omit a false CLI opt-in to preserve historical receipt bytes. Plan and ticket
// overrides are already bound by the manifest, independently of the CLI flag.
func enqueueDigest(requestID, specReviewID, manifestSHA256, fastTrackReason, urgentDecisionID string, simplify bool) string {
	payload := enqueueIdempotencyKey{
		FastTrackReason:  fastTrackReason,
		ManifestSHA256:   manifestSHA256,
		RequestID:        requestID,
		Simplify:         simplify,
		SpecReviewID:     specReviewID,
		UrgentDecisionID: urgentDecisionID,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
	canonical := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	return sha256Hex(canonical)
}

// preparedEnqueue holds shared strict validation results for draft, validate and enqueue.
type preparedEnqueue struct {
	project            string
	plan               EnqueuePlan
	validated          validatedPlan
	planRelPath        string
	mainSHA            string
	specSHA            string
	planSHA            string
	ticketsSHA         string
	manifestSHA        string
	digest             string
	planSimplify       bool
	gates              []EnqueueGate
	reqSpecReviewID    string
	reqFastTrackReason string
	reqUrgentID        string
	reqRequestID       string
}

func profilePolicyRank(profile string) int {
	switch profile {
	case book.ProfileQuick:
		return 1
	case book.ProfileFeature:
		return 2
	case book.ProfileResearch:
		return 3
	case book.ProfileHardened:
		return 4
	default:
		return 0
	}
}

func resolveIntakeProfile(inputProfile, flagProfile, enrolledDefault string) (string, error) {
	in := strings.TrimSpace(inputProfile)
	fl := strings.TrimSpace(flagProfile)
	def := strings.TrimSpace(enrolledDefault)
	if in != "" && !book.ValidProfile(in) {
		return "", enqueueFault("PLAN_PROFILE", "input profile must be quick, feature, hardened, or research", enqueueDraftFix)
	}
	if fl != "" && !book.ValidProfile(fl) {
		return "", enqueueFault("PLAN_PROFILE", "--profile must be quick, feature, hardened, or research", enqueueDraftFix)
	}
	if in != "" && fl != "" && in != fl {
		return "", enqueueFault("PROFILE_CONFLICT", "Input profile and --profile conflict", "keep exactly one matching profile value")
	}
	if def != "" && !book.ValidProfile(def) {
		return "", enqueueFault("PLAN_PROFILE", "Enrolled default_profile must be quick, feature, hardened, or research", "fix default_profile in the 0600 fleet YAML")
	}
	requested := in
	if requested == "" {
		requested = fl
	}
	resolved, err := book.ResolveProfile(requested, def)
	if err != nil {
		return "", enqueueFault("PLAN_PROFILE", "Profile could not be resolved", enqueueDraftFix)
	}
	if def != "" && profilePolicyRank(resolved) < profilePolicyRank(def) {
		return "", enqueueFault("PROFILE_DOWNGRADE", "Requested profile downgrades the enrolled project policy", "keep the enrolled default or choose a stricter profile")
	}
	return resolved, nil
}

type draftTicketInput struct {
	IDRef          string   `json:"id_ref"`
	Title          string   `json:"title"`
	DoD            string   `json:"dod"`
	Deps           []string `json:"deps,omitempty"`
	AllowedPaths   []string `json:"allowed_paths"`
	Priority       *int     `json:"priority,omitempty"`
	Stack          string   `json:"stack"`
	Field          *string  `json:"field,omitempty"`
	NewService     bool     `json:"new_service,omitempty"`
	Exception      string   `json:"exception,omitempty"`
	PreferredModel string   `json:"preferred_model,omitempty"`
	ReviewMode     *string  `json:"review_mode,omitempty"`
	SecurityAudit  bool     `json:"security_audit,omitempty"`
	Simplify       *bool    `json:"simplify,omitempty"`
}

type draftPlanInput struct {
	PlanID      string             `json:"plan_id"`
	Project     string             `json:"project,omitempty"`
	Profile     string             `json:"profile,omitempty"`
	Outcome     string             `json:"outcome"`
	SpecPath    string             `json:"spec_path"`
	TicketsPath string             `json:"tickets_path,omitempty"`
	Simplify    *bool              `json:"simplify,omitempty"`
	Tickets     []draftTicketInput `json:"tickets"`
}

// Draft resolves defaults and returns a complete strict plan without mutating Book.
func Draft(cfg DraftConfig, req DraftRequest) (DraftResult, error) {
	project := strings.TrimSpace(cfg.Project)
	if project == "" || !book.Clean(project) {
		return DraftResult{}, enqueueFault("ENQUEUE_FLAGS", "Project ID is required and must be clean", "supply --project ID with a valid enrolled project")
	}
	if len(cfg.Seats) == 0 {
		return DraftResult{}, enqueueFault("PROJECT_SEATS", "Enrolled project must configure at least one seat", "enroll worker-eligible seats in the fleet YAML")
	}
	if len(req.Input) == 0 || len(req.Input) > maxEnqueueDraftInputBytes {
		return DraftResult{}, enqueueFault("PLAN_JSON", "Intake input must be a non-empty bounded JSON object", enqueueDraftFix)
	}
	if err := runtime.CheckDraftHygiene("HYGIENE_PLAN_DRAFT", "intake", req.Input); err != nil {
		return DraftResult{}, err
	}
	var in draftPlanInput
	if err := decodeStrictJSON(req.Input, &in, "Intake"); err != nil {
		return DraftResult{}, err
	}
	if in.Project != "" && in.Project != project {
		return DraftResult{}, enqueueFault("PLAN_PROJECT_MISMATCH", "Input project must match --project", enqueueDraftFix)
	}
	resolvedProfile, err := resolveIntakeProfile(in.Profile, req.Profile, cfg.DefaultProfile)
	if err != nil {
		return DraftResult{}, err
	}
	plan := EnqueuePlan{
		PlanID:      in.PlanID,
		Project:     project,
		Profile:     resolvedProfile,
		Outcome:     in.Outcome,
		SpecPath:    in.SpecPath,
		TicketsPath: in.TicketsPath,
		Tickets:     make([]EnqueueTicket, len(in.Tickets)),
	}
	for i, dt := range in.Tickets {
		priority := 2
		if dt.Priority != nil {
			priority = *dt.Priority
		}
		field := "brownfield"
		if dt.Field != nil {
			field = *dt.Field
		}
		reviewMode := "dual"
		if dt.ReviewMode != nil && *dt.ReviewMode != "" {
			reviewMode = *dt.ReviewMode
		}
		deps := slices.Clone(dt.Deps)
		if deps == nil {
			deps = []string{}
		}
		plan.Tickets[i] = EnqueueTicket{
			IDRef:          dt.IDRef,
			Title:          dt.Title,
			DoD:            dt.DoD,
			Deps:           deps,
			AllowedPaths:   slices.Clone(dt.AllowedPaths),
			Priority:       priority,
			Stack:          dt.Stack,
			Field:          field,
			NewService:     dt.NewService,
			Exception:      dt.Exception,
			PreferredModel: dt.PreferredModel,
			ReviewMode:     reviewMode,
			SecurityAudit:  dt.SecurityAudit,
			Simplify:       dt.Simplify,
		}
	}
	effectiveSimplify := cfg.Simplify || book.DefaultSimplify(resolvedProfile)
	if in.Simplify != nil {
		effectiveSimplify = *in.Simplify
	}
	plan.Simplify = &effectiveSimplify
	workerPool := workerEligibleSeats(cfg.Seats, cfg.RoleProviders)
	validated, err := validatePlan(project, plan, false, workerPool, cfg.Publish, cfg.DefaultProfile, cfg.ProjectScope)
	if err != nil {
		return DraftResult{}, err
	}
	gateReq := EnqueueRequest{Simplify: cfg.Simplify}
	gates := buildGates(plan, validated, gateReq, cfg.Publish)
	diag := EnqueueDiagnostics{
		Valid:          true,
		Project:        project,
		PlanID:         plan.PlanID,
		Profile:        plan.Profile,
		Simplify:       effectivePlanSimplify(plan, false, cfg.Simplify),
		Stage3Required: true,
		Gates:          gates,
	}
	return DraftResult{Plan: plan, Diagnostics: diag}, nil
}

// PrepareEnqueue runs shared strict preflight for an enqueue request without
// reading or mutating Book. Callers can run it before opening a writable Book
// so rejected plans never create the database file or its parent directory.
func PrepareEnqueue(cfg EnqueueConfig, req EnqueueRequest) error {
	_, err := prepareEnqueue(cfg, req)
	return err
}

func prepareEnqueue(cfg EnqueueConfig, req EnqueueRequest) (preparedEnqueue, error) {
	project := strings.TrimSpace(cfg.Project)
	if project == "" || !book.Clean(project) {
		return preparedEnqueue{}, enqueueFault("ENQUEUE_FLAGS", "Project ID is required and must be clean", "supply --project ID with a valid enrolled project")
	}
	realRepo, err := filepath.EvalSymlinks(cfg.Repo)
	if err != nil || !filepath.IsAbs(realRepo) {
		return preparedEnqueue{}, enqueueFault("REPO_INVALID", "Enrolled repository path must exist and be absolute", "check the enrolled repo in the 0600 fleet YAML")
	}
	if st, err := os.Stat(realRepo); err != nil || !st.IsDir() {
		return preparedEnqueue{}, enqueueFault("REPO_INVALID", "Enrolled repository path must be a directory", "check the enrolled repo in the 0600 fleet YAML")
	}
	if len(cfg.Seats) == 0 {
		return preparedEnqueue{}, enqueueFault("PROJECT_SEATS", "Enrolled project must configure at least one seat", "enroll worker-eligible seats in the fleet YAML")
	}
	baseBranch := cfg.Branch
	if baseBranch == "" {
		baseBranch = "main"
	}
	if baseBranch != "main" && baseBranch != "master" {
		return preparedEnqueue{}, enqueueFault("PROJECT_BRANCH", "Enrolled base branch must be main or master", "fix the enrolled branch in the fleet YAML")
	}

	reqSpecReviewID := strings.TrimSpace(req.SpecReviewID)
	reqFastTrackReason := strings.TrimSpace(req.FastTrackReason)
	reqUrgentID := strings.TrimSpace(req.UrgentDecisionID)
	reqRequestID := strings.TrimSpace(req.RequestID)
	reqPlanFile := strings.TrimSpace(req.PlanFile)

	if reqPlanFile == "" {
		return preparedEnqueue{}, enqueueFault("ENQUEUE_FLAGS", "Supply --plan-file pointing to plan.json", "pass the saved reviewed plan with --plan-file PLAN")
	}
	if req.FastTrack {
		if reqSpecReviewID != "" {
			return preparedEnqueue{}, enqueueFault("ENQUEUE_MODE", "Cannot combine --fast-track with --spec-review-id", "choose normal reviewed enqueue or explicit fast-track")
		}
		if reqFastTrackReason == "" || !book.Clean(reqFastTrackReason) {
			return preparedEnqueue{}, enqueueFault("FAST_TRACK_REASON", "Fast-track enqueue requires a clean non-empty --fast-track-reason", "pass --fast-track-reason TEXT for the explicit exception")
		}
	} else {
		if reqFastTrackReason != "" {
			return preparedEnqueue{}, enqueueFault("ENQUEUE_MODE", "--fast-track-reason requires --fast-track", "remove --fast-track-reason or opt into explicit fast-track")
		}
		if reqUrgentID != "" {
			return preparedEnqueue{}, enqueueFault("ENQUEUE_MODE", "--urgent-decision-id requires --fast-track", "remove --urgent-decision-id or opt into explicit fast-track")
		}
	}

	planBytes, planRelPath, err := readPlanFile(realRepo, reqPlanFile, req.FastTrack)
	if err != nil {
		return preparedEnqueue{}, err
	}
	// External fast-track plans have no repository path. Never disclose their directory.
	planLabel := cmp.Or(planRelPath, filepath.Base(reqPlanFile))
	if err := runtime.CheckDraftHygiene("HYGIENE_PLAN_DRAFT", planLabel, planBytes); err != nil {
		return preparedEnqueue{}, err
	}
	plan, err := decodeStrictPlan(planBytes)
	if err != nil {
		return preparedEnqueue{}, err
	}
	if !req.FastTrack && reqSpecReviewID == "" {
		ticketsPath := ""
		if c, ok := book.CleanRepoRelPath(strings.TrimSpace(plan.TicketsPath)); ok {
			ticketsPath = c
		}
		return preparedEnqueue{}, enqueueFault("SPEC_REVIEW_REQUIRED", "Normal enqueue requires --spec-review-id", specReviewCommandFix(ticketsPath))
	}

	workerPool := workerEligibleSeats(cfg.Seats, cfg.RoleProviders)
	validated, err := validatePlan(project, plan, req.FastTrack, workerPool, cfg.Publish, cfg.DefaultProfile, cfg.ProjectScope)
	if err != nil {
		return preparedEnqueue{}, err
	}

	var specBytes, ticketsBytes []byte
	if !req.FastTrack {
		specBytes, err = readConfinedRepoFile(realRepo, validated.specPath, "SPEC_READ")
		if err != nil {
			return preparedEnqueue{}, err
		}
		if err := runtime.CheckDraftHygiene("HYGIENE_PLAN_DRAFT", validated.specPath, specBytes); err != nil {
			return preparedEnqueue{}, err
		}
	}
	if validated.ticketsPath != "" {
		ticketsBytes, err = readConfinedRepoFile(realRepo, validated.ticketsPath, "TICKETS_READ")
		if err != nil {
			return preparedEnqueue{}, err
		}
		if err := runtime.CheckDraftHygiene("HYGIENE_PLAN_DRAFT", validated.ticketsPath, ticketsBytes); err != nil {
			return preparedEnqueue{}, err
		}
	}

	var specSHA, ticketsSHA string
	if !req.FastTrack {
		specSHA = sha256Hex(specBytes)
	}
	planSHA := sha256Hex(planBytes)
	if validated.ticketsPath != "" {
		ticketsSHA = sha256Hex(ticketsBytes)
	}

	manifestSHA := specreview.ComputeManifestSHA256(
		project,
		validated.specPath,
		planRelPath,
		validated.ticketsPath,
		plan.Profile,
		specBytes,
		planBytes,
		ticketsBytes,
	)

	digest := enqueueDigest(reqRequestID, reqSpecReviewID, manifestSHA, reqFastTrackReason, reqUrgentID, req.Simplify)
	mainSHA, err := runtime.Git(realRepo, "rev-parse", "refs/heads/"+baseBranch)
	if err != nil {
		return preparedEnqueue{}, err
	}
	prepared := preparedEnqueue{
		project:            project,
		plan:               plan,
		validated:          validated,
		planRelPath:        planRelPath,
		mainSHA:            mainSHA,
		specSHA:            specSHA,
		planSHA:            planSHA,
		ticketsSHA:         ticketsSHA,
		manifestSHA:        manifestSHA,
		digest:             digest,
		planSimplify:       effectivePlanSimplify(plan, req.FastTrack, req.Simplify),
		gates:              buildGates(plan, validated, req, cfg.Publish),
		reqSpecReviewID:    reqSpecReviewID,
		reqFastTrackReason: reqFastTrackReason,
		reqUrgentID:        reqUrgentID,
		reqRequestID:       reqRequestID,
	}
	return prepared, nil
}

func effectivePlanSimplify(plan EnqueuePlan, fastTrack, flagSimplify bool) bool {
	simplify := flagSimplify || (!fastTrack && book.DefaultSimplify(plan.Profile))
	if plan.Simplify != nil {
		simplify = *plan.Simplify
	}
	return simplify
}

type resolvedTicketGate struct {
	role              string
	requireSpecReview bool
	securityAudit     bool
	simplify          bool
	urgentIncident    bool
}

func resolveTicketGates(plan EnqueuePlan, tk EnqueueTicket, fastTrack, publish, flagSimplify bool, urgentID string) resolvedTicketGate {
	singleTicket := len(plan.Tickets) == 1
	role := "worker"
	if singleTicket && publish {
		role = "release"
	}
	requireSpecReview := false
	if !fastTrack {
		if plan.Profile == book.ProfileHardened || tk.ReviewMode == "dual" || singleTicket || role == "release" {
			requireSpecReview = true
		}
	}
	simplify := effectivePlanSimplify(plan, fastTrack, flagSimplify)
	if tk.Simplify != nil {
		simplify = *tk.Simplify
	}
	return resolvedTicketGate{
		role:              role,
		requireSpecReview: requireSpecReview,
		securityAudit:     tk.SecurityAudit,
		simplify:          simplify,
		urgentIncident:    fastTrack && urgentID != "",
	}
}

func buildGates(plan EnqueuePlan, validated validatedPlan, req EnqueueRequest, publish bool) []EnqueueGate {
	urgentID := strings.TrimSpace(req.UrgentDecisionID)
	gates := make([]EnqueueGate, 0, len(validated.topoOrder))
	for _, idx := range validated.topoOrder {
		tk := plan.Tickets[idx]
		gate := resolveTicketGates(plan, tk, req.FastTrack, publish, req.Simplify, urgentID)
		gates = append(gates, EnqueueGate{
			IDRef:             tk.IDRef,
			Role:              gate.role,
			ReviewMode:        tk.ReviewMode,
			RequireSpecReview: gate.requireSpecReview,
			SecurityAudit:     gate.securityAudit,
			Stage3Required:    true,
			FastTrack:         req.FastTrack,
			UrgentIncident:    gate.urgentIncident,
			Simplify:          gate.simplify,
		})
	}
	return gates
}

func validateRequestBinding(state book.State, project, requestID string) error {
	r, ok := state.Requests[requestID]
	if !ok || r.ID == "" {
		return enqueueFault("REQUEST_NOT_FOUND", "Referenced --request-id does not exist in Book", "omit --request-id to create a new request or supply an existing ID")
	}
	if r.Project != project {
		return enqueueFault("REQUEST_MISMATCH", "Referenced --request-id belongs to a different project", "use a request from the same project or omit --request-id")
	}
	if r.Status != "waiting_spec_review" && r.Status != "intake" {
		return enqueueFault("REQUEST_STATE", "Referenced --request-id must be in waiting_spec_review or intake state", "choose an eligible Request or omit --request-id")
	}
	return nil
}

func inspectEnqueueState(cfg EnqueueConfig, p preparedEnqueue, req EnqueueRequest, state book.State, now int64) (*EnqueueResult, bool, error) {
	proj, ok := state.Projects[p.project]
	if !ok || proj.ID == "" {
		return nil, false, enqueueFault("PROJECT_NOT_ENROLLED", "Project is not enrolled in Book", "enroll the project in Book before enqueueing")
	}
	if proj.DefaultProfile != "" {
		if !book.ValidProfile(proj.DefaultProfile) {
			return nil, false, enqueueFault("PROJECT_POLICY_MISMATCH", "Book project default_profile is invalid", "re-enroll the project with a valid default_profile")
		}
		if profilePolicyRank(p.plan.Profile) < profilePolicyRank(proj.DefaultProfile) {
			return nil, false, enqueueFault("PROFILE_DOWNGRADE", "plan.profile downgrades the Book-enrolled project policy", "keep the enrolled default or choose a stricter profile")
		}
		if cfg.DefaultProfile != "" && cfg.DefaultProfile != proj.DefaultProfile {
			return nil, false, enqueueFault("PROJECT_POLICY_MISMATCH", "Enrolled fleet default_profile disagrees with Book project policy", "align default_profile in the 0600 fleet YAML with Book or re-enroll the project")
		}
	}
	if proj.Push != cfg.Publish {
		return nil, false, enqueueFault("PROJECT_POLICY_MISMATCH", "Enrolled fleet publication policy disagrees with Book project push policy", "align publish in the 0600 fleet YAML with Book or re-enroll the project")
	}
	if proj.Push && len(p.plan.Tickets) != 1 {
		return nil, false, enqueueFault("PUBLISH_SINGLE_REQUIRED", "Publishing plans require exactly one release ticket", enqueuePublishFix)
	}
	if p.reqRequestID != "" {
		if existingReq, ok := state.Requests[p.reqRequestID]; ok && existingReq.ID != "" && existingReq.Profile != "" && existingReq.Profile != p.plan.Profile {
			return nil, false, enqueueFault("REQUEST_PROFILE_MISMATCH", fmt.Sprintf("Existing Request %s profile %q does not match resolved plan profile %q", existingReq.ID, existingReq.Profile, p.plan.Profile), "choose a Request with the matching profile or omit --request-id")
		}
	}
	urgentConsume := false
	sigID := enqueueSignalID(p.project, p.plan.PlanID)
	if existingSig, ok := state.Signals[sigID]; ok && existingSig.ID != "" {
		var rec enqueueReceipt
		if json.Unmarshal([]byte(existingSig.Ref), &rec) != nil || rec.Digest == "" {
			return nil, false, enqueueFault("ENQUEUE_CONFLICT", "Existing enqueue receipt for plan_id is corrupt or conflicting", enqueueReplayFix)
		}
		if rec.Digest != p.digest || rec.Simplify != req.Simplify {
			return nil, false, enqueueFault("ENQUEUE_CONFLICT", "Plan ID was already enqueued with different parameters, request-id, or manifest", enqueueReplayFix)
		}
		res := buildIdempotentResult(state, p.project, p.plan, rec, p.reqSpecReviewID, p.reqFastTrackReason, p.reqUrgentID, req.FastTrack)
		return &res, false, nil
	}
	if !req.FastTrack {
		if err := verifySpecReviewBinding(state, cfg, p.project, p.reqSpecReviewID, p.validated.specPath, p.planRelPath, p.validated.ticketsPath, p.plan.Profile, p.manifestSHA, p.specSHA, p.planSHA, p.ticketsSHA); err != nil {
			return nil, false, err
		}
	} else if p.reqUrgentID != "" {
		needsConsume, err := verifyUrgentDecisionState(state, p.project, p.plan.PlanID, p.reqUrgentID, now)
		if err != nil {
			return nil, false, err
		}
		urgentConsume = needsConsume
	}
	if p.reqRequestID != "" {
		if err := validateRequestBinding(state, p.project, p.reqRequestID); err != nil {
			return nil, false, err
		}
	}
	return nil, urgentConsume, nil
}

// Validate runs read-only full preflight against a Book snapshot without mutating Book.
func Validate(cfg EnqueueConfig, state book.State, req EnqueueRequest) (EnqueueDiagnostics, error) {
	p, err := prepareEnqueue(cfg, req)
	if err != nil {
		return EnqueueDiagnostics{}, err
	}
	now := time.Now().UnixMilli()
	if cfg.Now != nil {
		now = cfg.Now()
	}
	existing, _, err := inspectEnqueueState(cfg, p, req, state, now)
	if err != nil {
		return EnqueueDiagnostics{}, err
	}
	diag := EnqueueDiagnostics{
		Valid:            true,
		Project:          p.project,
		PlanID:           p.plan.PlanID,
		Profile:          p.plan.Profile,
		Simplify:         p.planSimplify,
		FastTrack:        req.FastTrack,
		SpecReviewID:     p.reqSpecReviewID,
		FastTrackReason:  p.reqFastTrackReason,
		UrgentDecisionID: p.reqUrgentID,
		ManifestSHA256:   p.manifestSHA,
		Digest:           p.digest,
		Stage3Required:   true,
		Gates:            p.gates,
	}
	if existing != nil {
		diag.Idempotent = true
		diag.Digest = existing.Digest
		diag.ManifestSHA256 = existing.ManifestSHA256
	}
	return diag, nil
}

// Enqueue validates plan.json, verifies Stage 3 SpecReview manifest binding or fast-track
// policy + single-use urgent owner approval, enforces canonical idempotency, and atomically
// enqueues the ticket DAG into Book with Task.Stage3Required unconditionally true.
func Enqueue(cfg EnqueueConfig, req EnqueueRequest) (EnqueueResult, error) {
	if cfg.Book == nil {
		return EnqueueResult{}, enqueueFault("BOOK_REQUIRED", "Private Book handle is required", "supply --book DB")
	}
	prepared, err := prepareEnqueue(cfg, req)
	if err != nil {
		return EnqueueResult{}, err
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}

	var result EnqueueResult
	err = cfg.Book.Change(0, "enqueue", func(x *book.Tx) error {
		now := nowFn()
		existing, urgentConsume, err := inspectEnqueueState(cfg, prepared, req, x.State, now)
		if err != nil {
			return err
		}
		if existing != nil {
			result = *existing
			return nil
		}
		if urgentConsume {
			if err := verifyAndConsumeUrgentDecision(x, prepared.project, prepared.plan.PlanID, prepared.reqUrgentID, now); err != nil {
				return err
			}
		}

		plan := prepared.plan
		validated := prepared.validated
		project := prepared.project
		// Resolve or create book.Request.
		var requestID string
		if prepared.reqRequestID != "" {
			if err := validateRequestBinding(x.State, project, prepared.reqRequestID); err != nil {
				return err
			}
			r := x.Requests[prepared.reqRequestID]
			r.Status = "active"
			if r.Profile == "" {
				r.Profile = plan.Profile
			}
			x.Put(r)
			requestID = r.ID
		} else {
			requestID = nextRequestID(x.Requests)
			minPrio := 5
			for _, tk := range plan.Tickets {
				if tk.Priority < minPrio {
					minPrio = tk.Priority
				}
			}
			r := book.Request{
				ID:       requestID,
				Project:  project,
				Title:    plan.PlanID,
				Outcome:  plan.Outcome,
				Raw:      plan.Outcome,
				Profile:  plan.Profile,
				Priority: minPrio,
				Status:   "active",
				Source:   "enqueue:" + plan.PlanID,
				Created:  x.At,
			}
			x.Put(r)
		}

		// Allocate task IDs in deterministic topological order so dependencies always
		// resolve cleanly and task IDs are monotonically ordered.
		nextTaskNum := nextTaskSeqStart(x.Tasks)
		idRefToTaskID := make(map[string]string, len(plan.Tickets))
		for _, idx := range validated.topoOrder {
			id := fmt.Sprintf("T%02d", nextTaskNum)
			nextTaskNum++
			idRefToTaskID[plan.Tickets[idx].IDRef] = id
		}

		spec, _ := book.LookupProfile(plan.Profile)
		singleTicket := len(plan.Tickets) == 1
		summaries := make([]EnqueueTaskSummary, 0, len(plan.Tickets))
		taskPairs := make([]enqueueTaskPair, 0, len(plan.Tickets))

		for _, idx := range validated.topoOrder {
			tk := plan.Tickets[idx]
			taskID := idRefToTaskID[tk.IDRef]
			eff := validated.efforts[idx]
			pref := validated.preferred[idx]

			var mappedDeps []string
			for _, depRef := range tk.Deps {
				mappedDeps = append(mappedDeps, idRefToTaskID[depRef])
			}

			relState := "not_required"
			if singleTicket {
				relState = "unverified"
			}
			gate := resolveTicketGates(plan, tk, req.FastTrack, cfg.Publish, req.Simplify, prepared.reqUrgentID)

			status := "queued"
			if len(mappedDeps) > 0 {
				status = "waiting_deps"
			}

			task := book.Task{
				ID:                taskID,
				Request:           requestID,
				Project:           project,
				Profile:           plan.Profile,
				Preferred:         pref,
				Title:             tk.Title,
				Role:              gate.role,
				Effort:            eff,
				Status:            status,
				Release:           relState,
				Branch:            "df/" + taskID,
				SHA:               prepared.mainSHA,
				Deps:              mappedDeps,
				Priority:          tk.Priority,
				Max:               spec.MaxRework,
				Created:           x.At,
				SpecPath:          validated.specPath,
				PlanPath:          prepared.planRelPath,
				SpecReviewID:      prepared.reqSpecReviewID,
				ReviewMode:        tk.ReviewMode,
				DoD:               tk.DoD,
				UrgentDecisionID:  prepared.reqUrgentID,
				RequireSpecReview: gate.requireSpecReview,
				SecurityAudit:     gate.securityAudit,
				Simplify:          gate.simplify,
				FastTrack:         req.FastTrack,
				UrgentIncident:    gate.urgentIncident,
				Stage3Required:    true, // Unconditionally true on every enqueued task (R5-03).
				AllowedPaths:      slices.Clone(tk.AllowedPaths),
			}
			x.Put(task)

			taskPairs = append(taskPairs, enqueueTaskPair{IDRef: tk.IDRef, TaskID: taskID})
			summaries = append(summaries, taskToSummary(tk.IDRef, task))
		}

		rec := enqueueReceipt{
			Digest:    prepared.digest,
			RequestID: requestID,
			PlanID:    plan.PlanID,
			Profile:   plan.Profile,
			Manifest:  prepared.manifestSHA,
			Simplify:  req.Simplify,
			TaskRefs:  taskPairs,
		}
		recBytes, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		x.Put(book.Signal{
			ID:   enqueueSignalID(project, plan.PlanID),
			Kind: "enqueue",
			Ref:  string(recBytes),
			At:   x.At,
		})

		result = EnqueueResult{
			Idempotent:       false,
			Project:          project,
			PlanID:           plan.PlanID,
			Profile:          plan.Profile,
			RequestID:        requestID,
			SpecReviewID:     prepared.reqSpecReviewID,
			ManifestSHA256:   prepared.manifestSHA,
			Digest:           prepared.digest,
			FastTrack:        req.FastTrack,
			FastTrackReason:  prepared.reqFastTrackReason,
			UrgentDecisionID: prepared.reqUrgentID,
			Tasks:            summaries,
		}
		return nil
	})
	if err != nil {
		return EnqueueResult{}, err
	}
	return result, nil
}

type validatedPlan struct {
	specPath    string
	ticketsPath string
	topoOrder   []int
	efforts     []string
	preferred   []string
}

func decodeStrictJSON(raw []byte, to any, label string) error {
	if _, ok := strict.Object(raw); !ok {
		return enqueueFault("PLAN_JSON", label+" JSON must be an unambiguous object", enqueueDraftFix)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(to); err != nil {
		return enqueueFault("PLAN_JSON", label+" JSON schema is invalid or contains unknown fields", enqueueDraftFix)
	}
	if _, err := dec.Token(); err != io.EOF {
		return enqueueFault("PLAN_JSON", label+" JSON must contain exactly one object", enqueueDraftFix)
	}
	return nil
}

func decodeStrictPlan(raw []byte) (EnqueuePlan, error) {
	var plan EnqueuePlan
	if err := decodeStrictJSON(raw, &plan, "Plan"); err != nil {
		return EnqueuePlan{}, err
	}
	return plan, nil
}

func validatePlan(project string, plan EnqueuePlan, fastTrack bool, workerPool []runtime.Seat, publish bool, defaultProfile string, projectScope []string) (validatedPlan, error) {
	if !planIDPattern.MatchString(plan.PlanID) {
		return validatedPlan{}, enqueueFault("PLAN_ID", "plan_id must match ^[a-z0-9][a-z0-9_-]{1,63}$", enqueueDraftFix)
	}
	if plan.Project != project {
		return validatedPlan{}, enqueueFault("PLAN_PROJECT_MISMATCH", "plan.project must match --project", enqueueDraftFix)
	}
	if !book.ValidProfile(plan.Profile) {
		return validatedPlan{}, enqueueFault("PLAN_PROFILE", "plan.profile must be quick, feature, hardened, or research", enqueueDraftFix)
	}
	if defaultProfile != "" {
		if !book.ValidProfile(defaultProfile) {
			return validatedPlan{}, enqueueFault("PLAN_PROFILE", "Enrolled default_profile must be quick, feature, hardened, or research", "fix default_profile in the 0600 fleet YAML")
		}
		if profilePolicyRank(plan.Profile) < profilePolicyRank(defaultProfile) {
			return validatedPlan{}, enqueueFault("PROFILE_DOWNGRADE", "plan.profile downgrades the enrolled project policy", "keep the enrolled default or choose a stricter profile")
		}
	}
	spec, ok := book.LookupProfile(plan.Profile)
	if !ok {
		return validatedPlan{}, enqueueFault("PLAN_PROFILE", "Unknown execution profile", enqueueDraftFix)
	}
	if !book.Clean(plan.Outcome) {
		return validatedPlan{}, enqueueFault("PLAN_OUTCOME", "plan.outcome must be non-empty and clean", enqueueDraftFix)
	}

	var cleanSpec string
	if fastTrack {
		if strings.TrimSpace(plan.SpecPath) != "" {
			return validatedPlan{}, enqueueFault("FAST_TRACK_SPEC_FORBIDDEN", "Fast-track plan must not specify spec_path", "omit spec_path for explicit fast-track")
		}
		if plan.Profile == book.ProfileHardened {
			return validatedPlan{}, enqueueFault("FAST_TRACK_HARDENED", "Hardened profile cannot use --fast-track", "use normal reviewed enqueue with --spec-review-id")
		}
	} else {
		c, ok := book.CleanRepoRelPath(plan.SpecPath)
		if !ok {
			return validatedPlan{}, enqueueFault("PLAN_SPEC_PATH", "plan.spec_path must be a clean repo-relative path", enqueueDraftFix)
		}
		cleanSpec = c
	}

	var cleanTickets string
	if strings.TrimSpace(plan.TicketsPath) != "" {
		c, ok := book.CleanRepoRelPath(plan.TicketsPath)
		if !ok {
			return validatedPlan{}, enqueueFault("PLAN_TICKETS_PATH", "plan.tickets_path must be a clean repo-relative path", enqueueDraftFix)
		}
		cleanTickets = c
	}

	if len(plan.Tickets) < 1 || len(plan.Tickets) > 25 {
		return validatedPlan{}, enqueueFault("PLAN_TICKETS", "plan.tickets must contain between 1 and 25 tickets", enqueueDraftFix)
	}
	if fastTrack && len(plan.Tickets) != 1 {
		return validatedPlan{}, enqueueFault("FAST_TRACK_TICKETS", "Fast-track plan must contain exactly 1 ticket", "split the work or use normal reviewed enqueue")
	}
	if publish && len(plan.Tickets) != 1 {
		return validatedPlan{}, enqueueFault("PUBLISH_SINGLE_REQUIRED", "Publishing plans require exactly one release ticket", enqueuePublishFix)
	}

	idToIdx := make(map[string]int, len(plan.Tickets))
	efforts := make([]string, len(plan.Tickets))
	preferred := make([]string, len(plan.Tickets))

	for i, tk := range plan.Tickets {
		if !idRefPattern.MatchString(tk.IDRef) || !book.Clean(tk.IDRef) {
			return validatedPlan{}, enqueueFault("PLAN_ID_REF", fmt.Sprintf("tickets[%d].id_ref must be a clean identifier", i), enqueueDraftFix)
		}
		if _, dup := idToIdx[tk.IDRef]; dup {
			return validatedPlan{}, enqueueFault("PLAN_ID_REF", fmt.Sprintf("tickets[%d].id_ref is duplicated", i), enqueueDraftFix)
		}
		idToIdx[tk.IDRef] = i

		if !book.Clean(tk.Title) || !runtime.ModelsAllowed(tk.Title) {
			return validatedPlan{}, enqueueFault("PLAN_TITLE", fmt.Sprintf("tickets[%d].title must be clean and must not reference unknown models", i), enqueueDraftFix)
		}
		if !book.Clean(tk.DoD) {
			return validatedPlan{}, enqueueFault("PLAN_DOD", fmt.Sprintf("tickets[%d].dod must be non-empty and clean", i), enqueueDraftFix)
		}
		if len(tk.AllowedPaths) == 0 {
			return validatedPlan{}, enqueueFault("PLAN_ALLOWED_PATHS", fmt.Sprintf("tickets[%d].allowed_paths must be non-empty", i), enqueueDraftFix)
		}
		for j, ap := range tk.AllowedPaths {
			if !validAllowedPath(ap) {
				return validatedPlan{}, enqueueFault("PLAN_ALLOWED_PATHS", fmt.Sprintf("tickets[%d].allowed_paths[%d] must be a clean repo-relative path without leading slash or ..", i, j), enqueueDraftFix)
			}
		}
		if len(projectScope) > 0 {
			intersected, scopeErr := runtime.IntersectScope(tk.AllowedPaths, projectScope)
			if scopeErr != nil || len(intersected) == 0 {
				return validatedPlan{}, enqueueFault("PLAN_SCOPE_EMPTY", fmt.Sprintf("tickets[%d].allowed_paths has empty intersection with the enrolled project scope %s", i, strings.Join(projectScope, ", ")), "set allowed_paths inside the enrolled project scope")
			}
		}
		if tk.Priority < 1 || tk.Priority > 5 {
			return validatedPlan{}, enqueueFault("PLAN_PRIORITY", fmt.Sprintf("tickets[%d].priority must be between 1 and 5", i), enqueueDraftFix)
		}
		if tk.Exception != "" && (!book.Clean(tk.Exception) || !runtime.ModelsAllowed(tk.Exception)) {
			return validatedPlan{}, enqueueFault("PLAN_EFFORT", fmt.Sprintf("tickets[%d].exception must be clean and must not reference unknown models", i), enqueueDraftFix)
		}
		eff, err := runtime.PlanEffort(runtime.Step{
			Title:      tk.Title,
			Stack:      tk.Stack,
			Field:      tk.Field,
			NewService: tk.NewService,
			Exception:  tk.Exception,
		})
		if err != nil {
			return validatedPlan{}, enqueueFault("PLAN_EFFORT", fmt.Sprintf("tickets[%d].stack, field, new_service, or ML_DSP_EXCEPTION failed plan effort validation", i), enqueueDraftFix)
		}
		if spec.WorkerEffort == "persistent" {
			eff = "persistent"
		} else if spec.WorkerEffort == "high" && eff == "medium" {
			eff = "high"
		}
		efforts[i] = eff

		if strings.TrimSpace(tk.PreferredModel) != "" {
			matched := ""
			for _, s := range workerPool {
				if strings.EqualFold(key(s), strings.TrimSpace(tk.PreferredModel)) {
					matched = key(s)
					break
				}
			}
			if matched == "" {
				return validatedPlan{}, enqueueFault("PLAN_MODEL", fmt.Sprintf("tickets[%d].preferred_model must match an enrolled worker-eligible seat", i), enqueueDraftFix)
			}
			preferred[i] = matched
		}

		if tk.ReviewMode != "" && tk.ReviewMode != "code_only" && tk.ReviewMode != "dual" {
			return validatedPlan{}, enqueueFault("PLAN_REVIEW_MODE", fmt.Sprintf("tickets[%d].review_mode must be empty, code_only, or dual", i), enqueueDraftFix)
		}
		if fastTrack && tk.ReviewMode == "dual" {
			return validatedPlan{}, enqueueFault("FAST_TRACK_DUAL", fmt.Sprintf("tickets[%d].review_mode cannot be dual in fast-track", i), "use code_only or normal reviewed enqueue")
		}
	}

	// Validate deps (no duplicates, no unknown IDs, no self-dep) and run Kahn's
	// topological sort for cycle detection.
	inDegree := make([]int, len(plan.Tickets))
	dependents := make([][]int, len(plan.Tickets))
	for i, tk := range plan.Tickets {
		seenDep := make(map[string]bool, len(tk.Deps))
		for j, dep := range tk.Deps {
			if seenDep[dep] {
				return validatedPlan{}, enqueueFault("PLAN_DEPS", fmt.Sprintf("tickets[%d].deps[%d] is duplicated", i, j), enqueueDraftFix)
			}
			seenDep[dep] = true
			if dep == tk.IDRef {
				return validatedPlan{}, enqueueFault("PLAN_CYCLE", fmt.Sprintf("tickets[%d].deps[%d] cannot reference its own id_ref", i, j), enqueueDraftFix)
			}
			depIdx, ok := idToIdx[dep]
			if !ok {
				return validatedPlan{}, enqueueFault("PLAN_DEPS", fmt.Sprintf("tickets[%d].deps[%d] references an unknown ticket id_ref", i, j), enqueueDraftFix)
			}
			dependents[depIdx] = append(dependents[depIdx], i)
			inDegree[i]++
		}
	}

	queue := make([]int, 0, len(plan.Tickets))
	for i, deg := range inDegree {
		if deg == 0 {
			queue = append(queue, i)
		}
	}
	topoOrder := make([]int, 0, len(plan.Tickets))
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		topoOrder = append(topoOrder, cur)
		for _, next := range dependents[cur] {
			inDegree[next]--
			if inDegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if len(topoOrder) != len(plan.Tickets) {
		var cyclic []string
		for i, deg := range inDegree {
			if deg > 0 {
				cyclic = append(cyclic, fmt.Sprintf("tickets[%d]", i))
			}
		}
		return validatedPlan{}, enqueueFault("PLAN_CYCLE", "Ticket dependency graph contains a cycle among "+strings.Join(cyclic, ", "), enqueueDraftFix)
	}

	return validatedPlan{
		specPath:    cleanSpec,
		ticketsPath: cleanTickets,
		topoOrder:   topoOrder,
		efforts:     efforts,
		preferred:   preferred,
	}, nil
}

func validAllowedPath(p string) bool {
	if p == "" || strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') || strings.HasPrefix(p, "/") {
		return false
	}
	trimmed := strings.TrimSuffix(p, "/")
	if trimmed == "" {
		return false
	}
	cleaned, ok := book.CleanRepoRelPath(trimmed)
	if !ok || cleaned != trimmed {
		return false
	}
	if cleaned == ".git" || strings.HasPrefix(cleaned, ".git/") {
		return false
	}
	return true
}

func workerEligibleSeats(seats []runtime.Seat, roleProviders map[string][]string) []runtime.Seat {
	allowed := roleProviders["worker"]
	var out []runtime.Seat
	for _, s := range seats {
		if !s.Eligible("worker") {
			continue
		}
		if len(allowed) > 0 && !slices.ContainsFunc(allowed, func(entry string) bool {
			return runtime.MatchesRoleEntry(s, entry)
		}) {
			continue
		}
		out = append(out, s)
	}
	return out
}

func readPlanFile(realRepo, planFile string, fastTrack bool) ([]byte, string, error) {
	if filepath.IsAbs(planFile) {
		resolved, err := filepath.EvalSymlinks(planFile)
		if err != nil {
			return nil, "", fault.New("PLAN_READ", "Plan file is missing or unreadable")
		}
		rel, relErr := filepath.Rel(realRepo, resolved)
		insideRepo := relErr == nil && filepath.IsLocal(rel) && rel != "." && rel != ".git" && !strings.HasPrefix(rel, ".git"+string(os.PathSeparator))
		if !insideRepo && !fastTrack {
			return nil, "", fault.New("PLAN_PATH_INVALID", "Plan file must reside inside the enrolled repository")
		}
		raw, err := readRegularFile(resolved, "PLAN_READ")
		if err != nil {
			return nil, "", err
		}
		if insideRepo {
			cleanRel, ok := book.CleanRepoRelPath(filepath.ToSlash(rel))
			if !ok {
				return nil, "", fault.New("PLAN_PATH_INVALID", "Plan file path must be a clean repo-relative path")
			}
			return raw, cleanRel, nil
		}
		// Fast-track external plan file: never persist host absolute path into Book.
		return raw, "", nil
	}

	cleanRel, ok := book.CleanRepoRelPath(planFile)
	if !ok {
		return nil, "", fault.New("PLAN_PATH_INVALID", "Plan file must be a clean repo-relative path")
	}
	raw, err := readConfinedRepoFile(realRepo, cleanRel, "PLAN_READ")
	if err != nil {
		return nil, "", err
	}
	return raw, cleanRel, nil
}

func readConfinedRepoFile(realRepo, relPath, code string) ([]byte, error) {
	joined := filepath.Join(realRepo, filepath.FromSlash(relPath))
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return nil, fault.New(code, "Repository document is missing or unreadable")
	}
	rel, err := filepath.Rel(realRepo, resolved)
	if err != nil || !filepath.IsLocal(rel) || rel == "." || rel == ".git" || strings.HasPrefix(rel, ".git"+string(os.PathSeparator)) {
		return nil, fault.New(code, "Repository document escapes enrolled repository")
	}
	return readRegularFile(resolved, code)
}

func readRegularFile(path, code string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fault.New(code, "Failed to open document")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > maxEnqueueFileBytes {
		return nil, fault.New(code, "Document must be a non-empty regular file within size limits")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxEnqueueFileBytes+1))
	if err != nil || int64(len(raw)) != fi.Size() {
		return nil, fault.New(code, "Document changed during read")
	}
	return raw, nil
}

func verifySpecReviewBinding(
	s book.State,
	cfg EnqueueConfig,
	project, specReviewID, specPath, planRelPath, ticketsPath, profile, manifestSHA, specSHA, planSHA, ticketsSHA string,
) error {
	sr, ok := s.SpecReviews[specReviewID]
	if !ok || sr.ID == "" {
		return fault.New("SPEC_REVIEW_NOT_FOUND", "Referenced --spec-review-id does not exist in Book")
	}
	if sr.Project != project {
		return fault.New("SPEC_REVIEW_MISMATCH", "SpecReview belongs to a different project")
	}
	// Must point to the latest round of its CaseID.
	for _, other := range s.SpecReviews {
		if other.CaseID == sr.CaseID && other.Round > sr.Round {
			return enqueueFault("SPEC_REVIEW_SUPERSEDED", "SpecReview has been superseded by a newer round", enqueueSpecReviewLatestFix)
		}
	}
	if sr.Status != "pass" || sr.OpenFindings != 0 {
		return fault.New("SPEC_REVIEW_NOT_PASSED", "SpecReview must have status pass and zero open findings")
	}
	if sr.SpecPath != specPath || sr.Profile != profile || sr.TicketsPath != ticketsPath {
		return enqueueFault("SPEC_REVIEW_STALE", "Plan spec_path, tickets_path, or profile no longer matches SpecReview", enqueueSpecReviewStaleFix)
	}
	if sr.PlanPath != "" && sr.PlanPath != planRelPath {
		return enqueueFault("SPEC_REVIEW_STALE", "Plan path no longer matches SpecReview", enqueueSpecReviewStaleFix)
	}
	if sr.ManifestSHA256 == "" || sr.ManifestSHA256 != manifestSHA {
		return enqueueFault("SPEC_REVIEW_STALE", "Recomputed ManifestSHA256 does not match SpecReview", enqueueSpecReviewStaleFix)
	}
	if sr.SpecSHA256 != specSHA || sr.PlanSHA256 != planSHA || sr.TicketsSHA256 != ticketsSHA {
		return enqueueFault("SPEC_REVIEW_STALE", "Recomputed artifact SHA-256 hashes do not match SpecReview", enqueueSpecReviewStaleFix)
	}
	if err := verifyPermanentReport(cfg.StoreDir, cfg.AllowTempStoreTest, sr); err != nil {
		var flt *fault.Fault
		if errors.As(err, &flt) && flt.Code == "SPEC_REVIEW_STALE" {
			return enqueueFault(flt.Code, flt.Detail, enqueueSpecReviewStaleFix)
		}
		return err
	}
	return nil
}

func verifyPermanentReport(storeDir string, allowTemp bool, sr book.SpecReview) error {
	var roots []string
	if strings.TrimSpace(storeDir) != "" {
		roots = []string{storeDir}
	} else {
		roots = specreview.CandidateStoreDirs("")
	}
	_, err := specreview.ResolveReviewBundle(
		roots,
		allowTemp,
		sr.ReportRelPath,
		sr.ReportSHA256,
		sr.SpecSHA256,
		sr.PlanSHA256,
		sr.TicketsSHA256,
	)
	return err
}

func verifyUrgentDecisionState(s book.State, project, planID, decisionID string, now int64) (bool, error) {
	d, ok := s.Decisions[decisionID]
	if !ok || d.ID == "" {
		return false, enqueueFault("URGENT_DECISION_MISMATCH", "Urgent decision ID not found", enqueueUrgentDecisionFix)
	}
	revoked, expired, consumedBy := s.DecisionStatus(d.ID, now)
	if revoked {
		return false, enqueueFault("URGENT_DECISION_REVOKED", "Urgent decision has been revoked", enqueueUrgentDecisionFix)
	}
	if expired {
		return false, enqueueFault("URGENT_DECISION_EXPIRED", "Urgent decision has expired", enqueueUrgentDecisionFix)
	}
	if consumedBy != "" && consumedBy != planID {
		return false, enqueueFault("URGENT_DECISION_REUSED", "Urgent decision was already consumed by another plan", enqueueUrgentDecisionFix)
	}
	if d.Actor != "owner" || d.Kind != "urgent_fast_track" || d.Project != project || d.Ref != planID || d.Outcome != "approved" {
		return false, enqueueFault("URGENT_DECISION_MISMATCH", "Urgent decision must be an owner-approved urgent_fast_track decision matching project and plan_id", enqueueUrgentDecisionFix)
	}
	return consumedBy == "", nil
}

func verifyAndConsumeUrgentDecision(x *book.Tx, project, planID, decisionID string, now int64) error {
	needsConsume, err := verifyUrgentDecisionState(x.State, project, planID, decisionID, now)
	if err != nil {
		return err
	}
	if needsConsume {
		x.Put(book.Signal{
			ID:   book.DecisionConsumedSignalID(decisionID),
			Kind: book.SignalDecisionConsumed,
			Ref:  planID,
			At:   x.At,
		})
	}
	return nil
}

func enqueueSignalID(project, planID string) string {
	return "enqueue:" + project + ":" + planID
}

func buildIdempotentResult(
	s book.State,
	project string,
	plan EnqueuePlan,
	rec enqueueReceipt,
	specReviewID, fastTrackReason, urgentDecisionID string,
	fastTrack bool,
) EnqueueResult {
	summaries := make([]EnqueueTaskSummary, 0, len(rec.TaskRefs))
	for _, pair := range rec.TaskRefs {
		t := s.Tasks[pair.TaskID]
		summaries = append(summaries, taskToSummary(pair.IDRef, t))
	}
	return EnqueueResult{
		Idempotent:       true,
		Project:          project,
		PlanID:           plan.PlanID,
		Profile:          plan.Profile,
		RequestID:        rec.RequestID,
		SpecReviewID:     specReviewID,
		ManifestSHA256:   rec.Manifest,
		Digest:           rec.Digest,
		FastTrack:        fastTrack,
		FastTrackReason:  fastTrackReason,
		UrgentDecisionID: urgentDecisionID,
		Tasks:            summaries,
	}
}

func taskToSummary(idRef string, t book.Task) EnqueueTaskSummary {
	return EnqueueTaskSummary{
		IDRef:             idRef,
		TaskID:            t.ID,
		Title:             t.Title,
		Role:              t.Role,
		Status:            t.Status,
		Deps:              slices.Clone(t.Deps),
		AllowedPaths:      slices.Clone(t.AllowedPaths),
		Effort:            t.Effort,
		Priority:          t.Priority,
		Preferred:         t.Preferred,
		ReviewMode:        t.ReviewMode,
		RequireSpecReview: t.RequireSpecReview,
		SecurityAudit:     t.SecurityAudit,
		Simplify:          t.Simplify,
		Stage3Required:    t.Stage3Required,
		FastTrack:         t.FastTrack,
		UrgentIncident:    t.UrgentIncident,
	}
}

func nextRequestID(reqs map[string]book.Request) string {
	maxN := len(reqs)
	for id := range reqs {
		if strings.HasPrefix(id, "R") {
			if n, err := strconv.Atoi(strings.TrimPrefix(id, "R")); err == nil && n > maxN {
				maxN = n
			}
		}
	}
	return fmt.Sprintf("R%d", maxN+1)
}

func nextTaskSeqStart(tasks map[string]book.Task) int {
	maxN := len(tasks)
	for id := range tasks {
		if strings.HasPrefix(id, "T") {
			if n, err := strconv.Atoi(strings.TrimPrefix(id, "T")); err == nil && n > maxN {
				maxN = n
			}
		}
	}
	return maxN + 1
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum)
}
