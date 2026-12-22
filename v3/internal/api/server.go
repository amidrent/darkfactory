package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"df3/internal/book"
	"df3/internal/demo"
	"df3/internal/diagnostics"
	"df3/internal/htmlsnap"
	"df3/internal/notify"
	"df3/internal/release"
	"df3/internal/scheduler"
	"df3/internal/scorecard"
	"df3/internal/strict"
	"df3/internal/telegram"
	"df3/internal/telemetry"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Server struct {
	Demo, Live          *book.Book
	Assets              fs.FS
	Host, Secret, Token string
	MiniOrigin          string
	PublicOrigin        string
	TailscaleOwner      string
	Owner               int64
	MeterKeys           map[string]string
	Telemetry           *telemetry.Store
	Write, MiniOnly     bool
	AuthProbe           func(time.Time) []telemetry.AuthWarning
}

// OwnerTrackRun is a positive allowlist, not an embedded Book fact. In
// particular, new receipt or host fields can never appear here by default.
type OwnerTrackRun struct {
	ID, Project, Kind, Provider, Family, Model                string
	ParentID                                                  string `json:",omitempty"`
	Start, End, DurationMS                                    int64
	Status                                                    string
	Exit                                                      *int
	SummaryCode                                               string `json:",omitempty"`
	TokensKnown, CacheKnown, CostKnown, ChargeKnown           bool
	TokensIn, TokensOut, CachedTokens, CostMicro, ChargeMicro *int64
}

func ownerTrackRuns(runs map[string]book.TrackRun) map[string]OwnerTrackRun {
	out := make(map[string]OwnerTrackRun, len(runs))
	for id, r := range runs {
		u := scorecard.TrackUsage(r)
		v := OwnerTrackRun{
			ID: r.ID, Project: r.Project, Kind: r.Kind, Provider: r.Provider, Family: r.Family, Model: r.Model,
			ParentID: r.ParentID, Start: r.Start, End: r.End, DurationMS: r.DurationMS,
			Status: r.Status, SummaryCode: r.SummaryCode,
			TokensKnown: u.TokensIn != nil, CacheKnown: u.CachedTokens != nil,
			CostKnown: u.CostMicro != nil, ChargeKnown: u.ChargeMicro != nil,
			TokensIn: u.TokensIn, TokensOut: u.TokensOut, CachedTokens: u.CachedTokens,
			CostMicro: u.CostMicro, ChargeMicro: u.ChargeMicro,
		}
		if r.Exit != nil {
			v.Exit = new(*r.Exit)
		}
		out[id] = v
	}
	return out
}

type Snapshot struct {
	book.State
	TrackRuns map[string]OwnerTrackRun `json:",omitempty"`
	telemetry.Freshness
	Heartbeats   map[string]int64       `json:"heartbeats"`
	LatestQuota  []telemetry.QuotaPoint `json:"quota_latest"`
	At           int64
	Queue        []book.Candidate
	Quota        map[string]int
	Probes       map[string]string       `json:",omitempty"`
	AuthWarnings []telemetry.AuthWarning `json:"auth_warnings"`
	MemGuards    []telemetry.MemGuard    `json:"mem_guards"`
	StatusSince  map[string]int64        `json:"status_since,omitempty"`
	Slots, Free  int
	Hosts        map[string]*book.Sample
	Diagnostics  diagnostics.Report
	Writable     bool
	Demo         bool

	MaxSpecReviewRounds int
}

