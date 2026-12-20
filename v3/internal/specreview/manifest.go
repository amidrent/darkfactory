package specreview

import (
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/strict"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

const maxPacketFileBytes = 8 << 20 // 8 MiB per reviewed document

// PlanTicket is the minimal subset of a plan.json ticket inspected during Stage 3.
type PlanTicket struct {
	IDRef         string   `json:"id_ref"`
	Title         string   `json:"title"`
	DoD           string   `json:"dod"`
	AllowedPaths  []string `json:"allowed_paths"`
	SecurityAudit bool     `json:"security_audit"`
}

// PlanDoc is the minimal subset of plan.json inspected during Stage 3.
type PlanDoc struct {
	PlanID      string       `json:"plan_id"`
	Project     string       `json:"project"`
	Profile     string       `json:"profile"`
	SpecPath    string       `json:"spec_path"`
	TicketsPath string       `json:"tickets_path"`
	Tickets     []PlanTicket `json:"tickets"`
}

// Packet holds the single-read verified bytes and digests of the reviewed documents.
type Packet struct {
	Project        string
	SpecPath       string
	PlanPath       string
	TicketsPath    string
	Profile        string
	SpecBytes      []byte
	PlanBytes      []byte
	TicketsBytes   []byte
	SpecSHA256     string
	PlanSHA256     string
	TicketsSHA256  string
	ManifestSHA256 string
	Plan           PlanDoc
}

// ReadPacket reads spec, plan, and optional tickets exactly once into memory from
// the enrolled repository, verifying clean repo-relative paths and symlink confinement.
func ReadPacket(repo, project, specPath, planPath, ticketsPath string) (Packet, error) {
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil || !filepath.IsAbs(realRepo) {
		return Packet{}, fault.New("REPO_INVALID", "Enrolled repository path must exist and be absolute")
	}
	cleanSpec, ok := book.CleanRepoRelPath(specPath)
	if !ok {
		return Packet{}, fault.New("SPEC_PATH_INVALID", "Spec path must be a clean repo-relative path")
	}
	cleanPlan, ok := book.CleanRepoRelPath(planPath)
	if !ok {
		return Packet{}, fault.New("PLAN_PATH_INVALID", "Plan path must be a clean repo-relative path")
	}
	cleanTickets := ""
	if strings.TrimSpace(ticketsPath) != "" {
		c, ok := book.CleanRepoRelPath(ticketsPath)
		if !ok {
			return Packet{}, fault.New("TICKETS_PATH_INVALID", "Tickets path must be a clean repo-relative path")
		}
		cleanTickets = c
	}

	specBytes, err := readRepoFile(realRepo, cleanSpec, "SPEC_READ")
	if err != nil {
		return Packet{}, err
	}
	planBytes, err := readRepoFile(realRepo, cleanPlan, "PLAN_READ")
	if err != nil {
		return Packet{}, err
	}
	var ticketsBytes []byte
	var ticketsSHA string
	if cleanTickets != "" {
		ticketsBytes, err = readRepoFile(realRepo, cleanTickets, "TICKETS_READ")
		if err != nil {
			return Packet{}, err
		}
		ticketsSHA = sha256Hex(ticketsBytes)
	}

	if _, ok := strict.Object(planBytes); !ok {
		return Packet{}, fault.New("PLAN_JSON", "Plan file must be a valid unambiguous JSON object")
	}
	var plan PlanDoc
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		return Packet{}, fault.New("PLAN_JSON", "Failed to decode plan JSON")
	}
	if plan.Project != "" && plan.Project != project {
		return Packet{}, fault.New("PLAN_PROJECT_MISMATCH", "Plan project does not match --project")
	}
	profile := strings.TrimSpace(plan.Profile)
	if profile == "" {
		profile = book.ProfileFeature
	}
	if !book.ValidProfile(profile) {
		return Packet{}, fault.New("PLAN_PROFILE", "Plan profile must be quick, feature, hardened, or research")
	}

	pkt := Packet{
		Project:       project,
		SpecPath:      cleanSpec,
		PlanPath:      cleanPlan,
		TicketsPath:   cleanTickets,
		Profile:       profile,
		SpecBytes:     specBytes,
		PlanBytes:     planBytes,
		TicketsBytes:  ticketsBytes,
		SpecSHA256:    sha256Hex(specBytes),
		PlanSHA256:    sha256Hex(planBytes),
		TicketsSHA256: ticketsSHA,
		Plan:          plan,
	}
	pkt.ManifestSHA256 = ComputeManifestSHA256(
		pkt.Project,
		pkt.SpecPath,
		pkt.PlanPath,
		pkt.TicketsPath,
		pkt.Profile,
		pkt.SpecBytes,
		pkt.PlanBytes,
		pkt.TicketsBytes,
	)
	return pkt, nil
}

