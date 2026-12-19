# Spec: Wave A-2 (`W2A2`) — Stage 3/5 Skills & Cap-3 (`D-142`), `Gemini Helium` (`D-145`), `ops/herdr 0.1.21` Self-Contained Mods & `D-146` Backlog

- **Project:** `darkfactory` (`~/projects/darkfactory`)
- **Profile:** `feature` (5 serialized `D-103`-compliant tickets: `W2A2-01a` → `W2A2-01b` → `W2A2-02` → `W2A2-03a` → `W2A2-03b`, each `<= 4` primary source files, zero unreviewed rebase before Wave B)
- **Owner Decisions:**
  - `D-142`: Inject verified single-catalog SDLC review skills (`spec-review/references/reviewer.md`, `review/references/{behavior.md,tests-and-standards.md}`, `code-quality/SKILL.md`) into `dfc` Stage 3 & Stage 5 prompts using one single verified catalog root across prompts and launch env, mount verified RO catalog release skills in `ops/bin/pi-runner` for BOTH `bwrap-ro` AND `bwrap-rw`, and enforce a **hard programmatic max-3-round cap** (`MaxSpecReviewRounds = 3`) in `dfc spec-review` (delta-only on R2 and R3; zero R4).
  - `D-145`: Adopt `gemini-helium` (`$1.50/$7.50`, ~2.5–3× lighter on `AGY Gemini 7d` than `gemini-4-neon`) as the default fast 4th-gen Google model: append `agy/google/gemini-helium` & `pi/google/gemini-helium` to `dfc` runtime `pool`, keep `agy/gemini-4-neon` strictly in `teamlead` and fallback `arbiter` in `fleet-prod.json`, enroll `agy/gemini-helium` (Lego-toggleable `enabled: true`) for `worker`, `spec_critic`, `critic`, `spec_review`, and include `gemini-helium` in `ops/herdr/pi-gemini-ultra-telemetry.mjs` & `factory-map/main.js`.
  - `herdr-app 0.1.21` One-Bug Mechanical Gate: Eliminate ALL cross-mod `../` imports across `ops/herdr/app/mods/*/` (`df-status/` and `new-menu/` become 100% self-contained), replace `df-status:quote` → `df-status.quote` in `ops/herdr/app/keys.json` and `df-menu/main.js`, and enforce comment-aware parent-specifier + mod-colon + byte-for-byte sync checks fail-closed in `deploy-herdr.mjs` AND `ops/herdr/herdr-df3-panel.test.mjs`.
  - `D-146`: Record the Wave 2 post-Wave-A/B goal to consolidate `darkfactory/ops/bin/pi-runner`, `autoresearcher/scripts/ar-*-runner.py`, and `hc-space --sandbox` into one unified platform `bwrap+Pi` sandbox runner with declarative per-project policy in `docs/STATUS.md`.

---

## SR72 / SR73 Finding Resolution Map

