package runtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/strict"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// MaxConfinedBundleBytes bounds the raw Git bundle payload carried over the
// HMAC-authenticated receipt socket from a confined bwrap-rw worker.
const MaxConfinedBundleBytes = 1 << 20

const maxMailboxRequestBytes = 4 << 20

// A private Unix listener lives for exactly one terminal. A rejected submission
// leaves it open so the agent can correct the error within the same lease.
type Submission struct {
	Command, Run, SHA, Evidence, Verdict, Finding, Dir string
	Steps                                              []Step
	Bundle                                             []byte `json:",omitempty"`
	NoChanges                                          bool   `json:",omitempty"`
}

// A mailbox capability authorizes work, never metering. Reject extra fields
// (including counter lookalikes) even on an otherwise authenticated request.
func (s *Submission) UnmarshalJSON(data []byte) error {
	type wire Submission
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode((*wire)(s))
}

type response struct {
	OK      bool
	Message string
	Context *Job
}

// Socket paths and run IDs can be observed by other seats. Bind both halves
// of each exchange to a fresh challenge and a terminal-only capability.
type envelope struct {
	Body []byte
	MAC  []byte
}

func authenticate(key, side string, challenge, payload []byte) []byte {
	h := hmac.New(sha256.New, []byte(key))
	h.Write([]byte("df3/" + side + "/"))
	h.Write(challenge)
	h.Write(payload)
	return h.Sum(nil)
}

func sign(w io.Writer, key, side string, challenge []byte, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(envelope{Body: b, MAC: authenticate(key, side, challenge, b)})
}

func verifyMessage(r io.Reader, key, side string, challenge []byte, dest any) error {
	var v envelope
	if key == "" || json.NewDecoder(r).Decode(&v) != nil || !hmac.Equal(v.MAC, authenticate(key, side, challenge, v.Body)) {
		return fault.New("RUN_AUTH", "Use the original terminal environment for this run")
	}
	if strict.Decode(v.Body, dest) != nil {
		return fault.New("RUN_FORMAT", "Malformed submission or reply")
	}
	return nil
}

func ParseSteps(raw []byte) ([]Step, error) {
	var steps []Step
	if strict.Decode(raw, &steps) != nil {
		var wrapped struct{ Steps []Step }
		if strict.Decode(raw, &wrapped) != nil || wrapped.Steps == nil {
			return nil, fault.New("PLAN_FORMAT", "Expected a JSON array of steps or an object with Steps. Model is a seat object from dfc context")
		}
		steps = wrapped.Steps
	}
	return steps, nil
}

func (j Job) ValidatePlan(steps []Step) error {
	if len(steps) == 0 || len(steps) > 64 {
		return fault.New("PLAN_SIZE", "Provide between one and 64 steps")
	}
	for i := range steps {
		s := &steps[i]
		if s.Model == (Seat{}) && len(j.Pool) > 0 {
			s.Model = j.Pool[0]
		}
		if !s.Model.Eligible("worker") || !slices.Contains(j.Pool, s.Model) {
			return fault.New("PLAN_MODEL", fmt.Sprintf("Step %d must use a worker seat from Pool", i))
		}
		if s.Priority < 1 || s.Priority > 5 || !book.Clean(s.Title) || !ModelsAllowed(s.Title+" "+s.Exception) || book.Sensitive(s.Exception) {
			return fault.New("PLAN_FIELDS", fmt.Sprintf("Step %d needs a clean title, permitted model and priority 1 to 5", i))
		}
		if _, err := PlanEffort(*s); err != nil {
			return fault.New("PLAN_STACK", fmt.Sprintf("Step %d needs a stack and brownfield, bluefield or greenfield. New services require go, rust, react19 or an approved ML_DSP_EXCEPTION", i))
		}
		seen := map[int]bool{}
		for _, d := range s.Deps {
			if d < 0 || d >= i || seen[d] {
				return fault.New("PLAN_DAG", fmt.Sprintf("Step %d dependencies must be distinct earlier zero-based indexes", i))
			}
			seen[d] = true
		}
	}
	return nil
}

