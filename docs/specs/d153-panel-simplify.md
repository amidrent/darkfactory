# D-153 Specification: Parallel 2-Family Stage 3 Spec-Review Panel & Built-In 1-Shot Engine Simplify Stage

**Status:** Stage 2 Draft (Owner Decision `D-153`, closing `D-140`)
**Target Repository:** `darkfactory` (`v3/`)
**Base Commit:** `ca36c94c`

---

## 1. Objectives & Scope

Owner decision `D-153` mandates two tightly scoped upgrades in the `dfc` controller (`v3/internal/{book,specreview,runtime,release,engine}/` and `v3/cmd/df3/`):

1. **Parallel 2-Family Stage 3 Panel (`dfc spec-review`):**
   - Run **2 independent reviewer families concurrently** by default (`seatA.Family != seatB.Family`, neither in `AuthorFamilies`, respecting `D-137` `security_audit` OpenAI exclusion) in isolated read-only `bwrap-ro` sandboxes.
   - Allow `--panel 1` **only** for `profile == "quick"`; default is `--panel 2` for all profiles (`feature`, `hardened`, `research`, and default `quick`).
   - Support explicit **graceful degradation** when live quota leaves only 1 eligible non-author family (`PanelDegraded: true`, `PanelSize: 1`), while preserving 100% backward-compatible replay of all historical single-reviewer `SpecReview` events in live `book.db`.
   - Aggregate panel outputs into one round `book.SpecReview` with per-reviewer provenance (`Members`, `SpecFinding.FoundBy`, `SpecFinding.RunIDs`), never dropping unique P0/P1 findings from the second reviewer, and passing only when both reviewers report zero open P0/P1 findings.

2. **Built-In 1-Shot `Simplify` Stage (`v3/internal/engine/`, closing `D-140`):**
   - Enabled by default for all `feature` and `hardened` tickets enqueued via `dfc enqueue`; disabled by default on `quick` (opt-in via `dfc enqueue --simplify` or `"simplify": true` in `plan.json`).
   - Implements the exact 2-step behavior-preserving contract from `agent-catalog/library/ops/review/SKILL.md`:
     - Runs **after** Stage 5 L1 + dual blind `5A + 5B APPROVE` on the already-proven clean `approvedSHA`, and **before** `integrateAccepted`.
     - Durable one-shot lock persisted in `book.db` (`Task.Simplification`: `pending | done | skipped`, `Task.SimplificationAttempted: bool`) written **before** Step 1 begins so restarts/resumes can never loop.
     - **Step 1 (RO Finder):** read-only `bwrap-ro` pass (`Role: "simplify_finder"`, preferring `pi/deepseek-v4.1-flash`, fallback `agy/gemini-helium` / `pi/gemini-helium` / `codex/gpt-6.3-astra`) across the 5 axes (`Reuse`, `Simplification`, `Efficiency`, `Altitude`, `Prompts/Docs`) on `base..approvedSHA`. Zero findings -> `Simplification = "skipped"`, merge original `approvedSHA`.
     - **Step 2 (Scoped Apply + Full L1 + Hygiene + Fresh RO Hunk Check + Fail-Closed Rollback):** writable `bwrap-rw` edits (`Role: "simplify_apply"`) strictly inside the pinned closing snapshot files (`changedFiles(base..approvedSHA) ∩ effectiveScope`), followed by full `L1`, `runtime.Inspect` hygiene (and hardened sensitive-diff gate), and 1 fresh independent read-only hunk check (`Role: "simplify_check"`, `Family != applyRun.Family`) verifying identical behavior.
     - **Fail-closed rollback:** Any Step 2 failure (apply error, scope/snapshot violation, hygiene failure, L1 failure, missing/failing RO hunk check) automatically hard-resets the worktree back to `approvedSHA`, persists `Simplification = "skipped"` with reason (keeping `SimplificationAttempted = true`), and merges the already-proven `approvedSHA` — `Simplify` NEVER breaks or blocks a green ticket.

---

## 2. Part 1 — Parallel 2-Family Stage 3 Spec-Review Panel

### 2.1 Book Schema & Replay Compatibility (`v3/internal/book/`)

All new fields use `json:",omitempty"` so existing `book_events` rows in live `book.db` replay identically:

