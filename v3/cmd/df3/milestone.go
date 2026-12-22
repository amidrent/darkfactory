package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"df3/internal/book"
	"df3/internal/engine"
	"df3/internal/fault"
	"df3/internal/release"
	"golang.org/x/sys/unix"
)

const milestoneUsage = `dfc milestone --phase M1|M2 --book DB --evidence FILE --json [--write]
  Verify a private signed acceptance matrix. Read-only unless --write is explicit.
  Pin the signer and pre-M1 cohort independently in ~/.config/df/milestone-trust.json.`

// The trust file is an operator installation input, never selected by the
// manifest, a CLI option, the working directory or an environment override.
type milestoneTrust struct {
	SignerKey    string   `json:"signer_key"`
	FrozenAtMS   int64    `json:"frozen_at_ms"`
	CohortSHA256 string   `json:"cohort_sha256"`
	ProofIDs     []string `json:"proof_ids"` // original 64 first, then any later pre-M1 IDs
}

type milestoneEvidence struct {
	Manifest  book.MilestoneManifest `json:"manifest"`
	Signature string                 `json:"signature"`
}

func readMilestoneJSON(path string, dst any) error {
	const limit = 128 << 10
	dir, name := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	dfd, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return book.ErrDenied
	}
	defer unix.Close(dfd)
	var st unix.Stat_t
	if unix.Fstat(dfd, &st) != nil || st.Mode != unix.S_IFDIR|0700 || st.Uid != uint32(os.Geteuid()) {
		return book.ErrDenied
	}
	fd, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return book.ErrDenied
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	if unix.Fstat(fd, &st) != nil || st.Mode != unix.S_IFREG|0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Size < 1 || st.Size > limit {
		return book.ErrDenied
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	var after unix.Stat_t
	if err != nil || int64(len(raw)) != st.Size || unix.Fstatat(dfd, name, &after, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		after.Dev != st.Dev || after.Ino != st.Ino || after.Ctim != st.Ctim || after.Size != st.Size ||
		jsonv2.Unmarshal(raw, dst, jsonv2.RejectUnknownMembers(true)) != nil {
		return book.ErrDenied
	}
	// v2 rejects duplicates, aliases and bad UTF-8. Reject nulls, missing
	// fields and alternate encodings of omitted values as well.
	wire, err := jsonv2.Marshal(dst)
	a, b := jsontext.Value(raw), jsontext.Value(wire)
	if err != nil || a.Format(jsontext.ReorderRawObjects(true)) != nil || b.Format(jsontext.ReorderRawObjects(true)) != nil || !bytes.Equal(a, b) {
		return book.ErrDenied
	}
	return nil
}

// Each item is a separate signed positive assertion referencing its private
// evidence. An unknown check cannot substitute for a missing gate.
var commonMilestoneChecks = []string{
	"book.verify", "portfolio.baseline", "portfolio.status_scorecard_ui", "worker.make_check",
	"fleet.restart_timer_cycle", "fleet.no_duplicate_jobs",
}

var m1Checks = []string{
	"book.backup", "book.rehearsal", "book.cutover", "book.equality", "book.sizes_latency", "book.idle_suppression",
	"usage.pi", "usage.codex", "usage.agy", "usage.opencode", "usage.cli_api_charts",
	"tracking.launch_finish", "tracking.spool_drained", "release.lock_personal_intel", "release.lock_optimization",
	"release.disposable_rollback", "release.bounded_recovery", "release.no_duplicate_promoter",
	"web.deployed", "web.hub_tailnet_only", "web.no_public_route", "web.worker_https_unchanged",
	"twa.signed_owner_device", "delivery.quiet_authorized", "arbitration.live", "arbitration.controls",
	"useful.m1-61", "useful.m1-62", "useful.m1-63", "useful.m1-64", "useful.m1-65", "useful.m1-66",
}

var m2Checks = []string{
	"m1.seal", "model.positive", "model.projection", "model.lease", "model.intake", "model.arbiter", "model.recovery",
	"go.projection", "go.lease", "go.intake", "go.arbiter", "go.recovery", "tools.missing_jar", "tools.missing_tool",
	"confinement.tagged", "confinement.authenticated", "confinement.denials", "analysis.night1", "analysis.night2",
	"analysis.owner_path", "analysis.measured_no_action", "acceptance.d118_rollback",
}

// M1-59 hashes the successful sanitized report in this exact field order,
// without the final sha256 member or LF. A pass count alone is not evidence.
func fleetAcceptanceDigest(hosts []book.MilestoneHost) string {
	return milestoneDigest(struct {
		Schema string               `json:"schema"`
		OK     bool                 `json:"ok"`
		Code   string               `json:"code"`
		Passed int                  `json:"passed"`
		Hosts  []book.MilestoneHost `json:"hosts"`
	}{"df-fleet-acceptance.v1", true, "pass", 4, hosts})
}

func completeChecks(m book.Milestone) bool {
	required := m1Checks
	if m.Phase == "M2" {
		required = m2Checks
	}
	if len(m.Checks) != len(required)+len(commonMilestoneChecks) || m.CheckDigest("fleet.restart_timer_cycle") != fleetAcceptanceDigest(m.Hosts) {
		return false
	}
	for _, c := range m.Checks { // validSeal already enforces unique names and hashes
		if !slices.Contains(commonMilestoneChecks, c.Name) && !slices.Contains(required, c.Name) {
			return false
		}
		if c.Name == "book.rehearsal" {
			if c.DurationMS <= 0 || c.DurationMS >= 60_000 {
				return false
			}
		} else if c.DurationMS != 0 {
			return false
		}
		backend := strings.HasPrefix(c.Name, "usage.") && c.Name != "usage.cli_api_charts"
		if backend != (c.RunID != "") {
			return false
		}
	}
	return true
}

var retainedProjects = []string{"darkfactory", "agent-catalog", "bsu-cabinet-skill", "lh-interview-coach"}
var usefulProjects = []string{"autoresearcher", "music-restoration", "personal-intel", "hilbert-agent", "armwrestling-world-model", "optimization"}

func milestoneDigest(v any) string {
	p, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha256.Sum256(p))
}

