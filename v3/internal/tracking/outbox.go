// Package tracking implements the v1 reporter protocol and its durable outbox.
// It has no execution, task or release capabilities.
package tracking

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	jitter "math/rand/v2"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"syscall"
	"time"

	"df3/internal/book"
	"df3/internal/usage"
	"golang.org/x/sys/unix"
)

const (
	MaxInput = 16 << 10
	Timeout  = 250 * time.Millisecond
	// Charge the worst case for each phase, including its signed wrapper and
	// retry metadata. A start also owns a physically allocated finish slot.
	slotSize   = 20 << 10
	maxSlots   = (64 << 20) / slotSize
	start      = book.TrackPhaseStart
	finish     = book.TrackPhaseFinish
	reserve    = "reserve"
	quarantine = "quarantine"
)

var (
	ErrTarget   = errors.New("TRACK_TARGET")
	ErrSpool    = errors.New("TRACK_SPOOL")
	ErrSpace    = errors.New("TRACK_SPACE")
	ErrPending  = errors.New("TRACK_PENDING")
	ErrGap      = errors.New("TRACK_GAP")
	ErrRejected = errors.New("TRACK_REJECTED")
	ErrProtocol = errors.New("TRACK_PROTOCOL")
	projectID   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	opaqueID    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	digest      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	secret      = regexp.MustCompile(`^[A-Za-z0-9._~+/-]{32,512}={0,2}$`)
)

// Canonical v1 JSON uses lexicographically ordered keys and exact integers
// (including usage counters beyond the range of lossless float64 conversion).
func canonical(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil || (*jsontext.Value)(&b).Canonicalize(jsontext.CanonicalizeRawInts(false)) != nil {
		return nil
	}
	return b
}

// Go's standard unmarshal alone accepts missing required fields, case aliases
// and null scalars. Require the exact typed shape, including explicit exit:null.
func exact(raw []byte, dst any) bool {
	if jsonv2.Unmarshal(raw, dst, jsonv2.RejectUnknownMembers(true)) != nil {
		return false
	}
	b := jsontext.Value(bytes.Clone(raw))
	return b.Canonicalize(jsontext.CanonicalizeRawInts(false)) == nil && bytes.Equal(b, canonical(dst))
}

func hash(b []byte) string {
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}

