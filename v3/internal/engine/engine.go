// Package engine is shared by the opt-in controller and isolated integration tests.
package engine

import (
	"cmp"
	"context"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/specreview"
	"df3/internal/verify"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Policy struct {
	RoleProviders   map[string][]string `yaml:"role_providers"`
	BillingModes    map[string]string   `yaml:"billing_modes"`
	ScopeMode       string              `yaml:"scope_mode"`
	L1Cmd           string              `yaml:"l1_cmd"`
	L3Cmd           string              `yaml:"l3_cmd"`
	CheckSeconds    int                 `yaml:"check_timeout_seconds"`
	Artifacts       string              `yaml:"artifacts"`
	PreviewBase     string              `yaml:"preview_base"`
	Stage3CutoverAt int64               `yaml:"stage3_cutover_at"`

	PublishLocked       bool     `yaml:"publish_locked"`
	ReleaseBinding      string   `yaml:"release_binding"`
	SmokeCmd            string   `yaml:"smoke_cmd"`
	SmokeTimeoutSeconds int      `yaml:"smoke_timeout_seconds"`
	VerifyRemote        bool     `yaml:"verify_remote"`
	LocalMerge          bool     `yaml:"local_merge"`
	Scope               []string `yaml:"-"`
	Space               string   `yaml:"-"`
	DefaultProfile      string   `yaml:"default_profile"`
	AgyMode             string   `yaml:"agy_mode"`
	AgyFallback         bool     `yaml:"agy_fallback"`
	CodexBackend        string   `yaml:"codex_backend"`
	Branch              string

	CallCosts                                                             map[string]int
	Project, Repo, Home, Root, Machine, LastVerified, KillFile, QuotaFile string
	Seats                                                                 []runtime.Seat
	Files                                                                 []verify.File
	Limits                                                                scheduler.Limits
	Publish, TrustCodex, Defaults                                         bool
	AllowTempStoreTest                                                    bool `yaml:"-"`
	CapMicro                                                              int
}
type Engine struct {
	globalStop string
	B          *book.Book
	Policy
	Adapter     runtime.Adapter
	Transport   release.Transport
	integration sync.Mutex
	register    sync.Mutex
	active      sync.Map
	sweep       sync.Mutex
	orphaned    map[string]takeover
	leaseClock  func() time.Time

	onAcceptWrite func() error // fault injection after staging acceptance, before commit
}

func (e *Engine) baseBranch() string {
	if e.Branch == "" {
		return "main"
	}
	return e.Branch
}

// CanExecuteCodeTask reports whether a code task satisfies the Stage 3 cutover gate.
// Legacy tasks (cutoverAt <= 0 or t.Created < cutoverAt) are allowed unless t.Stage3Required is set.
// Proof-validated recovery tasks inherit their failed parent release task's Stage 3 binding.
// Post-cutover tasks require either a valid latest-round passing SpecReview matching t.SpecReviewID,
// or an eligible FastTrack task (empty SpecPath, non-hardened profile, non-dual review mode).
func CanExecuteCodeTask(s book.State, t book.Task, cutoverAt int64) bool {
	if t.Role == "recovery" {
		// Cutover is evaluated on the reviewed release, not a newly minted
		// child or a child with its Stage3Required bit cleared.
		_, ok := release.PendingRecovery(s, t)
		return ok && CanExecuteCodeTask(s, s.Tasks[t.Parent], cutoverAt)
	}
	if !t.Stage3Required && (cutoverAt <= 0 || t.Created < cutoverAt) {
		return true
	}
	if t.FastTrack {
		if strings.TrimSpace(t.SpecPath) != "" || t.SpecReviewID != "" || t.ReviewMode == "dual" {
			return false
		}
		effProfile := t.Profile
		if effProfile == "" {
			effProfile = s.Projects[t.Project].DefaultProfile
		}
		effProfile = book.EffectiveProfile(effProfile)
		return effProfile != "" && effProfile != book.ProfileHardened
	}
	if t.SpecReviewID == "" {
		return false
	}
	sr, ok := s.SpecReviews[t.SpecReviewID]
	if !ok || sr.ID == "" || sr.ID != t.SpecReviewID {
		return false
	}
	if sr.Project != t.Project {
		return false
	}
	if sr.CaseID == "" || sr.Round < 1 {
		return false
	}
	if sr.Status != "pass" || sr.OpenFindings != 0 {
		return false
	}
	for _, f := range sr.Findings {
		if f.Status == "open" || f.Status == "still_open" {
			return false
		}
	}
	for _, other := range s.SpecReviews {
		if other.CaseID == sr.CaseID && other.Round > sr.Round {
			return false
		}
	}
	if t.SpecPath != "" && sr.SpecPath != t.SpecPath {
		return false
	}
	if t.Profile != "" && sr.Profile != "" && t.Profile != sr.Profile {
		return false
	}
	return true
}

func (e *Engine) isPostCutover(t book.Task) bool {
	return t.Stage3Required || (e.Stage3CutoverAt > 0 && t.Created >= e.Stage3CutoverAt)
}

var (
	bindingID    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	coreName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
	smokeActions = map[string]string{
		"darkfactory": "factory-live", "agent-catalog": "catalog-read",
		"bsu-cabinet-skill": "cabinet-read", "lh-interview-coach": "coach-read",
		"hilbert-agent": "hilbert-read", "music-restoration": "audio-read",
		"autoresearcher": "research-read", "armwrestling-world-model": "model-read",
	}
	errPublication = fault.New("PROJECT_PUBLISH", "Use a strict, unlocked native enrollment with a pinned baseline, smoke action and verified remote")
)

func (p Policy) PrivateOnly() bool {
	return p.Project == "personal-intel" || p.Project == "optimization" || p.Project == "moml-course"
}

func (p Policy) IsolatedCore(machine string) bool {
	return coreName.MatchString(p.Machine) && coreName.MatchString(machine) &&
		!strings.EqualFold(machine, p.Machine) && !strings.EqualFold(machine, "local") && !strings.EqualFold(machine, "localhost")
}

// ValidatePublication has no side effects. Apply it both before resolving any
// private tools and at engine admission, independently of the YAML decoder.
func (p Policy) ValidatePublication() error {
	if p.LocalMerge && (p.PublishLocked || !release.Allowed(p.Project)) {
		return fault.New("PROJECT_LOCAL_MERGE", "Local merge is forbidden for locked or unenrolled projects")
	}
	if p.PrivateOnly() && !p.PublishLocked || p.PublishLocked && (p.Publish || p.ScopeMode != "strict") {
		return errPublication
	}
	if !p.Publish {
		if p.ReleaseBinding != "" || p.SmokeCmd != "" || p.SmokeTimeoutSeconds != 0 || p.VerifyRemote {
			return errPublication
		}
		return nil
	}
	branch := "main"
	if p.Project == "music-restoration" {
		branch = "master"
	}
	if !release.Allowed(p.Project) || p.LocalMerge || p.ScopeMode != "strict" || p.Branch != branch ||
		!release.SHA.MatchString(p.LastVerified) || !bindingID.MatchString(p.ReleaseBinding) || !p.VerifyRemote ||
		p.SmokeCmd == "" || p.SmokeCmd != smokeActions[p.Project] || p.SmokeTimeoutSeconds < 1 || p.SmokeTimeoutSeconds > 300 {
		return errPublication
	}
	return nil
}

func (e *Engine) validatePublication() error {
	p := e.Policy
	if p.Publish {
		switch tr := e.Transport.(type) {
		case release.Pipeline:
			g, ok := e.Adapter.(runtime.Gateway)
			if !ok || g.ExternalIsolation || g.Interactive == nil || !p.IsolatedCore(g.Interactive.Machine) ||
				tr.Native != (release.Native{Remote: tr.Binding.Remote, AskPass: tr.AskPass}) ||
				!filepath.IsAbs(tr.AskPass) || filepath.Clean(tr.AskPass) != tr.AskPass || strings.HasPrefix(tr.AskPass, p.Repo+"/") ||
				tr.BindPublication(p.Project, p.Repo, p.Branch) == nil {
				return errPublication
			}
			for _, machine := range g.Interactive.Machines {
				if machine != g.Interactive.Machine {
					return errPublication
				}
			}
		case interface{ publicationPolicy(Policy) Policy }:
			// Only package-local, in-process transports can supply their own
			// enrollment. A generic stage hook cannot opt into publication.
			p = tr.publicationPolicy(p)
		default:
			return errPublication
		}
	}
	return p.ValidatePublication()
}

func (e *Engine) Validate() error {
	if err := e.validatePublication(); err != nil {
		return err
	}
	// openSite calls Validate before enroll changes Project.Push. In particular
	// a legacy quick docs proof can be Green only under local-only policy.
	if e.Publish && e.B != nil {
		s, err := e.B.View(0)
		if err != nil {
			return err
		}
		project := s.Projects[e.Project]
		project.Push = true
		s.Projects = maps.Clone(s.Projects)
		if project.ID != "" {
			s.Projects[e.Project] = project
		}
		for _, p := range s.Proofs {
			if s.Tasks[p.Task].Project == e.Project && !release.Green(s, p) {
				return fault.New("RELEASE_PROOF_DRIFT", "Keep publication disabled: an earlier acceptance would not be Green under this enrollment")
			}
		}
	}
	if (len(e.Files) == 0) == (e.L1Cmd == "") {
		return fault.New("L1_CONFIG", "Configure either files or l1_cmd for the project")
	}
	seen := map[string]bool{}
	for _, f := range e.Files {
		if !slices.Contains([]string{"go", "node", "pytest", "playwright"}, f.Kind) || !filepath.IsLocal(f.Path) || strings.HasPrefix(f.Path, "-") || !book.Clean(f.Path) || seen[filepath.Clean(f.Path)] {
			return fault.New("L1_FILES", "Use distinct relative test files with go, node, pytest or playwright")
		}
		seen[filepath.Clean(f.Path)] = true
	}
	if e.CheckSeconds < 0 || e.CheckSeconds > 86400 || e.ScopeMode != "" && e.ScopeMode != "warn" && e.ScopeMode != "strict" {
		return fault.New("CHECK_CONFIG", "Use a 1 to 86400 second check timeout and scope_mode strict or warn")
	}
	if !runtime.ValidAgyMode(e.AgyMode) {
		return fault.New("AGY_MODE", "Use interactive_persist or headless_persist for agy_mode")
	}
	if !runtime.ValidCodexBackend(e.CodexBackend) {
		return fault.New("CODEX_BACKEND", "Use codex, pi or auto for codex_backend")
	}
	if e.DefaultProfile != "" && !book.ValidProfile(e.DefaultProfile) {
		return fault.New("PROJECT_PROFILE", "Use quick, feature, hardened or research for default_profile")
	}
	if e.PreviewBase != "" && !allowedPreview(e.PreviewBase, e.PreviewBase) {
		return fault.New("L3_BASE", "Set a credential-free HTTPS preview_base")
	}
	if e.Artifacts != "" {
		if real, err := filepath.EvalSymlinks(e.Artifacts); err != nil || real != e.Artifacts || !filepath.IsAbs(real) || strings.HasPrefix(real, e.Repo+"/") || real == e.Repo {
			return fault.New("L3_ROOT", "Use an existing absolute artifacts directory outside the repository")
		}
	}
	if e.L1Cmd != "" && !book.Clean(e.L1Cmd) || e.L3Cmd != "" && !book.Clean(e.L3Cmd) {
		return fault.New("CHECK_PRIVATE", "Use nonempty trusted commands without credentials")
	}

	if e.baseBranch() != "main" && e.baseBranch() != "master" {
		return fault.New("PROJECT_BRANCH", "Set branch to main or master")
	}
	if len(e.Seats) == 0 || e.Adapter == nil || e.CapMicro < 0 || e.Limits.Slots < 1 || e.Limits.SlotMiB < 1 || e.Project == "" || e.Machine == "" {
		return fault.New("PROJECT_POLICY", "Check project, machine, seats, runner, cost cap, slots and memory per slot")
	}
	for role, providers := range e.RoleProviders {
		if len(providers) == 0 {
			return fault.New("ROLE_POOL", "Each restricted role needs at least one provider")
		}
		for _, p := range providers {
			if role == "check" || !slices.ContainsFunc(e.Seats, func(s runtime.Seat) bool { return runtime.MatchesRoleEntry(s, p) && s.Eligible(role) }) {
				return fault.New("ROLE_POOL", "Role provider must match an enrolled eligible seat")
			}
		}
	}
	for _, s := range e.Seats {
		if !s.Valid() {
			return fault.New("PROJECT_MODEL", "Use an eligible provider, family and active model from the enrolled pool")
		}
	}
	for id, mode := range e.BillingModes {
		if !slices.ContainsFunc(e.Seats, func(s runtime.Seat) bool { return key(s) == id }) || !validBillingMode(id, mode) {
			return fault.New("BILLING_MODE", "Use exact enrolled seat IDs and subscription, metered or eligible free billing modes")
		}
		if !validBound(mode, e.CallCosts[id]) {
			return errCostCap
		}
	}
	for _, bound := range e.CallCosts {
		if bound < 0 || bound > e.CapMicro {
			return errCostCap
		}
	}
	for i, dir := range []string{e.Home, e.Repo, e.Root} {
		real, err := filepath.EvalSymlinks(dir)
		st, statErr := os.Stat(dir)
		if err != nil || statErr != nil || !st.IsDir() || dir != real || !filepath.IsAbs(dir) {
			return fault.New("PROJECT_DIRECTORY", "Use an existing absolute directory without symlinks for "+[]string{"home", "repo", "root"}[i])
		}
	}
	return nil
}
func (e *Engine) pool(role string) []runtime.Seat {
	providers := e.RoleProviders[role]
	if role == "spec_critic" && len(providers) == 0 {
		providers = e.RoleProviders["critic"]
	}
	seats := slices.DeleteFunc(slices.Clone(e.Seats), func(s runtime.Seat) bool {
		return !s.Eligible(role) || len(providers) > 0 && !slices.ContainsFunc(providers, func(entry string) bool {
			return runtime.MatchesRoleEntry(s, entry)
		})
	})
	if role == "spec_critic" && len(seats) == 0 {
		return e.pool("critic")
	}
	return seats
}
func (e *Engine) stopped() bool {
	if stopped(e.globalStop) {
		return true
	}
	if e.KillFile != "" {
		if _, err := os.Stat(e.KillFile); !os.IsNotExist(err) {
			return true
		}
	}
	return e.Limits.Killed
}
func (e *Engine) intake() error {
	if err := e.Validate(); err != nil {
		return err
	}
	main, err := runtime.Git(e.Repo, "rev-parse", "refs/heads/"+e.baseBranch())
	if err != nil {
		return err
	}
	return e.B.Change(0, "tick", func(x *book.Tx) error {
		if e.Defaults {
			if err := x.Defaults(e.Project); err != nil {
				return err
			}
		}
		for _, k := range slices.Sorted(maps.Keys(x.Requests)) {
			r := x.Requests[k]
			if r.Project == e.Project && r.Status == "intake" && r.Source != "board" {
				spec, ok := book.LookupProfile(r.Profile)
				if !ok {
					return fault.New("TASK_PROFILE", "Request carries an unknown execution profile")
				}
				probe := book.Task{Project: r.Project, Request: r.ID, Profile: spec.Name, Created: max(r.Created, x.At)}
				if !CanExecuteCodeTask(x.State, probe, e.Stage3CutoverAt) {
					r.Status = "waiting_spec_review"
					x.Put(r)
					continue
				}
				id := fmt.Sprintf("T%02d", len(x.Tasks)+1)
				if spec.SkipPlan {
					role := "worker"
					if e.Publish {
						role = "release"
					}
					pref := ""
					if e.hasWorkerSeat(spec.PreferredWorker) {
						pref = spec.PreferredWorker
					}
					x.Put(book.Task{ID: id, Request: r.ID, Project: r.Project, Profile: spec.Name, Preferred: pref, Title: r.Title, Priority: r.Priority, Role: role, Status: "queued", Created: x.At, Branch: "df/" + id, Effort: spec.WorkerEffort, Max: spec.MaxRework, SHA: main, Release: "unverified"})
					r.Status = "active"
				} else {
					x.Put(book.Task{ID: id, Request: r.ID, Project: r.Project, Profile: spec.Name, Title: r.Title, Priority: r.Priority, Role: "teamlead", Status: "queued", Created: x.At, Branch: "df/" + id, Effort: "high", Max: spec.MaxRework, SHA: main, Release: "not_required"})
					r.Status = "planning"
				}
				x.Put(r)
			}
		}
		return nil
	})
}

// limits copies the configured policy and binds it to this Book's canonical
// directory, so in-process task holds cannot cross independent Books.
func (e *Engine) limits() scheduler.Limits {
	l := e.Limits
	if dir, err := e.B.PinnedDir(); err == nil {
		l.BookDir = dir
	}
	return l
}
func (e *Engine) dispatch(free int, launch func(book.Lease)) error {
	err := e.intake()
	if err != nil {
		return err
	}
	limits := e.limits()
	limits.FreeMiB = free
	limits.Killed = e.stopped()
	limits.Quota = e.quota()
	limits.Stage3Ready = func(s book.State, t book.Task) bool {
		if t.Project != e.Project {
			return CanExecuteCodeTask(s, t, 0)
		}
		return CanExecuteCodeTask(s, t, e.Stage3CutoverAt)
	}
	for range limits.Slots {
		var l book.Lease
		err = e.B.Change(0, "dispatch", func(x *book.Tx) error {
			var err error
			l, err = scheduler.TickProject(x, limits, e.Project)
			return err
		})
		if err != nil {
			return err
		}
		if l.ID == "" {
			break
		}
		launch(l)
	}
	return nil
}
func (e *Engine) Tick(ctx context.Context) error {
	var wg sync.WaitGroup
	fail := make(chan error, 1)
	err := e.dispatch(e.Limits.FreeMiB, func(l book.Lease) {
		e.active.Store(l.Token, true)
		wg.Go(func() {
			defer e.active.Delete(l.Token)
			if err := e.work(ctx, l); err != nil {
				select {
				case fail <- err:
				default:
				}
			}
		})
	})
	wg.Wait()
	close(fail)
	return errors.Join(err, <-fail)
}

type attempt struct {
	*Engine
	lease            leaseGuard
	l                book.Lease
	ctx              context.Context
	t                book.Task
	request          book.Request
	main, base       string
	attemptID        string
	manifestSHA256   string
	specSnapshotPath string
	planSnapshotPath string
	workerEvidence   string
	reviewDiff       string
	excluded         []string
	headlessRotated  bool
	costStop         atomic.Bool // a sibling finding or optional Simplify skip cannot override a budget stop
	holdBook         string
	held             bool
}

func (a *attempt) change(kind string, finish bool, fn func(*book.Tx) error) error {
	g := &a.lease
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := a.local(); err != nil {
		return err
	}
	if finish && g.calls != 0 {
		return book.ErrDenied // do not release a checkout beneath a running call
	}
	var next book.Lease
	err := a.B.Change(0, kind, func(x *book.Tx) error {
		// This comparison belongs inside the writer transaction, before any
		// callback (including a rollback or merge). Local time is not authority.
		if a.l.ID != a.t.ID || a.l.Token != x.Leases[a.t.ID].Token {
			return g.lose(book.ErrDenied)
		}
		v := x.Leases[a.l.ID]
		if err := a.checkBinding(v); err != nil {
			return err
		}
		if g.cancel == nil && v.Until <= x.At {
			return g.lose(book.ErrDenied)
		}
		// Re-read both ends of the grant before writing the prepared tree or
		// crossing the integration fence. Do not overwrite a changed ticket.
		if a.t.Role == "recovery" && (kind == "prepared" || kind == "releasing") {
			if a.base != a.verifiedBase(x.State) || !a.recoveryBase(x.State, a.main) {
				return book.ErrDenied
			}
		}
		if finish {
			v.Token, v.Until = "", 0
			x.Put(v)
		} else if (kind == "releasing" || kind == "release_fence") && g.cancel != nil && v.Until < g.deadline.UnixMilli() {
			// Pipeline also checks the durable deadline. Checkpoint an already
			// renewed grant at effect boundaries, never renew from a Book row.
			v.Until = g.deadline.UnixMilli()
			x.Put(v)
		}
		if err := fn(x); err != nil {
			return err
		}
		if kind == "accepted" && a.onAcceptWrite != nil {
			if err := a.onAcceptWrite(); err != nil {
				return err
			}
		}
		next = x.Leases[a.l.ID]
		if next.Token != v.Token {
			return g.lose(book.ErrDenied)
		}
		return a.local()
	})
	if err == nil {
		g.bound = next
		if finish {
			// Release the writer pin as soon as the durable release commits;
			// teardown may still be waiting on the renewer goroutine.
			g.lose(context.Canceled)
			a.closePinLocked()
		}
	}
	return err
}
func (a *attempt) fence() error {
	return a.checkLease(false)
}
func (a *attempt) stop(kind, text string) error {
	return a.change("question", true, func(x *book.Tx) error { return x.Ask(x.Tasks[a.t.ID], kind, text, false) })
}
func (a *attempt) retry(text string) error {
	if a.t.Role == "recovery" {
		// Never replace the proof-bound feedback or start a rework chain.
		return a.stop("red_stop", "RECOVERY_FAILED · Проверки исправления не пройдены. Проверьте квитанции перед продолжением.")
	}
	kind := "rework"
	if a.t.Rework >= a.t.Max {
		kind = "question"
	}
	return a.change(kind, true, func(x *book.Tx) error {
		t := x.Tasks[a.t.ID]
		t.Feedback = text
		t.ResumeCheckSHA = ""
		if t.Simplification == "done" {
			// Rework supersedes this candidate, not the task's one-shot lock.
			skipSimplification(&t, "superseded_by_rework")
		}
		t.ReviewedSHA, t.RebasedFrom, t.RebasedReplayBase, t.DiffSHA256 = "", "", "", ""
		t.PendingMergeMain, t.PendingMergeBranch = "", ""
		if kind == "question" {
			return x.Ask(t, "decision", "REWORK_LIMIT · Исчерпаны возвраты. "+fault.Summary(text, 320)+" Дать ещё 2 попытки или остановить задачу?", false)
		}
		t.Status = "rework"
		t.Rework++
		if t.Returned == 0 {
			t.Returned = x.At
		}
		x.Put(t)
		return nil
	})
}
func (e *Engine) work(ctx context.Context, l book.Lease) error {
	project := l.Project
	if project == "" {
		project = e.Project
	}
	// Keep the scheduler from minting another grant for this task until work
	// has fully unwound. Reconcile independently observes the writer pin.
	bookDir, err := e.B.PinnedDir()
	if err != nil {
		return err
	}
	scheduler.HoldTask(bookDir, project, l.ID)
	defer scheduler.ReleaseTask(bookDir, project, l.ID)
	s, err := e.B.View(0)
	if err != nil {
		return err
	}
	t := s.Tasks[l.ID]
	a := attempt{Engine: e, ctx: ctx, l: l, t: t, request: s.Requests[t.Request], base: e.LastVerified, holdBook: bookDir}
	if err = a.own(s); err != nil {
		return err
	}
	defer a.keepAlive()()
	if err = a.execute(s); err != nil {
		if errors.Is(err, errPendingMerge) || errors.Is(err, errPendingRelease) {
			// Only Reconcile may resolve the durable intent. Keep the daemon alive
			// even if the Book is temporarily unable to release this lease.
			kind := "merge_pending"
			if errors.Is(err, errPendingRelease) {
				kind = "release_pending"
			}
			_ = a.change(kind, true, func(*book.Tx) error { return nil })
			return nil
		}
		if err == errQuota {
			return a.stop("auth", "QUOTA_EMPTY · Нет свежей квоты независимой семьи. Проверить подписки и повторить?")
		}
		return a.stop("red_stop", fault.Text(err, "TASK_"+strings.ToUpper(t.Role)+" · Проверьте SHA, область правок и последнюю попытку. Оставить на паузе?"))
	}
	return nil
}

var errQuota = errors.New("quota unavailable")

// Concurrent additions enumerate and modify the same Git worktree registry.
// Serialize that operation per repository. Each checkout runs independently.
func (a *attempt) registerTree(tree, main string) error {
	a.register.Lock()
	defer a.register.Unlock()
	if err := a.fence(); err != nil {
		return err
	}
	_, err := runtime.Git(a.Repo, "worktree", "add", "-b", a.t.Branch, tree, main)
	return err
}

// verifiedBase returns the last deployed B, not the checkout. For a d-fix
// these must remain different through review, confirmation and integration.
func (a *attempt) recoveryBase(s book.State, main string) bool {
	failed, ok := release.PendingRecovery(s, a.t)
	return ok && a.Publish && a.t.Project == a.Project && a.baseBranch() == failed.Branch &&
		a.base == failed.Base && main == a.t.PinnedMain && CanExecuteCodeTask(s, s.Tasks[a.t.Parent], a.Stage3CutoverAt)
}

func (a *attempt) prepare(s book.State) error {
	main, err := runtime.Git(a.Repo, "rev-parse", "refs/heads/"+a.baseBranch())
	if err != nil {
		return err
	}
	a.base = a.verifiedBase(s)
	if a.Publish && a.t.Role == "release" && a.base != main {
		// A sibling may have landed between work's snapshot and the ref read.
		// Wait for its receipt before treating the observed base as unverified.
		a.integration.Lock()
		main, err = runtime.Git(a.Repo, "rev-parse", "refs/heads/"+a.baseBranch())
		if err == nil {
			s, err = a.B.View(0)
		}
		a.integration.Unlock()
		if err != nil {
			return err
		}
		a.base = a.verifiedBase(s)
		if a.base != main {
			return fault.New("RELEASE_BASE", "Base branch differs from the last verified release. Reconcile before publishing")
		}
	}
	tree := filepath.Join(a.Root, a.t.ID)
	if a.t.Role == "recovery" {
		if a.t.Worktree != "" && a.t.Worktree != tree || !a.recoveryBase(s, main) || !release.RecoveryCheckout(s, a.t, a.Repo, a.baseBranch()) {
			return fault.New("RECOVERY_BASE", "Verify the rollback commit, deployed baseline, reviewed scope and failure receipt")
		}
	}
	if a.t.Worktree == "" {
		a.main, a.t.PinnedMain = main, main
		if err = a.registerTree(tree, main); err != nil {
			return err
		}
		for _, dep := range a.t.Deps {
			d := s.Tasks[dep]
			if d.Role != "teamlead" {
				if !release.SHA.MatchString(d.SHA) {
					return fault.New("DEPENDENCY_SHA", "An upstream step has no valid commit. Reconcile its proof")
				}
				if err = a.fence(); err != nil {
					return err
				}
				if _, err = runtime.Git(tree, "merge", "--no-edit", "-m", "Integrate dependency "+d.ID, d.SHA); err != nil {
					return err
				}
			}
		}
		a.t.Worktree = tree
		a.t.SHA, err = runtime.Git(tree, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		a.t.BaseAfterDeps = a.t.SHA
	} else {
		// A rework stays on the original checkout. Sibling commits must not
		// become part of the worker's diff or the base it must have merged.
		pinned := cmp.Or(a.t.PinnedMain, a.t.BaseAfterDeps, main)
		stepBase := cmp.Or(a.t.BaseAfterDeps, pinned)
		if pinned != main {
			scope, err := runtime.IntersectScope(a.t.AllowedPaths, a.Scope)
			if err != nil || !a.disjointAdvance(s, pinned, stepBase, main, scope) {
				return fault.New("BASE_MOVED", "Base branch advanced on overlapping or unscoped paths")
			}
		}
		a.main, a.t.PinnedMain = pinned, pinned
		a.t.BaseAfterDeps = stepBase
	}
	if a.t.Worktree != tree || !runtime.Clean(tree, a.t.SHA) || a.ScopeMode != "warn" && !runtime.WithinScope(tree, a.t.BaseAfterDeps, a.t.SHA, a.Scope) {
		return fault.New("PREPARE_TREE", "Check current SHA, cleanliness, task directory and inherited changes against scope")
	}
	return a.change("prepared", false, func(x *book.Tx) error { x.Put(a.t); return nil })
}
func interactive(adapter runtime.Adapter, j runtime.Job) bool {
	tabs, ok := adapter.(interface{ TerminalName(runtime.Job) string })
	return ok && tabs.TerminalName(j) != ""
}
func (a *attempt) headlessFallbackEnabled(j runtime.Job) bool {
	if j.VerifyCmd == "" && len(j.Deliverables) == 0 {
		return false
	}
	if a.AgyFallback {
		return true
	}
	fb, ok := a.Adapter.(interface{ SupportsHeadlessPersist() bool })
	return ok && fb.SupportsHeadlessPersist()
}

type callOpts struct {
	role               string
	file               *verify.File
	diff               string
	scopeOverride      []string
	feedbackOverride   string
	compareBaseSHA     string
	hardExcept         []string
	preferExcept       []string
	arbiterTargetRunID string
	forSpecCritic      bool
}

func (e *Engine) specReviewStoreRoots() []string {
	var roots []string
	var homeClean string
	if strings.TrimSpace(e.Home) != "" {
		homeClean = filepath.Clean(strings.TrimSpace(e.Home))
		roots = append(roots, specreview.CandidateStoreDirs(homeClean)...)
	}
	if userHome, err := os.UserHomeDir(); err == nil && strings.TrimSpace(userHome) != "" {
		userHomeClean := filepath.Clean(strings.TrimSpace(userHome))
		if userHomeClean != homeClean {
			roots = append(roots, specreview.CandidateStoreDirs(userHomeClean)...)
		}
	}
	return roots
}

func (a *attempt) loadSpecReviewContext(s book.State) error {
	a.manifestSHA256 = ""
	a.specSnapshotPath = ""
	a.planSnapshotPath = ""

	srID := a.t.SpecReviewID
	requireSpecCritic := a.t.Role != "teamlead" && book.ResolveReviewPolicy(a.t).RequireSpecCritic
	if srID == "" {
		if requireSpecCritic {
			return fault.New("SPEC_REVIEW_STALE", "Stage 5A spec_critic requires a bound SpecReview")
		}
		return nil
	}
	sr, ok := s.SpecReviews[srID]
	if !ok || sr.ID == "" {
		return fault.New("SPEC_REVIEW_STALE", "Referenced SpecReview does not exist in Book")
	}
	if (strings.TrimSpace(sr.TicketsPath) != "") != (strings.TrimSpace(sr.TicketsSHA256) != "") {
		return fault.New("SPEC_REVIEW_STALE", "SpecReview tickets metadata is inconsistent")
	}
	bundle, err := specreview.ResolveReviewBundle(
		a.specReviewStoreRoots(),
		a.AllowTempStoreTest,
		sr.ReportRelPath,
		sr.ReportSHA256,
		sr.SpecSHA256,
		sr.PlanSHA256,
		sr.TicketsSHA256,
	)
	if err != nil {
		return err
	}
	a.manifestSHA256 = sr.ManifestSHA256
	a.specSnapshotPath = bundle.SpecSnapPath
	a.planSnapshotPath = bundle.PlanSnapPath
	return nil
}

func (a *attempt) call(role string, file *verify.File, except ...string) (book.Run, runtime.Result, book.Check, error) {
	return a.callWithOpts(a.ctx, callOpts{role: role, file: file, hardExcept: except})
}

func (a *attempt) callWithOpts(ctx context.Context, opts callOpts) (book.Run, runtime.Result, book.Check, error) {
	var r book.Run
	var result runtime.Result
	var f book.Check
	role := opts.role
	file := opts.file
	spec, ok := book.LookupProfile(a.t.Profile)
	if !ok {
		return r, result, f, fault.New("TASK_PROFILE", "Task carries an unknown execution profile")
	}
	effectiveScope, err := runtime.IntersectScope(a.t.AllowedPaths, a.Scope)
	if err != nil {
		return r, result, f, err
	}
	maxTries := len(a.pool(role)) + 1
	switch role {
	case "check", "simplify_apply":
		maxTries = 1 // Never rotate a writable simplifier after launch.
	case "critic", "spec_critic", "simplify_finder", "simplify_check":
		maxTries = len(a.Seats) + 1 // Include possible reserve rotations.
	}
	isReview := runtime.IsReviewRole(role)
	reviewDiff := opts.diff
	if isReview && reviewDiff == "" {
		if a.reviewDiff != "" {
			reviewDiff = a.reviewDiff
		} else if a.main != "" && a.t.Worktree != "" && a.t.SHA != "" {
			if d, derr := runtime.Git(a.t.Worktree, "diff", "--no-ext-diff", "--no-textconv", a.main, a.t.SHA); derr == nil {
				reviewDiff = d
			}
		}
	}
	localExcluded := slices.Clone(a.excluded)
	for range maxTries {
		if ctx.Err() != nil {
			return r, result, f, ctx.Err()
		}
		var seat runtime.Seat
		var err error
		switch role {
		case "worker":
			seat, err = a.routeWorkerForTask(a.t, a.quota(), localExcluded)
		case "check":
			seat = a.Seats[0]
		case "simplify_finder", "simplify_apply", "simplify_check":
			hard := append(slices.Clone(opts.hardExcept), localExcluded...)
			// D-137 needs the full diff even when the reviewer sees only hunks.
			seat, err = a.routeSimplifySeat(role, a.t, cmp.Or(a.reviewDiff, reviewDiff), a.quota(), hard...)
		case "critic", "spec_critic", "arbiter":
			hard := append(slices.Clone(opts.hardExcept), localExcluded...)
			seat, err = a.routeReviewWithPreference(role, a.t, reviewDiff, a.quota(), opts.preferExcept, hard...)
		default:
			hard := append(slices.Clone(opts.hardExcept), localExcluded...)
			seat, err = a.routeReviewForTask(role, a.t, "", a.quota(), hard...)
		}
		if err != nil {
			return r, result, f, errQuota
		}
		if err = a.fence(); err != nil {
			return r, result, f, err
		}
		if ctx.Err() != nil {
			return r, result, f, ctx.Err()
		}
		id := "df-" + strings.ToLower(rand.Text())
		effort := a.t.Effort
		if isReview {
			effort = spec.CriticEffort
		} else if effort == "" {
			effort = spec.WorkerEffort
		}
		scopeMode := a.ScopeMode
		if a.Publish || a.PublishLocked || spec.StrictScope || len(a.t.AllowedPaths) > 0 {
			scopeMode = "strict"
		}
		job := runtime.Job{
			Main: a.main, BaseBranch: a.baseBranch(), Branch: a.t.Branch, ScopeMode: scopeMode,
			Project: a.Project, Space: a.Space, Profile: spec.Name,
			ID: id, Task: a.t.ID, Role: role, Tree: a.t.Worktree, SHA: a.t.SHA,
			Effort: effort, Seat: seat, ReadOnly: !runtime.IsWritableRole(role), CompareBaseSHA: opts.compareBaseSHA,
		}
		if runtime.IsWritableRole(role) || role == "simplify_finder" {
			job.BaseAfterDeps = a.t.BaseAfterDeps
		}
		if runtime.IsWritableRole(role) {
			job.FastTrack = a.t.FastTrack
			job.UrgentIncident = a.t.UrgentIncident
		}
		if role == "spec_critic" || (role == "arbiter" && opts.forSpecCritic) {
			job.SpecSnapshotPath = a.specSnapshotPath
			job.PlanSnapshotPath = a.planSnapshotPath
			job.TaskDoD = a.t.DoD
			job.WorkerEvidence = a.workerEvidence
		}
		if !isReview {
			job.Feedback = a.t.Feedback
			job.Pool = a.pool("worker")
			job.VerifyCmd = a.verifyCommand()
			job.WaveTimeoutSeconds = spec.WaveTimeoutSeconds
			job.MaxWaves = spec.MaxWaves
			job.WallBudgetSeconds = spec.WallBudgetSeconds
			job.MaxContinuations = spec.MaxContinuations
		}
		if role == "simplify_apply" {
			job.Feedback = opts.feedbackOverride
		}
		if seat.Provider == "agy" && runtime.IsWritableRole(role) {
			switch {
			case a.headlessRotated:
				job.AgyMode = runtime.AgyModeHeadlessPersist
			case a.AgyMode != "":
				job.AgyMode = a.AgyMode
			default:
				job.AgyMode = spec.AgyMode
			}
		}
		data, _ := json.Marshal([]string{a.request.Raw, a.request.Outcome, a.t.Title})
		job.DataOnly = string(data)
		job.Scope = slices.Clone(effectiveScope)
		if opts.scopeOverride != nil {
			job.Scope, job.ScopeMode = slices.Clone(opts.scopeOverride), "strict"
		}
		job.DisjointRebaseEligible = a.rebaseEligible(effectiveScope)
		if role != "check" {
			job.MaxCostMicro = a.CallCosts[key(seat)]
		}
		if isReview && (role == "simplify_finder" || role == "simplify_check" || !interactive(a.Adapter, job)) {
			if reviewDiff != "" {
				job.Diff = reviewDiff
			} else {
				job.Diff, err = runtime.Git(job.Tree, "diff", "--no-ext-diff", "--no-textconv", a.main, job.SHA)
			}
			if err != nil || runtime.SensitiveDiff(job.Diff) {
				return r, result, f, fault.New("REVIEW_DIFF", "Check the base and candidate commits and remove any sensitive data from the review packet")
			}
		}
		if file != nil {
			err = a.checkJob(&job, *file)
			if err != nil {
				return r, result, f, err
			}
		} else if seat.Provider == "codex" {
			if err = a.fence(); err != nil {
				return r, result, f, err
			}
			if !a.TrustCodex || runtime.Trust(a.Home, job.Tree) != nil {
				return r, result, f, fault.New("CODEX_TRUST", "Enable trustcodex for the isolated CLI home and verify config.toml permissions")
			}
		}
		r = book.Run{
			ID:                 id,
			Task:               a.t.ID,
			Role:               role,
			Machine:            a.Machine,
			Provider:           seat.Provider,
			Family:             seat.Family,
			Model:              seat.Model,
			SHA:                a.t.SHA,
			Rework:             a.t.Rework > 0,
			Status:             "running",
			Attempt:            1,
			AttemptID:          a.attemptID,
			ArbiterTargetRunID: opts.arbiterTargetRunID,
			ManifestSHA256:     a.manifestSHA256,
		}
		if role == "check" {
			r.Provider, r.Family, r.Model = "local", "", file.Kind
		}
		if tabs, ok := a.Adapter.(interface{ TerminalName(runtime.Job) string }); ok {
			r.Tab = tabs.TerminalName(job)
		}
		err = a.change("start", false, func(x *book.Tx) error {
			if a.costStop.Load() || a.reserve(x, a.t, job) != nil {
				a.costStop.Store(true)
				return errCostCap
			}
			r.Reserved = job.MaxCostMicro
			if isReview {
				job.Checks = nil
				for _, cid := range slices.Sorted(maps.Keys(x.Checks)) {
					c := x.Checks[cid]
					cr := x.Runs[c.Run]
					if c.SHA == job.SHA && cr.Task == a.t.ID && (a.attemptID == "" || cr.AttemptID == a.attemptID) {
						job.Checks = append(job.Checks, c)
					}
				}
			}
			for _, past := range x.Runs {
				if past.Task == r.Task && past.Role == role {
					r.Attempt++
				}
			}
			r.Start = x.At
			x.Put(r)
			v := x.Leases[a.l.ID]
			v.Run = id
			if a.lease.cancel != nil {
				v.Until = a.lease.deadline.UnixMilli()
			}
			if !slices.Contains(v.Runs, id) {
				v.Runs = append(v.Runs, id)
			}
			x.Put(v)
			t := x.Tasks[a.t.ID]
			switch role {
			case "check":
				t.Status = "checking"
			case "critic", "spec_critic", "simplify_finder", "simplify_check":
				t.Status = "reviewing"
			case "simplify_apply":
				if !pendingSimplification(t) || t.SimplifyApplyStarted || t.SimplifiedFromSHA != job.SHA || !runtime.Clean(job.Tree, job.SHA) {
					return errSimplifyDrift
				}
				// The immutable run and the authority to roll back must appear together.
				t.Status, t.SimplifyApplyStarted, t.SimplifyApplyRunID = "running", true, id
			case "arbiter":
				t.Status = "arbitrating"
			}
			x.Put(t)
			return nil
		})
		if err != nil {
			return r, result, f, err
		}
		if role == "simplify_apply" {
			a.t.SimplifyApplyStarted, a.t.SimplifyApplyRunID = true, id
		}
		opened := r
		result, err = a.invoke(ctx, job)
		// Receipt can return a decoded but unbound reply alongside an error.
		// Only a successful gateway read authenticates the nonce and host join.
		if err != nil && a.gatewaySpool() != "" {
			result = runtime.Result{}
		}
		if err == nil {
			err = ctx.Err()
		}
		// Work validation below can discard a bad candidate, not its host receipt.
		accountErr := a.account(&r, result)
		complete := slices.Contains([]string{"DONE", "APPROVE", "REQUEST_CHANGES", "DEADLOCK"}, result.Verdict)
		ok := err == nil && accountErr == nil && result.CPU >= 0 && result.MiB >= 0 && release.SHA.MatchString(result.SHA)
		if !complete || job.ReadOnly {
			ok = ok && result.SHA == job.SHA
		}
		// Do not lose the no-edit signal when an otherwise unchanged submission
		// fails cleanliness: that path must preserve foreign files, not reset.
		noEdits := role == "simplify_apply" && result.Verdict == "DONE" && result.SHA == job.SHA
		noEditDrift := false
		if complete && (ok || noEdits) && !runtime.Clean(job.Tree, result.SHA) {
			noEditDrift, ok = noEdits, false
		}
		if ok && complete && role == "worker" {
			scopeBase := job.BaseAfterDeps
			if scopeBase == "" {
				scopeBase = job.SHA
			}
			_, err = runtime.Git(job.Tree, "merge-base", "--is-ancestor", job.SHA, result.SHA)
			if err == nil && scopeBase != job.SHA {
				_, err = runtime.Git(job.Tree, "merge-base", "--is-ancestor", scopeBase, result.SHA)
			}
			if err == nil && job.FastTrack {
				err = runtime.CheckFastTrack(job.Tree, scopeBase, result.SHA, job.UrgentIncident)
			}
			if err == nil && job.ScopeMode != "warn" && !runtime.WithinScope(job.Tree, scopeBase, result.SHA, job.Scope) {
				err = fault.New("SCOPE_STRICT", "Move out-of-scope changes out of the candidate. Run df3 context for the allowed paths")
			}
			ok = err == nil
		}
		if !ok {
			result = runtime.Result{SHA: job.SHA, Verdict: "ERROR", Reason: fault.Text(err, "RUN_BINDING · Candidate SHA, clean checkout, scope or receipt did not match")}
		}
		r.Status = "ok"
		r.Verdict = result.Verdict
		r.SHA = result.SHA
		switch r.Verdict {
		case "LIMIT":
			r.Limit = true
			r.Status = "rate_limited"
		case "TIMEOUT":
			r.Status = "timeout"
		case "APPROVE", "DONE", "REQUEST_CHANGES", "DEADLOCK":
		default:
			r.Status = "fail"
			r.Verdict = "ERROR"
		}
		if e := fault.Summary(result.Evidence, 600); e != "" {
			r.Error = e
		}
		if w := fault.Summary(result.Warning, 180); w != "" {
			r.Error = strings.TrimSpace(w + " " + r.Error)
		}
		if result.Finding != "" && book.Clean(result.Finding) {
			r.Error = result.Finding
		}
		if r.Status != "ok" {
			r.Error = fault.Summary(result.Reason, 420)
			if r.Error == "" {
				r.Error = map[string]string{"fail": "RUN_FAILED · Check CLI or runner installation", "rate_limited": "QUOTA_LIMIT · Provider reported a subscription limit", "timeout": "RUN_TIMEOUT · Check configured wall and idle limits"}[r.Status]
			}
			r.Exit = result.Exit
			if r.Exit == 0 {
				r.Exit = 1
			}
		}
		if file != nil && r.Status == "ok" {
			f, r.Error = a.checkResult(job, *file, result)
			f.Path = file.Path
			f.Run = id
			f.ID = id
			f.SHA = r.SHA
			f.Exit = result.Exit
			f.CPU = result.CPU
			f.MiB = result.MiB
			if !verify.Passed(f) {
				r.Status = "fail"
				r.Exit = result.Exit
				if r.Exit == 0 {
					r.Exit = 1
				}
				r.Error = fault.Summary(file.Path+" · "+f.Failure, 440)
			}
		}
		canRotateHeadless := role == "worker" && seat.Provider == "agy" && job.AgyMode == runtime.AgyModeInteractivePersist && !a.headlessRotated && a.headlessFallbackEnabled(job) && (r.Status == "timeout" || r.Limit) && ctx.Err() == nil && runtime.Clean(job.Tree, job.SHA)
		err = a.change(r.Status, false, func(x *book.Tx) error {
			if x.Runs[id] != opened {
				return book.ErrDenied // finalized or no longer the reserved launch
			}
			if accountErr == errCostCap || !a.withinCap(x, a.t, 0) {
				a.costStop.Store(true)
				accountErr = errCostCap
				r.Status, r.Verdict, r.Exit, r.Limit = "fail", "ERROR", 1, false
				r.SHA, r.Error = job.SHA, errCostCap.Error()
				result, f = runtime.Result{SHA: job.SHA, Verdict: "ERROR", Reason: r.Error}, book.Check{}
			}
			r.End = x.At
			if (r.Limit && !canRotateHeadless) || result.QuotaKnown {
				pct := result.Remaining
				if r.Limit {
					pct = 0
				}
				x.Put(book.Signal{ID: "quota:" + key(seat), Kind: "quota", At: x.At, Ref: fmt.Sprint(pct)})
			}
			if r.Status != "ok" {
				for _, other := range x.Runs {
					if other.Task == r.Task && other.Role == role && other.Status == r.Status && other.End > 0 && other.End >= x.At-86400000 {
						x.Put(book.Signal{ID: "repeat:" + r.ID, Kind: "repeat", Ref: r.Task, At: x.At})
						break
					}
				}
			}
			if f.ID != "" {
				f.Duration = r.End - r.Start
				x.Put(f)
			}
			if role == "worker" && r.Status == "ok" {
				a.t.SHA = r.SHA
				x.Put(a.t)
			}
			x.Put(r)
			return nil
		})
		if err != nil {
			return r, result, f, err
		}
		if accountErr == errCostCap {
			return r, result, f, errCostCap
		}
		if noEditDrift {
			return r, result, f, errSimplifyDrift
		}
		if canRotateHeadless {
			a.headlessRotated = true
			continue
		}
		if r.Limit {
			localExcluded = append(localExcluded, r.Family)
			if !isReview {
				a.excluded = append(a.excluded, r.Family)
			}
			continue
		}
		if r.Status != "ok" && f.ID == "" {
			if ctx.Err() != nil {
				return r, result, f, ctx.Err()
			}
			return r, result, f, fault.New(strings.ToUpper(role), r.Error)
		}
		return r, result, f, nil
	}
	return r, result, f, errQuota
}
func (a *attempt) plan(steps []runtime.Step) error {
	spec, ok := book.LookupProfile(a.t.Profile)
	if !ok {
		return fault.New("TASK_PROFILE", "Task carries an unknown execution profile")
	}
	if err := (runtime.Job{Pool: a.pool("worker")}).ValidatePlan(steps); err != nil {
		return err
	}
	if err := a.fence(); err != nil {
		return err
	}
	return a.change("planned", true, func(x *book.Tx) error {
		probe := book.Task{
			Project:        a.Project,
			Request:        a.t.Request,
			Profile:        spec.Name,
			SpecPath:       a.t.SpecPath,
			SpecReviewID:   a.t.SpecReviewID,
			FastTrack:      a.t.FastTrack,
			Stage3Required: a.t.Stage3Required,
			Created:        x.At,
		}
		if !CanExecuteCodeTask(x.State, probe, a.Stage3CutoverAt) {
			a.t.Status = "stopped"
			x.Put(a.t)
			if r, ok := x.Requests[a.t.Request]; ok && r.ID != "" {
				r.Status = "waiting_spec_review"
				x.Put(r)
			}
			return nil
		}
		ids := []string{}
		for i, step := range steps {
			eff, err := runtime.PlanEffort(step)
			if err != nil || !book.Clean(step.Title) || !runtime.ModelsAllowed(step.Title+" "+step.Exception) || !step.Model.Eligible("worker") || !slices.Contains(a.Seats, step.Model) || step.Priority < 1 || step.Priority > 5 {
				return book.ErrDenied
			}
			if spec.WorkerEffort == "persistent" {
				eff = "persistent"
			} else if spec.WorkerEffort == "high" && eff == "medium" {
				eff = "high"
			}
			deps := []string{a.t.ID}
			if len(step.Deps) > 0 {
				deps = nil
			}
			for _, d := range step.Deps {
				if d < 0 || d >= i {
					return book.ErrDenied
				}
				deps = append(deps, ids[d])
			}
			id := fmt.Sprintf("T%02d", len(x.Tasks)+1)
			ids = append(ids, id)
			x.Put(book.Task{ID: id, Project: a.Project, Request: a.t.Request, Parent: a.t.ID, Profile: spec.Name, Title: step.Title, Preferred: key(step.Model), Role: "worker", Deps: deps, Status: "waiting_deps", Branch: "df/" + id, Effort: eff, Priority: step.Priority, Max: spec.MaxRework, Created: x.At, SHA: a.main, Release: "not_required"})
		}
		if a.Publish || len(ids) > 1 {
			id := fmt.Sprintf("T%02d", len(x.Tasks)+1)
			x.Put(book.Task{ID: id, Project: a.Project, Request: a.t.Request, Parent: a.t.ID, Profile: spec.Name, Title: "Интеграция", Role: "release", Deps: ids, Status: "waiting_deps", Branch: "df/" + id, Effort: spec.WorkerEffort, Priority: a.t.Priority, Max: spec.MaxRework, Created: x.At, SHA: a.main, Release: "unverified"})
		} else {
			only := x.Tasks[ids[0]]
			only.Release = "unverified"
			x.Put(only)
		}
		a.t.Status = "done"
		x.Put(a.t)
		r := a.request
		r.Status = "active"
		x.Put(r)
		return nil
	})
}

func hasReleaseConfirm(s book.State, taskID, sha string) bool {
	return releaseConfirmedAt(s, taskID, sha, max(s.Last, time.Now().UnixMilli()))
}

func releaseConfirmedAt(s book.State, taskID, sha string, at int64) bool {
	if taskID == "" || !release.SHA.MatchString(sha) {
		return false
	}
	for id, d := range s.Decisions {
		if id == "" || d.ID != id || d.Task != taskID || d.SHA != sha || d.Actor != "owner" || d.Choice != 0 || d.At <= 0 || d.At > at {
			continue
		}
		q := s.Questions[d.Question]
		revoked, expired, consumed := s.DecisionStatus(id, at)
		if !revoked && !expired && consumed == "" && q.ID != "" && q.ID == d.Question && q.Task == taskID && q.Project == s.Tasks[taskID].Project &&
			q.Kind == "release_confirm" && q.SHA == sha && q.Status == "answered" && q.At <= d.At {
			return true
		}
	}
	return false
}

func reconstructGreenProof(s book.State, t book.Task, main, base, branch string, files []verify.File) (book.Proof, bool) {
	return reconstructGreenProofAt(s, t, main, base, branch, files, 0)
}

func reconstructGreenProofAt(s book.State, t book.Task, main, base, branch string, files []verify.File, cutoverAt int64) (book.Proof, bool) {
	if !release.SHA.MatchString(t.SHA) || len(files) == 0 || !CanExecuteCodeTask(s, t, cutoverAt) {
		return book.Proof{}, false
	}
	if t.Role == "recovery" {
		failed, ok := release.PendingRecovery(s, t)
		if !ok || main != t.PinnedMain || base != failed.Base || branch != failed.Branch {
			return book.Proof{}, false
		}
	}
	simplifyTarget := cmp.Or(t.ReviewedSHA, t.SHA)
	reviewed := cmp.Or(t.SimplifiedFromSHA, simplifyTarget)
	worker := latestCompletedWorkerForSHA(s, t, reviewed)
	if worker.ID == "" {
		return book.Proof{}, false
	}
	// Only this attempt's immutable receipts are candidates. In particular,
	// an intermediate rebased SHA is neither the reviewed nor the final SHA.
	var runs []book.Run
	for _, r := range s.Runs {
		if r.Task == t.ID && r.Start >= worker.End && r.Status == "ok" && (r.SHA == reviewed || r.SHA == simplifyTarget || r.SHA == t.SHA) &&
			r.AttemptID == worker.AttemptID && r.ManifestSHA256 == worker.ManifestSHA256 {
			runs = append(runs, r)
		}
	}
	slices.SortFunc(runs, func(a, b book.Run) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), strings.Compare(a.ID, b.ID))
	})
	checks := func(sha string, after int64) (string, int64) {
		wanted := make(map[string]bool, len(files))
		for _, f := range files {
			wanted[f.Path] = true
		}
		var ids []string
		for _, r := range runs {
			if r.Role != "check" || r.SHA != sha || r.Verdict != "DONE" || r.Start < after {
				continue
			}
			c := s.Checks[r.ID]
			if wanted[c.Path] && c.SHA == sha && verify.Passed(c) {
				delete(wanted, c.Path)
				ids = append(ids, r.ID)
				after = r.End
			}
		}
		return strings.Join(ids, ","), after
	}
	l1, lastCheckEnd := checks(reviewed, worker.End)
	reviewEnd := lastCheckEnd
	review := func(role string) (critic, arbiter book.Run) {
		for _, r := range runs {
			if r.SHA != reviewed || r.Start < lastCheckEnd || r.Family == worker.Family {
				continue
			}
			if r.Role == role && (r.Verdict == "APPROVE" || r.Verdict == "DEADLOCK") {
				critic, arbiter = r, book.Run{}
			}
			if r.Role == "arbiter" && critic.Verdict == "DEADLOCK" && r.Start >= critic.End && r.Verdict == "APPROVE" {
				legacy := role == "critic" && r.ArbiterTargetRunID == "" && !t.Stage3Required && worker.AttemptID == ""
				if r.ArbiterTargetRunID == critic.ID || legacy {
					arbiter = r
				}
			}
		}
		reviewEnd = max(reviewEnd, critic.End, arbiter.End)
		return critic, arbiter
	}
	critic, arb := review("critic")
	p := book.Proof{
		Task:              t.ID,
		Branch:            branch,
		Main:              main,
		Base:              base,
		SHA:               t.SHA,
		Worker:            worker.ID,
		L1:                l1,
		L2:                critic.ID,
		Arbiter:           arb.ID,
		Hygiene:           t.SHA,
		Files:             len(files),
		AttemptID:         worker.AttemptID,
		ManifestSHA256:    worker.ManifestSHA256,
		FastTrack:         t.FastTrack,
		ReviewedSHA:       t.ReviewedSHA,
		RebasedFrom:       t.RebasedFrom,
		RebasedReplayBase: t.RebasedReplayBase,
		DiffSHA256:        t.DiffSHA256,
	}
	if book.ResolveReviewPolicy(t).RequireSpecCritic {
		specCritic, specArb := review("spec_critic")
		p.L2Spec, p.SpecArbiter = specCritic.ID, specArb.ID
		p.SharedCriticFamily = specCritic.Family == critic.Family
	}
	if t.Simplification == "done" {
		p.SimplifiedFrom, p.SimplifyDiffSHA256 = t.SimplifiedFromSHA, t.SimplifyDiffSHA256
		p.SimplifyFinder, p.SimplifyApply, p.SimplifyCheck = t.SimplifyFinderRunID, t.SimplifyApplyRunID, t.SimplifyCheckRunID
		p.SimplifyL1, _ = checks(simplifyTarget, s.Runs[p.SimplifyApply].End)
		reviewEnd = s.Runs[p.SimplifyCheck].End
	}
	if t.ReviewedSHA != "" {
		p.RebaseL1, _ = checks(t.SHA, reviewEnd)
	}
	return p, release.Green(s, p)
}

