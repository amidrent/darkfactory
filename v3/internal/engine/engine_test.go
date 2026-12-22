package engine

import (
	"context"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/scheduler"
	"df3/internal/verify"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Use a main-branch enrollment, never its real checkout or remote.
const enrolledProject = "agent-catalog"

// Existing lifecycle fixtures use a disposable file-only remote, not a native
// pipeline or an installed service directory. Keep their pins out of production.
func barePolicy(p Policy) Policy {
	if p.ReleaseBinding == "" && p.SmokeCmd == "" && p.SmokeTimeoutSeconds == 0 && !p.VerifyRemote {
		p.ScopeMode, p.ReleaseBinding, p.VerifyRemote, p.SmokeTimeoutSeconds = "strict", "isolated", true, 60
		if p.Branch == "" {
			p.Branch = "main"
		}
		switch p.Project {
		case enrolledProject:
			p.SmokeCmd = "catalog-read"
		case "music-restoration":
			p.SmokeCmd = "audio-read"
		}
	}
	return p
}

func (*bareRemoteTransport) publicationPolicy(p Policy) Policy { return barePolicy(p) }
func (*mergeRig) publicationPolicy(p Policy) Policy            { return barePolicy(p) }
func (*profileHarness) publicationPolicy(p Policy) Policy      { return barePolicy(p) }
func (*lab) publicationPolicy(p Policy) Policy                 { return barePolicy(p) }

func TestEnginePublicationPolicy(t *testing.T) {
	root, base, b := setupProfileEnv(t, true)
	e := makeProfileEngine(root, base, b, &profileHarness{}, true)
	e.Policy = barePolicy(e.Policy)
	binding := release.RemoteBinding{Remote: "https://github.com/example/agent-catalog.git", Visibility: "public"}
	pipeline := release.Pipeline{Project: e.Project, Repo: e.Repo, Branch: e.Branch, Binding: binding,
		Native: release.Native{Remote: binding.Remote, AskPass: filepath.Join(root, "askpass")}, Fallback: &lab{},
		ObserveRemote: func(context.Context, string) (release.RemoteBinding, error) {
			t.Fatal("pure policy validation performed remote I/O")
			return release.RemoteBinding{}, book.ErrDenied
		}}
	gateway := runtime.Gateway{Interactive: &runtime.Interactive{Machine: "isolated"}}
	e.Adapter, e.Transport = gateway, pipeline
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Engine){
		"lock":           func(e *Engine) { e.PublishLocked = true },
		"merge":          func(e *Engine) { e.LocalMerge = true },
		"warn":           func(e *Engine) { e.ScopeMode = "warn" },
		"unspecified":    func(e *Engine) { e.ScopeMode = "" },
		"branch":         func(e *Engine) { e.Branch = "master" },
		"action":         func(e *Engine) { e.SmokeCmd = "model-read" },
		"timeout":        func(e *Engine) { e.SmokeTimeoutSeconds = 301 },
		"zero":           func(e *Engine) { e.SmokeTimeoutSeconds = 0 },
		"unchecked":      func(e *Engine) { e.VerifyRemote = false },
		"binding":        func(e *Engine) { e.ReleaseBinding = "../other" },
		"baseline":       func(e *Engine) { e.LastVerified = strings.Repeat("0", 40) },
		"transport":      func(e *Engine) { e.Transport = nil },
		"unbound":        func(e *Engine) { tr := pipeline; tr.Binding = release.RemoteBinding{}; e.Transport = tr },
		"probe":          func(e *Engine) { tr := pipeline; tr.Probe = "local"; e.Transport = tr },
		"askpass":        func(e *Engine) { tr := pipeline; tr.AskPass = filepath.Join(e.Repo, "askpass"); e.Transport = tr },
		"wrong checkout": func(e *Engine) { e.Repo = root },
		"local core":     func(e *Engine) { e.Machine = "isolated" },
		"seat override": func(e *Engine) {
			e.Adapter = runtime.Gateway{Interactive: &runtime.Interactive{Machine: "isolated", Machines: map[string]string{"agy": ""}}}
		},
		"external": func(e *Engine) {
			e.Adapter = runtime.Gateway{Interactive: gateway.Interactive, ExternalIsolation: true}
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := Engine{Policy: e.Policy, Adapter: gateway, Transport: pipeline}
			mutate(&bad)
			assertFaultCode(t, bad.Validate(), "PROJECT_PUBLISH")
		})
	}
	for _, id := range []string{"personal-intel", "optimization", "moml-course", enrolledProject} {
		p := Policy{Project: id, PublishLocked: true, ScopeMode: "strict"}
		if err := p.ValidatePublication(); err != nil {
			t.Fatal(err)
		}
		p.LocalMerge = true
		assertFaultCode(t, p.ValidatePublication(), "PROJECT_LOCAL_MERGE")
		p.LocalMerge, p.ScopeMode = false, "warn"
		assertFaultCode(t, p.ValidatePublication(), "PROJECT_PUBLISH")
		p.PublishLocked, p.ScopeMode = false, "strict"
		if id != enrolledProject {
			assertFaultCode(t, p.ValidatePublication(), "PROJECT_PUBLISH")
		}
	}
}