func mac(key string, b []byte) string {
	h := hmac.New(sha256.New, []byte(key))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

type startRecord struct {
	ID       string `json:"id"`
	Project  string `json:"project"`
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	Family   string `json:"family"`
	Model    string `json:"model"`
	Start    int64  `json:"start_ms"`
	ParentID string `json:"parent_id,omitempty"`
}

type finishRecord struct {
	ID          string        `json:"id"`
	Project     string        `json:"project"`
	End         int64         `json:"end_ms"`
	DurationMS  int64         `json:"duration_ms"`
	Status      string        `json:"status"`
	Exit        *int          `json:"exit"`
	SummaryCode string        `json:"summary_code"`
	Artifact    string        `json:"artifact_sha256,omitempty"`
	Log         string        `json:"log_sha256,omitempty"`
	Usage       *usage.Record `json:"usage_receipt,omitempty"`
}

// Ack is the entire public success surface. A pending CLI receipt is not a
// bridge acknowledgment and cannot retire a file.
type Ack struct {
	ID        string `json:"id"`
	Phase     string `json:"phase"`
	Status    string `json:"status"`
	Duplicate bool   `json:"duplicate"`
}

type envelope struct {
	Version     int             `json:"version"`
	Phase       string          `json:"phase"`
	Record      json.RawMessage `json:"record"`
	ReporterID  string          `json:"reporter_id"`
	Attestation string          `json:"attestation,omitempty"`
}

// grant is the private --track-key-file format. The reporter, transport and
// optional host usage keys are independent. No credential goes into the spool.
type grant struct {
	ID         string   `json:"reporter_id"`
	Transport  string   `json:"bearer"`
	SigningKey string   `json:"signing_key"`
	Projects   []string `json:"projects"`
	UsageKey   string   `json:"usage_key,omitempty"`
}

type Reporter struct {
	grant grant
	usage *usage.Signer
}

func LoadReporter(path string) (*Reporter, error) {
	raw, err := readPrivate(unix.AT_FDCWD, path, MaxInput)
	var g grant
	if err != nil || !exact(raw, &g) || !projectID.MatchString(g.ID) || !secret.MatchString(g.Transport) ||
		!secret.MatchString(g.SigningKey) || g.SigningKey == g.Transport || !validProjects(g.Projects) {
		return nil, ErrTarget
	}
	r := &Reporter{grant: g}
	if g.UsageKey != "" {
		if !secret.MatchString(g.UsageKey) || g.UsageKey == g.SigningKey || g.UsageKey == g.Transport {
			return nil, ErrTarget
		}
		r.usage, err = usage.NewSigner(g.ID, []byte(g.UsageKey))
		if err != nil {
			return nil, ErrTarget
		}
	}
	return r, nil
}

func validProjects(projects []string) bool {
	seen := make(map[string]bool)
	for _, p := range projects {
		if !projectID.MatchString(p) || seen[p] {
			return false
		}
		seen[p] = true
	}
	return len(seen) != 0
}

func (r *Reporter) Authorize(candidate string) bool {
	return r.grant.Transport != "" && hmac.Equal([]byte(r.grant.Transport), []byte(candidate))
}

func (r *Reporter) Allows(project string) bool { return slices.Contains(r.grant.Projects, project) }

// Record is created only after validation. The phase digest covers the
// normalized record, not a credential, retry counter or delivery timestamp.
type Record struct {
	run   book.TrackRun
	phase string
	raw   []byte
}

func (r Record) Project() string { return r.run.Project }
func (r Record) Phase() string   { return r.phase }
func (r Record) ID() string      { return r.run.ID }

func (r Record) Apply(tx *book.Tx) (Ack, error) {
	var run book.TrackRun
	var duplicate bool
	var err error
	switch r.phase {
	case start:
		if p := r.run.ParentID; p != "" && tx.TrackRuns[p].ID == "" {
			return Ack{}, book.ErrTrackOrder
		}
		run, duplicate, err = tx.StartTrack(r.run, hash(r.raw))
	case finish:
		run, duplicate, err = tx.FinishTrack(r.run, hash(r.raw))
	default:
		return Ack{}, book.ErrTrackInvalid
	}
	if err != nil {
		return Ack{}, err
	}
	return Ack{run.ID, r.phase, run.Status, duplicate}, nil
}

// Only separately authenticated measurements may enter a TrackRun. The host
// hashes its private launch/session handles before signing a track receipt.
func (r *Reporter) measure(t *book.TrackRun, m *usage.Record) bool {
	if r.usage == nil || r.usage.VerifyRecord(*m) != nil || m.Scope.RunID != t.ID || m.Scope.EndMS != t.End ||
		!digest.MatchString(m.ID) || !digest.MatchString(m.Scope.Session) || !digest.MatchString(m.Scope.LaunchNonce) ||
		!projectID.MatchString(m.Scope.Backend) || !book.Clean(m.Scope.Model) {
		return false
	}
	// FinishTrack binds these to the original model and launch time.
	t.Start, t.Model = m.Scope.StartMS, m.Scope.Model
	a := m.Accounting
	t.TokensKnown, t.TokensIn, t.TokensOut = a.Tokens.Known, int(a.Tokens.In), int(a.Tokens.Out)
	t.CacheKnown, t.CachedTokens = a.Tokens.CacheKnown, int(a.Tokens.Cached)
	t.ChargeKnown, t.ChargeMicro = a.Charge.Known, int(a.Charge.Micro)
	t.CostKnown, t.CostMicro = a.Cost.Known, int(a.Cost.Micro)
	t.UsageSource, t.RateVersion, t.TariffDigest = string(a.Cost.Source), a.Cost.RateVersion, a.Cost.TariffDigest
	return t.ValidUsage()
}

func validOutcome(f finishRecord) bool {
	if f.Exit != nil && (*f.Exit < -255 || *f.Exit > 255) {
		return false
	}
	nonzero := f.Exit != nil && *f.Exit != 0
	switch f.Status {
	case book.TrackStatusOK:
		// Only the Book can tell whether this was a settled model turn.
		return !nonzero && f.SummaryCode == book.TrackSummaryCompleted
	case book.TrackStatusFailed:
		return nonzero && (f.SummaryCode == book.TrackSummaryNonzero || f.SummaryCode == book.TrackSummarySignal)
	case book.TrackStatusCancelled:
		return nonzero && f.SummaryCode == book.TrackSummarySignal || f.Exit == nil && f.SummaryCode == book.TrackSummaryAbandoned
	case book.TrackStatusInfraFailed:
		return nonzero && f.SummaryCode == book.TrackSummarySignal || f.Exit == nil && f.SummaryCode == book.TrackSummaryLaunchFailed
	case book.TrackStatusUnknown:
		return f.Exit == nil && (f.SummaryCode == book.TrackSummaryLost || f.SummaryCode == book.TrackSummaryTurnUnconfirmed)
	}
	return false
}

func (r *Reporter) parse(phase string, raw []byte) (Record, error) {
	const lastMS = 253402300799999
	if len(raw) > MaxInput {
		return Record{}, book.ErrTrackInvalid
	}
	var t book.TrackRun
	var normalized []byte
	switch phase {
	case start:
		var f startRecord
		if !exact(raw, &f) || !book.ValidTrackKind(f.Kind) || !book.ValidTrackModel(f.Provider, f.Family, f.Model) ||
			f.Start < 1 || f.Start > lastMS || f.ParentID != "" && (!opaqueID.MatchString(f.ParentID) || f.ParentID == f.ID) {
			return Record{}, book.ErrTrackInvalid
		}
		t = book.TrackRun{ID: f.ID, Project: f.Project, ParentID: f.ParentID, Kind: f.Kind, Provider: f.Provider, Family: f.Family, Model: f.Model, Start: f.Start, Status: book.TrackStatusRunning}
		normalized = canonical(f)
	case finish:
		var f finishRecord
		if !exact(raw, &f) || f.End < 1 || f.End > lastMS || f.DurationMS < 0 || f.DurationMS > book.MaxTrackDurationMS || !validOutcome(f) ||
			f.Artifact != "" && !digest.MatchString(f.Artifact) || f.Log != "" && !digest.MatchString(f.Log) {
			return Record{}, book.ErrTrackInvalid
		}
		t = book.TrackRun{ID: f.ID, Project: f.Project, End: f.End, DurationMS: f.DurationMS, Status: f.Status, Exit: f.Exit, SummaryCode: f.SummaryCode, ArtifactSHA256: f.Artifact, LogSHA256: f.Log}
		if f.Usage != nil && !r.measure(&t, f.Usage) {
			return Record{}, book.ErrTrackInvalid
		}
		normalized = canonical(f)
	default:
		return Record{}, book.ErrTrackInvalid
	}
	if !opaqueID.MatchString(t.ID) || !r.Allows(t.Project) {
		return Record{}, book.ErrTrackInvalid
	}
	return Record{t, phase, normalized}, nil
}

func (r *Reporter) sign(rec Record) []byte {
	e := envelope{Version: 1, Phase: rec.phase, Record: rec.raw, ReporterID: r.grant.ID}
	e.Attestation = mac(r.grant.SigningKey, canonical(e))
	return canonical(e)
}

// Verify is shared by spool recovery and the isolated POST /api/track grant.
// Transport authorization and fleet admission remain independent checks.
func (r *Reporter) Verify(raw []byte) (Record, error) {
	var e envelope
	if len(raw) > slotSize || !exact(raw, &e) || e.Version != 1 || e.ReporterID != r.grant.ID || !digest.MatchString(e.Attestation) {
		return Record{}, book.ErrTrackInvalid
	}
	sig := e.Attestation
	e.Attestation = ""
	if !hmac.Equal([]byte(sig), []byte(mac(r.grant.SigningKey, canonical(e)))) {
		return Record{}, book.ErrTrackInvalid
	}
	return r.parse(e.Phase, e.Record)
}

type Outbox struct {
	dir      string
	reporter Reporter
	deliver  func(context.Context, []byte, Record) (Ack, error)
	now      func() time.Time
}

func (o *Outbox) Allows(project string) bool { return o.reporter.Allows(project) }

// Remote accepts only the literal loopback forward. No DNS, proxy lookup,
// redirects, ambient cookies or reusable transport connections.
func Remote(dir, base, keyFile string) (*Outbox, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
		return nil, ErrTarget
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 || base != u.Scheme+"://"+net.JoinHostPort(u.Hostname(), strconv.Itoa(port)) {
		return nil, ErrTarget
	}
	r, err := LoadReporter(keyFile)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: Timeout, Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 8192},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	o := &Outbox{dir: dir, reporter: *r, now: time.Now}
	o.deliver = func(ctx context.Context, body []byte, rec Record) (Ack, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/track", bytes.NewReader(body))
		if err != nil {
			return Ack{}, ErrTarget
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+r.grant.Transport)
		resp, err := client.Do(req)
		if err != nil {
			return Ack{}, ErrPending
		}
		defer resp.Body.Close()
		return response(resp, rec)
	}
	return o, nil
}

