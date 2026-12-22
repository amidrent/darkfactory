// Package bridge exposes a loopback-only HTTP adapter connecting Hilbert v3
// directly to the Darkfactory v3 SQLite WAL Book with strict auth and hygiene.
package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/notify"
	"df3/internal/release"
	"df3/internal/strict"
	"df3/internal/telemetry"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultAddr is the default loopback listener address for df3 bridge.
	DefaultAddr = "127.0.0.1:18741"
	// MaxBodyBytes bounds all POST request bodies (64 KiB).
	MaxBodyBytes = 64 * 1024
	// MaxStatusBytes enforces Hilbert v3's 4096-byte status response contract.
	MaxStatusBytes = 4096
	// MaxTokenFileBytes bounds the 0600 bearer token file.
	MaxTokenFileBytes = 4096
)

var (
	tokenRe        = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
	handoffKeyRe   = regexp.MustCompile(`^hf_[0-9a-f]{32}$`)
	operatorKeyRe  = regexp.MustCompile(`^fa_[0-9a-f]{32}$`)
	sha256HexRe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	projectIDRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	taskIDRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)
	channelRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9_/-]{0,63}$`)
	prevSlotsRe    = regexp.MustCompile(`^paused:prev_slots=([1-9][0-9]*)(?::|$)`)
	forbiddenOpRes = []*regexp.Regexp{
		regexp.MustCompile(`\bgit\s+push\b`),
		regexp.MustCompile(`\bforce-push\b`),
		regexp.MustCompile(`\bpush\s+--force\b`),
		regexp.MustCompile(`\bpush\s+-f\b`),
		regexp.MustCompile(`\brm\s+-rf\b`),
		regexp.MustCompile(`\brm\s+-fr\b`),
		regexp.MustCompile(`\bgit\s+reset\s+--hard\b`),
		regexp.MustCompile(`\bgit\s+clean\s+-fd\b`),
		regexp.MustCompile(`\bgit\s+branch\s+-d\b`),
		regexp.MustCompile(`\bdrop\s+table\b`),
		regexp.MustCompile(`\bdelete\s+from\b`),
		regexp.MustCompile(`\btruncate\s+table\b`),
		regexp.MustCompile(`\bshred\s+`),
		regexp.MustCompile(`allowtestdeletion`),
		regexp.MustCompile(`skip_review`),
		regexp.MustCompile(`disable_l1`),
		regexp.MustCompile(`disable_l2`),
		regexp.MustCompile(`disable_review`),
		regexp.MustCompile(`override_gate`),
		regexp.MustCompile(`relax_scope_fence`),
		regexp.MustCompile(`policy\.json`),
		regexp.MustCompile(`darkfactory-dispatcher`),
		regexp.MustCompile(`\bsystemctl\s+restart\b`),
		regexp.MustCompile(`\bsystemctl\s+stop\b`),
		regexp.MustCompile(`\.env`),
		regexp.MustCompile(`token_file`),
		regexp.MustCompile(`credentials\.toml`),
		regexp.MustCompile(`authorized_keys`),
	}
)

var (
	errConflict       = errors.New("idempotency_conflict")
	errUnknownProject = errors.New("unknown_project")
	errUnknownTask    = errors.New("unknown_task")
	errRedStop        = errors.New("red_stop_requires_decision")
	errTextTooLarge   = errors.New("text_too_large")
	errUnsafeInput    = errors.New("unsafe_input")
)

// ValidateAddr ensures the listen address is strictly loopback IPv4 or IPv6
// with an explicit valid port (1..65535).
func ValidateAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fault.New("BRIDGE_ADDR", "Use --addr 127.0.0.1:PORT or [::1]:PORT")
	}
	if host != "127.0.0.1" && host != "::1" {
		return fault.New("BRIDGE_ADDR", "Bridge binds strictly to loopback 127.0.0.1 or [::1]")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portStr {
		return fault.New("BRIDGE_ADDR", "Use an explicit numeric port between 1 and 65535")
	}
	if net.JoinHostPort(host, portStr) != addr {
		return fault.New("BRIDGE_ADDR", "Use canonical loopback host:port notation")
	}
	return nil
}

// LoadToken reads and validates the bearer token from a regular 0600 file.
// Symlinks, non-regular files, wrong permissions, oversized files, and invalid
// bearer characters fail closed.
func LoadToken(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fault.New("BRIDGE_TOKEN", "Supply --token-file pointing to a regular 0600 bearer token file")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fault.New("BRIDGE_TOKEN", "Token file missing, symlinked, or unreadable")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 || fi.Size() < 1 || fi.Size() > MaxTokenFileBytes {
		return "", fault.New("BRIDGE_TOKEN", "Token file must be a regular 0600 file between 1 and 4096 bytes")
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxTokenFileBytes+1))
	if err != nil || int64(len(raw)) != fi.Size() || !utf8.Valid(raw) {
		return "", fault.New("BRIDGE_TOKEN", "Token file changed during read or is not valid UTF-8")
	}
	tok := strings.TrimSuffix(string(raw), "\n")
	tok = strings.TrimSuffix(tok, "\r")
	if tok == "" || !tokenRe.MatchString(tok) {
		return "", fault.New("BRIDGE_TOKEN", "Token file must contain a single valid bearer token")
	}
	return tok, nil
}

// ReadOnlyState opens an existing 0600 Book through the shared verified
// current reader. A cold or changed file agrees with a strict reduction from
// genesis and a matching projection; no database file is mutated or created.
func ReadOnlyState(ctx context.Context, file string) (book.State, string, error) {
	abs, err := filepath.Abs(file)
	if err != nil {
		return book.State{}, "", fault.New("BRIDGE_BOOK", "Supply an existing 0600 --book path")
	}
	fi, err := os.Lstat(abs)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 {
		return book.State{}, "", fault.New("BRIDGE_BOOK", "Select an existing regular 0600 Book")
	}
	s, head, err := book.ReadCurrent(ctx, abs)
	if err != nil {
		if errors.Is(err, notify.ErrBookCorrupt) {
			return book.State{}, "", fault.New("BRIDGE_CHAIN", "The Book event chain is incomplete or corrupt")
		}
		if errors.Is(err, book.ErrDenied) {
			return book.State{}, "", fault.New("BRIDGE_BOOK", "Select an existing regular 0600 Book")
		}
		return book.State{}, "", fault.New("BRIDGE_BOOK", "Check ledger schema and WAL access")
	}
	// Preserve the prior read-only bridge telemetry contract: Samples are not
	// part of ReadOnlyState output, so stale samples cannot mask MemProbe.
	s.Samples = nil
	return s, head, nil
}

// Server serves Hilbert v3's loopback HTTP bridge contract against a df3 Book.
type Server struct {
	Book         *book.Book
	ReadOnlyPath string
	Token        string
	Host         string
	Write        bool
	Now          func() time.Time
	AuthProbe    func(time.Time) []telemetry.AuthWarning
	MemProbe     func() (totalMiB, freeMiB int64)
	track        *trackGrant
}

func (s Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, errCode string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": errCode})
}

func (s Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Type", "application/json")

	if r.URL.IsAbs() || strings.Contains(r.URL.Path, "..") || r.URL.RawPath != "" {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if s.Host != "" && r.Host != s.Host {
		writeError(w, http.StatusForbidden, "invalid_host")
		return
	}
	// Reject browser cross-origin calls outright: this bridge is strictly
	// loopback process-to-process transport.
	if len(r.Header.Values("Origin")) > 0 || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		writeError(w, http.StatusForbidden, "origin_forbidden")
		return
	}
	// Dispatch by exact path, never by a union of operator and reporter grants.
	if r.URL.Path == "/api/track" {
		s.handleTrack(w, r)
		return
	}
	if s.Token == "" || !tokenRe.MatchString(s.Token) {
		writeError(w, http.StatusServiceUnavailable, "bridge_unconfigured")
		return
	}
	provided := bearer(r)
	if subtle.ConstantTimeCompare([]byte(provided), []byte(s.Token)) != 1 || s.track != nil && s.track.reporter.Authorize(provided) {
		unauthorized(w)
		return
	}

	switch r.URL.Path {
	case "/api/factory-status":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		s.handleStatus(w, r)
	case "/api/hilbert-handoff":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		s.handleHandoff(w, r)
	case "/api/factory-operator-action":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		s.handleOperatorAction(w, r)
	case "/api/factory-events":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		s.handleFactoryEvents(w, r)
	case "/api/factory-events/ack":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		s.handleFactoryEventsAck(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found")
	}
}

func bearer(r *http.Request) string {
	values := r.Header.Values("Authorization")
	if len(values) != 1 || !strings.HasPrefix(values[0], "Bearer ") {
		return ""
	}
	return values[0][len("Bearer "):]
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, http.StatusUnauthorized, "unauthorized")
}

func (s Server) readState(ctx context.Context) (book.State, error) {
	if s.Book != nil {
		return s.Book.View(0)
	}
	if s.ReadOnlyPath != "" {
		st, _, err := ReadOnlyState(ctx, s.ReadOnlyPath)
		return st, err
	}
	return book.State{}, fault.New("BRIDGE_BOOK", "No Book configured")
}

// ── GET /api/factory-status ─────────────────────────────────────────────────

type statusCounts struct {
	Projects         int `json:"projects"`
	Requests         int `json:"requests"`
	Queued           int `json:"queued"`
	Running          int `json:"running"`
	WaitingOwner     int `json:"waiting_owner"`
	Done             int `json:"done"`
	OpenQuestions    int `json:"open_questions"`
	VerifiedReleases int `json:"verified_releases"`
}

type statusProject struct {
	ID      string `json:"id"`
	Rank    int    `json:"rank"`
	Slots   int    `json:"slots"`
	Paused  bool   `json:"paused,omitempty"`
	Queued  int    `json:"queued,omitempty"`
	Running int    `json:"running,omitempty"`
	OpenQ   int    `json:"open_q,omitempty"`
}

type statusRun struct {
	ID       string `json:"id"`
	Project  string `json:"project"`
	Task     string `json:"task"`
	Role     string `json:"role"`
	Provider string `json:"provider"`
	Status   string `json:"status"`
}

type statusTask struct {
	ID       string `json:"id"`
	Project  string `json:"project"`
	Title    string `json:"title"`
	Role     string `json:"role"`
	Status   string `json:"status"`
	Profile  string `json:"profile,omitempty"`
	Priority int    `json:"priority"`
}

type statusQuestion struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	Task    string `json:"task"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
}

