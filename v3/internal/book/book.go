// Package book stores atomic sets of facts. All projections use the same reducer.
package book

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"df3/internal/telemetry/meter"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"maps"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

type Project struct {
	ID, Name, Space, Channel, Base string
	DefaultProfile                 string `json:",omitempty"`
	Rank, Slots                    int
	Push                           bool
}
type Request struct {
	ID, Project, Title, Outcome, Raw, Status, Source string
	Profile                                          string `json:",omitempty"`
	Priority                                         int
	Created, Closed                                  int64
}
type Task struct {
	Preferred                                                                                                             string
	Profile                                                                                                               string `json:",omitempty"`
	ID, Request, Project, Parent, Title, Role, Effort, Status, Release, Worktree, Branch, SHA, Verified, Source, Feedback string
	Deps                                                                                                                  []string
	Priority, Rework, Max                                                                                                 int
	Created, Returned                                                                                                     int64
	SpecPath, PlanPath, SpecReviewID, ReviewMode, DoD, UrgentDecisionID, BaseAfterDeps                                    string   `json:",omitempty"`
	RequireSpecReview, SecurityAudit, FastTrack, UrgentIncident, Stage3Required                                           bool     `json:",omitempty"`
	AllowedPaths                                                                                                          []string `json:",omitempty"`
	ResumeCheckSHA                                                                                                        string   `json:",omitempty"`
	PinnedMain, ReviewedSHA, RebasedFrom, RebasedReplayBase, DiffSHA256                                                   string   `json:",omitempty"`
	PendingMergeMain, PendingMergeBranch                                                                                  string   `json:",omitempty"`
	Simplify, SimplificationAttempted, SimplifyApplyStarted                                                               bool     `json:",omitempty"`
	Simplification, SimplifyReason, SimplifiedFromSHA, SimplifyDiffSHA256, SimplifyHunkSummary                            string   `json:",omitempty"`
	SimplifyFinderRunID, SimplifyApplyRunID, SimplifyCheckRunID                                                           string   `json:",omitempty"`
}
type Word struct {
	ID, Request, Task, Decision, Text string
	At                                int64
}
type Option struct {
	Text        string
	Recommended bool
}
type Question struct {
	ID, Task, Project, Kind, Text, SHA, Status string
	Options                                    []Option
	Reversible                                 bool
	Auto                                       *int64
	At                                         int64
}
type Decision struct {
	ID, Task, Question, SHA, Reason, Actor, Failure string
	Choice                                          int
	At                                              int64
	Kind, Project, CaseID, Ref                      string `json:",omitempty"`
	Outcome, ChoiceText, AuthSource                 string `json:",omitempty"`
	ExpiresAt                                       int64  `json:",omitempty"`
}
type Run struct {
	Reserved                                                                           int
	ID, Task, Role, Provider, Model, Family, Machine, Tab, Status, Error, SHA, Verdict string
	Attempt, Exit, TokensIn, TokensOut, CostMicro                                      int
	Start, End                                                                         int64
	Rework, Limit                                                                      bool
	AttemptID, ArbiterTargetRunID, ManifestSHA256                                      string `json:",omitempty"`
	TokensKnown, CostKnown                                                             bool   `json:",omitempty"`
}
type Check struct {
	ID, Run, Path, Failure, SHA   string
	Passed, Failed, Skipped, Exit int
	Duration, CPU, MiB            int64
}
type Usage = meter.Usage
type Sample = meter.Sample
type Candidate struct {
	ID, Boost, Blocked string
	Priority, Rank     int
	Recovery           bool
	Needs              []string
}
type Queue struct {
	ID, Chosen, Expected string
	At                   int64
	Rows                 []Candidate
	Slots, Free, SlotMiB int
	Killed               bool
	Quota                map[string]int
}
type Lease struct {
	ID, Token, Branch, Project, Run string
	Until                           int64
	Runs                            []string `json:",omitempty"`
}
type Proof struct {
	Branch                                                                                                        string
	ID, Task, SHA, Main, Base, Worker, L1, L2, Arbiter, Hygiene, Merge, Push, CI, Deploy, Smoke, Rollback, Failed string
	L2Skipped                                                                                                     bool `json:",omitempty"`
	Files                                                                                                         int
	At                                                                                                            int64
	AttemptID, L2Spec, SpecArbiter, ManifestSHA256                                                                string `json:",omitempty"`
	FastTrack, SharedCriticFamily                                                                                 bool   `json:",omitempty"`
	ReviewedSHA, RebasedFrom, RebasedReplayBase, RebaseL1, DiffSHA256                                             string `json:",omitempty"`
	SimplifiedFrom, SimplifyFinder, SimplifyApply, SimplifyL1, SimplifyCheck, SimplifyDiffSHA256                  string `json:",omitempty"`
}
type Signal struct {
	ID, Kind, Ref string
	At            int64
}
type Mark struct {
	At       int64
	Kind, ID string
}
type Transition struct {
	ID, Status string
	At         int64
}
type State struct {
	Seq         int   `json:"-"`
	Last        int64 `json:"-"`
	transient   bool
	Changes     []Transition          `json:"-"`
	Projects    map[string]Project    `json:",omitempty"`
	Requests    map[string]Request    `json:",omitempty"`
	Tasks       map[string]Task       `json:",omitempty"`
	Words       map[string]Word       `json:",omitempty"`
	Questions   map[string]Question   `json:",omitempty"`
	Decisions   map[string]Decision   `json:",omitempty"`
	Runs        map[string]Run        `json:",omitempty"`
	Checks      map[string]Check      `json:",omitempty"`
	Samples     map[string]Sample     `json:",omitempty"`
	Queues      map[string]Queue      `json:",omitempty"`
	Leases      map[string]Lease      `json:",omitempty"`
	Proofs      map[string]Proof      `json:",omitempty"`
	Signals     map[string]Signal     `json:",omitempty"`
	SpecReviews map[string]SpecReview `json:",omitempty"`
	History     []Mark                `json:",omitempty"`
}
type Book struct {
	db        *sql.DB
	path      string
	mu        sync.Mutex
	live      State
	head      string
	schema    int
	fileID    fileIdentity
	tracked   bool
	closeOnce sync.Once

	// Event scans serialize with each other, never with View or Change.
	eventsSem            chan struct{}
	events               *eventsIndex
	eventsDBMu           sync.Mutex // serializes admission, lazy pool creation and shutdown
	eventsDB             *sql.DB
	eventsClosed         bool
	eventsCtx            context.Context
	eventsCancel         context.CancelFunc
	eventsWG             sync.WaitGroup
	beforeEventsScan     func(context.Context) // test hook with a checked-out read transaction
	afterEventsPrefixRow func()                // test hook after the first verified prefix row
}
type Tx struct {
	State
	At      int64
	patch   State
	typ, id string
	invalid bool
}

func put[T any](m *map[string]T, id string, v T) {
	if *m == nil {
		*m = map[string]T{}
	}
	(*m)[id] = v
}
func cloneTask(t Task) Task {
	t.Deps = slices.Clone(t.Deps)
	t.AllowedPaths = slices.Clone(t.AllowedPaths)
	return t
}
func cloneQuestion(q Question) Question {
	q.Options = slices.Clone(q.Options)
	if q.Auto != nil {
		a := *q.Auto
		q.Auto = &a
	}
	return q
}
func cloneSample(v Sample) Sample {
	v.Runs = maps.Clone(v.Runs)
	return v
}
func cloneQueue(q Queue) Queue {
	q.Quota = maps.Clone(q.Quota)
	q.Rows = slices.Clone(q.Rows)
	for i := range q.Rows {
		q.Rows[i].Needs = slices.Clone(q.Rows[i].Needs)
	}
	return q
}
func cloneLease(l Lease) Lease {
	l.Runs = slices.Clone(l.Runs)
	return l
}
func cloneSpecReview(sr SpecReview) SpecReview {
	sr.AuthorFamilies = slices.Clone(sr.AuthorFamilies)
	sr.Members = slices.Clone(sr.Members)
	sr.Findings = slices.Clone(sr.Findings)
	for i := range sr.Findings {
		f := &sr.Findings[i]
		f.FoundBy = slices.Clone(f.FoundBy)
		f.RunIDs = slices.Clone(f.RunIDs)
	}
	return sr
}
func cloneState(s State) State {
	s.Projects = maps.Clone(s.Projects)
	s.Tasks = maps.Clone(s.Tasks)
	s.Requests = maps.Clone(s.Requests)
	s.Words = maps.Clone(s.Words)
	s.Questions = maps.Clone(s.Questions)
	s.Decisions = maps.Clone(s.Decisions)
	s.Runs = maps.Clone(s.Runs)
	s.Checks = maps.Clone(s.Checks)
	s.Samples = maps.Clone(s.Samples)
	s.Queues = maps.Clone(s.Queues)
	s.Leases = maps.Clone(s.Leases)
	s.Proofs = maps.Clone(s.Proofs)
	s.Signals = maps.Clone(s.Signals)
	s.SpecReviews = maps.Clone(s.SpecReviews)
	s.History = slices.Clone(s.History)
	s.Changes = slices.Clone(s.Changes)
	for k, t := range s.Tasks {
		s.Tasks[k] = cloneTask(t)
	}
	for k, q := range s.Questions {
		s.Questions[k] = cloneQuestion(q)
	}
	for k, v := range s.Samples {
		s.Samples[k] = cloneSample(v)
	}
	for k, q := range s.Queues {
		s.Queues[k] = cloneQueue(q)
	}
	for k, l := range s.Leases {
		s.Leases[k] = cloneLease(l)
	}
	for k, sr := range s.SpecReviews {
		s.SpecReviews[k] = cloneSpecReview(sr)
	}
	return s
}
func (x *Tx) Put(value any) {
	switch v := value.(type) {
	case Decision:
		x.invalid = x.invalid || x.Decisions[v.ID].ID != "" || v.ID == ""
	case Word:
		x.invalid = x.invalid || x.Words[v.ID].ID != ""
	case Proof:
		x.invalid = x.invalid || x.Proofs[v.ID].ID != ""
	case Check:
		x.invalid = x.invalid || x.Checks[v.ID].ID != ""
	case Run:
		x.invalid = x.invalid || x.Runs[v.ID].End != 0
	case Signal:
		if isReservedDecisionSignal(v.ID, v) {
			x.invalid = x.invalid || !validateReservedDecisionSignal(x.State, v)
		}
	case SpecReview:
		x.invalid = x.invalid || !validateSpecReviewWrite(x.State, v, x.At)
	}
	for _, s := range []*State{&x.State, &x.patch} {
		switch v := value.(type) {
		case Project:
			put(&s.Projects, v.ID, v)
			x.id = v.ID
		case Request:
			put(&s.Requests, v.ID, v)
			x.id = v.ID
		case Task:
			put(&s.Tasks, v.ID, cloneTask(v))
			x.id = v.ID
		case Word:
			put(&s.Words, v.ID, v)
			x.id = v.ID
		case Question:
			put(&s.Questions, v.ID, cloneQuestion(v))
			x.id = v.ID
		case Decision:
			put(&s.Decisions, v.ID, v)
			x.id = v.ID
		case Run:
			put(&s.Runs, v.ID, v)
			x.id = v.ID
		case Check:
			put(&s.Checks, v.ID, v)
			x.id = v.ID
		case Sample:
			put(&s.Samples, v.ID, cloneSample(v))
			x.id = v.ID
		case Queue:
			put(&s.Queues, v.ID, cloneQueue(v))
			x.id = v.ID
		case Lease:
			put(&s.Leases, v.ID, cloneLease(v))
			x.id = v.ID
		case Proof:
			put(&s.Proofs, v.ID, v)
			x.id = v.ID
		case Signal:
			put(&s.Signals, v.ID, v)
			x.id = v.ID
		case SpecReview:
			put(&s.SpecReviews, v.ID, cloneSpecReview(v))
			x.id = v.ID
		default:
			panic("unknown fact")
		}
	}
	x.typ = fmt.Sprintf("%T", value)
	if _, ok := value.(Sample); ok {
		x.typ = "book.Sample"
	}
}

