package engine

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/strict"
	"df3/internal/verify"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func (e *Engine) boundPipeline(pl release.Pipeline) bool {
	return e.Publish && e.validatePublication() == nil && pl.Runner != nil && pl.Fallback == nil &&
		(pl.Journal == nil || pl.Journal == e.B) && pl.BindPublication(e.Project, e.Repo, e.baseBranch()) != nil
}

// This gate is also used inside Change. No checkout, hook or Book I/O here.
// PendingRecovery is a dispatch grant and expires at accepted. From then on
// validate the immutable lineage and the parent's current Stage 3 authority.
func (e *Engine) releaseAuthority(s book.State, p book.Proof, at int64) bool {
	t := s.Tasks[p.Task]
	project := s.Projects[e.Project]
	if !e.Publish || e.PublishLocked || !release.Allowed(e.Project) || !project.Push || project.ID != e.Project ||
		project.Space != "" && e.Space != "" && project.Space != e.Space || t.Project != e.Project || t.ID != p.Task ||
		t.Role != "release" && t.Role != "recovery" || t.Role == "release" && p.Main != p.Base ||
		!slices.Contains([]string{"running", "checking", "reviewing", "arbitrating", "releasing"}, t.Status) ||
		p.Branch != e.baseBranch() || project.Base != "" && project.Base != p.Branch || p.Main != t.PinnedMain ||
		p.Base != e.verifiedBase(s) || p.L2Skipped || p.AttemptID == "" || !release.Green(s, p) {
		return false
	}
	if r := s.Requests[t.Request]; t.Request != "" && (r.Project != t.Project || r.Status != "active" || r.Closed != 0) {
		return false
	}
	for _, q := range s.Questions {
		if q.Status == "open" && (q.Task == t.ID || q.Project == e.Project && q.Kind == "red_stop") {
			return false
		}
	}
	spec, ok := book.LookupProfile(cmp.Or(t.Profile, project.DefaultProfile))
	if !ok || spec.RequireOwnerConfirmBeforeRelease && !releaseConfirmedAt(s, t.ID, p.SHA, at) {
		return false
	}
	if t.Role == "recovery" {
		if _, ok := release.RecoveryProof(s, t); !ok {
			return false
		}
		t = s.Tasks[t.Parent]
	}
	if t.UrgentIncident {
		d := s.Decisions[t.UrgentDecisionID]
		unused, err := verifyUrgentDecisionState(s, t.Project, d.Ref, t.UrgentDecisionID, at)
		if !t.FastTrack || unused || err != nil {
			return false
		}
	}
	if t.SpecReviewID != "" {
		t.Stage3Required = true // even a legacy task must honor a bound review
		sr := s.SpecReviews[t.SpecReviewID]
		if sr.At > at || sr.ManifestSHA256 == "" || sr.ManifestSHA256 != p.ManifestSHA256 || t.PlanPath != "" && t.PlanPath != sr.PlanPath {
			return false
		}
	}
	return CanExecuteCodeTask(s, t, e.Stage3CutoverAt)
}

// A long hook or a long preceding review may outlive the last durable run
// start. Checkpoint the live monotonic grant only when it has advanced. The
// pipeline independently pins the token, run set, task and latest step.
func (a *attempt) releaseFence(p book.Proof) error {
	a.lease.mu.Lock()
	advanced := a.lease.cancel != nil && a.lease.bound.Until < a.lease.deadline.UnixMilli()
	a.lease.mu.Unlock()
	if advanced {
		return a.change("release_fence", false, func(x *book.Tx) error {
			if !a.releaseAuthority(x.State, p, x.At) {
				return book.ErrDenied
			}
			return nil
		})
	}
	if err := a.fence(); err != nil {
		return err
	}
	s, err := a.B.View(0)
	if err != nil || !a.releaseAuthority(s, p, max(s.Last, time.Now().UnixMilli())) {
		return book.ErrDenied
	}
	return nil
}

