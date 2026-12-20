package engine

import (
	"cmp"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/release"
	"df3/internal/runtime"
	"df3/internal/verify"
	"path/filepath"
	"slices"
	"strings"
)

var (
	errSimplifyDrift    = fault.New("SIMPLIFY_PRE_APPLY_DRIFT", "Checkout changed without a simplification edit. Inspect the worktree before integration")
	errSimplifyRollback = fault.New("SIMPLIFY_ROLLBACK_FAILED", "Could not restore the exact clean approved checkout. Integration is prohibited")
)

func canSimplify(t book.Task, p book.Proof) bool {
	return t.Simplify && t.Role != "teamlead" && !p.L2Skipped && !t.SimplificationAttempted &&
		(t.Simplification == "" || t.Simplification == "pending")
}

func pendingSimplification(t book.Task) bool {
	return t.Simplification == "pending" && t.SimplificationAttempted
}

func skipSimplification(t *book.Task, reason string) {
	t.Simplification, t.SimplifyReason = "skipped", fault.Summary(reason, 300)
	t.SimplifyApplyStarted, t.SimplifiedFromSHA = false, ""
	t.SimplifyDiffSHA256, t.SimplifyHunkSummary, t.SimplifyCheckRunID = "", "", ""
}

// Match runtime.WithinScope: only a trailing slash denotes a directory. NUL
// framing keeps spaces and non-ASCII paths intact without Git path quoting.
func closingFiles(tree, scopeBase, approved string, scope []string) ([]string, error) {
	raw, err := runtime.Git(tree, "diff", "--name-only", "-z", scopeBase, approved)
	if err != nil {
		return nil, err
	}
	var files []string
	for name := range strings.SplitSeq(raw, "\x00") {
		if name != "" && (scope == nil || slices.ContainsFunc(scope, func(p string) bool {
			return p == name || strings.HasSuffix(p, "/") && strings.HasPrefix(name, p)
		})) {
			files = append(files, name)
		}
	}
	return files, nil
}

// Persist coordinates, not source lines or the optional function name after @@.
func summarizeHunks(diff string) string {
	var summary strings.Builder
	inHunk := false
	for line := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
			coords, _, _ := strings.Cut(line[3:], " @@")
			line = "@@ " + coords + " @@"
		case inHunk || !(strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ")):
			continue
		}
		summary.WriteString(line)
		summary.WriteByte('\n')
		if summary.Len() >= 4096 {
			break
		}
	}
	return fault.Summary(summary.String(), 4096)
}

// Called only under a live attempt fence or inside an expired-lease recovery
// transaction. Never reset a different checkout if the task tree disappeared.
func (e *Engine) restoreApproved(t book.Task, approved string) error {
	tree := t.Worktree
	if !release.SHA.MatchString(approved) || tree != filepath.Join(e.Root, t.ID) || tree == e.Repo || t.Branch == "" || t.Branch == e.baseBranch() {
		return errSimplifyRollback
	}
	top, err := runtime.Git(tree, "rev-parse", "--show-toplevel")
	if err != nil || top != tree {
		return errSimplifyRollback
	}
	if _, err = runtime.Git(tree, "checkout", "--force", t.Branch, "--"); err != nil {
		return errSimplifyRollback
	}
	if branch, err := runtime.Git(tree, "branch", "--show-current"); err != nil || branch != t.Branch {
		return errSimplifyRollback
	}
	if _, err = runtime.Git(tree, "reset", "--hard", approved); err != nil {
		return errSimplifyRollback
	}
	if _, err = runtime.Git(tree, "clean", "-fd"); err != nil || !runtime.Clean(tree, approved) {
		return errSimplifyRollback
	}
	return nil
}

// Keep the green proof immutable: no failure path may return a mixture of the
// original review and partial simplification evidence.
type simplifyStage struct {
	*attempt
	original     book.Proof
	scopeBase    string
	scope, files []string
}

func (d *simplifyStage) save() error {
	return d.change("simplify", false, func(x *book.Tx) error {
		d.t.Status = x.Tasks[d.t.ID].Status
		x.Put(d.t)
		return nil
	})
}