func Project(s book.State, at, from int64, demoMode, mini bool) Snapshot {
	var l scheduler.Limits
	var last int64
	for _, q := range s.Queues {
		if q.At <= at && q.At > last {
			last = q.At
			l = scheduler.Limits{FreeMiB: q.Free, Slots: q.Slots, Quota: q.Quota, SlotMiB: q.SlotMiB, Killed: q.Killed}
		}
	}
	if demoMode {
		l = demo.Limits
	}
	hosts := telemetry.Latest(s, at)
	activeSlots := 0
	for _, ls := range s.Leases {
		if ls.Token != "" {
			activeSlots++
		}
	}
	if activeSlots == 0 {
		for _, r := range s.Runs {
			if r.End == 0 {
				activeSlots++
			}
		}
	}
	memGuards := telemetry.EvaluateMemGuards(hosts, activeSlots, l.SlotMiB, int64(l.FreeMiB), at)
	if memGuards == nil {
		memGuards = []telemetry.MemGuard{}
	}
	authWarnings := []telemetry.AuthWarning{}
	if demoMode && !mini && len(s.History) >= 35 {
		authWarnings = []telemetry.AuthWarning{
			{
				Provider:   "codex",
				Severity:   "warn",
				Code:       "AUTH_EXPIRING_SOON",
				ExpiresAt:  at + 18*3600*1000,
				RemainingS: 18 * 3600,
				HasRefresh: true,
				CheckedAt:  at,
				Message:    "Доступ Codex истекает через 18 ч",
			},
		}
	}
	statusSince := map[string]int64{}
	for _, tr := range s.Changes {
		if tr.At <= at {
			statusSince[tr.ID] = tr.At
		}
	}
	for id, t := range s.Tasks {
		if statusSince[id] == 0 {
			if t.Returned > 0 && t.Returned <= at {
				statusSince[id] = t.Returned
			} else if t.Created > 0 && t.Created <= at {
				statusSince[id] = t.Created
			}
		}
	}
	v := Snapshot{
		MaxSpecReviewRounds: book.MaxSpecReviewRounds,
		Freshness:           telemetry.Freshness{AsOfMs: at, Stale: !demoMode},
		At:                  at,
		Queue:               scheduler.Rank(s, l),
		Quota:               l.Quota,
		AuthWarnings:        authWarnings,
		MemGuards:           memGuards,
		StatusSince:         statusSince,
		Slots:               l.Slots,
		Free:                l.FreeMiB,
		Hosts:               hosts,
		Diagnostics:         diagnostics.Window(s, from, at),
	}
	// Only decision liveness markers may reach the owner UI, not signal
	// references, operational signals or revocation reasons.
	var markers map[string]book.Signal
	if !mini {
		for k, sig := range s.Signals {
			if sig.At > at {
				continue
			}
			if strings.HasPrefix(k, book.DecisionRevokedSignalPrefix) || strings.HasPrefix(k, book.DecisionConsumedSignalPrefix) {
				if markers == nil {
					markers = make(map[string]book.Signal)
				}
				markers[k] = book.Signal{ID: k, Kind: sig.Kind, At: sig.At}
			}
			if strings.HasPrefix(k, "probe:") && (sig.Ref == "observed" || sig.Ref == "QUOTA_UNAVAILABLE") {
				if v.Probes == nil {
					v.Probes = map[string]string{}
				}
				v.Probes[strings.TrimPrefix(k, "probe:")] = sig.Ref
			}
		}
	}
	// State is a value but its maps may be shared with another projection.
	// Never expose old dispatch percentages as a second, unbounded quota feed.
	if !demoMode {
		s.Queues = maps.Clone(s.Queues)
		for k, q := range s.Queues {
			if q.At > at {
				delete(s.Queues, k)
				continue
			}
			q.Quota = nil
			s.Queues[k] = q
		}
	}
	s.Tasks = maps.Clone(s.Tasks)
	s.Requests = maps.Clone(s.Requests)
	s.Projects = maps.Clone(s.Projects)
	s.Runs = maps.Clone(s.Runs)
	for k, t := range s.Tasks {
		t.Worktree = ""
		t.Source = ""
		if mini {
			t.Branch = ""
		}
		if t.Release == "verified_in_book" {
			valid := false
			for _, p := range s.Proofs {
				if p.Task == k && release.Verified(s, p) {
					valid = true
				}
			}
			if !valid {
				t.Release = "unverified"
				t.Verified = ""
			}
		}
		if mini {
			t.Feedback = ""
			t.Title = htmlsnap.Safe(t.Title)
		}
		s.Tasks[k] = t
	}
	for k, r := range s.Requests {
		r.Source = ""
		r.Raw = ""
		if mini {
			r.Title = htmlsnap.Safe(r.Title)
			r.Outcome = htmlsnap.Safe(r.Outcome)
		}
		s.Requests[k] = r
	}
	for k, p := range s.Projects {
		p.Space = ""
		p.Channel = ""
		s.Projects[k] = p
	}
	for k, r := range s.Runs {
		r.Tab, r.Machine = "", ""
		r.UsageSource, r.RateVersion, r.TariffDigest = "", "", ""
		if mini {
			r.Error = ""
		}
		s.Runs[k] = r
	}
	if len(s.SpecReviews) > 0 {
		scrubbed := maps.Clone(s.SpecReviews)
		for k, sr := range scrubbed {
			sr.ReportRelPath = ""
			sr.LogSource = ""
			if mini {
				sr.Summary = htmlsnap.Safe(sr.Summary)
			}
			scrubbed[k] = sr
		}
		s.SpecReviews = scrubbed
	}
	s.Leases = nil
	s.Samples = nil
	// Only the authenticated live owner gets the detached allowlist. Never
	// rely on the outer JSON field shadowing a raw embedded map.
	if !demoMode && !mini {
		v.TrackRuns = ownerTrackRuns(s.TrackRuns)
	}
	s.TrackRuns = nil
	// Event marks can themselves be keyed by a private release step, signal or source head.
	if len(s.ReleaseSteps) != 0 || len(s.MigrationReceipts) != 0 || !demoMode && len(s.Signals) != 0 {
		s.History = slices.DeleteFunc(slices.Clone(s.History), func(m book.Mark) bool {
			_, step := s.ReleaseSteps[m.ID]
			_, signal := s.Signals[m.ID]
			return step || m.Kind == "migration_receipt" || !demoMode && signal
		})
	}
	// Failed proofs repeat the private output digest for recovery binding.
	if !mini && len(s.ReleaseSteps) != 0 {
		s.Proofs = maps.Clone(s.Proofs)
		for id, p := range s.Proofs {
			p.FailureDigest = ""
			s.Proofs[id] = p
		}
	}
	s.ReleaseSteps = nil
	s.MigrationReceipts = nil
	s.Signals = markers
	if mini {
		s.Decisions = maps.Clone(s.Decisions)
		s.Checks = maps.Clone(s.Checks)
		s.Questions = maps.Clone(s.Questions)
		for k, v := range s.Decisions {
			v.Reason = htmlsnap.Safe(v.Reason)
			s.Decisions[k] = v
		}
		for k, v := range s.Checks {
			v.Failure = htmlsnap.Safe(v.Failure)
			v.Path = htmlsnap.Safe(v.Path)
			s.Checks[k] = v
		}
		for k, v := range s.Questions {
			v.Text = htmlsnap.Safe(v.Text)
			s.Questions[k] = v
		}
		s.Words = nil
		s.Proofs = nil
	}
	v.State = s
	return v
}

