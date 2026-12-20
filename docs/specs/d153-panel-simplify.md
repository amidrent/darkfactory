# D-153 Specification: Parallel 2-Family Stage 3 Spec-Review Panel & Built-In 1-Shot Engine Simplify Stage

**Status:** Stage 3 Signed-Off (R3 — DeepSeek Flash PASS; final 2 Astra R3 edge cases folded in; Owner Decision `D-153`, closing `D-140`)
**Target Repository:** `darkfactory` (`v3/`)
**Base Commit:** `ca36c94c`

---

## 1. Objectives, Scope & Precedence over Generic Catalog Skill

Owner decision `D-153` mandates two tightly scoped upgrades in the `dfc` controller (`v3/internal/{book,specreview,runtime,release,engine}/` and `v3/cmd/df3/`):

1. **Parallel 2-Family Stage 3 Panel (`dfc spec-review`):**
   - Run **2 independent reviewer families concurrently** by default (`seatA.Family != seatB.Family`, neither in `AuthorFamilies`, respecting `D-137` `security_audit` OpenAI exclusion) in isolated read-only `bwrap-ro` sandboxes.
   - Normalize `deepseek` in `specreview/session.go` (`NormalizeFamily`, transcript attribution, Git trailers, `--author-family`) so DeepSeek-authored specs cannot be reviewed by DeepSeek.
   - Allow `--panel 1` **only** for `profile == "quick"`; default is `--panel 2` for all profiles (`feature`, `hardened`, `research`, and default `quick`).
   - Support explicit **graceful degradation** when live quota leaves only 1 eligible non-author family (`PanelDegraded: true`, `PanelSize: 1`), while preserving 100% backward-compatible replay of all historical single-reviewer `SpecReview` events in live `book.db`.
   - Aggregate panel outputs into one round `book.SpecReview` with strict per-reviewer provenance (`Members`, `SpecFinding.FoundBy`, `SpecFinding.RunIDs`), collision-free new finding IDs, collision-free immutable report paths, and `pass` only when both reviewers report zero open P0/P1 findings.

2. **Built-In 1-Shot `Simplify` Stage (`v3/internal/engine/`, closing `D-140`):**
   - Implements the bounded 2-step behavior-preserving `Simplify` model from `agent-catalog/library/ops/review/SKILL.md` with three explicit **Owner-Approved `D-153` Engine Specializations**:
     1. **Authorized workflow default:** `dfc enqueue` defaults `Simplify = true` for non-FastTrack `feature` and `hardened` tickets (opt-in `--simplify` or `"simplify": true` for `quick`, `research`, and `FastTrack`).
     2. **Automatic fail-closed rollback:** Instead of leaving a failed post-apply L1/hunk-check as a manual halt, the engine automatically reverts the worktree (under active lease fencing) back to the already-proven `approvedSHA`, persists `Simplification = "skipped"` with `SimplifyReason` (keeping `SimplificationAttempted = true`), and merges `approvedSHA` so `Simplify` NEVER breaks or blocks a green ticket.
     3. **Durable hunk evidence:** Every applied simplification records `SimplifyDiffSHA256` (SHA-256 of `git diff approvedSHA..applySHA`) and `SimplifyHunkSummary` (before/after file & hunk header summary) in the Book alongside the `simplify_finder`, `simplify_apply`, `SimplifyL1`, and `simplify_check` receipts.
   - **Respects `D-144` on `hardened`:** `D-144` excludes `pi/deepseek-*` on `ProfileHardened` (and `cli.go` restricts `pi` on hardened without `ExternalSandbox`). Therefore `Simplify` uses `pi/deepseek-v4.1-flash` as primary on `feature`/`quick`/`research`, and respects `D-144` on `hardened` (preferring `agy/gemini-helium` -> `codex/gpt-6.3-astra` -> `agy/gemini-4-neon`, while honoring `D-137` `SecurityAudit` OpenAI exclusion).

---

## 2. Part 1 — Parallel 2-Family Stage 3 Spec-Review Panel

### 2.1 Book Schema, Provenance Invariants & Replay Compatibility (`v3/internal/book/`)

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

