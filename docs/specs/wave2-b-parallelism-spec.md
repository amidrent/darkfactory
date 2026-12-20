# Wave 2-B Specification: True Parallelism — Disjoint-AllowedPaths Merge Queue, Mechanical Auto-Rebase, Worktree GC & 4-Slot Diamond Execution (`D-142`)

**Status:** Draft for Stage 3 (`dfc spec-review`)
**Project:** `darkfactory` (`~/projects/darkfactory`)
**Directive:** `D-142` (Owner & CTO Unified Acceleration Plan — Wave B, immediately following Wave A `[LIVE VERIFIED]` at `69c4c9c1`)
**Target Plan:** [wave2-b-parallelism-plan.json](wave2-b-parallelism-plan.json) (`wave2-b-parallelism-v1`, 4-ticket diamond)

---

## 1. Problem & Goals

Today `dfc` cannot realize true multi-ticket parallelism on a single repository:
1. **False `BASE_MOVED` invalidation (`v3/internal/runtime/gates.go:206-211`):** `Job.checkHeadPinned` fails any running worker or `5A`/`5B` review receipt with `BASE_MOVED` whenever `refs/heads/<baseBranch>` advances past `j.Main` — even when the sibling commit that landed on `main` touched files 100% disjoint from the task's `AllowedPaths` (`D-103`).
2. **No serialized Merge Queue or mechanical auto-rebase:** Accepted tasks (`book.Proof` green) have no local fast-forward integration path when `publish: false` (`darkfactory`), and when `main` advances from `M0` to `M1` while a disjoint sibling `B` completes, `B` has no mechanical `git rebase` + fast post-rebase L1 path to land onto `M1` without re-running the worker LLM and `5A+5B` critics.
3. **2-slot cap & unbounded worktree growth:** `v3/ops/cutover/fleet-prod.json` caps active projects at `slots: 2` (global `slots: 6`), and `~/.local/state/df3-live/trees/` has accumulated 83 historical directories (~`2.5 GiB`) because completed/stopped worktrees are never garbage-collected.

### Goals
- **Eliminate false `BASE_MOVED` for disjoint parallel work** while preserving fail-closed `BASE_MOVED` whenever `Scope`/`AllowedPaths` is empty, overlaps `oldMain..curMain`, or `main` was rewound/force-pushed.
- **Add a serialized per-project Disjoint-`AllowedPaths` Merge Queue** with mechanical `git rebase --onto`, bit-identical diff digest verification (`DiffSHA256`), fast post-rebase L1 verification, immutable SHA-bound `book.Proof` accounting (`ReviewedSHA`, `RebasedFrom`, `RebaseL1`, `DiffSHA256`), and clean opt-in local fast-forward integration (`local_merge: true`, strictly separate from `D-116` external `publish: true`).
- **Add fail-closed automatic Worktree GC** reclaiming `done`/`stopped` task directories safely without ever touching active, leased, failed, open-question, symlink, or unknown directories, while preserving Git commits/branches.
- **Raise active project `slots` from `2` to `4`** (global `slots: 8` on 31 GiB `cloud-worker`) and codify the Diamond Plan pattern (`Contract -> 2–4 disjoint subsystems -> thin Join`) in `docs/lead-intake.md`.

---

## 2. Accepted Owner Decisions & Boundaries

