package specreview

import (
	"bufio"
	"bytes"
	"df3/internal/fault"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

const maxSessionLogBytes = 64 << 20 // 64 MiB

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// TranscriptToolCall represents a tool invocation inside a PLANNER_RESPONSE entry.
type TranscriptToolCall struct {
	Name      string          `json:"name"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Args      json.RawMessage `json:"args"`
	Input     json.RawMessage `json:"input"`
}

// TranscriptEntry represents one JSONL line in Antigravity transcript_full.jsonl.
type TranscriptEntry struct {
	StepIndex       int                  `json:"step_index"`
	Type            string               `json:"type"`
	Source          string               `json:"source"`
	CreatedAt       any                  `json:"created_at"`
	Content         any                  `json:"content"`
	Model           string               `json:"model"`
	ToolCalls       []TranscriptToolCall `json:"tool_calls"`
	TruncatedFields json.RawMessage      `json:"truncated_fields"`
}

// SessionLog holds the validated untruncated session transcript bytes and metadata.
type SessionLog struct {
	SessionID    string
	Source       string // "transcript_full" or "session_log"
	ResolvedPath string
	RawBytes     []byte
	SHA256       string
	MessageCount int
	MaxStep      int
	Entries      []TranscriptEntry
}

// ValidSessionID reports whether id is a canonical UUID.
func ValidSessionID(id string) bool {
	return uuidRe.MatchString(strings.TrimSpace(id))
}

// DefaultTrustedSessionRoots builds the canonical Antigravity brain roots from
// the enrolled project home and current user home.
func DefaultTrustedSessionRoots(enrolledHome string) []string {
	var roots []string
	add := func(base string) {
		if base == "" || !filepath.IsAbs(base) {
			return
		}
		for _, rel := range []string{
			filepath.Join(".gemini", "antigravity-cli", "brain"),
			filepath.Join(".gemini", "antigravity", "brain"),
		} {
			cand := filepath.Join(base, rel)
			if !slices.Contains(roots, cand) {
				roots = append(roots, cand)
			}
		}
	}
	add(enrolledHome)
	if home, err := os.UserHomeDir(); err == nil {
		add(home)
	}
	return roots
}

// LoadSessionLog resolves, validates, and parses the untruncated session transcript
// against trusted roots, live canonical max_step, and --min-step.
func LoadSessionLog(sessionID, explicitLogPath string, trustedRoots []string, minStep int) (SessionLog, error) {
	sessionID = strings.TrimSpace(sessionID)
	if !ValidSessionID(sessionID) {
		return SessionLog{}, fault.New("SESSION_ID_INVALID", "Session ID must be a valid canonical UUID")
	}

	resolvedRoots := make([]string, 0, len(trustedRoots))
	for _, r := range trustedRoots {
		if r == "" || !filepath.IsAbs(r) {
			continue
		}
		if realR, err := filepath.EvalSymlinks(r); err == nil {
			if !slices.Contains(resolvedRoots, realR) {
				resolvedRoots = append(resolvedRoots, realR)
			}
		}
	}
	if len(resolvedRoots) == 0 {
		return SessionLog{}, fault.New("SESSION_LOG_UNTRUSTED", "No existing trusted session root found")
	}

	canonicalPath := findCanonicalTranscript(resolvedRoots, sessionID)

	var targetPath string
	source := "transcript_full"
	if strings.TrimSpace(explicitLogPath) != "" {
		source = "session_log"
		cleanExplicit := filepath.Clean(explicitLogPath)
		if strings.HasPrefix(cleanExplicit, "/opt/recallsvc") || strings.Contains(cleanExplicit, "recallsvc") {
			return SessionLog{}, fault.New("SESSION_LOG_UNTRUSTED", "Refusing clipped recallsvc session log")
		}
		realPath, err := filepath.EvalSymlinks(cleanExplicit)
		if err != nil || !filepath.IsAbs(realPath) {
			return SessionLog{}, fault.New("SESSION_LOG_UNTRUSTED", "Session log path does not exist or cannot be resolved")
		}
		if !isInsideAnyRoot(realPath, resolvedRoots) {
			return SessionLog{}, fault.New("SESSION_LOG_UNTRUSTED", "Session log must reside under an enrolled trusted session root")
		}
		targetPath = realPath
	} else {
		if canonicalPath == "" {
			return SessionLog{}, fault.New("SESSION_LOG_MISSING", "Canonical transcript_full.jsonl not found under trusted session roots")
		}
		targetPath = canonicalPath
	}

	raw, err := readRegularSessionFile(targetPath)
	if err != nil {
		return SessionLog{}, err
	}
	entries, maxStep, substantiveSteps, err := parseTranscriptJSONL(raw)
	if err != nil {
		return SessionLog{}, err
	}

	// Trusted upper bound: compare against live canonical transcript_full.jsonl head if present.
	liveMaxStep := maxStep
	if canonicalPath != "" {
		var liveRaw []byte
		if canonicalPath == targetPath {
			// Re-check live canonical head on disk to guard against concurrent writes / stale reads.
			if fresh, fErr := readRegularSessionFile(canonicalPath); fErr == nil {
				liveRaw = fresh
			}
		} else {
			if fresh, fErr := readRegularSessionFile(canonicalPath); fErr == nil {
				liveRaw = fresh
			}
		}
		if len(liveRaw) > 0 {
			_, canonMax, canonSubstantive, canonErr := parseTranscriptJSONL(liveRaw)
			if canonErr != nil {
				return SessionLog{}, canonErr
			}
			if canonMax > liveMaxStep {
				liveMaxStep = canonMax
			}
			// Verify zero dropped substantive USER_INPUT/PLANNER_RESPONSE steps.
			for step := range canonSubstantive {
				if !substantiveSteps[step] {
					return SessionLog{}, fault.New("SESSION_LOG_INCOMPLETE", "Session log drops substantive USER_INPUT or PLANNER_RESPONSE steps present in canonical transcript")
				}
			}
		}
	}

	requiredMax := liveMaxStep
	if minStep > requiredMax {
		requiredMax = minStep
	}
	if maxStep < requiredMax {
		return SessionLog{}, fault.New("SESSION_LOG_INCOMPLETE", "Session log max step is behind trusted upper bound")
	}

	return SessionLog{
		SessionID:    sessionID,
		Source:       source,
		ResolvedPath: targetPath,
		RawBytes:     raw,
		SHA256:       sha256Hex(raw),
		MessageCount: len(entries),
		MaxStep:      maxStep,
		Entries:      entries,
	}, nil
}

func findCanonicalTranscript(resolvedRoots []string, sessionID string) string {
	for _, root := range resolvedRoots {
		cand := filepath.Join(root, sessionID, ".system_generated", "logs", "transcript_full.jsonl")
		realCand, err := filepath.EvalSymlinks(cand)
		if err != nil {
			continue
		}
		if isInsideRoot(realCand, root) {
			if fi, err := os.Stat(realCand); err == nil && fi.Mode().IsRegular() {
				return realCand
			}
		}
	}
	return ""
}

func isInsideAnyRoot(path string, roots []string) bool {
	for _, r := range roots {
		if isInsideRoot(path, r) {
			return true
		}
	}
	return false
}

func isInsideRoot(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel) && rel != "."
}

func readRegularSessionFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fault.New("SESSION_LOG_UNTRUSTED", "Cannot open session log without following symlinks")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > maxSessionLogBytes {
		return nil, fault.New("SESSION_LOG_INCOMPLETE", "Session log must be a non-empty regular file within size limits")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSessionLogBytes+1))
	if err != nil || int64(len(raw)) > maxSessionLogBytes {
		return nil, fault.New("SESSION_LOG_INCOMPLETE", "Session log read failed or exceeded size limit")
	}
	return raw, nil
}

func isSubstantiveStepType(t string) bool {
	u := strings.ToUpper(strings.TrimSpace(t))
	return u == "USER_INPUT" ||
		u == "PLANNER_RESPONSE" ||
		strings.HasSuffix(u, "_USER_INPUT") ||
		strings.HasSuffix(u, "_PLANNER_RESPONSE")
}

func hasTruncatedFields(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) || bytes.Equal(trimmed, []byte("{}")) {
		return false
	}
	return true
}

func parseTranscriptJSONL(raw []byte) ([]TranscriptEntry, int, map[int]bool, error) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), maxSessionLogBytes)
	var entries []TranscriptEntry
	maxStep := 0
	substantive := map[int]bool{}
	hasUser := false
	hasPlanner := false
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e TranscriptEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, 0, nil, fault.New("SESSION_LOG_INCOMPLETE", "Malformed JSONL entry in session log")
		}
		if hasTruncatedFields(e.TruncatedFields) {
			return nil, 0, nil, fault.New("SESSION_LOG_INCOMPLETE", "Session log contains unresolved truncated_fields")
		}
		if e.StepIndex > maxStep {
			maxStep = e.StepIndex
		}
		if isSubstantiveStepType(e.Type) {
			substantive[e.StepIndex] = true
			u := strings.ToUpper(strings.TrimSpace(e.Type))
			if strings.Contains(u, "USER_INPUT") {
				hasUser = true
			}
			if strings.Contains(u, "PLANNER_RESPONSE") {
				hasPlanner = true
			}
		}
		entries = append(entries, e)
	}
	if err := sc.Err(); err != nil {
		return nil, 0, nil, fault.New("SESSION_LOG_INCOMPLETE", "Failed to scan session log")
	}
	if len(entries) == 0 || !hasUser || !hasPlanner {
		return nil, 0, nil, fault.New("SESSION_LOG_INCOMPLETE", "Session log is missing substantive USER_INPUT or PLANNER_RESPONSE steps")
	}
	return entries, maxStep, substantive, nil
}

// NormalizeFamily maps a model name, provider name, or family string to a canonical
// Darkfactory model family ("google", "openai", "deepseek", "anthropic", "devin").
func NormalizeFamily(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	switch {
	case strings.Contains(s, "deepseek"):
		return "deepseek"
	case s == "google" || strings.Contains(s, "gemini") || strings.Contains(s, "google"):
		return "google"
	case s == "openai" || s == "codex" || strings.Contains(s, "gpt") || strings.Contains(s, "openai") || strings.Contains(s, "codex"):
		return "openai"
	case s == "anthropic" || strings.Contains(s, "claude") || strings.Contains(s, "opus") || strings.Contains(s, "sonnet") || strings.Contains(s, "haiku") || strings.Contains(s, "anthropic"):
		return "anthropic"
	case s == "devin" || strings.Contains(s, "swe-") || strings.Contains(s, "devin"):
		return "devin"
	default:
		return ""
	}
}

func isWriteToolName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if idx := strings.LastIndex(n, ":"); idx >= 0 {
		n = n[idx+1:]
	}
	switch n {
	case "write_file", "edit_file", "write_to_file", "replace_file_content", "multi_replace_file_content", "create_file", "patch_file":
		return true
	default:
		return false
	}
}

func extractToolTargetPaths(tc TranscriptToolCall) []string {
	var paths []string
	for _, blob := range []json.RawMessage{tc.Arguments, tc.Args, tc.Input} {
		trimmed := bytes.TrimSpace(blob)
		if len(trimmed) == 0 {
			continue
		}
		// Arguments may be a JSON string containing encoded JSON.
		var asStr string
		if json.Unmarshal(trimmed, &asStr) == nil && strings.HasPrefix(strings.TrimSpace(asStr), "{") {
			trimmed = []byte(asStr)
		}
		var obj map[string]any
		if json.Unmarshal(trimmed, &obj) != nil {
			continue
		}
		for _, k := range []string{"Path", "path", "TargetFile", "target_file", "file_path", "FilePath"} {
			if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
				paths = append(paths, strings.TrimSpace(v))
			}
		}
	}
	return paths
}

func toolPathMatchesDoc(repo, targetPath, docRel string) bool {
	cleanDoc := filepath.ToSlash(filepath.Clean(docRel))
	cleanTarget := filepath.ToSlash(filepath.Clean(targetPath))
	if cleanTarget == cleanDoc {
		return true
	}
	if repo != "" {
		joined := filepath.ToSlash(filepath.Clean(filepath.Join(repo, filepath.FromSlash(cleanDoc))))
		if cleanTarget == joined {
			return true
		}
		if realRepo, err := filepath.EvalSymlinks(repo); err == nil {
			joinedReal := filepath.ToSlash(filepath.Clean(filepath.Join(realRepo, filepath.FromSlash(cleanDoc))))
			if cleanTarget == joinedReal {
				return true
			}
		}
	}
	return strings.HasSuffix(cleanTarget, "/"+cleanDoc)
}

// ResolveAuthorProvenance extracts per-document authoring model families from
// PLANNER_RESPONSE tool_calls and Git commit metadata, cross-checking against
// optional --author-family.
func ResolveAuthorProvenance(repo string, pkt Packet, log SessionLog, declaredAuthorFamily string) ([]string, error) {
	docs := []string{pkt.SpecPath, pkt.PlanPath}
	if pkt.TicketsPath != "" {
		docs = append(docs, pkt.TicketsPath)
	}

	var declared []string
	if strings.TrimSpace(declaredAuthorFamily) != "" {
		for part := range strings.SplitSeq(declaredAuthorFamily, ",") {
			fam := NormalizeFamily(part)
			if fam == "" {
				return nil, fault.New("AUTHOR_FAMILY_INVALID", "Unknown --author-family; expected google, openai, deepseek, anthropic, or devin")
			}
			if !slices.Contains(declared, fam) {
				declared = append(declared, fam)
			}
		}
		slices.Sort(declared)
	}

	allFamilies := map[string]bool{}
	anyExtracted := map[string]bool{}

	for _, doc := range docs {
		docFams := map[string]bool{}

		// 1. Extract from PLANNER_RESPONSE tool_calls touching this document.
		for _, entry := range log.Entries {
			u := strings.ToUpper(strings.TrimSpace(entry.Type))
			if !strings.Contains(u, "PLANNER_RESPONSE") {
				continue
			}
			fam := NormalizeFamily(entry.Model)
			if fam == "" {
				fam = NormalizeFamily(entry.Source)
			}
			for _, tc := range entry.ToolCalls {
				toolName := tc.Name
				if toolName == "" {
					toolName = tc.Tool
				}
				if !isWriteToolName(toolName) {
					continue
				}
				for _, tp := range extractToolTargetPaths(tc) {
					if toolPathMatchesDoc(repo, tp, doc) {
						if fam == "" {
							return nil, fault.New("AUTHOR_PROVENANCE_MISSING", "Transcript edit to reviewed document has ambiguous or unknown authoring model family")
						}
						docFams[fam] = true
						anyExtracted[fam] = true
					}
				}
			}
		}

		// 2. Extract from Git commit metadata for already-committed files.
		for _, fam := range gitDocAuthorFamilies(repo, doc) {
			docFams[fam] = true
			anyExtracted[fam] = true
		}

		if len(docFams) == 0 {
			if len(declared) == 0 {
				return nil, fault.New("AUTHOR_PROVENANCE_MISSING", "Reviewed document has neither transcript authorship nor Git/declared provenance")
			}
			for _, d := range declared {
				allFamilies[d] = true
			}
		} else {
			for f := range docFams {
				allFamilies[f] = true
			}
		}
	}

	// Cross-check declared --author-family against extracted provenance.
	if len(declared) > 0 && len(anyExtracted) > 0 {
		for ext := range anyExtracted {
			if !slices.Contains(declared, ext) {
				return nil, fault.New("AUTHOR_FAMILY_MISMATCH", "Declared --author-family disagrees with extracted document provenance")
			}
		}
		for _, dec := range declared {
			if !anyExtracted[dec] {
				return nil, fault.New("AUTHOR_FAMILY_MISMATCH", "Declared --author-family disagrees with extracted document provenance")
			}
		}
	}

	out := make([]string, 0, len(allFamilies))
	for f := range allFamilies {
		out = append(out, f)
	}
	slices.Sort(out)
	if len(out) == 0 {
		return nil, fault.New("AUTHOR_PROVENANCE_MISSING", "Unable to determine authoring model family")
	}
	return out, nil
}

func gitDocAuthorFamilies(repo, docRel string) []string {
	if repo == "" {
		return nil
	}
	cmd := exec.Command("git", "-C", repo, "log", "-n", "10", "--format=%an%n%ae%n%B", "--", docRel)
	out, err := cmd.Output()
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return nil
	}
	found := map[string]bool{}
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		// Check explicit trailers or model/family identifiers in commit metadata.
		for _, prefix := range []string{"author-family:", "model-family:", "model:", "co-authored-by:"} {
			if after, ok := strings.CutPrefix(lower, prefix); ok {
				for part := range strings.SplitSeq(after, ",") {
					if fam := NormalizeFamily(part); fam != "" {
						found[fam] = true
					}
				}
			}
		}
	}
	res := make([]string, 0, len(found))
	for f := range found {
		res = append(res, f)
	}
	slices.Sort(res)
	return res
}