func response(resp *http.Response, rec Record) (Ack, error) {
	code := resp.StatusCode
	if code >= 500 {
		return Ack{}, ErrPending
	}
	content, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if readErr != nil && code < 400 {
		// A broken connection after the commit is still an outage, not an ack.
		return Ack{}, ErrPending
	}
	valid := err == nil && content == "application/json" && len(resp.Header.Values("Content-Type")) == 1 && readErr == nil && len(body) <= 4096
	if code >= 400 && code < 500 {
		if code == http.StatusConflict && valid {
			var e struct {
				OK   *bool  `json:"ok,omitempty"`
				Code string `json:"error"`
			}
			if exact(body, &e) && (e.OK == nil || !*e.OK) {
				switch e.Code {
				case "TRACK_ORDER":
					return Ack{}, book.ErrTrackOrder
				case "TRACK_CONFLICT":
					return Ack{}, book.ErrTrackConflict
				}
			}
		}
		return Ack{}, ErrRejected
	}
	var a Ack
	if !valid || !exact(body, &a) || a.ID != rec.ID() || a.Phase != rec.phase ||
		!(code == http.StatusCreated && !a.Duplicate || code == http.StatusOK && a.Duplicate) ||
		a.Status != rec.run.Status && !(a.Duplicate && a.Phase == start && book.ValidTrackStatus(a.Status)) {
		return Ack{}, ErrProtocol
	}
	return a, nil
}