- **D-103 (Atomic `AllowedPaths` Scope Fence):** Disjoint auto-rebase is strictly gated on non-empty effective `AllowedPaths` / `Scope`. Unrestricted tasks (`len(scope) == 0`) NEVER auto-rebase and keep existing fail-closed `BASE_MOVED`.
- **D-116 (Local Integration vs External Publication):** `local_merge: true` performs ONLY local `git merge --ff-only` onto the repo's local `<baseBranch>` after a green `book.Proof` (never `git push`, never tags/releases, never modifies dirty repos). `personal-intel` remains strictly `slots: 1`, `publish: false`, `publish_locked: true`, `local_merge: false`.
- **D-118 (Mandatory Live Parallelism Proof):** Wave B is not done at `[CODE ONLY]`. After cutover, a live diamond plan on `cloud-worker` must demonstrate: `>= 2` concurrent parallel tasks in `book.db`, mechanical auto-rebase + post-rebase L1 on the 2nd task with ZERO `BASE_MOVED` and ZERO repeat LLM worker/5A/5B runs, Stage 3 `spec-review <= 3` rounds, and automatic Worktree GC reclaiming historical `done`/`stopped` directories. OpenCode Go daemon routing remains honestly labeled `[AWAITING_LIVE_OPENCODE_USAGE_FEED]` unless a fresh 3-window `~/.local/state/darkfactory/opencode-usage.json` feed is present on `cloud-worker`.
- **D-142 (Wave B Scope & Order):** Complete Wave B (`W2B-01..04`) before starting `W2-R Phase 2` or `D-146`.

---

## 3. Detailed Architecture & Invariants

### 3.1 Disjoint Base-Advance Contract & Rebased Proof Schema (`W2B-01`)

#### A. `v3/internal/runtime/gates.go`
1. **`PathsDisjointFromScope(changed []string, scope []string) bool`:**
   - Returns `false` (fail-closed) if `len(scope) == 0`.
   - Validates every entry `s` in `scope`: must be non-empty, no leading `./`, no `//`, no `\r\n\t\\`, `strings.TrimSuffix(s, "/")` must satisfy `validPath(...)`. Any invalid scope entry returns `false`.
   - For every path `c` in `changed`:
     - Must satisfy `validPath(c)` (else return `false`).
     - Overlaps scope entry `s` if ANY of:
       - `c == s` (exact match)
       - `strings.HasSuffix(s, "/") && strings.HasPrefix(c, s)` (`c` inside scoped directory `s`)
       - `strings.HasPrefix(s, c+"/")` (`c` is a file colliding with an ancestor directory of `s`)
       - `!strings.HasSuffix(s, "/") && strings.HasPrefix(c, s+"/")` (`s` is a file colliding with an ancestor directory of `c`)
     - If any `c` overlaps any `s`, return `false`.
   - Returns `true` if `changed` is empty or has zero overlap with `scope`.
2. **`DisjointBaseAdvance(gitDir, tree, oldMain, curMain string, scope []string) bool`:**
   - Validates `objectID.MatchString(oldMain)` and `objectID.MatchString(curMain)` and `len(scope) > 0`.
   - If `oldMain == curMain`, returns `true`.
   - Verifies strict ancestry: `gitOrPinned(gitDir, tree, "merge-base", "--is-ancestor", oldMain, curMain)` succeeds (rejects rewound/force-pushed base).
   - Inspects `raw, err := gitOrPinned(gitDir, tree, "diff", "--raw", "-z", "--no-renames", oldMain, curMain)`:
     - On `err != nil`, returns `false`.
     - If `raw == ""` (empty commit on base), returns `true`.
     - Parses every NUL-delimited header+path entry strictly (same framing check as `safeNames`, failing closed on malformed output) and calls `PathsDisjointFromScope(changed, scope)`.
3. **`DiffDigest(tree, base, sha string) (string, error)`:**
   - Validates `objectID` on `base` and `sha`.
   - Streams `git diff --binary --no-ext-diff --no-textconv base sha` via `gitCommand` directly into `sha256.New()` (30s timeout, zero full-diff memory buffering) and returns lowercase 64-hex SHA-256 digest.
4. **`Job.checkHeadPinned` (`gates.go:206-211`):**
   - When `j.Main != "" && j.BaseBranch != ""`:
     - Resolves `main, err := gitOrPinned(gitDir, j.Tree, "rev-parse", "refs/heads/"+j.BaseBranch)`.
     - If `err != nil`: return `BASE_MOVED`.
     - If `main != j.Main`: allow ONLY when `len(j.Scope) > 0 && DisjointBaseAdvance(gitDir, j.Tree, j.Main, main, j.Scope)`; otherwise return `BASE_MOVED`.
   - Existing merge-tree / ancestry / scope checks continue to validate the candidate cleanly against `j.Main` (and `j.BaseAfterDeps`) while the task runs on its pinned base.

