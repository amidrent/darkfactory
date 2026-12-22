package engine

import (
	"bufio"
	"context"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/runtime"
	"df3/internal/strict"
	"df3/internal/telemetry"
	"encoding/json"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const QuotaInterval = 2 * time.Minute
const quotaGrace = 15 * time.Minute
const devinFreeSeatID = "devin/swe-2.1"
const piDeepSeekFreeSeatID = "pi/deepseek-v4.1-flash-free"

func isOpenCodeGoSeat(s runtime.Seat) bool {
	return s.Provider == "pi" && s.Family == "deepseek" && (s.Model == "deepseek-v4.1-flash" || s.Model == "deepseek-v4-pro")
}

// opencodeGoFeed reads the live OpenCode Go usage feed: an explicit opencode
// probe, the opencode-usage CLI on PATH, or a fresh <=5m regular non-symlink
// state file. Missing, stale, partial or corrupt feeds stay unknown.
func (c Collector) opencodeGoFeed(ctx context.Context) (int, bool) {
	p, explicit := c.Probes["opencode"]
	if !explicit {
		if _, err := exec.LookPath("opencode-usage"); err == nil {
			p = Probe{Command: "opencode-usage", Args: []string{"--json"}}
		} else {
			home := os.Getenv("HOME")
			if home == "" {
				return 0, false
			}
			p = Probe{File: filepath.Join(home, ".local/state/darkfactory", "opencode-usage.json")}
		}
	}
	raw, ok := readProbe(ctx, p)
	if !ok {
		return 0, false
	}
	if n, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
		if n < 0 || n > 100 {
			return 0, false
		}
		return n, true
	}
	var src struct {
		At           int64
		Status       string
		Percent      *int
		Usage        json.RawMessage
		RollingUsage json.RawMessage
		WeeklyUsage  json.RawMessage
		MonthlyUsage json.RawMessage
		QuotaPct     json.RawMessage
		Windows      json.RawMessage
	}
	if strict.Decode(raw, &src) != nil {
		return 0, false
	}
	if src.Status != "" && src.Status != "ok" {
		return 0, false
	}
	now := time.Now()
	if src.At != 0 && (src.At > now.UnixMilli() || src.At <= now.Add(-5*time.Minute).UnixMilli()) {
		return 0, false
	}
	present := func(raw json.RawMessage) bool {
		s := strings.TrimSpace(string(raw))
		return s != "" && s != "null"
	}
	structured := present(src.Usage) || present(src.RollingUsage) || present(src.WeeklyUsage) ||
		present(src.MonthlyUsage) || present(src.QuotaPct) || present(src.Windows)
	if structured {
		// Structured usage fields always govern: a top-level percent must never
		// bypass partial or lower named windows.
		return usagePercent(raw, "opencode-go", now)
	}
	if src.Percent != nil {
		if *src.Percent < 0 || *src.Percent > 100 {
			return 0, false
		}
		return *src.Percent, true
	}
	return usagePercent(raw, "opencode-go", now)
}

func devinCredentialsReady() bool {
	home := os.Getenv("HOME")
	if home == "" {
		return false
	}
	path := filepath.Join(home, ".local", "share", "devin", "credentials.toml")
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 || st.Mode().Perm() != 0600 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var buf [1]byte
	n, err := f.Read(buf[:])
	return err == nil && n > 0
}

func devinAuthStatus(ctx context.Context, bin string) bool {
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	cmd := probeCmd(ctx, bin, "auth", "status")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return false
	}
	return cmd.Wait() == nil
}

func devinAuthReady(ctx context.Context) bool {
	bin, err := exec.LookPath("devin")
	if err != nil {
		return false
	}
	if devinCredentialsReady() {
		return true
	}
	return devinAuthStatus(ctx, bin)
}

// A site adapter emits a percentage or fresh per-model counters/headers.
// Authorization stays in each native client. Never persist its raw transcript.
type Probe struct {
	Command, File string
	Args          []string
}
type Collector struct {
	Book      *book.Book
	Telemetry *telemetry.Store // borrowed; nil resolves the pinned Book's sibling
	Probes    map[string]Probe
	Seats     []runtime.Seat
}