| Finding ID | Resolution in Revised Spec & Plan |
|---|---|
| `W2A2-R1-01` | Split `W2A2-01` into `W2A2-01a` (Stage 3 + Book, 3 primary sources) and `W2A2-01b` (Stage 5 + `core.go` + `pi-runner`, 3 primary sources). Added `book.IsSupersededCappedCase(s, project, cappedCaseID, cappedLatest, candidateCaseID, candidateRound, now)` used identically at launch, commit, and cold `View(0)` replay: once Case B commits Round 1 under an approved reset, Case A is permanently superseded for Case B's continuation (`B R2`/`B R3`) even if reset TTL later expires; tested through `B R1 revise → B R2 pass → OpenExisting + cold View(0)`. |
| `W2A2-R3-01` | Scoped `v3/internal/book/book.go` into `W2A2-01a` (`4` primary sources total, `D-103` compliant): added `validateSpecReviewWrite(s, sr)` (calling `validateSpecReview` + enforcing `sr.Round <= MaxSpecReviewRounds` + banning `ROUND_CAP` finding IDs) and enforced it on ALL live write paths (`RecordSpecReview` AND `Tx.Put` / `Change` commit in `book.go`), while `applyPatch` replay keeps using replay-permissive `validateSpecReview` for legacy `SR34 R17`/`SR46 R4`/`SR68 R4`. Tested direct `Tx.Put` rejection without breaking legacy replay. |
| `W2A2-R3-02` | Reserved `book.RoundCapResetRef = "ROUND_CAP"` exclusively for reset authorization, rejected `ROUND_CAP` finding IDs on all new writes (`ValidateFindings` + `validateSpecReviewWrite`), AND made `HasApprovedRoundCapReset` fail closed (`return false`) if a pre-upgrade replayed `cappedLatest` contains ANY open/still_open finding with `strings.EqualFold(strings.TrimSpace(pf.ID), RoundCapResetRef)`, preventing one decision from satisfying both checks on replayed legacy state. |
| `W2A2-R4-01` | Tightened `IsSupersededCappedCase`: a prior `candidateCaseID` supersedes `cappedCaseID` ONLY when `candidateCaseID` has a committed `Round == 1` review `bR1` in `s.SpecReviews` for `(project, cappedLatest.SpecPath)` recorded strictly AFTER `cappedLatest` (`specReviewSeq(bR1.ID) > specReviewSeq(cappedLatest.ID)` AND `bR1.At >= cappedLatest.At`) AND `HasApprovedRoundCapReset(s, project, cappedCaseID, cappedLatest, bR1.At)` held as-of `bR1.At` (permanently replay-stable even after TTL expiry or post-`B R1` revocation, while rejecting reverse-order `B R1 pass -> A R1..R3 revise -> B R2` at launch and commit!). |
| `W2A2-R5-01` | Enforced live transaction-time validation (`x.At`) on ALL live `SpecReview` writes (`RecordSpecReview` AND `Tx.Put` / `Change` commit in `book.go`): reject any live write with mismatched non-zero `sr.At != x.At` (`ErrDenied`, normalizing `sr.At == 0` to `x.At` in `RecordSpecReview`), and evaluate `validateSpecReviewWrite(s, sr, x.At)` at `x.At` so backdated caller timestamps (`At=120` written at `x.At=200`) can NEVER exploit an expired reset (`110..150`). Legacy `applyPatch` replay remains unchanged. Tested through BOTH `RecordSpecReview` and direct `Tx.Put`. |
| `W2A2-R5-02` | Made `HasApprovedRoundCapReset(s, project, cappedCaseID, cappedLatest, at)` perform an **as-of `at`** check using decision creation and revocation timestamps: requires `d.At <= at`, `d.ExpiresAt == 0 || at < d.ExpiresAt`, and NOT revoked at-or-before `at` (`revSig, ok := s.Signals[DecisionRevokedSignalID(d.ID)]` blocks ONLY when `ok && revSig.ID != "" && revSig.At <= at`). Thus revocation BEFORE `B R1` blocks `B R1`, while revocation AFTER `B R1` (`revSig.At > bR1.At`) NEVER retroactively invalidates `B R2` continuation or cold `View(0)` replay! Tested for both pre-`B R1` and post-`B R1` revocation + continuation + cold replay. |
| `W2A2-R6-01` | Scoped `v3/internal/engine/dual_review_test.go` and `v3/internal/release/release_test.go` into `W2A2-01a`'s `allowed_paths` (verified across all `v3/` tests that these are the only two fixtures seeding hardcoded `At` inside `Change(0)`), updated their seeded `SpecReview` timestamps to `x.At`, and added `./internal/engine/...` and `./internal/release/...` to `W2A2-01a`'s L1 gate. |
| `W2A2-R2-01` | `book.HasApprovedRoundCapReset` strictly requires: (1) `d.Outcome == "approved"` on the active, unrevoked, unexpired owner `spec_finding` Decision with `Ref == "ROUND_CAP"` (rejecting `"rejected"`, `"selected_option"`, revoked, and expired decisions!), AND (2) for EVERY open/still_open finding in `cappedLatest` with `ResolutionMarker == "User decision needed"`, an active, unrevoked, unexpired owner `spec_finding` Decision (`Ref == pf.ID`) with `Outcome == "approved" || Outcome == "selected_option"` (so a reset can NEVER silently clear unresolved `User decision needed` findings!). Negative tests cover rejected, unrelated `selected_option`, revoked, expired, and unresolved `User decision needed`. |
| `W2A2-R1-02` | Split `W2A2-03` into `W2A2-03a` (3 JS + `keys.json` + 4 verbatim copies) and `W2A2-03b` (3 JS/MJS sources) via explicit `deps`. (`SR73`: `fixed`.) |
| `W2A2-R1-03` | Scoped `v3/internal/runtime/core.go` in `W2A2-01b` alongside `cli.go` and `ops/bin/pi-runner`: introduced ONE shared verified resolver `runtime.ResolveVerifiedCatalog()` used by BOTH `newLaunch` AND `launchEnv` (`AGENT_CATALOG_ROOT` env override wins cleanly without falling back to `$HOME`; else `$HOME/.local/share/agent-catalog` if present; fail-closed `CATALOG_SKILL_INVALID` if configured/present root has missing/non-symlink `current`, escapes `releases/`, or lacks any required Stage 5 checklist!). `launchEnv` exports the exact canonical root used by `newLaunch`, and `ops/bin/pi-runner` binds ONLY `${CATALOG_RELEASE_REAL}` (never parent catalog root or non-symlink `current`). Added Stage 5 tests with conflicting roots + actual reads of `behavior.md` and `tests-and-standards.md`! |
| `W2A2-R1-04` | Comment-aware JS stripper + ESM parent-specifier gate in both `deploy-herdr.mjs` and `herdr-df3-panel.test.mjs` with negative tests including `import {x} from /* helper */ "../other/x.js";`. (`SR73`: `fixed`.) |
| `W2A2-R1-05` | §2 live cutover verifies `opencode-usage.json` (`<= 5m`, 3 windows) and `book.db` DeepSeek subscription signal, or retains fail-closed `QUOTA_UNAVAILABLE` + `AWAITING_LIVE_OPENCODE_USAGE_FEED`. (`SR73`: `fixed`.) |
| `W2A2-R1-06` | §2 live cutover keeps `--dry-run --cwd <abs>` as preflight and requires a real installed-runner `bwrap-ro` probe reading all 3 checklists + observing `EROFS` on writes. (`SR73`: `fixed`.) |
| `W2A2-R1-07` | Serialized chain (`01a` → `01b` → `02` → `03a` → `03b`) from each predecessor's promoted SHA; zero unreviewed Wave A rebase. (`SR73`: `fixed`.) |

---

## 1. Ticket Specifications (Serialized `D-103` Chain, Each `<= 4` Primary Sources)