#### B. `v3/internal/book/book.go` & `v3/internal/release/release.go`
1. Extend `book.Proof` with 4 backward-compatible `json:",omitempty"` fields:
   - `ReviewedSHA string` — pre-rebase candidate SHA `S0` reviewed by `Worker`, `L1`, `L2`/`L2Spec`, and any `Arbiter`/`SpecArbiter`.
   - `RebasedFrom string` — original `Main` (`M0`) before mechanical disjoint rebase.
   - `RebaseL1 string` — comma-separated post-rebase `check` Run IDs executed on the rebased SHA `p.SHA` (`S1`).
   - `DiffSHA256 string` — 64-hex SHA-256 of bit-identical `DiffDigest(replayBase, S0) == DiffDigest(curMain, S1)`.
2. Update `release.Green(s book.State, p book.Proof) bool`:
   - **Normal proof (`p.ReviewedSHA == ""`):** MUST have `p.RebasedFrom == "" && p.RebaseL1 == "" && p.DiffSHA256 == ""` (fail closed on partial rebase metadata). All existing checks bind identically to `p.SHA == t.SHA`.
   - **Mechanically rebased proof (`p.ReviewedSHA != ""`):**
     - Requires: `len(t.AllowedPaths) > 0`, `SHA.MatchString(p.ReviewedSHA)`, `p.ReviewedSHA != p.SHA`, `SHA.MatchString(p.RebasedFrom)`, `SHA.MatchString(p.Main)`, `p.RebasedFrom != p.Main`, `isHex64(p.DiffSHA256)`, `p.RebaseL1 != ""`, `p.SHA == t.SHA`, `p.Hygiene == p.SHA`, and `!p.L2Skipped`.
     - Validates `Worker`, `L1` (pre-rebase checks), `L2` (`critic`), `L2Spec` (`spec_critic` when required), `Arbiter`, `SpecArbiter` with the EXACT same ordering, `AttemptID`, `ManifestSHA256`, and cross-family rules bound to `reviewedSHA = p.ReviewedSHA`.
     - Computes `reviewEnd` = maximum `.End` across all review/arbiter runs (`c`, `sc`, `a`, `sa`).
     - Validates every check ID in `p.RebaseL1`: must be a distinct `check` run bound to `p.SHA` (the rebased SHA), `AttemptID`, `ManifestSHA256`, `verify.Passed(f)`, `f.SHA == p.SHA`, `l.Start >= reviewEnd`, monotonic `l.Start >= prevEnd`, `p.At == 0 || p.At >= l.End`, AND the exact set of cleaned check paths in `p.RebaseL1` MUST equal the check paths in `p.L1` (count == `p.Files`).
   - `release.Verified(s, p)` continues to enforce all publication gates unchanged (`p.Merge == p.SHA && p.Push == p.SHA && ...`).

---

### 3.2 Disjoint-AllowedPaths Merge Queue & Mechanical Auto-Rebase (`W2B-02`)