var (
	beforeOpenSQLite            func(path string)
	beforeOpenExistingSQLite    func(path string)
	afterOpenExistingSQLiteOpen func(path string)
	beforeCloseDeferredBookFD   func(id fileIdentity)
	inspectSQLiteConnMainFD     = defaultInspectSQLiteConnMainFD
	inspectSQLiteConnReadOnly   = defaultInspectSQLiteConnReadOnly
	fstatBookFD                 = unix.Fstat
	readProcLocks               = func() ([]byte, error) { return os.ReadFile("/proc/locks") }
	openBookSQLite              = func(uri string) (*sql.DB, error) { return sql.Open("sqlite", uri) }
)

func init() {
	bookFDState.cond = sync.NewCond(&bookFDState.mu)
	// Enable Linux OFD locks by default so closing a short-lived validated
	// os.OpenFile descriptor on book.db never strips SQLite's database file
	// locks. Respect an explicit MODERNC_SQLITE_OFD_LOCK override (such as
	// "=0" in tests exercising the POSIX-lock fallback path).
	if os.Getenv("MODERNC_SQLITE_OFD_LOCK") == "" {
		_, _ = sqlite.OFDLocking(true)
	}
}

type fileIdentity struct {
	dev uint64
	ino uint64
}

type reusableBookPin struct {
	file    *os.File
	fd      int
	uid     uint32
	euid    uint32
	borrows int
}

type pinnedBookHandle struct {
	file   *os.File
	fd     int
	id     fileIdentity
	shared bool
}

func (h *pinnedBookHandle) retire() {
	if h == nil || h.file == nil {
		return
	}
	f := h.file
	id := h.id
	shared := h.shared
	h.file = nil
	h.fd = -1
	if shared {
		releaseSharedBookPin(id)
	} else {
		retirePinnedBookFile(f, id)
	}
}

// maxUnknownDeferredBookFDs bounds descriptors and closers whose inode
// identity could not be determined and therefore cannot be closed without
// risking a process-wide POSIX lock drop. Once the cap is reached, new opens
// fail closed instead of accumulating unbounded descriptors.
const (
	maxUnknownDeferredBookFDs  = 16
	maxDeferredBookFDsPerInode = 16
	maxTotalDeferredBookFDs    = 256
)

var errBookOpenSlotBusy = errors.New("book open slot busy")

var bookFDState = struct {
	mu                     sync.Mutex
	cond                   *sync.Cond
	active                 map[fileIdentity]int
	deferred               map[fileIdentity][]*os.File
	deferredClosers        map[fileIdentity][]io.Closer
	eventsReaders          map[fileIdentity]int // reserve retirement capacity for live physical readers
	deferredInFlight       map[fileIdentity]int
	totalInFlight          int
	pins                   map[fileIdentity]*reusableBookPin
	opening                map[fileIdentity]bool
	unknownDeferred        []*os.File
	unknownDeferredClosers []io.Closer
	unknownInFlight        int
}{
	active:           make(map[fileIdentity]int),
	deferred:         make(map[fileIdentity][]*os.File),
	deferredClosers:  make(map[fileIdentity][]io.Closer),
	eventsReaders:    make(map[fileIdentity]int),
	deferredInFlight: make(map[fileIdentity]int),
	pins:             make(map[fileIdentity]*reusableBookPin),
	opening:          make(map[fileIdentity]bool),
}

func fileIdentityLockKey(id fileIdentity) string {
	return fmt.Sprintf("%02x:%02x:%d", unix.Major(id.dev), unix.Minor(id.dev), id.ino)
}

type bookPOSIXLock uint8

const (
	noPOSIXLock bookPOSIXLock = iota
	sqliteSharedLock
	otherPOSIXLock
)

func readProcessPOSIXLockKeys() (map[string]bookPOSIXLock, bool) {
	raw, err := readProcLocks()
	if err != nil {
		return nil, false
	}
	pidStr := strconv.Itoa(os.Getpid())
	var held map[string]bookPOSIXLock
	const sharedFirst = 0x40000000 + 2 // SQLite PENDING_BYTE + 2
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		if fields[1] == "POSIX" && fields[4] == pidStr {
			if held == nil {
				held = make(map[string]bookPOSIXLock)
			}
			kind := otherPOSIXLock
			if len(fields) == 8 && fields[3] == "READ" && fields[6] == strconv.Itoa(sharedFirst) && fields[7] == strconv.Itoa(sharedFirst+sqlite3.SHARED_SIZE-1) {
				kind = sqliteSharedLock
			}
			held[fields[5]] = max(held[fields[5]], kind) // any other range precludes draining
		}
	}
	return held, true
}

// processHoldsPOSIXLock reports whether this process currently holds any
// POSIX fcntl(F_SETLK) lock on id according to /proc/locks. OFD locks
// (OFDLCK) and FLOCK locks are ignored because closing an independent FD
// does not drop them.
func processHoldsPOSIXLock(id fileIdentity) (held bool, known bool) {
	locks, ok := readProcessPOSIXLockKeys()
	if !ok {
		return false, false
	}
	return locks[fileIdentityLockKey(id)] != noPOSIXLock, true
}

func acquireBookFDRef(id fileIdentity) {
	bookFDState.mu.Lock()
	bookFDState.active[id]++
	bookFDState.mu.Unlock()
}

// canDrainUnknownBookFDsLocked reports whether FDs/closers whose inode
// identity could not be determined can be closed without risking releasing a
// process-wide POSIX fcntl(F_SETLK) lock. Since their identity is unknown,
// defer closing until no Book handle, opening, pin borrow, or POSIX lock
// remains (and /proc/locks is readable).
func canDrainUnknownBookFDsLocked() bool {
	if len(bookFDState.unknownDeferred) == 0 && len(bookFDState.unknownDeferredClosers) == 0 {
		return false
	}
	if len(bookFDState.active) > 0 || len(bookFDState.opening) > 0 {
		return false
	}
	for _, pin := range bookFDState.pins {
		if pin != nil && pin.borrows > 0 {
			return false
		}
	}
	locks, ok := readProcessPOSIXLockKeys()
	if !ok || len(locks) > 0 {
		return false
	}
	return true
}

func drainUnknownBookFDsLocked() {
	if !canDrainUnknownBookFDsLocked() {
		return
	}
	files := bookFDState.unknownDeferred
	bookFDState.unknownDeferred = nil
	closers := bookFDState.unknownDeferredClosers
	bookFDState.unknownDeferredClosers = nil
	for _, f := range files {
		_ = f.Close()
	}
	for _, c := range closers {
		_ = c.Close()
	}
	if len(files) > 0 || len(closers) > 0 {
		bookFDState.cond.Broadcast()
	}
}

func totalParkedBookResourcesLocked() int {
	total := len(bookFDState.unknownDeferred) + len(bookFDState.unknownDeferredClosers)
	for _, files := range bookFDState.deferred {
		total += len(files)
	}
	for _, closers := range bookFDState.deferredClosers {
		total += len(closers)
	}
	for _, readers := range bookFDState.eventsReaders {
		total += readers
	}
	return total
}