// Use the normal sandbox, enrolled L1 arguments and result parser, but not
// callWithOpts: R has a detached HEAD and must not replace the reviewed task,
// its check IDs or the lease's run set. The pipeline seals this report into
// the one compensation result. L3 previews are not rollback checks.
func (a *attempt) rollbackL1(ctx context.Context, dir, base, sha string) ([]byte, error) {
	s, err := a.B.View(0)
	v := s.LastReleaseStep(a.Project)
	p := s.ReleaseSteps[v.StageKey(book.ReleaseAccepted)].Candidate
	if err != nil || v.Outcome != book.ReleaseIntent || v.Stage != book.ReleaseCompensate || v.Task != a.t.ID ||
		v.SHA != a.t.SHA || v.AttemptID != a.attemptID || base != p.Base || !exactInverse(dir, base, v.SHA, sha) ||
		dir == a.Repo || dir == a.t.Worktree || !filepath.IsAbs(dir) || len(a.Seats) == 0 || (a.L1Cmd == "") == (len(a.Files) == 0) {
		return nil, book.ErrDenied
	}
	scope, err := runtime.IntersectScope(a.t.AllowedPaths, a.Scope)
	if err != nil || len(scope) == 0 || !runtime.WithinScope(dir, v.SHA, sha, scope) || !runtime.Clean(dir, sha) {
		return nil, book.ErrDenied
	}
	var results []string
	for _, file := range a.checks() {
		if file.Kind == "l3_cmd" {
			continue
		}
		j := runtime.Job{ID: "df-" + strings.ToLower(rand.Text()), Task: a.t.ID, Role: "check", Project: a.Project, Space: a.Space,
			Profile: a.t.Profile, Tree: dir, SHA: sha, Main: v.SHA, ReadOnly: true, Seat: a.Seats[0], Scope: scope, ScopeMode: "strict"}
		if ctx.Err() != nil || a.checkJob(&j, file) != nil || a.releaseFence(p) != nil {
			return nil, book.ErrDenied
		}
		r, err := a.invoke(ctx, j)
		if err != nil || ctx.Err() != nil || r.ID != j.ID || r.SHA != sha || r.Verdict != "DONE" || r.Exit != 0 ||
			r.CPU < 0 || r.MiB < 0 || !runtime.Clean(dir, sha) || a.releaseFence(p) != nil {
			return nil, book.ErrDenied
		}
		check, _ := a.checkResult(j, file, r)
		if !verify.Passed(check) || check.Skipped < 0 || check.Failure != "" {
			return nil, book.ErrDenied
		}
		results = append(results, j.ID, file.Kind, file.Path, sha256Hex([]byte(r.Output)))
	}
	if len(results) == 0 {
		return nil, book.ErrDenied
	}
	return json.Marshal([]any{v.ID, base, sha, results})
}

func exactInverse(repo, base, sha, revert string) bool {
	if !release.SHA.MatchString(revert) || revert == sha || revert == base {
		return false
	}
	tree, err := runtime.Git(repo, "rev-parse", base+"^{tree}")
	got, showErr := runtime.Git(repo, "show", "--no-patch", "--format=%P %T", revert, "--")
	return err == nil && showErr == nil && release.SHA.MatchString(tree) && got == sha+" "+tree
}

func outstandingRelease(s book.State, last book.ReleaseStep) bool {
	for _, p := range s.Proofs {
		if p.Task == last.Task && p.AttemptID == last.AttemptID && p.SHA == last.SHA {
			return false
		}
	}
	// A red stop is durable even after the owner chooses to leave it paused.
	for _, q := range s.Questions {
		if q.Task == last.Task && q.Kind == "red_stop" && q.At > last.At {
			return false
		}
	}
	return true
}