#### A. `v3/internal/engine/engine.go` & `v3/internal/engine/merge_queue.go`
1. Add `LocalMerge bool` (`yaml:"local_merge"`) to `engine.Policy` (default `false`).
2. In `attempt.prepare` (`engine.go:492`): when resuming an existing worktree (`a.t.Worktree != ""`) on rework, verify scope against `scopeBase := a.t.BaseAfterDeps` (falling back to `main` if empty) so a prior disjoint advance of `main` does not falsely trigger `PREPARE_TREE`.
3. Extract post-approval integration in `attempt.execute` into `a.integrateAccepted(s, p, effectiveScope)` serialized under `a.integration.Lock()`:
   - **Legacy / No-Merge Mode (`!a.Publish && !a.LocalMerge`):** Preserves existing behavior identically (records `book.Proof` if `closeRequest || ReviewRowIntermediateDual`, marks task `done`, does NOT mutate `a.Repo`).
   - **Serialized Merge Queue Mode (`a.Publish || a.LocalMerge`):**
     1. Acquire `a.integration.Lock()` (defer unlock). Check `a.fence()`.
     2. Read `curMain, err := runtime.Git(a.Repo, "rev-parse", "refs/heads/"+a.baseBranch())`.
     3. Check target repository safety: `curBranch, err := runtime.Git(a.Repo, "branch", "--show-current")`; if `curBranch != a.baseBranch() || !runtime.Clean(a.Repo, curMain)` -> fail closed with `LOCAL_MERGE_DIRTY` (never retry worker or mutate a dirty/wrong-branch checkout).
     4. **If `curMain != a.main` (base advanced while task ran):**
        - Determine `replayBase := a.t.BaseAfterDeps` (fallback `a.main`).
        - Verify all fail-closed preconditions:
          - `len(effectiveScope) > 0`
          - `runtime.Git(a.t.Worktree, "merge-base", "--is-ancestor", a.main, curMain)` succeeds
          - `replayBase == a.main` OR `runtime.Git(a.t.Worktree, "merge-base", "--is-ancestor", replayBase, curMain)` succeeds
          - `runtime.DisjointBaseAdvance("", a.t.Worktree, replayBase, curMain, effectiveScope)` is `true`
        - If ANY precondition fails: return `a.retry("BASE_MOVED · Base branch advanced on overlapping or unscoped paths")`.
        - Compute `origSHA := p.SHA`, `origMain := a.main`, `preDigest, err := runtime.DiffDigest(a.t.Worktree, replayBase, origSHA)`.
        - Execute mechanical rebase: `runtime.Git(a.t.Worktree, "rebase", "--onto", curMain, replayBase)`.
          - On error: best-effort `runtime.Git(a.t.Worktree, "rebase", "--abort")` and return `a.retry("REBASE_CONFLICT · Mechanical rebase onto " + curMain[:7] + " conflicted")`.
        - Read `rebasedSHA, err := runtime.Git(a.t.Worktree, "rev-parse", "HEAD")`.
        - Verify post-rebase invariants:
          - `rebasedSHA != origSHA`
          - `runtime.Clean(a.t.Worktree, rebasedSHA)`
          - `runtime.Git(a.t.Worktree, "merge-base", "--is-ancestor", curMain, rebasedSHA)` succeeds
          - `runtime.Inspect(a.t.Worktree, curMain, rebasedSHA)` succeeds (hygiene)
          - `runtime.WithinScope(a.t.Worktree, curMain, rebasedSHA, effectiveScope)` is `true`
          - `postDigest, err := runtime.DiffDigest(a.t.Worktree, curMain, rebasedSHA)` succeeds AND `postDigest == preDigest`
          - If ANY check fails: best-effort `runtime.Git(a.t.Worktree, "reset", "--hard", origSHA)` and return `a.retry("REBASE_DRIFT · Rebased diff differed from reviewed diff")`.
        - Update `a.main = curMain`, `a.t.SHA = rebasedSHA`, `a.t.BaseAfterDeps = curMain`, and record `change("rebased", false, func(x *book.Tx) error { x.Put(a.t); return nil })`.
        - Run **fast post-rebase L1 checks** on `rebasedSHA` (`for _, file := range a.checks()`):
          - If any check fails: return `a.retry("POST_REBASE_L1 " + file.Path + ": " + f.Failure)` (worktree stays cleanly on `rebasedSHA` with `BaseAfterDeps = curMain` for targeted worker fix!).
        - Populate rebased proof fields: `p.ReviewedSHA = origSHA`, `p.RebasedFrom = origMain`, `p.SHA = rebasedSHA`, `p.Main = curMain`, `p.Hygiene = rebasedSHA`, `p.RebaseL1 = strings.Join(rebaseChecks, ",")`, `p.DiffSHA256 = postDigest`.
        - Re-check `a.fence()` and verify `refs/heads/<baseBranch>` is still `curMain` (fail closed `LOCAL_MERGE_CONFLICT` if externally mutated mid-L1).
        - Re-read `s, err = a.B.View(0)` and verify `release.Green(s, p)` is `true` (else `PROOF_INVALID`).
     5. **Final integration inside `a.integration.Lock()`:**
        - If `a.Publish`:
          - Check `RequireOwnerConfirmBeforeRelease` before releasing (same behavior as today, now supporting rebased proof).
          - Execute `release.Execute` (`ff-only` merge + `push/ci/deploy/smoke`) + `release.Record` (note: do NOT double-lock `a.integration.Lock()`!).
        - If `!a.Publish && a.LocalMerge`:
          - Verify `runtime.Inspect(a.t.Worktree, p.Main, p.SHA)` and `runtime.Clean(a.Repo, p.Main)`.
          - Execute `runtime.Git(a.Repo, "merge", "--ff-only", p.SHA)` and verify `runtime.Clean(a.Repo, p.SHA)`.
          - Set `p.Merge = p.SHA`.
          - Record `accepted` transaction in `book.db` (`a.t.Status = "done"`, persist `p` with `p.ID = P<n>` and `release.Green(x.State, p)` check; close request when `closeRequest` holds).