func (j Job) validate(v Submission) (Result, error) {
	return j.validatePinned(v, "")
}

// A crash can leave only the committed mailbox reply. Reconstruct the
// command from the assigned role; never let a spool file select another
// role, skip the work gates or promote a bare SHA to a worker submission.
func (j Job) revalidatePending(r Result, gitDir string) (Result, error) {
	v := Submission{Run: r.ID, Dir: j.Tree, SHA: r.SHA, Verdict: r.Verdict, Evidence: r.Evidence,
		Finding: r.Finding, NoChanges: r.NoChanges, Steps: r.Steps}
	switch {
	case r.Verdict == "DONE" && j.Role == "teamlead":
		v.Command = "plan"
	case r.Verdict == "DONE" && IsWritableRole(j.Role):
		v.Command = "submit"
	default:
		v.Command = "verdict"
	}
	checked, err := j.validatePinned(v, gitDir)
	if err != nil {
		return Result{}, err
	}
	if checked.SHA != r.SHA || checked.Verdict != r.Verdict {
		return Result{}, book.ErrDenied
	}
	checked.Nonce = r.Nonce
	return checked, nil
}

func (j Job) validatePinned(v Submission, gitDir string) (Result, error) {
	r := Result{ID: j.ID, SHA: j.SHA}
	if v.Run != j.ID || j.Tree != v.Dir {
		return Result{}, fault.New("RUN_BINDING", "Use the current run ID and run df3 from its worktree root")
	}
	if v.NoChanges && (v.Command != "submit" || j.Role != "simplify_apply" || v.SHA != j.SHA || len(v.Bundle) != 0) {
		return Result{}, fault.New("GIT_ANCESTRY", "Only an unchanged simplify_apply may omit the candidate commit")
	}
	switch {
	case v.Command == "verdict" && v.Verdict == "LIMIT":
		r.Verdict = "LIMIT"
	case v.Command == "plan" && j.Role == "teamlead":
		if err := j.ValidatePlan(v.Steps); err != nil {
			return Result{}, err
		}
		r.Verdict = "DONE"
		r.Steps = v.Steps
	case v.Command == "submit" && IsWritableRole(j.Role) && !j.ReadOnly:
		r.Evidence = fault.Summary(v.Evidence, 1800)
		if r.Evidence == "" || !ModelsAllowed(r.Evidence) {
			return Result{}, fault.New("SUBMIT_EVIDENCE", "Provide a short --evidence summary of commands and results without private data")
		}
		r.Verdict = "DONE"
		r.SHA = v.SHA
		r.NoChanges = j.Role == "simplify_apply" && v.SHA == j.SHA
	case v.Command == "verdict" && IsReviewRole(j.Role) && j.ReadOnly:
		switch v.Verdict {
		case "APPROVE":
			if isSimplifyReview(j.Role) && v.Finding != "" {
				return Result{}, fault.New("REVIEW_FINDING", "Use REQUEST_CHANGES when reporting a finding")
			}
		case "DEADLOCK":
			if isSimplifyReview(j.Role) {
				return Result{}, fault.New("REVIEW_VALUE", "Simplify requires APPROVE or REQUEST_CHANGES")
			}
		case "REQUEST_CHANGES":
			r.Finding = fault.Summary(v.Finding, 2400)
			if r.Finding == "" {
				return Result{}, fault.New("REVIEW_FINDING", "Provide a clean non-empty --finding")
			}
			if !isSimplifyReview(j.Role) && (!ModelsAllowed(r.Finding) || !strings.HasPrefix(r.Finding, "P0 ") && !strings.HasPrefix(r.Finding, "P1 ")) {
				return Result{}, fault.New("REVIEW_FINDING", "Give a concrete --finding beginning with P0 or P1 followed by a space")
			}
		default:
			return Result{}, fault.New("REVIEW_VALUE", "Use APPROVE, REQUEST_CHANGES, DEADLOCK or LIMIT")
		}
		r.Verdict = v.Verdict
	default:
		return Result{}, fault.New("ROLE_MISMATCH", "This command is not assigned to your role. Use dfc context")
	}
	warning, err := j.checkReceiptPinned(r, gitDir)
	if err == nil && v.Command == "submit" && j.Role == "worker" && v.SHA == j.SHA {
		return Result{}, fault.New("GIT_ANCESTRY", "The candidate must strictly descend from the assigned commit")
	}
	r.Warning = warning
	return r, err
}