// tryReserveBookOpenSlotLocked verifies that neither unknown-identity nor
// known-inode nor total deferred resource limits have been reached before
// opening a descriptor or SQLite connection. When parked resources already hit
// any cap it fails closed immediately; when only concurrent in-flight opens
// saturate the budget it returns errBookOpenSlotBusy so the caller can wait.
func tryReserveBookOpenSlotLocked(id fileIdentity) error {
	unknownParked := len(bookFDState.unknownDeferred) + len(bookFDState.unknownDeferredClosers)
	inodeParked := len(bookFDState.deferred[id]) + len(bookFDState.deferredClosers[id]) + bookFDState.eventsReaders[id]
	totalParked := totalParkedBookResourcesLocked()
	if unknownParked >= maxUnknownDeferredBookFDs ||
		inodeParked >= maxDeferredBookFDsPerInode ||
		totalParked >= maxTotalDeferredBookFDs {
		return errors.New("unsafe database")
	}
	if unknownParked+bookFDState.unknownInFlight >= maxUnknownDeferredBookFDs ||
		inodeParked+bookFDState.deferredInFlight[id] >= maxDeferredBookFDsPerInode ||
		totalParked+bookFDState.totalInFlight >= maxTotalDeferredBookFDs {
		return errBookOpenSlotBusy
	}
	bookFDState.unknownInFlight++
	bookFDState.deferredInFlight[id]++
	bookFDState.totalInFlight++
	return nil
}

func releaseBookOpenSlotLocked(id fileIdentity) {
	if bookFDState.unknownInFlight > 0 {
		bookFDState.unknownInFlight--
	}
	if n := bookFDState.deferredInFlight[id]; n > 1 {
		bookFDState.deferredInFlight[id] = n - 1
	} else {
		delete(bookFDState.deferredInFlight, id)
	}
	if bookFDState.totalInFlight > 0 {
		bookFDState.totalInFlight--
	}
	bookFDState.cond.Broadcast()
}

func releaseBookOpenSlot(id fileIdentity) {
	bookFDState.mu.Lock()
	releaseBookOpenSlotLocked(id)
	bookFDState.mu.Unlock()
}

func acquireBookOpenSlot(ctx context.Context, id fileIdentity) error {
	bookFDState.mu.Lock()
	defer bookFDState.mu.Unlock()
	var stop func() bool
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		drainAndCloseDeferredBookFDsLocked(id)
		drainAllDeferredBookFDsLocked(&id)
		drainUnknownBookFDsLocked()
		if err := tryReserveBookOpenSlotLocked(id); !errors.Is(err, errBookOpenSlotBusy) {
			return err
		}
		if stop == nil {
			stop = context.AfterFunc(ctx, func() {
				bookFDState.mu.Lock()
				bookFDState.cond.Broadcast()
				bookFDState.mu.Unlock()
			})
			defer stop()
		}
		bookFDState.cond.Wait()
	}
}

// retireUnknownBookFDWithSlot parks file (whose inode identity could not be
// determined) and atomically transfers its reserved open slot into
// unknownDeferred.
func retireUnknownBookFDWithSlot(file *os.File, slotID fileIdentity) {
	bookFDState.mu.Lock()
	releaseBookOpenSlotLocked(slotID)
	if file != nil {
		bookFDState.unknownDeferred = append(bookFDState.unknownDeferred, file)
	}
	drainUnknownBookFDsLocked()
	bookFDState.mu.Unlock()
}

func retireUnknownBookFDDirect(file *os.File) {
	if file == nil {
		return
	}
	bookFDState.mu.Lock()
	bookFDState.unknownDeferred = append(bookFDState.unknownDeferred, file)
	drainUnknownBookFDsLocked()
	bookFDState.mu.Unlock()
}

func retireUnknownBookCloserWithSlot(c io.Closer, slotID fileIdentity) {
	bookFDState.mu.Lock()
	releaseBookOpenSlotLocked(slotID)
	if c != nil {
		bookFDState.unknownDeferredClosers = append(bookFDState.unknownDeferredClosers, c)
	}
	drainUnknownBookFDsLocked()
	bookFDState.mu.Unlock()
}

func retireUnknownBookCloser(c io.Closer) {
	if c == nil {
		return
	}
	bookFDState.mu.Lock()
	bookFDState.unknownDeferredClosers = append(bookFDState.unknownDeferredClosers, c)
	drainUnknownBookFDsLocked()
	bookFDState.mu.Unlock()
}

func canDrainBookIDLocked(id fileIdentity) bool {
	if bookFDState.opening[id] {
		return false
	}
	if pin := bookFDState.pins[id]; pin != nil && pin.borrows > 0 {
		return false
	}
	if len(bookFDState.deferred[id]) == 0 && len(bookFDState.deferredClosers[id]) == 0 {
		return false
	}
	if !sqlite.OFDLockingEnabled() && bookFDState.active[id] > 0 {
		return false
	}
	return true
}

// closeBookResourcesLocked closes files and closers while bookFDState.mu is
// held so no concurrent same-inode Open/OpenExisting can register and acquire
// SQLite POSIX locks before the kernel finishes closing these descriptors.
func closeBookResourcesLocked(id fileIdentity, files []*os.File, closers []io.Closer) {
	if len(files) == 0 && len(closers) == 0 {
		return
	}
	if hook := beforeCloseDeferredBookFD; hook != nil {
		hook(id)
	}
	for _, f := range files {
		_ = f.Close()
	}
	for _, c := range closers {
		_ = c.Close()
	}
}

func drainAndCloseDeferredBookFDsLocked(id fileIdentity) {
	if !canDrainBookIDLocked(id) {
		return
	}
	if locks, ok := readProcessPOSIXLockKeys(); ok {
		drainBookResourcesLocked(id, locks[fileIdentityLockKey(id)])
	}
}

func drainBookResourcesLocked(id fileIdentity, lock bookPOSIXLock) {
	if lock != noPOSIXLock {
		// Idle WAL readers retain SQLite's SHARED lock until sqlite3_close.
		// Waiting for that lock before closing its owners would leak the whole
		// inode. After the last Book, let only verified readers release it via
		// the unix VFS, then recheck before touching pins or rejected handles.
		if lock != sqliteSharedLock || sqlite.OFDLockingEnabled() || bookFDState.active[id] != 0 {
			return
		}
		closers := bookFDState.deferredClosers[id]
		rest := slices.DeleteFunc(closers, func(c io.Closer) bool {
			if _, ok := c.(retiredEventsConn); !ok {
				return false
			}
			_ = c.Close()
			return true
		})
		if len(rest) == len(closers) {
			return
		}
		if len(rest) == 0 {
			delete(bookFDState.deferredClosers, id)
		} else {
			bookFDState.deferredClosers[id] = rest
		}
		bookFDState.cond.Broadcast()
		if held, known := processHoldsPOSIXLock(id); !known || held {
			return
		}
	}
	files := bookFDState.deferred[id]
	closers := bookFDState.deferredClosers[id]
	delete(bookFDState.deferred, id)
	delete(bookFDState.deferredClosers, id)
	delete(bookFDState.pins, id)
	closeBookResourcesLocked(id, files, closers)
	bookFDState.cond.Broadcast()
}

func drainAllDeferredBookFDsLocked(skipID *fileIdentity) {
	var candidates []fileIdentity
	seen := make(map[fileIdentity]struct{})
	collect := func(otherID fileIdentity) {
		if skipID != nil && otherID == *skipID {
			return
		}
		if _, ok := seen[otherID]; ok {
			return
		}
		seen[otherID] = struct{}{}
		if canDrainBookIDLocked(otherID) {
			candidates = append(candidates, otherID)
		}
	}
	for otherID := range bookFDState.deferred {
		collect(otherID)
	}
	for otherID := range bookFDState.deferredClosers {
		collect(otherID)
	}
	if len(candidates) == 0 {
		return
	}
	locks, ok := readProcessPOSIXLockKeys()
	if !ok {
		return
	}
	for _, cid := range candidates {
		drainBookResourcesLocked(cid, locks[fileIdentityLockKey(cid)])
	}
}

func releaseBookFDRef(id fileIdentity) {
	bookFDState.mu.Lock()
	if bookFDState.active[id] > 1 {
		bookFDState.active[id]--
	} else {
		delete(bookFDState.active, id)
	}
	drainAndCloseDeferredBookFDsLocked(id)
	drainAllDeferredBookFDsLocked(&id)
	drainUnknownBookFDsLocked()
	bookFDState.mu.Unlock()
}

func releaseSharedBookPin(id fileIdentity) {
	bookFDState.mu.Lock()
	if pin := bookFDState.pins[id]; pin != nil && pin.borrows > 0 {
		pin.borrows--
	}
	drainAndCloseDeferredBookFDsLocked(id)
	drainAllDeferredBookFDsLocked(&id)
	drainUnknownBookFDsLocked()
	bookFDState.mu.Unlock()
}

func canCloseBookResourceLocked(id fileIdentity) bool {
	if !sqlite.OFDLockingEnabled() && bookFDState.active[id] > 0 {
		return false
	}
	held, known := processHoldsPOSIXLock(id)
	return known && !held
}

func retirePinnedBookFileLocked(f *os.File, id fileIdentity, allowPromote bool) {
	if f == nil {
		return
	}
	if canCloseBookResourceLocked(id) {
		closeBookResourcesLocked(id, []*os.File{f}, nil)
	} else {
		if allowPromote && bookFDState.pins[id] == nil {
			fd := int(f.Fd())
			var fst unix.Stat_t
			flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
			if err == nil && flags&unix.O_ACCMODE == unix.O_RDWR &&
				unix.Fstat(fd, &fst) == nil &&
				(fileIdentity{dev: uint64(fst.Dev), ino: uint64(fst.Ino)}) == id &&
				fst.Mode&unix.S_IFMT == unix.S_IFREG &&
				fst.Mode&0o7777 == 0o600 &&
				fst.Nlink == 1 {
				bookFDState.pins[id] = &reusableBookPin{
					file: f,
					fd:   fd,
					uid:  fst.Uid,
					euid: uint32(os.Geteuid()),
				}
			}
		}
		bookFDState.deferred[id] = append(bookFDState.deferred[id], f)
	}
	drainAllDeferredBookFDsLocked(&id)
	drainUnknownBookFDsLocked()
}