```go
type SpecFinding struct {
    ID               string   `json:",omitempty"`
    Category         string   `json:",omitempty"`
    ResolutionMarker string   `json:",omitempty"`
    Status           string   `json:",omitempty"`
    EvidenceRef      string   `json:",omitempty"`
    FoundBy          []string `json:",omitempty"` // e.g. ["openai/gpt-6.3-astra", "deepseek/deepseek-v4.1-flash"]
    RunIDs           []string `json:",omitempty"` // matching book.Run IDs
}

type SpecReviewMember struct {
    RunID        string `json:",omitempty"`
    Provider     string `json:",omitempty"`
    Family       string `json:",omitempty"`
    Model        string `json:",omitempty"`
    Status       string `json:",omitempty"`
    OpenFindings int    `json:",omitempty"`
    Summary      string `json:",omitempty"`
}
```

Added to `book.SpecReview`:
```go
    PanelSize     int                `json:",omitempty"` // 1 or 2 for D-153 writes; 0 for legacy records
    PanelDegraded bool               `json:",omitempty"` // true when panel=2 degraded to 1 due to quota
    Members       []SpecReviewMember `json:",omitempty"`
```

**Cloning & Validation (`book.go`, `spec_review.go`):**
- `cloneSpecReview` deep-clones `Members` and each `Findings[i].FoundBy` and `Findings[i].RunIDs`.
- `validReviewChain`:
  - `PanelSize` must be in `[0, 2]`.
  - If `PanelDegraded`, `PanelSize` must be `1`.
  - If `len(Members) > 0`:
    - When `PanelSize > 0`, `len(Members) == PanelSize`.
    - Each member must have `Clean(RunID)`, `Clean(Provider)`, `Clean(Family)`, `Clean(Model)`, `validSpecReviewStatus(Status)`, `OpenFindings >= 0`, and if `Summary != ""`, `Clean(Summary)`.
    - Member `Family` values must be pairwise distinct and disjoint from `sr.AuthorFamilies`.
    - If `sr.Status == "pass"`, every member must have `Status == "pass"` and `OpenFindings == 0`.
  - For every `f` in `sr.Findings`, every entry in `f.FoundBy` and `f.RunIDs` must satisfy `Clean(...)`.
- Legacy records (`PanelSize == 0`, `Members == nil`, `FoundBy == nil`, `RunIDs == nil`) pass unchanged.

### 2.2 Panel Size Policy & CLI (`v3/cmd/df3/spec_review.go`, `v3/internal/specreview/`)

- CLI flag: `--panel int` (default `0`, meaning auto-resolve to `2`).
- `Request.PanelSize int`:
  - `0` -> effective requested size `2`.
  - `2` -> allowed for all profiles.
  - `1` -> allowed **only** when `pkt.Profile == book.ProfileQuick`; rejected fail-closed with fault `SPEC_REVIEW_PANEL_INVALID` for `feature`, `hardened`, `research`.
  - Any value `< 0` or `> 2` -> fault `SPEC_REVIEW_PANEL_INVALID`.

### 2.3 Seat Selection & Graceful Degradation (`SelectPanelSeats`)

`SelectPanelSeats(seats, roleProviders, quota, authorFamilies, securityAudit, requestedSize)`:
1. Selects primary `seatA` via `SelectSeat(seats, roleProviders, quota, authorFamilies, securityAudit)`. If none available -> `QUOTA_EMPTY` (fail-closed).
2. If `requestedSize == 1` -> returns `[seatA], degraded=false`.
3. If `requestedSize == 2`:
   - Excludes `append(slices.Clone(authorFamilies), seatA.Family)`.
   - Selects `seatB` via `SelectSeat(...)` with those exclusions.
   - If `seatB` is found -> returns `[seatA, seatB], degraded=false` (`seatA.Family != seatB.Family`).
   - If `seatB` fails with `QUOTA_EMPTY` -> returns `[seatA], degraded=true` (graceful degradation, `PanelSize = 1, PanelDegraded = true`).
4. `SelectSeat` preference order updated for active fleet (`D-141/D-144/D-145`):
   - `openai/gpt-6.3-astra` (rank 0) -> `deepseek/deepseek-v4.1-flash` (rank 1) -> `google/gemini-helium` / other non-anthropic (rank 2) -> `anthropic` (rank 3).
   - Preserves `roleProviders["spec_review"]` filtering and `roleProviders["arbiter"]` fallback, plus `D-137` OpenAI exclusion when `securityAudit == true`.

### 2.4 Concurrent Execution & Fail-Closed Error Handling