type statusRelease struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	Task    string `json:"task"`
	SHA     string `json:"sha"`
	AtMs    int64  `json:"at_ms"`
}

type statusPayload struct {
	OK             bool                    `json:"ok"`
	Seq            int                     `json:"seq"`
	AtMs           int64                   `json:"at_ms"`
	Writable       bool                    `json:"writable"`
	ProjectFilter  string                  `json:"project_filter,omitempty"`
	Profiles       []string                `json:"profiles,omitempty"`
	Counts         statusCounts            `json:"counts"`
	Projects       []statusProject         `json:"projects"`
	ActiveRuns     []statusRun             `json:"active_runs"`
	QueuedTasks    []statusTask            `json:"queued_tasks"`
	OpenQuestions  []statusQuestion        `json:"open_questions"`
	RecentReleases []statusRelease         `json:"recent_releases"`
	Quota          map[string]int          `json:"quota,omitempty"`
	AuthWarnings   []telemetry.AuthWarning `json:"auth_warnings,omitempty"`
	MemGuards      []telemetry.MemGuard    `json:"mem_guards,omitempty"`
	Truncated      bool                    `json:"truncated,omitempty"`
}

// latestBridgeQueue selects the queue with the greatest At and resolves
// equal-At ties by lexicographically smallest ID so status output never
// depends on Go map iteration order.
func latestBridgeQueue(st book.State) book.Queue {
	var best book.Queue
	bestID := ""
	have := false
	for id, q := range st.Queues {
		if q.At <= 0 {
			continue
		}
		if !have || q.At > best.At || (q.At == best.At && id < bestID) {
			best, bestID, have = q, id, true
		}
	}
	return best
}

func (s Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query")
		return
	}
	var projectFilter string
	for k, vals := range q {
		if k != "project" || len(vals) != 1 || !projectIDRe.MatchString(vals[0]) {
			writeError(w, http.StatusBadRequest, "invalid_query")
			return
		}
		projectFilter = vals[0]
	}
	st, err := s.readState(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "book_unavailable")
		return
	}
	now := s.now()
	var authWarnings []telemetry.AuthWarning
	if s.AuthProbe != nil {
		authWarnings = s.AuthProbe(now)
	}
	atMs := now.UnixMilli()
	hosts := telemetry.Latest(st, atMs)
	if len(hosts) == 0 && s.MemProbe != nil {
		if total, free := s.MemProbe(); total > 0 {
			hosts = map[string]*book.Sample{"local": {Machine: "local", Role: telemetry.LocalHostRole(total), Total: total, Free: free, At: atMs, Online: true}}
		}
	}
	latestQueue := latestBridgeQueue(st)
	activeSlots := 0
	for _, run := range st.Runs {
		if run.End == 0 {
			activeSlots++
		}
	}
	memGuards := telemetry.EvaluateMemGuards(hosts, activeSlots, latestQueue.SlotMiB, int64(latestQueue.Free), atMs)
	out, err := buildStatusJSON(st, s.Write, projectFilter, s.Token, authWarnings, memGuards)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "status_encode_failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func isProjectPaused(st book.State, p book.Project) bool {
	if p.Slots <= 0 {
		return true
	}
	sig := st.Signals["pause:"+p.ID]
	return strings.HasPrefix(sig.Ref, "paused:")
}

func scrubToken(v, token string) string {
	if token != "" && strings.Contains(v, token) {
		return ""
	}
	return v
}

func safeField(raw string, maxRunes int, token string) string {
	clean := fault.Summary(raw, maxRunes)
	return scrubToken(clean, token)
}