func retireBookCloserLocked(c io.Closer, id fileIdentity) {
	if c == nil {
		return
	}
	if canCloseBookResourceLocked(id) {
		closeBookResourcesLocked(id, nil, []io.Closer{c})
	} else {
		bookFDState.deferredClosers[id] = append(bookFDState.deferredClosers[id], c)
	}
	drainAllDeferredBookFDsLocked(&id)
	drainUnknownBookFDsLocked()
}

func retireBookCloser(c io.Closer, id fileIdentity) {
	if c == nil {
		return
	}
	bookFDState.mu.Lock()
	retireBookCloserLocked(c, id)
	bookFDState.mu.Unlock()
}

func retireBookCloserWithSlot(c io.Closer, id, slotID fileIdentity) {
	bookFDState.mu.Lock()
	releaseBookOpenSlotLocked(slotID)
	retireBookCloserLocked(c, id)
	bookFDState.mu.Unlock()
}

// retirePinnedBookFile closes f immediately while holding bookFDState.mu when
// doing so cannot drop any POSIX fcntl(F_SETLK) lock held by this process on
// id. Otherwise f is parked until active Book handles and POSIX locks on id
// clear, preserving process-wide POSIX locks without leaking descriptors once
// handles close.
func retirePinnedBookFile(f *os.File, id fileIdentity) {
	if f == nil {
		return
	}
	bookFDState.mu.Lock()
	retirePinnedBookFileLocked(f, id, true)
	bookFDState.mu.Unlock()
}

func retirePinnedBookFileWithSlot(f *os.File, id, slotID fileIdentity, allowPromote bool) {
	bookFDState.mu.Lock()
	releaseBookOpenSlotLocked(slotID)
	retirePinnedBookFileLocked(f, id, allowPromote)
	bookFDState.mu.Unlock()
}

func openFreshPinnedBookFile(abs string, lstatID fileIdentity, wantFile *fileIdentity) (*pinnedBookHandle, error) {
	if err := acquireBookOpenSlot(context.Background(), lstatID); err != nil {
		return nil, err
	}
	slotTransferred := false
	defer func() {
		if !slotTransferred {
			releaseBookOpenSlot(lstatID)
		}
	}()
	file, err := os.OpenFile(abs, os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, errors.New("unsafe database")
		}
		return nil, err
	}
	fd := int(file.Fd())
	var fst unix.Stat_t
	if err := fstatBookFD(fd, &fst); err != nil {
		// Fstat failed, so this descriptor may refer to lstatID or to another
		// active/locked inode after a path swap. Never close it directly while
		// any Book handle or POSIX lock exists, or close(2) could drop the
		// process-wide POSIX lock on that inode.
		slotTransferred = true
		retireUnknownBookFDWithSlot(file, lstatID)
		return nil, errors.New("unsafe database")
	}
	fileID := fileIdentity{dev: uint64(fst.Dev), ino: uint64(fst.Ino)}
	failWithFile := func(retErr error) (*pinnedBookHandle, error) {
		slotTransferred = true
		retirePinnedBookFileWithSlot(file, fileID, lstatID, false)
		return nil, retErr
	}
	if fst.Mode&unix.S_IFMT != unix.S_IFREG || fst.Mode&0o7777 != 0o600 {
		return failWithFile(errors.New("unsafe database"))
	}
	if fst.Size <= 0 {
		return failWithFile(errors.New("uninitialized book database"))
	}
	if fst.Nlink != 1 || fileID != lstatID || (wantFile != nil && fileID != *wantFile) {
		return failWithFile(errors.New("unsafe database"))
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_RDWR {
		return failWithFile(errors.New("unsafe database"))
	}
	return &pinnedBookHandle{
		file:   file,
		fd:     fd,
		id:     fileID,
		shared: false,
	}, nil
}

// openAndInstallSharedBookPin runs after acquirePinnedBookFile has already
// reserved an open slot for lstatID and set bookFDState.opening[lstatID]=true.
func openAndInstallSharedBookPin(abs string, lstatID fileIdentity, wantFile *fileIdentity, euid uint32) (*pinnedBookHandle, error) {
	slotTransferred := false
	defer func() {
		if !slotTransferred {
			releaseBookOpenSlot(lstatID)
		}
	}()
	file, err := os.OpenFile(abs, os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		bookFDState.mu.Lock()
		delete(bookFDState.opening, lstatID)
		releaseBookOpenSlotLocked(lstatID)
		slotTransferred = true
		drainAndCloseDeferredBookFDsLocked(lstatID)
		drainUnknownBookFDsLocked()
		bookFDState.cond.Broadcast()
		bookFDState.mu.Unlock()
		if errors.Is(err, unix.ELOOP) {
			return nil, errors.New("unsafe database")
		}
		return nil, err
	}
	fd := int(file.Fd())
	var fst unix.Stat_t
	if err := fstatBookFD(fd, &fst); err != nil {
		bookFDState.mu.Lock()
		delete(bookFDState.opening, lstatID)
		releaseBookOpenSlotLocked(lstatID)
		bookFDState.unknownDeferred = append(bookFDState.unknownDeferred, file)
		slotTransferred = true
		drainAndCloseDeferredBookFDsLocked(lstatID)
		drainUnknownBookFDsLocked()
		bookFDState.cond.Broadcast()
		bookFDState.mu.Unlock()
		return nil, errors.New("unsafe database")
	}
	fileID := fileIdentity{dev: uint64(fst.Dev), ino: uint64(fst.Ino)}
	flags, fcntlErr := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)

	validForPin := fileID == lstatID &&
		fst.Mode&unix.S_IFMT == unix.S_IFREG &&
		fst.Mode&0o7777 == 0o600 &&
		fst.Nlink == 1 &&
		fcntlErr == nil &&
		flags&unix.O_ACCMODE == unix.O_RDWR

	if !validForPin || fst.Size <= 0 || (wantFile != nil && fileID != *wantFile) {
		bookFDState.mu.Lock()
		delete(bookFDState.opening, lstatID)
		releaseBookOpenSlotLocked(lstatID)
		slotTransferred = true
		retirePinnedBookFileLocked(file, fileID, false)
		drainAndCloseDeferredBookFDsLocked(lstatID)
		drainUnknownBookFDsLocked()
		bookFDState.cond.Broadcast()
		bookFDState.mu.Unlock()
		if fst.Mode&unix.S_IFMT != unix.S_IFREG || fst.Mode&0o7777 != 0o600 {
			return nil, errors.New("unsafe database")
		}
		if fst.Size <= 0 {
			return nil, errors.New("uninitialized book database")
		}
		return nil, errors.New("unsafe database")
	}

	bookFDState.mu.Lock()
	delete(bookFDState.opening, lstatID)
	releaseBookOpenSlotLocked(lstatID)
	slotTransferred = true
	if existing := bookFDState.pins[lstatID]; existing != nil {
		if existing.euid == euid && existing.uid == fst.Uid {
			existing.borrows++
			h := &pinnedBookHandle{
				file:   existing.file,
				fd:     existing.fd,
				id:     lstatID,
				shared: true,
			}
			retirePinnedBookFileLocked(file, fileID, false)
			drainUnknownBookFDsLocked()
			bookFDState.cond.Broadcast()
			bookFDState.mu.Unlock()
			return h, nil
		}
		drainUnknownBookFDsLocked()
		bookFDState.cond.Broadcast()
		bookFDState.mu.Unlock()
		return &pinnedBookHandle{
			file:   file,
			fd:     fd,
			id:     fileID,
			shared: false,
		}, nil
	}
	pin := &reusableBookPin{
		file:    file,
		fd:      fd,
		uid:     fst.Uid,
		euid:    euid,
		borrows: 1,
	}
	bookFDState.pins[lstatID] = pin
	bookFDState.deferred[lstatID] = append(bookFDState.deferred[lstatID], file)
	h := &pinnedBookHandle{
		file:   file,
		fd:     fd,
		id:     lstatID,
		shared: true,
	}
	drainUnknownBookFDsLocked()
	bookFDState.cond.Broadcast()
	bookFDState.mu.Unlock()
	return h, nil
}

// acquirePinnedBookFile obtains a validated O_RDWR descriptor pinning lstatID
// across SQLite open. Under POSIX lock fallback (or when a manual POSIX lock
// is held on lstatID or /proc/locks is unreadable), callers coordinate and
// reuse a single parked descriptor per inode so repeated OpenExisting calls
// cannot accumulate unbounded FDs.
func acquirePinnedBookFile(abs string, lstatID fileIdentity, wantFile *fileIdentity) (*pinnedBookHandle, error) {
	euid := uint32(os.Geteuid())
	for {
		bookFDState.mu.Lock()
		drainAndCloseDeferredBookFDsLocked(lstatID)
		drainAllDeferredBookFDsLocked(&lstatID)
		drainUnknownBookFDsLocked()

		if pin := bookFDState.pins[lstatID]; pin != nil {
			if pin.euid != euid {
				bookFDState.mu.Unlock()
				return openFreshPinnedBookFile(abs, lstatID, wantFile)
			}
			pin.borrows++
			h := &pinnedBookHandle{
				file:   pin.file,
				fd:     pin.fd,
				id:     lstatID,
				shared: true,
			}
			wantUID := pin.uid
			bookFDState.mu.Unlock()

			var fst unix.Stat_t
			if err := unix.Fstat(h.fd, &fst); err != nil {
				h.retire()
				return nil, errors.New("unsafe database")
			}
			if fst.Mode&unix.S_IFMT != unix.S_IFREG || fst.Mode&0o7777 != 0o600 {
				h.retire()
				return nil, errors.New("unsafe database")
			}
			if fst.Size <= 0 {
				h.retire()
				return nil, errors.New("uninitialized book database")
			}
			gotID := fileIdentity{dev: uint64(fst.Dev), ino: uint64(fst.Ino)}
			if fst.Nlink != 1 || gotID != lstatID || (wantFile != nil && gotID != *wantFile) {
				h.retire()
				return nil, errors.New("unsafe database")
			}
			flags, err := unix.FcntlInt(uintptr(h.fd), unix.F_GETFL, 0)
			if err != nil || flags&unix.O_ACCMODE != unix.O_RDWR {
				h.retire()
				return nil, errors.New("unsafe database")
			}
			if fst.Uid != wantUID {
				h.retire()
				return openFreshPinnedBookFile(abs, lstatID, wantFile)
			}
			return h, nil
		}

		if sqlite.OFDLockingEnabled() {
			if heldPOSIX, knownPOSIX := processHoldsPOSIXLock(lstatID); knownPOSIX && !heldPOSIX {
				bookFDState.mu.Unlock()
				return openFreshPinnedBookFile(abs, lstatID, wantFile)
			}
		}

		if bookFDState.opening[lstatID] {
			bookFDState.cond.Wait()
			bookFDState.mu.Unlock()
			continue
		}
		if err := tryReserveBookOpenSlotLocked(lstatID); err != nil {
			if errors.Is(err, errBookOpenSlotBusy) {
				bookFDState.cond.Wait()
				bookFDState.mu.Unlock()
				continue
			}
			bookFDState.mu.Unlock()
			return nil, err
		}
		bookFDState.opening[lstatID] = true
		bookFDState.mu.Unlock()

		return openAndInstallSharedBookPin(abs, lstatID, wantFile, euid)
	}
}