**Cloning & Strict Validation (`book.go`, `spec_review.go`):**
- `cloneSpecReview` deep-clones `Members` and every `Findings[i].FoundBy` and `Findings[i].RunIDs`.
- `validReviewChain(s, sr, replay)`:
  - `PanelSize` must be in `[0, 2]`.
  - If `PanelDegraded`, `PanelSize` MUST be `1`.
  - **Legacy vs Panel distinction:**
    - If `PanelSize == 0`: `PanelDegraded` must be `false` and `len(Members) == 0` (legacy pre-D-153 records replay unchanged).
    - If `PanelSize > 0`: `len(Members)` MUST equal `PanelSize` (never nil/empty!).
      - `Members[0]` MUST match legacy top-level `sr.RunID`, `sr.Provider`, `sr.Family`, `sr.Model`.
      - Each member must have `Clean(RunID)`, `Clean(Provider)`, `Clean(Family)`, `Clean(Model)`, `validSpecReviewStatus(Status)`, `OpenFindings >= 0`, and if `Summary != ""`, `Clean(Summary)`.
      - Member `RunID` values must be pairwise distinct and each MUST exist in `s.Runs` with `Role == "spec_review"`, `Status == "ok"`, matching `Provider`/`Family`/`Model`, matching `ManifestSHA256` (when set), and matching `strings.EqualFold(Verdict, member.Status)`.
      - Member `Family` values must be pairwise distinct and disjoint from `sr.AuthorFamilies`.
      - If `sr.Status == "pass"`, every member MUST have `Status == "pass"` and `OpenFindings == 0`.
  - For every `f` in `sr.Findings`:
    - Every entry in `f.FoundBy` and `f.RunIDs` must satisfy `Clean(...)`, with no duplicates.
    - When `PanelSize > 0`: `len(f.RunIDs) >= 1`, `len(f.FoundBy) == len(f.RunIDs)`, and every `rid` in `f.RunIDs` must match a member `m` in `sr.Members` whose `m.Family + "/" + m.Model` matches the corresponding `f.FoundBy[i]`.

### 2.2 Author Provenance Normalization (`v3/internal/specreview/session.go`)

- Extend `NormalizeFamily` to recognize `deepseek` family strings (`deepseek`, `deepseek-*`, `opencode-go/deepseek*`, `pi/deepseek*`).
- Ensure `--author-family deepseek`, transcript model attribution, and Git trailer parsing all attribute `deepseek` into `AuthorFamilies` so `SelectPanelSeats` excludes `deepseek` whenever DeepSeek authored or co-authored the spec/plan.

### 2.3 Panel Size Policy & CLI (`v3/cmd/df3/spec_review.go`, `v3/internal/specreview/`)

- CLI flag: `--panel int` (default `0`, meaning auto-resolve to `2`).
- `Request.PanelSize int`:
  - `0` -> effective requested size `2`.
  - `2` -> allowed for all profiles.
  - `1` -> allowed **only** when `pkt.Profile == book.ProfileQuick`; rejected fail-closed with fault `SPEC_REVIEW_PANEL_INVALID` for `feature`, `hardened`, `research`.
  - Any value `< 0` or `> 2` -> fault `SPEC_REVIEW_PANEL_INVALID`.

### 2.4 Seat Selection & Graceful Degradation (`SelectPanelSeats`)

`SelectPanelSeats(seats, roleProviders, quota, authorFamilies, securityAudit, requestedSize)`:
1. Selects primary `seatA` via `SelectSeat(seats, roleProviders, quota, authorFamilies, securityAudit)`. If none available -> `QUOTA_EMPTY` (fail-closed).
2. If `requestedSize == 1` -> returns `[seatA], degraded=false`.
3. If `requestedSize == 2`:
   - Excludes `append(slices.Clone(authorFamilies), seatA.Family)`.
   - Selects `seatB` via `SelectSeat(...)` with those exclusions.
   - If `seatB` is found -> returns `[seatA, seatB], degraded=false` (`seatA.Family != seatB.Family`).
   - If `seatB` fails with `QUOTA_EMPTY` -> returns `[seatA], degraded=true` (`PanelSize = 1, PanelDegraded = true`).
4. `SelectSeat` preference order:
   - `openai/gpt-6.3-astra` (rank 0) -> `deepseek/deepseek-v4.1-flash` (rank 1) -> `google/gemini-helium` / other non-anthropic (rank 2) -> `anthropic` (rank 3).
   - Preserves `roleProviders["spec_review"]` filtering, `roleProviders["arbiter"]` fallback, and `D-137` OpenAI exclusion when `securityAudit == true`.

### 2.5 Concurrent Execution, Collision-Free Artifacts & Fail-Closed Error Handling

- Each panel seat gets a unique `runID`: `sr-<case>-r<round>-s<idx>-<rand12>` and unique Herdr tab title, running concurrently via `sync.WaitGroup` under a shared cancelable context `panelCtx`.
- If any seat returns an execution/parse/validation error, `cancelPanel()` cancels the sibling and `Run` fails closed without committing a partial `SpecReview`.
- After all seats complete, defense-in-depth re-reads `pkt` and rejects with `REPO_MUTATED` if `ManifestSHA256` changed.
- **Collision-free immutable artifact publication (`specreview/manifest.go`):**
  - Each invocation writes its complete bundle into an invocation-unique subdirectory `<caseID>/r<N>/<primaryRunID>/` (`0700`, created with `O_CREATE|O_EXCL` files `0600`) containing `report.json`, `spec.snapshot`, `plan.snapshot`, and optional `tickets.snapshot`.
  - Because `path.Base(reportRelPath)` remains `"report.json"` and all sibling snapshots live in that same invocation directory, two concurrent same-round controllers NEVER touch or overwrite each other's `report.json` or snapshots, AND `ResolveReviewBundle` resolves both legacy `<caseID>/r<N>/report.json` and new `<caseID>/r<N>/<primaryRunID>/report.json` paths under the exact same symlink/confinement and SHA-256 checks (add positive panel -> `ResolveReviewBundle` -> `Enqueue` integration test plus unchanged legacy tests).
  - `reportDoc` includes all seats (`panel_size`, `panel_degraded`, `members`, per-finding `found_by`/`run_ids`).