// An orphan is not a new dispatch. Never recreate an invocation, push, run
// smoke or consume another compensation on takeover. Only independently
// witnessed effects may close an intent; only a terminal journal can Record.
func (e *Engine) reconcileRelease(s book.State, t book.Task, l book.Lease) error {
	if !e.integration.TryLock() {
		return nil // do not stall the portfolio pulse behind a live publisher
	}
	defer e.integration.Unlock()
	dir, err := e.B.PinnedDir()
	if err != nil {
		return err
	}
	pin, err := e.writerPin(dir, t.ID, true)
	if err != nil {
		return nil
	}
	defer pin.Close()
	last := s.LastReleaseStep(e.Project)
	unchanged := func(live book.State) bool {
		_, active := e.active.Load(l.Token)
		current := live.Leases[t.ID]
		return !active && current.Token == l.Token && sameBinding(current, l) && reflect.DeepEqual(live.Tasks[t.ID], t) &&
			live.LastReleaseStep(e.Project) == last && live.Projects[e.Project] == s.Projects[e.Project]
	}
	live, err := e.B.View(0)
	if err != nil || !unchanged(live) {
		return err
	}
	root := live.ReleaseSteps[last.StageKey(book.ReleaseAccepted)]
	p := root.Candidate
	var heads book.ReleaseHeads
	var receipt string
	var observed bool
	if last.Task == t.ID && last.Outcome != book.ReleaseUncertain && !e.stopped() && e.resumeCandidate(live, t, l, root) {
		heads, receipt, observed = e.observeRelease(live, last, p)
	}
	if last.Task == t.ID && last.Outcome == book.ReleaseIntent {
		evidence := book.ReleaseEvidence{Observed: heads, Outcome: book.ReleaseUncertain, FailureCode: "RELEASE_UNCERTAIN"}
		if observed && landedEffect(live, last, p, heads) {
			evidence.Outcome, evidence.FailureCode = book.ReleaseOK, ""
		}
		raw, _ := json.Marshal([]any{last.ID, last.CandidateSHA256, last.TargetManifestSHA256, evidence, receipt})
		evidence.EvidenceSHA256 = sha256Hex(raw)
		// ReleaseStep must be the only fact in its event. A second crash
		// here resumes at the result, never at the action.
		err = e.B.Change(0, "release_step", func(x *book.Tx) error {
			if !unchanged(x.State) {
				return book.ErrDenied
			}
			if err := release.RecordEvidence(x, last, evidence); err != nil {
				return err
			}
			last = x.LastReleaseStep(e.Project)
			return nil
		})
		if err != nil {
			return err
		}
	}
	finish := func(x *book.Tx) bool {
		if !unchanged(x.State) {
			return false
		}
		if l.Token != "" {
			free := l
			free.Token, free.Until = "", 0
			x.Put(free)
		}
		return true
	}
	stop := func(x *book.Tx) error {
		for _, q := range x.Questions {
			if q.Task == t.ID && q.Status == "open" {
				return nil
			}
		}
		return x.Ask(t, "red_stop", release.ErrUncertain.Error(), false)
	}
	rejected := false
	err = e.B.Change(0, "reconcile_release", func(x *book.Tx) error {
		if !finish(x) {
			return nil
		}
		if observed && heads == last.Observed && !e.stopped() && e.releaseAuthority(x.State, p, x.At) {
			if final, err := x.ReleaseProof(last.ReleaseBinding); err == nil {
				err = release.Record(x, final)
				rejected = err != nil
				return err
			}
		}
		return stop(x)
	})
	if !rejected {
		return err
	}
	// A rejected Record can have staged a proof and a child. Roll back
	// that entire patch before trying to ask the owner.
	return e.B.Change(0, "release_stop", func(x *book.Tx) error {
		if !finish(x) {
			return nil
		}
		return stop(x)
	})
}

func (e *Engine) resumeCandidate(s book.State, t book.Task, l book.Lease, root book.ReleaseStep) bool {
	p := root.Candidate
	if t.Status != "releasing" || root.At <= 1 || root != book.NewReleaseCandidate(t, p, root.TargetManifestSHA256, root.At) ||
		!e.releaseAuthority(s, p, max(s.Last, time.Now().UnixMilli())) {
		return false
	}
	// Rebuild at the original pre-acceptance cut, including the then-live
	// PendingRecovery grant. No mutable task or substitute attempt may take
	// over even when it supplied exactly the same final commit.
	prior, err := e.B.View(root.At - 1)
	old := prior.Leases[t.ID]
	if err != nil || !reflect.DeepEqual(prior.Tasks[t.ID], t) || prior.Projects[e.Project] != s.Projects[e.Project] ||
		old.ID != t.ID || old.Project != e.Project || old.Branch != t.Branch || old.Token == "" || old.Until <= root.At ||
		l.Token != "" && l.Token != old.Token || l.Run != old.Run || !slices.Equal(l.Runs, old.Runs) {
		return false
	}
	rebuilt, ok := reconstructGreenProofAt(prior, t, p.Main, e.verifiedBase(prior), e.baseBranch(), e.checks(), e.Stage3CutoverAt)
	a := attempt{Engine: e, t: t}
	return ok && rebuilt == p && a.loadSpecReviewContext(s) == nil && a.releaseDiff(s, p)
}