func buildStatusJSON(st book.State, writable bool, projectFilter, token string, rawAuth []telemetry.AuthWarning, rawMem []telemetry.MemGuard) ([]byte, error) {
	matchProject := func(id string) bool {
		return projectFilter == "" || id == projectFilter
	}

	projQueued := map[string]int{}
	projRunning := map[string]int{}
	projOpenQ := map[string]int{}

	var counts statusCounts
	var queuedTasks []statusTask
	for _, id := range slices.Sorted(maps.Keys(st.Tasks)) {
		t := st.Tasks[id]
		if !matchProject(t.Project) {
			continue
		}
		switch t.Status {
		case "queued", "waiting_deps", "rework":
			counts.Queued++
			projQueued[t.Project]++
			queuedTasks = append(queuedTasks, statusTask{
				ID:       safeField(id, 32, token),
				Project:  safeField(t.Project, 64, token),
				Title:    safeField(t.Title, 64, token),
				Role:     safeField(t.Role, 24, token),
				Status:   safeField(t.Status, 24, token),
				Profile:  safeField(book.EffectiveProfile(t.Profile), 16, token),
				Priority: t.Priority,
			})
		case "running", "checking", "reviewing", "arbitrating", "releasing":
			counts.Running++
			projRunning[t.Project]++
		case "waiting_owner":
			counts.WaitingOwner++
		case "done":
			counts.Done++
		}
	}
	slices.SortFunc(queuedTasks, func(a, b statusTask) int {
		if a.Priority != b.Priority {
			return a.Priority - b.Priority
		}
		return strings.Compare(a.ID, b.ID)
	})

	for _, id := range slices.Sorted(maps.Keys(st.Requests)) {
		if matchProject(st.Requests[id].Project) {
			counts.Requests++
		}
	}

	var openQuestions []statusQuestion
	for _, id := range slices.Sorted(maps.Keys(st.Questions)) {
		q := st.Questions[id]
		if q.Status != "open" || !matchProject(q.Project) {
			continue
		}
		counts.OpenQuestions++
		projOpenQ[q.Project]++
		openQuestions = append(openQuestions, statusQuestion{
			ID:      safeField(q.ID, 32, token),
			Project: safeField(q.Project, 64, token),
			Task:    safeField(q.Task, 32, token),
			Kind:    safeField(q.Kind, 24, token),
			Text:    safeField(q.Text, 80, token),
		})
	}

	var activeRuns []statusRun
	for _, id := range slices.Sorted(maps.Keys(st.Runs)) {
		r := st.Runs[id]
		proj := st.Tasks[r.Task].Project
		if r.End != 0 || !matchProject(proj) {
			continue
		}
		activeRuns = append(activeRuns, statusRun{
			ID:       safeField(r.ID, 32, token),
			Project:  safeField(proj, 64, token),
			Task:     safeField(r.Task, 32, token),
			Role:     safeField(r.Role, 24, token),
			Provider: safeField(r.Provider, 24, token),
			Status:   safeField(r.Status, 24, token),
		})
	}

	var recentReleases []statusRelease
	for _, id := range slices.Sorted(maps.Keys(st.Proofs)) {
		p := st.Proofs[id]
		t := st.Tasks[p.Task]
		if !matchProject(t.Project) || !release.Verified(st, p) {
			continue
		}
		counts.VerifiedReleases++
		sha := p.SHA
		if len(sha) > 7 {
			sha = sha[:7]
		}
		recentReleases = append(recentReleases, statusRelease{
			ID:      safeField(id, 32, token),
			Project: safeField(t.Project, 64, token),
			Task:    safeField(p.Task, 32, token),
			SHA:     safeField(sha, 12, token),
			AtMs:    p.At,
		})
	}
	slices.SortFunc(recentReleases, func(a, b statusRelease) int {
		if a.AtMs != b.AtMs {
			if a.AtMs > b.AtMs {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})

	var projects []statusProject
	for _, id := range slices.Sorted(maps.Keys(st.Projects)) {
		if !matchProject(id) {
			continue
		}
		p := st.Projects[id]
		counts.Projects++
		projects = append(projects, statusProject{
			ID:      safeField(p.ID, 64, token),
			Rank:    p.Rank,
			Slots:   p.Slots,
			Paused:  isProjectPaused(st, p),
			Queued:  projQueued[p.ID],
			Running: projRunning[p.ID],
			OpenQ:   projOpenQ[p.ID],
		})
	}
	slices.SortFunc(projects, func(a, b statusProject) int {
		if a.Rank != b.Rank {
			return a.Rank - b.Rank
		}
		return strings.Compare(a.ID, b.ID)
	})

	quota := map[string]int{}
	latestQueue := latestBridgeQueue(st)
	for k, v := range latestQueue.Quota {
		cleanKey := safeField(k, 48, token)
		if cleanKey != "" {
			quota[cleanKey] = v
		}
	}
	for id, sig := range st.Signals {
		if !strings.HasPrefix(id, "quota:") {
			continue
		}
		name := safeField(strings.TrimPrefix(id, "quota:"), 48, token)
		if name == "" {
			continue
		}
		if pct, err := strconv.Atoi(strings.TrimSpace(sig.Ref)); err == nil {
			quota[name] = pct
		}
	}

	truncated := false
	capSlice := func(n, limit int) int {
		if n > limit {
			truncated = true
			return limit
		}
		return n
	}
	projects = projects[:capSlice(len(projects), 16)]
	activeRuns = activeRuns[:capSlice(len(activeRuns), 8)]
	queuedTasks = queuedTasks[:capSlice(len(queuedTasks), 10)]
	openQuestions = openQuestions[:capSlice(len(openQuestions), 6)]
	recentReleases = recentReleases[:capSlice(len(recentReleases), 6)]
	if len(quota) > 12 {
		trimmed := map[string]int{}
		for _, k := range slices.Sorted(maps.Keys(quota))[:12] {
			trimmed[k] = quota[k]
		}
		quota = trimmed
		truncated = true
	}

	var authWarnings []telemetry.AuthWarning
	for _, w := range rawAuth {
		w.Provider = safeField(w.Provider, 32, token)
		w.Severity = safeField(w.Severity, 12, token)
		w.Code = safeField(w.Code, 32, token)
		w.Message = safeField(w.Message, 96, token)
		if w.Provider != "" && w.Severity != "" {
			authWarnings = append(authWarnings, w)
		}
	}
	var memGuards []telemetry.MemGuard
	for _, g := range rawMem {
		g.Machine = safeField(g.Machine, 48, token)
		g.Severity = safeField(g.Severity, 12, token)
		g.Code = safeField(g.Code, 32, token)
		g.Message = safeField(g.Message, 96, token)
		if g.Machine != "" && g.Severity != "" {
			memGuards = append(memGuards, g)
		}
	}
	authWarnings = authWarnings[:capSlice(len(authWarnings), 4)]
	memGuards = memGuards[:capSlice(len(memGuards), 4)]

	ensureNonNil := func(p *statusPayload) {
		if p.Projects == nil {
			p.Projects = []statusProject{}
		}
		if p.ActiveRuns == nil {
			p.ActiveRuns = []statusRun{}
		}
		if p.QueuedTasks == nil {
			p.QueuedTasks = []statusTask{}
		}
		if p.OpenQuestions == nil {
			p.OpenQuestions = []statusQuestion{}
		}
		if p.RecentReleases == nil {
			p.RecentReleases = []statusRelease{}
		}
	}

	payload := statusPayload{
		OK:             true,
		Seq:            st.Seq,
		AtMs:           st.Last,
		Writable:       writable,
		ProjectFilter:  projectFilter,
		Profiles:       book.AllProfiles(),
		Counts:         counts,
		Projects:       projects,
		ActiveRuns:     activeRuns,
		QueuedTasks:    queuedTasks,
		OpenQuestions:  openQuestions,
		RecentReleases: recentReleases,
		Quota:          quota,
		AuthWarnings:   authWarnings,
		MemGuards:      memGuards,
		Truncated:      truncated,
	}
	ensureNonNil(&payload)

	encode := func(p statusPayload) ([]byte, error) {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(p); err != nil {
			return nil, err
		}
		raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
		if token != "" && bytes.Contains(raw, []byte(token)) {
			return nil, errors.New("unsafe status contains token")
		}
		return raw, nil
	}

	raw, err := encode(payload)
	if err != nil {
		return nil, err
	}
	if len(raw) <= MaxStatusBytes {
		return raw, nil
	}

	// Progressive deterministic shrinking so response is guaranteed <= 4096 bytes.
	payload.Truncated = true
	shrink := func() bool {
		switch {
		case len(payload.QueuedTasks) > 0:
			payload.QueuedTasks = payload.QueuedTasks[:len(payload.QueuedTasks)-1]
			return true
		case len(payload.RecentReleases) > 0:
			payload.RecentReleases = payload.RecentReleases[:len(payload.RecentReleases)-1]
			return true
		case len(payload.ActiveRuns) > 0:
			payload.ActiveRuns = payload.ActiveRuns[:len(payload.ActiveRuns)-1]
			return true
		case len(payload.OpenQuestions) > 0:
			payload.OpenQuestions = payload.OpenQuestions[:len(payload.OpenQuestions)-1]
			return true
		case len(payload.Projects) > 0:
			payload.Projects = payload.Projects[:len(payload.Projects)-1]
			return true
		case len(payload.Quota) > 0:
			keys := slices.Sorted(maps.Keys(payload.Quota))
			delete(payload.Quota, keys[len(keys)-1])
			return true
		case len(payload.MemGuards) > 0:
			payload.MemGuards = payload.MemGuards[:len(payload.MemGuards)-1]
			return true
		case len(payload.AuthWarnings) > 0:
			payload.AuthWarnings = payload.AuthWarnings[:len(payload.AuthWarnings)-1]
			return true
		default:
			return false
		}
	}
	for len(raw) > MaxStatusBytes && shrink() {
		raw, err = encode(payload)
		if err != nil {
			return nil, err
		}
	}
	if len(raw) > MaxStatusBytes {
		minimal := statusPayload{
			OK:             true,
			Seq:            st.Seq,
			AtMs:           st.Last,
			Writable:       writable,
			Counts:         counts,
			Projects:       []statusProject{},
			ActiveRuns:     []statusRun{},
			QueuedTasks:    []statusTask{},
			OpenQuestions:  []statusQuestion{},
			RecentReleases: []statusRelease{},
			Truncated:      true,
		}
		return encode(minimal)
	}
	return raw, nil
}

// ── Shared POST helpers ─────────────────────────────────────────────────────

func readStrictJSON(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, map[string]json.RawMessage, int, string) {
	if r.URL.RawQuery != "" {
		return nil, nil, http.StatusBadRequest, "unexpected_query"
	}
	ctVals := r.Header.Values("Content-Type")
	if len(ctVals) != 1 {
		return nil, nil, http.StatusUnsupportedMediaType, "invalid_content_type"
	}
	mediaType, _, err := mime.ParseMediaType(ctVals[0])
	if err != nil || mediaType != "application/json" {
		return nil, nil, http.StatusUnsupportedMediaType, "invalid_content_type"
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, nil, http.StatusRequestEntityTooLarge, "body_too_large"
		}
		return nil, nil, http.StatusBadRequest, "read_failed"
	}
	fields, ok := strict.Object(raw)
	if !ok {
		return nil, nil, http.StatusBadRequest, "invalid_json"
	}
	return raw, fields, 0, ""
}

func decodeStrictStruct(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

func hasOnlyKeys(fields map[string]json.RawMessage, allowed ...string) bool {
	for k := range fields {
		if !slices.Contains(allowed, k) {
			return false
		}
	}
	return true
}

func validTopicLabel(v string) bool {
	if strings.TrimSpace(v) == "" || utf8.RuneCountInString(v) > 128 || book.Sensitive(v) {
		return false
	}
	for _, r := range v {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return false
		}
	}
	return true
}

func validBoundedText(v string, maxRunes int) bool {
	return strings.TrimSpace(v) != "" && utf8.RuneCountInString(v) <= maxRunes && !strings.ContainsRune(v, 0) && !book.Sensitive(v)
}

func containsForbiddenOperatorText(values ...string) bool {
	for _, raw := range values {
		var b strings.Builder
		space := false
		for _, r := range strings.ToLower(raw) {
			if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || unicode.IsSpace(r) {
				if !space {
					b.WriteByte(' ')
					space = true
				}
				continue
			}
			b.WriteRune(r)
			space = false
		}
		norm := b.String()
		for _, re := range forbiddenOpRes {
			if re.MatchString(norm) {
				return true
			}
		}
	}
	return false
}

func resolveProject(projects map[string]book.Project, rawTarget string) (string, bool) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return "", false
	}
	if p, ok := projects[trimmed]; ok && p.ID != "" {
		return p.ID, true
	}
	norm := strings.ToLower(strings.TrimPrefix(trimmed, "#"))
	if norm == "" {
		return "", false
	}
	var matches []string
	for _, id := range slices.Sorted(maps.Keys(projects)) {
		if strings.ToLower(id) == norm {
			matches = append(matches, id)
		}
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	if len(matches) > 1 {
		return "", false
	}
	for _, id := range slices.Sorted(maps.Keys(projects)) {
		p := projects[id]
		nameNorm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(p.Name), "#"))
		chanNorm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(p.Channel), "#"))
		if (nameNorm != "" && nameNorm == norm) || (chanNorm != "" && chanNorm == norm) {
			matches = append(matches, id)
		}
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	return "", false
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ── POST /api/hilbert-handoff ───────────────────────────────────────────────

type handoffRequest struct {
	TargetTopic    string    `json:"target_topic"`
	Kind           string    `json:"kind"`
	Title          string    `json:"title"`
	Summary        string    `json:"summary"`
	Body           string    `json:"body"`
	Profile        string    `json:"profile,omitempty"`
	SourceRefs     *[]string `json:"source_refs,omitempty"`
	OwnerConfirmed bool      `json:"owner_confirmed"`
	IdempotencyKey string    `json:"idempotency_key"`
}

func canonicalHandoffSHA256(req handoffRequest) (string, error) {
	raw, err := marshalNoEscape(req)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum), nil
}

