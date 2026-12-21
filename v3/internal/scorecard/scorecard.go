// Package scorecard computes deterministic, read-only model performance and
// telemetry rollups from a Darkfactory Book snapshot.
package scorecard

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/notify"
	"df3/internal/release"
	"errors"
	"fmt"
	"io"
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
}

// WindowSummary holds the 19 canonical aggregate fields for a scorecard window.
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
	TotalRuns               int      `json:"total_runs"`
	KnownTokenRuns          int      `json:"known_token_runs"`
	KnownCostRuns           int      `json:"known_cost_runs"`
	TokensIn                *int64   `json:"tokens_in"`
	TokensOut               *int64   `json:"tokens_out"`
	CostMicro               *int64   `json:"cost_micro"`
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

// WorkerBucket holds the 15 canonical worker outcome and telemetry fields for a model.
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
	TotalRuns               int      `json:"total_runs"`
	KnownTokenRuns          int      `json:"known_token_runs"`
	KnownCostRuns           int      `json:"known_cost_runs"`
	TokensIn                *int64   `json:"tokens_in"`
	TokensOut               *int64   `json:"tokens_out"`
	CostMicro               *int64   `json:"cost_micro"`
}

// ReviewBucket holds the 15 canonical non-punitive reviewer/arbiter fields for a model.
type ReviewBucket struct {
	TotalRuns           int      `json:"total_runs"`
	OkRuns              int      `json:"ok_runs"`
	ApproveCount        int      `json:"approve_count"`
	RequestChangesCount int      `json:"request_changes_count"`
	DeadlockCount       int      `json:"deadlock_count"`
	ErrorRuns           int      `json:"error_runs"`
	ApproveRate         *float64 `json:"approve_rate"`
	RequestChangesRate  *float64 `json:"request_changes_rate"`
	DeadlockRate        *float64 `json:"deadlock_rate"`
	ErrorRate           *float64 `json:"error_rate"`
	KnownTokenRuns      int      `json:"known_token_runs"`
	KnownCostRuns       int      `json:"known_cost_runs"`
	TokensIn            *int64   `json:"tokens_in"`
	TokensOut           *int64   `json:"tokens_out"`
	CostMicro           *int64   `json:"cost_micro"`
}

type modelKey struct {
	provider string
	family   string
	model    string
}

type telemetryAcc struct {
	totalRuns      int
	knownTokenRuns int
	knownCostRuns  int
	tokensIn       int64
	tokensOut      int64
	costMicro      int64
}

func (a *telemetryAcc) add(r book.Run) {
	a.totalRuns++
	if r.TokensKnown {
		a.knownTokenRuns++
		a.tokensIn += int64(r.TokensIn)
		a.tokensOut += int64(r.TokensOut)
	}
	if r.CostKnown {
		a.knownCostRuns++
		a.costMicro += int64(r.CostMicro)
	}
}

func (a telemetryAcc) tokensPtrs() (*int64, *int64) {
	if a.knownTokenRuns == 0 {
		return nil, nil
	}
	inVal := a.tokensIn
	outVal := a.tokensOut
	return &inVal, &outVal
}

