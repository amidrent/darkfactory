# Wave 2-B Specification: True Parallelism — Disjoint-AllowedPaths Merge Queue, Mechanical Auto-Rebase, Worktree GC & 4-Slot Diamond Execution (`D-142`)

**Status:** Final Round 3 Sign-Off (`dfc spec-review --previous-id SR83`, closing sole remaining `W2B-LOCAL-IGNORED` finding)
**Project:** `darkfactory` (`~/projects/darkfactory`)
**Directive:** `D-142` (Owner & CTO Unified Acceleration Plan — Wave B, immediately following Wave A `[LIVE VERIFIED]` at `69c4c9c1`)
**Target Plan:** [wave2-b-parallelism-plan.json](wave2-b-parallelism-plan.json) (`wave2-b-parallelism-v5`, 4-ticket diamond)

---

## 1. Problem & Goals

Today `dfc` cannot realize true multi-ticket parallelism on a single repository:
1. **False `BASE_MOVED` invalidation (`v3/internal/runtime/gates.go:206-211`):** `Job.checkHeadPinned` fails any running worker or `5A`/`5B` review receipt with `BASE_MOVED` whenever `refs/heads/<baseBranch>` advances past `j.Main` — even when the sibling commit that landed on `main` has 100% disjoint `AllowedPaths` (`D-103`) and disjoint changed files.
2. **No serialized Merge Queue or mechanical auto-rebase:** Accepted tasks (`book.Proof` green) have no local fast-forward integration path when `publish: false` (`darkfactory`), and when `main` advances from `M0` to `M1` while a disjoint sibling `B` completes, `B` has no mechanical `git rebase` + fast post-rebase L1 path to land onto `M1` without re-running the worker LLM and `5A+5B` critics.
3. **2-slot cap & unbounded worktree growth:** `v3/ops/cutover/fleet-prod.json` caps active projects at `slots: 2` (global `slots: 6`), and `~/.local/state/df3-live/trees/` has accumulated 83 historical directories (~`2.5 GiB`) because completed/stopped worktrees are never garbage-collected.

### Goals
- **Eliminate false `BASE_MOVED` for genuinely disjoint parallel work** while preserving fail-closed `BASE_MOVED` whenever task `AllowedPaths` is empty, overlaps an actually integrated sibling's declared `AllowedPaths` OR actual Git delta, or `main` was rewound/force-pushed.
- **Add a serialized per-project Disjoint-`AllowedPaths` Merge Queue** with durable pre-mutation intent & crash/error reconciliation, mechanical `git rebase --onto` (including multi-advance resume preserving original `S0`/`M0`/`AttemptID`), durable Git reachability of reviewed objects (`refs/df-reviewed/...`), bit-identical diff digest verification (`DiffSHA256`), fast post-rebase L1 verification, immutable SHA-bound `book.Proof` accounting, and clean opt-in local fast-forward integration (`local_merge: true`, strictly separate from `D-116` external `publish: true` and forbidden for strictly private projects at both runtime validation and fleet generation).
- **Add fail-closed automatic Worktree GC** restricted strictly to positively verified registered clean terminal worktrees (never deleting unregistered/orphan/replaced/dirty/mismatched/uncertain directories) while preserving Git commits, task branches, and `refs/df-reviewed/*`.
- **Raise active project `slots` from `2` to `4`** (global `slots: 8` on 31 GiB `cloud-worker`) and codify the Diamond Plan pattern (`Contract -> 2–4 disjoint subsystems -> thin Join`) in `docs/lead-intake.md`.

---

## 2. Accepted Owner Decisions & Boundaries

