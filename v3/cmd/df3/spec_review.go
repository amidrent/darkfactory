package main

import (
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/specreview"
	"df3/internal/strict"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func runSpecReview(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(out, `dfc spec-review --book DB [--fleet PATH] --project ID --spec REL_PATH --plan REL_PATH [--tickets REL_PATH] [--case-id CASE_ID] [--previous-id SR_ID] --session-id ID [--session-log PATH] [--min-step N] [--author-family FAMILY] [--panel N] [--repo PATH] [--write] [--json]
  --panel N  Independent reviewers: 0 (auto, default) or 2 for all profiles; 1 only for quick. Reports degradation when only one family has quota.`)
		return nil
	}

	home, _ := os.UserHomeDir()
	defaultFleet := ""
	if home != "" {
		defaultFleet = filepath.Join(home, ".config", "df3", "fleet-prod.yaml")
	}

	f := flag.NewFlagSet("spec-review", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	bookPath := f.String("book", "", "private book.db path")
	fleetPath := f.String("fleet", defaultFleet, "0600 enrolled fleet YAML")
	project := f.String("project", "", "enrolled project ID")
	specPath := f.String("spec", "", "repo-relative spec path")
	planPath := f.String("plan", "", "repo-relative plan.json path")
	ticketsPath := f.String("tickets", "", "optional repo-relative tickets path")
	caseID := f.String("case-id", "", "optional spec review case ID")
	previousID := f.String("previous-id", "", "optional previous spec review ID")
	sessionID := f.String("session-id", "", "canonical session UUID")
	sessionLog := f.String("session-log", "", "optional trusted session log path")
	minStep := f.Int("min-step", 0, "minimum required step_index in session log")
	authorFamily := f.String("author-family", "", "optional declared author model family")
	panel := f.Int("panel", 0, "reviewer families: 0 (auto, two), 2, or 1 for quick only")
	repoOverride := f.String("repo", "", "optional repo path (must match enrolled repo)")
	write := f.Bool("write", false, "execute Stage 3 blind review and commit to Book")
	asJSON := f.Bool("json", false, "emit JSON output")

	if err := f.Parse(args); err != nil || f.NArg() != 0 {
		return fault.New("SPEC_REVIEW_FLAGS", "Unknown option or unexpected positional argument for dfc spec-review")
	}
	if strings.TrimSpace(*bookPath) == "" {
		return fault.New("BOOK_REQUIRED", "Supply --book pointing to the private Book database")
	}
	if strings.TrimSpace(*fleetPath) == "" {
		return fault.New("FLEET_REQUIRED", "Supply --fleet pointing to the 0600 fleet enrollment YAML")
	}
	if strings.TrimSpace(*project) == "" || strings.TrimSpace(*specPath) == "" || strings.TrimSpace(*planPath) == "" || strings.TrimSpace(*sessionID) == "" {
		return fault.New("SPEC_REVIEW_FLAGS", "Supply --project, --spec, --plan, and --session-id")
	}

	var m manifest
	if err := readPolicy(*fleetPath, &m); err != nil {
		return err
	}
	var enrolled *enrollment
	for i := range m.Projects {
		if m.Projects[i].policy().Project == *project {
			enrolled = &m.Projects[i]
			break
		}
	}
	if enrolled == nil {
		return fault.New("PROJECT_NOT_ENROLLED", "Project is not enrolled in the supplied --fleet YAML")
	}
	p := enrolled.policy()

	if strings.TrimSpace(*repoOverride) != "" {
		wantRepo, err1 := filepath.EvalSymlinks(p.Repo)
		gotRepo, err2 := filepath.EvalSymlinks(*repoOverride)
		if err1 != nil || err2 != nil || wantRepo != gotRepo {
			return fault.New("REPO_MISMATCH", "Supplied --repo does not match enrolled repository")
		}
	}

	b, err := book.Open(*bookPath)
	if err != nil {
		return fault.Wrap("BOOK_OPEN", "Use a local 0700 directory and a regular 0600 database file", err)
	}
	defer b.Close()

	quotaOverride, quotaAt := readFreshQuotaFile(p.QuotaFile, time.Now().UnixMilli())
	cfg := specreview.Config{
		Book:             b,
		Project:          *project,
		Repo:             p.Repo,
		Home:             p.Home,
		Space:            enrolled.Space,
		Machine:          enrolled.TerminalMachine,
		TerminalMachines: enrolled.TerminalMachines,
		Seats:            p.Seats,
		RoleProviders:    p.RoleProviders,
		PiRunnerBin:      enrolled.PiRunnerBin,
		PiCodexBin:       enrolled.PiCodexBin,
		Quota:            quotaOverride,
		QuotaAt:          quotaAt,
	}
	res, err := specreview.Run(ctx, cfg, specreview.Request{
		SpecPath:       *specPath,
		PlanPath:       *planPath,
		TicketsPath:    *ticketsPath,
		CaseID:         *caseID,
		PreviousID:     *previousID,
		SessionID:      *sessionID,
		SessionLogPath: *sessionLog,
		MinStep:        *minStep,
		AuthorFamily:   *authorFamily,
		PanelSize:      *panel,
		Write:          *write,
	})
	if err != nil {
		return err
	}

	if *asJSON {
		return json.NewEncoder(out).Encode(res)
	}
	seats := make([]string, len(res.SelectedSeats))
	for i, seat := range res.SelectedSeats {
		seats[i] = seat.Provider + "/" + seat.Model
	}
	panelText := fmt.Sprintf("seat=%s panel_size=%d panel_degraded=%t seats=%s", seats[0], res.PanelSize, res.PanelDegraded, strings.Join(seats, ","))
	if res.DryRun {
		_, err = fmt.Fprintf(out, "dry_run=true case=%s round=%d %s security_audit=%t manifest=%s\n",
			res.CaseID, res.Round, panelText, res.SecurityAudit, res.ManifestSHA256)
		return err
	}
	_, err = fmt.Fprintf(out, "spec_review=%s case=%s round=%d status=%s open=%d %s manifest=%s\n",
		res.SpecReview.ID, res.CaseID, res.Round, res.SpecReview.Status, res.SpecReview.OpenFindings, panelText, res.ManifestSHA256)
	return err
}

func readFreshQuotaFile(path string, now int64) (map[string]int, int64) {
	if strings.TrimSpace(path) == "" {
		return nil, 0
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) > 1<<20 {
		return nil, 0
	}
	var src struct {
		At        int64
		Remaining map[string]int
		Headers   map[string]map[string]string
	}
	if strict.Decode(raw, &src) != nil || src.At <= now-300_000 || src.At > now {
		return nil, 0
	}
	out := map[string]int{}
	for k, v := range src.Remaining {
		out[k] = v
	}
	for id, h := range src.Headers {
		if pct, ok := runtime.QuotaHeader(h); ok {
			out[id] = pct
		}
	}
	return out, src.At
}