func confinedGit(ctx context.Context, dir string, args ...string) (string, error) {
	options := []string{
		"-C", dir,
		"--no-pager", "--no-replace-objects",
		"-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never",
		"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false",
	}
	c := exec.CommandContext(ctx, gitBinary, append(options, args...)...)
	env := []string{
		"PATH=/usr/bin:/bin",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_ASKPASS=",
	}
	for _, k := range []string{"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_DIR", "GIT_WORK_TREE", "TMPDIR"} {
		if val, ok := os.LookupEnv(k); ok && val != "" {
			env = append(env, k+"="+val)
		}
	}
	c.Env = env
	var out bytes.Buffer
	c.Stdout = &out
	if err := c.Run(); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

func envCompatStrict(primary, legacy string) (string, bool) {
	pv := os.Getenv(primary)
	lv := os.Getenv(legacy)
	if pv != "" && lv != "" && subtle.ConstantTimeCompare([]byte(pv), []byte(lv)) != 1 {
		return "", false
	}
	if pv != "" {
		return pv, true
	}
	return lv, true
}

func buildConfinedBundle(ctx context.Context, dir string) ([]byte, error) {
	baseSHA, ok := envCompatStrict("DF_BASE_SHA", "DF3_BASE_SHA")
	if !ok || !objectID.MatchString(baseSHA) {
		return nil, fault.New("CONFINED_BASE_MISSING", "Confined Git submission requires a valid 40-hex DF_BASE_SHA")
	}
	headSHA, err := confinedGit(ctx, dir, "rev-parse", "HEAD")
	if err != nil || !objectID.MatchString(headSHA) {
		return nil, fault.New("DIRTY_TREE", "Unable to resolve HEAD in confined worktree")
	}
	if headSHA == baseSHA {
		return nil, fault.New("BUNDLE_REQUIRED", "Commit changes on top of the assigned base before submitting")
	}
	tmp, err := os.CreateTemp("", "df3-bundle-*.bundle")
	if err != nil {
		return nil, fault.New("BUNDLE_CREATE", "Unable to create temporary Git bundle file")
	}
	tmpPath := tmp.Name()
	_ = tmp.Chmod(0600)
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	if _, err := confinedGit(ctx, dir, "bundle", "create", tmpPath, baseSHA+"..HEAD"); err != nil {
		return nil, fault.New("BUNDLE_CREATE", "Unable to create Git bundle for confined commits")
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		return nil, fault.New("BUNDLE_CREATE", "Unable to read created Git bundle")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxConfinedBundleBytes+1))
	if err != nil {
		return nil, fault.New("BUNDLE_CREATE", "Unable to read created Git bundle")
	}
	if len(data) > MaxConfinedBundleBytes {
		return nil, fault.New("BUNDLE_TOO_LARGE", "Confined Git bundle exceeds 1 MiB limit")
	}
	return data, nil
}

// Confined Git has its own HEAD and index. Verify them here, then let the
// mailbox independently authorize the role and check the pinned host checkout.
func prepareConfinedSubmission(ctx context.Context, v *Submission) error {
	base, ok := envCompatStrict("DF_BASE_SHA", "DF3_BASE_SHA")
	if ok && objectID.MatchString(base) && v.SHA == base {
		head, err := confinedGit(ctx, v.Dir, "rev-parse", "HEAD")
		if err != nil || head != base {
			return fault.New("DIRTY_TREE", "Submit the full current HEAD")
		}
		if status, err := confinedGit(ctx, v.Dir, "status", "--porcelain=v1", "--untracked-files=all"); err != nil || status != "" {
			return fault.New("DIRTY_TREE", "An unchanged submission requires a clean checkout")
		}
		v.NoChanges = true
		return nil
	}
	bundle, err := buildConfinedBundle(ctx, v.Dir)
	v.Bundle = bundle
	return err
}