// An unchanged set of heads cannot prove CI, smoke, a rollback L1 run or a
// baseline probe happened. Without their committed result those slots freeze.
func landedEffect(s book.State, v book.ReleaseStep, p book.Proof, got book.ReleaseHeads) bool {
	want := v.Expected
	switch v.Stage {
	case book.ReleaseMerge:
		want.Local = p.SHA
	case book.ReleasePush, book.ReleaseRevertPush:
		want.Remote = want.Local
	case book.ReleaseDeploy:
		want.Deployed = p.SHA
	case book.ReleaseReset:
		want.Local = p.Base
	case book.ReleaseRevertFF:
		want.Local = s.ReleaseSteps[v.ResultKey(book.ReleaseCompensate)].RollbackCommit
	case book.ReleaseRestore:
		want.Deployed = p.Base
	default:
		return false
	}
	return got == want
}

// Read only. In particular never call Installed(smoke, Plan(B)): the service
// implements that pair by actually running the post-restore baseline probe.
func (e *Engine) observeRelease(s book.State, last book.ReleaseStep, p book.Proof) (book.ReleaseHeads, string, bool) {
	var h book.ReleaseHeads
	pl, ok := e.Transport.(release.Pipeline)
	if !ok || !e.boundPipeline(pl) {
		return h, "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	plan, err := pl.Runner.Plan(p.SHA)
	if err != nil || plan != (release.Target{Project: e.Project, Repo: e.Repo, Branch: p.Branch, Base: p.Base, SHA: p.SHA,
		ManifestSHA256: last.TargetManifestSHA256, Remote: pl.Binding.Remote, AskPass: pl.AskPass,
		SmokeAction: e.SmokeCmd, SmokeTimeout: time.Duration(e.SmokeTimeoutSeconds) * time.Second}) ||
		pl.Runner.Hygiene(ctx, e.Repo, p.Base, p.SHA) != nil || e.stopped() {
		return h, "", false
	}
	local, err := runtime.Git(e.Repo, "rev-parse", "refs/heads/"+p.Branch)
	if err != nil || !release.SHA.MatchString(local) || checkCheckout(e.Repo, p.Branch, local) != nil {
		return h, "", false
	}
	h.Local = local
	if r := s.ReleaseSteps[last.ResultKey(book.ReleaseCompensate)].RollbackCommit; r != "" && !exactInverse(e.Repo, p.Base, p.SHA, r) {
		return h, "", false
	}
	h.Remote = releaseRemoteHead(ctx, pl)
	if h.Remote == "" || e.stopped() {
		return h, "", false
	}
	installed, err := pl.Runner.Installed(ctx, last.Stage, plan)
	if err != nil || installed != p.Base && installed != p.SHA {
		return h, "", false
	}
	h.Deployed = installed
	var receipt string
	if installed == p.SHA || last.Stage == book.ReleaseRestore || last.Stage == book.ReleaseProbe {
		stage := book.ReleaseDeploy
		if installed == p.Base {
			stage = book.ReleaseRestore
		}
		active, err := pl.Runner.Activation(ctx)
		fields, valid := strict.Object(active)
		if err != nil || !valid || len(fields) != 3 || string(fields["active_sha"]) != `"`+installed+`"` ||
			string(fields["deployment_key"]) != `"`+last.StageKey(stage)+`"` || string(fields["manifest_sha256"]) != `"`+last.TargetManifestSHA256+`"` {
			return h, "", false
		}
		receipt = signedActivation(pl, last, stage, installed, s.ReleaseSteps[last.StageKey(stage)].Expected.Remote)
		if receipt == "" {
			return h, "", false
		}
	}
	current, err := pl.Runner.Plan(p.SHA)
	if err != nil || current != plan || ctx.Err() != nil || e.stopped() || releaseRemoteHead(ctx, pl) != h.Remote {
		return h, "", false
	}
	return h, receipt, checkCheckout(e.Repo, p.Branch, local) == nil && ctx.Err() == nil && !e.stopped()
}

// Match native publication's transport perimeter without acquiring any send
// capability. No checkout config, inherited remote, helpers or URL rewrites.
func releaseRemoteHead(ctx context.Context, pl release.Pipeline) string {
	observe := pl.BindPublication(pl.Project, pl.Repo, pl.Branch)
	if observe == nil || !observe(ctx) {
		return ""
	}
	dir, err := os.MkdirTemp("", "df3-observe-*")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(dir)
	if _, err := runtime.Git(dir, "init", "--bare", "--template="); err != nil {
		return ""
	}
	ref := "refs/heads/" + pl.Branch
	cmd := exec.CommandContext(ctx, "/usr/bin/git", "--no-replace-objects", "-c", "core.hooksPath=/dev/null", "-c", "http.followRedirects=false",
		"-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "credential.helper=", "ls-remote", "--exit-code", pl.Binding.Remote, ref)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ASKPASS=" + pl.AskPass}
	raw, err := release.BoundedOutput(ctx, cmd)
	sha, ok := strings.CutSuffix(string(raw), "\t"+ref+"\n")
	if err != nil || !ok || !release.SHA.MatchString(sha) {
		return ""
	}
	return sha
}

func privateReleaseFile(path string) []byte {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOCTTY, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return nil
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Mode() != 0600 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10+1))
	if err != nil || len(raw) > 64<<10 {
		return nil
	}
	return raw
}