### 2.6 Collision-Safe Conservative Aggregation (`AggregatePanelOutputs`)

1. Validate each seat's `ReviewOutput` independently with `ValidateFindings(state, project, caseID, plan.Prev, out, at)`.
2. Build `priorOpenIDs` = set of finding IDs with `open` / `still_open` status in `plan.Prev`.
3. Merge findings deterministically:
   - **Prior open findings (`priorOpenIDs`):** matched by exact canonical `pf.ID` across seats so closed-loop tracking remains intact:
     - `FoundBy` and `RunIDs` list all seats in deterministic seat order.
     - Status merges conservatively (fail-closed): if ANY seat reports `open` or `still_open`, merged status is `still_open`; else `fixed` if any seat reports `fixed`, else `dismissed`.
     - `ResolutionMarker`: `"User decision needed"` wins if either seat marked it; otherwise prior/first non-empty marker.
     - `EvidenceRef`: when closing a `User decision needed` finding where both seats cite a verified `DecisionID`, keep the verified `D<n>` token first (so `extractDecisionRef` works in future rounds), followed by tagged notes `[<family>/<model>] ...`, truncated safely to `<= 4096` runes while preserving `book.Clean`.
   - **New findings (`!priorOpenIDs[f.ID]`):**
     - Independent reviewers do NOT share a namespace for new findings (both might invent `"F1"` for two unrelated defects!).
     - If a new finding `ID` appears in only one seat -> keep its exact `ID` with `FoundBy: [seatLabel]`, `RunIDs: [runID]`.
     - If BOTH seats independently invent the **same** new finding `ID` -> **do NOT collapse them!** Disambiguate deterministically into `<ID>-s1` (from seat 0, `FoundBy: [seat0]`, `RunIDs: [run0]`) and `<ID>-s2` (from seat 1, `FoundBy: [seat1]`, `RunIDs: [run1]`), ensuring `<ID>-s1`/`<ID>-s2` do not collide with any existing ID (append `-p<idx>` if needed). Both blockers, their categories, markers, and evidence are preserved verbatim for the next round!
4. Overall status:
   - `"pass"` **iff** `openCount == 0` AND every member's `Status == "pass"`.
   - `"block"` if `openCount > 0` AND any member's `Status == "block"`.
   - `"revise"` otherwise.
5. Atomic commit (`cfg.Book.Change`):
   - Re-validates round chain and each seat's findings at `x.At`.
   - Persists one `book.Run` (`Role: "spec_review"`) per executed seat, then one `book.SpecReview` (`RunID/Provider/Family/Model` from seat 0, plus `PanelSize`, `PanelDegraded`, `Members`).
   - `Result` includes `SelectedSeats`, `PanelSize`, `PanelDegraded`, `Runs` (both in DryRun and live Run, with `SelectedSeat` = `SelectedSeats[0]` for backward compatibility).

---

## 3. Part 2 — Built-In 1-Shot `Simplify` Stage (`D-140` / `D-153`)

### 3.1 Book Schema, Eligibility Matrix & Enqueue Idempotency

Added to `book.Task` (all `json:",omitempty"`):
```go
    Simplify                bool   `json:",omitempty"` // whether 1-shot Simplify is enabled
    Simplification          string `json:",omitempty"` // "" | "pending" | "done" | "skipped"
    SimplificationAttempted bool   `json:",omitempty"` // durable one-shot lock persisted before Step 1
    SimplifyApplyStarted    bool   `json:",omitempty"` // persisted ONLY after pre-apply drift check, immediately before Step 2 apply
    SimplifyReason          string `json:",omitempty"` // concise outcome/rollback reason
    SimplifiedFromSHA       string `json:",omitempty"` // persisted alongside SimplifyApplyStarted; original approved SHA
    SimplifyDiffSHA256      string `json:",omitempty"` // SHA-256 of approvedSHA..applySHA hunk diff
    SimplifyHunkSummary     string `json:",omitempty"` // durable before/after file & hunk header summary
    SimplifyFinderRunID     string `json:",omitempty"`
    SimplifyApplyRunID      string `json:",omitempty"`
    SimplifyCheckRunID      string `json:",omitempty"`
```

Added to `book.Proof` (all `json:",omitempty"`):
```go
    SimplifiedFrom     string `json:",omitempty"` // L2-approved SHA when Simplify produced a new commit
    SimplifyFinder     string `json:",omitempty"` // simplify_finder Run ID
    SimplifyApply      string `json:",omitempty"` // simplify_apply Run ID
    SimplifyL1         string `json:",omitempty"` // comma-separated L1 check Run IDs on simplified SHA
    SimplifyCheck      string `json:",omitempty"` // fresh RO simplify_check Run ID
    SimplifyDiffSHA256 string `json:",omitempty"` // SHA-256 of approvedSHA..simplifiedTargetSHA diff
```