func (a *attempt) workerRun(s book.State) (book.Run, error) {
	a.attemptID = "att-" + strings.ToLower(rand.Text())
	if a.t.ResumeCheckSHA != "" && a.t.ResumeCheckSHA == a.t.SHA {
		w := latestCompletedWorker(s, a.t)
		if w.ID == "" {
			return book.Run{}, fault.New("RESUME_WORKER", "No completed worker receipt for the interrupted check SHA")
		}
		if w.AttemptID != "" {
			a.attemptID = w.AttemptID
		}
		a.workerEvidence = w.Error
		a.t.ResumeCheckSHA = ""
		err := a.change("resume_check", false, func(x *book.Tx) error {
			x.Put(a.t)
			return nil
		})
		return w, err
	}
	a.t.ResumeCheckSHA = ""
	w, result, _, err := a.call("worker", nil)
	if err != nil {
		return w, err
	}
	if w.Verdict != "DONE" {
		return w, fault.New("WORKER_VERDICT", "No accepted submission")
	}
	a.workerEvidence = fault.Summary(result.Evidence, 600)
	if a.workerEvidence == "" {
		a.workerEvidence = w.Error
	}
	return w, nil
}

func (a *attempt) execute(s book.State) error {
	spec, ok := book.LookupProfile(a.t.Profile)
	if !ok {
		return fault.New("TASK_PROFILE", "Task carries an unknown execution profile")
	}
	if !CanExecuteCodeTask(s, a.t, a.Stage3CutoverAt) {
		return fault.New("STAGE3_REQUIRED", "Task requires a passing Stage 3 spec review or valid fast-track before execution")
	}
	if pendingSimplification(a.t) {
		// A newly dispatched lease can encounter an interrupted attempt before
		// prepare checks HEAD. Recover under that fence and yield to the next tick.
		if spool := a.gatewaySpool(); spool != "" {
			_, absent, missing := observeLease(spool, s, a.t, a.l)
			if !absent || missing {
				return nil // keep the grant fenced for Reconcile's full grace
			}
		}
		return a.change("simplify_recovery", true, func(x *book.Tx) error {
			if l := x.Leases[a.t.ID]; l.Run != "" || len(l.Runs) != 0 {
				return book.ErrDenied // Never consume the previous writer's own lease.
			}
			return a.recoverSimplification(x, x.Tasks[a.t.ID])
		})
	}
	if err := a.prepare(s); err != nil {
		return err
	}
	if err := a.loadSpecReviewContext(s); err != nil {
		return err
	}
	if a.t.Role == "teamlead" {
		r, out, _, err := a.call("teamlead", nil)
		if err != nil {
			return err
		}
		if r.Verdict != "DONE" {
			return fault.New("PLAN_VERDICT", "Expected a completed plan with eligible worker steps")
		}
		return a.plan(out.Steps)
	}
	effectiveScope, err := runtime.IntersectScope(a.t.AllowedPaths, a.Scope)
	if err != nil {
		return err
	}
	if p, ok := reconstructGreenProofAt(s, a.t, a.main, a.base, a.baseBranch(), a.checks(), a.Stage3CutoverAt); ok {
		a.attemptID = p.AttemptID
		return a.finishGreen(s, p, effectiveScope)
	}
	if a.t.ReviewedSHA != "" || a.t.Simplification == "done" || a.Publish && hasReleaseConfirm(s, a.t.ID, a.t.SHA) {
		return fault.New("PROOF_INVALID", "Cannot resume the transformed or confirmed candidate without its exact review and check receipts")
	}
	w, err := a.workerRun(s)
	if err != nil {
		return err
	}
	if err = runtime.Inspect(a.t.Worktree, a.main, w.SHA); err != nil {
		return err
	}
	diff, diffErr := runtime.Git(a.t.Worktree, "diff", "--no-ext-diff", "--no-textconv", a.main, w.SHA)
	if diffErr != nil {
		return fault.New("REVIEW_DIFF", "Check the base and candidate commits and remove any sensitive data from the review packet")
	}
	a.reviewDiff = diff
	if spec.StrictSecurityGate && spec.Name == book.ProfileHardened && runtime.SensitiveDiff(diff) {
		return fault.New("SECURITY_GATE", "Hardened security and PII gate rejected candidate diff")
	}
	p := book.Proof{
		Task:           a.t.ID,
		Branch:         a.baseBranch(),
		Main:           a.main,
		Base:           a.base,
		SHA:            w.SHA,
		Worker:         w.ID,
		Hygiene:        w.SHA,
		Files:          len(a.checks()),
		AttemptID:      a.attemptID,
		ManifestSHA256: a.manifestSHA256,
		FastTrack:      a.t.FastTrack,
	}
	var checks []string
	for _, file := range a.checks() {
		r, _, f, err := a.call("check", &file)
		if err != nil {
			return err
		}
		if r.Verdict != "DONE" {
			return fault.New("CHECK_VERDICT", "Expected the independent check result and exit code")
		}
		if !verify.Passed(f) {
			return a.retry("P1 " + file.Path + ": " + f.Failure)
		}
		checks = append(checks, f.ID)
	}
	p.L1 = strings.Join(checks, ",")
	reviewPolicy := book.ResolveReviewPolicy(a.t)
	if reviewPolicy.AllowL2Skipped && !a.Publish && !a.LocalMerge && !a.isPostCutover(a.t) && runtime.TrivialDocsOrConfigOnly(a.t.Worktree, a.main, w.SHA) {
		p.L2Skipped = true
	} else if !reviewPolicy.RequireSpecCritic {
		c, _, _, err := a.callWithOpts(a.ctx, callOpts{
			role:       "critic",
			diff:       a.reviewDiff,
			hardExcept: []string{w.Family},
		})
		if err != nil {
			return err
		}
		p.L2 = c.ID
		if c.Verdict == "DEADLOCK" {
			arb, _, _, err := a.callWithOpts(a.ctx, callOpts{
				role:               "arbiter",
				diff:               a.reviewDiff,
				hardExcept:         []string{w.Family, c.Family},
				arbiterTargetRunID: c.ID,
			})
			if err != nil {
				return err
			}
			p.Arbiter = arb.ID
			c = arb
		}
		if c.Verdict == "REQUEST_CHANGES" && (strings.HasPrefix(c.Error, "P0") || strings.HasPrefix(c.Error, "P1")) {
			return a.retry(c.Error)
		}
		if c.Verdict != "APPROVE" {
			return fault.New("REVIEW_UNRESOLVED", "No independent approval. Check critic and arbiter findings")
		}
	} else {
		if err := a.loadSpecReviewContext(s); err != nil {
			return err
		}
		q := a.quota()
		seat5B, err5B := a.routeReviewForTask("critic", a.t, a.reviewDiff, q, w.Family)
		if err5B != nil {
			return errQuota
		}
		preferExcept5A := []string{seat5B.Family}
		var preferExcept5B []string
		seat5A, err := a.routeReviewWithPreference("spec_critic", a.t, a.reviewDiff, q, preferExcept5A, w.Family)
		if err != nil {
			return errQuota
		}
		if seat5A.Family == seat5B.Family {
			preferExcept5A = nil
			preferExcept5B = []string{seat5A.Family}
		}

		type branchResult struct {
			critic   book.Run
			arbiter  book.Run
			final    book.Run
			err      error
			canceled bool
		}
		reviewCtx, cancelReview := context.WithCancel(a.ctx)
		defer cancelReview()

		runBranch := func(role string, preferExcept []string) branchResult {
			var res branchResult
			c, _, _, err := a.callWithOpts(reviewCtx, callOpts{
				role:         role,
				diff:         a.reviewDiff,
				hardExcept:   []string{w.Family},
				preferExcept: preferExcept,
			})
			if err != nil {
				res.err = err
				res.canceled = errors.Is(err, context.Canceled) && a.ctx.Err() == nil
				cancelReview()
				return res
			}
			res.critic = c
			res.final = c
			if c.Verdict == "DEADLOCK" {
				arb, _, _, err := a.callWithOpts(reviewCtx, callOpts{
					role:               "arbiter",
					diff:               a.reviewDiff,
					hardExcept:         []string{w.Family, c.Family},
					arbiterTargetRunID: c.ID,
					forSpecCritic:      role == "spec_critic",
				})
				if err != nil {
					res.err = err
					res.canceled = errors.Is(err, context.Canceled) && a.ctx.Err() == nil
					cancelReview()
					return res
				}
				res.arbiter = arb
				res.final = arb
			}
			if res.final.Verdict != "APPROVE" {
				cancelReview()
			}
			return res
		}

		var res5A, res5B branchResult
		var wg sync.WaitGroup
		wg.Go(func() { res5A = runBranch("spec_critic", preferExcept5A) })
		wg.Go(func() { res5B = runBranch("critic", preferExcept5B) })
		wg.Wait()

		if a.costStop.Load() {
			return errCostCap
		}
		if a.ctx.Err() != nil {
			return a.ctx.Err()
		}
		if res5A.err == errQuota || res5B.err == errQuota {
			return errQuota
		}
		var findings []string
		for _, res := range []branchResult{res5B, res5A} {
			if res.err == nil && res.final.Verdict == "REQUEST_CHANGES" && (strings.HasPrefix(res.final.Error, "P0") || strings.HasPrefix(res.final.Error, "P1")) {
				findings = append(findings, res.final.Error)
			}
		}
		if len(findings) > 0 {
			return a.retry(strings.Join(findings, "\n"))
		}
		if res5B.err != nil && !res5B.canceled {
			return res5B.err
		}
		if res5A.err != nil && !res5A.canceled {
			return res5A.err
		}
		if res5B.err != nil {
			return res5B.err
		}
		if res5A.err != nil {
			return res5A.err
		}
		if res5A.final.Verdict != "APPROVE" || res5B.final.Verdict != "APPROVE" {
			return fault.New("REVIEW_UNRESOLVED", "No independent approval. Check critic, spec_critic and arbiter findings")
		}
		p.L2 = res5B.critic.ID
		p.Arbiter = res5B.arbiter.ID
		p.L2Spec = res5A.critic.ID
		p.SpecArbiter = res5A.arbiter.ID
		p.SharedCriticFamily = res5A.critic.Family == res5B.critic.Family
	}
	s, err = a.B.View(0)
	if err != nil || !release.Green(s, p) {
		return fault.New("PROOF_INVALID", "Check ordered L1 results, review family and exact candidate SHA")
	}
	return a.finishGreen(s, p, effectiveScope)
}

func (a *attempt) finishGreen(s book.State, p book.Proof, effectiveScope []string) error {
	if err := runtime.Inspect(a.t.Worktree, a.main, p.SHA); err != nil {
		return err
	}
	s, p, err := a.simplify(s, p, effectiveScope)
	if a.costStop.Load() {
		return errCostCap
	}
	if err != nil {
		return err
	}
	return a.integrateAccepted(s, p, effectiveScope)
}