var dnsLabel = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func canonicalHTTPSOrigin(raw string) (origin, host string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || raw != "https://"+u.Host || strings.HasSuffix(u.Host, ":") {
		return "", "", false
	}
	canonPort := ""
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
			return "", "", false
		}
		if n != 443 {
			canonPort = strconv.FormatUint(n, 10)
		}
	}
	hostname := u.Hostname()
	var canonHost string
	if strings.HasPrefix(u.Host, "[") {
		if port := u.Port(); port != "" {
			if !strings.HasSuffix(u.Host, "]:"+port) {
				return "", "", false
			}
		} else if !strings.HasSuffix(u.Host, "]") {
			return "", "", false
		}
		ip, err := netip.ParseAddr(hostname)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return "", "", false
		}
		canonHost = "[" + ip.String() + "]"
	} else {
		for label := range strings.SplitSeq(hostname, ".") {
			if !dnsLabel.MatchString(label) {
				return "", "", false
			}
		}
		if len(hostname) > 253 {
			return "", "", false
		}
		canonHost = strings.ToLower(hostname)
	}
	if canonPort != "" {
		host = canonHost + ":" + canonPort
	} else {
		host = canonHost
	}
	return "https://" + host, host, true
}

func ValidMiniOrigin(origin string) bool {
	_, _, ok := canonicalHTTPSOrigin(origin)
	return ok
}