func (a telemetryAcc) costPtr() *int64 {
	if a.knownCostRuns == 0 {
		return nil
	}
	c := a.costMicro
	return &c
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

func (a *reviewAcc) add(r book.Run) {
	a.tel.add(r)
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
	tokIn, tokOut := a.tel.tokensPtrs()
	return ReviewBucket{
		TotalRuns:           a.tel.totalRuns,
		OkRuns:              a.okRuns,
		ApproveCount:        a.approveCount,
		RequestChangesCount: a.requestChangesCount,
		DeadlockCount:       a.deadlockCount,
		ErrorRuns:           a.errorRuns,
		ApproveRate:         ratioPtr(a.approveCount, a.okRuns),
		RequestChangesRate:  ratioPtr(a.requestChangesCount, a.okRuns),
		DeadlockRate:        ratioPtr(a.deadlockCount, a.okRuns),
		ErrorRate:           ratioPtr(a.errorRuns, a.tel.totalRuns),
		KnownTokenRuns:      a.tel.knownTokenRuns,
		KnownCostRuns:       a.tel.knownCostRuns,
		TokensIn:            tokIn,
		TokensOut:           tokOut,
		CostMicro:           a.tel.costPtr(),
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
	wIn, wOut := m.workerTel.tokensPtrs()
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
			TotalRuns:               m.workerTel.totalRuns,
			KnownTokenRuns:          m.workerTel.knownTokenRuns,
			KnownCostRuns:           m.workerTel.knownCostRuns,
			TokensIn:                wIn,
			TokensOut:               wOut,
			CostMicro:               m.workerTel.costPtr(),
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

type stateIndex struct {
	latestTermAt     map[string]int64
	firstPassAuthor  map[string]modelKey
	greenProofTasks  map[string]bool
	verifiedProofAts []int64
}

func buildIndex(state book.State, atMs int64) stateIndex {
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
		latestTermAt:     latestTermAt,
		firstPassAuthor:  firstPassAuthor,
		greenProofTasks:  greenProofTasks,
		verifiedProofAts: verifiedProofAts,
	}
}

func computeWindow(state book.State, idx stateIndex, fromMs, atMs int64, buildModels bool) (WindowSummary, []ModelRow) {
	var (
		acceptedInBook          int
		intermediateWorkersDone int
		published               int
		unattributed            int
		sumOut                  outcomeAcc
		sumTel                  telemetryAcc
		byModel                 map[modelKey]*modelAcc
	)
	if buildModels {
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

	for _, r := range state.Runs {
		if r.End <= 0 || r.End < fromMs || r.End > atMs {
			continue
		}
		sumTel.add(r)
		if !buildModels || !isModelRowRole(r.Role) || (r.Provider == "" && r.Model == "") {
			continue
		}
		acc := getModel(modelKey{
			provider: r.Provider,
			family:   r.Family,
			model:    r.Model,
		})
		switch r.Role {
		case "worker":
			acc.workerTel.add(r)
		case "critic":
			acc.critic.add(r)
		case "spec_critic":
			acc.specCritic.add(r)
		case "arbiter":
			acc.arbiter.add(r)
		}
	}

	for id, t := range state.Tasks {
		if !isTerminalStatus(t.Status) {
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
		if buildModels {
			getModel(author).workerOut.add(t)
		}
	}

	for _, pAt := range idx.verifiedProofAts {
		if pAt >= fromMs && pAt <= atMs {
			published++
		}
	}

	tokIn, tokOut := sumTel.tokensPtrs()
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
		TotalRuns:               sumTel.totalRuns,
		KnownTokenRuns:          sumTel.knownTokenRuns,
		KnownCostRuns:           sumTel.knownCostRuns,
		TokensIn:                tokIn,
		TokensOut:               tokOut,
		CostMicro:               sumTel.costPtr(),
	}

	if !buildModels {
		return summary, nil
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
	return summary, models
}

// Compute computes the full Model Scorecard report for state at timestamp atMs
// (Unix milliseconds) for the requested window, always including 24h and 7d summaries.
func Compute(state book.State, window Window, atMs int64) (Report, error) {
	fromMs, err := WindowStart(window, atMs)
	if err != nil {
		return Report{}, err
	}
	idx := buildIndex(state, atMs)
	summary, models := computeWindow(state, idx, fromMs, atMs, true)
	summary24h, _ := computeWindow(state, idx, atMs-duration24h, atMs, false)
	summary7d, _ := computeWindow(state, idx, atMs-duration7d, atMs, false)
	return Report{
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
	if _, err := fmt.Fprintf(w, "Runs & Telemetry: total_runs=%d tokens=%s cost=%s\n",
		s.TotalRuns,
		fmtTokens(s.TokensIn, s.TokensOut, s.KnownTokenRuns, s.TotalRuns),
		fmtCost(s.CostMicro, s.KnownCostRuns, s.TotalRuns)); err != nil {
		return err
	}
	if len(rep.Models) == 0 {
		_, err := fmt.Fprintln(w, "Models: none")
		return err
	}

	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "MODEL\tFAMILY\tW_TERM\tW_1ST\tW_RWK\tW_FAIL\tW_STOP\tW_RUNS\tCRITIC\tSPEC_CRITIC\tARBITER\tTOKENS\tCOST"); err != nil {
		return err
	}
	for _, m := range rep.Models {
		totRuns := m.Worker.TotalRuns + m.Critic.TotalRuns + m.SpecCritic.TotalRuns + m.Arbiter.TotalRuns
		knownTok := m.Worker.KnownTokenRuns + m.Critic.KnownTokenRuns + m.SpecCritic.KnownTokenRuns + m.Arbiter.KnownTokenRuns
		knownCost := m.Worker.KnownCostRuns + m.Critic.KnownCostRuns + m.SpecCritic.KnownCostRuns + m.Arbiter.KnownCostRuns
		var tokIn, tokOut, costMicro int64
		for _, pair := range [][2]*int64{
			{m.Worker.TokensIn, m.Worker.TokensOut},
			{m.Critic.TokensIn, m.Critic.TokensOut},
			{m.SpecCritic.TokensIn, m.SpecCritic.TokensOut},
			{m.Arbiter.TokensIn, m.Arbiter.TokensOut},
		} {
			if pair[0] != nil {
				tokIn += *pair[0]
			}
			if pair[1] != nil {
				tokOut += *pair[1]
			}
		}
		for _, c := range []*int64{m.Worker.CostMicro, m.Critic.CostMicro, m.SpecCritic.CostMicro, m.Arbiter.CostMicro} {
			if c != nil {
				costMicro += *c
			}
		}
		var tokInPtr, tokOutPtr, costPtr *int64
		if knownTok > 0 {
			tokInPtr = &tokIn
			tokOutPtr = &tokOut
		}
		if knownCost > 0 {
			costPtr = &costMicro
		}

		if _, err := fmt.Fprintf(tw, "%s/%s\t%s\t%d\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\n",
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
			fmtTokens(tokInPtr, tokOutPtr, knownTok, totRuns),
			fmtCost(costPtr, knownCost, totRuns),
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

func fmtCost(costMicro *int64, known, total int) string {
	if known == 0 || costMicro == nil {
		return "unmetered subscription"
	}
	base := fmt.Sprintf("$%.4f", float64(*costMicro)/1_000_000.0)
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
