package engine

import (
	"df3/internal/book"
	"df3/internal/runtime"
	"df3/internal/specreview"
	"df3/internal/strict"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const codexLowQuotaThreshold = 20
const piDeepSeekFlashSeatID = "pi/deepseek-v4.1-flash"

func key(s runtime.Seat) string { return s.Provider + "/" + s.Model }

func hardenedExcluded(t book.Task, s runtime.Seat) bool {
	return book.EffectiveProfile(t.Profile) == book.ProfileHardened && (s.Provider == "pi" || s.Family == "deepseek")
}

func filterTaskSeats(t book.Task, seats []runtime.Seat) []runtime.Seat {
	if book.EffectiveProfile(t.Profile) != book.ProfileHardened {
		return seats
	}
	out := slices.DeleteFunc(slices.Clone(seats), func(s runtime.Seat) bool { return hardenedExcluded(t, s) })
	if out == nil {
		out = []runtime.Seat{}
	}
	return out
}

func seatInPool(seats []runtime.Seat, id string) bool {
	return slices.ContainsFunc(seats, func(s runtime.Seat) bool { return strings.EqualFold(key(s), id) })
}

func cleanGitDiffPath(raw, prefix string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, '\t'); idx >= 0 {
		s = s[:idx]
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if unq, err := strconv.Unquote(s); err == nil {
			s = unq
		} else {
			s = s[1 : len(s)-1]
		}
	}
	if s == "" || s == "/dev/null" {
		return ""
	}
	return strings.TrimPrefix(filepath.ToSlash(s), prefix)
}

func parseDiffGitHeader(rest string) (string, string) {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", ""
	}
	// Quoted paths: diff --git "a/foo bar" "b/foo bar"
	if rest[0] == '"' {
		first, rem, ok := splitQuotedToken(rest)
		if ok {
			second, _, _ := splitQuotedToken(strings.TrimSpace(rem))
			return cleanGitDiffPath(first, "a/"), cleanGitDiffPath(second, "b/")
		}
	}
	// Standard git diff --git a/<path> b/<path>
	if idx := strings.Index(rest, " b/"); idx >= 0 {
		return cleanGitDiffPath(rest[:idx], "a/"), cleanGitDiffPath(rest[idx+1:], "b/")
	}
	parts := strings.Fields(rest)
	if len(parts) >= 2 {
		return cleanGitDiffPath(parts[0], "a/"), cleanGitDiffPath(parts[1], "b/")
	}
	if len(parts) == 1 {
		return cleanGitDiffPath(parts[0], "a/"), ""
	}
	return "", ""
}

func splitQuotedToken(s string) (token, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if s[0] != '"' {
		fields := strings.Fields(s)
		if len(fields) == 0 {
			return "", "", false
		}
		tok := fields[0]
		return tok, strings.TrimSpace(s[len(tok):]), true
	}
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return s[:i+1], s[i+1:], true
		}
	}
	return s, "", true
}

func diffTargetsOffensiveHarness(diff string) bool {
	inHunk := false
	for line := range strings.SplitSeq(diff, "\n") {
		if rest, ok := strings.CutPrefix(line, "diff --git "); ok {
			inHunk = false
			from, to := parseDiffGitHeader(rest)
			if specreview.TargetsOffensiveHarness(from) || specreview.TargetsOffensiveHarness(to) {
				return true
			}
			continue
		}
		if strings.HasPrefix(line, "@@") {
			inHunk = true
		}
		if inHunk {
			continue // Even a line starting with +++ or --- can be hunk content.
		}
		for _, header := range []struct{ label, prefix string }{
			{"--- ", "a/"}, {"+++ ", "b/"}, {"rename from ", ""}, {"rename to ", ""}, {"copy from ", ""}, {"copy to ", ""},
		} {
			if raw, ok := strings.CutPrefix(line, header.label); ok && specreview.TargetsOffensiveHarness(cleanGitDiffPath(raw, header.prefix)) {
				return true
			}
		}
	}
	return false
}