---

### 3.3 Automatic Worktree GC (`W2B-03`)

#### A. `v3/internal/engine/gc.go` & `v3/internal/engine/portfolio.go`
1. Add `WorktreeGCInterval = 10 * time.Minute` and `(e *Engine) PruneWorktrees(s book.State) (int, error)` serialized under `e.register.Lock()`:
   - Lists entries in `e.Root` (non-recursive).
   - For each entry name `id`:
     - **Guard 1 (Known Project Task):** `t, ok := s.Tasks[id]`; skip unless `ok && t.ID == id && t.Project == e.Project`.
     - **Guard 2 (Strict Terminal Status):** skip unless `t.Status == "done" || t.Status == "stopped"` (NEVER touch `queued`, `waiting_deps`, `running`, `checking`, `reviewing`, `arbitrating`, `releasing`, `rework`, `paused`, `waiting_question`, or `failed`).
     - **Guard 3 (No Active Lease):** skip if `s.Leases[id].Token != ""`.
     - **Guard 4 (No Open Question):** skip if any `q` in `s.Questions` has `q.Status == "open" && q.Task == id`.
     - **Guard 5 (Strict Path Containment & Non-Symlink):** `dir := filepath.Join(e.Root, id)`; `os.Lstat(dir)` must be a real directory (not a symlink), `filepath.Dir(filepath.Clean(dir)) == filepath.Clean(e.Root)`, and `dir != e.Repo`.
     - Remove via `runtime.Git(e.Repo, "worktree", "remove", "--force", dir)`. If git reports the directory is not a registered worktree (orphaned directory after manual prune), verify `os.Lstat` guards again and remove via `os.RemoveAll(dir)`.
     - Preserve Git branches (`df/T*` / `df3/T*`) and commits in `.git` so all `Deps` SHAs and audit proofs remain reachable.
   - After scanning entries, if `removed > 0`, run `runtime.Git(e.Repo, "worktree", "prune")` and best-effort record a summary signal `book.Signal{ID: "worktree_gc:" + e.Project, Kind: "worktree_gc", Ref: fmt.Sprintf("removed=%d", removed), At: x.At}` in `e.B`.
2. In `v3/internal/engine/portfolio.go` (`Portfolio.Run`):
   - Run a best-effort startup pass (`PruneWorktrees`) for every non-stopped member right after `collector.Refresh(ctx)` using `p.B.View(0)`.
   - Run a periodic pass every `WorktreeGCInterval` inside `Portfolio.Run` (non-fatal on transient errors so GC never crashes the portfolio daemon).

---

### 3.4 Fleet 4-Slot Scaling, `local_merge` Config & Diamond Plan Guidance (`W2B-04`)