// Resolve the independent freeze by identity, not by total proofs or a P-number
// threshold. The signed digest binds original projects, tasks and revisions.
func (t milestoneTrust) baseline(s book.State, migration book.MigrationReceipt) string {
	if len(t.ProofIDs) < 64 || t.FrozenAtMS <= 0 || t.FrozenAtMS >= s.Last {
		return ""
	}
	seen, retained := map[string]bool{}, map[string]bool{}
	var rows [][]string
	for i, id := range t.ProofIDs {
		p, ok := s.Proofs[id]
		if !ok || seen[id] || p.At > t.FrozenAtMS || i < 64 && p.At >= migration.AtMs {
			return ""
		}
		seen[id] = true
		task := s.Tasks[p.Task]
		// Retained coverage is a minimum, not a whitelist for the inventory.
		if i < 64 && slices.Contains(retainedProjects, task.Project) {
			retained[task.Project] = true
		}
		rows = append(rows, []string{id, task.Project, task.ID, p.SHA})
	}
	if len(retained) != len(retainedProjects) {
		return ""
	}
	// checkBookProofs verifies Green across the entire Book, including other projects.
	for id, p := range s.Proofs {
		task := s.Tasks[p.Task]
		if task.ID != p.Task || task.Project == "" || s.Projects[task.Project].ID != task.Project ||
			id == "" || p.ID != id || p.At <= 0 || p.At > s.Last || p.At <= t.FrozenAtMS && !seen[id] {
			return ""
		}
	}
	return milestoneDigest(rows)
}

func reviewedMilestoneProof(s book.State, p book.Proof) bool {
	t := s.Tasks[p.Task]
	r, sr := s.Requests[t.Request], s.SpecReviews[t.SpecReviewID]
	if t.ID != p.Task || t.Status != "done" || t.SHA != p.SHA || !t.Stage3Required || t.FastTrack || p.FastTrack ||
		t.Role != "worker" && t.Role != "release" && t.Role != "recovery" || !book.ValidProfile(t.Profile) ||
		p.L2Skipped || p.L2 == "" || p.L2Spec == "" || p.AttemptID == "" || p.SHA == p.Main || !release.SHA.MatchString(p.Main) ||
		t.Request == "" || r.ID != t.Request || r.Project != t.Project || t.DoD == "" || len(t.AllowedPaths) == 0 ||
		t.SpecPath == "" || t.PlanPath == "" || t.PlanPath != sr.PlanPath || sr.At <= 0 || sr.At > t.Created ||
		t.Created > s.Runs[p.Worker].Start || sr.ManifestSHA256 != p.ManifestSHA256 || !release.Green(s, p) {
		return false
	}
	for _, path := range t.AllowedPaths {
		if clean, ok := book.CleanRepoRelPath(path); !ok || clean != path {
			return false
		}
	}
	// PendingRecovery no longer applies after completion. Green verifies the
	// immutable child link; Stage 3 stays bound to the reviewed parent.
	if t.Role == "recovery" {
		t = s.Tasks[t.Parent]
	}
	return t.Stage3Required && !t.FastTrack && engine.CanExecuteCodeTask(s, t, 0)
}

