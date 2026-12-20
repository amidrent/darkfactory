package engine

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"df3/internal/book"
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

const maxEnqueueFileBytes = 8 << 20 // 8 MiB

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
	Repo               string
	Branch             string
	Publish            bool
	Seats              []runtime.Seat
	RoleProviders      map[string][]string
	StoreDir           string
	AllowTempStoreTest bool
	Now                func() int64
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
	Deps           []string `json:"deps,omitempty"`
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

// Enqueue validates plan.json, verifies Stage 3 SpecReview manifest binding or fast-track
// policy + single-use urgent owner approval, enforces canonical idempotency, and atomically
// enqueues the ticket DAG into Book with Task.Stage3Required unconditionally true.
func Enqueue(cfg EnqueueConfig, req EnqueueRequest) (EnqueueResult, error) {
	if cfg.Book == nil {
		return EnqueueResult{}, fault.New("BOOK_REQUIRED", "Private Book handle is required")
	}
	project := strings.TrimSpace(cfg.Project)
	if project == "" {
		return EnqueueResult{}, fault.New("ENQUEUE_FLAGS", "Project ID is required")
	}
	realRepo, err := filepath.EvalSymlinks(cfg.Repo)
	if err != nil || !filepath.IsAbs(realRepo) {
		return EnqueueResult{}, fault.New("REPO_INVALID", "Enrolled repository path must exist and be absolute")
	}
	if st, err := os.Stat(realRepo); err != nil || !st.IsDir() {
		return EnqueueResult{}, fault.New("REPO_INVALID", "Enrolled repository path must be a directory")
	}
	if len(cfg.Seats) == 0 {
		return EnqueueResult{}, fault.New("PROJECT_SEATS", "Enrolled project must configure at least one seat")
	}
	baseBranch := cfg.Branch
	if baseBranch == "" {
		baseBranch = "main"
	}
	if baseBranch != "main" && baseBranch != "master" {
		return EnqueueResult{}, fault.New("PROJECT_BRANCH", "Enrolled base branch must be main or master")
	}

	reqSpecReviewID := strings.TrimSpace(req.SpecReviewID)
	reqFastTrackReason := strings.TrimSpace(req.FastTrackReason)
	reqUrgentID := strings.TrimSpace(req.UrgentDecisionID)
	reqRequestID := strings.TrimSpace(req.RequestID)
	reqPlanFile := strings.TrimSpace(req.PlanFile)

	if reqPlanFile == "" {
		return EnqueueResult{}, fault.New("ENQUEUE_FLAGS", "Supply --plan-file pointing to plan.json")
	}
	if req.FastTrack {
		if reqSpecReviewID != "" {
			return EnqueueResult{}, fault.New("ENQUEUE_MODE", "Cannot combine --fast-track with --spec-review-id")
		}
		if reqFastTrackReason == "" || !book.Clean(reqFastTrackReason) {
			return EnqueueResult{}, fault.New("FAST_TRACK_REASON", "Fast-track enqueue requires a clean non-empty --fast-track-reason")
		}
	} else {
		if reqSpecReviewID == "" {
			return EnqueueResult{}, fault.New("SPEC_REVIEW_REQUIRED", "Normal enqueue requires --spec-review-id")
		}
		if reqFastTrackReason != "" {
			return EnqueueResult{}, fault.New("ENQUEUE_MODE", "--fast-track-reason requires --fast-track")
		}
		if reqUrgentID != "" {
			return EnqueueResult{}, fault.New("ENQUEUE_MODE", "--urgent-decision-id requires --fast-track")
		}
	}

	planBytes, planRelPath, err := readPlanFile(realRepo, reqPlanFile, req.FastTrack)
	if err != nil {
		return EnqueueResult{}, err
	}
	// External fast-track plans have no repository path. Never disclose their directory.
	planLabel := cmp.Or(planRelPath, filepath.Base(reqPlanFile))
	if err := runtime.CheckDraftHygiene("HYGIENE_PLAN_DRAFT", planLabel, planBytes); err != nil {
		return EnqueueResult{}, err
	}
	plan, err := decodeStrictPlan(planBytes)
	if err != nil {
		return EnqueueResult{}, err
	}

	workerPool := workerEligibleSeats(cfg.Seats, cfg.RoleProviders)
	validated, err := validatePlan(project, plan, req.FastTrack, workerPool)
	if err != nil {
		return EnqueueResult{}, err
	}

	var specBytes, ticketsBytes []byte
	if !req.FastTrack {
		specBytes, err = readConfinedRepoFile(realRepo, validated.specPath, "SPEC_READ")
		if err != nil {
			return EnqueueResult{}, err
		}
		if err := runtime.CheckDraftHygiene("HYGIENE_PLAN_DRAFT", validated.specPath, specBytes); err != nil {
			return EnqueueResult{}, err
		}
	}
	if validated.ticketsPath != "" {
		ticketsBytes, err = readConfinedRepoFile(realRepo, validated.ticketsPath, "TICKETS_READ")
		if err != nil {
			return EnqueueResult{}, err
		}
		if err := runtime.CheckDraftHygiene("HYGIENE_PLAN_DRAFT", validated.ticketsPath, ticketsBytes); err != nil {
			return EnqueueResult{}, err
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
		return EnqueueResult{}, err
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}

	var result EnqueueResult
	err = cfg.Book.Change(0, "enqueue", func(x *book.Tx) error {
		if x.Projects[project].ID == "" {
			return fault.New("PROJECT_NOT_ENROLLED", "Project is not enrolled in Book")
		}

		// Check canonical idempotency first: identical digest returns existing DAG
		// without mutating Book; any differing parameter or manifest fails closed.
		sigID := enqueueSignalID(project, plan.PlanID)
		if existingSig, ok := x.Signals[sigID]; ok && existingSig.ID != "" {
			var rec enqueueReceipt
			if json.Unmarshal([]byte(existingSig.Ref), &rec) != nil || rec.Digest == "" {
				return fault.New("ENQUEUE_CONFLICT", "Existing enqueue receipt for plan_id is corrupt or conflicting")
			}
			if rec.Digest != digest || rec.Simplify != req.Simplify {
				return fault.New("ENQUEUE_CONFLICT", "Plan ID was already enqueued with different parameters, request-id, or manifest")
			}
			result = buildIdempotentResult(x.State, project, plan, rec, reqSpecReviewID, reqFastTrackReason, reqUrgentID, req.FastTrack)
			return nil
		}

		now := nowFn()

		if !req.FastTrack {
			if err := verifySpecReviewBinding(x.State, cfg, project, reqSpecReviewID, validated.specPath, planRelPath, validated.ticketsPath, plan.Profile, manifestSHA, specSHA, planSHA, ticketsSHA); err != nil {
				return err
			}
		} else if reqUrgentID != "" {
			if err := verifyAndConsumeUrgentDecision(x, project, plan.PlanID, reqUrgentID, now); err != nil {
				return err
			}
		}

		// Resolve or create book.Request.
		var requestID string
		if reqRequestID != "" {
			r, ok := x.Requests[reqRequestID]
			if !ok || r.ID == "" {
				return fault.New("REQUEST_NOT_FOUND", "Referenced --request-id does not exist in Book")
			}
			if r.Project != project {
				return fault.New("REQUEST_MISMATCH", "Referenced --request-id belongs to a different project")
			}
			if r.Status != "waiting_spec_review" && r.Status != "intake" {
				return fault.New("REQUEST_STATE", "Referenced --request-id must be in waiting_spec_review or intake state")
			}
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

			role := "worker"
			relState := "not_required"
			if singleTicket {
				if cfg.Publish {
					role = "release"
				}
				relState = "unverified"
			}

			status := "queued"
			if len(mappedDeps) > 0 {
				status = "waiting_deps"
			}

			// Mutually exclusive 6-row Stage 5 review matrix (spec §2.4):
			// FastTrack -> 5A No; non-FastTrack hardened/dual/single/release -> 5A Required.
			requireSpecReview := false
			if !req.FastTrack {
				if plan.Profile == book.ProfileHardened || tk.ReviewMode == "dual" || singleTicket || role == "release" {
					requireSpecReview = true
				}
			}

			// Per D-137, SecurityAudit is strictly opt-in via explicit ticket metadata (or offensive harness paths checked by IsSecurityAudit), NOT auto-set on ProfileHardened.
			secAudit := tk.SecurityAudit
			urgentIncident := req.FastTrack && reqUrgentID != ""
			simplify := req.Simplify || !req.FastTrack && book.DefaultSimplify(plan.Profile)
			if override := cmp.Or(tk.Simplify, plan.Simplify); override != nil {
				simplify = *override
			}

			task := book.Task{
				ID:                taskID,
				Request:           requestID,
				Project:           project,
				Profile:           plan.Profile,
				Preferred:         pref,
				Title:             tk.Title,
				Role:              role,
				Effort:            eff,
				Status:            status,
				Release:           relState,
				Branch:            "df/" + taskID,
				SHA:               mainSHA,
				Deps:              mappedDeps,
				Priority:          tk.Priority,
				Max:               spec.MaxRework,
				Created:           x.At,
				SpecPath:          validated.specPath,
				PlanPath:          planRelPath,
				SpecReviewID:      reqSpecReviewID,
				ReviewMode:        tk.ReviewMode,
				DoD:               tk.DoD,
				UrgentDecisionID:  reqUrgentID,
				RequireSpecReview: requireSpecReview,
				SecurityAudit:     secAudit,
				Simplify:          simplify,
				FastTrack:         req.FastTrack,
				UrgentIncident:    urgentIncident,
				Stage3Required:    true, // Unconditionally true on every enqueued task (R5-03).
				AllowedPaths:      slices.Clone(tk.AllowedPaths),
			}
			x.Put(task)

			taskPairs = append(taskPairs, enqueueTaskPair{IDRef: tk.IDRef, TaskID: taskID})
			summaries = append(summaries, taskToSummary(tk.IDRef, task))
		}

		rec := enqueueReceipt{
			Digest:    digest,
			RequestID: requestID,
			PlanID:    plan.PlanID,
			Profile:   plan.Profile,
			Manifest:  manifestSHA,
			Simplify:  req.Simplify,
			TaskRefs:  taskPairs,
		}
		recBytes, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		x.Put(book.Signal{
			ID:   sigID,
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
			SpecReviewID:     reqSpecReviewID,
			ManifestSHA256:   manifestSHA,
			Digest:           digest,
			FastTrack:        req.FastTrack,
			FastTrackReason:  reqFastTrackReason,
			UrgentDecisionID: reqUrgentID,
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

func decodeStrictPlan(raw []byte) (EnqueuePlan, error) {
	if _, ok := strict.Object(raw); !ok {
		return EnqueuePlan{}, fault.New("PLAN_JSON", "Plan file must be an unambiguous JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var plan EnqueuePlan
	if err := dec.Decode(&plan); err != nil {
		return EnqueuePlan{}, fault.New("PLAN_JSON", "Plan JSON schema invalid or contains unknown fields")
	}
	if _, err := dec.Token(); err != io.EOF {
		return EnqueuePlan{}, fault.New("PLAN_JSON", "Plan JSON must contain exactly one object")
	}
	return plan, nil
}

func validatePlan(project string, plan EnqueuePlan, fastTrack bool, workerPool []runtime.Seat) (validatedPlan, error) {
	if !planIDPattern.MatchString(plan.PlanID) {
		return validatedPlan{}, fault.New("PLAN_ID", "plan_id must match ^[a-z0-9][a-z0-9_-]{1,63}$")
	}
	if plan.Project != project {
		return validatedPlan{}, fault.New("PLAN_PROJECT_MISMATCH", "plan.project must match --project")
	}
	if !book.ValidProfile(plan.Profile) {
		return validatedPlan{}, fault.New("PLAN_PROFILE", "plan.profile must be quick, feature, hardened, or research")
	}
	spec, ok := book.LookupProfile(plan.Profile)
	if !ok {
		return validatedPlan{}, fault.New("PLAN_PROFILE", "Unknown execution profile")
	}
	if !book.Clean(plan.Outcome) {
		return validatedPlan{}, fault.New("PLAN_OUTCOME", "plan.outcome must be non-empty and clean")
	}

	var cleanSpec string
	if fastTrack {
		if strings.TrimSpace(plan.SpecPath) != "" {
			return validatedPlan{}, fault.New("FAST_TRACK_SPEC_FORBIDDEN", "Fast-track plan must not specify spec_path")
		}
		if plan.Profile == book.ProfileHardened {
			return validatedPlan{}, fault.New("FAST_TRACK_HARDENED", "Hardened profile cannot use --fast-track")
		}
	} else {
		c, ok := book.CleanRepoRelPath(plan.SpecPath)
		if !ok {
			return validatedPlan{}, fault.New("PLAN_SPEC_PATH", "plan.spec_path must be a clean repo-relative path")
		}
		cleanSpec = c
	}

	var cleanTickets string
	if strings.TrimSpace(plan.TicketsPath) != "" {
		c, ok := book.CleanRepoRelPath(plan.TicketsPath)
		if !ok {
			return validatedPlan{}, fault.New("PLAN_TICKETS_PATH", "plan.tickets_path must be a clean repo-relative path")
		}
		cleanTickets = c
	}

	if len(plan.Tickets) < 1 || len(plan.Tickets) > 25 {
		return validatedPlan{}, fault.New("PLAN_TICKETS", "plan.tickets must contain between 1 and 25 tickets")
	}
	if fastTrack && len(plan.Tickets) != 1 {
		return validatedPlan{}, fault.New("FAST_TRACK_TICKETS", "Fast-track plan must contain exactly 1 ticket")
	}

	idToIdx := make(map[string]int, len(plan.Tickets))
	efforts := make([]string, len(plan.Tickets))
	preferred := make([]string, len(plan.Tickets))

	for i, tk := range plan.Tickets {
		if !idRefPattern.MatchString(tk.IDRef) || !book.Clean(tk.IDRef) {
			return validatedPlan{}, fault.New("PLAN_ID_REF", "Ticket id_ref must be a clean identifier")
		}
		if _, dup := idToIdx[tk.IDRef]; dup {
			return validatedPlan{}, fault.New("PLAN_ID_REF", "Duplicate ticket id_ref: "+tk.IDRef)
		}
		idToIdx[tk.IDRef] = i

		if !book.Clean(tk.Title) || !runtime.ModelsAllowed(tk.Title) {
			return validatedPlan{}, fault.New("PLAN_TITLE", "Ticket title must be clean and must not reference retired models")
		}
		if !book.Clean(tk.DoD) {
			return validatedPlan{}, fault.New("PLAN_DOD", "Ticket dod must be non-empty and clean")
		}
		if len(tk.AllowedPaths) == 0 {
			return validatedPlan{}, fault.New("PLAN_ALLOWED_PATHS", "Ticket allowed_paths must be non-empty")
		}
		for _, ap := range tk.AllowedPaths {
			if !validAllowedPath(ap) {
				return validatedPlan{}, fault.New("PLAN_ALLOWED_PATHS", "Ticket allowed_paths entries must be clean repo-relative paths without leading slash or ..")
			}
		}
		if tk.Priority < 1 || tk.Priority > 5 {
			return validatedPlan{}, fault.New("PLAN_PRIORITY", "Ticket priority must be between 1 and 5")
		}
		if tk.Exception != "" && (!book.Clean(tk.Exception) || !runtime.ModelsAllowed(tk.Exception)) {
			return validatedPlan{}, fault.New("PLAN_EFFORT", "Ticket exception must be clean and must not reference retired models")
		}
		eff, err := runtime.PlanEffort(runtime.Step{
			Title:      tk.Title,
			Stack:      tk.Stack,
			Field:      tk.Field,
			NewService: tk.NewService,
			Exception:  tk.Exception,
		})
		if err != nil {
			return validatedPlan{}, fault.New("PLAN_EFFORT", "Ticket stack, field, new_service, or ML_DSP_EXCEPTION failed runtime.PlanEffort validation")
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
				return validatedPlan{}, fault.New("PLAN_MODEL", "Ticket preferred_model must match an enrolled worker-eligible seat")
			}
			preferred[i] = matched
		}

		if tk.ReviewMode != "" && tk.ReviewMode != "code_only" && tk.ReviewMode != "dual" {
			return validatedPlan{}, fault.New("PLAN_REVIEW_MODE", "Ticket review_mode must be empty, code_only, or dual")
		}
		if fastTrack && tk.ReviewMode == "dual" {
			return validatedPlan{}, fault.New("FAST_TRACK_DUAL", "Fast-track ticket cannot use review_mode dual")
		}
	}

	// Validate deps (no duplicates, no unknown IDs, no self-dep) and run Kahn's
	// topological sort for cycle detection.
	inDegree := make([]int, len(plan.Tickets))
	dependents := make([][]int, len(plan.Tickets))
	for i, tk := range plan.Tickets {
		seenDep := make(map[string]bool, len(tk.Deps))
		for _, dep := range tk.Deps {
			if seenDep[dep] {
				return validatedPlan{}, fault.New("PLAN_DEPS", "Duplicate dependency "+dep+" on ticket "+tk.IDRef)
			}
			seenDep[dep] = true
			if dep == tk.IDRef {
				return validatedPlan{}, fault.New("PLAN_CYCLE", "Ticket "+tk.IDRef+" cannot depend on itself")
			}
			depIdx, ok := idToIdx[dep]
			if !ok {
				return validatedPlan{}, fault.New("PLAN_DEPS", "Unknown dependency "+dep+" on ticket "+tk.IDRef)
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
		return validatedPlan{}, fault.New("PLAN_CYCLE", "Ticket dependency graph contains a cycle")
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
			return fault.New("SPEC_REVIEW_SUPERSEDED", "SpecReview has been superseded by a newer round")
		}
	}
	if sr.Status != "pass" || sr.OpenFindings != 0 {
		return fault.New("SPEC_REVIEW_NOT_PASSED", "SpecReview must have status pass and zero open findings")
	}
	if sr.SpecPath != specPath || sr.Profile != profile || sr.TicketsPath != ticketsPath {
		return fault.New("SPEC_REVIEW_STALE", "Plan spec_path, tickets_path, or profile no longer matches SpecReview")
	}
	if sr.PlanPath != "" && sr.PlanPath != planRelPath {
		return fault.New("SPEC_REVIEW_STALE", "Plan path no longer matches SpecReview")
	}
	if sr.ManifestSHA256 == "" || sr.ManifestSHA256 != manifestSHA {
		return fault.New("SPEC_REVIEW_STALE", "Recomputed ManifestSHA256 does not match SpecReview")
	}
	if sr.SpecSHA256 != specSHA || sr.PlanSHA256 != planSHA || sr.TicketsSHA256 != ticketsSHA {
		return fault.New("SPEC_REVIEW_STALE", "Recomputed artifact SHA-256 hashes do not match SpecReview")
	}
	if err := verifyPermanentReport(cfg.StoreDir, cfg.AllowTempStoreTest, sr); err != nil {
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

func verifyAndConsumeUrgentDecision(x *book.Tx, project, planID, decisionID string, now int64) error {
	d, ok := x.Decisions[decisionID]
	if !ok || d.ID == "" {
		return fault.New("URGENT_DECISION_MISMATCH", "Urgent decision ID not found")
	}
	revoked, expired, consumedBy := x.DecisionStatus(d.ID, now)
	if revoked {
		return fault.New("URGENT_DECISION_REVOKED", "Urgent decision has been revoked")
	}
	if expired {
		return fault.New("URGENT_DECISION_EXPIRED", "Urgent decision has expired")
	}
	if consumedBy != "" && consumedBy != planID {
		return fault.New("URGENT_DECISION_REUSED", "Urgent decision was already consumed by another plan")
	}
	if d.Actor != "owner" || d.Kind != "urgent_fast_track" || d.Project != project || d.Ref != planID || d.Outcome != "approved" {
		return fault.New("URGENT_DECISION_MISMATCH", "Urgent decision must be an owner-approved urgent_fast_track decision matching project and plan_id")
	}
	if consumedBy == "" {
		x.Put(book.Signal{
			ID:   book.DecisionConsumedSignalID(d.ID),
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