// IsSecurityAudit applies D-137 to structured task metadata and Git file
// headers only. Profile, task prose and diff contents are not audit signals.
func IsSecurityAudit(t book.Task, diff string) bool {
	return t.SecurityAudit || slices.ContainsFunc(t.AllowedPaths, specreview.TargetsOffensiveHarness) ||
		diff != "" && diffTargetsOffensiveHarness(diff)
}

func d88ExcludedFamilies(t book.Task, diff string, excluded []string) []string {
	out := slices.Clone(excluded)
	if IsSecurityAudit(t, diff) && !slices.Contains(out, "openai") {
		out = append(out, "openai")
	}
	return out
}

// pool already inherits critic providers when spec_critic is unset. Only
// offensive audits expand the primary pool before attempting to route.
func (e *Engine) criticPoolForTask(role string, t book.Task, diff string) []runtime.Seat {
	seats := filterTaskSeats(t, e.pool(role))
	if (role == "critic" || role == "spec_critic") && IsSecurityAudit(t, diff) {
		for _, seat := range filterTaskSeats(t, e.pool("arbiter")) {
			if seat.Eligible(role) && !slices.Contains(seats, seat) {
				seats = append(seats, seat)
			}
		}
	}
	return seats
}

// An implicit (unrestricted) arbiter pool can cover a quota outage, but
// must not bypass a role policy with no independent primary to begin with.
func (e *Engine) routeReserve(t book.Task, primary []runtime.Seat, q map[string]int, except []string) (runtime.Seat, error) {
	if len(e.RoleProviders["arbiter"]) == 0 && !slices.ContainsFunc(primary, func(s runtime.Seat) bool {
		return !slices.Contains(except, s.Family)
	}) {
		return runtime.Seat{}, errQuota
	}
	return runtime.Route(filterTaskSeats(t, e.pool("arbiter")), q, except...)
}

// Use the same pair selection at admission and execution. A preferred
// worker can be the only available independent critic for another worker.
func (e *Engine) routeWorker(id string, q map[string]int, excluded []string, critics ...runtime.Seat) (runtime.Seat, error) {
	return e.routeWorkerWithPool(book.Task{}, id, q, excluded, critics)
}

func (e *Engine) routeWorkerWithPool(t book.Task, id string, q map[string]int, excluded []string, critics []runtime.Seat) (runtime.Seat, error) {
	workers := filterTaskSeats(t, e.pool("worker"))
	if critics == nil {
		critics = filterTaskSeats(t, e.pool("critic"))
	}
	var fallback runtime.Seat
	for _, worker := range preferred(workers, id) {
		if _, err := runtime.Route([]runtime.Seat{worker}, q, excluded...); err != nil {
			continue
		}
		criticExcluded := append(slices.Clone(excluded), worker.Family)
		if _, err := runtime.Route(critics, q, criticExcluded...); err == nil {
			return worker, nil
		}
		// Keep searching for a primary pair before admitting a reserve pair.
		if fallback.Provider == "" {
			if _, err := e.routeReserve(t, critics, q, criticExcluded); err == nil {
				fallback = worker
			}
		}
	}
	if fallback.Provider != "" {
		return fallback, nil
	}
	return runtime.Seat{}, errQuota
}

func (e *Engine) hasWorkerSeat(id string) bool {
	if id == "" {
		return false
	}
	for _, s := range e.pool("worker") {
		if strings.EqualFold(key(s), id) {
			return true
		}
	}
	return false
}