func readRepoFile(realRepo, relPath, code string) ([]byte, error) {
	joined := filepath.Join(realRepo, filepath.FromSlash(relPath))
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return nil, fault.New(code, "Reviewed document is missing or unreadable")
	}
	rel, err := filepath.Rel(realRepo, resolved)
	if err != nil || !filepath.IsLocal(rel) || rel == "." || strings.HasPrefix(rel, ".git"+string(os.PathSeparator)) || rel == ".git" {
		return nil, fault.New(code, "Reviewed document escapes enrolled repository")
	}
	f, err := os.OpenFile(resolved, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fault.New(code, "Failed to open reviewed document")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > maxPacketFileBytes {
		return nil, fault.New(code, "Reviewed document must be a non-empty regular file within size limits")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPacketFileBytes+1))
	if err != nil || int64(len(raw)) != fi.Size() {
		return nil, fault.New(code, "Reviewed document changed during read")
	}
	if err := runtime.CheckDraftHygiene("HYGIENE_SPEC_DRAFT", relPath, raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// ComputeManifestSHA256 computes the canonical length-prefixed SHA-256 digest over
// (project, spec_path, plan_path, tickets_path, profile, spec_bytes, plan_bytes, tickets_bytes).
func ComputeManifestSHA256(project, specPath, planPath, ticketsPath, profile string, specBytes, planBytes, ticketsBytes []byte) string {
	h := sha256.New()
	writeField := func(label string, b []byte) {
		fmt.Fprintf(h, "%s=%d:", label, len(b))
		_, _ = h.Write(b)
		_, _ = h.Write([]byte{'\n'})
	}
	writeField("project", []byte(project))
	writeField("spec_path", []byte(specPath))
	writeField("plan_path", []byte(planPath))
	writeField("tickets_path", []byte(ticketsPath))
	writeField("profile", []byte(profile))
	writeField("spec_bytes", specBytes)
	writeField("plan_bytes", planBytes)
	writeField("tickets_bytes", ticketsBytes)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum)
}

// TargetsOffensiveHarness is the shared D-137 path policy for Stage 3 and the
// engine. A trailing slash denotes a directory scope, including its children.
func TargetsOffensiveHarness(p string) bool {
	raw := filepath.ToSlash(strings.TrimSpace(p))
	clean := path.Clean(raw)
	dir := strings.HasSuffix(raw, "/")
	if dir {
		if clean == "." {
			return true // The whole repository includes every harness root.
		}
		clean += "/"
	}
	for _, root := range []string{"redteam/", "red-team/", "exploits/", "fuzz/prompt-injection/", "security/offensive/"} {
		if strings.HasPrefix(clean, root) || dir && strings.HasPrefix(root, clean) {
			return true
		}
	}
	return false
}

// IsSecurityAudit considers only structured ticket metadata, never quoted prose.
func IsSecurityAudit(pkt Packet) bool {
	for _, t := range pkt.Plan.Tickets {
		if t.SecurityAudit {
			return true
		}
		for _, ap := range t.AllowedPaths {
			if TargetsOffensiveHarness(ap) {
				return true
			}
		}
	}
	return false
}

