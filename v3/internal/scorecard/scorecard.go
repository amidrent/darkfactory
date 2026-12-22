// Package scorecard computes deterministic, read-only model performance and
// telemetry rollups from a Darkfactory Book snapshot.
package scorecard

import (
	"cmp"
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/notify"
	"df3/internal/release"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

// Window identifies a supported scorecard lookback window.
type Window string

const (
	Window24h Window = "24h"
	Window7d  Window = "7d"
	Window30d Window = "30d"
	WindowAll Window = "all"

	duration24h int64 = 86_400_000
	duration7d  int64 = 604_800_000
	duration30d int64 = 2_592_000_000
)

// ErrInvalidWindow is returned when an unsupported window parameter is supplied.
var ErrInvalidWindow = fault.New("INVALID_WINDOW", "Use window 24h, 7d, 30d, or all")

// ParseWindow validates a scorecard window string. Empty or unknown values fail closed.
func ParseWindow(raw string) (Window, error) {
	switch Window(raw) {
	case Window24h:
		return Window24h, nil
	case Window7d:
		return Window7d, nil
	case Window30d:
		return Window30d, nil
	case WindowAll:
		return WindowAll, nil
	default:
		return "", ErrInvalidWindow
	}
}

// WindowStart computes the inclusive lower timestamp bound (Unix ms) for window at atMs.
func WindowStart(window Window, atMs int64) (int64, error) {
	switch window {
	case Window24h:
		return atMs - duration24h, nil
	case Window7d:
		return atMs - duration7d, nil
	case Window30d:
		return atMs - duration30d, nil
	case WindowAll:
		return 0, nil
	default:
		return 0, ErrInvalidWindow
	}
}

// Report is the canonical JSON schema emitted by GET /api/scorecard and dfc scorecard --json.
type Report struct {
	Window     Window        `json:"window"`
	AtMs       int64         `json:"at_ms"`
	FromMs     int64         `json:"from_ms"`
	Summary    WindowSummary `json:"summary"`
	Summary24h WindowSummary `json:"summary_24h"`
	Summary7d  WindowSummary `json:"summary_7d"`
	Models     []ModelRow    `json:"models"`
	Project    string        `json:"project,omitempty"`
	FinOps     FinOps        `json:"finops"`
}

// Telemetry counts closed runs, not tasks. Each sum covers exactly its own
// known runs; total_runs - known_*_runs is the corresponding measurement gap.
// A nil sum means no observations, never a measured zero.
type Telemetry struct {
	TotalRuns       int    `json:"total_runs"`
	KnownTokenRuns  int    `json:"known_token_runs"`
	KnownCacheRuns  int    `json:"known_cache_runs"`
	KnownCostRuns   int    `json:"known_cost_runs"`
	KnownChargeRuns int    `json:"known_charge_runs"`
	TokensIn        *int64 `json:"tokens_in"`
	TokensOut       *int64 `json:"tokens_out"`
	CachedTokens    *int64 `json:"cached_tokens"`
	CostMicro       *int64 `json:"cost_micro"`
	ChargeMicro     *int64 `json:"charge_micro"`
}

// WindowSummary and ModelRow are code-only, even in a unified scorecard.
type WindowSummary struct {
	AcceptedInBook          int      `json:"accepted_in_book"`
	IntermediateWorkersDone int      `json:"intermediate_workers_done"`
	Published               int      `json:"published"`
	AttributedTerminal      int      `json:"attributed_terminal"`
	Unattributed            int      `json:"unattributed"`
	DoneFirstPass           int      `json:"done_first_pass"`
	Reworked                int      `json:"reworked"`
	FailedWithoutRework     int      `json:"failed_without_rework"`
	Stopped                 int      `json:"stopped"`
	FirstPassRate           *float64 `json:"first_pass_rate"`
	ReworkRate              *float64 `json:"rework_rate"`
	FailedWithoutReworkRate *float64 `json:"failed_without_rework_rate"`
	StoppedRate             *float64 `json:"stopped_rate"`
	Telemetry
}

// ModelRow holds per-role scorecard buckets for a single (provider, family, model) tuple.
type ModelRow struct {
	Provider   string       `json:"provider"`
	Family     string       `json:"family"`
	Model      string       `json:"model"`
	Worker     WorkerBucket `json:"worker"`
	Critic     ReviewBucket `json:"critic"`
	SpecCritic ReviewBucket `json:"spec_critic"`
	Arbiter    ReviewBucket `json:"arbiter"`
}

// WorkerBucket holds worker outcome and telemetry fields for a model.
type WorkerBucket struct {
	AttributedTerminal      int      `json:"attributed_terminal"`
	DoneFirstPass           int      `json:"done_first_pass"`
	Reworked                int      `json:"reworked"`
	FailedWithoutRework     int      `json:"failed_without_rework"`
	Stopped                 int      `json:"stopped"`
	FirstPassRate           *float64 `json:"first_pass_rate"`
	ReworkRate              *float64 `json:"rework_rate"`
	FailedWithoutReworkRate *float64 `json:"failed_without_rework_rate"`
	StoppedRate             *float64 `json:"stopped_rate"`
	Telemetry
}

// ReviewBucket holds non-punitive reviewer/arbiter fields for a model.
type ReviewBucket struct {
	Telemetry
	OkRuns              int      `json:"ok_runs"`
	ApproveCount        int      `json:"approve_count"`
	RequestChangesCount int      `json:"request_changes_count"`
	DeadlockCount       int      `json:"deadlock_count"`
	ErrorRuns           int      `json:"error_runs"`
	ApproveRate         *float64 `json:"approve_rate"`
	RequestChangesRate  *float64 `json:"request_changes_rate"`
	DeadlockRate        *float64 `json:"deadlock_rate"`
	ErrorRate           *float64 `json:"error_rate"`
}

type modelKey struct {
	provider string
	family   string
	model    string
}

// RunUsage projects one validated Book fact. Legacy integers without presence
// bits are not measurements. Cost never supplies a missing incremental charge.
func RunUsage(r book.Run) Telemetry {
	return usage(r.TokensKnown, r.TokensIn, r.TokensOut, r.CacheKnown, r.CachedTokens,
		r.CostKnown, r.CostMicro, r.ChargeKnown, r.ChargeMicro)
}

// TrackUsage applies the same presence rules without converting a track to a code run.
func TrackUsage(r book.TrackRun) Telemetry {
	return usage(r.TokensKnown, r.TokensIn, r.TokensOut, r.CacheKnown, r.CachedTokens,
		r.CostKnown, r.CostMicro, r.ChargeKnown, r.ChargeMicro)
}

func usage(tokens bool, in, out int, cache bool, cached int, cost bool, micro int, charge bool, charged int) Telemetry {
	u := Telemetry{TotalRuns: 1}
	if tokens && in >= 0 && out >= 0 {
		u.KnownTokenRuns, u.TokensIn, u.TokensOut = 1, new(int64(in)), new(int64(out))
		if cache && cached >= 0 && cached <= in {
			u.KnownCacheRuns, u.CachedTokens = 1, new(int64(cached))
		}
	}
	if cost && micro >= 0 {
		u.KnownCostRuns, u.CostMicro = 1, new(int64(micro))
	}
	if charge && charged >= 0 {
		u.KnownChargeRuns, u.ChargeMicro = 1, new(int64(charged))
	}
	return u
}

type telemetryAcc struct {
	Telemetry
	overflow bool
}

func (a *telemetryAcc) add(u Telemetry) {
	a.TotalRuns += u.TotalRuns
	a.KnownTokenRuns += u.KnownTokenRuns
	a.KnownCacheRuns += u.KnownCacheRuns
	a.KnownCostRuns += u.KnownCostRuns
	a.KnownChargeRuns += u.KnownChargeRuns
	add := func(dst **int64, value *int64) {
		if value == nil {
			return
		}
		if *dst == nil {
			*dst = new(int64)
		}
		if *value > math.MaxInt64-**dst {
			a.overflow = true
			return
		}
		**dst += *value
	}
	add(&a.TokensIn, u.TokensIn)
	add(&a.TokensOut, u.TokensOut)
	add(&a.CachedTokens, u.CachedTokens)
	add(&a.CostMicro, u.CostMicro)
	add(&a.ChargeMicro, u.ChargeMicro)
}

var errOverflow = fault.New("SCORECARD_OVERFLOW", "Measurement sum exceeds the reporting range")

// FinOps is separate from role attribution, throughput and proof evaluation.
// Series contains only observed UTC buckets, in chronological order.
type FinOps struct {
	Code     FinOpsBucket  `json:"code"`
	Track    FinOpsBucket  `json:"track"`
	Combined FinOpsBucket  `json:"combined"`
	Series   []SeriesPoint `json:"series"`
}

type SeriesPoint struct {
	AtMs int64 `json:"at_ms"`
	Telemetry
}

type FinOpsBucket struct {
	Telemetry
	UnresolvedRuns int          `json:"unresolved_runs"`
	Groups         []UsageGroup `json:"groups"`
}

// Empty project identifies unbound legacy code runs only in the global view.
// The track breakdown also splits by kind; combined merges both sources.
type Dimensions struct {
	Project  string `json:"project"`
	Provider string `json:"provider"`
	Family   string `json:"family"`
	Model    string `json:"model"`
	Kind     string `json:"kind,omitempty"`
}

type UsageGroup struct {
	Dimensions
	Telemetry
	UnresolvedRuns int `json:"unresolved_runs"`
}

type groupAcc struct {
	telemetryAcc
	unresolved int
}

type bucketAcc struct {
	groupAcc
	groups map[Dimensions]*groupAcc
}

func (b *bucketAcc) add(key Dimensions, u Telemetry, unresolved bool) {
	if b.groups == nil {
		b.groups = make(map[Dimensions]*groupAcc)
	}
	g := b.groups[key]
	if g == nil {
		g = &groupAcc{}
		b.groups[key] = g
	}
	g.add(u)
	b.telemetryAcc.add(u)
	if unresolved {
		g.unresolved++
		b.unresolved++
	}
}

func (b bucketAcc) build() FinOpsBucket {
	groups := make([]UsageGroup, 0, len(b.groups))
	for k, g := range b.groups {
		groups = append(groups, UsageGroup{k, g.Telemetry, g.unresolved})
	}
	slices.SortFunc(groups, func(a, b UsageGroup) int {
		return cmp.Or(strings.Compare(a.Project, b.Project), strings.Compare(a.Kind, b.Kind),
			strings.Compare(a.Provider, b.Provider), strings.Compare(a.Family, b.Family), strings.Compare(a.Model, b.Model))
	})
	return FinOpsBucket{b.Telemetry, b.unresolved, groups}
}

func bucketStart(window Window, end int64) int64 {
	t := time.UnixMilli(end).UTC()
	switch window {
	case Window24h:
		return t.Truncate(time.Hour).UnixMilli()
	case WindowAll:
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	default:
		return t.Truncate(24 * time.Hour).UnixMilli()
	}
}

type finOpsAcc struct {
	window                Window
	code, track, combined bucketAcc
	series                map[int64]*telemetryAcc
}

func (a *finOpsAcc) add(bucket *bucketAcc, key Dimensions, end int64, u Telemetry, unresolved bool) {
	bucket.add(key, u, unresolved)
	key.Kind = ""
	a.combined.add(key, u, unresolved)
	start := bucketStart(a.window, end)
	if a.series[start] == nil {
		a.series[start] = &telemetryAcc{}
	}
	a.series[start].add(u)
}

func (a finOpsAcc) build() FinOps {
	series := make([]SeriesPoint, 0, len(a.series))
	for _, at := range slices.Sorted(maps.Keys(a.series)) {
		series = append(series, SeriesPoint{at, a.series[at].Telemetry})
	}
	return FinOps{a.code.build(), a.track.build(), a.combined.build(), series}
}

type outcomeAcc struct {
	attributedTerminal  int
	doneFirstPass       int
	reworked            int
	failedWithoutRework int
	stopped             int
}

func (o *outcomeAcc) add(t book.Task) {
	o.attributedTerminal++
	if t.Status == "done" && t.Rework == 0 {
		o.doneFirstPass++
	}
	if t.Rework > 0 {
		o.reworked++
	}
	if t.Status == "failed" && t.Rework == 0 {
		o.failedWithoutRework++
	}
	if t.Status == "stopped" {
		o.stopped++
	}
}

func ratioPtr(num, denom int) *float64 {
	if denom == 0 {
		return nil
	}
	v := float64(num) / float64(denom)
	return &v
}

type reviewAcc struct {
	tel                 telemetryAcc
	okRuns              int
	approveCount        int
	requestChangesCount int
	deadlockCount       int
	errorRuns           int
}

func (a *reviewAcc) add(r book.Run, usage Telemetry) {
	a.tel.add(usage)
	if r.Status == "ok" {
		a.okRuns++
		switch r.Verdict {
		case "APPROVE":
			a.approveCount++
		case "REQUEST_CHANGES":
			a.requestChangesCount++
		case "DEADLOCK":
			a.deadlockCount++
		}
		return
	}
	a.errorRuns++
}

func (a reviewAcc) build() ReviewBucket {
	return ReviewBucket{
		Telemetry:           a.tel.Telemetry,
		OkRuns:              a.okRuns,
		ApproveCount:        a.approveCount,
		RequestChangesCount: a.requestChangesCount,
		DeadlockCount:       a.deadlockCount,
		ErrorRuns:           a.errorRuns,
		ApproveRate:         ratioPtr(a.approveCount, a.okRuns),
		RequestChangesRate:  ratioPtr(a.requestChangesCount, a.okRuns),
		DeadlockRate:        ratioPtr(a.deadlockCount, a.okRuns),
		ErrorRate:           ratioPtr(a.errorRuns, a.tel.TotalRuns),
	}
}

type modelAcc struct {
	key        modelKey
	workerOut  outcomeAcc
	workerTel  telemetryAcc
	critic     reviewAcc
	specCritic reviewAcc
	arbiter    reviewAcc
}

func (m *modelAcc) build() ModelRow {
	return ModelRow{
		Provider: m.key.provider,
		Family:   m.key.family,
		Model:    m.key.model,
		Worker: WorkerBucket{
			AttributedTerminal:      m.workerOut.attributedTerminal,
			DoneFirstPass:           m.workerOut.doneFirstPass,
			Reworked:                m.workerOut.reworked,
			FailedWithoutRework:     m.workerOut.failedWithoutRework,
			Stopped:                 m.workerOut.stopped,
			FirstPassRate:           ratioPtr(m.workerOut.doneFirstPass, m.workerOut.attributedTerminal),
			ReworkRate:              ratioPtr(m.workerOut.reworked, m.workerOut.attributedTerminal),
			FailedWithoutReworkRate: ratioPtr(m.workerOut.failedWithoutRework, m.workerOut.attributedTerminal),
			StoppedRate:             ratioPtr(m.workerOut.stopped, m.workerOut.attributedTerminal),
			Telemetry:               m.workerTel.Telemetry,
		},
		Critic:     m.critic.build(),
		SpecCritic: m.specCritic.build(),
		Arbiter:    m.arbiter.build(),
	}
}

func isTerminalStatus(status string) bool {
	return status == "done" || status == "failed" || status == "stopped"
}

// isModelRowRole reports whether role belongs in per-model ModelRow buckets.
// WindowSummary aggregates all completed runs in [from_ms, at_ms] regardless of role.
func isModelRowRole(role string) bool {
	switch role {
	case "worker", "critic", "spec_critic", "arbiter":
		return true
	default:
		return false
	}
}

func earlierRun(a, b book.Run) bool {
	if a.Start > 0 && b.Start > 0 && a.Start != b.Start {
		return a.Start < b.Start
	}
	if a.End != b.End {
		return a.End < b.End
	}
	if a.Start != b.Start {
		return a.Start < b.Start
	}
	if a.Attempt != b.Attempt {
		return a.Attempt < b.Attempt
	}
	return a.ID < b.ID
}

// RunProjects binds taskless Stage 3 panel runs to their actual project via
// the recorded review. Ambiguous or missing bindings stay global only.
func RunProjects(state book.State) map[string]string {
	projects := make(map[string]string, len(state.Runs))
	for id, r := range state.Runs {
		if r.Task != "" {
			projects[id] = state.Tasks[r.Task].Project
		}
	}
	bind := func(id, project string) {
		r := state.Runs[id]
		if id == "" || r.Role != "spec_review" || r.Task != "" {
			return
		}
		if prev, ok := projects[id]; ok && prev != project {
			project = ""
		}
		projects[id] = project
	}
	for _, sr := range state.SpecReviews {
		bind(sr.RunID, sr.Project)
		for _, m := range sr.Members {
			bind(m.RunID, sr.Project)
		}
	}
	return projects
}

type stateIndex struct {
	project          string
	runProjects      map[string]string
	latestTermAt     map[string]int64
	firstPassAuthor  map[string]modelKey
	greenProofTasks  map[string]bool
	verifiedProofAts []int64
}

func buildIndex(state book.State, atMs int64, project string) stateIndex {
	latestTermAt := make(map[string]int64, len(state.Tasks))
	for _, tr := range state.Changes {
		if !isTerminalStatus(tr.Status) {
			continue
		}
		if prev, ok := latestTermAt[tr.ID]; !ok || tr.At >= prev {
			latestTermAt[tr.ID] = tr.At
		}
	}

	earliestWorker := make(map[string]book.Run)
	for _, r := range state.Runs {
		if r.Task == "" || r.Role != "worker" || r.Status != "ok" || r.Verdict != "DONE" || r.End <= 0 || r.End > atMs {
			continue
		}
		if r.Provider == "" && r.Model == "" {
			continue
		}
		if prev, ok := earliestWorker[r.Task]; !ok || earlierRun(r, prev) {
			earliestWorker[r.Task] = r
		}
	}
	firstPassAuthor := make(map[string]modelKey, len(earliestWorker))
	for taskID, r := range earliestWorker {
		firstPassAuthor[taskID] = modelKey{
			provider: r.Provider,
			family:   r.Family,
			model:    r.Model,
		}
	}

	greenProofTasks := make(map[string]bool)
	var verifiedProofAts []int64
	for _, p := range state.Proofs {
		if project != "" && state.Tasks[p.Task].Project != project {
			continue
		}
		if p.At > 0 && release.Verified(state, p) {
			verifiedProofAts = append(verifiedProofAts, p.At)
		}
		if p.At > 0 && p.At > atMs {
			continue
		}
		if p.Task == "" {
			continue
		}
		t, ok := state.Tasks[p.Task]
		if !ok || t.Status != "done" || p.SHA != t.SHA {
			continue
		}
		if release.Green(state, p) {
			greenProofTasks[t.ID] = true
		}
	}

	return stateIndex{
		project:          project,
		runProjects:      RunProjects(state),
		latestTermAt:     latestTermAt,
		firstPassAuthor:  firstPassAuthor,
		greenProofTasks:  greenProofTasks,
		verifiedProofAts: verifiedProofAts,
	}
}

func computeWindow(state book.State, idx stateIndex, fromMs, atMs int64, fin *finOpsAcc) (WindowSummary, []ModelRow, error) {
	var (
		acceptedInBook          int
		intermediateWorkersDone int
		published               int
		unattributed            int
		sumOut                  outcomeAcc
		sumTel                  telemetryAcc
		byModel                 map[modelKey]*modelAcc
	)
	if fin != nil {
		byModel = make(map[modelKey]*modelAcc)
	}
	getModel := func(k modelKey) *modelAcc {
		acc, ok := byModel[k]
		if !ok {
			acc = &modelAcc{key: k}
			byModel[k] = acc
		}
		return acc
	}

	for id, r := range state.Runs {
		if r.End <= 0 || r.End < fromMs || r.End > atMs {
			continue
		}
		project := idx.runProjects[id]
		if idx.project != "" && project != idx.project {
			continue
		}
		u := RunUsage(r)
		sumTel.add(u)
		if fin == nil {
			continue
		}
		fin.add(&fin.code, Dimensions{project, r.Provider, r.Family, r.Model, ""}, r.End, u, false)
		if !isModelRowRole(r.Role) || (r.Provider == "" && r.Model == "") {
			continue
		}
		acc := getModel(modelKey{
			provider: r.Provider,
			family:   r.Family,
			model:    r.Model,
		})
		switch r.Role {
		case "worker":
			acc.workerTel.add(u)
		case "critic":
			acc.critic.add(r, u)
		case "spec_critic":
			acc.specCritic.add(r, u)
		case "arbiter":
			acc.arbiter.add(r, u)
		}
	}

	for id, t := range state.Tasks {
		if idx.project != "" && t.Project != idx.project || !isTerminalStatus(t.Status) {
			continue
		}
		termAt, ok := idx.latestTermAt[id]
		if !ok || termAt <= 0 || termAt < fromMs || termAt > atMs {
			continue
		}
		if t.Status == "done" {
			if idx.greenProofTasks[id] {
				acceptedInBook++
			} else if t.Role == "worker" {
				intermediateWorkersDone++
			}
		}
		author, attributed := idx.firstPassAuthor[id]
		if !attributed {
			unattributed++
			continue
		}
		sumOut.add(t)
		if fin != nil {
			getModel(author).workerOut.add(t)
		}
	}

	for _, pAt := range idx.verifiedProofAts {
		if pAt >= fromMs && pAt <= atMs {
			published++
		}
	}

	if sumTel.overflow {
		return WindowSummary{}, nil, errOverflow
	}
	summary := WindowSummary{
		AcceptedInBook:          acceptedInBook,
		IntermediateWorkersDone: intermediateWorkersDone,
		Published:               published,
		AttributedTerminal:      sumOut.attributedTerminal,
		Unattributed:            unattributed,
		DoneFirstPass:           sumOut.doneFirstPass,
		Reworked:                sumOut.reworked,
		FailedWithoutRework:     sumOut.failedWithoutRework,
		Stopped:                 sumOut.stopped,
		FirstPassRate:           ratioPtr(sumOut.doneFirstPass, sumOut.attributedTerminal),
		ReworkRate:              ratioPtr(sumOut.reworked, sumOut.attributedTerminal),
		FailedWithoutReworkRate: ratioPtr(sumOut.failedWithoutRework, sumOut.attributedTerminal),
		StoppedRate:             ratioPtr(sumOut.stopped, sumOut.attributedTerminal),
		Telemetry:               sumTel.Telemetry,
	}

	if fin == nil {
		return summary, nil, nil
	}

	models := make([]ModelRow, 0, len(byModel))
	for _, acc := range byModel {
		models = append(models, acc.build())
	}
	slices.SortFunc(models, func(a, b ModelRow) int {
		if a.Provider != b.Provider {
			return strings.Compare(a.Provider, b.Provider)
		}
		if a.Model != b.Model {
			return strings.Compare(a.Model, b.Model)
		}
		return strings.Compare(a.Family, b.Family)
	})
	return summary, models, nil
}

// Compute computes the full Model Scorecard report for state at timestamp atMs
// (Unix milliseconds) for the requested window, always including 24h and 7d summaries.
func Compute(state book.State, window Window, atMs int64) (Report, error) {
	return ComputeProject(state, window, atMs, "")
}

var ErrInvalidProject = fault.New("INVALID_PROJECT", "Select an enrolled project")

// ComputeProject scopes all denominators to one enrolled project. An empty
// project selects the portfolio. Proof checks always use the intact snapshot.
func ComputeProject(state book.State, window Window, atMs int64, project string) (Report, error) {
	fromMs, err := WindowStart(window, atMs)
	if err != nil {
		return Report{}, err
	}
	if project != "" && state.Projects[project].ID != project {
		return Report{}, ErrInvalidProject
	}
	idx := buildIndex(state, atMs, project)
	fin := finOpsAcc{window: window, series: make(map[int64]*telemetryAcc)}
	summary, models, err := computeWindow(state, idx, fromMs, atMs, &fin)
	if err != nil {
		return Report{}, err
	}
	summary24h, _, err := computeWindow(state, idx, atMs-duration24h, atMs, nil)
	if err != nil {
		return Report{}, err
	}
	summary7d, _, err := computeWindow(state, idx, atMs-duration7d, atMs, nil)
	if err != nil {
		return Report{}, err
	}
	// A terminal unknown can carry measured usage, but is never a success.
	// Still-running invocations appear in status, not closed-run coverage.
	for _, r := range state.TrackRuns {
		if !r.Terminal() || r.End <= 0 || r.End < fromMs || r.End > atMs || project != "" && r.Project != project {
			continue
		}
		fin.add(&fin.track, Dimensions{r.Project, r.Provider, r.Family, r.Model, r.Kind}, r.End, TrackUsage(r), r.Status == book.TrackStatusUnknown)
	}
	// Every group, role and point is a subset of a nonnegative window sum.
	if fin.combined.overflow {
		return Report{}, errOverflow
	}
	return Report{
		Project:    project,
		FinOps:     fin.build(),
		Window:     window,
		AtMs:       atMs,
		FromMs:     fromMs,
		Summary:    summary,
		Summary24h: summary24h,
		Summary7d:  summary7d,
		Models:     models,
	}, nil
}

// DefaultBookPath returns the default private live Book path under home.
func DefaultBookPath(home string) string {
	if strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "df3-live", "book.db")
}

