package book

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"df3/internal/notify"
	"golang.org/x/sys/unix"
)

var (
	ErrAlreadyMigrated     = errors.New("BOOK_ALREADY_MIGRATED")
	ErrMigrationDiff       = errors.New("BOOK_MIGRATION_DIFF")
	ErrMigrationIncomplete = errors.New("BOOK_MIGRATION_INCOMPLETE")
	ErrMigrationSpace      = errors.New("BOOK_MIGRATION_SPACE")
	ErrMigrationUnsafe     = errors.New("BOOK_MIGRATION_UNSAFE")
)

const migrationPolicy = "dfc-split-v1"

// MigrationStore is the bounded telemetry writer. Its implementation, like
// scheduler and release, imports book, so the CLI supplies the actual adapter.
type MigrationStore interface {
	PutSamples(context.Context, []Sample) error
	AddHeartbeat(context.Context, string, int64) error
	AddLeaseHeartbeat(context.Context, string, int64) error
	AddReconcileTick(context.Context, string, int64, int64) error
	PutQuotaSnapshot(context.Context, string, int64, *int, string) error
	PutSubscription(context.Context, string, int64, *int, string, []byte) error
	Maintain(context.Context) error
	Close() error
}

type MigrationOptions struct {
	Book, Telemetry, BackupDir string
	DryRun, Write              bool
	DecisionSHA256             func(State, Queue) (string, error)
	CheckEquality              func(State, State) error
	OpenStore                  func(path, generation string, asOf time.Time) (MigrationStore, error)
}

// MigrationResult contains counts and commitments only. No fact, lease token,
// consumer cursor, private path or backup manifest belongs on stdout.
type MigrationResult struct {
	OK                   bool           `json:"ok"`
	DryRun               bool           `json:"dry_run"`
	Quiescent            bool           `json:"quiescent"`
	SourceSeq            int            `json:"source_seq"`
	SourceHeadSHA256     string         `json:"source_head_sha256"`
	KeptRows             int            `json:"kept_rows"`
	DroppedTelemetryRows int            `json:"dropped_telemetry_rows"`
	SplitMembers         int            `json:"split_members"`
	Members              map[string]int `json:"members"`
	Eligible             map[string]int `json:"eligible_observations"`
	Proofs               int            `json:"proofs"`
	GreenProofs          int            `json:"green_proofs"`
	NewSeq               int            `json:"new_seq"`
	HeadSHA256           string         `json:"head_sha256"`
	ProjectedBytes       int64          `json:"projected_bytes"`
	Equality             []string       `json:"equality"`
	PolicyVersion        string         `json:"policy_version"`
}

// Keep this list explicit: adding a new fact type must not silently classify it
// as either disposable or safe to migrate. The SQL mark names only the last Put.
var migrationTypes = map[string]string{
	"Projects": "book.Project", "Requests": "book.Request", "Tasks": "book.Task",
	"Words": "book.Word", "Questions": "book.Question", "Decisions": "book.Decision",
	"Runs": "book.Run", "TrackRuns": "book.TrackRun", "Checks": "book.Check",
	"Proofs": "book.Proof", "SpecReviews": "book.SpecReview", "MigrationReceipts": "book.MigrationReceipt",
	"Signals": "book.Signal", "Samples": "book.Sample", "Queues": "book.Queue", "Leases": "book.Lease",
}

// The telemetry namespace is closed. In particular a durable signal with a
// misleading ID must never get diverted to the disposable store.
var migrationSignals = map[string][]string{
	"pulse": {"pulse"}, "subscription": {"subscription"}, "probe": {"probe"}, "probe_change": {"probe_change"},
	"decision_revoked": {SignalDecisionRevoked}, "decision_consumed": {SignalDecisionConsumed},
	"miss": {"miss"}, "repeat": {"repeat"}, "quota": {"quota"}, "rate_limit": {"rate_limit"},
	"enqueue": {"enqueue"}, "pause": {"project_pause", "project_unblock", "pause"},
	"priority": {"priority_override"}, "unblock": {"task_unblock"}, "intake_error": {"intake_error"},
	"worktree_gc": {"worktree_gc"}, "delivery": {"delivery"}, "cursor": {"cursor"}, "forum": {"cursor"},
	"post": {"sent"}, "panel": {"sent"}, "bridge_handoff": {"bridge_handoff"}, "bridge_ack": {"bridge_ack"},
	"bridge:handoff": {"bridge_handoff"}, "bridge:op": {"bridge_op"}, "bridge:ack": {"bridge_ack"},
}

func signalKey(id string, sig Signal) (string, error) {
	prefix, key, ok := strings.Cut(id, ":")
	if prefix == "bridge" {
		var op string
		op, key, ok = strings.Cut(key, ":")
		prefix += ":" + op
	}
	if !ok || key == "" || !slices.Contains(migrationSignals[prefix], sig.Kind) {
		return "", ErrBookReduce
	}
	return key, nil
}

type migrationStream struct {
	opt             MigrationOptions
	result          *MigrationResult
	dirID           fileIdentity
	pin             currentStamp
	source, compact State
	head, decision  string
	// Only these witnessed omissions may explain a different deadline or
	// probe timestamp. All other bindings and signal fields compare exactly.
	renewals, probes map[string]int64
	store            MigrationStore
	now              int64
	samples          []Sample
	// High-water marks replicate the telemetry store's strict monotonicity
	// across transactions in BOTH --dry-run and --write. A duplicate or stale
	// observation is skipped; a conflicting same-millisecond value is rejected.
	samplesHigh map[string]Sample
	pulseHigh   map[string]int64
	leaseHigh   map[string]int64
	tickHigh    map[string]int64
	subHigh     map[string]quotaSeed
	quotaHigh   map[string]quotaSeed
	// Seen retains every eligible (key, at) observation so a same-instant
	// conflict cannot hide behind a later high-water mark.
	subSeen    map[keyAt]quotaSeed
	quotaSeen  map[keyAt]quotaSeed
	sampleSeen map[keyAt][32]byte
}

type keyAt struct {
	key string
	at  int64
}

func (s *migrationStream) checkSource() error {
	if _, err := validateExistingDirPath(filepath.Dir(s.opt.Book), &s.dirID); err != nil {
		return ErrMigrationUnsafe
	}
	if stamp, err := currentFiles(s.opt.Book, s.pin.main.id); err != nil || stamp != s.pin {
		return ErrMigrationDiff
	}
	return nil
}

func (s *migrationStream) eligible(at int64) bool {
	return at > 0 && at <= s.now && at >= s.now-(14*24*time.Hour).Milliseconds()
}

const (
	migrationMaxTimestamp = int64(1) << 62
	migrationMaxTotalMiB  = int64(1) << 40
	migrationMaxRuns      = 64
	migrationMaxRunsJSON  = 16 << 10
)

// These validators mirror internal/telemetry.Store exactly so --dry-run never
// accepts an observation that --write would reject. book cannot import
// telemetry (telemetry imports book), hence the local definitions.
var (
	migrationProjectID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	migrationSeatID    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}(?:/[A-Za-z0-9][A-Za-z0-9._-]{0,63})?$`)
	migrationStatusID  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]{0,63}$`)
	migrationEntityID  = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
)

func validMigrationProject(project string) bool { return migrationProjectID.MatchString(project) }

func validMigrationSeat(seat string) bool {
	return migrationSeatID.MatchString(seat) && !strings.Contains(seat, "..") && !strings.HasSuffix(seat, ".")
}

func validMigrationStatus(status string) bool { return migrationStatusID.MatchString(status) }