// Local never initializes a Book. Each bounded attempt owns its own handle:
// Change has no context parameter, so check cancellation again inside SQLite's
// writer lock. A late commit is safe: only an observed ack retires a phase.
func Local(dir, db string, projects []string) (*Outbox, error) {
	abs, err := filepath.Abs(db)
	if err != nil || !validProjects(projects) {
		return nil, ErrTarget
	}
	info, err := os.Lstat(abs)
	real, resolveErr := filepath.EvalSymlinks(abs)
	if err != nil || resolveErr != nil || real != abs || !private(info, 0600) || info.Size() == 0 {
		return nil, ErrTarget
	}
	parent, err := os.Stat(filepath.Dir(abs))
	if err != nil || !private(parent, os.ModeDir|0700) {
		return nil, ErrTarget
	}
	r := Reporter{grant: grant{ID: "local-" + hash([]byte(abs))[:32], Projects: slices.Clone(projects)}}
	// Never take the local measurement trust anchor from stdin or a selected
	// spool. Like the Book it must be provisioned in the trusted Book directory.
	key, err := readPrivate(unix.AT_FDCWD, abs+".track-usage-key", 515)
	if !errors.Is(err, unix.ENOENT) {
		key = bytes.TrimSuffix(key, []byte{'\n'})
		if err != nil || !secret.Match(key) {
			return nil, ErrTarget
		}
		r.usage, err = usage.NewSigner("track-host-v1", key)
		if err != nil {
			return nil, ErrTarget
		}
	}
	o := &Outbox{dir: dir, reporter: r, now: time.Now}
	o.deliver = func(ctx context.Context, _ []byte, rec Record) (Ack, error) {
		type result struct {
			ack Ack
			err error
		}
		done := make(chan result, 1)
		go func() {
			var a Ack
			b, err := book.OpenExisting(abs)
			if err == nil {
				err = b.Change(0, "track_"+rec.phase, func(tx *book.Tx) error {
					if ctx.Err() != nil {
						return ErrPending
					}
					var applyErr error
					a, applyErr = rec.Apply(tx)
					return applyErr
				})
				b.Close()
			}
			done <- result{a, err}
		}()
		select {
		case <-ctx.Done():
			return Ack{}, ErrPending
		case v := <-done:
			switch v.err {
			case nil, book.ErrTrackConflict, book.ErrTrackOrder, book.ErrTrackInvalid:
				return v.ack, v.err
			}
			if errors.Is(v.err, book.ErrMaintenance) || errors.Is(v.err, book.ErrBookBusy) || errors.Is(v.err, ErrPending) {
				return Ack{}, ErrPending
			}
			return Ack{}, ErrTarget
		}
	}
	return o, nil
}

// The spool is pinned by directory descriptors. The root flock protects only
// filesystem mutations and admission accounting; it is dropped across IPC.
type spool struct {
	*Outbox
	dirs  map[string]*os.File
	locks *os.File
}

func private(info os.FileInfo, mode os.FileMode) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid()) && info.Mode() == mode && (info.IsDir() || st.Nlink == 1)
}