- Each panel seat gets a unique `runID`: `sr-<case>-r<round>-s<idx>-<rand12>` and unique Herdr tab title, and runs concurrently via `sync.WaitGroup` under a shared cancelable context `panelCtx`.
- Both executors mount the repo read-only (`bwrap-ro`) with isolated temp homes/output files and identical `Prompt` + `SessionRaw`.
- If any seat returns an execution/parse error, `cancelPanel()` cancels the sibling and `Run` fails closed without committing a partial `SpecReview` (no silent downgrade from a crashed second reviewer).
- After both complete, defense-in-depth re-reads `pkt` and rejects with `REPO_MUTATED` if `ManifestSHA256` changed.

### 2.5 Conservative Aggregation & Provenance (`AggregatePanelOutputs`)

1. Validate each seat's `ReviewOutput` independently with `ValidateFindings(state, project, caseID, plan.Prev, out, at)`.
2. Merge findings deterministically by exact `f.ID` (preserving order: prior open findings first, then seat 1 findings, then unique seat 2 findings):
   - Single-seat finding: preserved intact with `FoundBy: [seat.Family+"/"+seat.Model]`, `RunIDs: [runID]`.
   - Shared `ID` reported by both seats:
     - `FoundBy` and `RunIDs` contain both seats in deterministic seat order.
     - Status merges conservatively (fail-closed):
       - If either seat reports `open` or `still_open`: merged status is `still_open` if either is `still_open` (or `ID` was open in `plan.Prev`), else `open`.
       - Else (both closed): `fixed` if either is `fixed`, else `dismissed`.
     - `ResolutionMarker`: `"User decision needed"` wins if either seat marked it; otherwise first non-empty marker.
     - `Category`: first non-empty category.
     - `EvidenceRef`: combine distinct non-empty evidence refs tagged with `[<family>/<model>]`, truncated safely to `<= 4096` runes while preserving `book.Clean`. Note: for closed `User decision needed` findings where both seats cite a verified owner `DecisionID`, keep the leading `D<n>` token first so `extractDecisionRef` remains valid!
3. Overall status:
   - `"pass"` **iff** `openCount == 0` AND every member's `Status == "pass"`.
   - `"block"` if `openCount > 0` AND any member's `Status == "block"`.
   - `"revise"` otherwise.
4. Summary: concise merged summary tagging each reviewer `[<family>/<model>: <status>] <summary>` (kept within `<= 4096` bytes and `book.Clean`).
5. Atomic commit (`cfg.Book.Change`):
   - Re-validates round chain and each seat's findings at `x.At`.
   - Persists one `book.Run` (`Role: "spec_review"`) per executed seat, plus one `book.SpecReview` (`RunID/Provider/Family/Model` populated from seat 0 for legacy consumers, plus `PanelSize`, `PanelDegraded`, `Members`).
   - `Result` adds `SelectedSeats`, `PanelSize`, `PanelDegraded`, `Runs` while preserving `SelectedSeat` and `Run` (seat 0).

---

## 3. Part 2 — Built-In 1-Shot `Simplify` Stage (`D-140` / `D-153`)

### 3.1 Book Schema & Profile Defaults (`v3/internal/book/`, `v3/internal/engine/enqueue.go`, `v3/cmd/df3/enqueue.go`)

Added to `book.Task` (all `json:",omitempty"`):
```go
    Simplify                bool   `json:",omitempty"` // whether 1-shot Simplify is enabled for this task
    Simplification          string `json:",omitempty"` // "" | "pending" | "done" | "skipped"
    SimplificationAttempted bool   `json:",omitempty"` // durable one-shot lock persisted before Step 1
    SimplifyReason          string `json:",omitempty"` // concise outcome/rollback reason
    SimplifiedFromSHA       string `json:",omitempty"` // original L2-approved SHA before Simplify edits
    SimplifyFinderRunID     string `json:",omitempty"`
    SimplifyApplyRunID      string `json:",omitempty"`
    SimplifyCheckRunID      string `json:",omitempty"`
```

Added to `book.Proof` (all `json:",omitempty"`):
```go
    SimplifiedFrom string `json:",omitempty"` // L2-approved SHA when Simplify produced a new commit
    SimplifyFinder string `json:",omitempty"` // simplify_finder Run ID
    SimplifyApply  string `json:",omitempty"` // simplify_apply Run ID
    SimplifyL1     string `json:",omitempty"` // comma-separated L1 check Run IDs on simplified SHA
    SimplifyCheck  string `json:",omitempty"` // fresh RO simplify_check Run ID
```