func fileIdentityFromInfo(fi os.FileInfo) (fileIdentity, bool) {
	if fi == nil {
		return fileIdentity{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return fileIdentity{}, false
	}
	return fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}, true
}

func fileNlinkFromInfo(fi os.FileInfo) (uint64, bool) {
	if fi == nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return uint64(st.Nlink), true
}

func validateExistingDirPath(dir string, want *fileIdentity) (fileIdentity, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return fileIdentity{}, fmt.Errorf("private book directory required: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return fileIdentity{}, errors.New("private book directory required")
	}
	id, ok := fileIdentityFromInfo(info)
	if !ok || (want != nil && id != *want) {
		return fileIdentity{}, errors.New("private book directory required")
	}
	return id, nil
}

func validateExistingFilePathAllowEmpty(abs string, want *fileIdentity, allowEmpty bool) (fileIdentity, error) {
	fi, err := os.Lstat(abs)
	if err != nil {
		return fileIdentity{}, fmt.Errorf("existing book database required: %w", err)
	}
	if fi.Mode() != 0600 {
		return fileIdentity{}, errors.New("unsafe database")
	}
	if !allowEmpty && fi.Size() <= 0 {
		return fileIdentity{}, errors.New("uninitialized book database")
	}
	id, ok := fileIdentityFromInfo(fi)
	nlink, nlinkOK := fileNlinkFromInfo(fi)
	if !ok || !nlinkOK || nlink != 1 || (want != nil && id != *want) {
		return fileIdentity{}, errors.New("unsafe database")
	}
	return id, nil
}

func validateExistingFilePath(abs string, want *fileIdentity) (fileIdentity, error) {
	return validateExistingFilePathAllowEmpty(abs, want, false)
}

// openPinnedExisting pins the existing 0700 parent directory FD and obtains a
// validated O_RDWR descriptor for the existing regular 0600 database file
// without O_CREATE, holding the descriptor open across SQLite open so
// unlink/recreate cannot reuse the inode before SQLite binds to it.
func openPinnedExisting(abs string, wantDir, wantFile *fileIdentity) (dirFile *os.File, pinned *pinnedBookHandle, dirID fileIdentity, fileID fileIdentity, err error) {
	dir := filepath.Dir(abs)
	base := filepath.Base(abs)

	dirLstat, err := os.Lstat(dir)
	if err != nil {
		return nil, nil, fileIdentity{}, fileIdentity{}, fmt.Errorf("private book directory required: %w", err)
	}
	if !dirLstat.IsDir() || dirLstat.Mode().Perm() != 0700 {
		return nil, nil, fileIdentity{}, fileIdentity{}, errors.New("private book directory required")
	}
	dirFile, err = os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fileIdentity{}, fileIdentity{}, fmt.Errorf("private book directory required: %w", err)
	}
	dirStat, err := dirFile.Stat()
	if err != nil || !os.SameFile(dirLstat, dirStat) || !dirStat.IsDir() || dirStat.Mode().Perm() != 0700 {
		_ = dirFile.Close()
		return nil, nil, fileIdentity{}, fileIdentity{}, errors.New("private book directory required")
	}
	dirID, ok := fileIdentityFromInfo(dirStat)
	if !ok || (wantDir != nil && dirID != *wantDir) {
		_ = dirFile.Close()
		return nil, nil, fileIdentity{}, fileIdentity{}, errors.New("private book directory required")
	}

	lstatID, err := validateExistingFilePath(abs, wantFile)
	if err != nil {
		_ = dirFile.Close()
		return nil, nil, fileIdentity{}, fileIdentity{}, err
	}

	pinned, err = acquirePinnedBookFile(abs, lstatID, wantFile)
	if err != nil {
		_ = dirFile.Close()
		return nil, nil, fileIdentity{}, fileIdentity{}, err
	}
	fileID = pinned.id
	failWithFile := func(retErr error) (*os.File, *pinnedBookHandle, fileIdentity, fileIdentity, error) {
		pinned.retire()
		_ = dirFile.Close()
		return nil, nil, fileIdentity{}, fileIdentity{}, retErr
	}

	var st unix.Stat_t
	if err := unix.Fstatat(int(dirFile.Fd()), base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return failWithFile(fmt.Errorf("existing book database required: %w", err))
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o7777 != 0o600 {
		return failWithFile(errors.New("unsafe database"))
	}
	if st.Size <= 0 {
		return failWithFile(errors.New("uninitialized book database"))
	}
	if st.Nlink != 1 || (fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}) != fileID {
		return failWithFile(errors.New("unsafe database"))
	}
	if _, err := validateExistingDirPath(dir, &dirID); err != nil {
		return failWithFile(err)
	}
	return dirFile, pinned, dirID, fileID, nil
}

func isMatchingRWRegularBookFDMode(fd int, want fileIdentity, allowEmpty bool) bool {
	if fd < 0 {
		return false
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false
	}
	if uint64(st.Dev) != want.dev || uint64(st.Ino) != want.ino {
		return false
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o7777 != 0o600 {
		return false
	}
	if (!allowEmpty && st.Size <= 0) || st.Nlink != 1 {
		return false
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return false
	}
	return flags&unix.O_ACCMODE == unix.O_RDWR
}

func isMatchingRWRegularBookFD(fd int, want fileIdentity) bool {
	return isMatchingRWRegularBookFDMode(fd, want, false)
}

var (
	sqliteFileControlFn = reflect.ValueOf(sqlite3.Xsqlite3_file_control)
	sqliteVFSFindFn     = reflect.ValueOf(sqlite3.Xsqlite3_vfs_find)
	sqliteTLSType       = sqliteFileControlFn.Type().In(0)
)

// defaultInspectSQLiteConnMainFD queries SQLite directly on conn for the unix
// VFS handle, main database file descriptor (unixFile.h), and HAS_MOVED state
// before any SQL statement executes on the connection. Any missing or
// mismatched handle evidence fails closed.
func defaultInspectSQLiteConnMainFD(conn driver.Conn) (int, bool, error) {
	for conn != nil {
		u, ok := conn.(interface{ Unwrap() driver.Conn })
		if !ok {
			break
		}
		next := u.Unwrap()
		if next == nil || next == conn {
			break
		}
		conn = next
	}
	if conn == nil {
		return -1, false, errors.New("sqlite connection unavailable")
	}
	rv := reflect.ValueOf(conn)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return -1, false, errors.New("unexpected sqlite connection type")
	}
	elem := rv.Elem()
	if elem.Kind() != reflect.Struct {
		return -1, false, errors.New("unexpected sqlite connection struct")
	}
	dbField := elem.FieldByName("db")
	if !dbField.IsValid() || dbField.Kind() != reflect.Uintptr {
		return -1, false, errors.New("sqlite db handle unavailable")
	}
	db := uintptr(dbField.Uint())
	if db == 0 {
		return -1, false, errors.New("sqlite db handle is null")
	}
	tlsField := elem.FieldByName("tls")
	if !tlsField.IsValid() || tlsField.Kind() != reflect.Pointer || tlsField.IsNil() || !tlsField.CanAddr() || tlsField.Type() != sqliteTLSType {
		return -1, false, errors.New("sqlite tls handle unavailable")
	}
	tlsVal := reflect.NewAt(tlsField.Type(), tlsField.Addr().UnsafePointer()).Elem()
	allocMethod := tlsVal.MethodByName("Alloc")
	freeMethod := tlsVal.MethodByName("Free")
	if !allocMethod.IsValid() || !freeMethod.IsValid() {
		return -1, false, errors.New("sqlite tls allocator unavailable")
	}
	allocType := allocMethod.Type()
	freeType := freeMethod.Type()
	if allocType.NumIn() != 1 || allocType.In(0).Kind() != reflect.Int || allocType.NumOut() != 1 || allocType.Out(0).Kind() != reflect.Uintptr ||
		freeType.NumIn() != 1 || freeType.In(0).Kind() != reflect.Int || freeType.NumOut() != 0 {
		return -1, false, errors.New("sqlite tls allocator signature mismatch")
	}

	const scratchSize = 32
	bp := uintptr(allocMethod.Call([]reflect.Value{reflect.ValueOf(scratchSize)})[0].Uint())
	if bp == 0 {
		return -1, false, errors.New("sqlite tls alloc failed")
	}
	defer freeMethod.Call([]reflect.Value{reflect.ValueOf(scratchSize)})

	scratch := (*[scratchSize]byte)(*(*unsafe.Pointer)(unsafe.Pointer(&bp)))
	copy(scratch[0:8], "unix\x00")
	copy(scratch[8:16], "main\x00")
	unixNamePtr := bp
	mainNamePtr := bp + 8
	argPtr := bp + 16
	argUptr := (*uintptr)(unsafe.Pointer(&scratch[16]))
	argI32 := (*int32)(unsafe.Pointer(&scratch[16]))

	vfsRes := sqliteVFSFindFn.Call([]reflect.Value{
		tlsVal,
		reflect.ValueOf(unixNamePtr),
	})
	unixVFS := uintptr(vfsRes[0].Uint())
	if unixVFS == 0 {
		return -1, false, errors.New("sqlite unix VFS unavailable")
	}

	*argUptr = 0
	rcVFS := int32(sqliteFileControlFn.Call([]reflect.Value{
		tlsVal,
		reflect.ValueOf(db),
		reflect.ValueOf(mainNamePtr),
		reflect.ValueOf(int32(sqlite3.SQLITE_FCNTL_VFS_POINTER)),
		reflect.ValueOf(argPtr),
	})[0].Int())
	pVFS := *argUptr
	if rcVFS != sqlite3.SQLITE_OK || pVFS == 0 || pVFS != unixVFS {
		return -1, false, errors.New("sqlite connection not bound to unix VFS")
	}

	*argUptr = 0
	rcFile := int32(sqliteFileControlFn.Call([]reflect.Value{
		tlsVal,
		reflect.ValueOf(db),
		reflect.ValueOf(mainNamePtr),
		reflect.ValueOf(int32(sqlite3.SQLITE_FCNTL_FILE_POINTER)),
		reflect.ValueOf(argPtr),
	})[0].Int())
	pFile := *argUptr
	if rcFile != sqlite3.SQLITE_OK || pFile == 0 {
		return -1, false, errors.New("sqlite file pointer unavailable")
	}

	uf := (*sqlite3.TunixFile)(*(*unsafe.Pointer)(unsafe.Pointer(&pFile)))
	if uf == nil || uf.FpVfs != unixVFS || uf.FpInode == 0 || uf.Fh < 0 {
		return -1, false, errors.New("sqlite unix file handle invalid")
	}
	fd := int(uf.Fh)

	*argI32 = -1
	rcMoved := int32(sqliteFileControlFn.Call([]reflect.Value{
		tlsVal,
		reflect.ValueOf(db),
		reflect.ValueOf(mainNamePtr),
		reflect.ValueOf(int32(sqlite3.SQLITE_FCNTL_HAS_MOVED)),
		reflect.ValueOf(argPtr),
	})[0].Int())
	moved := *argI32
	if rcMoved != sqlite3.SQLITE_OK || (moved != 0 && moved != 1) {
		return -1, false, errors.New("sqlite has-moved check unavailable")
	}
	return fd, moved != 0, nil
}