// DefaultStoreDir returns the permanent private spec-reviews store root outside /tmp (D-63).
// It returns <home>/.local/state/df-live/spec-reviews whenever df-live exists or df3-live does
// not exist, falling back to <home>/.local/state/df3-live/spec-reviews only pre-migration.
func DefaultStoreDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", fault.New("STORE_DIR", "Cannot resolve user home directory for spec-reviews store")
	}
	cleanHome := filepath.Clean(home)
	stateRoot := filepath.Join(cleanHome, ".local", "state")
	dfLive := filepath.Join(stateRoot, "df-live")
	df3Live := filepath.Join(stateRoot, "df3-live")
	if info, err := os.Stat(dfLive); err == nil && info.IsDir() {
		return filepath.Join(dfLive, "spec-reviews"), nil
	}
	if info, err := os.Stat(df3Live); err == nil && info.IsDir() {
		return filepath.Join(df3Live, "spec-reviews"), nil
	}
	return filepath.Join(dfLive, "spec-reviews"), nil
}

// CandidateStoreDirs returns the ordered, deduplicated permanent spec-reviews store roots
// for home: canonical df-live first, followed by 1-release compat df3-live.
// When home is empty, os.UserHomeDir() is used.
func CandidateStoreDirs(home string) []string {
	home = strings.TrimSpace(home)
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		home = strings.TrimSpace(h)
	}
	if home == "" || !filepath.IsAbs(home) {
		return nil
	}
	cleanHome := filepath.Clean(home)
	return []string{
		filepath.Join(cleanHome, ".local", "state", "df-live", "spec-reviews"),
		filepath.Join(cleanHome, ".local", "state", "df3-live", "spec-reviews"),
	}
}

// ResolvedBundle describes a verified, hash-matched permanent spec review report
// and its sibling immutable snapshots resolved from a single store root.
type ResolvedBundle struct {
	StoreRoot      string
	ReportAbsPath  string
	SpecSnapPath   string
	PlanSnapPath   string
	TicketSnapPath string
}