// The service retains the original request line and signed acknowledgement
// together as activation-<stage key>.jsonl beside the pinned site manifest.
// active.json alone (even for the right installed SHA) is not that receipt.
func signedActivation(pl release.Pipeline, v book.ReleaseStep, stage, sha, head string) string {
	dir, id := filepath.Dir(pl.AskPass), v.StageKey(stage)
	manifest := privateReleaseFile(filepath.Join(dir, "site.json"))
	fields := exactReleaseFields(manifest, "binding_sha256", "task", "attempt", "candidate", "l1_sha256",
		"artifacts", "revision", "primary", "tools", "probe", "activation_key")
	var public string
	if fields == nil || sha256Hex(manifest) != v.TargetManifestSHA256 || string(fields["task"]) != `"`+v.Task+`"` ||
		string(fields["attempt"]) != `"`+v.AttemptID+`"` || string(fields["candidate"]) != `"`+v.SHA+`"` || json.Unmarshal(fields["activation_key"], &public) != nil {
		return ""
	}
	raw := privateReleaseFile(filepath.Join(dir, "activation-"+id+".jsonl"))
	line, reply, found := bytes.Cut(raw, []byte{'\n'})
	var req struct {
		Stage, Key, Manifest, SHA, Head, Nonce string
		Previous                               int
	}
	var ack struct {
		Key, SHA, State, Signature string
		PID                        int
	}
	if !found || exactReleaseFields(line, "stage", "key", "manifest", "sha", "head", "nonce", "previous") == nil ||
		exactReleaseFields(reply, "key", "sha", "state", "pid", "signature") == nil ||
		json.Unmarshal(line, &req) != nil || json.Unmarshal(reply, &ack) != nil || req.Stage != stage || req.Key != id ||
		req.Manifest != v.TargetManifestSHA256 || req.SHA != sha || req.Head != head || ack.Key != id || ack.SHA != sha {
		return ""
	}
	if v.Project == "darkfactory" {
		// A stale PID must not acknowledge a later controller. Installed
		// already measured the artifact; require this running binary too.
		var primary string
		if req.Previous <= 1 || ack.State != "resumed" || ack.PID <= 1 || ack.PID != os.Getpid() || ack.PID == req.Previous ||
			json.Unmarshal(fields["primary"], &primary) != nil || !filepath.IsAbs(primary) {
			return ""
		}
		running, err := os.Stat("/proc/self/exe")
		installed, statErr := os.Lstat(primary)
		if err != nil || statErr != nil || !os.SameFile(running, installed) {
			return ""
		}
	} else if req.Previous != 0 || ack.State != "active" || ack.PID != 0 {
		return ""
	}
	nonce, nonceErr := hex.DecodeString(req.Nonce)
	key, keyErr := hex.DecodeString(public)
	sig, sigErr := hex.DecodeString(ack.Signature)
	signed := string(line) + "\n" + ack.State + "\n" + strconv.Itoa(ack.PID) + "\n"
	if nonceErr != nil || len(nonce) != 32 || keyErr != nil || len(key) != ed25519.PublicKeySize || sigErr != nil || !ed25519.Verify(key, []byte(signed), sig) {
		return ""
	}
	return sha256Hex(raw)
}

func exactReleaseFields(raw []byte, names ...string) map[string]json.RawMessage {
	fields, ok := strict.Object(raw)
	if !ok || len(fields) != len(names) {
		return nil
	}
	for _, name := range names {
		if fields[name] == nil || string(fields[name]) == "null" {
			return nil
		}
	}
	return fields
}