func (s Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self' data:; connect-src 'self'; manifest-src 'self'; worker-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'self' https://web.telegram.org")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	deny := func() { http.Error(w, "Нет доступа", http.StatusForbidden) }
	path := r.URL.Path
	mini := strings.HasPrefix(path, "/miniapp/")
	publicOrigin, publicHost, hasPublic := canonicalHTTPSOrigin(s.PublicOrigin)
	reqPublicHost, reqPublicHostOK := "", false
	if hasPublic && !mini {
		_, reqPublicHost, reqPublicHostOK = canonicalHTTPSOrigin("https://" + r.Host)
	}
	hostOK := r.Host == s.Host || (hasPublic && !mini && reqPublicHostOK && reqPublicHost == publicHost)
	origin := r.Header.Get("Origin")
	reqOrigin, _, reqOriginOK := canonicalHTTPSOrigin(origin)
	miniOrigin, _, hasMiniOrigin := canonicalHTTPSOrigin(s.MiniOrigin)
	allowed := origin == "" || origin == "http://"+s.Host || (hasPublic && !mini && reqOriginOK && reqOrigin == publicOrigin) || (mini && hasMiniOrigin && reqOriginOK && reqOrigin == miniOrigin)
	secFetchSites := r.Header.Values("Sec-Fetch-Site")
	crossSite := false
	for _, v := range secFetchSites {
		for tok := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "cross-site") {
				crossSite = true
				break
			}
		}
		if crossSite {
			break
		}
	}
	secFetchMode := strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode"))
	secFetchDest := strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest"))
	safeDest := secFetchDest == "" || strings.EqualFold(secFetchDest, "document")
	crossSiteOK := path == "/miniapp/" || (r.Method == http.MethodGet && path == "/" && len(r.Header.Values("Sec-Fetch-Mode")) == 1 && strings.EqualFold(secFetchMode, "navigate") && len(r.Header.Values("Sec-Fetch-Dest")) <= 1 && safeDest)
	if !hostOK || r.URL.IsAbs() || strings.Contains(path, "..") || r.URL.RawPath != "" || s.MiniOnly && !mini || len(r.Header.Values("Origin")) > 1 || len(secFetchSites) > 1 || !allowed || crossSite && !crossSiteOK {
		deny()
		return
	}
	if mini {
		path = strings.TrimPrefix(path, "/miniapp")
	}
	if !strings.HasPrefix(path, "/api/") {
		if path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			h.Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		switch path {
		case "/manifest.webmanifest":
			h.Set("Content-Type", "application/manifest+json; charset=utf-8")
		case "/sw.js":
			h.Set("Content-Type", "application/javascript; charset=utf-8")
			h.Set("Cache-Control", "no-cache")
		default:
			if path != "/" && !strings.HasPrefix(path, "/assets/") && !strings.HasPrefix(path, "/icons/") {
				http.NotFound(w, r)
				return
			}
		}
		http.StripPrefix(strings.TrimSuffix(r.URL.Path, path), http.FileServerFS(s.Assets)).ServeHTTP(w, r)
		return
	}
	body := http.MaxBytesReader(w, r.Body, 65536)
	if path == "/api/sample" && r.Method == http.MethodPost {
		if mini || !s.Write || r.Host != s.Host || origin != "" && origin != "http://"+s.Host ||
			len(r.Header.Values("X-Signature")) != 1 || r.URL.RawQuery != "" || r.URL.ForceQuery {
			deny()
			return
		}
		data, err := io.ReadAll(body)
		if err != nil {
			deny()
			return
		}
		err = telemetry.AcceptToStore(r.Context(), s.Telemetry, s.Live, s.MeterKeys, data, r.Header.Get("X-Signature"), time.Now().UnixMilli())
		switch {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, telemetry.ErrInvalid), errors.Is(err, book.ErrDenied):
			deny()
		default:
			http.Error(w, "Телеметрия недоступна", http.StatusServiceUnavailable)
		}
		return
	}
	q, parseErr := url.ParseQuery(r.URL.RawQuery)
	if parseErr != nil || q.Has("mode") && q.Get("mode") != "live" && q.Get("mode") != "demo" {
		deny()
		return
	}
	for k, vals := range q {
		switch k {
		case "at", "from", "mode", "window":
			if path == "/api/factory-events" && k != "mode" {
				deny()
				return
			}
			if k == "window" {
				if path == "/api/scorecard" && r.Method == http.MethodGet && !q.Has("from") {
					continue
				}
				if len(vals) != 1 || vals[0] != "7d" || path != "/api/state" || r.Method != http.MethodGet || q.Has("from") {
					deny()
					return
				}
				continue
			}
			if len(vals) != 1 || k == "from" && path == "/api/scorecard" {
				deny()
				return
			}
		case "project":
			if path != "/api/scorecard" || r.Method != http.MethodGet {
				deny()
				return
			}
		case "after", "limit", "consumer":
			if path != "/api/factory-events" || r.Method != http.MethodGet {
				deny()
				return
			}
		default:
			deny()
			return
		}
	}
	auth := r.Header.Get("Authorization")
	if len(r.Header.Values("Authorization")) > 1 {
		deny()
		return
	}
	owner := false
	authSource := ""
	if len(s.Secret) >= 32 && hmac.Equal([]byte(auth), []byte("Bearer "+s.Secret)) {
		owner = true
		authSource = "api_owner_key"
	} else if !mini && hasPublic && reqPublicHostOK && reqPublicHost == publicHost && strings.TrimSpace(s.TailscaleOwner) != "" {
		tsVals := r.Header.Values("Tailscale-User-Login")
		if len(tsVals) == 1 && strings.EqualFold(strings.TrimSpace(tsVals[0]), strings.TrimSpace(s.TailscaleOwner)) {
			owner = true
			authSource = "api_tailscale"
		}
	}
	if mini && (!strings.HasPrefix(auth, "tma ") || !telegram.Init(strings.TrimPrefix(auth, "tma "), s.Token, s.Owner, time.Now().Unix())) {
		deny()
		return
	}
	demoMode := q.Get("mode") == "demo" || q.Get("mode") == "" && s.Demo != nil
	db := s.Live
	if demoMode {
		db = s.Demo
	}
	if db == nil || !demoMode && !owner && !mini {
		deny()
		return
	}
	writable := !mini && s.Write && owner && q.Get("at") == ""
	h.Set("Content-Type", "application/json")
	if r.Method == "POST" {
		if !writable || q.Has("at") || q.Has("from") || len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" {
			deny()
			return
		}
		raw, err := io.ReadAll(body)
		fields, ok := strict.Object(raw)
		if err != nil || !ok {
			deny()
			return
		}
		var tick int64
		if demoMode {
			tick = 1
		}
		switch path {
		case "/api/decide":
			if authSource == "" || !strictObjectFields(fields, []string{"Project", "Kind", "Ref", "Outcome", "Reason"}, []string{"CaseID", "ChoiceText", "TTL"}) {
				deny()
				return
			}
			var in struct {
				Project, Kind, CaseID, Ref, Outcome, ChoiceText, Reason, TTL string
			}
			if json.Unmarshal(raw, &in) != nil {
				deny()
				return
			}
			ttlMs, ttlOK := parseAPIDecisionTTL(in.Kind, in.TTL)
			if !ttlOK {
				deny()
				return
			}
			var recorded book.Decision
			err = db.Change(tick, "owner", func(x *book.Tx) error {
				d := book.Decision{
					Kind:       in.Kind,
					Project:    in.Project,
					CaseID:     in.CaseID,
					Ref:        in.Ref,
					Outcome:    in.Outcome,
					ChoiceText: in.ChoiceText,
					Reason:     in.Reason,
					AuthSource: authSource,
				}
				if ttlMs > 0 {
					d.ExpiresAt = x.At + ttlMs
				}
				rec, rErr := x.RecordOwnerDecision(d)
				if rErr != nil {
					return rErr
				}
				recorded = rec
				return nil
			})
			if err != nil {
				deny()
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(recorded)
			return
		case "/api/decide/revoke":
			if authSource == "" || !strictObjectFields(fields, []string{"ID", "Reason"}, nil) {
				deny()
				return
			}
			var in struct {
				ID, Reason string
			}
			if json.Unmarshal(raw, &in) != nil {
				deny()
				return
			}
			err = db.Change(tick, "owner", func(x *book.Tx) error {
				return x.RevokeOwnerDecision(in.ID, in.Reason)
			})
			if err != nil {
				deny()
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(struct {
				ID         string `json:"ID"`
				Revoked    bool   `json:"Revoked"`
				AuthSource string `json:"AuthSource"`
			}{
				ID:         in.ID,
				Revoked:    true,
				AuthSource: authSource,
			})
			return
		}
		var input struct {
			Project, Text, Outcome, Profile, ID, SHA, Reason string
			Choice                                           *int
		}
		reqOK := (len(fields) == 3 || len(fields) == 4 && fields["Profile"] != nil) && fields["Project"] != nil && fields["Text"] != nil && fields["Outcome"] != nil && path == "/api/request"
		ansOK := len(fields) == 4 && fields["ID"] != nil && fields["SHA"] != nil && fields["Reason"] != nil && fields["Choice"] != nil && path == "/api/answer"
		exact := reqOK || ansOK
		if !exact || json.Unmarshal(raw, &input) != nil {
			deny()
			return
		}
		err = db.Change(tick, "owner", func(x *book.Tx) error {
			switch path {
			case "/api/request":
				proj := x.Projects[input.Project]
				if proj.ID == "" {
					return book.ErrDenied
				}
				prof, pErr := book.ResolveProfile(input.Profile, proj.DefaultProfile)
				if pErr != nil {
					return pErr
				}
				_, e := x.IntakeWithProfile(input.Project, input.Text, input.Outcome, "", prof, 3)
				return e
			case "/api/answer":
				if input.Choice != nil {
					return x.Answer(input.ID, input.SHA, *input.Choice, input.Reason, false)
				}
			}
			return book.ErrDenied
		})
		if err != nil {
			deny()
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != "GET" {
		deny()
		return
	}
	if path == "/api/events" && !mini {
		if q.Has("at") {
			deny()
			return
		}
		h.Set("Content-Type", "text/event-stream")
		store := s.Telemetry
		if demoMode {
			store = nil
		}
		start := time.Now()
		timer := time.NewTicker(time.Second)
		defer timer.Stop()
		streamEvents(w, r, db, store, start, timer.C)
		return
	}
	if path == "/api/factory-events" {
		if mini {
			deny()
			return
		}
		s.serveFactoryEvents(w, r, db, q)
		return
	}
	var scorecardWindow scorecard.Window
	if path == "/api/scorecard" {
		if vals, ok := q["project"]; ok && (len(vals) != 1 || vals[0] == "") {
			writeJSONError(w, http.StatusBadRequest, "INVALID_PROJECT")
			return
		}
		if !q.Has("window") {
			scorecardWindow = scorecard.Window7d
		} else if vals := q["window"]; len(vals) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "INVALID_WINDOW"})
			return
		} else {
			parsed, err := scorecard.ParseWindow(vals[0])
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "INVALID_WINDOW"})
				return
			}
			scorecardWindow = parsed
		}
	}
	var at int64
	if q.Has("at") {
		stamp, e := time.Parse(time.RFC3339Nano, q.Get("at"))
		at = stamp.UnixMilli()
		if e != nil || at <= 0 || at > time.Now().UnixMilli() && !demoMode {
			deny()
			return
		}
	}
	state, e := db.View(at)
	if e != nil {
		http.Error(w, "Книга недоступна", http.StatusServiceUnavailable)
		return
	}
	if at == 0 {
		at = time.Now().UnixMilli()
		if n := len(state.History); n > 0 {
			end := state.History[n-1].At
			if demoMode || end > at {
				at = end
			}
		}
	}
	from := at - 86400000
	if q.Get("window") == "7d" {
		from = at - 7*86400000
	}
	if q.Has("from") {
		stamp, e := time.Parse(time.RFC3339Nano, q.Get("from"))
		from = stamp.UnixMilli()
		if e != nil || from >= at {
			deny()
			return
		}
	}
	var store *telemetry.Store
	if !demoMode && s.Telemetry != nil && (path == "/api/state" || path == "/api/scorecard") {
		binding := state
		if q.Has("at") && len(state.MigrationReceipts) == 0 {
			// A pre-receipt prefix can still belong to a compacted Book. Only
			// consult the verified current generation, never its observations.
			binding, e = db.View(0)
		}
		if e == nil {
			store = s.Telemetry.ForBook(binding)
		}
	}
	switch path {
	case "/api/state":
		var ops telemetry.StateView
		if !demoMode {
			ops = store.ReadState(r.Context(), at)
			// Preserve legacy replay only for an unmigrated Book without a
			// store. Never let an older Book sample defeat an offline meter.
			if s.Telemetry != nil || len(state.MigrationReceipts) != 0 {
				state.Samples = ops.Samples
			}
		}
		v := Project(state, at, from, demoMode, mini)
		if !demoMode {
			v.Freshness, v.Heartbeats = ops.Freshness, ops.Heartbeats
			v.Quota, v.LatestQuota = ops.Quota, ops.LatestQuota
			v.Diagnostics.Heartbeat = ops.Heartbeats["daemon"]
			if v.Diagnostics.Heartbeat == 0 {
				for _, beat := range ops.Heartbeats {
					v.Diagnostics.Heartbeat = max(v.Diagnostics.Heartbeat, beat)
				}
			}
		}
		if !demoMode && !mini && !q.Has("at") {
			probe := s.AuthProbe
			if probe == nil {
				probe = telemetry.ProbeLocalAuth
			}
			if warns := probe(time.UnixMilli(at)); len(warns) > 0 {
				v.AuthWarnings = warns
			}
			if len(v.Hosts) == 0 && len(v.MemGuards) == 0 {
				if total, free := telemetry.Memory(); total > 0 {
					local := map[string]*book.Sample{"local": {Machine: "local", Role: telemetry.LocalHostRole(total), Total: total, Free: free, At: at, Online: true}}
					if mg := telemetry.EvaluateMemGuards(local, 0, 1536, free, at); len(mg) > 0 {
						v.MemGuards = mg
					}
				}
			}
		}
		v.Writable = writable
		v.Demo = demoMode
		// Preserve the scrubbed code-run contract except for nullable amounts:
		// unflagged legacy integers are not measured zeros (or known costs).
		type runJSON struct {
			book.Run
			TokensIn, TokensOut, CachedTokens, CostMicro, ChargeMicro *int64
		}
		runs := make(map[string]runJSON, len(v.Runs))
		for id, r := range v.Runs {
			u := scorecard.RunUsage(r)
			runs[id] = runJSON{r, u.TokensIn, u.TokensOut, u.CachedTokens, u.CostMicro, u.ChargeMicro}
		}
		_ = json.NewEncoder(w).Encode(struct {
			Snapshot
			Runs map[string]runJSON `json:",omitempty"`
		}{v, runs})
	case "/api/scorecard":
		rep, err := scorecard.ComputeProject(state, scorecardWindow, at, q.Get("project"))
		if errors.Is(err, scorecard.ErrInvalidProject) {
			writeJSONError(w, http.StatusBadRequest, "INVALID_PROJECT")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusServiceUnavailable, "SCORECARD_UNAVAILABLE")
			return
		}
		if demoMode {
			_ = json.NewEncoder(w).Encode(rep)
			return
		}
		series, freshness := store.ReadQuotaSeries(r.Context(), rep.FromMs, at)
		_ = json.NewEncoder(w).Encode(struct {
			scorecard.Report
			telemetry.Freshness
			QuotaSeries []telemetry.QuotaPoint `json:"quota_series"`
		}{rep, freshness, series})
	case "/api/snapshot":
		if mini {
			deny()
			return
		}
		h.Set("Content-Security-Policy", htmlsnap.CSP+"; frame-ancestors 'none'")
		h.Set("Content-Type", "text/html; charset=utf-8")
		htmlsnap.Render(w, state, at)
	default:
		http.NotFound(w, r)
	}
}