func (e *Engine) routeWorkerForTask(t book.Task, q map[string]int, excluded []string) (runtime.Seat, error) {
	spec, ok := book.LookupProfile(t.Profile)
	if !ok {
		return runtime.Seat{}, errQuota
	}
	prof := book.EffectiveProfile(t.Profile)
	effExcluded := d88ExcludedFamilies(t, "", excluded)
	workers := filterTaskSeats(t, e.pool("worker"))
	pref := t.Preferred
	if pref == "" && prof != book.ProfileHardened && seatInPool(workers, piDeepSeekFlashSeatID) {
		switch prof {
		case book.ProfileQuick:
			pref = piDeepSeekFlashSeatID
		case book.ProfileFeature:
			codexLeft, codexKnown := q["codex/gpt-6.3-astra"]
			dsLeft, dsKnown := q[piDeepSeekFlashSeatID]
			if (!codexKnown || codexLeft < codexLowQuotaThreshold) && dsKnown && dsLeft >= 5 {
				pref = piDeepSeekFlashSeatID
			}
		}
	}
	if pref == "" && spec.PreferredWorker != "" && seatInPool(workers, spec.PreferredWorker) {
		pref = spec.PreferredWorker
	}
	critics := e.criticPoolForTask("critic", t, "")
	if seat, err := e.routeWorkerWithPool(t, pref, q, effExcluded, critics); err == nil {
		return seat, nil
	}
	if book.ResolveReviewPolicy(t).AllowL2Skipped && !e.Publish && !e.isPostCutover(t) {
		seat, err := runtime.Route(preferred(workers, pref), q, effExcluded...)
		if err != nil {
			return runtime.Seat{}, errQuota
		}
		return seat, nil
	}
	return runtime.Seat{}, errQuota
}

// routeReviewForTask selects a seat for a review role (critic, spec_critic,
// arbiter, spec_review), unconditionally excluding Family == "openai" whenever
// IsSecurityAudit(t, diff) is true and failing closed with errQuota when no
// eligible seat has quota.
func (e *Engine) routeReviewForTask(role string, t book.Task, diff string, q map[string]int, except ...string) (runtime.Seat, error) {
	return e.routeReviewWithPreference(role, t, diff, q, nil, except...)
}

// A preference for distinct 5A/5B families must not look like a primary
// outage. Relax only that preference, never the worker or audit exclusions.
func (e *Engine) routeReviewWithPreference(role string, t book.Task, diff string, q map[string]int, preferExcept []string, except ...string) (runtime.Seat, error) {
	spec, ok := book.LookupProfile(t.Profile)
	if !ok {
		return runtime.Seat{}, errQuota
	}
	prof := book.EffectiveProfile(t.Profile)
	seats := e.criticPoolForTask(role, t, diff)
	if role == "critic" && spec.PreferredCritic != "" && slices.ContainsFunc(seats, func(s runtime.Seat) bool { return strings.EqualFold(key(s), spec.PreferredCritic) }) {
		seats = preferred(seats, spec.PreferredCritic)
	}
	if role == "spec_critic" && prof != book.ProfileHardened && seatInPool(seats, piDeepSeekFlashSeatID) {
		seats = preferred(seats, piDeepSeekFlashSeatID)
	}
	effExcept := d88ExcludedFamilies(t, diff, except)
	if len(preferExcept) > 0 {
		if seat, err := runtime.Route(seats, q, append(slices.Clone(effExcept), preferExcept...)...); err == nil {
			return seat, nil
		}
	}
	seat, err := runtime.Route(seats, q, effExcept...)
	if err != nil && (role == "critic" || role == "spec_critic") && !IsSecurityAudit(t, diff) {
		seat, err = e.routeReserve(t, seats, q, effExcept)
	}
	if err != nil {
		return runtime.Seat{}, errQuota
	}
	return seat, nil
}