func defaultInspectSQLiteConnReadOnly(conn driver.Conn) (bool, error) {
	for conn != nil {
		u, ok := conn.(interface{ Unwrap() driver.Conn })
		if !ok {
			break
		}
		next := u.Unwrap()
		if next == nil || next == conn {
			break
		}
		conn = next
	}
	if conn == nil {
		return false, errors.New("sqlite connection unavailable")
	}
	checker, ok := conn.(interface{ IsReadOnly(string) (bool, error) })
	if !ok {
		return false, errors.New("sqlite read-only check unavailable")
	}
	return checker.IsReadOnly("main")
}

// Identify the actual inode even on rejection: it may belong to another
// active Book whose process-wide POSIX locks must survive retirement.
func verifyEventsConn(conn driver.Conn, want fileIdentity) (fileIdentity, bool, error) {
	if inspectSQLiteConnMainFD == nil {
		return fileIdentity{}, false, ErrDenied
	}
	fd, moved, err := inspectSQLiteConnMainFD(conn)
	var st unix.Stat_t
	if err != nil || fd < 0 || fstatBookFD(fd, &st) != nil {
		return fileIdentity{}, false, ErrDenied
	}
	id := fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}
	if moved || id != want || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o7777 != 0o600 || st.Nlink != 1 || st.Size <= 0 {
		return id, true, ErrDenied
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_RDONLY || inspectSQLiteConnReadOnly == nil {
		return id, true, ErrDenied
	}
	if ro, err := inspectSQLiteConnReadOnly(conn); err != nil || !ro {
		return id, true, ErrDenied
	}
	return id, true, nil
}

func verifyOpenBookConn(db *sql.DB, dir, abs string, dirID, fileID fileIdentity, excludeFD int) (connOpened bool, connID fileIdentity, connIDKnown bool, err error) {
	conn, err := db.Conn(context.Background())
	if err != nil {
		return false, fileIdentity{}, false, err
	}
	connOpened = true
	defer conn.Close()
	err = conn.Raw(func(driverConn any) error {
		dc, ok := driverConn.(driver.Conn)
		if !ok || dc == nil {
			return errors.New("sqlite connection unavailable")
		}
		probeRO := inspectSQLiteConnReadOnly
		if probeRO == nil {
			return errors.New("sqlite read-only check unavailable")
		}
		readOnly, roErr := probeRO(dc)
		if roErr != nil {
			return roErr
		}
		if readOnly {
			if probeFD := inspectSQLiteConnMainFD; probeFD != nil {
				if fd, _, fdErr := probeFD(dc); fdErr == nil && fd >= 0 {
					var st unix.Stat_t
					if fstatBookFD(fd, &st) == nil {
						connID = fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}
						connIDKnown = true
					}
				}
			}
			return errors.New("read-only book database")
		}
		gotID, gotKnown, idErr := verifySQLiteConnIdentityDetailed(dc, fileID, excludeFD, true)
		connID = gotID
		connIDKnown = gotKnown
		if idErr != nil {
			return idErr
		}
		if _, err := validateExistingDirPath(dir, &dirID); err != nil {
			return err
		}
		if _, err := validateExistingFilePathAllowEmpty(abs, &fileID, true); err != nil {
			return err
		}
		return nil
	})
	return connOpened, connID, connIDKnown, err
}

func verifySQLiteConnIdentityDetailed(conn driver.Conn, want fileIdentity, excludeFD int, allowEmpty bool) (fileIdentity, bool, error) {
	probe := inspectSQLiteConnMainFD
	if probe == nil {
		return fileIdentity{}, false, errors.New("unsafe database")
	}
	fd, hasMoved, err := probe(conn)
	if err != nil || fd < 0 {
		return fileIdentity{}, false, errors.New("unsafe database")
	}
	var st unix.Stat_t
	if fstatBookFD(fd, &st) != nil {
		return fileIdentity{}, false, errors.New("unsafe database")
	}
	gotID := fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}
	if hasMoved || fd == excludeFD {
		return gotID, true, errors.New("unsafe database")
	}
	if !isMatchingRWRegularBookFDMode(fd, want, allowEmpty) {
		return gotID, true, errors.New("unsafe database")
	}
	return gotID, true, nil
}

func verifySQLiteConnIdentity(conn driver.Conn, want fileIdentity, excludeFD int) error {
	_, _, err := verifySQLiteConnIdentityDetailed(conn, want, excludeFD, false)
	return err
}

type verifiedExistingConnector struct {
	base   driver.Connector
	dir    string
	abs    string
	dirID  fileIdentity
	fileID fileIdentity

	mu           sync.Mutex
	initialDone  bool
	pinnedDir    *os.File
	pinnedHandle *pinnedBookHandle
}

func (c *verifiedExistingConnector) Driver() driver.Driver {
	return c.base.Driver()
}