func (s Server) handleHandoff(w http.ResponseWriter, r *http.Request) {
	if !s.Write || s.Book == nil {
		writeError(w, http.StatusForbidden, "read_only")
		return
	}
	raw, fields, errStatus, errCode := readStrictJSON(w, r, MaxBodyBytes)
	if errStatus != 0 {
		writeError(w, errStatus, errCode)
		return
	}
	if !hasOnlyKeys(fields, "target_topic", "kind", "title", "summary", "body", "profile", "source_refs", "owner_confirmed", "idempotency_key") {
		writeError(w, http.StatusBadRequest, "unknown_fields")
		return
	}
	var req handoffRequest
	if err := decodeStrictStruct(raw, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_payload")
		return
	}
	if !req.OwnerConfirmed {
		writeError(w, http.StatusBadRequest, "owner_confirmation_required")
		return
	}
	if !handoffKeyRe.MatchString(req.IdempotencyKey) {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key")
		return
	}
	if !slices.Contains([]string{"idea", "spec_draft", "context_note", "cto_brief"}, req.Kind) {
		writeError(w, http.StatusBadRequest, "invalid_kind")
		return
	}
	if req.Profile != "" && !book.ValidProfile(req.Profile) {
		writeError(w, http.StatusBadRequest, "invalid_profile")
		return
	}
	if !validTopicLabel(req.TargetTopic) ||
		!validBoundedText(req.Title, 256) ||
		!validBoundedText(req.Summary, 2048) ||
		!validBoundedText(req.Body, 16384) {
		writeError(w, http.StatusBadRequest, "invalid_or_sensitive_draft")
		return
	}
	var refs []string
	if req.SourceRefs != nil {
		refs = *req.SourceRefs
	}
	if len(refs) > 32 {
		writeError(w, http.StatusBadRequest, "too_many_source_refs")
		return
	}
	for _, ref := range refs {
		if !validBoundedText(ref, 512) {
			writeError(w, http.StatusBadRequest, "invalid_or_sensitive_ref")
			return
		}
	}

	payloadHash, err := canonicalHandoffSHA256(req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "hash_failed")
		return
	}

	// Preserve verbatim owner intent in R (Title/Raw/Outcome) + W (Text).
	firstLine := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(req.Title), "\r", " "), "\n", " ")
	var textBuilder strings.Builder
	textBuilder.WriteString(firstLine)
	textBuilder.WriteString("\n\n")
	textBuilder.WriteString(req.Body)
	if len(refs) > 0 {
		textBuilder.WriteString("\n\nRefs:\n- ")
		textBuilder.WriteString(strings.Join(refs, "\n- "))
	}
	verbatimText := textBuilder.String()
	outcomeText := fmt.Sprintf("[%s] %s", req.Kind, req.Summary)
	if len(verbatimText) > 16384 || len(outcomeText) > 16384 {
		writeError(w, http.StatusBadRequest, "text_too_large")
		return
	}
	if !book.Clean(verbatimText) || !book.Clean(outcomeText) {
		writeError(w, http.StatusBadRequest, "sensitive_content_rejected")
		return
	}

	sourcePrefix := "hilbert:" + req.IdempotencyKey + ":"
	sourceExact := sourcePrefix + payloadHash

	var requestID, projectID, effectiveProfile string
	var idempotent bool
	err = s.Book.Change(0, "bridge_handoff", func(x *book.Tx) error {
		// Check existing requests and signals for idempotency / hash mismatch.
		for _, existing := range x.Requests {
			if existing.Source == sourceExact {
				requestID = existing.ID
				projectID = existing.Project
				effectiveProfile = book.EffectiveProfile(existing.Profile)
				idempotent = true
				return nil
			}
			if strings.HasPrefix(existing.Source, sourcePrefix) {
				return errConflict
			}
		}
		if sig := x.Signals["bridge:handoff:"+req.IdempotencyKey]; sig.ID != "" {
			if strings.HasSuffix(sig.Ref, ":"+payloadHash) {
				parts := strings.SplitN(sig.Ref, ":", 2)
				requestID = parts[0]
				existing := x.Requests[requestID]
				projectID = existing.Project
				effectiveProfile = book.EffectiveProfile(existing.Profile)
				idempotent = true
				return nil
			}
			return errConflict
		}
		pid, ok := resolveProject(x.Projects, req.TargetTopic)
		if !ok {
			return errUnknownProject
		}
		resolvedProfile, profErr := book.ResolveProfile(req.Profile, x.Projects[pid].DefaultProfile)
		if profErr != nil {
			return profErr
		}
		created, err := x.IntakeWithProfile(pid, verbatimText, outcomeText, sourceExact, resolvedProfile, 3)
		if err != nil {
			return err
		}
		x.Put(book.Signal{
			ID:   "bridge:handoff:" + req.IdempotencyKey,
			Kind: "bridge_handoff",
			Ref:  created.ID + ":" + payloadHash,
			At:   x.At,
		})
		requestID = created.ID
		projectID = pid
		effectiveProfile = resolvedProfile
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, errConflict):
			writeError(w, http.StatusConflict, "idempotency_conflict")
		case errors.Is(err, errUnknownProject):
			writeError(w, http.StatusUnprocessableEntity, "unknown_project")
		case errors.Is(err, book.ErrDenied):
			writeError(w, http.StatusBadRequest, "book_denied")
		default:
			writeError(w, http.StatusInternalServerError, "book_write_failed")
		}
		return
	}
	code := http.StatusCreated
	if idempotent {
		code = http.StatusOK
	}
	writeJSON(w, code, map[string]any{
		"ok":             true,
		"idempotent":     idempotent,
		"request_id":     requestID,
		"project_id":     projectID,
		"profile":        effectiveProfile,
		"payload_sha256": payloadHash,
	})
}

// ── POST /api/factory-operator-action ───────────────────────────────────────

type operatorEnvelope struct {
	Action         string          `json:"action"`
	Params         json.RawMessage `json:"params"`
	OwnerConfirmed bool            `json:"owner_confirmed"`
	IdempotencyKey string          `json:"idempotency_key"`
	PayloadSHA256  string          `json:"payload_sha256"`
}

type enqueueDraftParams struct {
	RepoID   string   `json:"repo_id"`
	Channel  string   `json:"channel"`
	Title    string   `json:"title"`
	Summary  string   `json:"summary"`
	Brief    string   `json:"brief"`
	Profile  string   `json:"profile,omitempty"`
	Priority string   `json:"priority,omitempty"`
	Needs    []string `json:"needs,omitempty"`
}

type prioritizeParams struct {
	RepoID   string `json:"repo_id"`
	TaskID   string `json:"task_id"`
	Priority string `json:"priority"`
	Reason   string `json:"reason"`
}

type pauseSlotParams struct {
	RepoID string `json:"repo_id"`
	Reason string `json:"reason"`
}

type unblockSlotParams struct {
	RepoID string `json:"repo_id"`
	TaskID string `json:"task_id,omitempty"`
	Reason string `json:"reason"`
}

func verifyOperatorPayloadHash(action string, rawParams json.RawMessage, token, claimed string) bool {
	if !sha256HexRe.MatchString(claimed) {
		return false
	}
	var compactParams bytes.Buffer
	if err := json.Compact(&compactParams, rawParams); err != nil {
		return false
	}
	canonical, err := marshalNoEscape(struct {
		Action         string          `json:"action"`
		Params         json.RawMessage `json:"params"`
		OwnerConfirmed bool            `json:"owner_confirmed"`
		IdempotencyKey string          `json:"idempotency_key"`
	}{
		Action:         action,
		Params:         compactParams.Bytes(),
		OwnerConfirmed: true,
		IdempotencyKey: token,
	})
	if err != nil {
		return false
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(canonical))
	return subtle.ConstantTimeCompare([]byte(sum), []byte(claimed)) == 1
}

func (s Server) handleOperatorAction(w http.ResponseWriter, r *http.Request) {
	if !s.Write || s.Book == nil {
		writeError(w, http.StatusForbidden, "read_only")
		return
	}
	raw, fields, errStatus, errCode := readStrictJSON(w, r, MaxBodyBytes)
	if errStatus != 0 {
		writeError(w, errStatus, errCode)
		return
	}
	if !hasOnlyKeys(fields, "action", "params", "owner_confirmed", "idempotency_key", "payload_sha256") || len(fields) != 5 {
		writeError(w, http.StatusBadRequest, "invalid_envelope")
		return
	}
	var env operatorEnvelope
	if err := decodeStrictStruct(raw, &env); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_envelope")
		return
	}
	if !env.OwnerConfirmed {
		writeError(w, http.StatusBadRequest, "owner_confirmation_required")
		return
	}
	if !operatorKeyRe.MatchString(env.IdempotencyKey) {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key")
		return
	}
	if !verifyOperatorPayloadHash(env.Action, fields["params"], env.IdempotencyKey, env.PayloadSHA256) {
		writeError(w, http.StatusBadRequest, "payload_hash_mismatch")
		return
	}
	if _, ok := strict.Object(env.Params); !ok {
		writeError(w, http.StatusBadRequest, "invalid_params")
		return
	}

	switch env.Action {
	case "enqueue_draft":
		s.handleEnqueueDraft(w, env)
	case "prioritize":
		s.handlePrioritize(w, env)
	case "pause_slot":
		s.handlePauseSlot(w, env)
	case "unblock_slot":
		s.handleUnblockSlot(w, env)
	default:
		writeError(w, http.StatusBadRequest, "unsupported_action")
	}
}