// LoadReadOnly opens an existing 0600 Book through the shared verified current
// reader. A cold or changed file agrees with a strict reduction from genesis
// and a matching projection, preserving the canonical State including Changes.
func LoadReadOnly(ctx context.Context, file string) (book.State, error) {
	if strings.TrimSpace(file) == "" {
		return book.State{}, fault.New("SCORECARD_BOOK", "Supply an existing 0600 --book path")
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return book.State{}, fault.New("SCORECARD_BOOK", "Supply an existing 0600 --book path")
	}
	fi, err := os.Lstat(abs)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 {
		return book.State{}, fault.New("SCORECARD_BOOK", "Select an existing regular 0600 Book")
	}
	s, _, err := book.ReadCurrent(ctx, abs)
	if err != nil {
		if errors.Is(err, notify.ErrBookCorrupt) {
			return book.State{}, fault.New("SCORECARD_CHAIN", "The Book event chain is incomplete or corrupt")
		}
		if errors.Is(err, book.ErrDenied) {
			return book.State{}, fault.New("SCORECARD_BOOK", "Select an existing regular 0600 Book")
		}
		return book.State{}, fault.New("SCORECARD_READ", "Check ledger schema and WAL access")
	}
	return s, nil
}

// FormatText writes a concise human-readable scorecard summary and model table.
func FormatText(w io.Writer, rep Report) error {
	fromStr := time.UnixMilli(rep.FromMs).UTC().Format(time.RFC3339)
	if rep.Window == WindowAll {
		fromStr = "genesis"
	}
	atStr := time.UnixMilli(rep.AtMs).UTC().Format(time.RFC3339)

	s := rep.Summary
	if _, err := fmt.Fprintf(w, "Model Scorecard (window=%s, from=%s, at=%s)\n", rep.Window, fromStr, atStr); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Summary: accepted_in_book=%d intermediate_workers_done=%d published=%d attributed_terminal=%d unattributed=%d\n",
		s.AcceptedInBook, s.IntermediateWorkersDone, s.Published, s.AttributedTerminal, s.Unattributed); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Outcomes: done_first_pass=%d (%s) reworked=%d (%s) failed_without_rework=%d (%s) stopped=%d (%s)\n",
		s.DoneFirstPass, fmtPct(s.FirstPassRate),
		s.Reworked, fmtPct(s.ReworkRate),
		s.FailedWithoutRework, fmtPct(s.FailedWithoutReworkRate),
		s.Stopped, fmtPct(s.StoppedRate)); err != nil {
		return err
	}
	if rep.Project != "" {
		if _, err := fmt.Fprintf(w, "Project: %s\n", rep.Project); err != nil {
			return err
		}
	}
	for _, row := range []struct {
		name   string
		bucket FinOpsBucket
	}{{"code", rep.FinOps.Code}, {"track", rep.FinOps.Track}, {"combined", rep.FinOps.Combined}} {
		b := row.bucket
		if _, err := fmt.Fprintf(w, "FinOps %s: %s unresolved_runs=%d\n", row.name, fmtUsage(b.Telemetry), b.UnresolvedRuns); err != nil {
			return err
		}
	}
	for _, g := range rep.FinOps.Track.Groups {
		if _, err := fmt.Fprintf(w, "Track project=%s kind=%s provider=%s family=%s model=%s: %s unresolved_runs=%d\n",
			g.Project, g.Kind, g.Provider, g.Family, g.Model, fmtUsage(g.Telemetry), g.UnresolvedRuns); err != nil {
			return err
		}
	}
	if len(rep.Models) == 0 {
		_, err := fmt.Fprintln(w, "Models: none")
		return err
	}

	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "MODEL\tFAMILY\tW_TERM\tW_1ST\tW_RWK\tW_FAIL\tW_STOP\tW_RUNS\tCRITIC\tSPEC_CRITIC\tARBITER\tTOKENS\tCACHE\tCOST\tCHARGE"); err != nil {
		return err
	}
	for _, m := range rep.Models {
		var u telemetryAcc
		for _, bucket := range []Telemetry{m.Worker.Telemetry, m.Critic.Telemetry, m.SpecCritic.Telemetry, m.Arbiter.Telemetry} {
			u.add(bucket)
		}
		if u.overflow {
			return errOverflow
		}
		if _, err := fmt.Fprintf(tw, "%s/%s\t%s\t%d\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			m.Provider, m.Model, m.Family,
			m.Worker.AttributedTerminal,
			fmtPct(m.Worker.FirstPassRate),
			fmtPct(m.Worker.ReworkRate),
			fmtPct(m.Worker.FailedWithoutReworkRate),
			fmtPct(m.Worker.StoppedRate),
			m.Worker.TotalRuns,
			fmtReviewCell(m.Critic),
			fmtReviewCell(m.SpecCritic),
			fmtReviewCell(m.Arbiter),
			fmtTokens(u.TokensIn, u.TokensOut, u.KnownTokenRuns, u.TotalRuns),
			fmtCache(u.CachedTokens, u.KnownCacheRuns, u.TotalRuns),
			fmtCost(u.CostMicro, u.KnownCostRuns, u.TotalRuns),
			fmtCost(u.ChargeMicro, u.KnownChargeRuns, u.TotalRuns),
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func fmtPct(p *float64) string {
	if p == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", *p*100)
}

func fmtUsage(u Telemetry) string {
	return fmt.Sprintf("total_runs=%d tokens=%s cached_tokens=%s cost=%s charge=%s", u.TotalRuns,
		fmtTokens(u.TokensIn, u.TokensOut, u.KnownTokenRuns, u.TotalRuns), fmtCache(u.CachedTokens, u.KnownCacheRuns, u.TotalRuns),
		fmtCost(u.CostMicro, u.KnownCostRuns, u.TotalRuns), fmtCost(u.ChargeMicro, u.KnownChargeRuns, u.TotalRuns))
}

func fmtTokens(in, out *int64, known, total int) string {
	if known == 0 || in == nil || out == nil {
		return "unmetered"
	}
	base := fmt.Sprintf("%d/%d", *in, *out)
	if known < total {
		return fmt.Sprintf("%s (partial %d/%d)", base, known, total)
	}
	return base
}

func fmtCache(cached *int64, known, total int) string {
	if known == 0 || cached == nil {
		return "unmetered"
	}
	if known < total {
		return fmt.Sprintf("%d (partial %d/%d)", *cached, known, total)
	}
	return fmt.Sprint(*cached)
}

func fmtCost(costMicro *int64, known, total int) string {
	if known == 0 || costMicro == nil {
		return "unknown"
	}
	base := fmt.Sprintf("$%d.%06d", *costMicro/1_000_000, *costMicro%1_000_000)
	base = strings.TrimSuffix(base, "00")
	if known < total {
		return fmt.Sprintf("%s (partial %d/%d)", base, known, total)
	}
	return base
}

func fmtReviewCell(b ReviewBucket) string {
	if b.TotalRuns == 0 {
		return "-"
	}
	return fmt.Sprintf("ok=%d/%d app=%d rc=%d dl=%d err=%d",
		b.OkRuns, b.TotalRuns, b.ApproveCount, b.RequestChangesCount, b.DeadlockCount, b.ErrorRuns)
}