// Do not let an unavailable ancillary read reset the stream's high-water mark.
func eventRevision(ctx context.Context, db *book.Book, store *telemetry.Store, previous int64) int64 {
	state, err := db.View(0)
	if err != nil {
		return previous
	}
	rev, err := store.ForBook(state).Revision(ctx)
	if err != nil {
		return previous
	}
	return max(previous, rev)
}

// The visible client owns the connection and its 30 s disconnected fallback.
// Only Book changes produce default numeric messages. A named refresh carries
// the telemetry revision, not a fabricated Book sequence or cursor.
func streamEvents(w http.ResponseWriter, r *http.Request, db *book.Book, store *telemetry.Store, now time.Time, ticks <-chan time.Time) {
	last := -1
	var revision int64
	var next time.Time
	for {
		n, err := db.Count()
		if err != nil {
			return
		}
		changed := n != last
		if changed {
			if _, err := fmt.Fprintf(w, "data: %d\n\n", n); err != nil {
				return
			}
		}
		if store != nil && !now.Before(next) {
			next = now.Add(15 * time.Second)
			rev := eventRevision(r.Context(), db, store, revision)
			if last >= 0 && rev > revision {
				if _, err := fmt.Fprintf(w, "event: telemetry\ndata: {\"revision\":%d}\n\n", rev); err != nil {
					return
				}
				changed = true
			}
			revision = rev
		}
		if changed && http.NewResponseController(w).Flush() != nil {
			return
		}
		last = n
		select {
		case <-r.Context().Done():
			return
		case now = <-ticks:
		}
	}
}