type lab struct {
	sync.Mutex
	remote                        *bareRemoteTransport
	entered                       chan struct{}
	arrivals                      int
	trace                         []string
	deploy, attempt, active, peak int
	always                        bool
}

func (l *lab) Step(_ context.Context, stage, sha string) (string, error) {
	l.trace = append(l.trace, stage)
	if stage == "push" {
		return l.remote.push(sha)
	}
	if stage == "deploy" {
		l.deploy++
		if l.deploy == 1 || l.always {
			return "", book.ErrDenied
		}
	}
	return sha, nil
}
func (l *lab) Call(ctx context.Context, j runtime.Job) (runtime.Result, error) {
	r := runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE"}
	id := filepath.Base(j.Tree)
	switch j.Role {
	case "teamlead":
		step := runtime.Step{Title: "Module", Priority: 3, Model: j.Seat, Field: "brownfield", Stack: "go"}
		r.Steps = []runtime.Step{step, step}
	case "worker":
		l.Lock()
		l.active++
		l.peak = max(l.peak, l.active)
		if id == "T02" {
			l.attempt++
		}
		n := l.attempt
		firstPair := id == "T03" || id == "T02" && n == 1
		if firstPair {
			l.arrivals++
			if l.arrivals == 2 {
				close(l.entered)
			}
		}
		l.Unlock()
		defer func() { l.Lock(); l.active--; l.Unlock() }()
		if firstPair {
			select {
			case <-l.entered:
			case <-ctx.Done():
				return r, ctx.Err()
			case <-time.After(8 * time.Second):
				return r, fmt.Errorf("worker rendezvous timed out")
			}
		}
		text := fmt.Sprint(n)
		if id == "T02" && n == 1 {
			text = "bad"
		}
		if err := os.WriteFile(filepath.Join(j.Tree, id), []byte(text), 0600); err != nil {
			return r, err
		}
		if _, err := runtime.Git(j.Tree, "add", id); err != nil {
			return r, err
		}
		if _, err := runtime.Git(j.Tree, "commit", "-m", "unit"); err != nil {
			return r, err
		}
		r.SHA, _ = runtime.Git(j.Tree, "rev-parse", "HEAD")
	case "check":
		cmd := exec.CommandContext(ctx, j.Args[0], j.Args[1:]...)
		cmd.Dir = j.Tree
		b, err := cmd.Output()
		r.Exit = cmd.ProcessState.ExitCode()
		r.Output = string(b)
		if err != nil && r.Exit < 1 {
			return r, err
		}
	case "critic":
		if !j.ReadOnly {
			return r, book.ErrDenied
		}
		r.Verdict = "APPROVE"
		if id == "T02" && l.attempt == 2 {
			r.Verdict = "REQUEST_CHANGES"
			r.Finding = "P1 boundary"
		}
		if id == "T03" {
			r.Verdict = "DEADLOCK"
		}
	case "arbiter":
		r.Verdict = "APPROVE"
	}
	return r, nil
}
func TestWorktreeRegistrationRequiresCurrentLease(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}} {
		if _, err := runtime.Git(repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	b, err := book.Open(filepath.Join(root, "data", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	task := book.Task{ID: "T01", Branch: "df3/T01", Project: "lab"}
	current := book.Lease{ID: task.ID, Branch: task.Branch, Project: task.Project, Token: "current", Until: time.Now().Add(time.Minute).UnixMilli()}
	if err = b.Change(0, "dispatch", func(x *book.Tx) error { x.Put(task); x.Put(current); return nil }); err != nil {
		t.Fatal(err)
	}
	a := attempt{Engine: &Engine{B: b, Policy: Policy{Repo: repo}}, ctx: t.Context(), t: task, l: current}
	a.l.Token = "expired"
	tree := filepath.Join(root, task.ID)
	if err = a.registerTree(tree, "main"); err != book.ErrDenied {
		t.Fatal("stale registration", err)
	}
	if _, err = os.Stat(tree); !os.IsNotExist(err) {
		t.Fatal("stale checkout")
	}
	a.l = current
	if err = a.registerTree(tree, "main"); err != nil {
		t.Fatal(err)
	}
}

func TestPipeline(t *testing.T) {
	for _, always := range []bool{false, true} {
		t.Run(fmt.Sprint(always), func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", root)
			repo := filepath.Join(root, "repo")
			os.Mkdir(repo, 0700)
			git := func(args ...string) string {
				v, e := runtime.Git(repo, args...)
				if e != nil {
					t.Fatal(args, e)
				}
				return v
			}
			project, branch := enrolledProject, "main"
			if always {
				project, branch = "music-restoration", "master"
			}
			git("init", "-b", branch)
			os.WriteFile(filepath.Join(repo, "test.cjs"), []byte(`require('node:test')('boundary',()=>{const f=require('node:fs');if(f.existsSync('T02')&&f.readFileSync('T02','utf8')==='bad')throw Error('bad')})`), 0600)
			git("add", ".")
			git("commit", "-m", "base")
			base := git("rev-parse", "HEAD")
			b, err := book.Open(filepath.Join(root, "store", "book.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			err = b.Change(0, "intake", func(x *book.Tx) error {
				x.Put(book.Project{ID: project, Base: branch, Slots: 2, Push: true})
				_, e := x.Intake(project, "two modules", "green", "", 2)
				return e
			})
			if err != nil {
				t.Fatal(err)
			}
			lab := &lab{always: always, entered: make(chan struct{}), remote: newBareRemote(t, repo, branch, base)}
			e := Engine{B: b, Adapter: lab, Transport: lab, Policy: Policy{
				Branch: branch, Project: project, Repo: repo, Home: root, Root: root, Machine: "lab",
				LastVerified: base, TrustCodex: true, Publish: true,
				Seats: []runtime.Seat{agentA, agentB, agyOpusSeat},
				Files: []verify.File{{Kind: "node", Path: "test.cjs"}},
				Limits: scheduler.Limits{Slots: 2, SlotMiB: 1, FreeMiB: 4,
					Quota: map[string]int{key(agentA): 50, key(agentB): 60, key(agyOpusSeat): 70}},
			}}
			for range 8 {
				if err = e.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			s, err := b.View(0)
			if err != nil {
				t.Fatal(err)
			}
			if lab.peak != 2 || s.Tasks["T02"].Rework != 2 || len(s.Proofs) != 2 || !scheduler.Proven(s, s.Tasks["T05"]) {
				t.Fatalf("trace %v peak %v questions %v tasks %v runs %v", lab.trace, lab.peak, s.Questions, s.Tasks, s.Runs)
			}
			for id, task := range s.Tasks {
				wantBranch := "df/" + id
				if task.Branch != wantBranch {
					t.Fatalf("task %s (%s) branch = %q, want %q", id, task.Role, task.Branch, wantBranch)
				}
				if got := git("rev-parse", "--verify", "refs/heads/"+wantBranch); got == "" {
					t.Fatalf("missing git branch %q for task %s", wantBranch, id)
				}
			}
			if len(s.Runs) == 0 {
				t.Fatalf("expected runs to be recorded")
			}
			for id := range s.Runs {
				if !strings.HasPrefix(id, "df-") || strings.HasPrefix(id, "df3-") {
					t.Fatalf("new run ID %q does not use canonical df- prefix", id)
				}
			}
			merge := git("log", "--merges", "-1", "--format=%s", s.Tasks["T04"].SHA)
			if merge != "Integrate dependency T03" {
				t.Fatalf("unstable integration subject %q", merge)
			}
			if s.Proofs["P2"].Branch != branch || git("branch", "--show-current") != branch {
				t.Fatal("branch drift")
			}
			if always {
				if len(s.Questions) != 1 || len(s.Tasks) != 5 || s.Questions["Q1"].Auto != nil {
					t.Fatal("recovery not bounded")
				}
				return
			}
			p := s.Proofs["P2"]
			if !release.Verified(s, p) || p.SHA != git("rev-parse", "HEAD") || strings.Join(lab.trace, ",") != "push,ci,deploy,rollback,push,ci,deploy,smoke" {
				t.Fatal(lab.trace, p)
			}
			for _, ptr := range []*string{&p.Hygiene, &p.L1, &p.L2, &p.Smoke, &p.SHA} {
				old := *ptr
				*ptr = ""
				if release.Verified(s, p) {
					t.Fatal("missing evidence")
				}
				*ptr = old
			}
		})
	}
}

type dirtyRunner struct{ verdict, reason string }

func (d dirtyRunner) Call(_ context.Context, j runtime.Job) (runtime.Result, error) {
	err := os.WriteFile(filepath.Join(j.Tree, "partial"), []byte("unfinished"), 0600)
	return runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: d.verdict, Reason: d.reason}, err
}

func TestDirtyWorkerDiagnostics(t *testing.T) {
	dir := t.TempDir()
	var sha string
	for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}, {"rev-parse", "HEAD"}} {
		var err error
		sha, err = runtime.Git(dir, args...)
		if err != nil {
			t.Fatal(err)
		}
	}
	b, err := book.Open(filepath.Join(t.TempDir(), "data", "book.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	task := book.Task{ID: "T01", Project: "lab", SHA: sha, Worktree: dir, Role: "worker"}
	l := book.Lease{ID: task.ID, Project: task.Project, Token: task.ID, Until: time.Now().Add(time.Minute).UnixMilli()}
	if err := b.Change(0, "dispatch", func(x *book.Tx) error { x.Put(task); x.Put(l); return nil }); err != nil {
		t.Fatal(err)
	}
	e := &Engine{B: b, Policy: Policy{Seats: []runtime.Seat{agentB, agentA}, Limits: scheduler.Limits{Quota: map[string]int{key(agentA): 50, key(agentB): 50}}}}
	for _, tc := range []struct{ verdict, status, reason string }{
		{"TIMEOUT", "timeout", "CLI_TIMEOUT"}, {"ERROR", "fail", "CLI_EXIT"}, {"DONE", "fail", "RUN_BINDING"}, {"LIMIT", "rate_limited", "QUOTA_LIMIT"},
	} {
		reason := tc.reason
		if tc.verdict == "DONE" || tc.verdict == "LIMIT" {
			reason = ""
		}
		e.Adapter = dirtyRunner{tc.verdict, reason}
		a := attempt{Engine: e, t: task, l: l, ctx: t.Context()}
		r, _, _, err := a.call("worker", nil)
		if err == nil || r.Status != tc.status || !strings.HasPrefix(r.Error, tc.reason) {
			t.Errorf("%s returned %s %q, err %v", tc.verdict, r.Status, r.Error, err)
		}
	}
}

type legacyCompatAdapter struct{}

func (legacyCompatAdapter) Call(_ context.Context, j runtime.Job) (runtime.Result, error) {
	r := runtime.Result{ID: j.ID, SHA: j.SHA, Verdict: "DONE"}
	switch j.Role {
	case "worker":
		if err := os.WriteFile(filepath.Join(j.Tree, "work.txt"), []byte("done\n"), 0600); err != nil {
			return r, err
		}
		if _, err := runtime.Git(j.Tree, "add", "work.txt"); err != nil {
			return r, err
		}
		if _, err := runtime.Git(j.Tree, "commit", "-m", "legacy task work"); err != nil {
			return r, err
		}
		r.SHA, _ = runtime.Git(j.Tree, "rev-parse", "HEAD")
	case "check":
		r.Exit = 0
		r.Output = "ok"
	case "critic":
		r.Verdict = "APPROVE"
	}
	return r, nil
}

func TestBranchAndRunIDNamingPreservesLegacyRecords(t *testing.T) {
	t.Run("intake_skip_plan_and_teamlead_use_df_branch", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			profile  string
			publish  bool
			wantRole string
		}{
			{name: "quick_worker", profile: book.ProfileQuick, publish: false, wantRole: "worker"},
			{name: "quick_release", profile: book.ProfileQuick, publish: true, wantRole: "release"},
			{name: "feature_teamlead", profile: book.ProfileFeature, publish: false, wantRole: "teamlead"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				repo := filepath.Join(root, "repo")
				if err := os.Mkdir(repo, 0700); err != nil {
					t.Fatal(err)
				}
				for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}} {
					if _, err := runtime.Git(repo, args...); err != nil {
						t.Fatal(err)
					}
				}
				baseSHA, err := runtime.Git(repo, "rev-parse", "HEAD")
				if err != nil {
					t.Fatal(err)
				}
				b, err := book.Open(filepath.Join(root, "store", "book.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer b.Close()
				project := "lab"
				if tc.publish {
					project = enrolledProject
				}
				if err := b.Change(0, "seed", func(x *book.Tx) error {
					x.Put(book.Project{ID: project, Slots: 1, Push: tc.publish})
					// Pre-existing historical task with df3/* branch must remain unchanged.
					x.Put(book.Task{
						ID:      "T01",
						Request: "R0",
						Project: project,
						Profile: book.ProfileFeature,
						Title:   "Historical df3 task",
						Role:    "worker",
						Status:  "done",
						Branch:  "df3/T01",
						Effort:  "high",
						Max:     2,
						Created: x.At,
						SHA:     baseSHA,
						Release: "not_required",
					})
					x.Put(book.Request{
						ID:       "R1",
						Project:  project,
						Profile:  tc.profile,
						Title:    "New intake task",
						Outcome:  "Verify branch naming",
						Raw:      "New intake task",
						Status:   "intake",
						Priority: 2,
						Created:  x.At,
					})
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				e := Engine{
					B: b,
					Policy: Policy{
						Project:      project,
						Repo:         repo,
						Home:         root,
						Root:         root,
						Machine:      "lab",
						Publish:      tc.publish,
						LastVerified: baseSHA,
						L1Cmd:        "true",
						Seats:        []runtime.Seat{agentA, agentB},
						Limits:       scheduler.Limits{Slots: 1, SlotMiB: 1, FreeMiB: 4},
					},
					Adapter:   legacyCompatAdapter{},
					Transport: &lab{},
				}
				if err := e.intake(); err != nil {
					t.Fatalf("intake failed: %v", err)
				}
				s, err := b.View(0)
				if err != nil {
					t.Fatal(err)
				}
				if got := s.Tasks["T01"].Branch; got != "df3/T01" {
					t.Fatalf("historical task T01 branch changed: got %q, want %q", got, "df3/T01")
				}
				gotTask := s.Tasks["T02"]
				if gotTask.Project != project {
					t.Fatalf("new task T02 project = %q, want %q", gotTask.Project, project)
				}
				if gotTask.Role != tc.wantRole {
					t.Fatalf("new task T02 role = %q, want %q", gotTask.Role, tc.wantRole)
				}
				if gotTask.Branch != "df/T02" {
					t.Fatalf("new task T02 branch = %q, want %q", gotTask.Branch, "df/T02")
				}
			})
		}
	})

	t.Run("historical_df3_task_and_runs_remain_executable_and_readable", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("HOME", root)
		repo := filepath.Join(root, "repo")
		if err := os.Mkdir(repo, 0700); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}} {
			if _, err := runtime.Git(repo, args...); err != nil {
				t.Fatal(err)
			}
		}
		baseSHA, err := runtime.Git(repo, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		b, err := book.Open(filepath.Join(root, "store", "book.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		histSHA := strings.Repeat("a", 40)
		if err := b.Change(0, "seed_legacy", func(x *book.Tx) error {
			x.Put(book.Project{ID: "lab", Slots: 1, Push: false})
			// Historical completed task + historical df3-* runs.
			x.Put(book.Task{
				ID:      "T01",
				Request: "R0",
				Project: "lab",
				Profile: book.ProfileQuick,
				Title:   "Completed historical task",
				Role:    "worker",
				Status:  "done",
				Branch:  "df3/T01",
				Effort:  "medium",
				Max:     1,
				Created: 100,
				SHA:     histSHA,
				Release: "not_required",
			})
			x.Put(book.Run{ID: "df3-hist-w1", Task: "T01", Role: "worker", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "DONE", SHA: histSHA, Start: 1000, End: 1100})
			x.Put(book.Run{ID: "df3-hist-c1", Task: "T01", Role: "check", Provider: "local", Model: "go", Status: "ok", Verdict: "DONE", SHA: histSHA, Start: 1100, End: 1200})
			x.Put(book.Check{ID: "df3-hist-c1", Run: "df3-hist-c1", Path: "test.cjs", SHA: histSHA, Passed: 1, Failed: 0, Exit: 0})
			x.Put(book.Run{ID: "df3-hist-l2", Task: "T01", Role: "critic", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "APPROVE", SHA: histSHA, Start: 1200, End: 1300})

			// Historical queued task whose branch is already df3/T02 must execute on df3/T02 while minting df-* runs.
			x.Put(book.Request{ID: "R1", Project: "lab", Profile: book.ProfileQuick, Title: "Queued historical task", Outcome: "Done", Raw: "Queued historical task", Status: "active", Priority: 2, Created: x.At})
			x.Put(book.Task{
				ID:      "T02",
				Request: "R1",
				Project: "lab",
				Profile: book.ProfileQuick,
				Title:   "Queued historical task",
				Role:    "worker",
				Status:  "queued",
				Branch:  "df3/T02",
				Effort:  "medium",
				Max:     1,
				Created: x.At,
				SHA:     baseSHA,
				Release: "not_required",
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		e := Engine{
			B: b,
			Policy: Policy{
				Branch:     "main",
				Project:    "lab",
				Repo:       repo,
				Home:       root,
				Root:       root,
				Machine:    "lab",
				TrustCodex: true,
				L1Cmd:      "true",
				Seats:      []runtime.Seat{agentA, agentB},
				Limits: scheduler.Limits{
					Slots:   1,
					SlotMiB: 1,
					FreeMiB: 4,
					Quota:   map[string]int{key(agentA): 80, key(agentB): 80},
				},
			},
			Adapter: legacyCompatAdapter{},
		}
		if err := e.Tick(t.Context()); err != nil {
			t.Fatalf("Tick failed on historical df3/T02 task: %v", err)
		}

		s, err := b.View(0)
		if err != nil {
			t.Fatal(err)
		}
		if s.Tasks["T01"].Branch != "df3/T01" {
			t.Fatalf("historical task T01 branch = %q, want df3/T01", s.Tasks["T01"].Branch)
		}
		if s.Tasks["T02"].Status != "done" || s.Tasks["T02"].Branch != "df3/T02" {
			t.Fatalf("historical queued task T02 = status:%q branch:%q (questions=%+v runs=%+v), want done / df3/T02", s.Tasks["T02"].Status, s.Tasks["T02"].Branch, s.Questions, s.Runs)
		}
		if _, err := runtime.Git(repo, "rev-parse", "--verify", "refs/heads/df3/T02"); err != nil {
			t.Fatalf("expected historical branch refs/heads/df3/T02 to be created: %v", err)
		}
		// Historical df3-* runs remain intact and reconstructGreenProof still validates them.
		for _, histID := range []string{"df3-hist-w1", "df3-hist-c1", "df3-hist-l2"} {
			if _, ok := s.Runs[histID]; !ok {
				t.Fatalf("historical run %q missing from book", histID)
			}
		}
		p, ok := reconstructGreenProof(s, s.Tasks["T01"], baseSHA, baseSHA, "main", []verify.File{{Kind: "node", Path: "test.cjs"}})
		if !ok || !release.Green(s, p) || p.Worker != "df3-hist-w1" || p.L1 != "df3-hist-c1" || p.L2 != "df3-hist-l2" {
			t.Fatalf("failed to reconstruct green proof from historical df3-* runs: ok=%v proof=%+v", ok, p)
		}
		// Every new run created for T02 must have canonical df- prefix.
		t2Runs := 0
		for id, r := range s.Runs {
			if r.Task != "T02" {
				continue
			}
			t2Runs++
			if !strings.HasPrefix(id, "df-") || strings.HasPrefix(id, "df3-") {
				t.Fatalf("new run %q for task T02 must use df- prefix", id)
			}
		}
		if t2Runs == 0 {
			t.Fatalf("expected new runs to be recorded for T02")
		}
	})
}