func validMigrationLeaseRef(ref string) bool {
	if len(ref) != 64 {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func migrationFinite(v, lo, hi float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= lo && v <= hi
}

func validMigrationSample(v Sample) bool {
	if !migrationEntityID.MatchString(v.Machine) || !migrationEntityID.MatchString(v.Role) {
		return false
	}
	if v.At < 0 || v.At > migrationMaxTimestamp || v.Heartbeat < 0 || v.Heartbeat > migrationMaxTimestamp {
		return false
	}
	if v.Total <= 0 || v.Total > migrationMaxTotalMiB || v.Free < 0 || v.Free > v.Total {
		return false
	}
	if !migrationFinite(v.CPU, 0, 100) || !migrationFinite(v.Disk, 0, 100) || !migrationFinite(v.Other, 0, 100) || v.Other > v.CPU {
		return false
	}
	if !migrationFinite(v.Load, 0, 1e9) || len(v.Runs) > migrationMaxRuns {
		return false
	}
	for id, u := range v.Runs {
		if !migrationEntityID.MatchString(id) || !migrationFinite(u.CPU, 0, 100) || u.MiB < 0 || u.MiB > migrationMaxTotalMiB {
			return false
		}
	}
	if len(v.Runs) != 0 {
		raw, err := json.Marshal(v.Runs)
		if err != nil || len(raw) > migrationMaxRunsJSON {
			return false
		}
	}
	return true
}

func sameMigrationSample(a, b Sample) bool {
	return a.Machine == b.Machine && a.Role == b.Role && a.At == b.At && a.Heartbeat == b.Heartbeat &&
		a.Total == b.Total && a.Free == b.Free && a.Online == b.Online &&
		a.CPU == b.CPU && a.Load == b.Load && a.Disk == b.Disk && a.Other == b.Other &&
		maps.EqualFunc(a.Runs, b.Runs, func(x, y Usage) bool { return x == y })
}

func (s *migrationStream) flushSamples(ctx context.Context) error {
	if len(s.samples) == 0 || s.store == nil {
		return nil
	}
	if err := s.store.PutSamples(ctx, s.samples); err != nil {
		return err
	}
	s.samples = s.samples[:0]
	// Never accumulate fourteen days of raw rows ahead of downsampling.
	if s.result.Eligible["samples"]%1024 == 0 {
		return s.store.Maintain(ctx)
	}
	return nil
}

func migrationSampleDigest(v Sample) ([32]byte, bool) {
	c := cloneSample(v)
	c.ID = ""
	if len(c.Runs) == 0 {
		c.Runs = nil
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return [32]byte{}, false
	}
	return sha256.Sum256(raw), true
}

func (s *migrationStream) sample(ctx context.Context, v Sample) error {
	if !validMigrationSample(v) {
		return ErrBookReduce
	}
	sum, ok := migrationSampleDigest(v)
	if !ok {
		return ErrBookReduce
	}
	at := keyAt{v.Machine, v.At}
	if prev, ok := s.sampleSeen[at]; ok {
		if prev != sum {
			return ErrBookReduce
		}
		return nil
	}
	s.sampleSeen[at] = sum
	if prev, ok := s.samplesHigh[v.Machine]; ok && v.At <= prev.At {
		return nil
	}
	s.samplesHigh[v.Machine] = cloneSample(v)
	s.result.Eligible["samples"]++
	if s.store != nil {
		s.samples = append(s.samples, v)
		if len(s.samples) >= 32 {
			return s.flushSamples(ctx)
		}
	}
	return nil
}

type quotaSeed struct {
	at     int64
	value  int
	status string
}

func (s *migrationStream) signal(ctx context.Context, id string, v Signal, quota map[string]quotaSeed) (bool, error) {
	key, err := signalKey(id, v)
	if err != nil {
		return false, err
	}
	old, exists := s.source.Signals[id]
	switch v.Kind {
	case "pulse":
		if v.At <= 0 || v.Ref != "" {
			return false, ErrBookReduce
		}
		if s.eligible(v.At) {
			if !validMigrationProject(key) {
				return false, ErrBookReduce
			}
			if prev, ok := s.pulseHigh[key]; !ok || v.At > prev {
				s.pulseHigh[key] = v.At
				s.result.Eligible["heartbeats"]++
				if s.store != nil {
					err = s.store.AddHeartbeat(ctx, key, v.At)
				}
			}
		}
		return true, err
	case "quota", "subscription":
		pct, parseErr := strconv.Atoi(v.Ref)
		if parseErr != nil || pct < 0 || pct > 100 || v.At <= 0 {
			return false, ErrBookReduce
		}
		// A provider observation supersedes a cached queue percentage at
		// the same instant. Direct rate-limit evidence stays in the Book.
		if prev, ok := quota[key]; ok && prev.at != v.At {
			return false, ErrBookReduce // distinct observations cannot overwrite one another
		}
		quota[key] = quotaSeed{v.At, pct, "unverified"}
		if v.Kind == "subscription" {
			if s.eligible(v.At) {
				if !validMigrationSeat(key) {
					return false, ErrBookReduce
				}
				seed := quotaSeed{v.At, pct, "unverified"}
				at := keyAt{key, v.At}
				if prev, ok := s.subSeen[at]; ok {
					if prev.value == seed.value && prev.status == seed.status {
						return true, nil
					}
					return false, ErrBookReduce
				}
				s.subSeen[at] = seed
				if prev, ok := s.subHigh[key]; ok && v.At <= prev.at {
					return true, nil
				}
				s.subHigh[key] = seed
				s.result.Eligible["subscriptions"]++
				if s.store != nil {
					// The Store requires 32 bytes. Neither this sentinel nor the
					// status can pass VerifiedSubscriptions, even with a host key.
					err = s.store.PutSubscription(ctx, key, v.At, &pct, "unverified", make([]byte, sha256.Size))
				}
			}
			return true, err
		}
	case "probe":
		if v.Ref == "" {
			return false, ErrBookReduce
		}
		if exists && old.Kind == v.Kind && old.ID == v.ID && old.Ref == v.Ref {
			if _, ok := s.probes[id]; !ok {
				s.probes[id] = old.At
			}
			return true, nil
		}
		delete(s.probes, id)
	case "cursor", "delivery", "repeat":
		// At can itself be an authoritative cursor. Never compare Ref only.
		return exists && old == v, nil
	}
	return false, nil
}

func (s *migrationStream) lease(ctx context.Context, m Mark, id string, v Lease, ticks map[string]int64) (bool, error) {
	old, exists := s.source.Leases[id]
	if m.Kind == "reconcile" && v.Project != "" {
		live := ticks[v.Project]
		if v.Token != "" {
			live++
		}
		ticks[v.Project] = live
	}
	// A shorter deadline, expiry, release, grant or changed run binding is
	// never a renewal. Compare the whole binding, including Run AND Runs.
	if exists && (m.Kind == "heartbeat" || m.Kind == "reconcile") && v.Token != "" && old.Until > 0 && v.Until >= old.Until && v.Until > m.At {
		deadline := old.Until
		old.Until = v.Until
		if reflect.DeepEqual(old, v) {
			if _, ok := s.renewals[id]; !ok {
				s.renewals[id] = deadline
			}
			if s.eligible(m.At) {
				ref := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q:%q", id, v.Token)))
				if !validMigrationLeaseRef(ref) {
					return false, ErrBookReduce
				}
				if prev, ok := s.leaseHigh[ref]; !ok || m.At > prev {
					s.leaseHigh[ref] = m.At
					s.result.Eligible["lease_heartbeats"]++
					if s.store != nil {
						return true, s.store.AddLeaseHeartbeat(ctx, ref, m.At)
					}
				}
			}
			return true, nil
		}
	}
	delete(s.renewals, id)
	return false, nil
}

func (s *migrationStream) queue(patch State, q *Queue, quota map[string]quotaSeed) (bool, error) {
	// Reconstruct the allocator's post-transaction inputs BEFORE trim. A
	// missing legacy key is never compared as an empty string to another.
	after := s.source
	if len(patch.Projects) != 0 {
		after.Projects = maps.Clone(after.Projects)
		mergeFacts(&after.Projects, patch.Projects, nil)
	}
	if len(patch.Leases) != 0 {
		after.Leases = maps.Clone(after.Leases)
		mergeFacts(&after.Leases, patch.Leases, nil)
	}
	key, err := s.opt.DecisionSHA256(after, *q)
	if err != nil || !validBookHash(key) || q.DecisionSHA256 != "" && q.DecisionSHA256 != key {
		return false, ErrBookReduce
	}
	q.DecisionSHA256 = key
	for seat, pct := range q.Quota {
		if pct < 0 || pct > 100 || q.At <= 0 {
			return false, ErrBookReduce
		}
		v := quotaSeed{q.At, pct, "unverified"}
		if prev, ok := quota[seat]; ok && prev != v {
			return false, ErrBookReduce
		}
		quota[seat] = v
	}
	if len(patch.Queues) != 1 {
		// No ordering between simultaneous decisions can be inferred.
		s.decision = ""
		return false, nil
	}
	prev := s.decision
	s.decision = key
	if q.Chosen != "" || q.Expected != q.Chosen || len(patch.Leases) != 0 {
		return false, nil
	}
	if len(s.source.Queues) == 0 && len(q.Rows) == 0 && !q.Killed {
		for _, l := range after.Leases {
			if l.Token != "" {
				return false, nil
			}
		}
		return true, nil
	}
	return key == prev, nil
}

// split returns nil payload only for a wholly disposable transaction. Retained
// members are never serialized through omitempty: legacy explicit [] vs null,
// integer precision and the original fields of immutable facts must survive.
func (s *migrationStream) split(ctx context.Context, m Mark, typ string, p []byte, raw factMaps, patch State) (Mark, string, []byte, error) {
	var removed, kept int
	var nextType, nextID string
	var found, retained bool
	type edit struct {
		field, id string
		value     jsontext.Value // nil deletes this one member
	}
	var edits []edit
	quota := map[string]quotaSeed{}
	ticks := map[string]int64{}
	for _, field := range slices.Sorted(maps.Keys(raw)) {
		name := field
		if migrationTypes[name] == "" {
			// decodePatch permits legacy case aliases, but never two aliases
			// in one object. Keep the source spelling for historical replay.
			for canonical := range migrationTypes {
				if strings.EqualFold(field, canonical) {
					name = canonical
					break
				}
			}
		}
		entity := migrationTypes[name]
		if entity == "" || len(raw[field]) == 0 {
			return m, typ, nil, ErrBookReduce
		}
		ids := slices.Sorted(maps.Keys(raw[field]))
		if name == "Samples" {
			slices.SortStableFunc(ids, func(a, b string) int { return cmp.Compare(patch.Samples[a].At, patch.Samples[b].At) })
		}
		for _, id := range ids {
			if id == "" {
				return m, typ, nil, ErrBookReduce
			}
			class := name
			var drop bool
			var err error
			var updated []byte
			switch name {
			case "Samples":
				v := patch.Samples[id]
				if v.Machine == "" || v.At <= 0 {
					return m, typ, nil, ErrBookReduce
				}
				if s.eligible(v.At) {
					err = s.sample(ctx, v)
				}
				drop = true
			case "Signals":
				v := patch.Signals[id]
				class += "." + v.Kind
				drop, err = s.signal(ctx, id, v, quota)
			case "Leases":
				drop, err = s.lease(ctx, m, id, patch.Leases[id], ticks)
			case "Queues":
				q := patch.Queues[id]
				drop, err = s.queue(patch, &q, quota)
				if !drop && err == nil && patch.Queues[id].DecisionSHA256 == "" {
					updated, err = json.Marshal(q)
				}
			case "Projects":
				old, exists := s.source.Projects[id]
				drop = exists && old == patch.Projects[id]
			}
			if err != nil {
				return m, typ, nil, err
			}
			if typ == entity && m.ID == id {
				found, retained = true, !drop
			}
			if drop || updated != nil {
				edits = append(edits, edit{field, id, updated})
			}
			if drop {
				removed++
				class = "omit." + class
			} else {
				if kept == 0 {
					nextType, nextID = entity, id
				}
				kept++
				class = "keep." + class
			}
			s.result.Members[class]++
		}
	}
	if !found {
		return m, typ, nil, ErrBookReduce
	}
	for _, project := range slices.Sorted(maps.Keys(ticks)) {
		if !s.eligible(m.At) {
			continue
		}
		if !validMigrationProject(project) || ticks[project] < 0 || ticks[project] > migrationMaxTimestamp {
			return m, typ, nil, ErrBookReduce
		}
		if prev, ok := s.tickHigh[project]; ok && m.At <= prev {
			continue
		}
		s.tickHigh[project] = m.At
		s.result.Eligible["reconcile_ticks"]++
		if s.store != nil {
			if err := s.store.AddReconcileTick(ctx, project, m.At, ticks[project]); err != nil {
				return m, typ, nil, err
			}
		}
	}
	for _, seat := range slices.Sorted(maps.Keys(quota)) {
		v := quota[seat]
		if !s.eligible(v.at) {
			continue
		}
		if !validMigrationSeat(seat) || v.value < 0 || v.value > 100 || !validMigrationStatus(v.status) {
			return m, typ, nil, ErrBookReduce
		}
		at := keyAt{seat, v.at}
		if prev, ok := s.quotaSeen[at]; ok {
			if prev.value == v.value && prev.status == v.status {
				continue
			}
			return m, typ, nil, ErrBookReduce
		}
		s.quotaSeen[at] = v
		if prev, ok := s.quotaHigh[seat]; ok && v.at <= prev.at {
			continue
		}
		s.quotaHigh[seat] = v
		s.result.Eligible["quota_snapshots"]++
		if s.store != nil {
			if err := s.store.PutQuotaSnapshot(ctx, seat, v.at, &v.value, v.status); err != nil {
				return m, typ, nil, err
			}
		}
	}
	if kept == 0 {
		s.result.DroppedTelemetryRows++
		return m, typ, nil, nil
	}
	s.result.KeptRows++
	s.result.SplitMembers += removed
	if !retained {
		typ, m.ID = nextType, nextID
	}
	if len(edits) != 0 {
		// The overwhelmingly common all-churn case never needs a second
		// copy of the payload. Only mixed or re-keyed rows reach this point.
		var out map[string]map[string]jsontext.Value
		if jsonv2.Unmarshal(p, &out) != nil {
			return m, typ, nil, ErrBookReduce
		}
		for _, e := range edits {
			if e.value != nil {
				out[e.field][e.id] = e.value
			} else {
				delete(out[e.field], e.id)
				if len(out[e.field]) == 0 {
					delete(out, e.field)
				}
			}
		}
		canonical, err := jsonv2.Marshal(out)
		v := jsontext.Value(canonical)
		if err != nil || v.Format(jsontext.ReorderRawObjects(true)) != nil {
			return m, typ, nil, ErrBookReduce
		}
		p = v
	}
	return m, typ, p, nil
}

// Compare the entire State, subtracting only the documented differences. The
// allowlist for timestamps is the witnessed set, not every lease or signal.
func (s *migrationStream) equal(before, after State) bool {
	before.Seq, before.Last, before.transient = after.Seq, after.Last, after.transient
	before.History, before.Samples, before.Queues = after.History, nil, after.Queues
	before.MigrationReceipts = after.MigrationReceipts
	before.Signals = maps.Clone(before.Signals)
	for id, v := range before.Signals {
		if v.Kind == "pulse" || v.Kind == "subscription" {
			delete(before.Signals, id)
		} else if at, ok := s.probes[id]; ok {
			v.At = at
			before.Signals[id] = v
		}
	}
	if len(before.Signals) == 0 {
		before.Signals = nil
	}
	if len(s.renewals) > 0 {
		before.Leases = maps.Clone(before.Leases)
		for id, until := range s.renewals {
			v := before.Leases[id]
			v.Until = until
			before.Leases[id] = v
		}
	}
	return reflect.DeepEqual(before, after)
}

func (s *migrationStream) appendEvent(tx *sql.Tx, m Mark, typ string, payload []byte) error {
	seq := s.compact.Seq + 1
	if err := reduceEvent(&s.compact, seq, m, typ, payload, reduceReplay); err != nil {
		return ErrMigrationDiff
	}
	head := digest(seq, m, typ, s.head, payload)
	if err := execOne(tx, `INSERT INTO book_events VALUES(?,?,?,?,?,?,?,?)`, seq, m.At, typ, m.ID, m.Kind, payload, s.head, head); err != nil {
		return err
	}
	s.head = head
	return nil
}

// A retained transaction stays atomic: ordinal i maps to ordinal i. Omitted
// rows map to the preceding boundary and cannot have notification identities.
type cursorMapping struct {
	OldSeq   int            `json:"old_seq"`
	NewSeq   int            `json:"new_seq"`
	Retained bool           `json:"retained"`
	AtMs     int64          `json:"at_ms"`
	Events   []notify.Event `json:"events,omitempty"`
}

func (s *migrationStream) stream(ctx context.Context, src *sql.Tx, dst *sql.Tx, original VerifyResult, backup string, cursors *json.Encoder) error {
	rows, err := eventRows(ctx, src)
	if err != nil {
		return err
	}
	defer rows.Close()
	var chain eventChain
	for rows.Next() {
		seq := s.source.Seq + 1
		var rowSeq int
		var m Mark
		var typ, prev, hash string
		var p sql.RawBytes
		if err := rows.Scan(&rowSeq, &m.At, &typ, &m.ID, &m.Kind, &p, &prev, &hash); err != nil ||
			rowSeq != seq || m.At <= chain.last || prev != chain.head || digest(seq, m, typ, prev, p) != hash {
			return ErrBookChain
		}
		chain.last, chain.head = m.At, hash
		raw, patch, err := decodePatch(p)
		if err != nil {
			return ErrBookReduce
		}
		mark, entity, payload, err := s.split(ctx, m, typ, p, raw, patch)
		if err != nil {
			return fmt.Errorf("classify seq %d: %w", seq, err)
		}
		existed, status := map[string]bool{}, map[string]string{}
		for id := range patch.Tasks {
			v, ok := s.source.Tasks[id]
			existed[id], status[id] = ok, v.Status
		}
		if err := reduceDecoded(&s.source, seq, m, typ, raw, patch, reduceReplay); err != nil {
			return ErrBookReduce
		}
		if payload != nil {
			if err := s.appendEvent(dst, mark, entity, payload); err != nil {
				return err
			}
			if !s.equal(s.source, s.compact) {
				return ErrMigrationDiff
			}
		}
		if cursors != nil {
			row := cursorMapping{OldSeq: seq, NewSeq: s.compact.Seq, Retained: payload != nil, AtMs: m.At}
			if len(patch.Tasks)+len(patch.Questions)+len(patch.SpecReviews) != 0 {
				row.Events = notify.ProjectTx(buildTxInput(int64(seq), m.At, existed, status, s.source, patch), Sensitive)
				if !row.Retained && len(row.Events) != 0 {
					return ErrMigrationDiff
				}
			}
			if err := cursors.Encode(row); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := s.flushSamples(ctx); err != nil {
		return err
	}
	r := s.result
	if chain.head != original.HeadSHA256 || !reflect.DeepEqual(s.source, original.State) || r.KeptRows+r.DroppedTelemetryRows != original.Seq || !s.equal(original.State, s.compact) {
		return ErrMigrationDiff
	}
	receipt := MigrationReceipt{ID: chain.head, SourceHeadSHA256: chain.head, SourceSeq: original.Seq, KeptRows: r.KeptRows,
		DroppedTelemetryRows: r.DroppedTelemetryRows, SplitMembers: r.SplitMembers, BackupSHA256: backup, PolicyVersion: migrationPolicy, AtMs: s.source.Last + 1}
	payload, err := marshalPatch(State{MigrationReceipts: map[string]MigrationReceipt{receipt.ID: receipt}})
	if err != nil {
		return err
	}
	if err := s.appendEvent(dst, Mark{receipt.AtMs, "migration_receipt", receipt.ID}, "book.MigrationReceipt", payload); err != nil {
		return err
	}
	r.NewSeq, r.HeadSHA256 = s.compact.Seq, s.head
	_, err = advanceProjection(dst, projectionHead{}, s.compact, s.head)
	return err
}

// Ordinary readers acquire their own flock and must refuse our journal. Only
// the maintenance owner may run the same verification on a pinned connection
// without reacquiring the directory lock. Never use immutable over a WAL.
func offlineDB(ctx context.Context, path string, write bool, fn func(*sql.Conn, bool) error) (err error) {
	id, err := validateExistingFilePath(path, nil)
	if err != nil {
		return ErrMigrationUnsafe
	}
	sealed, err := closedBook(path)
	if err != nil {
		return ErrMigrationUnsafe
	}
	query := "mode=ro&vfs=unix"
	if write {
		query = "mode=rw&vfs=unix"
	} else if sealed {
		query += "&immutable=1"
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: query}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	check := func(raw any) error {
		dc, ok := raw.(driver.Conn)
		if !ok {
			return ErrMigrationUnsafe
		}
		if _, err := validateExistingFilePath(path, &id); err != nil {
			return ErrMigrationUnsafe
		}
		if write {
			return verifySQLiteConnIdentity(dc, id, -1)
		}
		if _, _, err := verifyEventsConn(dc, id); err != nil {
			return err
		}
		return checkWALHeader(dc)
	}
	if err := conn.Raw(check); err != nil {
		return err
	}
	pragmas := `PRAGMA query_only=ON; PRAGMA temp_store=MEMORY`
	if write {
		pragmas = `PRAGMA busy_timeout=0; PRAGMA synchronous=FULL`
	}
	if _, err := conn.ExecContext(ctx, pragmas); err != nil {
		return err
	}
	if err := fn(conn, sealed); err != nil {
		return err
	}
	return conn.Raw(check)
}

func offlineSnapshot(ctx context.Context, path string, fn func(*sql.Tx, bool) error) error {
	return offlineDB(ctx, path, false, func(c *sql.Conn, sealed bool) error {
		tx, err := c.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := fn(tx, sealed); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func offlineVerify(ctx context.Context, path string) (VerifyResult, error) {
	var result VerifyResult
	err := offlineSnapshot(ctx, path, func(tx *sql.Tx, sealed bool) error {
		var format int
		if err := tx.QueryRowContext(ctx, `PRAGMA main.user_version`).Scan(&format); err != nil || format != 0 && format != projectionFormat {
			return ErrBookSchema
		}
		var err error
		result, err = verifySnapshot(ctx, tx, sealed, format, nil)
		return err
	})
	return result, err
}

func verifyTelemetry(ctx context.Context, path, generation string, eligible map[string]int) error {
	return offlineSnapshot(ctx, path, func(tx *sql.Tx, sealed bool) error {
		if !sealed || verifyIntegrity(ctx, tx) != nil {
			return ErrMigrationDiff
		}
		var version, tables int
		if err := tx.QueryRowContext(ctx, `SELECT user_version,(SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN
			('samples','heartbeats','lease_heartbeats','reconcile_ticks','subscriptions','quota_snapshots','telemetry_meta')) FROM pragma_user_version`).Scan(&version, &tables); err != nil || version != 1 || tables != 7 {
			return ErrMigrationDiff
		}
		var got string
		var lost, count int64
		if err := tx.QueryRowContext(ctx, `SELECT generation,lost,(SELECT count(*) FROM telemetry_meta) FROM telemetry_meta WHERE singleton=1`).Scan(&got, &lost, &count); err != nil || got != generation || count != 1 {
			return ErrMigrationDiff
		}
		if generation != "" {
			var invalid, subscriptions, quotas int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE status!='unverified' OR mac!=zeroblob(32)),count(*),
				(SELECT count(*) FROM quota_snapshots) FROM subscriptions`).Scan(&invalid, &subscriptions, &quotas); err != nil || invalid != 0 || lost != 0 ||
				(subscriptions == 0) != (eligible["subscriptions"] == 0) || (quotas == 0) != (eligible["quota_snapshots"] == 0) {
				return ErrMigrationDiff
			}
			// Compaction coalesces counters but must conserve observations.
			for _, table := range []string{"samples", "heartbeats", "lease_heartbeats", "reconcile_ticks"} {
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(n),0) FROM `+table).Scan(&n); err != nil || n != eligible[table] {
					return ErrMigrationDiff
				}
			}
		}
		return nil
	})
}

type checkpointConn interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func truncateWAL(ctx context.Context, db checkpointConn) error {
	var busy, frames, copied int
	if err := db.QueryRowContext(ctx, `PRAGMA main.wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &copied); err != nil || busy != 0 || frames != 0 || copied != 0 {
		return ErrBookBusy
	}
	return nil
}

// Check also for SQLite clients which do not use the Book directory flock.
// Do this before opening another descriptor (POSIX lock fallback).
func checkIdle(path string) error {
	ids := map[string]bool{}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		var st unix.Stat_t
		err := unix.Lstat(path+suffix, &st)
		if suffix != "" && errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil || st.Mode != unix.S_IFREG|0600 || st.Nlink != 1 {
			return ErrMigrationUnsafe
		}
		ids[fileIdentityLockKey(fileIdentity{uint64(st.Dev), st.Ino})] = true
	}
	// A local idle connection may currently hold no record lock. Inspect
	// existing descriptors without opening/closing the file being tested.
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return ErrBookBusy
	}
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		var st unix.Stat_t
		if err != nil {
			return ErrBookBusy
		}
		if err := unix.Fstat(fd, &st); errors.Is(err, unix.EBADF) {
			continue
		} else if err != nil || ids[fileIdentityLockKey(fileIdentity{uint64(st.Dev), st.Ino})] {
			return ErrBookBusy
		}
	}
	locks, err := readProcLocks()
	if err != nil {
		return ErrBookBusy
	}
	for line := range strings.SplitSeq(string(locks), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 6 && ids[fields[5]] {
			return ErrBookBusy
		}
	}
	return nil
}

func checkpoint(ctx context.Context, path string) error {
	if err := checkIdle(path); err != nil {
		return err
	}
	if err := offlineDB(ctx, path, true, func(c *sql.Conn, _ bool) error { return truncateWAL(ctx, c) }); err != nil {
		return err
	}
	if sealed, err := closedBook(path); err != nil || !sealed {
		return ErrBookBusy
	}
	return syncDir(filepath.Dir(path))
}

func (s *migrationStream) gate(before, after VerifyResult) error {
	if after.Format != projectionFormat || after.Seq != s.result.KeptRows+1 || after.HeadSHA256 != s.head ||
		!reflect.DeepEqual(after.State, s.compact) || !s.equal(before.State, after.State) || s.opt.CheckEquality(before.State, after.State) != nil {
		return ErrMigrationDiff
	}
	s.result.GreenProofs = before.Proofs
	return nil
}

// A dry run builds and verifies the exact projection in SQLite memory, not a
// heuristic based on the last entity type or a byte-reduction target.
func (s *migrationStream) build(ctx context.Context, original VerifyResult, src, backup, stage, telemetry string, cursors *json.Encoder) (err error) {
	var db *sql.DB
	if s.opt.DryRun {
		db, err = sql.Open("sqlite", ":memory:")
		if err != nil {
			return err
		}
		db.SetMaxOpenConns(1)
		defer db.Close()
	} else {
		b, err := Open(stage)
		if err != nil {
			return err
		}
		defer b.Close()
		db = b.db
		s.store, err = s.opt.OpenStore(telemetry, original.HeadSHA256, time.UnixMilli(s.now))
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, s.store.Close()) }()
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.opt.DryRun {
		if err := createBookSchema(tx); err != nil {
			return err
		}
	}
	if err := offlineSnapshot(ctx, src, func(input *sql.Tx, sealed bool) error {
		if !sealed {
			return ErrBookBusy
		}
		return s.stream(ctx, input, tx, original, backup, cursors)
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, `SELECT page_count*page_size FROM pragma_page_count,pragma_page_size`).Scan(&s.result.ProjectedBytes); err != nil {
		return err
	}
	if !s.opt.DryRun {
		if err := s.store.Maintain(ctx); err != nil {
			return err
		}
		return truncateWAL(ctx, db)
	}
	read, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer read.Rollback()
	verified, err := verifySnapshot(ctx, read, true, projectionFormat, nil)
	if err != nil {
		return errors.Join(ErrMigrationDiff, err)
	}
	return s.gate(original, verified)
}

func syncDir(dir string) error {
	f, err := openDirNoFollow(dir, false)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// An exclusive temporary file is never reused after a failed attempt. Both
// the bytes and the directory entry are stable before advancing the journal.
func publishPrivate(path string, replace bool, write func(*os.File) error) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".migration-*")
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			_ = os.Remove(f.Name())
		}
	}()
	if err = f.Chmod(0600); err == nil {
		err = write(f)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	flags := uint(unix.RENAME_NOREPLACE)
	if replace {
		flags = 0
	}
	if err := unix.Renameat2(unix.AT_FDCWD, f.Name(), unix.AT_FDCWD, path, flags); err != nil {
		return err
	}
	published = true
	return syncDir(dir)
}

func publishJSON(path string, value any, replace bool) error {
	return publishPrivate(path, replace, func(f *os.File) error { return json.NewEncoder(f).Encode(value) })
}

func closedHash(path string, dst io.Writer) (string, error) {
	if sealed, err := closedBook(path); err != nil || !sealed {
		return "", ErrBookBusy
	}
	id, err := validateExistingFilePath(path, nil)
	if err != nil {
		return "", ErrMigrationUnsafe
	}
	before, err := currentFiles(path, id)
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil || (fileIdentity{uint64(st.Dev), st.Ino}) != id {
		return "", ErrMigrationUnsafe
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(h, dst), f)
	if err != nil {
		return "", err
	}
	if after, err := currentFiles(path, id); err != nil || after != before || n != before.main.size {
		return "", ErrMigrationDiff
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func sameSource(a, b VerifyResult) bool {
	return a.Format == b.Format && a.Seq == b.Seq && a.HeadSHA256 == b.HeadSHA256 && a.StateSHA256 == b.StateSHA256
}

// Verify the fsynced temporary image before publication. A trial restore goes
// through this very same path on the target filesystem, from the saved bytes.
func copyVerified(ctx context.Context, from, to string, original VerifyResult) (string, error) {
	var hash string
	err := publishPrivate(to, false, func(tmp *os.File) error {
		var err error
		hash, err = closedHash(from, tmp)
		if err != nil {
			return err
		}
		if err := tmp.Sync(); err != nil {
			return err
		}
		var check VerifyResult
		if original.Format == 0 {
			check, err = VerifyLegacyContext(ctx, tmp.Name())
		} else {
			check, err = VerifyContext(ctx, tmp.Name())
		}
		if err != nil || !sameSource(original, check) {
			return errors.Join(ErrMigrationDiff, err)
		}
		if saved, err := closedHash(tmp.Name(), io.Discard); err != nil || saved != hash {
			return ErrMigrationDiff
		}
		return nil
	})
	return hash, err
}

// The active journal's mere existence blocks every ordinary Book open. The
// phase describes the last durable step, not necessarily the last rename: a
// crash may intervene between rename and journal publication. Recovery uses
// both file commitments, never a step counter alone, to determine direction.
type migrationJournal struct {
	Phase        string      `json:"phase"`
	Step         int         `json:"step"`
	Run          string      `json:"run"`
	Book         string      `json:"book"`
	Telemetry    string      `json:"telemetry"`
	BackupDir    string      `json:"backup_dir"`
	Source       HeadReceipt `json:"source"`
	BackupSHA256 string      `json:"backup_sha256"`
	OldTelemetry string      `json:"old_telemetry_sha256"`
	NewBook      string      `json:"new_book_sha256"`
	NewTelemetry string      `json:"new_telemetry_sha256"`
}

func (j migrationJournal) active() string { return j.Book + migrationJournalSuffix }
func (j migrationJournal) work(path string) string {
	return filepath.Join(filepath.Dir(path), ".dfc-migrate-"+j.Run)
}
func (j migrationJournal) pair() [2]generationFile {
	return [2]generationFile{
		{j.Book, filepath.Join(j.work(j.Book), "book.db"), j.BackupSHA256, j.NewBook},
		{j.Telemetry, filepath.Join(j.work(j.Telemetry), "telemetry.db"), j.OldTelemetry, j.NewTelemetry},
	}
}
func (j *migrationJournal) save(phase string, step int) error {
	initial := j.Phase == ""
	j.Phase, j.Step = phase, step
	return publishJSON(j.active(), j, !initial)
}

func renameSync(from, to string, exchange bool) error {
	flags := uint(unix.RENAME_NOREPLACE)
	if exchange {
		flags = unix.RENAME_EXCHANGE
	}
	if err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, flags); err != nil {
		return err
	}
	return errors.Join(syncDir(filepath.Dir(from)), syncDir(filepath.Dir(to)))
}

type generationFile struct {
	live, stage, old, next string
}

func optionalHash(path string) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if sealed, err := closedBook(path); err != nil || !sealed {
			return "", ErrBookBusy
		}
		return "", nil
	}
	if err := checkIdle(path); err != nil {
		return "", err
	}
	return closedHash(path, io.Discard)
}

func (f generationFile) installed() (bool, error) {
	if _, err := validateExistingDirPath(filepath.Dir(f.stage), nil); err != nil {
		return false, ErrMigrationUnsafe
	}
	live, err := optionalHash(f.live)
	if err != nil {
		return false, err
	}
	stage, err := optionalHash(f.stage)
	if err != nil {
		return false, err
	}
	switch {
	case live == f.old && stage == f.next:
		return false, nil
	case live == f.next && stage == f.old:
		return true, nil
	default:
		return false, ErrMigrationDiff // never roll a newly admitted tail back
	}
}

func (f generationFile) swap(rollback bool) error {
	installed, err := f.installed()
	if err != nil || installed != rollback {
		return err
	}
	if rollback {
		return renameSync(f.live, f.stage, f.old != "")
	}
	return renameSync(f.stage, f.live, f.old != "")
}

func (j migrationJournal) rollback(ctx context.Context, archived bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pair := j.pair()
	if j.NewBook != "" && j.NewTelemetry != "" {
		// Check BOTH sides before the first mutation, including after enable.
		for _, f := range pair {
			// A closed read-only WAL client can leave an empty WAL/index
			// pair. Never checkpoint over an unexamined post-cutover tail.
			if st, err := os.Lstat(f.live + "-wal"); err == nil && st.Size() == 0 {
				if err := checkpoint(ctx, f.live); err != nil {
					return err
				}
			}
			if _, err := f.installed(); err != nil {
				return err
			}
		}
		if archived {
			if err := renameSync(j.active()+".enabled", j.active(), false); err != nil {
				return err
			}
		}
		for i := len(pair) - 1; i >= 0; i-- {
			if err := pair[i].swap(true); err != nil {
				return err
			}
			if err := j.save("rolling_back", i); err != nil {
				return err
			}
		}
	}
	if j.BackupSHA256 != "" {
		if h, err := optionalHash(j.Book); err != nil || h != j.BackupSHA256 {
			return ErrMigrationDiff
		}
	}
	original, err := offlineVerify(ctx, j.Book)
	if err != nil || original.Format != j.Source.Format || original.Seq != j.Source.Seq || original.HeadSHA256 != j.Source.HeadSHA256 || original.StateSHA256 != j.Source.StateSHA256 {
		return errors.Join(ErrMigrationDiff, err)
	}
	if h, err := optionalHash(j.Telemetry); err != nil || h != j.OldTelemetry {
		return ErrMigrationDiff
	}
	if err := j.save("rolled_back", 0); err != nil {
		return err
	}
	return renameSync(j.active(), j.active()+".rolled_back."+j.Run, false)
}

func reservedPath(db, path string) bool {
	if strings.HasPrefix(path, db+migrationJournalSuffix) {
		return true
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if db+suffix == path || strings.HasPrefix(path, db+suffix+"/") {
			return true
		}
	}
	return false
}

func validTarget(book, telemetry string) bool {
	return filepath.IsAbs(telemetry) && filepath.Clean(telemetry) == telemetry && !reservedPath(book, telemetry) && !reservedPath(telemetry, book)
}

func lockTarget(book, telemetry string, create bool) (io.Closer, error) {
	if !validTarget(book, telemetry) {
		return nil, ErrMigrationUnsafe
	}
	if filepath.Dir(book) == filepath.Dir(telemetry) {
		return nil, nil
	}
	guard, err := lockBookDir(telemetry, create, unix.LOCK_EX)
	if !create && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return guard, nil
}

var migrationRunID = regexp.MustCompile(`^[A-Z2-7]{26,64}$`)

func (j migrationJournal) valid(abs string, archived bool) bool {
	if j.Book != abs || !migrationRunID.MatchString(j.Run) || !validTarget(abs, j.Telemetry) ||
		j.Source.Version != headReceiptVersion || j.Source.Format != 0 && j.Source.Format != projectionFormat ||
		j.Source.Seq <= 0 || !validBookHash(j.Source.HeadSHA256) || !validBookHash(j.Source.StateSHA256) ||
		j.OldTelemetry != "" && !validBookHash(j.OldTelemetry) || archived && j.Phase != "enabled" {
		return false
	}
	backedUp := validBookHash(j.BackupSHA256)
	staged := backedUp && validBookHash(j.NewBook) && validBookHash(j.NewTelemetry)
	switch j.Phase {
	case "prepared":
		return j.Step == 0 && j.BackupSHA256 == "" && j.NewBook == "" && j.NewTelemetry == ""
	case "backed_up":
		return j.Step == 0 && backedUp && j.NewBook == "" && j.NewTelemetry == ""
	case "staged", "rolling_back":
		return staged && (j.Step == 0 || j.Step == 1)
	case "swapped", "verified", "enabled":
		return staged && j.Step == 2
	case "rolled_back":
		return j.Step == 0 && (staged || j.NewBook == "" && j.NewTelemetry == "")
	}
	return false
}

// RollbackMigration is explicit recovery, never an automatic retry on startup.
// Only a byte-identical, closed pair qualifies. Later writes require forward
// repair. The new generation is retained in the same private staging paths.
func RollbackMigration(ctx context.Context, bookPath string) error {
	abs, err := filepath.Abs(bookPath)
	if err != nil || bookPath == "" {
		return ErrMigrationUnsafe
	}
	lock, err := LockMaintenance(abs)
	if err != nil {
		return err
	}
	defer lock.Close()
	path := abs + migrationJournalSuffix
	archived := false
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		path += ".enabled"
		archived = true
	}
	if _, err := validateExistingFilePath(path, nil); err != nil {
		return ErrMigrationIncomplete
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrMigrationIncomplete
	}
	defer f.Close()
	p, err := io.ReadAll(io.LimitReader(f, 65537))
	var j migrationJournal
	if err != nil || len(p) > 65536 || jsonv2.Unmarshal(p, &j, jsonv2.RejectUnknownMembers(true)) != nil || !j.valid(abs, archived) {
		return ErrMigrationIncomplete
	}
	target, err := lockTarget(abs, j.Telemetry, false)
	if err != nil {
		return err
	}
	if target != nil {
		defer target.Close()
	}
	return j.rollback(ctx, archived)
}

// Charge the combined reservation to each actual filesystem, even when several
// of the requested paths share one mount. Planning never creates a directory.
func migrationSpace(o MigrationOptions) error {
	var size uint64
	for _, suffix := range []string{"", "-wal"} {
		fi, err := os.Lstat(o.Book + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || fi.Size() < 0 || fi.Size() > 1<<58 {
			return ErrMigrationSpace
		}
		size += uint64(fi.Size())
	}
	// Original, scratch/restore, WAL, rollback; backup and private mapping;
	// telemetry main + WAL + auxiliary budget on its own mount.
	reserved := map[uint64]uint64{}
	for _, item := range []struct {
		dir   string
		bytes uint64
	}{
		{filepath.Dir(o.Book), 4*size + 8<<20}, {o.BackupDir, 2*size + 1<<20}, {filepath.Dir(o.Telemetry), 20 << 20},
	} {
		dir := item.dir
		for {
			f, err := openDirNoFollow(dir, false)
			if errors.Is(err, os.ErrNotExist) && dir != "/" {
				dir = filepath.Dir(dir)
				continue
			}
			if err != nil {
				return ErrMigrationUnsafe
			}
			var st syscall.Stat_t
			err = syscall.Fstat(int(f.Fd()), &st)
			f.Close()
			var fs syscall.Statfs_t
			if err != nil || syscall.Statfs(dir, &fs) != nil || fs.Bsize <= 0 {
				return ErrMigrationSpace
			}
			reserved[st.Dev] += item.bytes
			if fs.Bavail < (reserved[st.Dev]+uint64(fs.Bsize)-1)/uint64(fs.Bsize) {
				return ErrMigrationSpace
			}
			break
		}
	}
	return nil
}

func quiescent(s State) bool {
	for _, l := range s.Leases {
		if l.Token != "" {
			return false
		}
	}
	for _, t := range s.Tasks {
		if t.PendingMergeMain != "" || t.PendingMergeBranch != "" {
			return false
		}
	}
	for _, r := range s.Runs {
		if r.End == 0 {
			// A historical pre-migration controller could stop a task while a
			// timed-out check run still had End == 0. Never fabricate or
			// rewrite history: admit only when the referenced task exists in a
			// terminal state and holds no active lease.
			t, ok := s.Tasks[r.Task]
			if !ok || (t.Status != "stopped" && t.Status != "done" && t.Status != "failed") || s.Leases[r.Task].Token != "" {
				return false
			}
		}
	}
	for _, r := range s.TrackRuns {
		if !r.Terminal() {
			return false
		}
	}
	for id, v := range s.Signals {
		if v.Kind != "delivery" {
			continue
		}
		var state struct {
			Ack         string `json:"acked_cursor"`
			Served      string `json:"max_served_cursor"`
			LastError   string `json:"last_error"`
			ErrorCursor string `json:"last_error_cursor"`
			UpdatedAt   int64  `json:"updated_at"`
		}
		if !notify.ValidConsumer(strings.TrimPrefix(id, "delivery:")) || jsonv2.Unmarshal([]byte(v.Ref), &state, jsonv2.RejectUnknownMembers(true)) != nil ||
			state.Ack != state.Served || state.LastError != "" || state.ErrorCursor != "" {
			return false
		}
		if c, err := notify.ParseCursor(state.Ack); err != nil || c.Seq > int64(s.Seq) {
			return false
		}
	}
	return true
}

func (s *migrationStream) write(ctx context.Context, original VerifyResult, previousTelemetry string) (err error) {
	o := s.opt
	j := migrationJournal{Run: rand.Text(), Book: o.Book, Telemetry: o.Telemetry, OldTelemetry: previousTelemetry,
		Source: HeadReceipt{headReceiptVersion, original.Format, original.Seq, original.HeadSHA256, original.StateSHA256}}
	j.BackupDir = filepath.Join(o.BackupDir, "migration-"+j.Run)
	backupRoot, err := openDirNoFollow(o.BackupDir, true)
	if err != nil {
		return err
	}
	defer backupRoot.Close()
	if fi, err := backupRoot.Stat(); err != nil || fi.Mode().Perm()&0022 != 0 {
		return ErrMigrationUnsafe
	}
	if _, err := os.Lstat(j.active() + ".enabled"); !errors.Is(err, os.ErrNotExist) {
		return ErrMigrationIncomplete
	}
	for _, dir := range slices.Compact([]string{j.BackupDir, j.work(o.Book), j.work(o.Telemetry)}) {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		if err := syncDir(filepath.Dir(dir)); err != nil {
			return err
		}
	}
	if err := j.save("prepared", 0); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			// Cancellation must not strand a half-swapped generation. A torn
			// or unrecognizable pair stays fenced for explicit recovery.
			recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 55*time.Second)
			defer cancel()
			// A directory sync can fail after the archive rename succeeded.
			_, statErr := os.Lstat(j.active())
			archived := j.Phase == "enabled" && errors.Is(statErr, os.ErrNotExist)
			if undo := j.rollback(recovery, archived); undo != nil {
				err = errors.Join(ErrMigrationIncomplete, err, undo)
			}
		}
	}()
	if err := s.checkSource(); err != nil {
		return err
	}
	if err := checkpoint(ctx, o.Book); err != nil {
		return err
	}
	// The one permitted source mutation can change the main-file stamp,
	// but cannot change its inode. Freeze that post-checkpoint image.
	s.pin, err = currentFiles(o.Book, s.pin.main.id)
	if err != nil {
		return err
	}
	backup := filepath.Join(j.BackupDir, "book.db")
	j.BackupSHA256, err = copyVerified(ctx, o.Book, backup, original)
	if err != nil {
		return err
	}
	restore := filepath.Join(j.work(o.Book), "restore.db")
	start := time.Now()
	restored, err := copyVerified(ctx, backup, restore, original)
	if err != nil || restored != j.BackupSHA256 {
		return errors.Join(ErrMigrationDiff, err)
	}
	if err := os.Remove(restore); err != nil {
		return err
	}
	manifest := struct {
		Source        HeadReceipt `json:"source"`
		BackupSHA256  string      `json:"backup_sha256"`
		RestoreMs     int64       `json:"restore_ms"`
		GreenProofIDs []string    `json:"green_proof_ids"`
		PolicyVersion string      `json:"policy_version"`
	}{j.Source, j.BackupSHA256, time.Since(start).Milliseconds(), original.ProofIDs, migrationPolicy}
	if err := publishJSON(filepath.Join(j.BackupDir, "manifest.json"), manifest, false); err != nil {
		return err
	}
	if err := j.save("backed_up", 0); err != nil {
		return err
	}
	pair := j.pair()
	if err := publishPrivate(filepath.Join(j.BackupDir, "cursors.jsonl"), false, func(f *os.File) error {
		w := bufio.NewWriter(f)
		if err := s.build(ctx, original, backup, j.BackupSHA256, pair[0].stage, pair[1].stage, json.NewEncoder(w)); err != nil {
			return err
		}
		return w.Flush()
	}); err != nil {
		return err
	}
	staged, err := VerifyContext(ctx, pair[0].stage)
	if err != nil || s.gate(original, staged) != nil {
		return errors.Join(ErrMigrationDiff, err)
	}
	if err := verifyTelemetry(ctx, pair[1].stage, original.HeadSHA256, s.result.Eligible); err != nil {
		return err
	}
	for i, dst := range []*string{&j.NewBook, &j.NewTelemetry} {
		*dst, err = closedHash(pair[i].stage, io.Discard)
		if err != nil {
			return err
		}
		if err := syncDir(filepath.Dir(pair[i].stage)); err != nil {
			return err
		}
	}
	if err := j.save("staged", 0); err != nil {
		return err
	}
	if err := s.checkSource(); err != nil {
		return err
	}
	for i, f := range j.pair() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if installed, err := f.installed(); err != nil || installed {
			return errors.Join(ErrMigrationDiff, err)
		}
		if err := f.swap(false); err != nil {
			return err
		}
		phase := "staged"
		if i == 1 {
			phase = "swapped"
		}
		if err := j.save(phase, i+1); err != nil {
			return err
		}
	}
	actual, err := offlineVerify(ctx, o.Book)
	if err != nil || s.gate(original, actual) != nil || verifyTelemetry(ctx, o.Telemetry, original.HeadSHA256, s.result.Eligible) != nil {
		return errors.Join(ErrMigrationDiff, err)
	}
	for _, f := range j.pair() {
		if installed, err := f.installed(); err != nil || !installed {
			return ErrMigrationDiff
		}
	}
	if err := j.save("verified", 2); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := j.save("enabled", 2); err != nil {
		return err
	}
	return renameSync(j.active(), j.active()+".enabled", false)
}

// Migrate holds the maintenance fence through independent final-path checks
// and durable admission. It never resumes an ambiguous prior operation.
func Migrate(ctx context.Context, o MigrationOptions) (MigrationResult, error) {
	var out MigrationResult
	if o.DryRun == o.Write || o.DecisionSHA256 == nil || o.CheckEquality == nil || o.Write && o.OpenStore == nil {
		return out, ErrMigrationUnsafe
	}
	for _, path := range []*string{&o.Book, &o.Telemetry, &o.BackupDir} {
		abs, err := filepath.Abs(*path)
		if err != nil || strings.TrimSpace(*path) == "" {
			return out, ErrMigrationUnsafe
		}
		*path = abs
	}
	guard, err := LockMaintenance(o.Book)
	if err != nil {
		return out, err
	}
	defer guard.Close()
	fence := guard.(*bookFence)
	if err := fence.checkJournal(o.Book); err != nil {
		return out, ErrMigrationIncomplete
	}
	if err := checkIdle(o.Book); err != nil {
		return out, err
	}
	if sealed, err := closedBook(o.Book); err != nil || !sealed && o.DryRun {
		// Even mode=ro may update a live shared-memory index.
		return out, ErrBookBusy
	}
	id, err := validateExistingFilePath(o.Book, nil)
	if err != nil {
		return out, ErrMigrationUnsafe
	}
	pin, err := currentFiles(o.Book, id)
	if err != nil {
		return out, err
	}
	original, err := offlineVerify(ctx, o.Book)
	if err != nil {
		return out, err
	}
	if len(original.State.MigrationReceipts) != 0 {
		return out, ErrAlreadyMigrated
	}
	if original.Seq == 0 || original.State.Last == math.MaxInt64 || !validTarget(o.Book, o.Telemetry) ||
		reservedPath(o.Book, o.BackupDir) || reservedPath(o.Telemetry, o.BackupDir) {
		return out, ErrMigrationUnsafe
	}
	ready := quiescent(original.State)
	if o.Write && !ready {
		return out, ErrBookBusy
	}
	if err := o.CheckEquality(original.State, original.State); err != nil {
		return out, ErrMigrationDiff
	}
	if err := migrationSpace(o); err != nil {
		return out, err
	}
	target, err := lockTarget(o.Book, o.Telemetry, o.Write)
	if err != nil {
		return out, err
	}
	if target != nil {
		defer target.Close()
	}
	previous, err := optionalHash(o.Telemetry)
	if err != nil {
		return out, err
	}
	if previous != "" {
		if err := verifyTelemetry(ctx, o.Telemetry, "", nil); err != nil {
			return out, err
		}
	}
	out = MigrationResult{DryRun: o.DryRun, Quiescent: ready, SourceSeq: original.Seq, SourceHeadSHA256: original.HeadSHA256, Proofs: original.Proofs,
		PolicyVersion: migrationPolicy, Members: map[string]int{}, Eligible: map[string]int{},
		Equality: []string{"Projects", "Requests", "Tasks", "Words", "Questions", "Decisions", "Runs", "Checks", "Proofs", "SpecReviews", "TrackRuns", "Signals", "Leases", "Changes", "prefixes", "scorecard", "release.Green", "integrity_check", "chain", "book_state"}}
	s := migrationStream{opt: o, result: &out, dirID: fence.id, pin: pin, now: time.Now().UnixMilli(), renewals: map[string]int64{}, probes: map[string]int64{},
		samplesHigh: map[string]Sample{}, pulseHigh: map[string]int64{}, leaseHigh: map[string]int64{}, tickHigh: map[string]int64{},
		subHigh: map[string]quotaSeed{}, quotaHigh: map[string]quotaSeed{},
		subSeen: map[keyAt]quotaSeed{}, quotaSeen: map[keyAt]quotaSeed{}, sampleSeen: map[keyAt][32]byte{}}
	if err := s.checkSource(); err != nil {
		return out, err
	}
	if o.DryRun {
		backup, err := closedHash(o.Book, io.Discard)
		if err != nil {
			return out, err
		}
		if err := s.build(ctx, original, o.Book, backup, "", "", nil); err != nil {
			return out, err
		}
		if after, err := closedHash(o.Book, io.Discard); err != nil || after != backup || s.checkSource() != nil {
			return out, ErrMigrationDiff
		}
	} else if err := s.write(ctx, original, previous); err != nil {
		return out, err
	}
	out.OK = true
	return out, nil
}