func milestoneDelivered(s book.State, a book.MilestoneArtifact, p book.Proof) bool {
	t := s.Tasks[p.Task]
	last := s.LastReleaseStep(a.Project)
	if !release.Allowed(a.Project) {
		return (a.Project == "personal-intel" || a.Project == "optimization") && a.Delivery == "local_locked" &&
			!s.Projects[a.Project].Push && last.ID == "" && t.Verified == "" && t.Release != "verified_in_book" &&
			p.Merge == "" && p.Push == "" && p.CI == "" && p.Deploy == "" && p.Smoke == "" && p.Failed == "" &&
			p.Rollback == "" && p.RollbackCommit == "" && p.FailureDigest == ""
	}
	// Verified also accepts pre-journal history. Here a *current* native
	// smoke result, the exact target lineage and the final proof are required.
	if a.Delivery != "native" || !release.Verified(s, p) || t.Verified != p.SHA || t.Release != "verified_in_book" ||
		last.Stage != book.ReleaseSmoke || last.Outcome != book.ReleaseOK || last.Task != p.Task || last.AttemptID != p.AttemptID ||
		last.SHA != p.SHA || last.At >= p.At || last.EvidenceSHA256 != a.DeliverySHA256 ||
		last.Observed != (book.ReleaseHeads{Local: p.SHA, Remote: p.SHA, Deployed: p.SHA}) {
		return false
	}
	spec, ok := book.LookupProfile(t.Profile)
	if !ok || !spec.RequireOwnerConfirmBeforeRelease {
		return ok
	}
	accepted := s.ReleaseSteps[last.StageKey(book.ReleaseAccepted)]
	for id, d := range s.Decisions {
		q := s.Questions[d.Question]
		revoked, expired, consumed := s.DecisionStatus(id, accepted.At)
		if id != "" && d.ID == id && d.Task == t.ID && d.Actor == "owner" && d.SHA == p.SHA && d.Choice == 0 && d.At > 0 && d.At <= accepted.At &&
			q.ID != "" && q.ID == d.Question && q.Kind == "release_confirm" && q.Project == t.Project && q.Task == t.ID && q.SHA == p.SHA &&
			q.Status == "answered" && q.At <= d.At && !revoked && !expired && consumed == "" {
			return true
		}
	}
	return false
}

func milestonePortfolio(s book.State, m book.Milestone, frozen int64) bool {
	// The ten unique artifact/proof pairs are enforced by the signed schema.
	// Join each one independently; neither projects nor TrackRuns are proofs.
	for _, a := range m.Artifacts {
		p := s.Proofs[a.ProofID]
		t := s.Tasks[p.Task]
		if i := slices.Index(usefulProjects, a.Project); i >= 0 {
			// The ticket-specific attestation signs this exact before/after and
			// delivery packet, not another useful change in the same repository.
			if p.At <= frozen || t.Created <= frozen || m.Phase == "M1" && m.CheckDigest(fmt.Sprintf("useful.m1-%d", 61+i)) != milestoneDigest(a) {
				return false
			}
		} else if !slices.Contains(retainedProjects, a.Project) {
			return false
		}
		if s.Projects[a.Project].ID != a.Project || p.ID != a.ProofID || t.Project != a.Project ||
			p.SHA != a.SHA || p.ManifestSHA256 != a.ManifestSHA256 || p.DiffSHA256 != "" && p.DiffSHA256 != a.DiffSHA256 ||
			a.Project == "darkfactory" && a.SHA != m.BuildSHA || !reviewedMilestoneProof(s, p) || !milestoneDelivered(s, a, p) {
			return false
		}
	}
	return true
}

