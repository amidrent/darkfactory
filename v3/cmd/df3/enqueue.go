package main

import (
	"context"
	"df3/internal/book"
	"df3/internal/engine"
	"df3/internal/fault"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func runEnqueue(_ context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(out, `dfc enqueue --write --book DB [--fleet PATH] --project ID --plan-file PATH [--spec-review-id SR_ID | --fast-track --fast-track-reason TEXT [--urgent-decision-id D_ID]] [--request-id R_ID] [--simplify] [--json]

--plan-file plan.json (strict JSON; unknown and duplicate keys are rejected):
{
  "plan_id": "change-1", "project": "demo", "profile": "feature",
  "outcome": "Report includes totals", "spec_path": "docs/spec.md",
  "tickets": [{
    "id_ref": "totals", "title": "Add totals", "dod": "Report tests pass",
    "allowed_paths": ["report.go", "report_test.go"], "deps": [],
    "priority": 2, "stack": "go", "field": "brownfield",
    "review_mode": "dual", "security_audit": false
  }]
}
project must match --project; profile: quick | feature | hardened | research.
--simplify opts into one post-approval simplification (default on for feature and
hardened, off for quick, research and --fast-track). Optional "simplify" boolean
on a ticket overrides the plan's "simplify", which overrides the CLI and default.
spec_path is required except with --fast-track (omit it then). Optional: tickets_path.
tickets: 1–25; unique id_ref; allowed_paths: non-empty repo-relative paths.
priority: 1–5; field: brownfield | bluefield | greenfield.
Optional per ticket: deps (other id_ref values, acyclic), review_mode (code_only | dual),
security_audit (boolean), new_service (boolean), exception and preferred_model (strings).`)
		return nil
	}

	home, _ := os.UserHomeDir()
	defaultFleet := ""
	if home != "" {
		defaultFleet = filepath.Join(home, ".config", "df3", "fleet-prod.yaml")
	}

	f := flag.NewFlagSet("enqueue", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	write := f.Bool("write", false, "explicit write authority to enqueue plan into Book")
	bookPath := f.String("book", "", "private book.db path")
	fleetPath := f.String("fleet", defaultFleet, "0600 enrolled fleet YAML")
	project := f.String("project", "", "enrolled project ID")
	planFile := f.String("plan-file", "", "path to plan.json")
	specReviewID := f.String("spec-review-id", "", "latest passing Stage 3 SpecReview ID")
	fastTrack := f.Bool("fast-track", false, "fast-track single-ticket enqueue without spec_path")
	simplify := f.Bool("simplify", false, "opt into one post-approval simplification")
	fastTrackReason := f.String("fast-track-reason", "", "non-empty reason required for --fast-track")
	urgentDecisionID := f.String("urgent-decision-id", "", "single-use owner urgent_fast_track Decision ID")
	requestID := f.String("request-id", "", "optional existing Request ID to transition to active")
	asJSON := f.Bool("json", false, "emit JSON output")

	if err := f.Parse(args); err != nil || f.NArg() != 0 {
		return fault.New("ENQUEUE_FLAGS", "Unknown option or unexpected positional argument for dfc enqueue")
	}
	if !*write {
		return fault.New("ENQUEUE_WRITE", "Pass --write to enqueue a plan into the Book")
	}
	if strings.TrimSpace(*bookPath) == "" {
		return fault.New("BOOK_REQUIRED", "Supply --book pointing to the private Book database")
	}
	if strings.TrimSpace(*fleetPath) == "" {
		return fault.New("FLEET_REQUIRED", "Supply --fleet pointing to the 0600 fleet enrollment YAML")
	}
	if strings.TrimSpace(*project) == "" || strings.TrimSpace(*planFile) == "" {
		return fault.New("ENQUEUE_FLAGS", "Supply --project and --plan-file")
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

	b, err := book.Open(*bookPath)
	if err != nil {
		return fault.Wrap("BOOK_OPEN", "Use a local 0700 directory and a regular 0600 database file", err)
	}
	defer b.Close()

	res, err := engine.Enqueue(engine.EnqueueConfig{
		Book:          b,
		Project:       *project,
		Repo:          p.Repo,
		Branch:        p.Branch,
		Publish:       p.Publish,
		Seats:         p.Seats,
		RoleProviders: p.RoleProviders,
	}, engine.EnqueueRequest{
		PlanFile:         *planFile,
		SpecReviewID:     *specReviewID,
		FastTrack:        *fastTrack,
		Simplify:         *simplify,
		FastTrackReason:  *fastTrackReason,
		UrgentDecisionID: *urgentDecisionID,
		RequestID:        *requestID,
	})
	if err != nil {
		return err
	}

	if *asJSON {
		return json.NewEncoder(out).Encode(res)
	}
	_, err = fmt.Fprintf(out, "enqueued=true idempotent=%t project=%s plan_id=%s request=%s tasks=%d manifest=%s digest=%s\n",
		res.Idempotent, res.Project, res.PlanID, res.RequestID, len(res.Tasks), res.ManifestSHA256, res.Digest)
	return err
}