func (s Server) handleEnqueueDraft(w http.ResponseWriter, env operatorEnvelope) {
	var p enqueueDraftParams
	if err := decodeStrictStruct(env.Params, &p); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_params")
		return
	}
	if !projectIDRe.MatchString(p.RepoID) ||
		!channelRe.MatchString(p.Channel) || strings.Contains(p.Channel, "..") || strings.HasSuffix(p.Channel, "/") ||
		!validBoundedText(p.Title, 200) ||
		!validBoundedText(p.Summary, 800) ||
		!validBoundedText(p.Brief, 8000) ||
		(p.Priority != "" && p.Priority != "normal" && p.Priority != "high") ||
		len(p.Needs) > 8 {
		writeError(w, http.StatusBadRequest, "invalid_params")
		return
	}
	if p.Profile != "" && !book.ValidProfile(p.Profile) {
		writeError(w, http.StatusBadRequest, "invalid_profile")
		return
	}
	allText := []string{p.RepoID, p.Channel, p.Title, p.Summary, p.Brief}
	for _, need := range p.Needs {
		if !taskIDRe.MatchString(need) {
			writeError(w, http.StatusBadRequest, "invalid_params")
			return
		}
		allText = append(allText, need)
	}
	if containsForbiddenOperatorText(allText...) {
		writeError(w, http.StatusForbidden, "operator_action_forbidden")
		return
	}
	prio := 3
	if p.Priority == "high" {
		prio = 2
	}
	firstLine := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(p.Title), "\r", " "), "\n", " ")
	var textBuilder strings.Builder
	textBuilder.WriteString(firstLine)
	textBuilder.WriteString("\n\n")
	textBuilder.WriteString(p.Brief)
	if len(p.Needs) > 0 {
		textBuilder.WriteString("\n\nNeeds: ")
		textBuilder.WriteString(strings.Join(p.Needs, ", "))
	}
	verbatimText := textBuilder.String()
	outcomeText := fmt.Sprintf("[%s] %s", p.Channel, p.Summary)
	if len(verbatimText) > 16384 || len(outcomeText) > 16384 {
		writeError(w, http.StatusBadRequest, "text_too_large")
		return
	}
	if !book.Clean(verbatimText) || !book.Clean(outcomeText) {
		writeError(w, http.StatusBadRequest, "sensitive_content_rejected")
		return
	}

	opSignalID := "bridge:op:" + env.IdempotencyKey
	opRefPrefix := "enqueue_draft:" + env.PayloadSHA256
	sourceKey := "hilbert_op:" + env.IdempotencyKey + ":" + env.PayloadSHA256

	var requestID, projectID, effectiveProfile string
	var idempotent bool
	err := s.Book.Change(0, "bridge_enqueue", func(x *book.Tx) error {
		if sig := x.Signals[opSignalID]; sig.ID != "" {
			if strings.HasPrefix(sig.Ref, opRefPrefix) {
				idempotent = true
				for _, existing := range x.Requests {
					if existing.Source == sourceKey {
						requestID = existing.ID
						projectID = existing.Project
						effectiveProfile = book.EffectiveProfile(existing.Profile)
						break
					}
				}
				return nil
			}
			return errConflict
		}
		pid, ok := resolveProject(x.Projects, p.RepoID)
		if !ok {
			return errUnknownProject
		}
		resolvedProfile, profErr := book.ResolveProfile(p.Profile, x.Projects[pid].DefaultProfile)
		if profErr != nil {
			return profErr
		}
		created, err := x.IntakeWithProfile(pid, verbatimText, outcomeText, sourceKey, resolvedProfile, prio)
		if err != nil {
			return err
		}
		x.Put(book.Signal{
			ID:   opSignalID,
			Kind: "bridge_op",
			Ref:  opRefPrefix + ":" + created.ID,
			At:   x.At,
		})
		requestID = created.ID
		projectID = pid
		effectiveProfile = resolvedProfile
		return nil
	})
	s.finishOperatorWrite(w, "enqueue_draft", projectID, requestID, "", effectiveProfile, idempotent, err)
}

func (s Server) handlePrioritize(w http.ResponseWriter, env operatorEnvelope) {
	var p prioritizeParams
	if err := decodeStrictStruct(env.Params, &p); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_params")
		return
	}
	if !projectIDRe.MatchString(p.RepoID) ||
		!taskIDRe.MatchString(p.TaskID) ||
		!slices.Contains([]string{"high", "normal", "low"}, p.Priority) ||
		!validBoundedText(p.Reason, 400) {
		writeError(w, http.StatusBadRequest, "invalid_params")
		return
	}
	if containsForbiddenOperatorText(p.RepoID, p.TaskID, p.Reason) {
		writeError(w, http.StatusForbidden, "operator_action_forbidden")
		return
	}
	if !book.Clean(p.Reason) {
		writeError(w, http.StatusBadRequest, "sensitive_content_rejected")
		return
	}
	prio := map[string]int{"high": 2, "normal": 3, "low": 4}[p.Priority]
	opSignalID := "bridge:op:" + env.IdempotencyKey
	opRef := "prioritize:" + env.PayloadSHA256

	var projectID string
	var idempotent bool
	err := s.Book.Change(0, "bridge_prioritize", func(x *book.Tx) error {
		if sig := x.Signals[opSignalID]; sig.ID != "" {
			if sig.Ref == opRef {
				idempotent = true
				projectID = p.RepoID
				return nil
			}
			return errConflict
		}
		pid, ok := resolveProject(x.Projects, p.RepoID)
		if !ok {
			return errUnknownProject
		}
		projectID = pid
		if t, ok := x.Tasks[p.TaskID]; ok && t.Project == pid {
			t.Priority = prio
			x.Put(t)
			x.Put(book.Word{
				ID:      fmt.Sprintf("W%d", len(x.Words)+1),
				Request: t.Request,
				Task:    t.ID,
				Text:    fmt.Sprintf("priority=%s (%s): %s", p.Priority, fmt.Sprintf("P%d", prio), p.Reason),
				At:      x.At,
			})
		} else if req, ok := x.Requests[p.TaskID]; ok && req.Project == pid {
			req.Priority = prio
			x.Put(req)
			x.Put(book.Word{
				ID:      fmt.Sprintf("W%d", len(x.Words)+1),
				Request: req.ID,
				Text:    fmt.Sprintf("priority=%s (%s): %s", p.Priority, fmt.Sprintf("P%d", prio), p.Reason),
				At:      x.At,
			})
		} else {
			return errUnknownTask
		}
		x.Put(book.Signal{
			ID:   "priority:" + p.TaskID,
			Kind: "priority_override",
			Ref:  fmt.Sprintf("P%d:%s", prio, fault.Summary(p.Reason, 120)),
			At:   x.At,
		})
		x.Put(book.Signal{
			ID:   opSignalID,
			Kind: "bridge_op",
			Ref:  opRef,
			At:   x.At,
		})
		return nil
	})
	s.finishOperatorWrite(w, "prioritize", projectID, "", p.TaskID, "", idempotent, err)
}

func parsePrevSlots(ref string) int {
	m := prevSlotsRe.FindStringSubmatch(ref)
	if len(m) != 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 {
		return 0
	}
	return n
}

func (s Server) handlePauseSlot(w http.ResponseWriter, env operatorEnvelope) {
	var p pauseSlotParams
	if err := decodeStrictStruct(env.Params, &p); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_params")
		return
	}
	if !projectIDRe.MatchString(p.RepoID) || !validBoundedText(p.Reason, 400) {
		writeError(w, http.StatusBadRequest, "invalid_params")
		return
	}
	if containsForbiddenOperatorText(p.RepoID, p.Reason) {
		writeError(w, http.StatusForbidden, "operator_action_forbidden")
		return
	}
	if !book.Clean(p.Reason) {
		writeError(w, http.StatusBadRequest, "sensitive_content_rejected")
		return
	}
	opSignalID := "bridge:op:" + env.IdempotencyKey
	opRef := "pause_slot:" + env.PayloadSHA256

	var projectID string
	var idempotent bool
	err := s.Book.Change(0, "bridge_pause", func(x *book.Tx) error {
		if sig := x.Signals[opSignalID]; sig.ID != "" {
			if sig.Ref == opRef {
				idempotent = true
				projectID = p.RepoID
				return nil
			}
			return errConflict
		}
		pid, ok := resolveProject(x.Projects, p.RepoID)
		if !ok {
			return errUnknownProject
		}
		projectID = pid
		proj := x.Projects[pid]
		prevSlots := proj.Slots
		if prevSlots < 1 {
			prevSlots = parsePrevSlots(x.Signals["pause:"+pid].Ref)
			if prevSlots < 1 {
				prevSlots = 1
			}
		}
		proj.Slots = 0
		x.Put(proj)
		x.Put(book.Signal{
			ID:   "pause:" + pid,
			Kind: "project_pause",
			Ref:  fmt.Sprintf("paused:prev_slots=%d:%s", prevSlots, fault.Summary(p.Reason, 160)),
			At:   x.At,
		})
		x.Put(book.Signal{
			ID:   opSignalID,
			Kind: "bridge_op",
			Ref:  opRef,
			At:   x.At,
		})
		return nil
	})
	s.finishOperatorWrite(w, "pause_slot", projectID, "", "", "", idempotent, err)
}