// Rank across the union, not within each pool: an eligible preferred worker
// can serve as a finder/checker, but a critic-only seat must never write.
func (e *Engine) routeSimplifySeat(role string, t book.Task, fullDiff string, quota map[string]int, hardExcept ...string) (runtime.Seat, error) {
	profile := book.EffectiveProfile(t.Profile)
	if profile == "" {
		return runtime.Seat{}, errQuota
	}
	var pools []string
	switch role {
	case "simplify_finder", "simplify_check":
		pools = []string{"critic", "spec_critic", "worker"}
	case "simplify_apply":
		pools = []string{"worker"}
	default:
		return runtime.Seat{}, errQuota
	}
	eligible := filterTaskSeats(t, e.pool(role))
	if checker, ok := e.Adapter.(interface {
		CanLaunch(role, profile string, seat runtime.Seat) bool
	}); ok {
		eligible = slices.DeleteFunc(eligible, func(seat runtime.Seat) bool {
			return !checker.CanLaunch(role, profile, seat)
		})
	}
	var seats []runtime.Seat
	for _, pool := range pools {
		for _, seat := range e.pool(pool) {
			if seat.Family == "deepseek" && key(seat) != piDeepSeekFlashSeatID {
				continue // Only the enrolled paid Flash route is active (D-150).
			}
			if slices.Contains(eligible, seat) && !slices.Contains(seats, seat) {
				seats = append(seats, seat)
			}
		}
	}
	// preferred moves each seat to the front, so promote the primary last.
	for _, id := range []string{"codex/gpt-6.3-astra", "pi/gemini-helium", "agy/gemini-helium", piDeepSeekFlashSeatID} {
		if seatInPool(seats, id) {
			seats = preferred(seats, id)
		}
	}
	seat, err := runtime.Route(seats, quota, d88ExcludedFamilies(t, fullDiff, hardExcept)...)
	if err != nil {
		return runtime.Seat{}, errQuota
	}
	return seat, nil
}

func (e *Engine) quota() map[string]int {
	now := time.Now().UnixMilli()
	q := maps.Clone(e.Limits.Quota)
	var stamp int64
	if e.QuotaFile != "" {
		var src struct {
			At        int64
			Remaining map[string]int
			Headers   map[string]map[string]string
		}
		q = nil
		if raw, err := os.ReadFile(e.QuotaFile); err == nil && len(raw) <= 1<<20 && strict.Decode(raw, &src) == nil && src.At > now-300000 && src.At <= now {
			stamp = src.At
			q = src.Remaining
			if q == nil {
				q = map[string]int{}
			}
			for id, h := range src.Headers {
				if pct, ok := runtime.QuotaHeader(h); ok {
					q[id] = pct
				}
			}
		}
	}
	s, err := e.B.View(0)
	if err != nil {
		return nil
	}
	out := map[string]int{}
	for _, seat := range e.Seats {
		id := key(seat)
		pct, known := q[id]
		observed := stamp
		m := s.Signals["subscription:"+id]
		if m.At > now-quotaGrace.Milliseconds() && (!known || m.At > observed) {
			pct, err = strconv.Atoi(m.Ref)
			known = err == nil
			observed = m.At
		}
		v := s.Signals["quota:"+id]
		// A direct rate-limit receipt wins even if the authorizing client
		// immediately echoes an older, nonzero cached subscription window.
		if (v.At > observed || v.Ref == "0") && v.At > now-300000 {
			pct, err = strconv.Atoi(v.Ref)
			known = err == nil
		}
		if known && pct >= 0 && pct <= 100 {
			out[id] = pct
		}
	}
	return out
}
func (e *Engine) reserve(x *book.Tx, t book.Task, j runtime.Job) error {
	remaining := e.CapMicro
	for _, r := range x.Runs {
		if x.Tasks[r.Task].Request != t.Request {
			continue
		}
		n := r.CostMicro
		if r.Status != "ok" {
			n = max(n, r.Reserved)
		}
		if n < 0 || n > remaining {
			return book.ErrDenied
		}
		remaining -= n
	}
	if j.MaxCostMicro < 0 || j.MaxCostMicro > remaining {
		return book.ErrDenied
	}
	return nil
}
func preferred(seats []runtime.Seat, id string) []runtime.Seat {
	if id == "" {
		return seats
	}
	for i, s := range seats {
		if strings.EqualFold(key(s), id) {
			out := []runtime.Seat{s}
			out = append(out, seats[:i]...)
			return append(out, seats[i+1:]...)
		}
	}
	return nil
}