### Ticket 1: `W2A2-01a` — Hard Cap-3, Affirmative `ROUND_CAP` Book Reopen Validator & Verified Stage 3 `reviewer.md` Mount (`D-142`)
- **Allowed Paths (4 primary source files + 4 test files):**
  - `v3/internal/book/book.go`
  - `v3/internal/book/spec_review.go`
  - `v3/internal/specreview/controller.go`
  - `v3/internal/specreview/sandbox.go`
  - `v3/internal/book/spec_review_test.go`
  - `v3/internal/specreview/specreview_test.go`
  - `v3/internal/engine/dual_review_test.go`
  - `v3/internal/release/release_test.go`
- **Requirements:**
  1. **`v3/internal/book/spec_review.go` & `v3/internal/book/book.go` (`W2A2-R1-01`, `W2A2-R2-01`, `W2A2-R3-01`, `W2A2-R3-02`, `W2A2-R4-01`):**
     - Export `const MaxSpecReviewRounds = 3` and `const RoundCapResetRef = "ROUND_CAP"`.
     - Export `func HasApprovedRoundCapReset(s State, project, cappedCaseID string, cappedLatest SpecReview, at int64) bool` (**as-of `at` check, `W2A2-R5-02`**):
       - Returns `false` unless `cappedLatest.Round >= MaxSpecReviewRounds && cappedLatest.Status != "pass"`.
       - **Legacy collision fail-closed (`W2A2-R3-02`):** If ANY open/still_open finding `pf` in `cappedLatest.Findings` has `strings.EqualFold(strings.TrimSpace(pf.ID), RoundCapResetRef)`, immediately return `false`.
       - Helper `decisionActiveAsOf(s State, d Decision, at int64) bool`: returns `true` iff `d.At <= at` AND `(d.ExpiresAt == 0 || at < d.ExpiresAt)` AND NOT revoked at-or-before `at` (`sig, ok := s.Signals[DecisionRevokedSignalID(d.ID)]; !(ok && sig.ID != "" && sig.At <= at)`).
       - Scans `s.Decisions` for an owner decision satisfying `decisionActiveAsOf(s, d, at)` with `d.Actor == "owner" && d.Kind == "spec_finding" && d.Project == project && d.CaseID == cappedCaseID && d.Ref == RoundCapResetRef && d.Outcome == "approved"` (STRICTLY affirmative `"approved"` — NEVER `"rejected"` or `"selected_option"`!).
       - Additionally, for EVERY finding `pf` in `cappedLatest.Findings` where `(pf.Status == "open" || pf.Status == "still_open") && pf.ResolutionMarker == "User decision needed"`, verifies there exists an owner decision in `s.Decisions` satisfying `decisionActiveAsOf(s, d, at)` with `d.Actor == "owner" && d.Kind == "spec_finding" && d.Project == project && d.CaseID == cappedCaseID && d.Ref == pf.ID && (d.Outcome == "approved" || d.Outcome == "selected_option")`.
     - Export `func IsSupersededCappedCase(s State, project, cappedCaseID string, cappedLatest SpecReview, candidateCaseID string, candidateRound int, now int64) bool`:
       - Returns `false` unless `cappedLatest.Round >= MaxSpecReviewRounds && cappedLatest.Status != "pass"`.
       - **Authorized post-cap handoff proof (`W2A2-R4-01`, `W2A2-R5-02`):** Check whether `candidateCaseID` ALREADY has a committed `Round == 1` `SpecReview` (`bR1`) in `s.SpecReviews` for `(project, cappedLatest.SpecPath)` whose numeric `SR` sequence strictly follows `cappedLatest` (`specReviewNum(bR1.ID) > specReviewNum(cappedLatest.ID)`) AND `bR1.At >= cappedLatest.At` AND `HasApprovedRoundCapReset(s, project, cappedCaseID, cappedLatest, bR1.At)` holds as-of `bR1.At`! If so, return `true` (permanently superseding `cappedCaseID` for `candidateCaseID` R2/R3 continuation and cold `View(0)` replay even after reset TTL expires OR post-`B R1` revocation — while REJECTING any pre-existing older case like reverse-order `B R1 pass -> A R1..R3 revise -> B R2` and any revocation before `B R1`!).
       - Otherwise (fresh Round 1 on `candidateCaseID`): return `candidateRound == 1 && HasApprovedRoundCapReset(s, project, cappedCaseID, cappedLatest, now)`.
     - Update `validateSpecReview(s State, sr SpecReview) bool` (replay-safe validator used by `applyPatch` during cold `View(0)`):
       - **Preserve pre-upgrade historical `R4+` events (`W2A2-R3-01`):** do NOT reject `sr.Round > MaxSpecReviewRounds` or legacy `ROUND_CAP` finding IDs inside `validateSpecReview` so existing immutable production events (`SR34 R17`, `SR46 R4`, `SR68 R4`) continue to replay cleanly through `applyPatch` / cold `View(0)`!
       - In the open-case anti-reset loop (`caseID != sr.CaseID && latest.Project == sr.Project && latest.SpecPath == sr.SpecPath && latest.Status != "pass"`): return `false` UNLESS `IsSupersededCappedCase(s, sr.Project, caseID, latest, sr.CaseID, sr.Round, sr.At)`!
     - Add `validateSpecReviewWrite(s State, sr SpecReview, txAt int64) bool` (`W2A2-R3-01`, `W2A2-R5-01`) and enforce it on **ALL live write paths** (`(*Tx).RecordSpecReview`, `(*Tx).Put(SpecReview)`, AND `Change` commit validation in `v3/internal/book/book.go`, while `applyPatch` replay keeps using `validateSpecReview`):
       - Reject any live write with mismatched non-zero `sr.At != txAt` (`sr.At == 0` is normalized to `txAt` in `RecordSpecReview`; `Tx.Put` and `Change` commit require `sr.At == txAt`),
       - Reject any live write with `sr.Round > MaxSpecReviewRounds`,
       - Reject any live write containing a finding with `strings.EqualFold(strings.TrimSpace(f.ID), RoundCapResetRef)`,
       - Enforce `validateSpecReview(s, sr)` (now guaranteed to evaluate `sr.At == txAt`, preventing backdated `At` from exploiting expired resets!).
  2. **`v3/internal/specreview/controller.go` (`W2A2-R1-01`, `W2A2-R2-01`, `W2A2-R3-02`):**
     - Export `const MaxSpecReviewRounds = book.MaxSpecReviewRounds`.
     - In `ValidateFindings`:
       - Reject any finding whose `ID` equals `book.RoundCapResetRef` (case-insensitively) with `fault.New("FINDING_INVALID", "Finding ID ROUND_CAP is reserved for reset authorization")` (`W2A2-R3-02`).
       - Alongside `openCount > 0 && out.Status == "pass"` (`SPEC_REVIEW_OPEN_FINDINGS`), reject `openCount == 0 && out.Status != "pass"` with `fault.New("SPEC_REVIEW_NO_OPEN_FINDINGS", "Non-pass spec review verdict requires at least one open or still_open finding")`.
     - In `ResolveCaseRound` / `ResolveCaseRoundAt(s, project, cleanSpec, reqCaseID, reqPrevID, now)` AND inside `Run`'s atomic `cfg.Book.Change` Tx:
       - Reject EVERY attempt to start or commit `Round > MaxSpecReviewRounds` (`latestSame.Round >= MaxSpecReviewRounds`) with `fault.New("SPEC_REVIEW_ROUND_CAP", ...)` — even if owner decisions exist!
       - In the open-case anti-reset check (`cid != caseID && latest.Project == project && latest.SpecPath == cleanSpec && latest.Status != "pass"`): reject with `SPEC_REVIEW_OPEN_CASE_EXISTS` UNLESS `book.IsSupersededCappedCase(s, project, cid, latest, caseID, nextRound, now)` (checked at `now` pre-launch and at `x.At` inside the atomic commit Tx, matching `book.validateSpecReview`!).
       - Preserve `ResolveCaseRound` signature (delegating to `ResolveCaseRoundAt(..., time.Now().UnixMilli())`); `dfc enqueue` continues to strictly require a `pass` `SpecReview`.
     - Update `BuildReviewPrompt` (and helper `BuildReviewPromptWithSkill(pkt, plan, ownerDecisions, reviewerDocPath)`):
       - When `reviewerDocPath != ""`, mandate reading the exact verified mounted checklist file at `reviewerDocPath` BEFORE issuing a verdict (NEVER advertising an unverified `$AGENT_CATALOG_ROOT/current/...` path!).
       - State calibrated rules: 5 defect categories, concrete counterexamples, checklist resolution markers (`Restore agreement` | `User decision needed` | `Verify fact`, plus local convention `Author fix`), **P2 nits NEVER block `status: "pass"`**.
       - On **BOTH Round 2 AND Round 3 (`plan.Round >= 2`)**: enforce **delta-only review scope** against prior open findings plus any new P0/P1 introduced by the revision!
       - On **Round 3 (`plan.Round == MaxSpecReviewRounds`)**: enforce final convergence sign-off (`pass` if zero concrete P0/P1 remain, or `User decision needed` for unresolved product trade-offs).
  3. **`v3/internal/specreview/sandbox.go` (`W2A2-R1-03`):**
     - Add optional `StagedReviewerDoc string` field on `SandboxSpec` and `ResolveCatalogReviewerDoc(catalogRoot string) (canonicalRoot, canonicalDoc string, err error)`:
       - Validates `catalogRoot` is a real non-symlink directory, `<catalogRoot>/current` is a symlink (`os.Lstat` `ModeSymlink != 0`), `filepath.EvalSymlinks(<catalogRoot>/current)` resolves strictly inside `<canonicalRoot>/releases/`, and `reviewer.md` resolves to a regular file strictly inside that verified release dir; returns `SPEC_REVIEW_SKILL_INVALID` if configured/existing root fails verification!
     - In `BuildSandboxArgv`: when `spec.StagedReviewerDoc != ""`, validate it is a clean regular file and mount it RO via `--ro-bind-extra` (`pi-runner --sandbox bwrap-ro`) AND `--ro-bind <path> <path>` (controller `bwrap` for `agy`/`devin`/fallback `pi`).
     - In `HerdrExecutor.Execute`: if `os.Getenv("AGENT_CATALOG_ROOT")` is set OR default `$HOME/.local/share/agent-catalog` exists, validate via `ResolveCatalogReviewerDoc` (failing closed `SPEC_REVIEW_SKILL_INVALID` on invalid/missing `current` or checklist; gracefully omitting when neither is set nor exists in isolated unit tests), export canonical `env["AGENT_CATALOG_ROOT"] = canonicalRoot`, pass `StagedReviewerDoc = canonicalDoc`, and prepend `Read-only Stage 3 checklist: <canonicalDoc>` to `promptWithPaths`.
  4. **Tests (`book/spec_review_test.go`, `specreview/specreview_test.go`, `engine/dual_review_test.go`, `release/release_test.go`):**
     - Update the seeded `SpecReview` fixtures in `v3/internal/engine/dual_review_test.go` (lines 1187–1188, 1226, 1397) and `v3/internal/release/release_test.go` (lines 391–396) to use `At: x.At` inside `Change(0)` (`W2A2-R6-01`).
     - Full commit → reopen → continuation → cold `View(0)` replay test: Case A R1→R2→R3 (`revise`); Case A R4 rejected (`SPEC_REVIEW_ROUND_CAP`) pre-launch AND at commit even with owner decisions; Case B R1 rejected without `ROUND_CAP`, with `Outcome: "rejected"`, with `Outcome: "selected_option"`, with revoked/expired `ROUND_CAP`, and with unresolved `User decision needed` on Case A R3; Case B R1 (`revise`) commits cleanly once `User decision needed` + affirmative `ROUND_CAP` (`approved`) exist → Case B R2 (`pass`) commits cleanly (even after reset TTL expires!) → fresh `book.OpenExisting` + cold `View(0)` succeeds!
     - Legacy `R4+` replay & direct `Tx.Put` guard test (`W2A2-R3-01`): seed a `book.db` fixture containing historical `Round: 4` and `Round: 17` `SpecReview` events, reopen with `OpenExisting` + cold `View(0)` (succeeds without error!), prove BOTH `RecordSpecReview` AND direct `Tx.Put(SpecReview{Round: 4, ...})` fail closed (`ErrDenied`), and prove a new legal `Round: 1` write on another spec commits and replays cleanly!
     - Reserved namespace & legacy collision test (`W2A2-R3-02`): prove a new finding with `ID: "ROUND_CAP"` (or `"round_cap"`) is rejected by `ValidateFindings` (`FINDING_INVALID`), `RecordSpecReview` (`ErrDenied`), AND direct `Tx.Put` (`ErrDenied`), AND prove `HasApprovedRoundCapReset` returns `false` against a replayed legacy R3 state containing an open `User decision needed` finding named `ROUND_CAP`!
     - Reverse-order bypass rejection test (`W2A2-R4-01`): commit `B R1 pass`, then commit `A R1..R3 revise` (with unresolved `User decision needed`), and prove attempting `B R2` fails closed at BOTH launch (`SPEC_REVIEW_OPEN_CASE_EXISTS`) AND commit (`ErrDenied`)!
     - Backdated timestamp rejection test (`W2A2-R5-01`): A capped at `100`, reset valid `110..150`, live write at `x.At = 200` with forged `At = 120` rejected by BOTH `RecordSpecReview` AND direct `Tx.Put` (`ErrDenied`), without breaking legacy replay!
     - Pre- vs post-`B R1` revocation test (`W2A2-R5-02`): revoking `ROUND_CAP` BEFORE `B R1` (`revSig.At <= bR1.At`) blocks `B R1`; revoking `ROUND_CAP` AFTER `B R1 revise` (`revSig.At > bR1.At`) still permits `B R2 pass` AND cold `OpenExisting` + `View(0)` replay!
     - Zero-open `revise`/`block` rejected (`SPEC_REVIEW_NO_OPEN_FINDINGS`); delta prompt on BOTH R2 and R3; `ResolveCatalogReviewerDoc` & `HerdrExecutor.Execute` fail-closed (`SPEC_REVIEW_SKILL_INVALID`) on non-symlink `current` dir / symlink escape, and verify actual readability of mounted `reviewer.md`.