**Eligibility Matrix by Review Row (`book.ResolveReviewPolicy`):**
- `teamlead` role: NEVER simplified (`Simplify = false`).
- `ReviewRowHardened` / `ReviewRowSingleOrFinal` / `ReviewRowIntermediateDual` (dual 5A+5B approved): default `Simplify = true` for `feature` and `hardened`; default `false` for `quick` and `research` (opt-in via `--simplify` or `"simplify": true`).
- `ReviewRowIntermediateCodeOnly` (5B-only intermediate worker): default `Simplify = true` on `feature` (runs after 5B `APPROVE`); `false` on `quick` unless opted in.
- `ReviewRowFastTrack`: default `Simplify = false` even on `feature` (opt-in only via `--simplify`); if opted in, Step 2 MUST re-enforce `runtime.CheckFastTrack(tree, scopeBase, applySHA, t.UrgentIncident)` so Simplify can never violate the 20-line / 1-file FastTrack boundary!
- `ReviewRowPreCutover` (`L2Skipped == true` or legacy tasks constructed without `Simplify: true`): `Simplify` is skipped when `p.L2Skipped == true` or `!t.Simplify`.

**Enqueue Idempotency (`v3/internal/engine/enqueue.go`, `v3/cmd/df3/enqueue.go`):**
- `dfc enqueue` adds `--simplify` bool flag; `EnqueuePlan` and `EnqueueTicket` add optional `Simplify *bool`.
- Precedence: `ticket.Simplify` -> `plan.Simplify` -> `req.Simplify` (if true) -> default (`!fastTrack && book.DefaultSimplify(profile)`).
- Backward-compatible idempotency digest:
  - Keep existing `EnqueueDigest(...)` identical when `req.Simplify == false` (so all existing historical receipts match without breaking!).
  - When `req.Simplify == true`, bind `Simplify: true` into the canonical digest (via `EnqueueDigestWithOptions` or adding `omitempty` `"simplify": true` to `enqueueIdempotencyKey`) AND record `Simplify bool` in `enqueueReceipt` and `EnqueueTaskSummary`. Re-enqueueing the same `plan_id` with a different `--simplify` flag fails closed with `ENQUEUE_CONFLICT`!

### 3.2 Complete Runtime Plumbing & Capability Matrix (`v3/internal/runtime/`)

Update ALL runtime gates in `D153-01` (`policy.go`, `provider.go`, `cli.go`, `submit.go`, `run.go`, `sandbox.go`, `persist.go`):
1. **`Job.CompareBaseSHA string` (`runtime/run.go`, `runtime/submit.go`, `runtime/core.go`):**
   - For `simplify_check`, engine sets `Job.CompareBaseSHA = approvedSHA` (while keeping `Job.Main = a.main` intact).
   - `dfc context` returns `CompareBaseSHA` and `launchEnv` exposes `DF_COMPARE_BASE_SHA` when non-empty, so interactive `simplify_check` inspects `git diff <CompareBaseSHA> <SHA>` (exact simplification hunks only!).
2. **Role Classification & Isolation (`sandbox.go`, `persist.go`, `cli.go`, `run.go`, `policy.go`):**
   - Helper `IsWritableRole(role string) bool`: `role == "worker" || role == "simplify_apply"`.
   - Helper `IsReviewRole(role string) bool`: `role == "critic" || role == "spec_critic" || role == "arbiter" || role == "simplify_finder" || role == "simplify_check"`.
   - `sandbox.go`:
     - `j.ReadOnly` MUST equal `!IsWritableRole(j.Role)` (allows `simplify_apply` with `ReadOnly: false` and enforces `ReadOnly: true` for `simplify_finder` / `simplify_check`).
     - `Patch` allowed for `IsWritableRole(j.Role)`.
     - Context sanitization (`sanitizeContext` / stripping worker `Feedback`, `Pool`, etc.) applies to all `IsReviewRole(j.Role)` (except `simplify_finder` / `simplify_check` receive their role-specific read-only fields: `Scope` closing files, `CompareBaseSHA`).
   - `run.go`: Batch role allowlist regex extended to `^(teamlead|worker|check|critic|spec_critic|arbiter|simplify_finder|simplify_apply|simplify_check)$`.
   - `persist.go` & `cli.go`:
     - `simplify_apply` uses the writable execution route (same `bwrap-rw` / pi-persistent path as `worker`, NEVER downgraded to read-only).
     - `simplify_finder` and `simplify_check` use the read-only reviewer route (same `bwrap-ro` path as `critic` / `spec_critic`, supporting `dfc verdict` via receipt socket; on `hardened`, `D-144` routes away from `pi/deepseek-*` to `agy/gemini-helium` / `codex/gpt-6.3-astra` / `agy/gemini-4-neon`, never weakening isolation).
     - If a selected seat's sandbox wrapper is unavailable for the profile, `Simplify` fails closed on that seat and falls back to the next eligible seat or skips `Simplify` cleanly without weakening isolation.