Profile defaults & CLI:
- `book.DefaultSimplify(profile string) bool`: returns `true` for `ProfileFeature` and `ProfileHardened`; `false` for `ProfileQuick` and `ProfileResearch`.
- `dfc enqueue`: adds `--simplify` bool flag (opts in when profile is `quick`/`research`, harmless no-op when already default `true`).
- `EnqueuePlan` & `EnqueueTicket`: add optional `Simplify *bool` (`json:"simplify,omitempty"`). Precedence: `ticket.Simplify` -> `plan.Simplify` -> `req.Simplify` (if true) -> `book.DefaultSimplify(profile)`.
- Note: Legacy `Task{}` records without `Simplify: true` (including existing unit tests constructing `Task` directly) do not run `Simplify`, preserving 100% test and replay compatibility.

### 3.2 Runtime Roles, Eligibility & Prompting (`v3/internal/runtime/`)

Three explicit runtime roles added to `Seat.Eligible`, `instructions`, `cli.go`, and `engine.go`:
1. **`simplify_finder`** (`ReadOnly: true`, `bwrap-ro`):
   - `Seat.Eligible("simplify_finder")`: same as `critic` (`s.Model != "gemini-4-hydrogen"`).
   - Prompt embeds the exact 5-axis `review/SKILL.md` rubric (`Reuse`, `Simplification`, `Efficiency`, `Altitude`, `Prompts/Docs`), pinned closing snapshot file list, and `git diff base..SHA`.
   - Verdict contract via `dfc verdict`:
     - `APPROVE` = zero strictly behavior-preserving simplifications found.
     - `REQUEST_CHANGES --finding '<numbered findings>'` = concrete strictly behavior-preserving simplifications inside closing snapshot.
2. **`simplify_apply`** (`ReadOnly: false`, `bwrap-rw`):
   - `Seat.Eligible("simplify_apply")`: same as `worker` (`s.Model != "gemini-4-hydrogen"`, non-anthropic except enrolled `agy/claude-opus-5.5`).
   - Receives Step 1 findings in `Feedback` and strict closing snapshot file list in `Scope`.
   - Applies only strictly behavior-preserving non-taste simplifications inside the closing snapshot, runs local tests, commits on branch, and runs `dfc submit --run <id> --sha "$(git rev-parse HEAD)"` (or submits unchanged `approvedSHA` if all items dropped by taste/scope filter).
3. **`simplify_check`** (`ReadOnly: true`, `bwrap-ro`):
   - `Seat.Eligible("simplify_check")`: same as `critic`.
   - Fresh independent reviewer (`Family != applyRun.Family`) inspecting `git diff approvedSHA..candidateSHA` and new L1 checks.
   - Verdict contract via `dfc verdict`: `APPROVE` iff behavior is strictly identical and no caller broke; otherwise `REQUEST_CHANGES --finding '...'`.

### 3.3 Seat Routing & Execution Flow (`v3/internal/engine/simplify.go`)

Executed inside `attempt.execute(s)` **after** `release.Green(s, p)` confirms `approvedSHA := p.SHA`, and **before** `a.integrateAccepted(s, p, effectiveScope)`:

1. **Eligibility & Durable One-Shot Lock:**
   - Guard: `if !a.t.Simplify || a.t.SimplificationAttempted || (a.t.Simplification != "" && a.t.Simplification != "pending") { return p, nil }`.
   - Persist immediately to `book.db` **before Step 1**:
     `a.t.Simplification = "pending"`, `a.t.SimplificationAttempted = true`.
   - Compute `closingFiles` = repo-relative files modified in `a.main..approvedSHA` intersected with `effectiveScope`. If `len(closingFiles) == 0` -> mark `Simplification = "skipped"`, `SimplifyReason = "empty_closing_snapshot"`, return `p`.