// ResolveReviewBundle resolves snapshots next to the pinned report, never by
// searching the round. This accepts case/rN[/run]/report.json and historical
// project/case/round-N/report.json with the same verification in both layouts
// (report.json + spec.snapshot + plan.snapshot + optional tickets.snapshot when
// ticketsSHA is non-empty) across candidate store roots. It enforces symlink
// confinement, regular bounded files, and exact SHA-256 verification, failing
// closed with SPEC_REVIEW_STALE when no complete bundle exists, when any
// candidate root holds a partial/corrupt copy, or when candidate roots hold
// conflicting copies of the same reportRelPath.
func ResolveReviewBundle(roots []string, allowTemp bool, reportRelPath, reportSHA, specSHA, planSHA, ticketsSHA string) (ResolvedBundle, error) {
	cleanRel, ok := book.CleanRepoRelPath(reportRelPath)
	if !ok || cleanRel != reportRelPath || path.Base(cleanRel) != "report.json" || path.Dir(cleanRel) == "." {
		return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "SpecReview is missing valid permanent report path")
	}
	reportSHA = strings.TrimSpace(reportSHA)
	specSHA = strings.TrimSpace(specSHA)
	planSHA = strings.TrimSpace(planSHA)
	ticketsSHA = strings.TrimSpace(ticketsSHA)
	if reportSHA == "" || specSHA == "" || planSHA == "" {
		return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "SpecReview is missing required permanent bundle hashes")
	}
	if len(roots) == 0 {
		return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "No candidate spec-reviews store directories provided")
	}

	var uniqueRoots []string
	seen := make(map[string]bool, len(roots))
	for _, rawRoot := range roots {
		cleanStore, err := ValidateStoreDir(rawRoot, allowTemp)
		if err != nil {
			return ResolvedBundle{}, err
		}
		if _, err := os.Lstat(cleanStore); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "Spec-reviews store directory is unreadable")
		}
		realStore, err := filepath.EvalSymlinks(cleanStore)
		if err != nil {
			return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "Spec-reviews store directory is invalid")
		}
		if _, err := ValidateStoreDir(realStore, allowTemp); err != nil {
			return ResolvedBundle{}, err
		}
		st, err := os.Stat(realStore)
		if err != nil || !st.IsDir() {
			return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "Spec-reviews store path is not a directory")
		}
		if !seen[realStore] {
			seen[realStore] = true
			uniqueRoots = append(uniqueRoots, realStore)
		}
	}

	roundDirRel := path.Dir(cleanRel)
	var matched ResolvedBundle
	found := false

	for _, realStore := range uniqueRoots {
		roundDirAbs := filepath.Join(realStore, filepath.FromSlash(roundDirRel))
		fi, err := os.Lstat(roundDirAbs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "Spec review round directory is unreadable")
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "Spec review round path must be a real directory")
		}
		realRoundDir, err := filepath.EvalSymlinks(roundDirAbs)
		if err != nil {
			return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "Spec review round directory is invalid")
		}
		relDir, err := filepath.Rel(realStore, realRoundDir)
		if err != nil || !filepath.IsLocal(relDir) || relDir == "." || realRoundDir != roundDirAbs {
			return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "Spec review round directory escapes store directory")
		}

		reportAbs, err := verifyBundleFile(realStore, filepath.Join(realRoundDir, "report.json"), reportSHA)
		if err != nil {
			return ResolvedBundle{}, err
		}
		specAbs, err := verifyBundleFile(realStore, filepath.Join(realRoundDir, "spec.snapshot"), specSHA)
		if err != nil {
			return ResolvedBundle{}, err
		}
		planAbs, err := verifyBundleFile(realStore, filepath.Join(realRoundDir, "plan.snapshot"), planSHA)
		if err != nil {
			return ResolvedBundle{}, err
		}
		ticketAbs := ""
		ticketCand := filepath.Join(realRoundDir, "tickets.snapshot")
		if ticketsSHA != "" {
			ticketAbs, err = verifyBundleFile(realStore, ticketCand, ticketsSHA)
			if err != nil {
				return ResolvedBundle{}, err
			}
		} else if _, lErr := os.Lstat(ticketCand); !errors.Is(lErr, os.ErrNotExist) {
			return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "Unexpected tickets.snapshot present in spec review bundle")
		}

		if !found {
			matched = ResolvedBundle{
				StoreRoot:      realStore,
				ReportAbsPath:  reportAbs,
				SpecSnapPath:   specAbs,
				PlanSnapPath:   planAbs,
				TicketSnapPath: ticketAbs,
			}
			found = true
		}
	}

	if !found {
		return ResolvedBundle{}, fault.New("SPEC_REVIEW_STALE", "Permanent spec review bundle not found in any candidate store")
	}
	return matched, nil
}

func verifyBundleFile(realStore, absPath, expectedSHA string) (string, error) {
	fi, err := os.Lstat(absPath)
	if err != nil {
		return "", fault.New("SPEC_REVIEW_STALE", "Permanent spec review artifact is missing or unreadable")
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return "", fault.New("SPEC_REVIEW_STALE", "Permanent spec review artifact must not be a symlink")
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", fault.New("SPEC_REVIEW_STALE", "Permanent spec review artifact is missing or unreadable")
	}
	rel, err := filepath.Rel(realStore, resolved)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return "", fault.New("SPEC_REVIEW_STALE", "Permanent spec review artifact escapes store directory")
	}
	f, err := os.OpenFile(resolved, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", fault.New("SPEC_REVIEW_STALE", "Permanent spec review artifact is unreadable")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > maxPacketFileBytes {
		return "", fault.New("SPEC_REVIEW_STALE", "Permanent spec review artifact must be a non-empty regular file within size limits")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPacketFileBytes+1))
	if err != nil || int64(len(raw)) != st.Size() {
		return "", fault.New("SPEC_REVIEW_STALE", "Permanent spec review artifact changed during read")
	}
	if sha256Hex(raw) != expectedSHA {
		return "", fault.New("SPEC_REVIEW_STALE", "Permanent spec review artifact SHA-256 mismatch")
	}
	return resolved, nil
}