func Send(ctx context.Context, v Submission, w io.Writer) error {
	socket, sockOK := envCompatStrict("DF_RUN_RECEIPT", "DF3_RUN_RECEIPT")
	key, keyOK := envCompatStrict("DF_RUN_PROOF", "DF3_RUN_PROOF")
	runID, runOK := envCompatStrict("DF_RUN_ID", "DF3_RUN_ID")
	confinedGit, confinedOK := envCompatStrict("DF_CONFINED_GIT", "DF3_CONFINED_GIT")
	if !sockOK || !keyOK || !runOK || !confinedOK || !filepath.IsAbs(socket) || v.Run == "" || v.Run != runID || key == "" {
		return fault.New("RUN_ENV", "Use the assigned --run ID and keep DF_RUN_ID, DF_RUN_RECEIPT and DF_RUN_PROOF in the original terminal environment")
	}
	if len(v.Bundle) > MaxConfinedBundleBytes {
		return fault.New("BUNDLE_TOO_LARGE", "Confined Git bundle exceeds 1 MiB limit")
	}
	dir, err := os.Getwd()
	if err != nil {
		return fault.New("RUN_CWD", "Return to the assigned worktree")
	}
	v.Dir = dir
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if v.Command == "submit" && confinedGit == "1" && len(v.Bundle) == 0 {
		if err := prepareConfinedSubmission(ctx, &v); err != nil {
			return err
		}
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return fault.New("RUN_CLOSED", "Receipt expired, already accepted or controller disconnected")
	}
	defer conn.Close()
	end, _ := ctx.Deadline()
	_ = conn.SetDeadline(end)
	hello := make([]byte, 2*sha256.Size)
	challenge := hello[:sha256.Size]
	if _, err := io.ReadFull(conn, hello); err != nil || !hmac.Equal(hello[sha256.Size:], authenticate(key, "hello", challenge, nil)) {
		return fault.New("RUN_AUTH", "Controller identity does not match this terminal")
	}
	if sign(conn, key, "request", challenge, v) != nil {
		return fault.New("RUN_SEND", "Controller connection failed")
	}
	var reply response
	if verifyMessage(io.LimitReader(conn, 12<<20), key, "reply", challenge, &reply) != nil {
		return fault.New("RUN_ACK", "Controller did not acknowledge the submission. Check df3 status")
	}
	if !reply.OK {
		return fault.New("REJECTED", reply.Message)
	}
	if reply.Context != nil {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(reply.Context)
	}
	_, err = fmt.Fprintln(w, reply.Message)
	return err
}