func milestoneTracking(s book.State, frozen int64) string {
	cohort := slices.Concat(retainedProjects, usefulProjects)
	projects := map[string]bool{}
	var rows [][]string
	for _, id := range slices.Sorted(maps.Keys(s.TrackRuns)) {
		r := s.TrackRuns[id]
		if r.Start <= frozen || !slices.Contains(cohort, r.Project) {
			continue
		}
		if !r.Terminal() || r.End > s.Last || r.PhaseDigests["start"] == "" || r.PhaseDigests["finish"] == "" {
			return ""
		}
		projects[r.Project] = true
		rows = append(rows, []string{id, r.Project, r.PhaseDigests["start"], r.PhaseDigests["finish"]})
	}
	for _, project := range cohort {
		if !projects[project] {
			return ""
		}
	}
	return milestoneDigest(rows)
}

func milestoneM1(s book.State, m book.Milestone, migration book.MigrationReceipt, frozen int64) bool {
	if m.CheckDigest("book.backup") != migration.BackupSHA256 || m.CheckDigest("book.cutover") != migration.SourceHeadSHA256 ||
		m.CheckDigest("tracking.launch_finish") != milestoneTracking(s, frozen) {
		return false
	}
	// Provider labels do not identify the actual adapter. The signer attests
	// the backend; Book must independently contain each measured run.
	for _, c := range m.Checks {
		if c.RunID == "" {
			continue
		}
		r := s.Runs[c.RunID]
		if r.ID != c.RunID || r.Start <= frozen || r.End < r.Start || r.End > s.Last || r.Role == "check" || r.UsageSource == "" ||
			!r.TokensKnown || r.TokensIn == 0 && r.TokensOut == 0 {
			return false
		}
	}
	for _, row := range release.ArbitrationEvidence(s) {
		p := s.Proofs[row.ProofID]
		if row.ProofAt > frozen && s.Tasks[p.Task].Created > frozen && milestoneDigest(row) == m.CheckDigest("arbitration.live") && reviewedMilestoneProof(s, p) {
			return true
		}
	}
	return false
}

func verifyMilestone(v book.VerifyResult, m book.Milestone, trust milestoneTrust, now int64) (duplicate bool, err error) {
	s := v.State
	if !v.OK || m.SignerKey != trust.SignerKey || !completeChecks(m) || checkBookProofs(s) != nil || len(s.MigrationReceipts) != 1 {
		return false, book.ErrDenied
	}
	var migration book.MigrationReceipt
	for _, r := range s.MigrationReceipts {
		migration = r
	}
	if migration.PolicyVersion != "dfc-split-v1" || m.CheckDigest("portfolio.baseline") != trust.CohortSHA256 || trust.CohortSHA256 != trust.baseline(s, migration) {
		return false, book.ErrDenied
	}
	if old, ok := s.MilestoneFor(m.Phase); ok {
		if !m.SameSeal(old) {
			return false, book.ErrDenied
		}
		return true, nil
	}
	if m.SourceHead != v.HeadSHA256 || m.CheckDigest("book.verify") != v.StateSHA256 || !m.Fresh(s.Last, now) || !milestonePortfolio(s, m, trust.FrozenAtMS) {
		return false, book.ErrDenied
	}
	if m.Phase == "M1" {
		if len(s.Milestones) != 0 || !milestoneM1(s, m, migration, trust.FrozenAtMS) {
			return false, book.ErrDenied
		}
	} else {
		prior, ok := s.MilestoneFor("M1")
		if !ok || prior.SignerKey != trust.SignerKey || !completeChecks(prior) || prior.ManifestSHA256 != m.CheckDigest("m1.seal") ||
			prior.CheckDigest("portfolio.baseline") != m.CheckDigest("portfolio.baseline") || m.ObservedAtMS <= prior.AtMS {
			return false, book.ErrDenied
		}
	}
	return false, nil
}