2. **Step 1 — RO Finder (`simplify_finder`):**
   - Routing order: prefer `pi/deepseek-v4.1-flash`, then `agy/gemini-helium` / `pi/gemini-helium`, then `codex/gpt-6.3-astra`, then any eligible seat in `critic`/`spec_critic`/`worker` pools with quota `>= 5%` (respecting `D-137` `SecurityAudit` OpenAI exclusion).
   - Run `a.callWithOpts` with `role: "simplify_finder"`, `diff: a.reviewDiff`, `readOnly: true`, `scopeOverride: closingFiles`.
   - If quota empty / adapter error / non-ok status: persist `Simplification = "skipped"`, `SimplifyReason = "finder_error:..."`, return original `p` (never fails the green ticket!).
   - If `finderRun.Verdict == "APPROVE"` (or `finderRun.Verdict == "REQUEST_CHANGES"` with empty findings): persist `Simplification = "skipped"`, `SimplifyReason = "no_findings"`, `SimplifyFinderRunID = finderRun.ID`, return original `p`.

3. **Step 2 — Scoped Apply + Full L1 + Hygiene + RO Hunk Check:**
   - Helper `rollback(reason string)` (fail-closed):
     - Resets worktree cleanly to `approvedSHA` (`git checkout --force <branch>`, `git reset --hard <approvedSHA>`, `git clean -fd`), verifies `runtime.Clean(a.t.Worktree, approvedSHA)`.
     - Persists `a.t.SHA = approvedSHA`, `a.t.Simplification = "skipped"`, `a.t.SimplifyReason = fault.Summary("rollback: "+reason, 300)`, `a.t.SimplifiedFromSHA = ""`, `a.t.SimplifyFinderRunID = finderRun.ID`.
     - Returns original green `p` unchanged!
   - **Pre-apply drift check:** confirm `runtime.Clean(a.t.Worktree, approvedSHA)`; otherwise `rollback("worktree_drift")`.
   - **Apply (`simplify_apply`):**
     - Route preferring `pi/deepseek-v4.1-flash`, then task's worker pool (respecting `SecurityAudit`).
     - Run with `scopeOverride: closingFiles`, `feedbackOverride: finderFindings`.
     - If error / `Verdict != "DONE"` -> `rollback("apply_failed")`.
     - If `applyRun.SHA == approvedSHA` -> persist `Simplification = "skipped"`, `SimplifyReason = "no_edits_applied"`, `SimplifyFinderRunID = finderRun.ID`, `SimplifyApplyRunID = applyRun.ID`, return original `p`.
     - Verify:
       - `runtime.Clean(a.t.Worktree, applyRun.SHA)`
       - `merge-base --is-ancestor approvedSHA applyRun.SHA`
       - `runtime.WithinScope(a.t.Worktree, approvedSHA, applyRun.SHA, closingFiles)` AND `runtime.WithinScope(a.t.Worktree, a.main, applyRun.SHA, effectiveScope)`
       - `runtime.Inspect(a.t.Worktree, a.main, applyRun.SHA)` (hygiene)
       - If `spec.Name == book.ProfileHardened`: `!runtime.SensitiveDiff(newFullDiff)`.
       - Any failure -> `rollback(...)`.
   - **Full L1 on `applyRun.SHA`:**
     - Temporarily set `a.t.SHA = applyRun.SHA` in Book for check binding, run all `a.checks()`.
     - Any check error or `!verify.Passed(f)` -> `rollback("l1_failed: " + file.Path)`.
   - **Fresh RO Hunk Check (`simplify_check`):**
     - Diff passed to checker = `git diff --no-ext-diff --no-textconv approvedSHA applyRun.SHA`.
     - Route strictly with `hardExcept: []string{applyRun.Family}` (fresh independent family!).
     - If quota empty, error, or `Verdict != "APPROVE"` -> `rollback("hunk_check_rejected")`.
   - **Commit Simplified Proof:**
     - Update `a.t`: `SHA = applyRun.SHA`, `Simplification = "done"`, `SimplifyReason = "verified"`, `SimplifiedFromSHA = approvedSHA`, `SimplifyFinderRunID = finderRun.ID`, `SimplifyApplyRunID = applyRun.ID`, `SimplifyCheckRunID = hunkRun.ID`.
     - Update `p`: `SHA = applyRun.SHA`, `Hygiene = applyRun.SHA`, `SimplifiedFrom = approvedSHA`, `SimplifyFinder = finderRun.ID`, `SimplifyApply = applyRun.ID`, `SimplifyL1 = strings.Join(simplifyChecks, ",")`, `SimplifyCheck = hunkRun.ID`.
     - Validate `release.Green(liveState, p)`! If somehow false -> `rollback("proof_invalid")`.
     - Return updated `p` to `integrateAccepted`.