func (s Server) handleUnblockSlot(w http.ResponseWriter, env operatorEnvelope) {
	var p unblockSlotParams
	if err := decodeStrictStruct(env.Params, &p); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_params")
		return
	}
	if !projectIDRe.MatchString(p.RepoID) ||
		(p.TaskID != "" && !taskIDRe.MatchString(p.TaskID)) ||
		!validBoundedText(p.Reason, 400) {
		writeError(w, http.StatusBadRequest, "invalid_params")
		return
	}
	if containsForbiddenOperatorText(p.RepoID, p.TaskID, p.Reason) {
		writeError(w, http.StatusForbidden, "operator_action_forbidden")
		return
	}
	if !book.Clean(p.Reason) {
		writeError(w, http.StatusBadRequest, "sensitive_content_rejected")
		return
	}
	opSignalID := "bridge:op:" + env.IdempotencyKey
	opRef := "unblock_slot:" + env.PayloadSHA256

	var projectID string
	var idempotent bool
	err := s.Book.Change(0, "bridge_unblock", func(x *book.Tx) error {
		if sig := x.Signals[opSignalID]; sig.ID != "" {
			if sig.Ref == opRef {
				idempotent = true
				projectID = p.RepoID
				return nil
			}
			return errConflict
		}
		pid, ok := resolveProject(x.Projects, p.RepoID)
		if !ok {
			return errUnknownProject
		}
		projectID = pid
		if p.TaskID != "" {
			t, ok := x.Tasks[p.TaskID]
			if !ok || t.Project != pid {
				return errUnknownTask
			}
			// Never bypass an open red_stop question via generic unblock.
			var openQ book.Question
			for _, id := range slices.Sorted(maps.Keys(x.Questions)) {
				q := x.Questions[id]
				if q.Task == t.ID && q.Status == "open" {
					openQ = q
					break
				}
			}
			if openQ.ID != "" {
				if openQ.Kind == "red_stop" {
					return errRedStop
				}
				if openQ.Kind == "auth" || openQ.Reversible {
					if err := x.Answer(openQ.ID, openQ.SHA, 0, p.Reason, false); err != nil {
						return err
					}
				} else {
					return errRedStop
				}
			} else {
				x.Put(book.Word{
					ID:      fmt.Sprintf("W%d", len(x.Words)+1),
					Request: t.Request,
					Task:    t.ID,
					Text:    "unblock: " + p.Reason,
					At:      x.At,
				})
			}
			x.Put(book.Signal{
				ID:   "unblock:" + t.ID,
				Kind: "task_unblock",
				Ref:  fault.Summary(p.Reason, 160),
				At:   x.At,
			})
		}
		proj := x.Projects[pid]
		if proj.Slots <= 0 {
			restored := parsePrevSlots(x.Signals["pause:"+pid].Ref)
			if restored < 1 {
				restored = 1
			}
			proj.Slots = restored
			x.Put(proj)
		}
		x.Put(book.Signal{
			ID:   "pause:" + pid,
			Kind: "project_unblock",
			Ref:  "active:" + fault.Summary(p.Reason, 160),
			At:   x.At,
		})
		x.Put(book.Signal{
			ID:   opSignalID,
			Kind: "bridge_op",
			Ref:  opRef,
			At:   x.At,
		})
		return nil
	})
	s.finishOperatorWrite(w, "unblock_slot", projectID, "", p.TaskID, "", idempotent, err)
}

func (s Server) finishOperatorWrite(w http.ResponseWriter, action, projectID, requestID, taskID, profile string, idempotent bool, err error) {
	if err != nil {
		switch {
		case errors.Is(err, errConflict):
			writeError(w, http.StatusConflict, "idempotency_conflict")
		case errors.Is(err, errRedStop):
			writeError(w, http.StatusConflict, "red_stop_requires_decision")
		case errors.Is(err, errUnknownProject):
			writeError(w, http.StatusUnprocessableEntity, "unknown_project")
		case errors.Is(err, errUnknownTask):
			writeError(w, http.StatusUnprocessableEntity, "unknown_task")
		case errors.Is(err, errTextTooLarge):
			writeError(w, http.StatusBadRequest, "text_too_large")
		case errors.Is(err, errUnsafeInput), errors.Is(err, book.ErrDenied):
			writeError(w, http.StatusBadRequest, "book_denied")
		default:
			writeError(w, http.StatusInternalServerError, "book_write_failed")
		}
		return
	}
	resp := map[string]any{
		"ok":         true,
		"action":     action,
		"project_id": projectID,
		"idempotent": idempotent,
	}
	if requestID != "" {
		resp["request_id"] = requestID
	}
	if taskID != "" {
		resp["task_id"] = taskID
	}
	if profile != "" {
		resp["profile"] = profile
	}
	code := http.StatusCreated
	if idempotent {
		code = http.StatusOK
	}
	writeJSON(w, code, resp)
}

// ── Factory Events, Durable Delivery State & Strict ACK (§2.6 / W1-05b) ─────

const (
	// DefaultWebhookPollInterval is the default poll cadence for the background webhook pump.
	DefaultWebhookPollInterval = time.Second
	// DefaultWebhookTimeout is the strict per-request HTTP timeout for webhook deliveries.
	DefaultWebhookTimeout = 5 * time.Second
	// WebhookMaxAttempts is 1 initial POST + up to 4 retries within a single poll cycle.
	WebhookMaxAttempts = 5
	// WebhookBaseBackoff is the initial inter-attempt retry delay (1s, 2s, 4s, 8s).
	WebhookBaseBackoff = time.Second
	// WebhookMaxBackoff caps exponential retry backoff at 30s.
	WebhookMaxBackoff = 30 * time.Second
)

var (
	errAckRetry              = errors.New("ack_retry")
	errWebhookRedirectDenied = errors.New("webhook_redirect_denied")
)

// DeliveryState is the canonical JSON payload persisted in book.Signal.Ref
// under ID "delivery:<consumer>" (Kind: "delivery").
type DeliveryState = notify.DeliveryState

func deliverySignalID(consumer string) string {
	return "delivery:" + consumer
}

func encodeDeliveryState(ds DeliveryState) (string, error) {
	raw, err := marshalNoEscape(ds)
	if err != nil {
		return "", err
	}
	ref := string(raw)
	if !book.Clean(ref) {
		return "", errUnsafeInput
	}
	return ref, nil
}

func decodeDeliveryState(ref string) (DeliveryState, error) {
	return notify.DecodeDeliveryState(ref)
}

func eventsRequestCanceled(r *http.Request, err error) bool {
	return r.Context().Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

func (s Server) handleFactoryEvents(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query")
		return
	}
	for k := range q {
		switch k {
		case "after", "limit", "consumer":
		default:
			writeError(w, http.StatusBadRequest, "invalid_query")
			return
		}
	}

	consumer := notify.DefaultConsumer
	if q.Has("consumer") {
		vals := q["consumer"]
		if len(vals) != 1 || !notify.ValidConsumer(vals[0]) {
			writeError(w, http.StatusBadRequest, "INVALID_CONSUMER")
			return
		}
		consumer = vals[0]
	}

	limit := notify.DefaultLimit
	if q.Has("limit") {
		vals := q["limit"]
		if len(vals) != 1 {
			writeError(w, http.StatusBadRequest, "INVALID_LIMIT")
			return
		}
		parsed, pErr := notify.ParseLimit(vals[0])
		if pErr != nil {
			writeError(w, http.StatusBadRequest, "INVALID_LIMIT")
			return
		}
		limit = parsed
	}

	var after notify.Cursor
	if q.Has("after") {
		vals := q["after"]
		if len(vals) != 1 {
			writeError(w, http.StatusBadRequest, "INVALID_CURSOR")
			return
		}
		parsed, pErr := notify.ParseCursor(vals[0])
		if pErr != nil {
			writeError(w, http.StatusBadRequest, "INVALID_CURSOR")
			return
		}
		after = parsed
	}

	headers := r.Header.Values(notify.GenerationHeader)
	for range 3 {
		var window book.EventWindow
		var resp notify.Response
		switch {
		case s.Book != nil:
			window, err = s.Book.ReadEventWindow(r.Context(), consumer)
			if err == nil {
				resp, err = window.Page(after, limit, headers)
			}
		case s.ReadOnlyPath != "":
			resp, window.Generation, err = book.EventPageFile(r.Context(), s.ReadOnlyPath, after, limit, headers)
		default:
			err = book.ErrDenied
		}
		if err != nil {
			writeEventError(w, r, err)
			return
		}
		var advance bool
		var ds DeliveryState
		if s.Write && s.Book != nil {
			ds, advance, err = servedCheckpoint(window, &resp, after.IsBootstrap())
			if err != nil {
				writeEventError(w, r, err)
				return
			}
		}
		raw, encErr := json.Marshal(resp)
		if encErr != nil || len(raw) > notify.MaxPayloadBytes || s.Token != "" && bytes.Contains(raw, []byte(s.Token)) {
			writeError(w, http.StatusInternalServerError, "events_encode_failed")
			return
		}
		if advance {
			err = saveDelivery(s.Book, &window, consumer, ds, false)
			if errors.Is(err, errAckRetry) {
				continue
			}
			if err != nil {
				writeEventError(w, r, err)
				return
			}
		}
		if window.Generation != "" {
			w.Header().Set(notify.GenerationHeader, window.Generation)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	writeEventError(w, r, errAckRetry)
}

func writeEventError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case eventsRequestCanceled(r, err):
		return
	case errors.Is(err, notify.ErrCursorGeneration):
		writeError(w, http.StatusConflict, notify.ErrCursorGeneration.Error())
	case errors.Is(err, notify.ErrInvalidCursor):
		writeError(w, http.StatusBadRequest, "INVALID_CURSOR")
	case errors.Is(err, notify.ErrInvalidLimit):
		writeError(w, http.StatusBadRequest, "INVALID_LIMIT")
	case errors.Is(err, notify.ErrBookCorrupt):
		writeError(w, http.StatusInternalServerError, "BOOK_CORRUPT")
	default:
		writeError(w, http.StatusServiceUnavailable, "book_unavailable")
	}
}