1. **`v3/ops/cutover/fleet-prod.json`:**
   - Raise global `slots` from `6` to `8` (memory budget `8 * 1536 MiB = 12 GiB` well within `31 GiB` `cloud-worker`).
   - Raise `slots` from `2` to `4` for multi-module active projects: `darkfactory`, `optimization`, `armwrestling-world-model`, `hilbert-agent`, `autoresearcher`, and `agent-catalog` (`1 -> 4`). Keep `lh-interview-coach`, `music-restoration`, `bsu-cabinet-skill` at `2` and `personal-intel` strictly at `1`.
   - Enable `"local_merge": true` on `darkfactory` (with `"publish": false` unchanged); keep `"local_merge": false` (default) on all other projects including `personal-intel`.
2. **`v3/ops/cutover/generate-fleet.sh`:**
   - Validate optional boolean `local_merge` (default `false`) per project using `require_bool`.
   - Reject `local_merge: true` on any `PRIVATE_LOCKED` project (`personal-intel`) as an extra defense-in-depth guard.
   - Emit `local_merge: true|false` in generated `fleet-prod.yaml`.
3. **`v3/cmd/df3/cutover_test.go`:**
   - Update global slots expectation (`m.Slots != 8`) and verify per-project `slots == 4` and `local_merge == true` on `darkfactory`, `local_merge == false` and `slots == 1` on `personal-intel`, and fail-closed validation on invalid `local_merge` types or `personal-intel` `local_merge: true`.
4. **`docs/lead-intake.md`:**
   - Add a concise **Diamond Plan («Ромб»)** subsection under Stage 2 explaining how leads structure parallel plans: `Contract -> 2–4 disjoint AllowedPaths subsystems -> thin Join` (5–6 cohesive tickets instead of long serial chains) so the Disjoint-`AllowedPaths` Merge Queue and 4-slot parallelism operate at full throughput without `BASE_MOVED`.

---

## 4. Verification & Acceptance Criteria (`D-118`)

### Automated L1 Gates
- `cd v3 && go vet ./... && go test -race -count=1 ./...`
- `cd v3 && go test -race -count=1 -tags=bwrap ./internal/runtime/...`
- `cd v3 && make check` (Go `-race`, web tests, 42 Playwright E2E, `smoke.mjs`, `meter.mjs`)
- `dfc hygiene-check` (`0 hits`)

### Live Cutover & Mandatory `D-118` Parallelism Proof on `cloud-worker`
1. Save rollback backup of `~/.local/bin/dfc` and `~/.config/df3/fleet-prod.yaml`.
2. Build & atomically install new `dfc` + regenerated `fleet-prod.yaml` (`slots: 8`, `darkfactory.slots: 4`, `darkfactory.local_merge: true`).
3. Restart `df3-*`, confirm `4/4 active`, exact `/proc/<MainPID>/exe` SHA-256 match, `/healthz` OK, `/api/state` HTTP 200.
4. Observe automatic Worktree GC signal `worktree_gc:darkfactory` reclaiming historical `done`/`stopped` worktrees from `~/.local/state/df3-live/trees/darkfactory/` while preserving all Git branches/commits.
5. Execute a real 2-branch diamond plan in live `dfc` (`dfc spec-review` passing in `<= 3` rounds -> `dfc enqueue`), proving from `book.db` + `git log`:
   - `>= 2` concurrent leases/tasks running simultaneously (`t1.Start < t2.End && t2.Start < t1.End`).
   - 1st task fast-forwards `main` (`M0 -> M1`).
   - 2nd task completes WITHOUT `BASE_MOVED`, mechanically rebases onto `M1`, runs post-rebase L1, records `book.Proof` with `ReviewedSHA != SHA`, `RebasedFrom == M0`, `Main == M1`, `Merge == SHA`, `RebaseL1 != ""`, `DiffSHA256 != ""`, with ZERO repeat worker runs and ZERO repeat `5A`/`5B` LLM runs!
   - If `~/.local/state/darkfactory/opencode-usage.json` is live (`<= 5m`, 3 windows), verify `>= 1` task + `>= 1` review on `pi/deepseek-v4.1-flash`; otherwise record `[AWAITING_LIVE_OPENCODE_USAGE_FEED]` honestly while proving live `codex <-> agy/gemini-helium` execution.