- **Verification (L1):** `cd v3 && go vet ./... && go test -race -count=1 ./internal/book/... ./internal/specreview/... ./internal/engine/... ./internal/release/...`.

---

### Ticket 2: `W2A2-01b` — Single Verified Catalog Root Across Stage 5 Prompts, `launchEnv` & Release-Only `bwrap-ro`/`bwrap-rw` Skill Mounts (`D-142`)
- **Depends on:** `W2A2-01a`
- **Allowed Paths (3 primary source files + 3 test files):**
  - `v3/internal/runtime/cli.go`
  - `v3/internal/runtime/core.go`
  - `ops/bin/pi-runner`
  - `v3/internal/runtime/cli_test.go`
  - `v3/internal/runtime/runtime_test.go`
  - `v3/internal/runtime/bwrap_linux_test.go`
- **Requirements:**
  1. **`v3/internal/runtime/cli.go` & `v3/internal/runtime/core.go` (`W2A2-R1-03` — Single Verified Catalog Root):**
     - Export one shared helper `ResolveVerifiedCatalog() (canonicalRoot, canonicalRelease string, configured bool, err error)` in `v3/internal/runtime/cli.go` used by **BOTH `newLaunch` AND `launchEnv` (`core.go:134-139`)**:
       - If `os.Getenv("AGENT_CATALOG_ROOT")` is non-empty: validate ONLY that root (`configured = true`, NEVER silently falling back to `$HOME/.local/share/agent-catalog`!).
       - Else if `$HOME/.local/share/agent-catalog` exists (`os.Lstat` succeeds): validate that root (`configured = true`).
       - Else: return `("", "", false, nil)` (isolated unit tests with no catalog on disk).
       - Validation requires: `catalogRoot` is a non-symlink directory, `<catalogRoot>/current` is a symlink (`ModeSymlink != 0`), `filepath.EvalSymlinks(<catalogRoot>/current)` resolves to a directory strictly inside `<canonicalRoot>/releases/`, AND all 4 Stage 5 checklists (`library/ops/review/SKILL.md`, `library/ops/review/vendor/skills/engineering/review/references/behavior.md`, `library/ops/review/vendor/skills/engineering/review/references/tests-and-standards.md`, `library/ops/code-quality/SKILL.md`) resolve to regular files strictly inside `<canonicalRelease>/library/ops/`. On failure, return `fault.New("CATALOG_SKILL_INVALID", ...)`.
     - In `core.go:launchEnv`: replace the old `os.UserHomeDir()` check at lines 134–139 with `ResolveVerifiedCatalog()`: if `err != nil`, fail closed returning `err`; if `configured`, export `env["AGENT_CATALOG_ROOT"] = canonicalRoot`; if not configured, do not export `AGENT_CATALOG_ROOT`.
     - In `cli.go:newLaunch` for Stage 5 review roles (`spec_critic`, `critic`, `arbiter`): call `ResolveVerifiedCatalog()`:
       - If `err != nil`, fail closed returning `err` (`CATALOG_SKILL_INVALID`).
       - If `configured`: for confined `pi-runner` launches (`bwrap-ro`), cite `/tmp/sandbox-home/.agents/skills/...` (`~/.agents/skills/...`) matching the exact verified release mounted by `pi-runner` from `launchEnv`'s `AGENT_CATALOG_ROOT`; for host/non-sandboxed seats (e.g. `agy`), cite the exact verified `<canonicalRelease>/library/ops/...` paths (`review/SKILL.md` + `behavior.md` for `spec_critic`; `tests-and-standards.md` + `code-quality/SKILL.md` for `critic`/`arbiter`).
       - Always state that P2 nits NEVER block `APPROVE`; NEVER emit unverified `$AGENT_CATALOG_ROOT/current/...` paths!
  2. **`ops/bin/pi-runner` (Release-only RO mounts in BOTH `bwrap-ro` AND `bwrap-rw`, `W2A2-R1-03`):**
     - Remove the `if [ "${SANDBOX_MODE}" = "bwrap-rw" ]` restriction at lines 1848–1862 so verified catalog skills are mirrored into `/tmp/sandbox-home/.agents/skills/` for **BOTH `bwrap-ro` AND `bwrap-rw`**.
     - Do **NOT** bind `${CATALOG_ROOT_REAL}` as a whole! Resolve `${CATALOG_ROOT_REAL}/current` ONLY when `[ -L "${CATALOG_ROOT_REAL}/current" ]` and `CATALOG_RELEASE_REAL="$(realpath -e -- "${CATALOG_ROOT_REAL}/current")"` lies strictly inside `${CATALOG_ROOT_REAL}/releases/`. Bind **ONLY `${CATALOG_RELEASE_REAL}`** (`add_ro_bind "${CATALOG_RELEASE_REAL}" "${CATALOG_RELEASE_REAL}"`) and mirror verified review skills (`review`, `spec-review`, `code-quality`) from `${CATALOG_RELEASE_REAL}/library/ops/<skill>` as symlinks at `/tmp/sandbox-home/.agents/skills/<skill>`.
     - For verified host active routers (`catalog-router`, `design-router`, `sdlc-router`) under `${HOME}/.agents/skills/<router>` whose symlink realpath `_rreal` resolves strictly inside `${CATALOG_ROOT_REAL}/releases/`, `add_ro_bind "${_rreal}" "${_rreal}"` and `add_symlink "${_rreal}" "/tmp/sandbox-home/.agents/skills/${_router}"`.
     - If `${CATALOG_ROOT_REAL}/current` is missing, a non-symlink directory, or escapes `${CATALOG_ROOT_REAL}/releases/`, bind NOTHING from `current` and create ZERO review skill symlinks!
  3. **Tests (`cli_test.go`, `runtime_test.go`, `bwrap_linux_test.go`):**
     - Conflicting roots test (valid `AGENT_CATALOG_ROOT` override vs different/invalid `$HOME/.local/share/agent-catalog` AND invalid override vs valid `$HOME`): proves BOTH `newLaunch` AND `launchEnv` select the exact same verified canonical root (and fail closed `CATALOG_SKILL_INVALID` on invalid override rather than silently falling back!).
     - Actual readability tests for `behavior.md`, `tests-and-standards.md`, `review/SKILL.md`, and `code-quality/SKILL.md`: host `agy` paths read via `os.ReadFile`, AND real Linux `bwrap-ro`/`bwrap-rw` sandboxes read all mounted checklists, confirm `EROFS` on write, and confirm an unverified non-symlink `current` directory (even with readable files inside) is NOT mounted and NOT readable inside `bwrap`!