func (c *verifiedExistingConnector) verifyPostOpen(pinnedDir *os.File, pinnedHandle *pinnedBookHandle) error {
	if pinnedHandle == nil || pinnedHandle.file == nil || !isMatchingRWRegularBookFD(pinnedHandle.fd, c.fileID) {
		return errors.New("unsafe database")
	}
	if pinnedDir != nil {
		ds, err := pinnedDir.Stat()
		if err != nil || !ds.IsDir() || ds.Mode().Perm() != 0700 {
			return errors.New("private book directory required")
		}
		if id, ok := fileIdentityFromInfo(ds); !ok || id != c.dirID {
			return errors.New("private book directory required")
		}
		var st unix.Stat_t
		if err := unix.Fstatat(int(pinnedDir.Fd()), filepath.Base(c.abs), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("existing book database required: %w", err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o7777 != 0o600 {
			return errors.New("unsafe database")
		}
		if st.Size <= 0 {
			return errors.New("uninitialized book database")
		}
		if st.Nlink != 1 || (fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}) != c.fileID {
			return errors.New("unsafe database")
		}
	}
	if _, err := validateExistingDirPath(c.dir, &c.dirID); err != nil {
		return err
	}
	if _, err := validateExistingFilePath(c.abs, &c.fileID); err != nil {
		return err
	}
	return nil
}

func (c *verifiedExistingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c.mu.Lock()
	isInitial := !c.initialDone
	pinnedDir := c.pinnedDir
	pinnedHandle := c.pinnedHandle
	c.mu.Unlock()

	var extraDir *os.File
	var extraHandle *pinnedBookHandle
	closeExtra := func() {
		if extraHandle != nil {
			extraHandle.retire()
			extraHandle = nil
		}
		if extraDir != nil {
			_ = extraDir.Close()
			extraDir = nil
		}
	}
	defer closeExtra()

	if !isInitial || pinnedDir == nil || pinnedHandle == nil {
		var err error
		extraDir, extraHandle, _, _, err = openPinnedExisting(c.abs, &c.dirID, &c.fileID)
		if err != nil {
			return nil, err
		}
		pinnedDir = extraDir
		pinnedHandle = extraHandle
	}

	excludeFD := pinnedHandle.fd

	if err := acquireBookOpenSlot(ctx, c.fileID); err != nil {
		return nil, err
	}
	closerSlotTransferred := false
	defer func() {
		if !closerSlotTransferred {
			releaseBookOpenSlot(c.fileID)
		}
	}()

	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if hook := afterOpenExistingSQLiteOpen; hook != nil {
		hook(c.abs)
	}

	connID, connIDKnown, err := verifySQLiteConnIdentityDetailed(conn, c.fileID, excludeFD, false)
	if err != nil {
		closerSlotTransferred = true
		if connIDKnown {
			retireBookCloserWithSlot(conn, connID, c.fileID)
		} else {
			retireUnknownBookCloserWithSlot(conn, c.fileID)
		}
		return nil, err
	}
	if err := c.verifyPostOpen(pinnedDir, pinnedHandle); err != nil {
		closerSlotTransferred = true
		retireBookCloserWithSlot(conn, c.fileID, c.fileID)
		return nil, err
	}
	closeExtra()

	execer, ok := conn.(driver.ExecerContext)
	if !ok {
		closerSlotTransferred = true
		retireBookCloserWithSlot(conn, c.fileID, c.fileID)
		return nil, errors.New("sqlite driver missing ExecerContext")
	}
	for _, pragma := range []string{`PRAGMA busy_timeout=10000`, `PRAGMA synchronous=FULL`} {
		if _, err := execer.ExecContext(ctx, pragma, nil); err != nil {
			closerSlotTransferred = true
			retireBookCloserWithSlot(conn, c.fileID, c.fileID)
			return nil, err
		}
	}

	c.mu.Lock()
	c.initialDone = true
	c.mu.Unlock()
	return conn, nil
}

func ensureBookObjects(db *sql.DB) error {
	if _, e := db.Exec(`CREATE INDEX IF NOT EXISTS wake ON book_events(seq) WHERE event_kind NOT IN ('dispatch','heartbeat','sample','cursor','delivery');
 CREATE TRIGGER IF NOT EXISTS sequential BEFORE INSERT ON book_events WHEN NEW.seq != COALESCE((SELECT max(seq)+1 FROM book_events),1) OR NEW.ts<=COALESCE((SELECT max(ts) FROM book_events),0) OR NEW.sha256_prev!=COALESCE((SELECT sha256 FROM book_events ORDER BY seq DESC LIMIT 1),'') BEGIN SELECT RAISE(ABORT,'non-sequential'); END;
 CREATE TRIGGER IF NOT EXISTS immutable BEFORE UPDATE ON book_events BEGIN SELECT RAISE(ABORT,'immutable'); END;
 CREATE TRIGGER IF NOT EXISTS permanent BEFORE DELETE ON book_events BEGIN SELECT RAISE(ABORT,'immutable'); END;`); e != nil {
		return e
	}
	for view, key := range map[string]string{"runs": "Runs", "check_files": "Checks", "machine_samples": "Samples", "queue_snapshots": "Queues"} {
		if _, e := db.Exec(fmt.Sprintf(`CREATE VIEW IF NOT EXISTS %s AS SELECT seq,ts,j.key AS id,j.value AS fact FROM book_events,json_each(CAST(payload_json AS TEXT),'$.%s') j`, view, key)); e != nil {
			return e
		}
	}
	_, e := db.Exec(`CREATE VIEW IF NOT EXISTS queue_deviations AS SELECT * FROM queue_snapshots WHERE fact->>'Chosen' != fact->>'Expected'`)
	return e
}

func Open(path string) (*Book, error) {
	abs, e := filepath.Abs(path)
	if e != nil {
		return nil, e
	}
	dir := filepath.Dir(abs)
	if e = os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	dirID, e := validateExistingDirPath(dir, nil)
	if e != nil {
		return nil, e
	}

	var fileID fileIdentity
	var createdFile *os.File
	if f, err := os.Lstat(abs); err == nil {
		if f.Mode() != 0600 {
			return nil, errors.New("unsafe database")
		}
		id, ok := fileIdentityFromInfo(f)
		nlink, nlinkOK := fileNlinkFromInfo(f)
		if !ok || !nlinkOK || nlink != 1 {
			return nil, errors.New("unsafe database")
		}
		fileID = id
	} else if errors.Is(err, os.ErrNotExist) {
		cf, ce := os.OpenFile(abs, os.O_CREATE|os.O_EXCL|os.O_RDWR|unix.O_CLOEXEC, 0600)
		if ce == nil {
			var fst unix.Stat_t
			if fstatBookFD(int(cf.Fd()), &fst) != nil {
				retireUnknownBookFDDirect(cf)
				return nil, errors.New("unsafe database")
			}
			id := fileIdentity{dev: uint64(fst.Dev), ino: uint64(fst.Ino)}
			if fst.Mode&unix.S_IFMT != unix.S_IFREG || fst.Mode&0o7777 != 0o600 || fst.Nlink != 1 {
				retirePinnedBookFile(cf, id)
				return nil, errors.New("unsafe database")
			}
			fileID = id
			createdFile = cf
		} else if !errors.Is(ce, os.ErrExist) {
			return nil, ce
		} else {
			id, ve := validateExistingFilePathAllowEmpty(abs, nil, true)
			if ve != nil {
				return nil, errors.New("unsafe database")
			}
			fileID = id
		}
	} else {
		return nil, err
	}

	acquireBookFDRef(fileID)
	tracked := true
	var db *sql.DB
	dbOpenedConn := false
	retireCreated := func() {
		if createdFile != nil {
			retirePinnedBookFile(createdFile, fileID)
			createdFile = nil
		}
	}
	defer func() {
		if tracked {
			if db != nil {
				if dbOpenedConn {
					retireBookCloser(db, fileID)
				} else {
					_ = db.Close()
				}
			}
			retireCreated()
			releaseBookFDRef(fileID)
		} else {
			retireCreated()
		}
	}()

	if hook := beforeOpenSQLite; hook != nil {
		hook(abs)
	}
	uri := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=rw&_txlock=immediate&vfs=unix"}
	db, e = openBookSQLite(uri.String())
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(0)
	db.SetConnMaxLifetime(0)

	excludeFD := -1
	if createdFile != nil {
		excludeFD = int(createdFile.Fd())
	}
	connOpened, connID, connIDKnown, e := verifyOpenBookConn(db, dir, abs, dirID, fileID, excludeFD)
	if e != nil {
		if connOpened {
			badDB := db
			db = nil
			if connIDKnown {
				retireBookCloser(badDB, connID)
			} else {
				retireUnknownBookCloser(badDB)
			}
		}
		return nil, e
	}
	dbOpenedConn = true
	retireCreated()

	for _, pragma := range []string{`PRAGMA busy_timeout=10000`, `PRAGMA synchronous=FULL`} {
		if _, e = db.Exec(pragma); e != nil {
			return nil, e
		}
	}
	var mode string
	if e = db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); e != nil {
		return nil, e
	}
	if !strings.EqualFold(mode, "wal") {
		if _, e = db.Exec(`PRAGMA journal_mode=WAL`); e != nil {
			return nil, e
		}
	}
	if _, e = db.Exec(`CREATE TABLE IF NOT EXISTS book_events(seq INTEGER PRIMARY KEY,ts INTEGER NOT NULL UNIQUE,entity_type TEXT NOT NULL,entity_id TEXT NOT NULL,event_kind TEXT NOT NULL,payload_json BLOB NOT NULL,sha256_prev TEXT NOT NULL,sha256 TEXT NOT NULL);`); e != nil {
		return nil, e
	}
	if e = ensureBookObjects(db); e != nil {
		return nil, e
	}
	b := &Book{db: db, path: abs, fileID: fileID, tracked: true}
	tracked = false
	return b, nil
}