3. **Receipt Validation (`runtime/submit.go`):**
   - `dfc submit`: accepts `IsWritableRole(j.Role)` (`worker` and `simplify_apply`). For `simplify_apply` ONLY (preserving ordinary `worker` non-empty/changed-SHA restrictions), **unchanged SHA (`sha == j.SHA`) IS explicitly allowed end-to-end** in both direct and confined (bundle/mailbox) submission paths (no git bundle required when `sha == j.SHA`; mailbox records `NoChanges: true` / empty bundle verified against `j.SHA`), signifying "all candidate findings dropped after taste/scope filter; no edits applied".
   - `dfc verdict`: accepts `IsReviewRole(j.Role)`.
     - For `simplify_finder`: `APPROVE` (no findings) or `REQUEST_CHANGES` with clean non-empty `--finding` (does NOT require a `P0 `/`P1 ` prefix; accepts numbered behavior-preserving simplification findings!).
     - For `simplify_check`: `APPROVE` (behavior identical) or `REQUEST_CHANGES` with clean non-empty `--finding` (regression/behavior mismatch).
4. **Prompt Contracts (`provider.go`, `cli.go`):**
   - `simplify_finder`: 5 axes (`Reuse`, `Simplification`, `Efficiency`, `Altitude`, `Prompts/Docs`), inspect `git diff <ScopeBase> <SHA>` restricted to closing snapshot files, return `dfc verdict --run <id> --verdict APPROVE` (if 0 findings) or `dfc verdict --run <id> --verdict REQUEST_CHANGES --finding '<numbered findings>'`.
   - `simplify_apply`: apply only strictly behavior-preserving non-taste simplifications from `Feedback` strictly within `Scope` (closing files), run tests, commit (or leave HEAD at `DF_BASE_SHA` if nothing worth changing), and call `dfc submit --run <id> --sha "$(git rev-parse HEAD)" --evidence '<concise summary of edits and checks>'`.
   - `simplify_check`: inspect ONLY `git diff <CompareBaseSHA> <SHA>` + supplied L1 checks, verify strict behavioral equivalence and caller safety, call `dfc verdict --run <id> --verdict APPROVE` or `dfc verdict --run <id> --verdict REQUEST_CHANGES --finding '<concrete behavioral difference>'`.

### 3.3 Engine Execution, Crash Recovery & Rollback Safety (`v3/internal/engine/simplify.go`, `engine.go`, `reconcile.go`, `quota.go`)

Executed inside `attempt.execute(s)` **after** `release.Green(s, p)` confirms `approvedSHA := p.SHA` (and `!p.L2Skipped`), and **before** `a.integrateAccepted(freshState, p, effectiveScope)`:

1. **Eligibility & Durable One-Shot Lock:**
   - Guard: `if !a.t.Simplify || p.L2Skipped || a.t.SimplificationAttempted || (a.t.Simplification != "" && a.t.Simplification != "pending") { return s, p, nil }`.
   - Persist immediately to `book.db` **before Step 1** (under lease):
     `a.t.Simplification = "pending"`, `a.t.SimplificationAttempted = true`, `a.t.SimplifyApplyStarted = false`, `a.t.SimplifiedFromSHA = ""`.
   - **Closing snapshot (`closingFiles`):**
     - `scopeBase := cmp.Or(a.t.BaseAfterDeps, a.main)` (excludes inherited dependency commits from upstream `Deps`!).
     - Run `git diff --name-only <scopeBase> <approvedSHA>` to get changed repo-relative file paths, and keep those matched by `effectiveScope` using the exact same directory-prefix / file-match semantics as `runtime.WithinScope` (handling trailing `/` directory entries!).
     - If `len(closingFiles) == 0` -> persist `Simplification = "skipped"`, `SimplifyReason = "empty_closing_snapshot"`, reload `s`, return `(s, p, nil)`.

2. **Step 1 — RO Finder (`simplify_finder`):**
   - Routing (`routeSimplifySeat` in `engine/quota.go`):
     - Applies **BOTH** `filterTaskSeats` (enforcing `D-144` hardened exclusions) **AND** `d88ExcludedFamilies(t, diff, except)` / `IsSecurityAudit(t, diff)` (enforcing `D-137` OpenAI exclusion on security-audit tasks/diffs, using full diff `a.reviewDiff`!) across all three Simplify roles (`simplify_finder`, `simplify_apply`, `simplify_check`) and all fallback pools!
     - Preference order: `pi/deepseek-v4.1-flash` -> `agy/gemini-helium` -> `pi/gemini-helium` -> `codex/gpt-6.3-astra` -> any other eligible seat across `critic`/`spec_critic`/`worker` pools with quota `>= 5%`.
   - Run `simplify_finder` (`ReadOnly: true`, `scopeOverride: closingFiles`).
   - On quota empty / error / non-ok status: persist `Simplification = "skipped"`, `SimplifyReason = "finder_unavailable:..."`, reload `s`, return `(s, p, nil)`.
   - On `Verdict == "APPROVE"` (or empty findings): persist `Simplification = "skipped"`, `SimplifyReason = "no_findings"`, `SimplifyFinderRunID = finderRun.ID`, reload `s`, return `(s, p, nil)`.