func probeCmd(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8", "GIT_TERMINAL_PROMPT=0"}
	cmd.WaitDelay = 2 * time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return cmd
}

type codexWindow struct {
	Used *int `json:"usedPercent"`
}

func codexQuota(ctx context.Context) (int, bool) {
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	cmd := probeCmd(ctx, "codex", "app-server", "--stdio")
	input, err := cmd.StdinPipe()
	if err != nil {
		return 0, false
	}
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return 0, false
	}
	defer func() { input.Close(); cmd.Process.Kill(); _ = cmd.Wait() }()
	stop := context.AfterFunc(ctx, func() { _ = out.Close() })
	defer stop()
	enc := json.NewEncoder(input)
	if enc.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"clientInfo": map[string]string{"name": "df3", "title": "Darkfactory", "version": "3"}}}) != nil {
		return 0, false
	}
	lines := bufio.NewScanner(io.LimitReader(out, 8<<20))
	lines.Buffer(make([]byte, 4096), 4<<20)
	for lines.Scan() {
		var r struct {
			ID     int
			Result struct {
				OrdinaryUsageAllowed *bool
				RateLimits           struct {
					Primary, Secondary  codexWindow
					SpendControlReached bool
				}
			}
			Error json.RawMessage
		}
		if strict.Decode(lines.Bytes(), &r) != nil {
			continue
		}
		if (r.ID == 1 || r.ID == 2) && len(r.Error) > 0 && string(r.Error) != "null" {
			return 0, false
		}
		switch r.ID {
		case 1:
			if enc.Encode(map[string]any{"method": "initialized", "params": struct{}{}}) != nil || enc.Encode(map[string]any{"id": 2, "method": "account/rateLimits/read", "params": struct{}{}}) != nil {
				return 0, false
			}
		case 2:
			if r.Result.OrdinaryUsageAllowed != nil && !*r.Result.OrdinaryUsageAllowed || r.Result.RateLimits.SpendControlReached {
				return 0, true
			}
			if r.Result.OrdinaryUsageAllowed == nil {
				return 0, false
			}
			remaining := 101
			for _, w := range []codexWindow{r.Result.RateLimits.Primary, r.Result.RateLimits.Secondary} {
				if w.Used != nil {
					if *w.Used < 0 || *w.Used > 100 {
						return 0, false
					}
					remaining = min(remaining, 100-*w.Used)
				}
			}
			return remaining, remaining <= 100
		}
	}
	return 0, false
}

func agyGroupQuotas(raw []byte) map[string]int {
	var v struct {
		Command struct {
			Data struct {
				Groups []struct {
					Name    string
					Buckets []struct {
						Remaining *float64 `json:"remaining_fraction"`
					}
				}
			}
		}
	}
	if strict.Decode(raw, &v) != nil {
		return nil
	}
	groupFamily := map[string]string{
		"Gemini Models":         "google",
		"Claude and GPT models": "anthropic",
	}
	out := map[string]int{}
	invalid := map[string]bool{}
	for _, g := range v.Command.Data.Groups {
		fam, ok := groupFamily[g.Name]
		if !ok || invalid[fam] {
			continue
		}
		if len(g.Buckets) == 0 {
			delete(out, fam)
			invalid[fam] = true
			continue
		}
		pct := 101
		if cur, has := out[fam]; has {
			pct = cur
		}
		valid := true
		for _, b := range g.Buckets {
			if b.Remaining == nil || math.IsNaN(*b.Remaining) || math.IsInf(*b.Remaining, 0) || *b.Remaining < 0 || *b.Remaining > 1 {
				valid = false
				break
			}
			pct = min(pct, int(math.Floor(100**b.Remaining)))
		}
		if !valid || pct < 0 || pct > 100 {
			delete(out, fam)
			invalid[fam] = true
			continue
		}
		out[fam] = pct
	}
	return out
}