// ValidateStoreDir ensures the permanent spec-reviews store resides outside /tmp (D-63).
func ValidateStoreDir(dir string, allowTempForTest bool) (string, error) {
	if strings.TrimSpace(dir) == "" || !filepath.IsAbs(dir) {
		return "", fault.New("STORE_DIR", "Spec-reviews store directory must be an absolute path")
	}
	clean := filepath.Clean(dir)
	if !allowTempForTest {
		if clean == "/tmp" || strings.HasPrefix(clean, "/tmp/") || clean == "/var/tmp" || strings.HasPrefix(clean, "/var/tmp/") {
			return "", fault.New("STORE_DIR_TMP", "Permanent spec-reviews store must reside outside /tmp (D-63)")
		}
	}
	return clean, nil
}

// StoredArtifacts describes the permanent 0600 report and immutable snapshots written to disk.
type StoredArtifacts struct {
	ReportRelPath  string
	ReportAbsPath  string
	ReportSHA256   string
	SpecSnapPath   string
	PlanSnapPath   string
	TicketSnapPath string
}

// Build the permanent report from the same aggregate that will go into Book.
func writePanelArtifacts(storeDir string, allowTemp bool, pkt Packet, sr book.SpecReview, securityAudit bool, endAt int64) (StoredArtifacts, error) {
	findings := make([]map[string]any, 0, len(sr.Findings))
	for _, f := range sr.Findings {
		findings = append(findings, map[string]any{
			"ID": f.ID, "Category": f.Category, "ResolutionMarker": f.ResolutionMarker,
			"Status": f.Status, "EvidenceRef": f.EvidenceRef, "found_by": f.FoundBy, "run_ids": f.RunIDs,
		})
	}
	reportDoc := map[string]any{
		"case_id":         sr.CaseID,
		"round":           sr.Round,
		"previous_id":     sr.PreviousID,
		"project":         sr.Project,
		"run_id":          sr.RunID,
		"panel_size":      sr.PanelSize,
		"panel_degraded":  sr.PanelDegraded,
		"members":         sr.Members,
		"spec_path":       sr.SpecPath,
		"plan_path":       sr.PlanPath,
		"tickets_path":    sr.TicketsPath,
		"profile":         sr.Profile,
		"manifest_sha256": sr.ManifestSHA256,
		"session_id":      sr.SessionID,
		"log_sha256":      sr.LogSHA256,
		"author_families": sr.AuthorFamilies,
		"security_audit":  securityAudit,
		"provider":        sr.Provider,
		"family":          sr.Family,
		"model":           sr.Model,
		"status":          sr.Status,
		"open_findings":   sr.OpenFindings,
		"summary":         sr.Summary,
		"findings":        findings,
		"at":              endAt,
	}
	payload, err := json.MarshalIndent(reportDoc, "", "  ")
	if err != nil {
		return StoredArtifacts{}, err
	}
	return writeBundle(storeDir, allowTemp, pkt, payload, sr.CaseID, fmt.Sprintf("r%d", sr.Round), sr.RunID)
}

// WriteArtifacts retains the historical layout for callers without a Run ID.
func WriteArtifacts(storeDir string, allowTempForTest bool, pkt Packet, caseID string, round int, reportPayload []byte) (StoredArtifacts, error) {
	return writeBundle(storeDir, allowTempForTest, pkt, reportPayload, pkt.Project, caseID, fmt.Sprintf("round-%d", round))
}