3. **Pre-Apply Foreign Drift & Lease Fencing Check (P0 Safety):**
   - BEFORE launching `simplify_apply`, verify active lease fence AND `runtime.Clean(a.t.Worktree, approvedSHA)`.
   - If the worktree is dirty or HEAD drifted BEFORE `simplify_apply` even ran: **DO NOT run `git clean -fd` or `git reset --hard`** (preserve foreign/untracked files untouched!). Persist `Simplification = "skipped"`, `SimplifyReason = "pre_apply_drift"`, `SimplifyApplyStarted = false`, `SimplifyFinderRunID = finderRun.ID`, return a non-integrating `SIMPLIFY_PRE_APPLY_DRIFT` error, and **never reach `integrateAccepted`**.
   - **Common pre-integration clean & fence guard (applies before EVERY integrating skip return: `empty_closing_snapshot`, `finder_unavailable`, `no_findings`, `no_edits_applied`):** verify active lease fence AND `runtime.Clean(a.t.Worktree, approvedSHA)`; if foreign drift exists, DO NOT run `git clean -fd` or `git reset --hard`, persist `Simplification = "skipped"`, `SimplifyReason = "pre_apply_drift"`, return `SIMPLIFY_PRE_APPLY_DRIFT`, and never reach `integrateAccepted`.
   - Once pre-apply cleanliness and lease fence pass, persist `a.t.SimplifiedFromSHA = approvedSHA` and `a.t.SimplifyFinderRunID = finderRun.ID`; `a.t.SimplifyApplyStarted = true` is persisted atomically inside the `simplify_apply` run's `"start"` Book transaction (bound to the actual `book.Run{Role: "simplify_apply"}` record, never before process launch!).

4. **Step 2 — Scoped Apply + Full L1 + Hygiene + RO Hunk Check + Fenced Rollback:**
   - Helper `rollbackAfterApply(reason string) (book.State, book.Proof, error)` (only invoked AFTER `simplify_apply` was launched under active lease):
     - Re-verify lease fence (`a.fence()`). If lease was lost -> DO NOT touch the worktree and DO NOT integrate; return lease error so Reconcile handles it safely!
     - Reset worktree back to `approvedSHA` (`git checkout --force <branch>`, `git reset --hard <approvedSHA>`, `git clean -fd`).
     - Verify `runtime.Clean(a.t.Worktree, approvedSHA)`! If restoration cannot be verified -> **fail closed** (return `SIMPLIFY_ROLLBACK_FAILED` error; prohibit integration!).
     - Persist `a.t.SHA = approvedSHA`, `a.t.Simplification = "skipped"`, `a.t.SimplifyReason = fault.Summary("rollback: "+reason, 300)`, `a.t.SimplifiedFromSHA = ""`, `a.t.SimplifyDiffSHA256 = ""`, `a.t.SimplifyHunkSummary = ""`, `a.t.SimplifyFinderRunID = finderRun.ID`.
     - Reload fresh `s, err = a.B.View(0)` and return `(s, origProof, nil)`!
   - **Apply (`simplify_apply`, `ReadOnly: false`):**
     - Route via `routeSimplifySeat("simplify_apply", ...)` preferring `pi/deepseek-v4.1-flash` (respecting `D-144` on `hardened` and `D-137` `SecurityAudit`), fallback to task's worker pool.
     - Pass `scopeOverride: closingFiles`, `feedbackOverride: finderFindings`.
     - On error / `Verdict != "DONE"` -> `rollbackAfterApply("apply_failed")`.
     - If `applyRun.SHA == approvedSHA` and `runtime.Clean(a.t.Worktree, approvedSHA)` -> persist `Simplification = "skipped"`, `SimplifyReason = "no_edits_applied"`, `SimplifiedFromSHA = ""`, `SimplifyFinderRunID = finderRun.ID`, `SimplifyApplyRunID = applyRun.ID`, reload `s`, return `(s, origProof, nil)`.
     - Verify on `applyRun.SHA`:
       - `runtime.Clean(a.t.Worktree, applyRun.SHA)`
       - `merge-base --is-ancestor approvedSHA applyRun.SHA`
       - `runtime.WithinScope(a.t.Worktree, approvedSHA, applyRun.SHA, closingFiles)` AND `runtime.WithinScope(a.t.Worktree, scopeBase, applyRun.SHA, effectiveScope)` (using `scopeBase = BaseAfterDeps` so dependency commits never cause false rejections!)
       - If `a.t.FastTrack`: `runtime.CheckFastTrack(a.t.Worktree, scopeBase, applyRun.SHA, a.t.UrgentIncident)`
       - `runtime.Inspect(a.t.Worktree, a.main, applyRun.SHA)` (hygiene)
       - If `spec.StrictSecurityGate && spec.Name == book.ProfileHardened`: `!runtime.SensitiveDiff(newFullDiff)`.
       - Compute `hunkDiff := git diff --no-ext-diff --no-textconv approvedSHA applyRun.SHA`, `diffSHA256 := sha256Hex(hunkDiff)`, `hunkSummary := summarizeHunks(hunkDiff)`.
       - Any violation -> `rollbackAfterApply(...)`.
   - **Full L1 on `applyRun.SHA`:**
     - Persist `a.t.SHA = applyRun.SHA` (keeping `a.t.SimplifiedFromSHA = approvedSHA`, `a.t.Simplification = "pending"`, `a.t.SimplificationAttempted = true` for cold crash recovery!), run all `a.checks()`.
     - Any check error or `!verify.Passed(f)` -> `rollbackAfterApply("l1_failed: " + file.Path)`.
   - **Fresh RO Hunk Check (`simplify_check`, `ReadOnly: true`):**
     - Pass `compareBaseSHA: approvedSHA`, `diff: hunkDiff`, `hardExcept: []string{applyRun.Family}` (strictly independent family!).
     - If quota empty, error, or `Verdict != "APPROVE"` -> `rollbackAfterApply("hunk_check_rejected")`.
   - **Commit Simplified Proof & Reload Fresh `book.State`:**
     - Persist `a.t`: `SHA = applyRun.SHA`, `Simplification = "done"`, `SimplifyReason = "verified"`, `SimplifiedFromSHA = approvedSHA`, `SimplifyDiffSHA256 = diffSHA256`, `SimplifyHunkSummary = hunkSummary`, `SimplifyFinderRunID = finderRun.ID`, `SimplifyApplyRunID = applyRun.ID`, `SimplifyCheckRunID = hunkRun.ID`.
     - Update `p`: `SHA = applyRun.SHA`, `Hygiene = applyRun.SHA`, `SimplifiedFrom = approvedSHA`, `SimplifyFinder = finderRun.ID`, `SimplifyApply = applyRun.ID`, `SimplifyL1 = strings.Join(simplifyChecks, ",")`, `SimplifyCheck = hunkRun.ID`, `SimplifyDiffSHA256 = diffSHA256`.
     - **Reload fresh `s, err = a.B.View(0)`** and validate `release.Green(s, p)`! If false -> `rollbackAfterApply("proof_invalid")`.
     - Return `(s, p, nil)` so `integrateAccepted(s, p, effectiveScope)` ALWAYS receives the refreshed `book.State`!