- **Verification (L1):** `cd v3 && go vet ./... && go test -race -count=1 ./internal/runtime/... && go test -race -count=1 -tags=bwrap ./internal/runtime/...`.

---

### Ticket 3: `W2A2-02` — Adopt `Gemini Helium` (`D-145`) in `dfc` & `fleet-prod.json` + Record `D-146` Wave 2 Backlog
- **Depends on:** `W2A2-01b`
- **Allowed Paths (3 primary source/config/doc files + 4 test files):**
  - `v3/internal/runtime/policy.go`
  - `v3/ops/cutover/fleet-prod.json`
  - `docs/STATUS.md`
  - `v3/internal/runtime/persist_test.go`
  - `v3/cmd/df3/portfolio_test.go`
  - `v3/cmd/df3/cutover_test.go`
  - `v3/internal/engine/quota_test.go`
- **Requirements:**
  1. **`v3/internal/runtime/policy.go`:**
     - **Append** `{"agy", "google", "gemini-helium"}` and `{"pi", "google", "gemini-helium"}` **at the end of `pool`** (preserving all existing seats and positional `pool[1]` index in `runtime_test.go`).
     - Confirm `(s Seat) Valid()` and `Eligible(role)` allow `gemini-helium` across `check`, `worker`, `critic`, `spec_critic`, `spec_review`, `arbiter`, and `teamlead` (preserving `gemini-4-hydrogen` exclusions).
  2. **`v3/ops/cutover/fleet-prod.json` (`D-145`):**
     - Keep `agy/google/gemini-4-neon` strictly in `teamlead` and fallback `arbiter`:
       - `"teamlead": ["agy/gemini-4-neon"]`
       - `"arbiter": ["agy/claude-opus-5.5", "codex", "agy/gemini-4-neon"]`
       - NEVER place `agy/gemini-4-neon` in `worker`, `spec_critic`, `critic`, or `spec_review`.
     - Add Lego-toggleable seat:
       - `{"provider": "agy", "family": "google", "model": "gemini-helium", "enabled": true, "roles": ["worker", "spec_critic", "critic", "spec_review"]}`
     - Preserve `pi/deepseek-v4.1-flash` (`enabled: true`), `pi/deepseek-v4-pro` (`enabled: false`), and `devin/swe-2.1` (`enabled: false`).
  3. **`docs/STATUS.md` (`D-146`):**
     - Add a concise Wave 2 backlog note (using `docs/STATUS.md`'s `[LIVE]` / `[CODE ONLY]` conventions) recording `D-146`: after Wave A & Wave B are `[LIVE]`, consolidate `darkfactory/ops/bin/pi-runner`, `autoresearcher/scripts/ar-*-runner.py`, and `hc-space --sandbox` into a single unified platform `bwrap+Pi` sandbox runner accepting declarative per-project sandbox policies.
  4. **Tests (`persist_test.go`, `portfolio_test.go`, `cutover_test.go`, `quota_test.go`):**
     - Verify `Valid`, `MatchesRoleEntry`, `Eligible`, `AgyCLIModel`, `AgyCLIEffort`, and `PiModelSpec` for `agy/google/gemini-helium` and `pi/google/gemini-helium`.
     - Verify the 5 enabled seats (`agy/claude-opus-5.5`, `agy/gemini-4-neon`, `codex/gpt-6.3-astra`, `pi/deepseek-v4.1-flash`, `agy/gemini-helium`) + 2 parked seats (`v4-pro`, `devin/swe-2.1`), Neon restricted to `teamlead` + `arbiter`, `agy/gemini-helium` in `worker`/`spec_critic`/`critic`/`spec_review`, and 1-line Lego disable/enable on `agy/gemini-helium`.
- **Verification (L1):** `cd v3 && go vet ./... && go test -race -count=1 ./internal/runtime/... ./internal/engine/... ./cmd/df3/...`.

---

### Ticket 4: `W2A2-03a` — `ops/herdr 0.1.21` Self-Contained Mods (`df-status/`, `new-menu/`) & `df-status.quote` Dot-Notation (`D-103` Split 1/2)
- **Depends on:** `W2A2-02`
- **Allowed Paths (3 primary JS files + `keys.json` + 4 verbatim self-contained helper copies + 4 test files):**
  - `ops/herdr/app/mods/df-status/main.js`
  - `ops/herdr/app/mods/new-menu/main.js`
  - `ops/herdr/app/mods/df-menu/main.js`
  - `ops/herdr/app/keys.json`
  - `ops/herdr/app/mods/df-status/quote.js`
  - `ops/herdr/app/mods/df-status/df3-model.js`
  - `ops/herdr/app/mods/df-status/df3-view.js`
  - `ops/herdr/app/mods/new-menu/roles.js`
  - `ops/herdr/instant-quote.test.mjs`
  - `ops/herdr/quote-comment.test.mjs`
  - `ops/herdr/herdr-ops.test.mjs`
  - `ops/herdr/herdr-map-v4.test.mjs`
- **Requirements:**
  1. Copy canonical helpers verbatim into each consuming mod directory: `df-status/{quote.js,df3-model.js,df3-view.js}` and `new-menu/roles.js`.
  2. Update `df-status/main.js` to import `./quote.js`, `./df3-model.js`, `./df3-view.js` and `new-menu/main.js` to import `./roles.js` (ZERO `../` imports).
  3. Replace `"df-status:quote"` with `"df-status.quote"` in `ops/herdr/app/keys.json` (`alt-q`, `alt-c`) and `ops/herdr/app/mods/df-menu/main.js` (`QUOTE_COMMAND`).
  4. Update `instant-quote.test.mjs`, `quote-comment.test.mjs`, `herdr-ops.test.mjs`, and `herdr-map-v4.test.mjs` for `"df-status.quote"`.
- **Verification (L1):** `node --test ops/herdr/*.test.mjs`.

---

### Ticket 5: `W2A2-03b` — Comment-Aware `ops/herdr 0.1.21` Mechanical Deploy/Test Gate & `gemini-helium` Telemetry (`D-103` Split 2/2, `D-145`)
- **Depends on:** `W2A2-03a`
- **Allowed Paths (3 primary JS/MJS source files + 2 test files):**
  - `ops/herdr/deploy-herdr.mjs`
  - `ops/herdr/pi-gemini-ultra-telemetry.mjs`
  - `ops/herdr/app/mods/factory-map/main.js`
  - `ops/herdr/herdr-df3-panel.test.mjs`
  - `ops/herdr/herdr-ops.test.mjs`
- **Requirements:**
  1. **`gemini-helium` in Pi Gemini Ultra Telemetry (`D-145`):**
     - Add `'gemini-helium'` to `PILOT_MODELS` in `ops/herdr/pi-gemini-ultra-telemetry.mjs` and `"gemini-helium"` to `PI_ULTRA_MODELS` in `ops/herdr/app/mods/factory-map/main.js`; update `ops/herdr/herdr-ops.test.mjs`.
  2. **Comment-Aware One-Bug Mechanical Gate (`deploy-herdr.mjs` + `herdr-df3-panel.test.mjs`, `W2A2-R1-04`):**
     - Implement a deterministic JS comment-stripper helper (stripping `/* ... */` and `// ...` while preserving single/double/template string literals) shared/exported from `deploy-herdr.mjs`.
     - In `ops/herdr/deploy-herdr.mjs` (`planAppDeploy` / `validateRenderedContent`), fail closed on:
       1. Any `.js`/`.mjs` under `mods/<modName>/` whose comment-stripped source matches `/(?:\b(?:from|import)\s*|\bimport\s*\(\s*)["'`]\.\.\//` (catching `from "../..."`, `from"../..."`, `import "../..."`, `import {x} from /* helper */ "../other/x.js";`, `export ... from "../..."`, and `import(/* c */ "../...")`), throwing `mod_parent_import:<name>`.
       2. Any command in `keys.json` using `<modDir>:<cmd>` where `<modDir>` matches a mod directory under `mods/` (preserving built-in Herdr parameterized commands like `space.select:1`, `pane.go:left`, `layout.toggle:sidebar`, `mod.open:picker`, `send:...`), throwing `mod_colon_command:<action>`.
     - In `ops/herdr/herdr-df3-panel.test.mjs`: scan ALL `.js`/`.mjs` under `ops/herdr/app/mods/*/` with the comment-aware check, assert byte-for-byte parity of `df-status/{quote,df3-model,df3-view}.js` and `new-menu/roles.js`, check `keys.json`, and add negative tests for every counterexample including `import {x} from /* helper */ "../other/x.js";` in BOTH deploy and static tests.