func strictObjectFields(fields map[string]json.RawMessage, required []string, optional []string) bool {
	allowed := make(map[string]bool, len(required)+len(optional))
	for _, k := range required {
		raw, ok := fields[k]
		if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return false
		}
		allowed[k] = true
	}
	for _, k := range optional {
		allowed[k] = true
	}
	for k, raw := range fields {
		if !allowed[k] || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return false
		}
	}
	return true
}

func parseAPIDecisionTTL(kind, rawTTL string) (int64, bool) {
	rawTTL = strings.TrimSpace(rawTTL)
	if rawTTL == "" {
		if kind == "urgent_fast_track" {
			return book.DefaultUrgentDecisionTTL, true
		}
		return 0, true
	}
	dur, err := time.ParseDuration(rawTTL)
	if err != nil || dur <= 0 || dur.Milliseconds() <= 0 {
		return 0, false
	}
	ttlMs := dur.Milliseconds()
	if kind == "urgent_fast_track" && ttlMs > book.MaxUrgentDecisionTTL {
		return 0, false
	}
	return ttlMs, true
}

func writeJSONError(w http.ResponseWriter, code int, errCode string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": errCode})
}

func (s Server) serveFactoryEvents(w http.ResponseWriter, r *http.Request, db *book.Book, q url.Values) {
	if q.Has("consumer") {
		vals := q["consumer"]
		if len(vals) != 1 || !notify.ValidConsumer(vals[0]) {
			writeJSONError(w, http.StatusBadRequest, "INVALID_CONSUMER")
			return
		}
	}
	limit := notify.DefaultLimit
	if q.Has("limit") {
		vals := q["limit"]
		if len(vals) != 1 {
			writeJSONError(w, http.StatusBadRequest, "INVALID_LIMIT")
			return
		}
		parsed, err := notify.ParseLimit(vals[0])
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "INVALID_LIMIT")
			return
		}
		limit = parsed
	}
	var after notify.Cursor
	if q.Has("after") {
		vals := q["after"]
		if len(vals) != 1 {
			writeJSONError(w, http.StatusBadRequest, "INVALID_CURSOR")
			return
		}
		parsed, err := notify.ParseCursor(vals[0])
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "INVALID_CURSOR")
			return
		}
		after = parsed
	}
	window, err := db.ReadEventWindow(r.Context(), "")
	var resp notify.Response
	if err == nil {
		resp, err = window.Page(after, limit, r.Header.Values(notify.GenerationHeader))
	}
	if err != nil {
		switch {
		case r.Context().Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
			return
		case errors.Is(err, notify.ErrCursorGeneration):
			writeJSONError(w, http.StatusConflict, notify.ErrCursorGeneration.Error())
		case errors.Is(err, notify.ErrInvalidCursor):
			writeJSONError(w, http.StatusBadRequest, "INVALID_CURSOR")
		case errors.Is(err, notify.ErrInvalidLimit):
			writeJSONError(w, http.StatusBadRequest, "INVALID_LIMIT")
		case errors.Is(err, notify.ErrBookCorrupt):
			writeJSONError(w, http.StatusInternalServerError, "BOOK_CORRUPT")
		default:
			http.Error(w, "Книга недоступна", http.StatusServiceUnavailable)
		}
		return
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		http.Error(w, "Книга недоступна", http.StatusInternalServerError)
		return
	}
	if window.Generation != "" {
		w.Header().Set(notify.GenerationHeader, window.Generation)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}