### 3.4 Cold Crash Recovery (`v3/internal/engine/reconcile.go` & `reconstructGreenProof`)

1. **Crash BEFORE `simplify_apply` run actually started (`t.Simplification == "pending" && t.SimplificationAttempted && (!t.SimplifyApplyStarted || no book.Run{Role:"simplify_apply", AttemptID} exists)`):**
   - Writable `simplify_apply` was NEVER launched; recovery MUST NOT run `git reset --hard` or `git clean -fd` (preserving any foreign files untouched!).
   - After lease expiry in `Reconcile` (or on resume entry), atomically mark `t.Simplification = "skipped"`, `t.SimplifyReason = "crash_before_apply"`, `t.SimplifyApplyStarted = false`, `t.SimplifiedFromSHA = ""`, `t.Status = "queued"`. On next tick, if the tree is clean at `approvedSHA`, `reconstructGreenProof` merges cleanly; if foreign dirt exists, `prepare()` fails closed without deleting it.
2. **Crash AFTER `simplify_apply` run started (`t.Simplification == "pending" && t.SimplificationAttempted && t.SimplifyApplyStarted && t.SimplifiedFromSHA != "" && matching simplify_apply Run exists`):**
   - In `Reconcile` (after lease expiry when no live writer holds the task) AND at resume entry in `attempt.execute`:
     - Verify no live lease holds the worktree.
     - Reset worktree back to `t.SimplifiedFromSHA` (`approvedSHA`) and confirm `runtime.Clean(t.Worktree, t.SimplifiedFromSHA)` (if restoration fails, fail closed without clearing `t.Status` to `queued`!).
     - Atomically update Book: `t.SHA = t.SimplifiedFromSHA`, `t.Simplification = "skipped"`, `t.SimplifyReason = "rollback: crash_recovery"`, `t.SimplifyApplyStarted = false`, `t.SimplifiedFromSHA = ""`, `t.Status = "queued"` (never raising a spurious `red_stop`!).
     - On next tick, `reconstructGreenProof` immediately finds the original green `worker -> L1 -> L2` receipts on `approvedSHA` and merges cleanly without re-running worker or Simplify!
3. **Crash during `merging` AFTER Simplify succeeded (`t.Simplification == "done" && t.SimplifiedFromSHA != ""`):**
   - `reconstructGreenProof` uses `origReviewed := cmp.Or(t.SimplifiedFromSHA, t.ReviewedSHA, t.SHA)` to locate `latestCompletedWorkerForSHA(s, t, origReviewed)` and includes runs matching `r.SHA == origReviewed || r.SHA == simplifyTarget || r.SHA == t.SHA`, reconstructing `SimplifiedFrom`, `SimplifyFinder`, `SimplifyApply`, `SimplifyL1`, `SimplifyCheck`, `SimplifyDiffSHA256` (and `RebaseL1` if also rebased!).