func (d *simplifyStage) skipped(reason string) (book.State, book.Proof, error) {
	skipSimplification(&d.t, reason)
	if err := d.save(); err != nil {
		return book.State{}, d.original, err
	}
	s, err := d.B.View(0)
	return s, d.original, err
}

// Every non-editing exit, including a no-op submit, must preserve foreign dirt.
func (d *simplifyStage) guardedSkip(reason string) (book.State, book.Proof, error) {
	if err := d.fence(); err != nil {
		return book.State{}, d.original, err
	}
	if !runtime.Clean(d.t.Worktree, d.original.SHA) || reason == "pre_apply_drift" {
		s, p, err := d.skipped("pre_apply_drift")
		if err != nil {
			return s, p, err
		}
		return s, p, errSimplifyDrift
	}
	return d.skipped(reason)
}

func (d *simplifyStage) rollbackAfterApply(reason string) (book.State, book.Proof, error) {
	if err := d.fence(); err != nil {
		return book.State{}, d.original, err
	}
	if err := d.restoreApproved(d.t, d.original.SHA); err != nil {
		return book.State{}, d.original, err
	}
	d.t.SHA = d.original.SHA
	return d.skipped("rollback: " + reason)
}

func (a *attempt) simplify(s book.State, p book.Proof, effectiveScope []string) (book.State, book.Proof, error) {
	if !canSimplify(a.t, p) {
		return s, p, nil
	}
	err := a.change("simplify_pending", false, func(x *book.Tx) error {
		t := x.Tasks[a.t.ID]
		if !canSimplify(t, p) || !release.Green(x.State, p) {
			return book.ErrDenied
		}
		t.Simplification, t.SimplificationAttempted = "pending", true
		t.SimplifyApplyStarted, t.SimplifiedFromSHA = false, ""
		x.Put(t)
		a.t = t
		return nil
	})
	if err != nil {
		return s, p, err
	}
	d := simplifyStage{attempt: a, original: p, scopeBase: cmp.Or(a.t.BaseAfterDeps, a.main), scope: effectiveScope}
	d.files, err = closingFiles(a.t.Worktree, d.scopeBase, p.SHA, effectiveScope)
	if err != nil {
		return d.guardedSkip("finder_unavailable: closing_snapshot")
	}
	if len(d.files) == 0 {
		return d.guardedSkip("empty_closing_snapshot")
	}
	// A resumed green proof has no in-memory review packet.
	if a.reviewDiff == "" {
		a.reviewDiff, err = runtime.Git(a.t.Worktree, "diff", "--no-ext-diff", "--no-textconv", a.main, p.SHA)
		if err != nil {
			return d.guardedSkip("finder_unavailable: review_diff")
		}
	}
	finder, result, _, err := a.callWithOpts(a.ctx, callOpts{role: "simplify_finder", scopeOverride: d.files, diff: a.reviewDiff})
	if finder.End != 0 {
		a.t.SimplifyFinderRunID = finder.ID
	}
	if err != nil || finder.Status != "ok" {
		return d.guardedSkip("finder_unavailable: " + fault.Text(err, "no eligible seat or valid receipt"))
	}
	if finder.Verdict == "APPROVE" || strings.TrimSpace(result.Finding) == "" {
		return d.guardedSkip("no_findings")
	}
	if finder.Verdict != "REQUEST_CHANGES" || !book.Clean(result.Finding) {
		return d.guardedSkip("finder_unavailable: invalid finding")
	}
	if err := a.fence(); err != nil {
		return s, p, err
	}
	if !runtime.Clean(a.t.Worktree, p.SHA) {
		return d.guardedSkip("pre_apply_drift")
	}
	a.t.SimplifiedFromSHA = p.SHA
	if err := d.save(); err != nil {
		return s, p, err
	}
	return d.apply(result.Finding)
}