// Do not admit M2 on presence, a phase label or a self-signed row. Check
// the complete prior matrix at its original cut, not against today's fleet.
func verifiedM1(ctx context.Context, path string, s book.State, trust milestoneTrust) bool {
	prior, ok := s.MilestoneFor("M1")
	if !ok || prior.SignerKey != trust.SignerKey || !completeChecks(prior) || prior.CheckDigest("portfolio.baseline") != trust.CohortSHA256 {
		return false
	}
	source, err := book.MilestoneSource(ctx, path, prior)
	if err != nil || len(source.MigrationReceipts) != 1 || checkBookProofs(source) != nil || !milestonePortfolio(source, prior, trust.FrozenAtMS) {
		return false
	}
	migration := source.MigrationReceipts[prior.CheckDigest("book.cutover")]
	return migration.ID != "" && trust.baseline(source, migration) == trust.CohortSHA256 && milestoneM1(source, prior, migration, trust.FrozenAtMS)
}

func writeMilestone(ctx context.Context, path string, v book.VerifyResult, m book.Milestone) (bool, error) {
	b, err := book.OpenExisting(path)
	if err != nil {
		return false, err
	}
	defer b.Close()
	var duplicate bool
	err = b.Change(0, "milestone", func(x *book.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if old, ok := x.MilestoneFor(m.Phase); ok && m.SameSeal(old) {
			duplicate = true
			return nil
		}
		if !x.MatchesSnapshot(v) || m.SourceHead != v.HeadSHA256 {
			return book.ErrDenied
		}
		x.Put(m)
		return nil
	})
	return duplicate, err
}

func runMilestone(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, err := fmt.Fprintln(out, milestoneUsage)
		return err
	}
	u, err := user.Current()
	if err != nil || !filepath.IsAbs(u.HomeDir) {
		return milestoneBlocked(out, args)
	}
	return runMilestoneWithTrust(ctx, args, out, filepath.Join(u.HomeDir, ".config/df/milestone-trust.json"))
}

func milestoneBlocked(out io.Writer, args []string) error {
	if rawArgsRequestJSON(args) {
		fmt.Fprintln(out, `{"ok":false,"code":"MILESTONE_BLOCKED","retryable":false}`)
	}
	return fault.New("MILESTONE_BLOCKED", "Check the private signer pin, signed matrix, phase and current verified Book head before retrying")
}

func runMilestoneWithTrust(ctx context.Context, args []string, out io.Writer, trustPath string) error {
	blocked := func() error { return milestoneBlocked(out, args) }
	opt := map[string]string{}
	for i := 0; i < len(args); i++ {
		key, value, supplied := bookOption(args[i])
		if _, exists := opt[key]; exists {
			return blocked()
		}
		switch key {
		case "json", "write":
			if !supplied {
				value = "true"
			} else if value != "true" && value != "false" {
				return blocked()
			}
		case "phase", "book", "evidence":
			if !supplied {
				i++
				if i >= len(args) || strings.HasPrefix(args[i], "-") {
					return blocked()
				}
				value = args[i]
			}
			if strings.TrimSpace(value) == "" {
				return blocked()
			}
		default:
			return blocked()
		}
		opt[key] = value
	}
	phase, path, write := opt["phase"], opt["book"], opt["write"] == "true"
	var trust milestoneTrust
	var evidence milestoneEvidence
	if phase != "M1" && phase != "M2" || path == "" || opt["evidence"] == "" || ctx.Err() != nil ||
		readMilestoneJSON(trustPath, &trust) != nil || readMilestoneJSON(opt["evidence"], &evidence) != nil || evidence.Manifest.Phase != phase {
		return blocked()
	}
	m, err := book.NewMilestone(evidence.Manifest, trust.SignerKey, evidence.Signature)
	if err != nil {
		return blocked()
	}
	v, err := book.VerifyContext(ctx, path)
	if err != nil {
		return blocked()
	}
	duplicate, err := verifyMilestone(v, m, trust, time.Now().UnixMilli())
	if err != nil || phase == "M2" && !verifiedM1(ctx, path, v.State, trust) || ctx.Err() != nil {
		return blocked()
	}
	if write && !duplicate {
		duplicate, err = writeMilestone(ctx, path, v, m)
		if err != nil {
			return blocked()
		}
	}
	if opt["json"] == "true" {
		return json.NewEncoder(out).Encode(map[string]any{"ok": true, "phase": phase, "written": write && !duplicate,
			"duplicate": duplicate, "manifest_sha256": m.ManifestSHA256})
	}
	_, err = fmt.Fprintf(out, "ok=true phase=%s written=%t duplicate=%t manifest_sha256=%s\n", phase, write && !duplicate, duplicate, m.ManifestSHA256)
	return err
}