func readProbe(ctx context.Context, p Probe) ([]byte, bool) {
	var src io.Reader
	var cmd *exec.Cmd
	if p.File != "" {
		st, err := os.Lstat(p.File)
		if err != nil || !st.Mode().IsRegular() || time.Since(st.ModTime()) > 5*time.Minute || st.ModTime().After(time.Now()) {
			return nil, false
		}
		f, err := os.Open(p.File)
		if err != nil {
			return nil, false
		}
		defer f.Close()
		src = f
	} else {
		goruntime.LockOSThread()
		defer goruntime.UnlockOSThread()
		cmd = probeCmd(ctx, p.Command, p.Args...)
		out, err := cmd.StdoutPipe()
		if err != nil || cmd.Start() != nil {
			return nil, false
		}
		stop := context.AfterFunc(ctx, func() { _ = out.Close() })
		defer stop()
		src = out
	}
	raw, err := io.ReadAll(io.LimitReader(src, 1<<20+1))
	if cmd != nil {
		if err != nil || len(raw) > 1<<20 {
			_ = cmd.Cancel()
		}
		if cmd.Wait() != nil {
			return nil, false
		}
	}
	return raw, err == nil && len(raw) <= 1<<20
}
func (c Collector) collect(ctx context.Context, provider string) map[string]int {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out := map[string]int{}
	p, explicit := c.Probes[provider]
	var pct int
	var known bool
	var agyGroups map[string]int
	type feed struct {
		At        int64
		Status    string
		Percent   *int
		Remaining map[string]int
		Headers   map[string]map[string]string
	}
	var source feed
	hasOpenCodeGo := false
	if provider == "pi" {
		for _, s := range c.Seats {
			if isOpenCodeGoSeat(s) {
				hasOpenCodeGo = true
				break
			}
		}
	}
	var opencodePct int
	var opencodeKnown bool
	if hasOpenCodeGo {
		opencodePct, opencodeKnown = c.opencodeGoFeed(ctx)
	}
	switch {
	case !explicit && provider == "codex":
		for attempt := 0; attempt < 2 && !known && ctx.Err() == nil; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return out
				case <-time.After(200 * time.Millisecond):
				}
			}
			pct, known = codexQuota(ctx)
		}
	case !explicit && provider == "agy":
		for attempt := 0; attempt < 2 && len(agyGroups) == 0 && ctx.Err() == nil; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return out
				case <-time.After(200 * time.Millisecond):
				}
			}
			if raw, ok := readProbe(ctx, Probe{Command: "agy", Args: []string{"usage", "--json"}}); ok {
				agyGroups = agyGroupQuotas(raw)
			}
		}
	default:
		if !explicit {
			if !slices.Contains([]string{"devin", "opencode", "pi"}, provider) {
				return out
			}
			// Prefer the native subscription feed at sites that export it.
			if _, err := exec.LookPath(provider + "-usage"); err == nil {
				p = Probe{Command: provider + "-usage", Args: []string{"--json"}}
			} else {
				p = Probe{File: filepath.Join(os.Getenv("HOME"), ".local/state/darkfactory", provider+"-usage.json")}
			}
		}
		raw, ok := readProbe(ctx, p)
		if !ok && !explicit && provider == "devin" && p.Command != "" {
			raw, ok = readProbe(ctx, Probe{File: filepath.Join(os.Getenv("HOME"), ".local/state/darkfactory", "devin-usage.json")})
		}
		if !ok {
			if !explicit && provider == "devin" && devinAuthReady(ctx) {
				pct = 100
				known = true
				break
			}
			if !(provider == "pi" && hasOpenCodeGo) {
				return out
			}
		} else if n, e := strconv.Atoi(strings.TrimSpace(string(raw))); e == nil {
			pct = n
			known = true
		} else if strict.Decode(raw, &source) == nil {
			now := time.Now().UnixMilli()
			if source.Status != "" && source.Status != "ok" || source.At != 0 && (source.At > now || source.At <= now-300000) {
				if !(provider == "pi" && hasOpenCodeGo) {
					return out
				}
				source = feed{}
			} else if provider == "agy" {
				agyGroups = agyGroupQuotas(raw)
			} else {
				if source.Percent != nil {
					pct = *source.Percent
					known = true
				}
				if !known {
					pct, known = usagePercent(raw, provider, time.Now())
				}
			}
		} else {
			if !(provider == "pi" && hasOpenCodeGo) {
				return out
			}
			source = feed{}
		}
	}
	for _, s := range c.Seats {
		if s.Provider != provider || !s.Valid() {
			continue
		}
		id := key(s)
		n, ok := source.Remaining[id]
		if h, has := source.Headers[id]; has {
			n, ok = runtime.QuotaHeader(h)
		} else if !ok {
			switch {
			case provider == "agy":
				n, ok = agyGroups[s.Family]
			case provider == "devin" && id != devinFreeSeatID:
				// Paid devin seats require explicit per-seat usage.
			case provider == "pi" && id == piDeepSeekFreeSeatID:
				// OpenCode Zen DeepSeek seat never inherits generic provider-level pi quota.
			case provider == "pi" && isOpenCodeGoSeat(s):
				// Paid OpenCode Go seats bind strictly to the live opencode feed.
				n, ok = opencodePct, opencodeKnown
			default:
				n, ok = pct, known
			}
		}
		if ok && n >= 0 && n <= 100 {
			out[id] = n
		}
	}
	return out
}