func (d *simplifyStage) apply(findings string) (book.State, book.Proof, error) {
	p := d.original
	apply, _, _, err := d.callWithOpts(d.ctx, callOpts{role: "simplify_apply", scopeOverride: d.files, feedbackOverride: findings})
	if err == errSimplifyDrift {
		return d.guardedSkip("pre_apply_drift")
	}
	if !d.t.SimplifyApplyStarted {
		// No writable run was recorded (quota, trust, budget, or lost lease).
		return d.guardedSkip("apply_unavailable")
	}
	if err != nil || apply.Verdict != "DONE" {
		return d.rollbackAfterApply("apply_failed")
	}
	if apply.SHA == p.SHA {
		return d.guardedSkip("no_edits_applied")
	}
	if reason := d.invalidCandidate(apply.SHA); reason != "" {
		return d.rollbackAfterApply(reason)
	}
	diff, err := runtime.Git(d.t.Worktree, "diff", "--no-ext-diff", "--no-textconv", p.SHA, apply.SHA)
	summary := summarizeHunks(diff)
	if err != nil || summary == "" {
		return d.rollbackAfterApply("invalid_diff")
	}
	d.t.SHA = apply.SHA
	if err := d.save(); err != nil {
		return d.rollbackAfterApply("candidate_save_failed")
	}
	var checks []string
	for _, file := range d.checks() {
		r, _, f, err := d.call("check", &file)
		if err != nil || r.Verdict != "DONE" || !verify.Passed(f) {
			return d.rollbackAfterApply("l1_failed: " + file.Path)
		}
		checks = append(checks, f.ID)
	}
	check, _, _, err := d.callWithOpts(d.ctx, callOpts{
		role: "simplify_check", compareBaseSHA: p.SHA, diff: diff,
		scopeOverride: d.files, hardExcept: []string{apply.Family},
	})
	if err != nil || check.Verdict != "APPROVE" {
		return d.rollbackAfterApply("hunk_check_rejected")
	}
	d.t.Simplification, d.t.SimplifyReason = "done", "verified"
	d.t.SimplifyDiffSHA256, d.t.SimplifyHunkSummary = sha256Hex([]byte(diff)), summary
	d.t.SimplifyCheckRunID = check.ID
	p.SimplifiedFrom, p.SHA, p.Hygiene = p.SHA, apply.SHA, apply.SHA
	p.SimplifyFinder, p.SimplifyApply, p.SimplifyCheck = d.t.SimplifyFinderRunID, apply.ID, check.ID
	p.SimplifyL1, p.SimplifyDiffSHA256 = strings.Join(checks, ","), d.t.SimplifyDiffSHA256
	if err := d.save(); err != nil {
		return d.rollbackAfterApply("proof_save_failed")
	}
	s, err := d.B.View(0)
	if err != nil {
		return s, p, err
	}
	if !release.Green(s, p) {
		return d.rollbackAfterApply("proof_invalid")
	}
	return s, p, nil
}

func (d *simplifyStage) invalidCandidate(sha string) string {
	tree := d.t.Worktree
	if !runtime.Clean(tree, sha) {
		return "dirty_candidate"
	}
	if _, err := runtime.Git(tree, "merge-base", "--is-ancestor", d.original.SHA, sha); err != nil {
		return "invalid_ancestry"
	}
	if !runtime.WithinScope(tree, d.original.SHA, sha, d.files) || !runtime.WithinScope(tree, d.scopeBase, sha, d.scope) {
		return "out_of_scope"
	}
	if d.t.FastTrack && runtime.CheckFastTrack(tree, d.scopeBase, sha, d.t.UrgentIncident) != nil {
		return "fast_track_exceeded"
	}
	if runtime.Inspect(tree, d.main, sha) != nil {
		return "hygiene_failed"
	}
	if spec, _ := book.LookupProfile(d.t.Profile); spec.StrictSecurityGate && spec.Name == book.ProfileHardened {
		diff, err := runtime.Git(tree, "diff", "--no-ext-diff", "--no-textconv", d.main, sha)
		if err != nil || runtime.SensitiveDiff(diff) {
			return "security_gate"
		}
	}
	return ""
}
