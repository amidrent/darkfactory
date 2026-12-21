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

const maxEnqueueInputBytes = 1 << 20

func runEnqueue(ctx context.Context, args []string, out io.Writer) error {
	return runEnqueueWithIO(ctx, args, out, os.Stdin, os.Stderr)
}

func runEnqueueWithInput(ctx context.Context, args []string, out io.Writer, stdin io.Reader) error {
	return runEnqueueWithIO(ctx, args, out, stdin, os.Stderr)
}

func runEnqueueWithIO(ctx context.Context, args []string, out io.Writer, stdin io.Reader, errOut io.Writer) error {
	if errOut == nil {
		errOut = io.Discard
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(out, `dfc enqueue --write --book DB [--fleet PATH] --project ID --plan-file PATH [--spec-review-id SR_ID | --fast-track --fast-track-reason TEXT [--urgent-decision-id D_ID]] [--request-id R_ID] [--simplify] [--json]
dfc enqueue --validate --book DB [--fleet PATH] --project ID --plan-file PATH [--spec-review-id SR_ID | --fast-track --fast-track-reason TEXT [--urgent-decision-id D_ID]] [--request-id R_ID] [--simplify] [--json]
dfc enqueue --draft --fleet PATH --project ID --input - [--profile quick|feature|hardened|research] [--simplify] [--json]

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
--draft reads a strict bounded JSON object from stdin (--input -), resolves the
enrolled project default_profile (or explicit matching input/--profile), defaults
deps:[], priority:2, field:brownfield, review_mode:dual, and prints one complete
strict plan to stdout without opening or mutating Book. Resolved pre-Stage-3 gate
diagnostics (effective profile, simplify and per-ticket gates) go to stderr.
--validate runs read-only full preflight against Book without --write and reports
profile, effective Simplify and ticket gates as diagnostics.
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
	draft := f.Bool("draft", false, "resolve defaults and emit a complete strict plan without mutating Book")
	validate := f.Bool("validate", false, "read-only full preflight against Book without --write")
	bookPath := f.String("book", "", "private book.db path")
	fleetPath := f.String("fleet", defaultFleet, "0600 enrolled fleet YAML")
	project := f.String("project", "", "enrolled project ID")
	planFile := f.String("plan-file", "", "path to plan.json")
	input := f.String("input", "", "draft input source (- for strict bounded JSON from stdin)")
	profile := f.String("profile", "", "optional draft profile override")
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
	if *draft && *validate {
		return fault.New("ENQUEUE_FLAGS", "Choose either --draft or --validate, not both")
	}
	if strings.TrimSpace(*fleetPath) == "" {
		return fault.New("FLEET_REQUIRED", "Supply --fleet pointing to the 0600 fleet enrollment YAML")
	}
	if strings.TrimSpace(*project) == "" {
		return fault.New("ENQUEUE_FLAGS", "Supply --project ID")
	}

	var m manifest
	if err := readPolicy(*fleetPath, &m); err != nil {
		return err
	}
	var enrolled *enrollment
	for i := range m.Projects {
		if m.Projects[i].policy().Project == strings.TrimSpace(*project) {
			enrolled = &m.Projects[i]
			break
		}
	}
	if enrolled == nil {
		return fault.New("PROJECT_NOT_ENROLLED", "Project is not enrolled in the supplied --fleet YAML")
	}
	p := enrolled.policy()

	if *draft {
		if *write {
			return fault.New("ENQUEUE_FLAGS", "Do not combine --draft with --write; draft never mutates Book")
		}
		if strings.TrimSpace(*bookPath) != "" {
			return fault.New("ENQUEUE_FLAGS", "Do not pass --book with --draft; draft never opens Book")
		}
		if strings.TrimSpace(*planFile) != "" || strings.TrimSpace(*specReviewID) != "" || *fastTrack || strings.TrimSpace(*fastTrackReason) != "" || strings.TrimSpace(*urgentDecisionID) != "" || strings.TrimSpace(*requestID) != "" {
			return fault.New("ENQUEUE_FLAGS", "Use --draft only with --fleet, --project, --input -, optional --profile/--simplify and --json")
		}
		if *input != "-" {
			return fault.New("ENQUEUE_FLAGS", "Pass --input - to read strict bounded JSON from stdin")
		}
		raw, err := io.ReadAll(io.LimitReader(stdin, maxEnqueueInputBytes+1))
		if err != nil {
			return fault.New("ENQUEUE_INPUT", "Failed to read --input - from stdin")
		}
		if len(raw) == 0 || len(raw) > maxEnqueueInputBytes {
			return fault.New("PLAN_JSON", "Intake input must be a non-empty bounded JSON object")
		}
		res, err := engine.Draft(engine.DraftConfig{
			Project:        strings.TrimSpace(*project),
			DefaultProfile: p.DefaultProfile,
			Seats:          p.Seats,
			RoleProviders:  p.RoleProviders,
			Publish:        p.Publish,
			ProjectScope:   p.Scope,
			Simplify:       *simplify,
		}, engine.DraftRequest{Input: raw, Profile: *profile})
		if err != nil {
			return err
		}
		enc := json.NewEncoder(out)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(res.Plan); err != nil {
			return err
		}
		diagEnc := json.NewEncoder(errOut)
		diagEnc.SetEscapeHTML(false)
		return diagEnc.Encode(res.Diagnostics)
	}

	if strings.TrimSpace(*profile) != "" {
		return fault.New("ENQUEUE_FLAGS", "Use --profile only with --draft; reviewed plan bytes carry the effective profile")
	}
	if strings.TrimSpace(*input) != "" {
		return fault.New("ENQUEUE_FLAGS", "Use --input only with --draft")
	}
	if strings.TrimSpace(*bookPath) == "" {
		return fault.New("BOOK_REQUIRED", "Supply --book pointing to the private Book database")
	}
	if strings.TrimSpace(*planFile) == "" {
		return fault.New("ENQUEUE_FLAGS", "Supply --plan-file pointing to plan.json")
	}

	cfg := engine.EnqueueConfig{
		Project:        strings.TrimSpace(*project),
		DefaultProfile: p.DefaultProfile,
		Repo:           p.Repo,
		Branch:         p.Branch,
		Publish:        p.Publish,
		ProjectScope:   p.Scope,
		Seats:          p.Seats,
		RoleProviders:  p.RoleProviders,
	}
	req := engine.EnqueueRequest{
		PlanFile:         strings.TrimSpace(*planFile),
		SpecReviewID:     *specReviewID,
		FastTrack:        *fastTrack,
		Simplify:         *simplify,
		FastTrackReason:  *fastTrackReason,
		UrgentDecisionID: *urgentDecisionID,
		RequestID:        *requestID,
	}

	if *validate {
		if *write {
			return fault.New("ENQUEUE_FLAGS", "Do not combine --validate with --write; validate is read-only")
		}
		state, _, err := book.ReadCurrent(ctx, strings.TrimSpace(*bookPath))
		if err != nil {
			return fault.Wrap("BOOK_OPEN", "Use an existing 0700 private Book database and a regular 0600 file", err)
		}
		diag, err := engine.Validate(cfg, state, req)
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(out).Encode(diag)
		}
		_, err = fmt.Fprintf(out, "valid=true idempotent=%t project=%s plan_id=%s profile=%s simplify=%t fast_track=%t gates=%d manifest=%s digest=%s\n",
			diag.Idempotent, diag.Project, diag.PlanID, diag.Profile, diag.Simplify, diag.FastTrack, len(diag.Gates), diag.ManifestSHA256, diag.Digest)
		return err
	}

	if !*write {
		return fault.New("ENQUEUE_WRITE", "Pass --write to enqueue a plan into the Book")
	}
	if err := engine.PrepareEnqueue(cfg, req); err != nil {
		return err
	}
	b, err := book.Open(strings.TrimSpace(*bookPath))
	if err != nil {
		return fault.Wrap("BOOK_OPEN", "Use a local 0700 directory and a regular 0600 database file", err)
	}
	defer b.Close()
	cfg.Book = b

	res, err := engine.Enqueue(cfg, req)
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