- **Verification (L1):** `node --test ops/herdr/*.test.mjs`.

---

## 2. Cutover, Live Deploy & Verification (`D-116`, `D-118`, `W2A2-R1-05`, `W2A2-R1-06`, `W2A2-R1-07`)

1. Execute the serialized chain `W2A2-01a` → `W2A2-01b` → `W2A2-02` → `W2A2-03a` → `W2A2-03b` from each predecessor's promoted `ff-only` SHA, earning green L1 + independent cross-family blind `5A+5B APPROVE` + `0` hygiene hits on every promoted SHA (no unreviewed rebase!).
2. Run full candidate gates on the final promoted SHA: `dfc hygiene-check` (`0 hits`), `node --test ops/herdr/*.test.mjs`, `cd v3 && make check`, Linux `-tags=bwrap ./internal/runtime/...` (`0 SKIP`), `go test -tags=herdr -c -o /dev/null ./internal/runtime/...`.
3. Backup current `~/.local/bin/dfc`, `~/.agents/bin/pi-runner`, and `~/.config/df3/fleet-prod.yaml`; build & atomically install `dfc`, `pi-runner`, and regenerated validated `~/.config/df3/fleet-prod.yaml`; restart `df3-*`; verify `4/4 active`, `/proc/<MainPID>/exe` SHA-256 match, `/healthz` (`{"ok":true}`), authenticated `/api/state` (`HTTP 200`), and `~/.config/df3/fleet-prod.yaml` active seats (`5` enabled including `agy/gemini-helium`, `2` parked) & roles (`Neon` strictly `teamlead` + `arbiter`).
4. **Live Installed-Runner `bwrap-ro` Sandbox Probe (`W2A2-R1-06`):** Preflight `--dry-run` with explicit absolute `--cwd` and canonical `AGENT_CATALOG_ROOT`, then run a real installed-runner `bwrap-ro` probe reading all 3 mounted checklists under `/tmp/sandbox-home/.agents/skills/{review/SKILL.md,spec-review/vendor/skills/engineering/spec-review/references/reviewer.md,code-quality/SKILL.md}` and confirming `EROFS` on write attempts.
5. **Live `opencode-usage.json` Feed Check (`W2A2-R1-05`):** Verify `~/.local/state/darkfactory/opencode-usage.json` (`<= 5m` fresh, complete `rolling`/`weekly`/`monthly`) and confirm `book.db` `subscription:pi/deepseek-v4.1-flash` if synced from `cloud-hub`; if unavailable, confirm `probe:pi = QUOTA_UNAVAILABLE` (fail-closed) and report `AWAITING_LIVE_OPENCODE_USAGE_FEED`.
6. **Live Laptop Deploy (`D-118`):** Deploy updated `ops/herdr/app` to online `laptop` via `deploy-herdr.mjs --apply --df-web-url ...` (and `pi-gemini-ultra-telemetry.mjs` on `cloud-worker`), confirming zero `../` imports, `df-status.quote`, and `gemini-helium` telemetry live.
7. Push verified `main` to `github/main` (`D-116`), then immediately proceed to **Wave B** (Disjoint-`AllowedPaths` Merge Queue + mechanical auto-rebase + `slots: 4` + worktree GC + mandatory live parallel proof).