// OpenExisting opens an already initialized Book read-write without ever
// creating its parent directory, database file, or book_events table.
func OpenExisting(path string) (*Book, error) {
	if path == "" {
		return nil, errors.New("existing book database required")
	}
	abs, e := filepath.Abs(path)
	if e != nil {
		return nil, e
	}
	dirFile, pinnedHandle, dirID, fileID, e := openPinnedExisting(abs, nil, nil)
	if e != nil {
		return nil, e
	}
	acquireBookFDRef(fileID)
	tracked := true
	var db *sql.DB
	dbOpenedConn := false

	retirePinned := func() {
		if pinnedHandle != nil {
			pinnedHandle.retire()
			pinnedHandle = nil
		}
		if dirFile != nil {
			_ = dirFile.Close()
			dirFile = nil
		}
	}
	defer func() {
		if tracked {
			if db != nil {
				if dbOpenedConn {
					retireBookCloser(db, fileID)
				} else {
					_ = db.Close()
				}
			}
			retirePinned()
			releaseBookFDRef(fileID)
		} else {
			retirePinned()
		}
	}()

	if hook := beforeOpenExistingSQLite; hook != nil {
		hook(abs)
	}
	uri := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=rw&_txlock=immediate&vfs=unix"}
	baseConn, e := sqlite.NewConnector(uri.String())
	if e != nil {
		return nil, e
	}
	connector := &verifiedExistingConnector{
		base:         baseConn,
		dir:          filepath.Dir(abs),
		abs:          abs,
		dirID:        dirID,
		fileID:       fileID,
		pinnedDir:    dirFile,
		pinnedHandle: pinnedHandle,
	}
	db = sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(0)
	db.SetConnMaxLifetime(0)

	sqlConn, e := db.Conn(context.Background())
	if e != nil {
		return nil, e
	}
	dbOpenedConn = true
	_ = sqlConn.Close()

	// Release validation descriptors now that SQLite's connection is bound
	// directly to the verified file identity.
	connector.mu.Lock()
	connector.pinnedDir = nil
	connector.pinnedHandle = nil
	connector.mu.Unlock()
	retirePinned()

	var table string
	if e = db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='book_events'`).Scan(&table); e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			return nil, errors.New("uninitialized book database")
		}
		return nil, e
	}
	rows, e := db.Query(`SELECT seq,ts,entity_type,entity_id,event_kind,payload_json,sha256_prev,sha256 FROM book_events LIMIT 0`)
	if e != nil {
		return nil, e
	}
	rows.Close()
	var mode string
	if e = db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); e != nil {
		return nil, e
	}
	if !strings.EqualFold(mode, "wal") {
		if _, e = db.Exec(`PRAGMA journal_mode=WAL`); e != nil {
			return nil, e
		}
	}
	if e = ensureBookObjects(db); e != nil {
		return nil, e
	}
	b := &Book{db: db, path: abs, fileID: fileID, tracked: true}
	tracked = false
	return b, nil
}
func (b *Book) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		b.eventsDBMu.Lock()
		b.eventsClosed = true
		if b.eventsCancel != nil {
			b.eventsCancel()
		}
		edb := b.eventsDB
		b.eventsDB = nil
		b.eventsDBMu.Unlock()

		// No new Add is possible. Wait for rollback and Conn.Close before
		// shutting either pool or surrendering the inode reference.
		b.eventsWG.Wait()
		if b.db != nil {
			_ = b.db.Close()
		}
		if edb != nil {
			_ = edb.Close() // eventsDriverConn.Close retires the physical handle
		}
		if b.tracked {
			releaseBookFDRef(b.fileID)
		}
	})
}

type query interface {
	Query(string, ...any) (*sql.Rows, error)
}

func digest(seq int, m Mark, typ, prev string, p []byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d:%d:%q:%q:%q:%s:", seq, m.At, typ, m.ID, m.Kind, prev)
	h.Write(p)
	return fmt.Sprintf("%x", h.Sum(nil))
}
func (b *Book) replay(db query, at int64) (s State, head string, err error) {
	var last int64
	if at == 0 {
		r, e := db.Query(`PRAGMA schema_version`)
		if e != nil {
			return s, "", e
		}
		var schema int
		if !r.Next() || r.Scan(&schema) != nil {
			r.Close()
			return s, "", ErrDenied
		}
		r.Close()
		if b.schema == schema {
			s = b.live
			head = b.head
		}
		b.schema = schema
		b.live = State{}
		b.head = ""
		last = s.Last
	}
	rows, e := db.Query(`SELECT * FROM book_events WHERE seq>? AND (?=0 OR ts<=?) ORDER BY seq`, s.Seq, at, at)
	if e != nil {
		return s, "", e
	}
	defer rows.Close()
	for rows.Next() {
		var seq int
		var m Mark
		var typ, prev, hash string
		var p []byte
		if e = rows.Scan(&seq, &m.At, &typ, &m.ID, &m.Kind, &p, &prev, &hash); e != nil {
			return s, "", e
		}
		if seq != s.Seq+1 || m.At <= last || prev != head || digest(seq, m, typ, prev, p) != hash {
			return State{}, "", errors.New("broken book chain")
		}
		raw, patch, e := decodePatch(p)
		if e != nil {
			return State{}, "", e
		}
		for _, id := range slices.Sorted(maps.Keys(patch.Tasks)) {
			t := patch.Tasks[id]
			if s.Tasks[id].Status != t.Status {
				s.Changes = append(s.Changes, Transition{id, t.Status, m.At})
			}
		}
		if e = applyPatch(&s, patch); e != nil {
			return State{}, "", e
		}
		// History is the scrubber index, not the event count. Keep the first and
		// latest instant and semantic changes, not every idle poll or heartbeat.
		if s.transient && len(s.History) > 1 {
			s.History = s.History[:len(s.History)-1]
		}
		s.transient = false
		if typ == "book.Sample" || typ == "book.Queue" && m.Kind == "dispatch" || m.Kind == "heartbeat" || m.Kind == "cursor" || m.Kind == "delivery" {
			if len(raw) == 1 {
				for k := range raw {
					s.transient = k == "Samples" || k == "Queues" || k == "Signals" || k == "Leases"
				}
			}
		}
		s.Seq = seq
		s.Last = m.At
		s.History = append(s.History, m)
		last = m.At
		head = hash
		if seq%256 == 0 {
			trim(s, last)
		}
	}
	if rows.Err() != nil {
		return State{}, "", rows.Err()
	}
	trim(s, last)
	if at == 0 {
		b.live = s
		b.head = head
		s = cloneState(s)
	}
	return s, head, nil
}
func decodePatch(p []byte) (map[string]json.RawMessage, State, error) {
	var raw map[string]json.RawMessage
	if e := json.Unmarshal(p, &raw); e != nil {
		return nil, State{}, e
	}
	if raw == nil {
		return nil, State{}, errors.New("invalid book event payload")
	}
	for _, v := range raw {
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return nil, State{}, ErrDenied
		}
	}
	var patch State
	if e := json.Unmarshal(p, &patch); e != nil {
		return nil, State{}, e
	}
	return raw, patch, nil
}
func applyPatch(s *State, patch State) error {
	return applyPatchWithReviewValidator(s, patch, validateSpecReview)
}

func applyPatchWithReviewValidator(s *State, patch State, validReview func(State, SpecReview) bool) error {
	for id, v := range patch.Projects {
		put(&s.Projects, id, v)
	}
	for id, v := range patch.Requests {
		put(&s.Requests, id, v)
	}
	for id, v := range patch.Tasks {
		put(&s.Tasks, id, cloneTask(v))
	}
	for id, v := range patch.Words {
		put(&s.Words, id, v)
	}
	for id, v := range patch.Questions {
		put(&s.Questions, id, cloneQuestion(v))
	}
	for id, v := range patch.Runs {
		put(&s.Runs, id, v)
	}
	for id, v := range patch.Checks {
		put(&s.Checks, id, v)
	}
	for id, v := range patch.Samples {
		put(&s.Samples, id, cloneSample(v))
	}
	for id, v := range patch.Queues {
		put(&s.Queues, id, cloneQueue(v))
	}
	for id, v := range patch.Leases {
		put(&s.Leases, id, cloneLease(v))
	}
	for id, v := range patch.Proofs {
		put(&s.Proofs, id, v)
	}
	for _, id := range slices.Sorted(maps.Keys(patch.Decisions)) {
		d := patch.Decisions[id]
		if id == "" || d.ID != id || s.Decisions[id].ID != "" {
			return ErrDenied
		}
		put(&s.Decisions, id, d)
	}
	for _, id := range slices.Sorted(maps.Keys(patch.Signals)) {
		sig := patch.Signals[id]
		if isReservedDecisionSignal(id, sig) {
			if sig.ID != id || !validateReservedDecisionSignal(*s, sig) {
				return ErrDenied
			}
		}
		put(&s.Signals, id, sig)
	}
	if len(patch.SpecReviews) > 0 {
		ids, ok := sortedSpecReviewIDs(patch.SpecReviews)
		if !ok {
			return ErrDenied
		}
		for _, id := range ids {
			sr := patch.SpecReviews[id]
			if sr.ID != id || !validReview(*s, sr) {
				return ErrDenied
			}
			put(&s.SpecReviews, id, cloneSpecReview(sr))
		}
	}
	return nil
}
func trim(s State, last int64) {
	hosts := map[string]int64{}
	for _, v := range s.Samples {
		hosts[v.Machine] = max(hosts[v.Machine], v.At)
	}
	for id, v := range s.Samples {
		if v.At < last-600000 && v.At < hosts[v.Machine] {
			delete(s.Samples, id)
		}
	}
	var latest int64
	for _, q := range s.Queues {
		latest = max(latest, q.At)
	}
	for id, q := range s.Queues {
		if q.At < latest && q.Expected == q.Chosen {
			delete(s.Queues, id)
		}
	}
}
func (b *Book) Watermark() (int, error) {
	var n int
	err := b.db.QueryRow(`SELECT coalesce(max(seq),0) FROM book_events WHERE event_kind NOT IN ('dispatch','heartbeat','sample','cursor','delivery')`).Scan(&n)
	return n, err
}
func (b *Book) Count() (int, error) {
	var n int
	e := b.db.QueryRow("SELECT coalesce(max(seq),0) FROM book_events").Scan(&n)
	return n, e
}
func (b *Book) View(at int64) (State, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, _, e := b.replay(b.db, at)
	return s, e
}
func (b *Book) Change(at int64, kind string, fn func(*Tx) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, e := b.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	s, prev, e := b.replay(tx, 0)
	if e != nil {
		return e
	}
	n := s.Seq
	if at == 0 {
		at = time.Now().UnixMilli()
	}
	if n > 0 {
		at = max(at, s.Last+1)
	}
	x := &Tx{State: s, At: at}
	if e = fn(x); e != nil || x.typ == "" {
		return e
	}
	if x.invalid {
		return ErrDenied
	}
	p, e := json.Marshal(x.patch)
	if e != nil {
		return e
	}
	_, patch, e := decodePatch(p)
	if e != nil {
		return e
	}
	pre := cloneState(b.live)
	// Revalidate the serialized facts in replay order against the actual event
	// timestamp, independent of any changes the callback made to x.State or x.At.
	if e = applyPatchWithReviewValidator(&pre, patch, func(s State, sr SpecReview) bool {
		return validateSpecReviewWrite(s, sr, at)
	}); e != nil {
		return e
	}
	m := Mark{at, kind, x.id}
	_, e = tx.Exec(`INSERT INTO book_events VALUES(?,?,?,?,?,?,?,?)`, n+1, at, x.typ, x.id, kind, p, prev, digest(n+1, m, x.typ, prev, p))
	if e != nil {
		return e
	}
	return tx.Commit()
}