### 3.5 Strict All-or-None `release.Green` Verification (`v3/internal/release/release.go`)

- **All-or-none Simplify fields:** Either ALL of `{SimplifiedFrom, SimplifyFinder, SimplifyApply, SimplifyL1, SimplifyCheck, SimplifyDiffSHA256}` are empty, OR ALL 6 are populated and valid (any partial set fails closed!).
- When populated:
  - `p.L2Skipped` must be `false`; `t.Simplification == "done"`; `t.SimplificationAttempted == true`; `t.SimplifiedFromSHA == p.SimplifiedFrom`; `SHA.MatchString(p.SimplifiedFrom)`.
  - Exact durable task-to-proof binding: `p.SimplifyDiffSHA256 == t.SimplifyDiffSHA256` AND `diffSHA256.MatchString(p.SimplifyDiffSHA256)` AND `p.SimplifyFinder == t.SimplifyFinderRunID` AND `p.SimplifyApply == t.SimplifyApplyRunID` AND `p.SimplifyCheck == t.SimplifyCheckRunID`.
  - `simplifyTarget := cmp.Or(p.ReviewedSHA, p.SHA)` and `simplifyTarget != p.SimplifiedFrom`.
  - Original `worker -> L1 -> L2/L2Spec/Arbiter` bind to `p.SimplifiedFrom` (with exact `AttemptID` and `ManifestSHA256`).
  - `SimplifyFinder`: `Role == "simplify_finder"`, `SHA == p.SimplifiedFrom`, `Verdict == "REQUEST_CHANGES"` (findings-bearing; `APPROVE` finder cannot justify edits!), `Start >= reviewEnd`.
  - `SimplifyApply`: `Role == "simplify_apply"`, `SHA == simplifyTarget`, `Verdict == "DONE"`, `Start >= finder.End`.
  - `SimplifyL1`: ordered full L1 check pass on `simplifyTarget`, `Start >= apply.End`, exact path-set parity with original `L1` (`maps.Equal(paths, simplifyPaths)`).
  - `SimplifyCheck`: `Role == "simplify_check"`, `SHA == simplifyTarget`, `Family != apply.Family`, `Verdict == "APPROVE"`, `Start >= simplifyL1End`.
  - If also auto-rebased (`p.ReviewedSHA != ""`), `RebaseL1` runs on `p.SHA` with `Start >= simplifyCheck.End` and exact path-set parity!

---

## 4. Acceptance Criteria & Verification Plan

1. **Unit & Race Tests (`cd v3 && go vet ./... && go test -race -count=1 ./...`):**
   - Live `book.db` replay test (`dfc status --book ~/.local/state/df-live/book.db --json`) passes with zero errors.
   - **D153-01 tests:** legacy replay vs strict panel provenance (reject `PanelSize:2` with `Members:nil`, reject fake/missing `RunIDs`, reject `Members[0]` mismatch), runtime `submit`/`verdict`/`Batch`/`sandbox`/`persist`/`CompareBaseSHA` tests for all 3 Simplify roles (including unchanged-SHA submit for `simplify_apply`), negative `release.Green` mutation tests (partial fields, `APPROVE` finder with edits, same-family hunk checker, missing L1 path, reordered timestamps) and all 4 valid `Green` combinations.
   - **D153-02 tests:** synchronized test executor fixture (zero `-race` hazards), default `--panel 2` concurrent execution with 2 distinct non-author families, `--panel 1` quick-only vs `SPEC_REVIEW_PANEL_INVALID` on `feature`/`hardened`/`research`, graceful degradation (`PanelDegraded: true, PanelSize: 1`), DeepSeek author provenance (`NormalizeFamily`, transcript, git trailer, mixed-author exclusion), unrelated same-ID new findings disambiguated (`F1-s1`/`F1-s2`) vs shared prior findings conservatively merged, concurrent same-round controller race preserving winner's `ReportSHA256` on disk, crash/timeout of seat 2 fails closed.
   - **D153-03 tests:** default ON for `feature`/`hardened`, OFF for `quick` and `FastTrack` (opt-in via `--simplify` / plan field), enqueue idempotency `ENQUEUE_CONFLICT` when `--simplify` differs while preserving legacy receipts, `D-144` hardened DeepSeek exclusion respected, directory-prefix `effectiveScope` + dependency DAG (`BaseAfterDeps`) scope preservation, zero-finding skip, successful Simplify with `local_merge: true` (fresh state reload!), pre-apply foreign drift stops without deleting untracked files, rollback-failure prohibits integration, Step 2 rollbacks (L1 fail, out-of-snapshot edit, FastTrack >20-line violation, hunk check rejection), cold crash recovery (a) mid-Step-2 and (b) during `merging` after Simplify + `Simplify + Auto-Rebase`.
2. **Hygiene:** `dfc hygiene-check` -> `0 hits`.
3. **Live Proof (`D-118`, only when live `df-daemon` has 0 active tasks):**
   - Live `dfc spec-review` proving 2 simultaneous non-author families in `bwrap-ro`.
   - Live/integration 1-shot `Simplify` proof covering both successful simplification and fail-closed rollback.