func openQuotaStore(b *book.Book) (*telemetry.Store, error) {
	path, err := telemetry.BookStorePath(b)
	if err != nil {
		return nil, &quotaRefreshBookError{err}
	}
	state, err := b.View(0)
	if err != nil {
		return nil, &quotaRefreshBookError{err}
	}
	return telemetry.OpenForBook(path, state, true)
}

// quotaRefreshBookError marks a durable Book write failure so callers such as
// Portfolio.Run can distinguish it from operational telemetry degradation.
type quotaRefreshBookError struct{ err error }

func (e *quotaRefreshBookError) Error() string { return e.err.Error() }
func (e *quotaRefreshBookError) Unwrap() error { return e.err }

func (c Collector) Refresh(ctx context.Context) error {
	if c.Book == nil {
		return fault.New("QUOTA_BOOK", "Open a Book before collecting quota")
	}
	state, err := c.Book.View(0)
	if err != nil {
		return &quotaRefreshBookError{err}
	}
	if c.Telemetry == nil {
		store, err := openQuotaStore(c.Book)
		if err != nil {
			return err
		}
		defer store.Close()
		c.Telemetry = store
	}
	if c.Telemetry.ForBook(state) == nil {
		if _, pathErr := telemetry.BookStorePath(c.Book); pathErr != nil {
			return &quotaRefreshBookError{pathErr}
		}
		return telemetry.ErrGeneration
	}
	if err := c.Telemetry.CheckQuotaBookState(c.Book, state); err != nil {
		if _, pathErr := telemetry.BookStorePath(c.Book); pathErr != nil {
			return &quotaRefreshBookError{pathErr}
		}
		return err
	}
	type probeResult struct {
		at     int64
		values map[string]int
	}
	providers := map[string]*probeResult{}
	var wg sync.WaitGroup
	for _, s := range c.Seats {
		if !s.Valid() || providers[s.Provider] != nil {
			continue
		}
		r := new(probeResult)
		providers[s.Provider] = r
		wg.Go(func() {
			r.values = c.collect(ctx, s.Provider)
			r.at = time.Now().UnixMilli()
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Iterate the enrollment, not the returned values: every omission
	// invalidates the old observation, even for a partially healthy provider.
	observations := map[runtime.Seat]telemetry.QuotaObservation{}
	for _, seat := range c.Seats {
		if !seat.Valid() {
			continue
		}
		r := providers[seat.Provider]
		v := telemetry.QuotaObservation{AtMs: r.at}
		if pct, ok := r.values[key(seat)]; ok {
			v.Remaining = &pct
		}
		observations[seat] = v
	}
	if err := c.Telemetry.ReplaceQuota(ctx, observations); err != nil {
		return err
	}
	if err := c.Book.Change(0, "probe_change", func(x *book.Tx) error {
		for _, provider := range slices.Sorted(maps.Keys(providers)) {
			status := "observed"
			if len(providers[provider].values) == 0 {
				status = "QUOTA_UNAVAILABLE"
			}
			if x.Signals["probe:"+provider].Ref != status {
				x.Put(book.Signal{ID: "probe_change:" + provider, Kind: "probe_change", At: x.At, Ref: status})
				x.Put(book.Signal{ID: "probe:" + provider, Kind: "probe", At: x.At, Ref: status})
			}
		}
		return nil
	}); err != nil {
		return &quotaRefreshBookError{err}
	}
	return nil
}