func resolveCanonicalGitDir(workTree string) (string, error) {
	if workTree == "" || !filepath.IsAbs(workTree) {
		return "", fault.New("GITDIR_TAMPERED", "Worktree path must be an absolute Git repository")
	}
	raw, err := Git(workTree, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil || raw == "" {
		return "", fault.New("GITDIR_TAMPERED", "Unable to resolve canonical Git directory for worktree")
	}
	real, err := filepath.EvalSymlinks(raw)
	if err != nil || real == "" {
		return "", fault.New("GITDIR_TAMPERED", "Unable to canonicalize Git directory for worktree")
	}
	return real, nil
}

func verifyWorktreeGitDir(workTree, pinnedGitDir string) error {
	if workTree == "" || pinnedGitDir == "" {
		return fault.New("GITDIR_TAMPERED", "Missing pinned Git directory")
	}
	dotGit := filepath.Join(workTree, ".git")
	st, err := os.Lstat(dotGit)
	if err != nil || st.Mode()&os.ModeSymlink != 0 {
		return fault.New("GITDIR_TAMPERED", "Worktree .git entry is missing or symlinked")
	}
	var candidate string
	if st.IsDir() {
		candidate = dotGit
	} else if st.Mode().IsRegular() {
		if st.Size() <= 0 || st.Size() > 4096 {
			return fault.New("GITDIR_TAMPERED", "Worktree .git pointer file has invalid size")
		}
		raw, err := os.ReadFile(dotGit)
		if err != nil {
			return fault.New("GITDIR_TAMPERED", "Unable to read worktree .git pointer file")
		}
		line := strings.TrimRight(string(raw), "\r\n")
		if strings.ContainsAny(line, "\r\n\x00") || !strings.HasPrefix(line, "gitdir: ") {
			return fault.New("GITDIR_TAMPERED", "Worktree .git pointer file was tampered")
		}
		ptr := strings.TrimPrefix(line, "gitdir: ")
		if ptr == "" {
			return fault.New("GITDIR_TAMPERED", "Worktree .git pointer file is empty")
		}
		if !filepath.IsAbs(ptr) {
			// Join would collapse link/.. before resolving the link, unlike Git
			// and the kernel. Let EvalSymlinks walk the original components.
			ptr = workTree + string(filepath.Separator) + ptr
		}
		candidate = ptr
	} else {
		return fault.New("GITDIR_TAMPERED", "Worktree .git entry has invalid type")
	}
	real, err := filepath.EvalSymlinks(candidate)
	if err != nil || real != pinnedGitDir {
		return fault.New("GITDIR_TAMPERED", "Worktree .git no longer points to the pinned host Git directory")
	}
	return nil
}

func bundleHeadSHA(listHeadsOutput string) (string, bool) {
	sha, ref, ok := strings.Cut(strings.TrimSuffix(listHeadsOutput, "\n"), " ")
	if !ok || ref != "HEAD" || !objectID.MatchString(sha) {
		return "", false
	}
	return sha, true
}

type mailboxHooks struct {
	afterCAS     func()
	beforeCommit func([]byte)
	afterCommit  func()
}

type mailbox struct {
	*net.UnixListener
	key          string
	pinnedGitDir string
	confinedGit  bool
	hooks        mailboxHooks
	accepted     chan Result
	done         chan struct{}
	once         sync.Once
}

func openMailbox(ctx context.Context, root, path string, t ticket) (*mailbox, error) {
	return openMailboxWithHooks(ctx, root, path, t, mailboxHooks{})
}

func openMailboxWithHooks(ctx context.Context, root, path string, t ticket, hooks mailboxHooks) (*mailbox, error) {
	pinnedGitDir, err := resolveCanonicalGitDir(t.Job.Tree)
	if err != nil {
		return nil, err
	}
	if t.Terminal != nil && t.Terminal.GitPin != "" && t.Terminal.GitPin != usageDigest([]byte(pinnedGitDir)) {
		return nil, fault.New("GITDIR_TAMPERED", "Worktree Git directory changed before the terminal launch")
	}
	socket := filepath.Join(root, rand.Text()+".sock")
	if len(socket) > 106 {
		return nil, fault.New("SOCKET_PATH", "Use a shorter terminalroot path for the local Unix socket")
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, fault.New("SOCKET_OPEN", "Check terminalroot ownership, permissions and mount type")
	}
	if err = os.Chmod(socket, 0600); err != nil {
		l.Close()
		return nil, err
	}
	m := &mailbox{
		UnixListener: l,
		key:          rand.Text() + rand.Text(),
		pinnedGitDir: pinnedGitDir,
		confinedGit:  t.Terminal != nil && t.Terminal.ConfinedGit,
		hooks:        hooks,
		accepted:     make(chan Result, 1),
		done:         make(chan struct{}),
	}
	go m.listen(ctx, t, path)
	return m, nil
}
func (m *mailbox) stop() { m.once.Do(func() { _ = m.Close(); <-m.done }) }

// fetchConfinedBundle treats even a single advertised HEAD as untrusted: its
// pack can contain arbitrary additional objects. Unpack only in quarantine,
// then rebuild the reachable range for a local, single-ref fetch by the host.
func (m *mailbox) fetchConfinedBundle(j Job, v Submission, tempRef string) error {
	stage, err := os.MkdirTemp("", "df3-handoff-*")
	if err != nil {
		return fault.New("BUNDLE_STORAGE", "Unable to create private Git quarantine")
	}
	defer os.RemoveAll(stage)
	raw := filepath.Join(stage, "incoming.bundle")
	if err := os.WriteFile(raw, v.Bundle, 0600); err != nil {
		return err
	}
	if _, err := GitPinned(m.pinnedGitDir, j.Tree, "bundle", "verify", raw); err != nil {
		return fault.New("BUNDLE_INVALID", "Confined Git bundle failed verification against host repository")
	}
	heads, err := GitPinned(m.pinnedGitDir, j.Tree, "bundle", "list-heads", raw)
	if sha, ok := bundleHeadSHA(heads); err != nil || !ok || sha != v.SHA {
		return fault.New("BUNDLE_SHA_MISMATCH", "Confined Git bundle must advertise only the submitted HEAD")
	}
	objects, err := GitPinned(m.pinnedGitDir, j.Tree, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil || !filepath.IsAbs(objects) || strings.ContainsAny(objects, "\r\n") {
		return fault.New("BUNDLE_STORAGE", "Cannot pin host alternate object directory")
	}
	gitDir := filepath.Join(stage, ".git")
	quarantine := func(args ...string) (string, error) { return GitPinned(gitDir, stage, args...) }
	if _, err := quarantine("init", "--quiet", "--template=", "-b", "candidate"); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(gitDir, "objects", "info", "alternates"), []byte(objects+"\n"), 0600); err != nil {
		return err
	}
	// Give bundle prerequisites a reachable base without copying host refs.
	if _, err := quarantine("update-ref", "HEAD", j.SHA); err != nil {
		return err
	}
	if _, err := quarantine("-c", "transfer.fsckObjects=true", "bundle", "unbundle", raw); err != nil {
		return fault.New("BUNDLE_UNBUNDLE", "Unable to unpack confined Git bundle in quarantine")
	}
	if kind, err := quarantine("cat-file", "-t", v.SHA); err != nil || kind != "commit" {
		return fault.New("BUNDLE_INVALID", "Submitted HEAD must be a commit")
	}
	if _, err := quarantine("merge-base", "--is-ancestor", j.SHA, v.SHA); err != nil {
		return err
	}
	if _, err := quarantine("update-ref", "HEAD", v.SHA, j.SHA); err != nil {
		return err
	}
	verified := filepath.Join(stage, "verified.bundle")
	if _, err := quarantine("bundle", "create", verified, j.SHA+"..HEAD"); err != nil {
		return fault.New("BUNDLE_INVALID", "Unable to repack the verified commit range")
	}
	// Only this controller-generated file may cross the quarantine boundary.
	_, err = GitPinned(m.pinnedGitDir, j.Tree, "-c", "protocol.file.allow=always", "-c", "fetch.fsckObjects=true",
		"fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--no-auto-maintenance", verified, "HEAD:"+tempRef)
	return err
}

// lockPinnedHead holds Git's own HEAD and referent locks through publication.
// An unlocked rev-parse would not serialize us against an independent commit.
func lockPinnedHead(gitDir, tree, branchRef, sha string) (release func(), err error) {
	// The lease may be cancelled during rollback. Keep the verify transaction
	// alive until the caller explicitly releases it, not just until ctx.Done.
	cmd := gitPinnedCommand(context.Background(), gitDir, tree, "update-ref", "--stdin")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := startGit(cmd); err != nil {
		return nil, err
	}
	release = func() {
		_, _ = io.WriteString(in, "abort\n") // verify only; never write a ref
		_ = in.Close()
		_ = cmd.Wait()
	}
	reply := bufio.NewScanner(out)
	_, err = fmt.Fprintf(in, "start\nverify HEAD %s\nprepare\n", sha)
	if err != nil || !reply.Scan() || reply.Text() != "start: ok" || !reply.Scan() || reply.Text() != "prepare: ok" {
		release()
		return nil, fault.New("BRANCH_CHANGED", "HEAD moved or could not be locked before index sync")
	}
	if head, err := GitPinned(gitDir, tree, "symbolic-ref", "--quiet", "HEAD"); err != nil || head != branchRef {
		release()
		return nil, fault.New("BRANCH_CHANGED", "Return to the assigned df3 task branch")
	}
	return release, nil
}

func syncPinnedIndex(gitDir, tree, branchRef, sha string) (func(), error) {
	release, err := lockPinnedHead(gitDir, tree, branchRef, sha)
	if err != nil {
		return nil, err
	}
	if _, err := GitPinned(gitDir, tree, "read-tree", "--reset", sha); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (m *mailbox) handleBundleSubmission(ctx context.Context, t ticket, path string, v Submission) (result Result, committed bool, err error) {
	// Step 1: Pre-validate binding, role, bundle size, SHA, evidence, and canonical .git pointer before touching any Git ref.
	if v.Run != t.Job.ID || t.Job.Tree != v.Dir {
		return Result{}, false, fault.New("RUN_BINDING", "Use the current run ID and run df3 from its worktree root")
	}
	if v.Command != "submit" || !IsWritableRole(t.Job.Role) || t.Job.ReadOnly {
		return Result{}, false, fault.New("ROLE_MISMATCH", "This command is not assigned to your role. Use dfc context")
	}
	if len(v.Bundle) > MaxConfinedBundleBytes {
		return Result{}, false, fault.New("BUNDLE_TOO_LARGE", "Confined Git bundle exceeds 1 MiB limit")
	}
	unchanged := t.Job.Role == "simplify_apply" && v.SHA == t.Job.SHA && len(v.Bundle) == 0
	if len(v.Bundle) == 0 && !unchanged {
		return Result{}, false, fault.New("BUNDLE_REQUIRED", "Confined submissions require a Git bundle")
	}
	if !objectID.MatchString(v.SHA) || !objectID.MatchString(t.Job.SHA) {
		return Result{}, false, fault.New("DIRTY_TREE", "Submit a valid 40-hex commit SHA")
	}
	if !unchanged && (v.SHA == t.Job.SHA || v.NoChanges) {
		return Result{}, false, fault.New("GIT_ANCESTRY", "The candidate must strictly descend from the assigned commit")
	}
	ev := fault.Summary(v.Evidence, 1800)
	if ev == "" || !ModelsAllowed(ev) {
		return Result{}, false, fault.New("SUBMIT_EVIDENCE", "Provide a short --evidence summary of commands and results without private data")
	}
	if err := verifyWorktreeGitDir(t.Job.Tree, m.pinnedGitDir); err != nil {
		return Result{}, false, err
	}

	// Step 2: Check the assigned branch before importing any objects.
	if t.Job.Branch == "" {
		return Result{}, false, fault.New("BRANCH_CHANGED", "Assigned df3 task branch is required for confined bundle handoff")
	}
	branchRef := "refs/heads/" + t.Job.Branch
	if unchanged {
		// No import, ref update or index reset: staged host changes must fail validation.
		release, err := lockPinnedHead(m.pinnedGitDir, t.Job.Tree, branchRef, t.Job.SHA)
		if err != nil {
			return Result{}, false, err
		}
		defer release()
		return m.validateAndCommit(ctx, t, path, v)
	}
	headRef, err := GitPinned(m.pinnedGitDir, t.Job.Tree, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || headRef != branchRef {
		return Result{}, false, fault.New("BRANCH_CHANGED", "Return to the assigned df3 task branch")
	}

	tempRef := "refs/df3-handoff/" + t.Job.ID
	if err := m.fetchConfinedBundle(t.Job, v, tempRef); err != nil {
		return Result{}, false, err
	}
	defer func() {
		_, _ = GitPinned(m.pinnedGitDir, t.Job.Tree, "update-ref", "-d", tempRef, v.SHA)
	}()
	if got, err := GitPinned(m.pinnedGitDir, t.Job.Tree, "rev-parse", "--verify", tempRef); err != nil || got != v.SHA {
		return Result{}, false, fault.New("BUNDLE_SHA_MISMATCH", "Fetched commit differs from the verified HEAD")
	}

	// Step 3: Guarded publication with CAS-safe rollback and one single commit point (Atomic(.pending)).
	if _, err := GitPinned(m.pinnedGitDir, t.Job.Tree, "update-ref", branchRef, v.SHA, t.Job.SHA); err != nil {
		return Result{}, false, err
	}
	defer func() {
		if !committed {
			if _, rbErr := GitPinned(m.pinnedGitDir, t.Job.Tree, "update-ref", branchRef, t.Job.SHA, v.SHA); rbErr == nil {
				if release, err := syncPinnedIndex(m.pinnedGitDir, t.Job.Tree, branchRef, t.Job.SHA); err == nil {
					release()
				}
			}
		}
	}()

	if m.hooks.afterCAS != nil {
		m.hooks.afterCAS()
	}

	release, err := syncPinnedIndex(m.pinnedGitDir, t.Job.Tree, branchRef, v.SHA)
	if err != nil {
		return Result{}, false, err
	}
	defer release() // release before any rollback CAS
	return m.validateAndCommit(ctx, t, path, v)
}

// Direct and confined receipts share exactly one commit point.
func (m *mailbox) validateAndCommit(ctx context.Context, t ticket, path string, v Submission) (Result, bool, error) {
	if v.Run == t.Job.ID && t.Job.Tree == v.Dir {
		if err := verifyWorktreeGitDir(t.Job.Tree, m.pinnedGitDir); err != nil {
			return Result{}, false, err
		}
	}
	result, err := t.Job.validatePinned(v, m.pinnedGitDir)
	if err != nil {
		return Result{}, false, err
	}
	if err := verifyWorktreeGitDir(t.Job.Tree, m.pinnedGitDir); err != nil {
		return Result{}, false, err
	}
	result.Nonce = t.Nonce
	data, err := json.Marshal(result)
	if err != nil {
		return Result{}, false, err
	}
	if m.hooks.beforeCommit != nil {
		m.hooks.beforeCommit(data)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, false, err
	}
	if err := Atomic(path+".pending", data); err != nil {
		return Result{}, false, err
	}
	return result, true, nil
}

func (m *mailbox) listen(ctx context.Context, t ticket, path string) {
	defer close(m.done)
	defer m.Close()
	stop := context.AfterFunc(ctx, func() { _ = m.Close() })
	defer stop()
	for {
		conn, err := m.AcceptUnix()
		if err != nil {
			return
		}
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
		challenge := make([]byte, sha256.Size)
		rand.Read(challenge)
		if _, err = conn.Write(append(challenge, authenticate(m.key, "hello", challenge, nil)...)); err != nil {
			conn.Close()
			continue
		}
		var v Submission
		var result Result
		var reply response
		committed := false
		if err = verifyMessage(io.LimitReader(conn, maxMailboxRequestBytes), m.key, "request", challenge, &v); err != nil {
			conn.Close()
			continue
		} else if v.Command == "context" && v.Run == t.Job.ID && v.Dir == t.Job.Tree {
			brief := SanitizeReviewJob(t.Job)
			brief.Tree = "."
			brief.Diff = ""
			reply.Context = &brief
		} else if len(v.Bundle) > 0 || m.confinedGit && v.Command == "submit" {
			result, committed, err = m.handleBundleSubmission(ctx, t, path, v)
		} else {
			result, committed, err = m.validateAndCommit(ctx, t, path, v)
		}
		if committed && m.hooks.afterCommit != nil {
			m.hooks.afterCommit()
		}
		if !committed && ctx.Err() != nil {
			err = ctx.Err()
		}
		reply.OK = err == nil
		reply.Message = "df3 accepted " + t.Job.Task + " " + result.Verdict
		if err != nil {
			reply.Message = fault.Text(err, "RECEIPT_STORAGE · Check the private controller spool")
		}
		_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
		_ = sign(conn, m.key, "reply", challenge, reply)
		conn.Close()
		if err == nil && reply.Context == nil {
			m.accepted <- result
			return
		}
	}
}