func servedCheckpoint(window book.EventWindow, resp *notify.Response, bootstrap bool) (DeliveryState, bool, error) {
	next, err := notify.ParseCursor(resp.NextCursor)
	if err != nil {
		return DeliveryState{}, false, err
	}
	if window.Signal.ID == "" {
		return DeliveryState{AckedCursor: "0:0", MaxServedCursor: resp.NextCursor, Generation: window.Generation}, true, nil
	}
	ds, mapped, err := window.Delivery(window.Signal)
	if err != nil {
		return DeliveryState{}, false, err
	}
	if mapped && !bootstrap {
		return DeliveryState{}, false, notify.ErrCursorGeneration
	}
	ack, _ := notify.ParseCursor(ds.AckedCursor)
	served, _ := notify.ParseCursor(ds.MaxServedCursor)
	if bootstrap && window.Generation != "" && !ack.IsBootstrap() && window.Position(ack) < window.Position(next) {
		// A delayed rebootstrap must not skip notifications that arrived
		// after cutover; recent_events is only a display suffix.
		*resp = notify.BuildBootstrapAt(resp.HeadSeq, ack, resp.RecentEvents)
		return ds, mapped, nil
	}
	if window.Position(next) <= window.Position(served) {
		// Keep the writable consumer's bootstrap boundary ACKable without
		// granting ACK authority over arbitrary later (unserved) silent rows.
		if bootstrap && next != served {
			*resp = notify.BuildBootstrapAt(resp.HeadSeq, served, resp.RecentEvents)
		}
		return ds, mapped, nil
	}
	ds.MaxServedCursor = resp.NextCursor
	return ds, true, nil
}

// Commit against the very same generation and consumer fact used to compute
// the page/ACK. Only a pre-write CAS miss is retryable, never an uncertain commit.
func saveDelivery(b *book.Book, window *book.EventWindow, consumer string, ds DeliveryState, requireHead bool) error {
	if ds.Generation != window.Generation {
		return notify.ErrCursorGeneration
	}
	id := deliverySignalID(consumer)
	var saved book.Signal
	err := b.Change(0, "delivery", func(x *book.Tx) error {
		if err := window.CheckState(x.State); err != nil {
			return err
		}
		if x.Signals[id] != window.Signal || requireHead && int64(x.Seq) != window.Head.Seq {
			return errAckRetry
		}
		ds.UpdatedAt = x.At
		ref, err := encodeDeliveryState(ds)
		if err != nil {
			return err
		}
		saved = book.Signal{ID: id, Kind: "delivery", Ref: ref, At: x.At}
		x.Put(saved)
		return nil
	})
	if err == nil {
		window.Signal = saved
	}
	return err
}

type factoryEventAckRequest struct {
	Consumer string `json:"consumer"`
	Cursor   string `json:"cursor"`
}

func readFactoryAck(w http.ResponseWriter, r *http.Request) (string, notify.Cursor, int, string) {
	raw, fields, status, code := readStrictJSON(w, r, MaxBodyBytes)
	if status != 0 {
		return "", notify.Cursor{}, status, code
	}
	if !hasOnlyKeys(fields, "consumer", "cursor") {
		return "", notify.Cursor{}, http.StatusBadRequest, "unknown_fields"
	}
	var req factoryEventAckRequest
	if err := decodeStrictStruct(raw, &req); err != nil {
		return "", notify.Cursor{}, http.StatusBadRequest, "invalid_payload"
	}
	if !notify.ValidConsumer(req.Consumer) {
		return "", notify.Cursor{}, http.StatusBadRequest, "INVALID_CONSUMER"
	}
	cur, err := notify.ParseCursor(req.Cursor)
	if err != nil {
		return "", notify.Cursor{}, http.StatusBadRequest, "INVALID_CURSOR"
	}
	return req.Consumer, cur, 0, ""
}

func (s Server) handleFactoryEventsAck(w http.ResponseWriter, r *http.Request) {
	headers := r.Header.Values(notify.GenerationHeader)
	if s.Book == nil {
		if s.ReadOnlyPath != "" {
			_, gen, err := book.EventPageFile(r.Context(), s.ReadOnlyPath, notify.Cursor{}, 1, headers)
			if err == nil {
				err = notify.CheckGeneration(gen, headers, false)
			}
			if err != nil {
				writeEventError(w, r, err)
				return
			}
		}
		writeError(w, http.StatusForbidden, "READ_ONLY")
		return
	}
	// Decode once to select the checkpoint. Generation is mandatory even
	// for zero, retries, malformed bodies and read-only rejections.
	var consumer string
	var cur notify.Cursor
	status, code := http.StatusForbidden, "READ_ONLY"
	if s.Write {
		consumer, cur, status, code = readFactoryAck(w, r)
	}
	var window book.EventWindow
	var err error
	for range 3 {
		window, err = s.Book.ReadEventWindow(r.Context(), consumer)
		if err == nil {
			err = window.CheckAck(cur, headers)
		}
		if err == nil && status != 0 {
			writeError(w, status, code)
			return
		}
		if err == nil {
			err = s.acknowledge(&window, consumer, cur)
		}
		if !errors.Is(err, errAckRetry) {
			break
		}
	}
	if err != nil {
		writeEventError(w, r, err)
		return
	}
	if window.Generation != "" {
		w.Header().Set(notify.GenerationHeader, window.Generation)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"consumer":     consumer,
		"acked_cursor": cur.String(),
	})
}

func (s Server) acknowledge(window *book.EventWindow, consumer string, cur notify.Cursor) error {
	if window.Signal.ID == "" {
		if cur != window.Head {
			return notify.ErrInvalidCursor
		}
		ds := DeliveryState{AckedCursor: cur.String(), MaxServedCursor: cur.String(), Generation: window.Generation}
		return saveDelivery(s.Book, window, consumer, ds, true)
	}
	ds, mapped, err := window.Delivery(window.Signal)
	if err != nil {
		return err
	}
	if mapped {
		return notify.ErrCursorGeneration // GET bootstrap installs the new boundary
	}
	acked, _ := notify.ParseCursor(ds.AckedCursor)
	served, _ := notify.ParseCursor(ds.MaxServedCursor)
	if notify.CompareCursor(cur, acked) < 0 || notify.CompareCursor(cur, served) > 0 {
		return notify.ErrInvalidCursor
	}
	if cur == acked {
		return nil
	}
	ds.AckedCursor = cur.String()
	return saveDelivery(s.Book, window, consumer, ds, false)
}

// ── Loopback Webhook Validation & Delivery Pump (§2.6 / W1-05b) ─────────────

// ValidateWebhookURL ensures the notify webhook target uses http or https with
// a literal loopback host (127.0.0.1 or [::1]), no userinfo, and a valid port
// if specified.
func ValidateWebhookURL(raw string) (*url.URL, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, fault.New("BRIDGE_WEBHOOK", "Use --notify-webhook with an http(s)://127.0.0.1 or http(s)://[::1] loopback URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return nil, fault.New("BRIDGE_WEBHOOK", "Use --notify-webhook with an http(s)://127.0.0.1 or http(s)://[::1] loopback URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fault.New("BRIDGE_WEBHOOK", "Webhook URL scheme must be http or https")
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "::1" {
		return nil, fault.New("BRIDGE_WEBHOOK", "Webhook URL host must be literal loopback 127.0.0.1 or [::1]")
	}
	if portStr := u.Port(); portStr != "" {
		port, pErr := strconv.Atoi(portStr)
		if pErr != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portStr {
			return nil, fault.New("BRIDGE_WEBHOOK", "Webhook URL port must be between 1 and 65535")
		}
		if net.JoinHostPort(host, portStr) != u.Host {
			return nil, fault.New("BRIDGE_WEBHOOK", "Use canonical loopback host:port notation in webhook URL")
		}
	} else {
		wantHost := host
		if host == "::1" {
			wantHost = "[::1]"
		}
		if u.Host != wantHost {
			return nil, fault.New("BRIDGE_WEBHOOK", "Use canonical loopback host notation in webhook URL")
		}
	}
	return u, nil
}

// ValidateWebhookOptions enforces startup constraints for --notify-webhook and
// --notify-webhook-token-file together with --write.
func ValidateWebhookOptions(write bool, rawURL, tokenFile string) (string, error) {
	if rawURL == "" {
		if tokenFile != "" {
			return "", fault.New("BRIDGE_WEBHOOK", "Use --notify-webhook-token-file only together with --notify-webhook")
		}
		return "", nil
	}
	if !write {
		return "", fault.New("BRIDGE_WEBHOOK", "Use --notify-webhook only together with --write")
	}
	if _, err := ValidateWebhookURL(rawURL); err != nil {
		return "", err
	}
	if tokenFile == "" {
		return "", nil
	}
	return LoadToken(tokenFile)
}

// WebhookConfig configures the background loopback webhook delivery pump.
type WebhookConfig struct {
	Book         *book.Book
	URL          string
	AuthValue    string
	PollInterval time.Duration
	Timeout      time.Duration
	BaseBackoff  time.Duration
	MaxBackoff   time.Duration
	Client       *http.Client
	Sleep        func(ctx context.Context, d time.Duration) error
	Log          func(format string, args ...any)
}

// WebhookPump delivers projected factory events one by one over loopback HTTP
// in strict ascending seq:idx order, persisting cursor progress in the isolated
// delivery:webhook Book signal.
type WebhookPump struct {
	book         *book.Book
	url          string
	authValue    string
	pollInterval time.Duration
	timeout      time.Duration
	baseBackoff  time.Duration
	maxBackoff   time.Duration
	client       *http.Client
	sleep        func(ctx context.Context, d time.Duration) error
	log          func(format string, args ...any)
}

// NewWebhookPump validates cfg and returns a configured WebhookPump.
func NewWebhookPump(cfg WebhookConfig) (*WebhookPump, error) {
	if cfg.Book == nil {
		return nil, fault.New("BRIDGE_WEBHOOK", "Webhook pump requires a writable Book")
	}
	u, err := ValidateWebhookURL(cfg.URL)
	if err != nil {
		return nil, err
	}
	if cfg.AuthValue != "" && !tokenRe.MatchString(cfg.AuthValue) {
		return nil, fault.New("BRIDGE_TOKEN", "Webhook auth credential contains invalid characters")
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultWebhookPollInterval
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}
	baseBackoff := cfg.BaseBackoff
	if baseBackoff <= 0 {
		baseBackoff = WebhookBaseBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = WebhookMaxBackoff
	}
	var client *http.Client
	if cfg.Client != nil {
		clone := *cfg.Client
		if clone.Timeout <= 0 {
			clone.Timeout = timeout
		}
		clone.CheckRedirect = denyWebhookRedirect
		client = &clone
	} else {
		dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
		transport := &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, _, splitErr := net.SplitHostPort(addr)
				if splitErr != nil || (host != "127.0.0.1" && host != "::1") {
					return nil, fault.New("BRIDGE_WEBHOOK", "Webhook dial restricted to loopback 127.0.0.1 or [::1]")
				}
				return dialer.DialContext(ctx, network, addr)
			},
		}
		client = &http.Client{
			Timeout:       timeout,
			Transport:     transport,
			CheckRedirect: denyWebhookRedirect,
		}
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = defaultContextSleep
	}
	logFn := cfg.Log
	if logFn == nil {
		logFn = func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		}
	}
	return &WebhookPump{
		book:         cfg.Book,
		url:          u.String(),
		authValue:    cfg.AuthValue,
		pollInterval: pollInterval,
		timeout:      timeout,
		baseBackoff:  baseBackoff,
		maxBackoff:   maxBackoff,
		client:       client,
		sleep:        sleepFn,
		log:          logFn,
	}, nil
}