// A controller owns only its invocation directory, not the whole round. Create
// the report last so an interrupted write never publishes a partial bundle.
func writeBundle(storeDir string, allowTemp bool, pkt Packet, report []byte, dirs ...string) (StoredArtifacts, error) {
	store, err := ValidateStoreDir(storeDir, allowTemp)
	if err != nil {
		return StoredArtifacts{}, err
	}
	for _, dir := range dirs {
		if !filepath.IsLocal(dir) || dir == "." || filepath.Base(dir) != dir {
			return StoredArtifacts{}, fault.New("STORE_PATH", "Invalid bundle path component")
		}
	}
	reportRel := path.Join(dirs...) + "/report.json"
	if clean, ok := book.CleanRepoRelPath(reportRel); !ok || clean != reportRel {
		return StoredArtifacts{}, fault.New("STORE_PATH", "Invalid report relative path")
	}
	if err := os.MkdirAll(store, 0700); err != nil {
		return StoredArtifacts{}, fault.Wrap("STORE_MKDIR", "Failed to create spec-reviews store", err)
	}
	realStore, err := filepath.EvalSymlinks(store)
	if err != nil {
		return StoredArtifacts{}, fault.New("STORE_DIR", "Cannot resolve spec-reviews store")
	}
	if _, err := ValidateStoreDir(realStore, allowTemp); err != nil {
		return StoredArtifacts{}, err
	}
	root, err := os.OpenRoot(realStore)
	if err != nil {
		return StoredArtifacts{}, fault.Wrap("STORE_DIR", "Cannot open spec-reviews store", err)
	}
	defer root.Close()
	var rel string
	for i, dir := range dirs {
		rel = filepath.Join(rel, dir)
		if err := root.Mkdir(rel, 0700); err != nil {
			if i == len(dirs)-1 || !errors.Is(err, os.ErrExist) {
				return StoredArtifacts{}, fault.Wrap("STORE_MKDIR", "Cannot create unique private bundle directory", err)
			}
			if st, err := root.Lstat(rel); err != nil || !st.IsDir() {
				return StoredArtifacts{}, fault.New("STORE_PATH", "Bundle parent must be a real directory")
			}
		}
	}
	write := func(name string, data []byte) error {
		if len(data) == 0 || len(data) > maxPacketFileBytes {
			return fault.New("STORE_WRITE", "Bundle file outside size limits")
		}
		f, err := root.OpenFile(filepath.Join(rel, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		if _, err = f.Write(data); err == nil {
			err = f.Sync()
		}
		return errors.Join(err, f.Close())
	}
	abs := filepath.Join(realStore, rel)
	art := StoredArtifacts{
		ReportRelPath: reportRel, ReportAbsPath: filepath.Join(abs, "report.json"), ReportSHA256: sha256Hex(report),
		SpecSnapPath: filepath.Join(abs, "spec.snapshot"), PlanSnapPath: filepath.Join(abs, "plan.snapshot"),
	}
	if err := write("spec.snapshot", pkt.SpecBytes); err != nil {
		return StoredArtifacts{}, fault.Wrap("STORE_WRITE", "Failed to write spec snapshot", err)
	}
	if err := write("plan.snapshot", pkt.PlanBytes); err != nil {
		return StoredArtifacts{}, fault.Wrap("STORE_WRITE", "Failed to write plan snapshot", err)
	}
	if pkt.TicketsPath != "" {
		art.TicketSnapPath = filepath.Join(abs, "tickets.snapshot")
		if err := write("tickets.snapshot", pkt.TicketsBytes); err != nil {
			return StoredArtifacts{}, fault.Wrap("STORE_WRITE", "Failed to write tickets snapshot", err)
		}
	}
	if err := write("report.json", report); err != nil {
		return StoredArtifacts{}, fault.Wrap("STORE_WRITE", "Failed to write permanent spec review report", err)
	}
	return art, nil
}

func writeAtomic0600(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".sr-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	defer os.Remove(tmpName)
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0600); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