### 3.4 `release.Green` & Auto-Rebase Compatibility (`v3/internal/release/release.go`, `v3/internal/engine/engine.go`, `merge_queue.go`)

`release.Green(s, p)` verifies the exact cryptographic receipt chain in all 4 combinations:
1. **Standard (no Simplify, no Rebase):** `worker -> L1 -> L2/L2Spec` all on `p.SHA`.
2. **Rebase only (no Simplify):** `worker -> L1 -> L2/L2Spec` on `p.ReviewedSHA`, then `RebaseL1` on `p.SHA`.
3. **Simplify only (no Rebase):** `worker -> L1 -> L2/L2Spec` on `p.SimplifiedFrom`, then `SimplifyFinder` (on `p.SimplifiedFrom`, `Start >= reviewEnd`) -> `SimplifyApply` (on `p.SHA`, `Verdict == DONE`, `Start >= finder.End`) -> `SimplifyL1` (same check path set on `p.SHA`, `Start >= apply.End`) -> `SimplifyCheck` (on `p.SHA`, `Family != apply.Family`, `Verdict == APPROVE`, `Start >= simplifyL1End`).
4. **Simplify + Auto-Rebase:** `worker -> L1 -> L2/L2Spec` on `p.SimplifiedFrom`, `SimplifyFinder -> SimplifyApply -> SimplifyL1 -> SimplifyCheck` producing `p.ReviewedSHA` (`p.ReviewedSHA != p.SimplifiedFrom`), and finally `RebaseL1` on `p.SHA` (`Start >= simplifyCheck.End`).

`reconstructGreenProof` reconstructs all `SimplifiedFrom`/`Simplify*` fields when `t.SimplifiedFromSHA != ""` so crash recovery during `merging` works seamlessly.

---

## 4. Acceptance Criteria & Verification Plan

1. **Unit & Race Tests:** `cd v3 && go vet ./... && go test -race -count=1 ./...` — all 20 packages green, including:
   - Live `book.db` replay test (`dfc status --book ~/.local/state/df-live/book.db --json`) with zero errors.
   - Stage 3 Panel tests:
     - Default `--panel 2` runs 2 distinct non-author families concurrently; both `book.Run` records and 1 aggregated `SpecReview` committed.
     - `--panel 1` allowed on `quick`, rejected with `SPEC_REVIEW_PANEL_INVALID` on `feature` / `hardened` / `research`.
     - Graceful degradation when only 1 non-author family has quota (`PanelDegraded: true`, `PanelSize: 1`).
     - Unique P0/P1 findings from seat 2 preserved; conservative status merge prevents seat 1 from silencing seat 2's open finding; `FoundBy` and `RunIDs` populated.
     - Crash/timeout of seat 2 fails closed without committing a partial `pass`.
   - Engine `Simplify` tests:
     - Default ON for `feature`/`hardened`, OFF for `quick` (opt-in via `--simplify` / plan field).
     - Durable one-shot lock (`SimplificationAttempted: true` persisted before Step 1; simulated crash/resume never re-enters Step 1).
     - Zero-finding path (`Simplification: "skipped"`, merges original `approvedSHA`, 0 apply/L1/hunk calls).
     - Successful simplify path (edits inside closing snapshot, full L1, fresh cross-family RO hunk check `APPROVE`, `release.Green(s, p) == true`, `Simplification: "done"`).
     - Fail-closed rollback tests: (a) L1 fails after apply, (b) apply edits outside closing snapshot / `AllowedPaths`, (c) RO hunk check rejects — in every case worktree is cleanly reset to `approvedSHA`, `Simplification: "skipped"`, `SimplificationAttempted: true`, and original `approvedSHA` passes `release.Green` and merges!
     - Combined `Simplify + Auto-Rebase` test (`release.Green` + `reconstructGreenProof`).
2. **Hygiene:** `dfc hygiene-check` -> `0 hits`, clean author identity, zero secrets/PII/retired models.
3. **Live Proof (`D-118`, after BSU Cabinet v0.3 finishes):**
   - Deploy rebuilt `~/.local/bin/dfc` only when live `df-daemon` has zero active tasks.
   - Run live `dfc spec-review` proving 2 simultaneous non-author families in `bwrap-ro` (e.g. `codex/gpt-6.3-astra` + `pi/deepseek-v4.1-flash`).
   - Prove live 1-shot `Simplify` execution (both clean simplification and fail-closed rollback verified by live/integration run).