func denyWebhookRedirect(_ *http.Request, _ []*http.Request) error {
	return errWebhookRedirectDenied
}

func defaultContextSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Run executes an immediate bootstrap/flush pass at t=0 and then polls on
// PollInterval until ctx is cancelled.
func (p *WebhookPump) Run(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	_ = p.Step(ctx)
	ticker := time.NewTicker(p.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = p.Step(ctx)
		}
	}
}

// Step performs one bootstrap or delivery flush cycle.
func (p *WebhookPump) Step(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return p.book.WithDeliveryLock(ctx, func() error {
		for range 5 {
			window, err := p.book.ReadEventWindow(ctx, notify.ReservedWebhookConsumer)
			if err != nil {
				p.log("dfc bridge webhook: error=BOOK_UNAVAILABLE")
				return err
			}
			if window.Signal.ID != "" {
				return p.flush(ctx, window)
			}
			// Only a truly new subscription may skip history.
			ds := DeliveryState{Generation: window.Generation, AckedCursor: window.Head.String(), MaxServedCursor: window.Head.String()}
			err = saveDelivery(p.book, &window, notify.ReservedWebhookConsumer, ds, true)
			if !errors.Is(err, errAckRetry) {
				return err
			}
		}
		return errAckRetry
	})
}

func (p *WebhookPump) flush(ctx context.Context, window book.EventWindow) error {
	ds, mapped, err := window.Delivery(window.Signal)
	if err != nil || ds.AckedCursor != ds.MaxServedCursor {
		p.log("dfc bridge webhook: error=INVALID_DELIVERY_STATE")
		return errors.Join(notify.ErrInvalidCursor, err)
	}
	if mapped {
		// Persist the override before any side effect. A restart between this
		// write and the first POST resumes at exactly the mapped boundary.
		if err := saveDelivery(p.book, &window, notify.ReservedWebhookConsumer, ds, false); err != nil {
			return err
		}
	}
	ackedCur, _ := notify.ParseCursor(ds.AckedCursor)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		after := ackedCur
		if after.IsBootstrap() {
			// When delivery:webhook was initialized on an empty Book (head_seq == 0),
			// the init signal itself was committed at seq 1 with 0 projected events.
			// Polling from 1:0 avoids bootstrap mode and delivers events from seq >= 2.
			after = notify.Cursor{Seq: 1, Idx: 0}
			if window.Position(after) != 0 {
				return notify.ErrInvalidCursor
			}
		}
		resp, eErr := window.Page(after, notify.MaxLimit, []string{ds.Generation})
		if eErr != nil {
			if errors.Is(eErr, notify.ErrBookCorrupt) {
				p.log("dfc bridge webhook: error=BOOK_CORRUPT")
			} else {
				p.log("dfc bridge webhook: error=EVENTS_READ_FAILED")
			}
			return eErr
		}
		if len(resp.Events) == 0 {
			return nil
		}
		for _, ev := range resp.Events {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			evCur, pErr := notify.ParseCursor(ev.Cursor)
			if pErr != nil {
				return pErr
			}
			delivered, permErrCode, dErr := p.deliverEvent(ctx, ev, ds.Generation)
			if dErr != nil {
				return dErr
			}
			if !delivered {
				// Retriable exhaustion: stop current cycle without advancing acked_cursor.
				return nil
			}
			ds.AckedCursor, ds.MaxServedCursor = ev.Cursor, ev.Cursor
			if permErrCode != "" {
				ds.LastErrorCursor, ds.LastError = ev.Cursor, permErrCode
			}
			if wErr := saveDelivery(p.book, &window, notify.ReservedWebhookConsumer, ds, false); wErr != nil {
				p.log("dfc bridge webhook: cursor=%s error=BOOK_WRITE_FAILED", ev.Cursor)
				return wErr
			}
			ackedCur = evCur
		}
		if !resp.HasMore {
			return nil
		}
	}
}

func (p *WebhookPump) backoffForAttempt(attempt int) time.Duration {
	// attempt 2 -> base*1, attempt 3 -> base*2, attempt 4 -> base*4, attempt 5 -> base*8
	shift := attempt - 2
	if shift < 0 {
		shift = 0
	}
	d := p.baseBackoff
	for range shift {
		if d >= p.maxBackoff/2 {
			return p.maxBackoff
		}
		d *= 2
	}
	if d > p.maxBackoff {
		return p.maxBackoff
	}
	return d
}

// deliverEvent executes up to WebhookMaxAttempts POST requests for a single
// event. Returns (true, "", nil) on 2xx success, (true, code, nil) on permanent
// non-retriable 3xx/4xx rejection, (false, "", nil) on retriable exhaustion, or
// (false, "", ctxErr) when cancelled.
func (p *WebhookPump) deliverEvent(ctx context.Context, ev notify.Event, generation string) (advance bool, permErrCode string, err error) {
	payload, mErr := json.Marshal(ev)
	if mErr != nil {
		return false, "", mErr
	}
	var lastCode string
	for attempt := 1; attempt <= WebhookMaxAttempts; attempt++ {
		if attempt > 1 {
			if sErr := p.sleep(ctx, p.backoffForAttempt(attempt)); sErr != nil {
				return false, "", sErr
			}
		}
		reqCtx, cancel := context.WithTimeout(ctx, p.timeout)
		req, rErr := http.NewRequestWithContext(reqCtx, http.MethodPost, p.url, bytes.NewReader(payload))
		if rErr != nil {
			cancel()
			return false, "", rErr
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Darkfactory-Cursor", ev.Cursor)
		key := ev.Cursor
		if generation != "" {
			req.Header.Set(notify.GenerationHeader, generation)
			key = generation + ":" + ev.Cursor // numeric positions can be reused after compaction
		}
		req.Header.Set("Idempotency-Key", key)
		if p.authValue != "" {
			req.Header.Set("Authorization", "Bearer"+" "+p.authValue)
		}

		resp, doErr := p.client.Do(req)
		statusCode := 0
		if resp != nil {
			statusCode = resp.StatusCode
			if resp.Body != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
			}
		}
		cancel()

		if doErr != nil {
			if errors.Is(doErr, errWebhookRedirectDenied) {
				p.log("dfc bridge webhook: cursor=%s error=REDIRECT_DENIED", ev.Cursor)
				return true, "REDIRECT_DENIED", nil
			}
			if ctx.Err() != nil {
				return false, "", ctx.Err()
			}
			if errors.Is(doErr, context.DeadlineExceeded) {
				lastCode = "TIMEOUT"
			} else {
				lastCode = "NET_ERROR"
			}
			continue
		}

		if statusCode >= 200 && statusCode <= 299 {
			return true, "", nil
		}
		if statusCode == http.StatusTooManyRequests || (statusCode >= 500 && statusCode <= 599) {
			lastCode = fmt.Sprintf("HTTP_%d", statusCode)
			continue
		}
		if statusCode >= 300 && statusCode <= 399 {
			p.log("dfc bridge webhook: cursor=%s error=REDIRECT_DENIED", ev.Cursor)
			return true, "REDIRECT_DENIED", nil
		}
		if statusCode >= 400 && statusCode <= 499 {
			code := fmt.Sprintf("HTTP_%d", statusCode)
			p.log("dfc bridge webhook: cursor=%s error=%s", ev.Cursor, code)
			return true, code, nil
		}
		lastCode = fmt.Sprintf("HTTP_%d", statusCode)
	}
	if lastCode == "" {
		lastCode = "RETRY_EXHAUSTED"
	}
	p.log("dfc bridge webhook: cursor=%s error=%s attempts=%d", ev.Cursor, lastCode, WebhookMaxAttempts)
	return false, "", nil
}