- **D-103 (Atomic `AllowedPaths` Scope Fence & Consistent Eligibility):**
  - Disjoint auto-rebase eligibility requires **non-empty `t.AllowedPaths` on the task itself** (never inferred solely from project-level `a.Scope` when `t.AllowedPaths` is empty) AND a valid non-empty intersection `effectiveScope = IntersectScope(t.AllowedPaths, a.Scope)`.
  - Both receipt relaxation (`Job.checkHeadPinned`) AND Merge Queue auto-rebase check this **same** eligibility predicate BEFORE relaxing `BASE_MOVED` or mutating any worktree/task state, so an unscoped task (`len(t.AllowedPaths) == 0`, even with project `Scope: ["src/"]`) fails immediately with `BASE_MOVED` leaving worktree and task SHA untouched.
  - Merge Queue disjointness requires BOTH (a) actual Git delta `replayBase..curMain` disjoint from `effectiveScope` AND (b) declared `AllowedPaths` of every **actually integrated** sibling task (`s.Proofs` entry with `pr.Merge != ""` contained in `git rev-list replayBase..curMain`, NOT unlanded tasks' initial `Task.SHA`) strictly disjoint from `t.AllowedPaths` via `ScopesDisjoint` (so a queued sibling `C` initialized on `M1` never blocks `B`, while an actually landed broad-scope sibling `A` with `AllowedPaths: ["src/"]` touching only `src/a` DOES block `B` with `AllowedPaths: ["src/b"]`).
- **D-116 (Local Integration vs External Publication & Private Lock):**
  - `local_merge: true` performs ONLY local `git merge --ff-only` onto the repo's local `<baseBranch>` (never `git push`, never tags/releases, never mutates dirty/wrong-branch repos).
  - Strictly private projects (`!release.Allowed(project)`, i.e. `personal-intel`, `moml-course`) are forbidden from `local_merge: true` at BOTH runtime policy admission (`Engine.Validate()` rejects `e.LocalMerge && !release.Allowed(e.Project)` with `PROJECT_LOCAL_MERGE`) AND `generate-fleet.sh` generation (`personal-intel` remains strictly `slots: 1`, `publish: false`, `publish_locked: true`, `local_merge: false`).
- **D-118 (Mandatory Live Parallelism & DeepSeek Proof):**
  - Wave B `D-118` live acceptance is **NOT COMPLETE** (`[LIVE VERIFIED]` MUST NOT be claimed) until ALL of the following are evidenced in live `book.db` and `git log` on `cloud-worker`:
    1. `>= 2` concurrent parallel tasks running simultaneously (`t1.Start < t2.End && t2.Start < t1.End`),
    2. 2nd task mechanically auto-rebased after 1st merges onto `main` with ZERO `BASE_MOVED` and ZERO repeat worker or `5A`/`5B` LLM runs,
    3. Stage 3 `dfc spec-review` passing in `<= 3` rounds,
    4. Automatic Worktree GC reclaiming proven registered clean terminal worktrees while preserving unregistered/dirty directories, AND
    5. Fresh 3-window `~/.local/state/darkfactory/opencode-usage.json` (`<= 5m`, rolling + weekly + monthly) live on `cloud-worker` WITH at least 1 completed live worker run ID AND at least 1 completed live review run ID (`5A` or `5B`) on `pi/deepseek-v4.1-flash` (`opencode-go/deepseek-v4.1-flash`) recorded in `book.db`.
  - If `opencode-usage.json` is absent at cutover time, Wave B MUST stay honestly labeled **`[PARTIAL — AWAITING_LIVE_OPENCODE_USAGE_FEED]`** and MUST NOT be declared `D-118` complete until the feed and live DeepSeek worker + review run IDs are evidenced.
- **D-142 (Wave B Scope & Order):** Complete Wave B (`W2B-01..04`) before starting `W2-R Phase 2` or `D-146`.

---

## 3. Detailed Architecture & Invariants

### 3.1 Disjoint Base-Advance Contract, Reachable Digest Bases & Rebased Proof Schema (`W2B-01`)

#### A. `v3/internal/runtime/run.go` & `v3/internal/runtime/gates.go`
1. **`Job.DisjointRebaseEligible bool` (`json:",omitempty"`) in `v3/internal/runtime/run.go`:**
   - Explicitly conveys whether the task itself carries non-empty `t.AllowedPaths` (set by `engine.go` strictly to `len(a.t.AllowedPaths) > 0 && len(effectiveScope) > 0`).
2. **Shared path/scope normalization & overlap helpers in `v3/internal/runtime/gates.go`:**
   - `validScopeEntry(s string) bool`: rejects empty strings, leading `./`, `//`, `\r\n\t\\`, or entries where `strings.TrimSuffix(s, "/")` fails `validPath(...)`.
   - `scopeEntriesOverlap(a, b string) bool`: returns `true` if `a == b`, OR `strings.HasSuffix(a, "/") && strings.HasPrefix(b, a)`, OR `strings.HasSuffix(b, "/") && strings.HasPrefix(a, b)`, OR `strings.HasPrefix(b, strings.TrimSuffix(a, "/")+"/")`, OR `strings.HasPrefix(a, strings.TrimSuffix(b, "/")+"/")` (covering exact match, directory-prefix containment in either direction, and file-vs-directory ancestor collisions in either direction).
   - **`ScopesDisjoint(scopeA, scopeB []string) bool`:** returns `false` (fail-closed) if `len(scopeA) == 0 || len(scopeB) == 0`, or if any entry fails `validScopeEntry`, or if any pair `(a, b)` satisfies `scopeEntriesOverlap(a, b)`.
   - **`PathsDisjointFromScope(changed []string, scope []string) bool`:** returns `false` if `len(scope) == 0` or any scope entry fails `validScopeEntry`; for each `c` in `changed`, requires `validPath(c)` and `!scopeEntriesOverlap(c, s)` for every `s` in `scope`.
3. **`DisjointBaseAdvance(gitDir, tree, oldMain, curMain string, scope []string) bool`:**
   - Validates `objectID.MatchString(oldMain)`, `objectID.MatchString(curMain)`, and `len(scope) > 0` with all entries valid.
   - If `oldMain == curMain`, returns `true`.
   - Verifies strict ancestry: `gitOrPinned(gitDir, tree, "merge-base", "--is-ancestor", oldMain, curMain)` succeeds (rejects rewound/force-pushed base).
   - Inspects `raw, err := gitOrPinned(gitDir, tree, "diff", "--raw", "-z", "--no-renames", oldMain, curMain)`:
     - On `err != nil`, returns `false`.
     - If `raw == ""`, returns `true`.
     - Parses every NUL-delimited header+path entry strictly (same framing validation as `safeNames`, failing closed on malformed output) and calls `PathsDisjointFromScope(changed, scope)`.
4. **`DiffDigest(tree, base, sha string) (string, error)`:**
   - Validates `objectID` on `base` and `sha`.
   - Streams `git diff --binary --no-ext-diff --no-textconv base sha` via `gitCommand` (30s timeout) directly into `sha256.New()` without buffering the diff in memory, returning the lowercase 64-hex SHA-256 digest.
5. **`Job.checkHeadPinned` (`gates.go:206-211`):**
   - When `j.Main != "" && j.BaseBranch != ""`:
     - Resolves `main, err := gitOrPinned(gitDir, j.Tree, "rev-parse", "refs/heads/"+j.BaseBranch)`.
     - If `err != nil`: return `BASE_MOVED`.
     - If `main != j.Main`: allow ONLY when `j.DisjointRebaseEligible && len(j.Scope) > 0 && DisjointBaseAdvance(gitDir, j.Tree, j.Main, main, j.Scope)`; otherwise return `BASE_MOVED`.

#### B. `v3/internal/book/book.go` & `v3/internal/release/release.go`
1. Extend `book.Task` with backward-compatible `json:",omitempty"` durability fields:
   - `PinnedMain string` — pinned base commit `M` for the current worktree (preserved across rework retries; updated ONLY when the Merge Queue rebases onto a new `curMain`).
   - `ReviewedSHA, RebasedFrom, RebasedReplayBase, DiffSHA256 string` — durable rebase bindings written when the Merge Queue rebases `S0 -> S1` (and preserved across a subsequent resume rebase `S1 -> S2`), cleared automatically on `retry()` so stale attempt bindings never leak.
   - `PendingMergeMain, PendingMergeBranch string` — durable pre-mutation local-merge intent written in `local_merge_intent` before `git merge --ff-only`, cleared on `accepted` commit or `Reconcile`.
2. Extend `book.Proof` with 5 backward-compatible `json:",omitempty"` fields:
   - `ReviewedSHA string` — original pre-rebase candidate SHA `S0` reviewed by `Worker`, `L1`, `L2`/`L2Spec`, and any `Arbiter`/`SpecArbiter`.
   - `RebasedFrom string` — original `Main` (`M0`) before mechanical disjoint rebase.
   - `RebasedReplayBase string` — exact base commit (`replayBase`, equals `RebasedFrom` in the ordinary diamond with no dependency merge) used to compute `DiffDigest(RebasedReplayBase, ReviewedSHA)`.
   - `RebaseL1 string` — comma-separated post-rebase `check` Run IDs executed on the final rebased SHA `p.SHA`.
   - `DiffSHA256 string` — 64-hex SHA-256 proving `DiffDigest(RebasedReplayBase, ReviewedSHA) == DiffDigest(Main, SHA)`.
3. Update `release.Green(s book.State, p book.Proof) bool`:
   - **Normal proof (`p.ReviewedSHA == ""`):** MUST have `p.RebasedFrom == "" && p.RebasedReplayBase == "" && p.RebaseL1 == "" && p.DiffSHA256 == ""` (fail closed on partial rebase metadata). All existing checks bind identically to `p.SHA == t.SHA`.
   - **Mechanically rebased proof (`p.ReviewedSHA != ""`):**
     - Requires: `len(t.AllowedPaths) > 0`, valid 40-hex SHAs for `p.ReviewedSHA`, `p.RebasedFrom`, `p.RebasedReplayBase`, `p.Main`, and `p.SHA`, with the exact inequalities **`p.ReviewedSHA != p.SHA`** and **`p.RebasedFrom != p.Main`** (`p.RebasedReplayBase == p.RebasedFrom` IS valid and expected in the ordinary diamond with no dependency merge, while distinct `p.RebasedReplayBase != p.RebasedFrom` is also valid for dep-merge cases!), valid 64-hex `p.DiffSHA256`, `p.RebaseL1 != ""`, `p.SHA == t.SHA`, `p.Hygiene == p.SHA`, and `!p.L2Skipped`.
     - Validates `Worker`, `L1` (pre-rebase checks), `L2` (`critic`), `L2Spec` (`spec_critic` when required), `Arbiter`, `SpecArbiter` with exact existing ordering, `AttemptID`, `ManifestSHA256`, and cross-family rules bound to `p.ReviewedSHA`.
     - Computes `reviewEnd` = maximum `.End` across all review/arbiter runs (`c`, `sc`, `a`, `sa`).
     - Validates every check ID in `p.RebaseL1`: distinct `check` run bound to `p.SHA == t.SHA`, `AttemptID`, `ManifestSHA256`, `verify.Passed(f)`, `f.SHA == p.SHA`, `l.Start >= reviewEnd`, monotonic `l.Start >= prevEnd`, `p.At == 0 || p.At >= l.End`, AND exact check-path set equality with `p.L1` (`len == p.Files`).

---

### 3.2 Disjoint-AllowedPaths Merge Queue, Mechanical Auto-Rebase, Multi-Advance Resume & Durable Reconciliation (`W2B-02`)

#### A. Policy Admission, Pinned Rework Base & Reconstruction (`v3/internal/engine/engine.go`)
1. Add `LocalMerge bool` (`yaml:"local_merge"`) to `engine.Policy` (default `false`).
2. **Private Project Enforcement (`W2B-PRIVATE-LOCAL`):** In `Engine.Validate()`, reject `e.LocalMerge && !release.Allowed(e.Project)` with `fault.New("PROJECT_LOCAL_MERGE", "Local merge is forbidden for strictly private projects")` — blocking direct YAML enrollment even when `generate-fleet.sh` is bypassed.
3. **Consistent Scope Eligibility (`W2B-SCOPE-ELIGIBILITY`):** In `callWithOpts`, set `job.DisjointRebaseEligible = len(a.t.AllowedPaths) > 0 && len(effectiveScope) > 0`.
4. **Pinned Base Across Rework Retries (`W2B-REWORK-BASE`):**
   - In `prepare()` (`engine.go:448-495`):
     - When creating a new worktree (`a.t.Worktree == ""`): set `a.main = main` and `a.t.PinnedMain = main` (persisted in `prepared`).
     - When resuming an existing worktree (`a.t.Worktree != ""`): restore `pinned := a.t.PinnedMain` (fallback `a.t.BaseAfterDeps`, then `main` for legacy tasks). Verify `pinned` is an ancestor of current `main`: if `main != pinned`, require `len(a.t.AllowedPaths) > 0 && len(effectiveScope) > 0 && runtime.DisjointBaseAdvance("", tree, pinned, main, effectiveScope)` (else fail closed `BASE_MOVED` leaving worktree untouched); keep `a.main = pinned` so the worker fixes ONLY its targeted diff against `pinned` without hitting `BASE_NOT_MERGED` or widening scope with sibling `C`'s commits.
     - Verify `runtime.WithinScope(tree, a.t.BaseAfterDeps, a.t.SHA, a.Scope)` (with fallback to `a.main` when `BaseAfterDeps == ""`) instead of comparing against moved `main`.
   - In `retry()`: clear `t.ReviewedSHA`, `t.RebasedFrom`, `t.RebasedReplayBase`, `t.DiffSHA256`, `t.PendingMergeMain`, `t.PendingMergeBranch` so stale attempt metadata never persists across retries.
5. **Durable Proof Reconstruction & Resume Fast-Path (`W2B-CONFIRM-RESUME`, `W2B-RESUME-SECOND-ADVANCE`):**
   - Update `reconstructGreenProof` (and helper `latestCompletedWorkerForSHA(s, t, sha)`) so that when `t.ReviewedSHA != ""` (a rebased candidate `t.SHA == S1`), it reconstructs `Worker`/`L1`/`5A`/`5B`/`Arbiter`/`SpecArbiter` bound to `t.ReviewedSHA` (`S0`) AND post-rebase `RebaseL1` checks bound to `t.SHA` (`S1`, `Start >= reviewEnd`, matching check paths, same `AttemptID` & `ManifestSHA256`), populates `ReviewedSHA`, `RebasedFrom`, `RebasedReplayBase`, `RebaseL1`, `DiffSHA256`, and returns `(p, release.Green(s, p))`.
   - In `execute()`: BEFORE calling `workerRun`, check whether `t` already has a reconstructible green proof on `t.SHA` via `reconstructGreenProof` (e.g., resuming after `release_confirm` approval OR resuming after `Reconcile` requeued a pre-`ff-only` crash in `LocalMerge`/`Publish` mode):
     - If reconstructed (`p, ok := reconstructGreenProof(...)` and `runtime.Inspect(a.t.Worktree, a.main, p.SHA) == nil`): restore `a.attemptID = p.AttemptID` and route directly into `a.integrateAccepted(s, p, effectiveScope)` — **ZERO repeat worker runs and ZERO repeat `5A`/`5B` LLM runs!**
     - If a second disjoint sibling `C` landed `M2` before resume, `integrateAccepted` seamlessly replays `S1 -> S2` onto `M2` while preserving `origReviewedSHA = S0`, `origRebasedFrom = M0`, `origReplayBase`, `origDigest`, `refs/df-reviewed/<taskID>/<attemptID>`, and `a.attemptID`, runs fresh post-rebase L1 checks on `S2`, and requires any hardened `release_confirm` approval to match the FINAL SHA `S2` (rejecting prior approvals for `S0` or `S1`)!

#### B. Serialized Merge Queue, Mechanical Auto-Rebase & Two-Phase Local Integration (`v3/internal/engine/merge_queue.go` & `reconcile.go`)
1. **Role Routing Preservation (`W2B-PUBLISH-ROLE`):**
   - **External publication path:** ONLY when `a.Publish && (a.t.Role == "release" || a.t.Role == "recovery")`.
   - **Intermediate worker on a publishing project (`a.Publish && a.t.Role == "worker"`):** keeps existing non-publishing worker acceptance (`a.t.Status = "done"`, records `book.Proof` when `ReviewRowIntermediateDual`, NEVER calls `release.Execute` or `Transport`).
   - **Local merge path:** ONLY when `!a.Publish && a.LocalMerge && a.t.Role != "teamlead"`.
   - **No-merge path (`!a.Publish && !a.LocalMerge`):** preserves existing acceptance identically without mutating `a.Repo`.
2. **Serialized Merge Queue (`a.integrateAccepted(s, p, effectiveScope)` under `a.integration.Lock()`):**
   - Acquire `a.integration.Lock()` (defer unlock). Check `a.fence()`.
   - Re-read fresh `s, err = a.B.View(0)` under the lock.
   - **Pending-Merge Fence (`W2B-LOCAL-RECEIPT`):** If ANY task `other` in `s.Tasks` (`other.Project == a.Project && other.ID != a.t.ID && other.Status == "merging" && other.PendingMergeBranch != ""`) has an unresolved local-merge intent, fail closed with `LOCAL_MERGE_PENDING` (do NOT mutate `a.Repo` until `Reconcile` resolves it).
   - Read `curMain, err := runtime.Git(a.Repo, "rev-parse", "refs/heads/"+a.baseBranch())` and `curBranch, err := runtime.Git(a.Repo, "branch", "--show-current")`.
   - If `curBranch != a.baseBranch() || !runtime.Clean(a.Repo, curMain)` -> fail closed with `LOCAL_MERGE_DIRTY`.
   - **Publishing Verified-Base Refresh (`W2B-PUBLISH-BASE`):**
     - When `a.Publish && (a.t.Role == "release" || a.t.Role == "recovery")`: recompute latest verified `a.base` from fresh `s.Proofs` (fallback `a.LastVerified`) and set `p.Base = a.base`.
     - If `a.t.Role == "release"` and `curMain != a.base`: fail closed `RELEASE_BASE` BEFORE any rebase or push.
     - If `a.t.Role == "recovery"` and `curMain != a.main`: fail closed `RECOVERY_BASE`.
   - **If `curMain != a.main` (base advanced while task ran, or second advance during resume):**
     - Determine current `stepReplayBase := a.t.BaseAfterDeps` (fallback `a.main`).
     - Preserve original review lineage across multi-advance resumes (`W2B-RESUME-SECOND-ADVANCE`):
       - `origReviewedSHA := p.ReviewedSHA`; if empty, `origReviewedSHA = p.SHA`.
       - `origRebasedFrom := p.RebasedFrom`; if empty, `origRebasedFrom = a.main`.
       - `origReplayBase := p.RebasedReplayBase`; if empty, `origReplayBase = stepReplayBase`.
       - `origDigest := p.DiffSHA256` (if empty, compute via `runtime.DiffDigest(a.t.Worktree, stepReplayBase, p.SHA)`).
       - Ensure `a.attemptID = p.AttemptID` when `p.AttemptID != ""`.
     - Verify ALL fail-closed preconditions BEFORE any Git/Book mutation:
       1. `len(a.t.AllowedPaths) > 0 && len(effectiveScope) > 0` (`W2B-SCOPE-ELIGIBILITY`),
       2. `runtime.Git(a.t.Worktree, "merge-base", "--is-ancestor", a.main, curMain)` succeeds,
       3. `stepReplayBase == a.main` OR `runtime.Git(a.t.Worktree, "merge-base", "--is-ancestor", stepReplayBase, curMain)` succeeds,
       4. `runtime.DisjointBaseAdvance("", a.t.Worktree, stepReplayBase, curMain, effectiveScope)` is `true` (actual delta disjoint), AND
       5. **Actually Landed Sibling Declared-Scope Disjointness (`W2B-SCOPE-OVERLAP`):** build `landedCommits := set(git rev-list stepReplayBase..curMain)`. Scan `s.Proofs`: for every proof `pr` where `pr.Merge != ""` AND `landedCommits[pr.Merge]` AND `pr.Task != a.t.ID` AND `s.Tasks[pr.Task].Project == a.Project`, require `runtime.ScopesDisjoint(s.Tasks[pr.Task].AllowedPaths, a.t.AllowedPaths)` (failing closed if `s.Tasks[pr.Task].AllowedPaths` is empty or overlaps `a.t.AllowedPaths`, while NEVER attributing `curMain` to an unlanded/queued task's initial `Task.SHA`!).
     - If ANY precondition fails: leave worktree and task SHA untouched and return `a.retry("BASE_MOVED · Base branch advanced on overlapping or unscoped paths")`.
     - **Anchor Durable Reachability (`W2B-REVIEWED-REACHABILITY`):** BEFORE rebasing, pin `origReviewedSHA` via `git -C a.Repo update-ref refs/df-reviewed/<taskID>/<attemptID> <origReviewedSHA>` (and when `origReplayBase != origRebasedFrom`, pin `origReplayBase` via `refs/df-reviewed/<taskID>/<attemptID>-base <origReplayBase>`). On a second resume advance, `origReviewedSHA` is ALREADY `S0` (never overwritten by `S1`), so `refs/df-reviewed/<taskID>/<attemptID>` remains pinned to `S0`!
     - Capture `prevHead := p.SHA`. Execute mechanical rebase: `runtime.Git(a.t.Worktree, "rebase", "--onto", curMain, stepReplayBase)`.
       - On error: best-effort `runtime.Git(a.t.Worktree, "rebase", "--abort")` and return `a.retry("REBASE_CONFLICT · Mechanical rebase onto " + curMain[:7] + " conflicted")`.
     - Read `rebasedSHA, err := runtime.Git(a.t.Worktree, "rev-parse", "HEAD")`.
     - Verify post-rebase invariants: `rebasedSHA != prevHead`, `rebasedSHA != origReviewedSHA`, `runtime.Clean(a.t.Worktree, rebasedSHA)`, `is-ancestor(curMain, rebasedSHA)`, `runtime.Inspect(a.t.Worktree, curMain, rebasedSHA)`, `runtime.WithinScope(a.t.Worktree, curMain, rebasedSHA, effectiveScope)`, AND `postDigest == origDigest` (`runtime.DiffDigest(a.t.Worktree, curMain, rebasedSHA)`).
       - On any mismatch: best-effort `runtime.Git(a.t.Worktree, "reset", "--hard", prevHead)` and return `a.retry("REBASE_DRIFT · Rebased diff differed from reviewed diff")`.
     - Update `a.main = curMain`, `a.t.PinnedMain = curMain`, `a.t.SHA = rebasedSHA`, `a.t.BaseAfterDeps = curMain`, `a.t.ReviewedSHA = origReviewedSHA`, `a.t.RebasedFrom = origRebasedFrom`, `a.t.RebasedReplayBase = origReplayBase`, `a.t.DiffSHA256 = origDigest`, and persist via `change("rebased", false, ...)`.
     - Run fast post-rebase L1 checks on `rebasedSHA` (bound to `a.attemptID` and `a.manifestSHA256`):
       - On failure: return `a.retry("POST_REBASE_L1 " + file.Path + ": " + f.Failure)`.
     - Populate `p.ReviewedSHA = origReviewedSHA`, `p.RebasedFrom = origRebasedFrom`, `p.RebasedReplayBase = origReplayBase`, `p.SHA = rebasedSHA`, `p.Main = curMain`, `p.Hygiene = rebasedSHA`, `p.RebaseL1 = strings.Join(rebaseChecks, ",")`, `p.DiffSHA256 = origDigest`.
     - Re-read `s, err = a.B.View(0)` and verify `release.Green(s, p)` is `true` (else `PROOF_INVALID`).
   - **Hardened Release Confirmation Gate:** If `a.Publish && spec.RequireOwnerConfirmBeforeRelease && !hasReleaseConfirm(s, a.t.ID, p.SHA)` -> return `a.stop("release_confirm", ...)` (approval binds strictly to final `p.SHA`, rejecting approvals for prior `S0` or `S1`).
   - **External Publication (`a.Publish`):** Execute `release.Execute` (without double-locking `a.integration.Lock()`) + `release.Record`.
   - **Durable Two-Phase Local Integration (`!a.Publish && a.LocalMerge` — closes `W2B-LOCAL-REF`, `W2B-LOCAL-RECEIPT`, `W2B-LOCAL-REQUEST-CLOSE`, `W2B-LOCAL-IGNORED`, `W2B-LOCAL-POSTCONDITION`, `W2B-DIAMOND-CLOSE`):**
     1. **Mutation-boundary & non-overwriting ignored-file validation (BEFORE intent & BEFORE `ff-only`):**
        - Verify `a.fence()`, `runtime.Inspect(a.t.Worktree, p.Main, p.SHA)`, `git -C a.Repo branch --show-current == a.baseBranch()`, `git -C a.Repo rev-parse refs/heads/<baseBranch> == p.Main`, and `runtime.Clean(a.Repo, p.Main)` (else fail closed `LOCAL_MERGE_BRANCH` / `LOCAL_MERGE_DIRTY` with zero mutation and zero success receipt).
        - **Non-overwriting ignored-file collision guard (`W2B-LOCAL-IGNORED`):** list all ignored entries in `a.Repo` via `git -C a.Repo ls-files --others --ignored --exclude-standard -z` and all candidate paths via `git -C a.t.Worktree diff --name-only -z p.Main p.SHA` (failing closed if either command errors). Normalize every ignored entry `igNorm := strings.TrimSuffix(ig, "/")` so BOTH collapsed directory entries (e.g. `"config/"` returned for an ignored directory or nested Git repo) AND individual file entries cover exact matches AND all descendants/ancestors (`igNorm == cp || strings.HasPrefix(cp, igNorm+"/") || strings.HasPrefix(igNorm, cp+"/")`). If any collision is detected **before Phase 1**, fail closed immediately with `fault.New("LOCAL_MERGE_IGNORED_COLLISION", ...)` — NO `local_merge_intent`, NO `git merge`, NO success proof, and NO `a.retry(...)` loop (preserving original ignored bytes and base ref untouched; unrelated non-colliding ignored files survive normal `ff-only` untouched).
     2. **Phase 1 — Durable Pre-Mutation Intent:** commit `a.change("local_merge_intent", false, ...)` verifying `release.Green(x.State, p)` is ALREADY `true`, setting `a.t.Status = "merging"`, `a.t.PendingMergeMain = p.Main`, `a.t.PendingMergeBranch = a.baseBranch()`, and saving `a.t`.
     3. **Phase 2 — Non-Overwriting Git Fast-Forward + Post-Mutation Verification:** re-check `branch --show-current == a.baseBranch()`, `rev-parse refs/heads/<baseBranch> == p.Main`, and the normalized ignored-file collision check, then execute **`runtime.Git(a.Repo, "merge", "--ff-only", "--no-overwrite-ignore", p.SHA)`** (enforcing non-overwrite at merge time inside Git itself!), and verify `branch --show-current == a.baseBranch()`, `rev-parse refs/heads/<baseBranch> == p.SHA`, and `runtime.Clean(a.Repo, p.SHA)`. **Post-intent collision distinction:** if an ignored-file collision is first detected after Phase 1 (either in the Phase 2 pre-merge re-check OR because `merge --ff-only --no-overwrite-ignore` rejected the merge) AND `rev-parse refs/heads/<baseBranch>` is still `p.Main`, clear `PendingMergeMain`/`PendingMergeBranch` cleanly (not leaving a stale `merging` fence or retrying) and fail closed with `LOCAL_MERGE_IGNORED_COLLISION` (preserving bytes, base ref, zero proof, zero retry loop); only when the ref already advanced or read failed does post-intent handling preserve `errPendingMerge` for `Reconcile`.
     4. **Phase 3 — Commit Immutable Proof + Completed Local DAG Request Closure (`W2B-DIAMOND-CLOSE`):** set `p.Merge = p.SHA`, clear `a.t.PendingMergeMain`, `a.t.PendingMergeBranch`, set `a.t.Status = "done"`, record `p` (`P<n>`) after verifying `release.Green(x.State, p)`, and invoke shared helper `shouldCloseLocalRequest(x, a.t, a.Publish)`: returns `true` when `!publish` AND (`t.Role == "release" || t.Release == "unverified"` OR (`t.Request != ""` AND every other task in `x.Tasks` with `other.Request == t.Request` already has `other.Status == "done"`)). When true, set `r.Status = "done"` and set `r.Closed = x.At` if `r.Closed == 0` (so intermediate diamond workers keep the request `"active"`, while the final Join ticket closes the request exactly once!).
     5. **Post-Intent Failure Handling & Daemon-Alive Reconciliation (`W2B-LOCAL-RECEIPT`, `W2B-LOCAL-POSTCONDITION`):**
        - If Phase 2 or Phase 3 returns an error AFTER Phase 1 (`local_merge_intent`) was committed, wrap the error in sentinel `errPendingMerge` so `Engine.work()` MUST NOT call `a.stop("red_stop", ...)` (which would overwrite `t.Status = "merging"` to `waiting_owner`). Instead, `Engine.work()` preserves `t.Status = "merging"` & `PendingMerge*`, best-effort releases the lease token (leaving `t.Status == "merging"` intact), and keeps other integrations fenced by `LOCAL_MERGE_PENDING`.
        - In `v3/internal/engine/reconcile.go` (`Engine.Reconcile`): in addition to leased tasks, scan ALL tasks in `x.Tasks` where `t.Project == e.Project && t.Status == "merging" && t.PendingMergeBranch != ""` (skipping ONLY if `e.active` currently holds a live token for `t`'s active lease):
          - Read `curRef, err := runtime.Git(e.Repo, "rev-parse", "refs/heads/"+t.PendingMergeBranch)`.
          - If `err != nil` (transient ref-read error/timeout): **preserve `t.Status = "merging"`, `t.PendingMergeMain`, `t.PendingMergeBranch`, and the project `LOCAL_MERGE_PENDING` fence untouched** (do NOT clear pending fields and do NOT call `x.Ask`).
          - If `err == nil && curRef == t.SHA`: merge ref landed, now **re-verify ALL Phase 2 checkout postconditions** BEFORE finalizing (`git -C e.Repo branch --show-current == t.PendingMergeBranch` AND `runtime.Clean(e.Repo, t.SHA)` — rejecting dirty or detached/switched checkouts!). If any checkout postcondition fails or errors, **preserve `t.Status = "merging"`, `PendingMergeMain`, `PendingMergeBranch`, and the `LOCAL_MERGE_PENDING` fence untouched** (no proof, no request closure) until restored! Once verified clean on `t.PendingMergeBranch` at `t.SHA`: check idempotently if any Proof in `x.Proofs` already has `pr.Task == t.ID && pr.SHA == t.SHA && pr.Merge == t.SHA`; if not, reconstruct `p` via `reconstructGreenProof(x.State, t, t.PendingMergeMain, e.LastVerified, t.PendingMergeBranch, e.checks())`, set `p.Merge = t.SHA`, `p.At = x.At`, `p.ID = fmt.Sprintf("P%d", len(x.Proofs)+1)`, verify `release.Green(x.State, p)`, write `p`. Apply the exact same shared `shouldCloseLocalRequest(x, t, e.Publish)` closure, set `t.Status = "done"`, clear `t.PendingMergeMain`/`t.PendingMergeBranch`, clear any lease token for `t.ID`. Running `Reconcile` twice is 100% idempotent (exact 1 Proof, `done`, 0 duplicates, 0 repeat LLM).
          - If `err == nil && curRef == t.PendingMergeMain`: crash occurred BEFORE `ff-only`! Clear `t.PendingMergeMain`/`t.PendingMergeBranch` and lease token, set `t.Status = "queued"` (resuming cleanly via `execute()`'s `reconstructGreenProof` fast-path without repeat worker/5A/5B).
          - If `err == nil` and `curRef` is a successfully observed unexpected SHA (`curRef != t.SHA && curRef != t.PendingMergeMain`): clear `t.PendingMergeMain`/`t.PendingMergeBranch` and lease token, and call `x.Ask(t, "red_stop", ...)`.

---

### 3.3 Ownership-Proven Fail-Closed Worktree GC (`W2B-03` — closes `W2B-GC-OWNERSHIP`)

#### A. `v3/internal/engine/gc.go` & `v3/internal/engine/portfolio.go`
1. Export `WorktreeGCInterval = 10 * time.Minute` and `(e *Engine) PruneWorktrees(s book.State) (int, error)` serialized under `e.register.Lock()`:
   - First query registered worktrees via `runtime.Git(e.Repo, "worktree", "list", "--porcelain")` and resolve canonical `commonDir` of `e.Repo` (`git -C e.Repo rev-parse --path-format=absolute --git-common-dir`). **If either command fails, abort GC immediately (fail closed on uncertainty — delete nothing!).**
   - Parse every registered worktree record `(path, head, branch, bare)`.
   - List entries in `e.Root` (non-recursive). For each entry `id`:
     - **Guard 1 (Known Project Task & Explicit Worktree Path):** `t, ok := s.Tasks[id]`; skip unless `ok && t.ID == id && t.Project == e.Project && t.Worktree != "" && filepath.Clean(t.Worktree) == filepath.Join(filepath.Clean(e.Root), id)`.
     - **Guard 2 (Strict Terminal Status):** skip unless `t.Status == "done" || t.Status == "stopped"` (NEVER touch `queued`, `waiting_deps`, `running`, `checking`, `reviewing`, `arbitrating`, `releasing`, `merging`, `rework`, `paused`, `waiting_question`, `waiting_owner`, or `failed`).
     - **Guard 3 (No Active Lease & No Open Question):** skip if `s.Leases[id].Token != ""` OR any open `q` in `s.Questions` references `q.Task == id`.
     - **Guard 4 (Non-Symlink Containment):** `dir := filepath.Clean(t.Worktree)`; `os.Lstat(dir)` must be a real directory (not symlink), `filepath.Dir(dir) == filepath.Clean(e.Root)`, and `dir != filepath.Clean(e.Repo)`.
     - **Guard 5 (Strict Registered Ownership & Clean Disposable Contents — ZERO Unregistered `RemoveAll`):**
       - Require `dir` to be **positively present** in the parsed `worktree list --porcelain` map (any unregistered/orphaned/restored directory is **preserved untouched** — NEVER `os.RemoveAll` on unregistered paths!).
       - Verify `dir/.git` is a regular file (NOT a directory or symlink) containing `gitdir: <gd>` whose resolved path lies strictly inside `<commonDir>/worktrees/`.
       - Verify registered `branch == "refs/heads/" + t.Branch` (if `t.Branch != ""`).
       - Verify clean disposable contents INCLUDING ignored files (`W2B-GC-IGNORED`): verify BOTH `runtime.Clean(dir, t.SHA)` (clean tracked/untracked status AND `HEAD == t.SHA`) AND `git -C dir status --porcelain=v1 --untracked-files=all --ignored=matching` returns empty output with `err == nil` (failing closed on inspection error and preserving any directory containing ignored files such as `config/unsaved.txt` byte-for-byte!).
       - Remove WITHOUT `--force`: `runtime.Git(e.Repo, "worktree", "remove", dir)`.
     - Preserve ALL Git branches (`refs/heads/df*`), commits, and `refs/df-reviewed/*`.
   - If `removed > 0`, run `runtime.Git(e.Repo, "worktree", "prune")` and best-effort record `book.Signal{ID: "worktree_gc:" + e.Project, Kind: "worktree_gc", Ref: fmt.Sprintf("removed=%d", removed), At: x.At}`.
2. In `v3/internal/engine/portfolio.go` (`Portfolio.Run`):
   - Invoke best-effort startup pass (right after `collector.Refresh`) and periodic `WorktreeGCInterval` passes across non-stopped members without crashing on transient errors.

---

### 3.4 Fleet 4-Slot Scaling, `local_merge` Config & Diamond Plan Guidance (`W2B-04`)

1. **`v3/ops/cutover/fleet-prod.json`:**
   - Raise global `slots` from `6` to `8` (`8 * 1536 MiB = 12 GiB` within `31 GiB` `cloud-worker`).
   - Raise `slots` to `4` for multi-module active projects (`darkfactory`, `optimization`, `armwrestling-world-model`, `hilbert-agent`, `autoresearcher`, `agent-catalog`), `2` for `lh-interview-coach`, `music-restoration`, `bsu-cabinet-skill`, and keep `personal-intel` strictly `slots: 1`.
   - Enable `"local_merge": true` on `darkfactory` (`"publish": false` unchanged); keep `"local_merge": false` on all other projects including `personal-intel`.
2. **`v3/ops/cutover/generate-fleet.sh`:**
   - Validate optional boolean `local_merge` (default `false`) per project via `require_bool`.
   - Reject `local_merge: true` on any `PRIVATE_LOCKED` project (`personal-intel`).
   - Emit `local_merge: true|false` per project in generated `fleet-prod.yaml`.
3. **`v3/cmd/df3/cutover_test.go`:**
   - Update global slots expectation (`8`) and verify `darkfactory` (`slots: 4, local_merge: true`), `personal-intel` (`slots: 1, local_merge: false`), and fail-closed validation on invalid `local_merge` or `PRIVATE_LOCKED` `local_merge: true`.
4. **`docs/lead-intake.md`:**
   - Add a concise **Diamond Plan («Ромб»)** subsection under Stage 2 documenting `Contract -> 2–4 disjoint AllowedPaths subsystems -> thin Join`.

---

## 4. Verification & Acceptance Criteria (`D-118`)

### Automated L1 Gates
- `cd v3 && go vet ./... && go test -race -count=1 ./...`
- `cd v3 && go test -race -count=1 -tags=bwrap ./internal/runtime/...`
- `cd v3 && make check` (Go `-race`, web tests, 42 Playwright E2E, `smoke.mjs`, `meter.mjs`)
- `dfc hygiene-check` (`0 hits`)

### Live Cutover & Mandatory `D-118` Parallelism + DeepSeek Proof on `cloud-worker`
1. Save rollback backup of `~/.local/bin/dfc` and `~/.config/df3/fleet-prod.yaml`.
2. Build & atomically install new `dfc` + regenerated `fleet-prod.yaml` (`slots: 8`, `darkfactory.slots: 4`, `darkfactory.local_merge: true`).
3. Restart `df3-*`, confirm `4/4 active`, exact `/proc/<MainPID>/exe` SHA-256 match, `/healthz` OK, `/api/state` HTTP 200.
4. Observe automatic Worktree GC (`worktree_gc:darkfactory`) reclaiming proven registered clean terminal worktrees while preserving branches, `refs/df-reviewed/*`, and any unregistered/non-terminal/dirty directories.
5. Execute a real 2-branch diamond plan in live `dfc` (`dfc spec-review` passing in `<= 3` rounds -> `dfc enqueue`), evidencing ALL of the following from live `book.db` + `git log`:
   - `>= 2` concurrent leases/tasks running simultaneously (`t1.Start < t2.End && t2.Start < t1.End`),
   - 1st task fast-forwards `main` (`M0 -> M1`),
   - 2nd task completes WITHOUT `BASE_MOVED`, mechanically rebases onto `M1`, runs post-rebase L1, records `book.Proof` with `ReviewedSHA != SHA`, `RebasedFrom == M0`, `RebasedReplayBase`, `Main == M1`, `Merge == SHA`, `RebaseL1 != ""`, `DiffSHA256 != ""`, with ZERO repeat worker runs and ZERO repeat `5A`/`5B` LLM runs, AND both diffs reproduce `DiffSHA256` after worktree cleanup + `git gc`,
   - Fresh 3-window `~/.local/state/darkfactory/opencode-usage.json` (`<= 5m`, rolling+weekly+monthly) live on `cloud-worker` AND at least 1 completed live worker run ID + at least 1 completed live review run ID (`5A` or `5B`) on `pi/deepseek-v4.1-flash` (`opencode-go/deepseek-v4.1-flash`) in `book.db`. Until that feed and those live DeepSeek run IDs exist, Wave B `D-118` acceptance remains honestly **`[PARTIAL — AWAITING_LIVE_OPENCODE_USAGE_FEED]`** and MUST NOT be marked complete.