func openAt(dir int, path string, flags int, mode uint64) (*os.File, error) {
	fd, err := unix.Openat2(dir, path, &unix.OpenHow{Flags: uint64(flags | unix.O_NONBLOCK | unix.O_CLOEXEC), Mode: mode, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func readPrivate(dir int, path string, limit int64) ([]byte, error) {
	f, err := openAt(dir, path, unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !private(st, 0600) || st.Size() < 1 || st.Size() > limit {
		return nil, ErrSpool
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) != st.Size() {
		return nil, ErrSpool
	}
	return b, nil
}

func directory(parent int, name string) (*os.File, error) {
	if err := unix.Mkdirat(parent, name, 0700); err == nil {
		if unix.Fsync(parent) != nil {
			return nil, ErrSpool
		}
	} else if !errors.Is(err, unix.EEXIST) {
		return nil, ErrSpool
	}
	f, err := openAt(parent, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, ErrSpool
	}
	info, err := f.Stat()
	if err != nil || !private(info, os.ModeDir|0700) {
		f.Close()
		return nil, ErrSpool
	}
	return f, nil
}

func (s *spool) fd(dir string) int { return int(s.dirs[dir].Fd()) }
func (s *spool) close() {
	if s.locks != nil {
		s.locks.Close()
	}
	for _, f := range s.dirs {
		f.Close()
	}
}

func (s *spool) lock() error {
	until := time.Now().Add(Timeout)
	for {
		err := unix.Flock(s.fd(""), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(until) {
			return ErrSpool
		}
		time.Sleep(time.Millisecond)
	}
}

func (s *spool) open() error {
	if s.dir == "" || filepath.Clean(s.dir) != s.dir || s.dir == "." || s.dir == "/" || filepath.Base(s.dir) == ".." {
		return ErrSpool
	}
	parent, err := openAt(unix.AT_FDCWD, filepath.Dir(s.dir), unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return ErrSpool
	}
	defer parent.Close()
	root, err := directory(int(parent.Fd()), filepath.Base(s.dir))
	if err != nil {
		return err
	}
	s.dirs = map[string]*os.File{"": root}
	if err = s.lock(); err != nil {
		return err
	}
	for _, dir := range []string{start, finish, reserve, quarantine} {
		f, err := directory(s.fd(""), dir)
		if err != nil {
			return err
		}
		s.dirs[dir] = f
	}
	s.locks, err = openAt(s.fd(""), ".locks", unix.O_RDWR|unix.O_CREAT, 0600)
	if err != nil {
		return ErrSpool
	}
	info, err := s.locks.Stat()
	if err != nil || !private(info, 0600) {
		return ErrSpool
	}
	if s.reporter.grant.SigningKey == "" {
		// A local, existing-only Book target has no transport credential.
		// Keep a separate random signing key across process restarts.
		key, err := readPrivate(s.fd(""), ".local-key", 64)
		if errors.Is(err, unix.ENOENT) {
			key = []byte(rand.Text() + rand.Text())
			err = s.atomic("", ".local-key", key, false, 0)
		}
		if err != nil || !secret.Match(key) {
			return ErrSpool
		}
		s.reporter.grant.SigningKey = string(key)
	}
	return nil
}

func randomID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

// Preserve admission time on atomic retries. Inventory can report age with
// fstatat alone, without parsing the entire 64 MiB queue under the root lock.
func writeAndSync(f *os.File, data []byte, since int64) error {
	_, err := f.Write(data)
	if err == nil && since != 0 {
		stamp := unix.NsecToTimeval(time.UnixMilli(since).UnixNano())
		err = unix.Futimes(int(f.Fd()), []unix.Timeval{stamp, stamp})
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return ErrSpool
	}
	return nil
}

func (s *spool) atomic(dir, id string, data []byte, replace bool, since int64) error {
	fd := s.fd(dir)
	tmp := ".tmp-" + randomID()
	f, err := openAt(fd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return ErrSpool
	}
	defer unix.Unlinkat(fd, tmp, 0)
	if err := writeAndSync(f, data, since); err != nil {
		return err
	}
	flags := uint(unix.RENAME_NOREPLACE)
	if replace {
		flags = 0
	}
	if unix.Renameat2(fd, tmp, fd, id, flags) != nil || unix.Fsync(fd) != nil {
		return ErrSpool
	}
	return nil
}

func (s *spool) move(from, name, to, dest string) error {
	a, b := s.fd(from), s.fd(to)
	if unix.Renameat2(a, name, b, dest, unix.RENAME_NOREPLACE) != nil || unix.Fsync(b) != nil || unix.Fsync(a) != nil {
		return ErrSpool
	}
	return nil
}

func (s *spool) remove(dir, id string) error {
	fd := s.fd(dir)
	if unix.Unlinkat(fd, id, 0) != nil || unix.Fsync(fd) != nil {
		return ErrSpool
	}
	return nil
}

func (s *spool) names(dir string) ([]string, error) {
	f, err := openAt(s.fd(dir), ".", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, ErrSpool
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, ErrSpool
	}
	return names, nil
}

// Journal the exact signed bytes. Authenticate scheduling metadata too: a
// corrupt next-attempt time must not silently hide a record indefinitely.
type pending struct {
	Body    json.RawMessage `json:"envelope"`
	Since   int64           `json:"since_ms"`
	Next    int64           `json:"next_ms"`
	Attempt int             `json:"attempt"`
	Blocked bool            `json:"blocked,omitempty"`
	Seal    string          `json:"seal,omitempty"`
}

func (s *spool) encode(p pending) []byte {
	p.Seal = ""
	p.Seal = mac(s.reporter.grant.SigningKey, canonical(p))
	return canonical(p)
}

func (s *spool) parsePending(raw []byte, id, phase string) (pending, Record, bool) {
	raw = bytes.TrimSpace(raw)
	var p pending
	if !exact(raw, &p) || p.Since <= 0 || p.Attempt < 0 || p.Attempt > 10 || !hmac.Equal(raw, s.encode(p)) {
		return pending{}, Record{}, false
	}
	rec, err := s.reporter.Verify(p.Body)
	if err != nil || rec.ID() != id || rec.phase != phase {
		return pending{}, Record{}, false
	}
	return p, rec, true
}

func (s *spool) load(phase, id string) (pending, Record, error) {
	raw, err := readPrivate(s.fd(phase), id, slotSize)
	if errors.Is(err, unix.ENOENT) {
		return pending{}, Record{}, nil
	}
	if err == nil {
		if p, rec, ok := s.parsePending(raw, id, phase); ok {
			return p, rec, nil
		}
	}
	if s.move(phase, id, quarantine, randomID()) != nil {
		return pending{}, Record{}, ErrSpool
	}
	return pending{}, Record{}, ErrGap
}

type reserveKind int

const (
	reserveAbsent reserveKind = iota
	reserveStart
	reserveFinish
)

// reserveSlotSecurity reports whether a reserve entry violates the private
// regular-file contract (type, symlink, owner, mode or hardlink count).
func reserveSlotSecurity(st unix.Stat_t) bool {
	return st.Mode != unix.S_IFREG|0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1
}

// reserveSlotAllocated is the shared physical-slot predicate for reservations.
func reserveSlotAllocated(st unix.Stat_t) bool {
	return st.Size == slotSize && st.Blocks*512 >= slotSize
}

// inspectReserve validates reserve/<id> before any caller may trust, retire or
// overwrite it. Missing slots are reported as reserveAbsent. Security
// violations return ErrSpool without touching the entry; truncated, malformed,
// wrong-ID and wrong-phase slots are moved to quarantine and return ErrGap.
func (s *spool) inspectReserve(id string) (reserveKind, pending, Record, error) {
	var st unix.Stat_t
	err := unix.Fstatat(s.fd(reserve), id, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return reserveAbsent, pending{}, Record{}, nil
	}
	if err != nil || reserveSlotSecurity(st) {
		return reserveAbsent, pending{}, Record{}, ErrSpool
	}
	if !reserveSlotAllocated(st) {
		if err := s.move(reserve, id, quarantine, randomID()); err != nil {
			return reserveAbsent, pending{}, Record{}, err
		}
		return reserveAbsent, pending{}, Record{}, ErrGap
	}
	raw, err := readPrivate(s.fd(reserve), id, slotSize)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return reserveAbsent, pending{}, Record{}, nil
		}
		if err := s.move(reserve, id, quarantine, randomID()); err != nil {
			return reserveAbsent, pending{}, Record{}, err
		}
		return reserveAbsent, pending{}, Record{}, ErrGap
	}
	if p, _, ok := s.parsePending(raw, id, finish); ok {
		return reserveFinish, p, Record{}, nil
	}
	if launch, err := s.reporter.Verify(bytes.TrimSpace(raw)); err == nil && launch.phase == start && launch.ID() == id {
		return reserveStart, pending{}, launch, nil
	}
	if err := s.move(reserve, id, quarantine, randomID()); err != nil {
		return reserveAbsent, pending{}, Record{}, err
	}
	return reserveAbsent, pending{}, Record{}, ErrGap
}

// enqueue(finish) overwrites reserve/<id> in place with the sealed finish
// wrapper and then moves it to finish/<id>. If the process dies or the move
// fails in that window, complete the interrupted move instead of treating the
// authenticated completion as a bad start reservation.
func (s *spool) recoverReservedFinish(id string) (bool, error) {
	kind, p, _, err := s.inspectReserve(id)
	if err != nil || kind != reserveFinish {
		return false, err
	}
	done, err := readPrivate(s.fd(finish), id, slotSize)
	if errors.Is(err, unix.ENOENT) {
		if err := s.move(reserve, id, finish, id); err != nil {
			return false, err
		}
		return true, nil
	}
	if err != nil {
		return false, nil
	}
	if fp, _, ok := s.parsePending(done, id, finish); ok && bytes.Equal(fp.Body, p.Body) {
		if err := s.remove(reserve, id); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func (s *spool) space(extra int) error {
	count := extra
	for _, dir := range []string{start, finish, reserve} {
		names, err := s.names(dir)
		if err != nil {
			return err
		}
		count += len(names)
	}
	var fs unix.Statfs_t
	if unix.Fstatfs(s.fd(""), &fs) != nil {
		return ErrSpool
	}
	if !room(count, extra, fs.Bavail*uint64(fs.Bsize)) {
		return ErrSpace
	}
	return nil
}

func room(count, extra int, available uint64) bool {
	// Leave a scratch slot for an atomic retry update.
	return count <= maxSlots && available >= uint64(extra+1)*slotSize
}

func (s *spool) reserved(id string) (bool, error) {
	var st unix.Stat_t
	err := unix.Fstatat(s.fd(reserve), id, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil || reserveSlotSecurity(st) {
		return false, ErrSpool
	}
	return reserveSlotAllocated(st), nil
}

func (s *spool) release(id string) error {
	kind, _, _, err := s.inspectReserve(id)
	if err != nil || kind == reserveAbsent {
		return err
	}
	if kind != reserveStart {
		// Never silently retire an authenticated pending finish wrapper.
		return ErrGap
	}
	return s.remove(reserve, id)
}

func padded(data []byte) []byte {
	return append(data, bytes.Repeat([]byte{' '}, slotSize-len(data))...)
}

func matchReservation(launch, rec Record) error {
	if rec.phase == start {
		if !bytes.Equal(launch.raw, rec.raw) {
			return book.ErrTrackConflict
		}
		return nil
	}
	a, b := launch.run, rec.run
	if b.Project != a.Project || b.Model != "" && b.Model != a.Model || b.Start != 0 && b.Start != a.Start {
		return book.ErrTrackConflict
	}
	if b.End < a.Start || b.End-a.Start > book.MaxTrackDurationMS || b.Status == book.TrackStatusOK && b.Exit == nil && a.Provider == book.TrackNonModelProvider {
		return book.ErrTrackInvalid
	}
	return nil
}

// The allocated slot carries the authenticated launch identity until it is
// consumed. Even with an offline bridge, reject impossible completions and
// changed starts without destroying the original reservation.
func (s *spool) reservation(rec Record) (bool, error) {
	id := rec.ID()
	kind, _, launch, err := s.inspectReserve(id)
	if err != nil || kind == reserveAbsent {
		return false, err
	}
	if kind == reserveFinish {
		if recovered, err := s.recoverReservedFinish(id); err != nil {
			return false, err
		} else if recovered {
			return false, nil
		}
		if err := s.move(reserve, id, quarantine, randomID()); err != nil {
			return false, err
		}
		return false, ErrGap
	}
	if err := matchReservation(launch, rec); err != nil {
		return false, err
	}
	return true, nil
}

// validateDuplicateFinishReserve validates reserve/<id> before an existing
// pending finish duplicate is accepted, so sendID cannot later silently unlink
// a tampered, wrong-ID, wrong-phase or malformed reservation.
func (s *spool) validateDuplicateFinishReserve(id string, rec Record) error {
	kind, _, launch, err := s.inspectReserve(id)
	if err != nil {
		return err
	}
	switch kind {
	case reserveAbsent:
		return nil
	case reserveStart:
		if matchReservation(launch, rec) == nil {
			return nil
		}
	}
	if err := s.move(reserve, id, quarantine, randomID()); err != nil {
		return err
	}
	return ErrGap
}

func (s *spool) allocate(id string, body []byte) error {
	if err := s.atomic(reserve, id, padded(body), false, 0); err != nil {
		return err
	}
	if ok, err := s.reserved(id); err != nil || !ok {
		return ErrSpace
	}
	return nil
}

func (s *spool) enqueue(rec Record) (bool, error) {
	id, phase := rec.ID(), rec.phase
	if _, err := s.recoverReservedFinish(id); err != nil {
		return false, err
	}
	p, _, err := s.load(phase, id)
	if err != nil {
		return false, err
	}
	body := s.reporter.sign(rec)
	if p.Body != nil {
		if !bytes.Equal(body, p.Body) {
			return false, book.ErrTrackConflict
		}
		if phase == finish {
			if err := s.validateDuplicateFinishReserve(id, rec); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	since := s.now().UnixMilli()
	data := s.encode(pending{Body: body, Since: since})
	if len(data) == 0 || len(data) > slotSize {
		return false, ErrSpace
	}
	has, err := s.reservation(rec)
	if err != nil {
		return false, err
	}
	if phase == finish {
		if p, _, err := s.load(finish, id); err != nil {
			return false, err
		} else if p.Body != nil {
			if !bytes.Equal(body, p.Body) {
				return false, book.ErrTrackConflict
			}
			if err := s.validateDuplicateFinishReserve(id, rec); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	if phase == finish && has {
		// The reservation itself is the temporary file. No extra allocation
		// is required even if the disk filled while the child was running.
		f, err := openAt(s.fd(reserve), id, unix.O_WRONLY, 0)
		if err != nil {
			return false, ErrSpool
		}
		st, err := f.Stat()
		if err != nil || !private(st, 0600) || st.Size() != slotSize {
			f.Close()
			return false, ErrSpool
		}
		if err := writeAndSync(f, padded(data), since); err != nil {
			return false, err
		}
		return false, s.move(reserve, id, finish, id)
	}
	need := false
	if phase == start && !has {
		other, _, err := s.load(finish, id)
		if err != nil {
			return false, err
		}
		need = other.Body == nil
	}
	extra := 1
	if need {
		extra++
	}
	if err := s.space(extra); err != nil {
		return false, err
	}
	if need {
		if err := s.allocate(id, body); err != nil {
			return false, err
		}
	}
	if err := s.atomic(phase, id, data, false, since); err != nil {
		if need {
			_ = s.release(id)
		}
		return false, err
	}
	return false, nil
}

func backoff(attempt int) time.Duration {
	d := time.Second << min(attempt, 9)
	return min(300*time.Second, d+jitter.N(time.Second))
}

// One open file description per invocation. Byte-range locks serialize the
// same ID across processes without holding the directory lock during delivery.
func (s *spool) sendID(ctx context.Context, id, wanted string) (Ack, error) {
	h := sha256.Sum256([]byte(id))
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: int64(binary.BigEndian.Uint64(h[:]) >> 1), Len: 1}
	fd := s.locks.Fd()
	if err := unix.FcntlFlock(fd, unix.F_OFD_SETLK, &lock); err != nil {
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
			return Ack{}, ErrPending
		}
		return Ack{}, ErrSpool
	}
	defer func() { lock.Type = unix.F_UNLCK; _ = unix.FcntlFlock(fd, unix.F_OFD_SETLK, &lock) }()
	var result Ack
	started := false
	for _, phase := range []string{start, finish} {
		p, rec, err := s.load(phase, id)
		if err != nil {
			return result, err
		}
		if p.Body == nil {
			continue
		}
		if phase == start {
			has, err := s.reservation(rec)
			if err != nil {
				return result, err
			}
			if !has {
				other, _, err := s.load(finish, id)
				if err != nil {
					return result, err
				}
				if other.Body == nil {
					// A concurrent terminal ack may have retired the slot while
					// a replay was queued. Re-establish the budget before IPC.
					if err := s.space(1); err != nil {
						return result, err
					}
					if err := s.allocate(id, p.Body); err != nil {
						return result, err
					}
				}
			}
		}
		if ctx.Err() != nil || !started && p.Next > s.now().UnixMilli() {
			if p.Blocked {
				return result, ErrTarget
			}
			return result, ErrPending
		}
		if unix.Flock(s.fd(""), unix.LOCK_UN) != nil {
			return result, ErrSpool
		}
		attempt, cancel := context.WithTimeout(ctx, Timeout)
		ack, sendErr := s.deliver(attempt, p.Body, rec)
		cancel()
		if s.lock() != nil {
			return result, ErrSpool
		}
		// Never retire a replacement by name after an IPC round trip.
		current, _, err := s.load(phase, id)
		if err != nil || current.Seal != p.Seal || !bytes.Equal(current.Body, p.Body) {
			return result, ErrSpool
		}
		switch sendErr {
		case nil:
			if err := s.remove(phase, id); err != nil {
				return result, err
			}
			if phase == wanted {
				result = ack
			}
			started = true
			if ack.Status != book.TrackStatusRunning {
				if err := s.release(id); err != nil {
					return result, err
				}
			}
		case ErrRejected, book.ErrTrackConflict, book.ErrTrackInvalid:
			if s.move(phase, id, quarantine, randomID()) != nil || s.release(id) != nil {
				return result, ErrSpool
			}
			return result, sendErr
		default:
			p.Next = s.now().Add(backoff(p.Attempt)).UnixMilli()
			p.Attempt = min(10, p.Attempt+1)
			// Retain ambiguous responses for idempotent recovery, but a repeat
			// inside the retry window must not bypass a failed admission.
			p.Blocked = sendErr != ErrPending && sendErr != book.ErrTrackOrder
			if err := s.atomic(phase, id, s.encode(p), true, p.Since); err != nil {
				return result, err
			}
			return result, sendErr
		}
	}
	return result, nil
}

type Stats struct {
	Pending     int   `json:"pending"`
	OldestAgeMS int64 `json:"oldest_age_ms"`
	Gaps        int   `json:"gaps"`
}

func (s *spool) scan() ([]string, Stats, error) {
	var stats Stats
	var ids []string
	seen := map[string]bool{}
	// Complete interrupted finish moves before inventorying start/finish. Valid
	// start reservations remain; corrupt or foreign files are quarantined.
	reserved, err := s.names(reserve)
	if err != nil {
		return nil, stats, err
	}
	for _, id := range reserved {
		var st unix.Stat_t
		if err := unix.Fstatat(s.fd(reserve), id, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			return nil, stats, ErrSpool
		}
		if !opaqueID.MatchString(id) || reserveSlotSecurity(st) || !reserveSlotAllocated(st) {
			if err := s.move(reserve, id, quarantine, randomID()); err != nil {
				return nil, stats, err
			}
			continue
		}
		raw, err := readPrivate(s.fd(reserve), id, slotSize)
		if err != nil {
			if err := s.move(reserve, id, quarantine, randomID()); err != nil {
				return nil, stats, err
			}
			continue
		}
		if _, _, ok := s.parsePending(raw, id, finish); ok {
			if _, err := s.recoverReservedFinish(id); err != nil {
				return nil, stats, err
			}
			continue
		}
		if launch, err := s.reporter.Verify(bytes.TrimSpace(raw)); err == nil && launch.phase == start && launch.ID() == id {
			continue
		}
		if err := s.move(reserve, id, quarantine, randomID()); err != nil {
			return nil, stats, err
		}
	}
	for _, phase := range []string{start, finish} {
		names, err := s.names(phase)
		if err != nil {
			return nil, stats, err
		}
		for _, id := range names {
			var st unix.Stat_t
			if unix.Fstatat(s.fd(phase), id, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
				return nil, stats, ErrSpool
			}
			if !opaqueID.MatchString(id) || st.Mode != unix.S_IFREG|0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Size < 1 || st.Size > slotSize {
				if err := s.move(phase, id, quarantine, randomID()); err != nil {
					return nil, stats, err
				}
				continue
			}
			if !seen[id] {
				ids = append(ids, id)
				seen[id] = true
			}
			stats.Pending++
			stats.OldestAgeMS = max(stats.OldestAgeMS, s.now().UnixMilli()-time.Unix(st.Mtim.Unix()).UnixMilli())
		}
	}
	gaps, err := s.names(quarantine)
	stats.Gaps = len(gaps)
	slices.Sort(ids)
	return ids, stats, err
}

// Submit reports pending only after durable admission. One invocation never
// sleeps for retries. A user timer calls Flush; a new invocation also services
// due work with whatever remains of its own hook deadline.
func (o *Outbox) Submit(ctx context.Context, phase, project string, raw []byte) (Ack, Stats, error) {
	rec, err := o.reporter.parse(phase, raw)
	if err != nil || project != rec.Project() {
		return Ack{}, Stats{}, book.ErrTrackInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	return o.run(ctx, rec)
}

func (o *Outbox) Flush(ctx context.Context) (Stats, error) {
	// A timer tick must not spend the entire backlog times the IPC timeout
	// waiting for an unavailable bridge. Unattempted files remain due.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, stats, err := o.run(ctx, Record{})
	return stats, err
}

func (o Outbox) run(ctx context.Context, rec Record) (Ack, Stats, error) {
	s := &spool{Outbox: &o}
	defer s.close()
	if err := s.open(); err != nil {
		return Ack{}, Stats{}, err
	}
	var ack Ack
	var outcome error
	if rec.phase != "" {
		dup, err := s.enqueue(rec)
		if err != nil {
			_, stats, _ := s.scan()
			return Ack{}, stats, err
		}
		ack, outcome = s.sendID(ctx, rec.ID(), rec.phase)
		if outcome == ErrSpool || outcome == nil && ack.ID == "" {
			return Ack{}, Stats{}, ErrSpool
		}
		if ack.ID == "" && (outcome == ErrPending || outcome == book.ErrTrackOrder) {
			ack = Ack{rec.ID(), rec.phase, "pending", dup}
		}
	}
	ids, stats, err := s.scan()
	if err != nil {
		return ack, stats, err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if id == rec.ID() {
			continue
		}
		_, err := s.sendID(ctx, id, "")
		if err == ErrSpool {
			return ack, stats, err
		}
		if rec.phase == "" && err != nil && (outcome == nil || outcome == ErrPending) {
			outcome = err
		}
	}
	if len(ids) > 0 {
		_, stats, err = s.scan()
		if err != nil {
			return ack, stats, err
		}
	}
	if rec.phase == "" {
		if stats.Gaps > 0 && (outcome == nil || outcome == ErrPending) {
			outcome = ErrGap
		}
		if stats.Pending > 0 && outcome == nil {
			outcome = ErrPending
		}
	}
	return ack, stats, outcome
}
