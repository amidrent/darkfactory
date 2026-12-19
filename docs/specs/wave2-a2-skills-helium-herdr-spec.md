# Spec: Wave A-2 (`W2A2`) — Stage 3/5 Skills & Cap-3 (`D-142`), `Gemini Helium` (`D-145`), `ops/herdr 0.1.21` Self-Contained Mods & `D-146` Backlog

- **Project:** `darkfactory` (`~/projects/darkfactory`)
- **Profile:** `feature` (4 serialized `D-103`-compliant tickets: `W2A2-01` → `W2A2-02` → `W2A2-03a` → `W2A2-03b`, each `<= 4` primary source files, zero unreviewed rebase before Wave B)
- **Owner Decisions:**
  - `D-142`: Inject verified single-catalog SDLC review skills (`spec-review/references/reviewer.md`, `review/references/{behavior.md,tests-and-standards.md}`, `code-quality/SKILL.md`) into `dfc` Stage 3 & Stage 5 prompts, mount verified RO catalog release skills in `ops/bin/pi-runner` for BOTH `bwrap-ro` AND `bwrap-rw`, and enforce a **hard programmatic max-3-round cap** (`MaxSpecReviewRounds = 3`) in `dfc spec-review` (delta-only on R2 and R3; zero R4).
  - `D-145`: Adopt `gemini-helium` (`$1.50/$7.50`, ~2.5–3× lighter on `AGY Gemini 7d` than `gemini-4-neon`) as the default fast 4th-gen Google model: append `agy/google/gemini-helium` & `pi/google/gemini-helium` to `dfc` runtime `pool`, keep `agy/gemini-4-neon` strictly in `teamlead` and fallback `arbiter` in `fleet-prod.json`, enroll `agy/gemini-helium` (Lego-toggleable `enabled: true`) for `worker`, `spec_critic`, `critic`, `spec_review`, and include `gemini-helium` in `ops/herdr/pi-gemini-ultra-telemetry.mjs` & `factory-map/main.js`.
  - `herdr-app 0.1.21` One-Bug Mechanical Gate: Eliminate ALL cross-mod `../` imports across `ops/herdr/app/mods/*/` (`df-status/` and `new-menu/` become 100% self-contained), replace `df-status:quote` → `df-status.quote` in `ops/herdr/app/keys.json` and `df-menu/main.js`, and enforce comment-aware parent-specifier + mod-colon + byte-for-byte sync checks fail-closed in `deploy-herdr.mjs` AND `ops/herdr/herdr-df3-panel.test.mjs`.
  - `D-146`: Record the Wave 2 post-Wave-A/B goal to consolidate `darkfactory/ops/bin/pi-runner`, `autoresearcher/scripts/ar-*-runner.py`, and `hc-space --sandbox` into one unified platform `bwrap+Pi` sandbox runner with declarative per-project policy in `docs/STATUS.md`.

---

## SR72 Round 1 Finding Resolution Map

| Finding ID | Resolution in Revised Spec & Plan |
|---|---|
| `W2A2-R1-01` | **Hard cap = 3, zero Round 4:** `ResolveCaseRound`/`ResolveCaseRoundAt` AND `Run`'s atomic `Book.Change` Tx reject EVERY attempt to open `Round > MaxSpecReviewRounds` (`latestSame.Round >= 3`) with `SPEC_REVIEW_ROUND_CAP` (an owner decision on an R3 finding does NOT authorize a 4th review round). Delta-only scope applies to **both R2 and R3** (`plan.Round >= 2`). For a non-pass R3 handoff without wedging `SPEC_REVIEW_OPEN_CASE_EXISTS`: an unclosed capped case (`latest.Round >= MaxSpecReviewRounds && latest.Status != "pass"`) still blocks opening a fresh `CaseID` UNLESS the owner records an active verified `book.Decision` (`Actor == "owner"`, `Kind == "spec_finding"`, matching `Project` and `CaseID`, `Ref == "ROUND_CAP"`) authorizing a fresh case redesign at Round 1; `dfc enqueue` continues to strictly require a passing `SpecReview`. |
| `W2A2-R1-02` | Split `W2A2-03` into two cohesive `D-103` tickets (`<= 4` primary source files each): **`W2A2-03a`** (self-contained `df-status/` + `new-menu/` mods + `df-status.quote` dot-notation: 3 JS sources + `keys.json` + 4 verbatim helper copies) and **`W2A2-03b`** (depends on `W2A2-03a`; fail-closed Herdr deploy/test mechanical gates + `gemini-helium` telemetry: 3 JS/MJS sources `deploy-herdr.mjs`, `pi-gemini-ultra-telemetry.mjs`, `factory-map/main.js`). |
| `W2A2-R1-03` | Never bind unverified `current` or advertise `$AGENT_CATALOG_ROOT/current`: `ops/bin/pi-runner` resolves `current` ONLY when `-L "${CATALOG_ROOT_REAL}/current"` and `CATALOG_RELEASE_REAL="$(realpath -e ...)"` lies strictly under `${CATALOG_ROOT_REAL}/releases/<40-hex>`, then binds **ONLY `${CATALOG_RELEASE_REAL}`** (plus verified router release targets under `${CATALOG_ROOT_REAL}/releases/`) — NEVER binding the parent `${CATALOG_ROOT_REAL}` or a non-symlink `current` directory. `ResolveCatalogReviewerDoc` and `runtime.ResolveCatalogSkillFile` return ONLY the **canonical resolved release path** (`<catalogRoot>/releases/<40-hex>/library/ops/...`), failing closed (`SPEC_REVIEW_SKILL_INVALID` when `AGENT_CATALOG_ROOT` is configured yet invalid/missing; never advertising unverified paths!). Added tests proving actual reviewer file readability on verified paths AND fail-closed rejection on non-symlink `current` directories. |
| `W2A2-R1-04` | Both `deploy-herdr.mjs` and `herdr-df3-panel.test.mjs` strip JS comments (`/* ... */` and `// ...`, preserving string/template literals) BEFORE checking parent relative ESM specifiers `/(?:\b(?:from|import)\s*|\bimport\s*\(\s*)["'`]\.\.\//`, catching `import {x} from /* helper */ "../other/x.js";`, `import "../x.js";`, `import{a}from"../x.js";`, and dynamic `import(/* c */ "../x.js")`. Added negative fixtures for all of these in both deploy and static tests. |
| `W2A2-R1-05` | §2 live cutover explicitly checks `~/.local/state/darkfactory/opencode-usage.json` (`<= 5m` fresh, complete `rolling`/`weekly`/`monthly`) and verifies the resulting `subscription:pi/deepseek-v4.1-flash` signal in `book.db` when synced from `cloud-hub`; if unavailable, confirms `probe:pi = QUOTA_UNAVAILABLE` (fail-closed) and reports `AWAITING_LIVE_OPENCODE_USAGE_FEED`. |
| `W2A2-R1-06` | §2 live cutover keeps `--dry-run --cwd <abs>` only as preflight and requires a real installed-runner `bwrap-ro` sandbox probe (canonical `AGENT_CATALOG_ROOT` + valid `--cwd`) that reads all 3 mounted checklists inside `/tmp/sandbox-home/.agents/skills/` and confirms read-only enforcement (`EROFS` on write). |
| `W2A2-R1-07` | Serialized all 4 Wave A-2 tickets (`W2A2-01` → `W2A2-02` → `W2A2-03a` → `W2A2-03b`) via explicit `deps` so every promoted commit SHA matches its L1 + blind `5A/5B` proved SHA without unreviewed rebase (the no-repeat auto-rebase path belongs strictly to Wave B). |

---

## 1. Ticket Specifications (Serialized `D-103` Chain, Each `<= 4` Primary Sources)

### Ticket 1: `W2A2-01` — Verified Stage 3/5 Review Skills, `bwrap-ro` Release-Only Skill Mounts & Hard Cap-3 in `dfc spec-review` (`D-142`)
- **Allowed Paths (4 primary source files + 3 test files):**
  - `v3/internal/specreview/controller.go`
  - `v3/internal/specreview/sandbox.go`
  - `v3/internal/runtime/cli.go`
  - `ops/bin/pi-runner`
  - `v3/internal/specreview/specreview_test.go`
  - `v3/internal/runtime/cli_test.go`
  - `v3/internal/runtime/bwrap_linux_test.go`
- **Requirements:**
  1. **`ops/bin/pi-runner` (Verified release-only RO skill mounts in BOTH `bwrap-ro` AND `bwrap-rw`, `W2A2-R1-03`):**
     - Remove the `if [ "${SANDBOX_MODE}" = "bwrap-rw" ]` restriction at lines 1848–1862 so verified catalog skills are mirrored into `/tmp/sandbox-home/.agents/skills/` for **BOTH `bwrap-ro` AND `bwrap-rw`**.
     - Do **NOT** bind the entire `${CATALOG_ROOT_REAL}` directory (which would expose an unverified real directory named `current`!). Instead:
       - Resolve `${CATALOG_ROOT_REAL}/current` ONLY when `[ -L "${CATALOG_ROOT_REAL}/current" ]` AND `CATALOG_RELEASE_REAL="$(realpath -e -- "${CATALOG_ROOT_REAL}/current")"` resolves to a directory strictly inside `${CATALOG_ROOT_REAL}/releases/` (matching `^${CATALOG_ROOT_REAL}/releases/[0-9a-f]{40}$` or strict child directory inside `${CATALOG_ROOT_REAL}/releases/`).
       - When verified, `add_ro_bind "${CATALOG_RELEASE_REAL}" "${CATALOG_RELEASE_REAL}"` and mirror ONLY verified single-catalog review skills (`review`, `spec-review`, `code-quality`) from `${CATALOG_RELEASE_REAL}/library/ops/<skill>` (each verified realpath inside `${CATALOG_RELEASE_REAL}/library/ops/`) as symlinks at `/tmp/sandbox-home/.agents/skills/<skill>`.
       - For host active routers (`catalog-router`, `design-router`, `sdlc-router`) under `${HOME}/.agents/skills/<router>`, when symlink realpath `_rreal` resolves strictly inside `${CATALOG_ROOT_REAL}/releases/`, `add_ro_bind "${_rreal}" "${_rreal}"` and `add_symlink "${_rreal}" "/tmp/sandbox-home/.agents/skills/${_router}"`.
       - If `${CATALOG_ROOT_REAL}/current` is missing, a real non-symlink directory, or escapes `${CATALOG_ROOT_REAL}/releases/`, bind NOTHING from `current` and create ZERO review skill symlinks (fail-closed!).
  2. **`v3/internal/specreview/controller.go` (Hard Cap-3, Zero-Open Guard, Non-Pass R3 Handoff & Delta R2/R3 Prompt, `W2A2-R1-01`):**
     - Export `const MaxSpecReviewRounds = 3`.
     - In `ValidateFindings`: alongside `openCount > 0 && out.Status == "pass"` (`SPEC_REVIEW_OPEN_FINDINGS`), reject `openCount == 0 && out.Status != "pass"` with `fault.New("SPEC_REVIEW_NO_OPEN_FINDINGS", "Non-pass spec review verdict requires at least one open or still_open finding")`.
     - Enforce the **hard 3-round cap** in `ResolveCaseRound` / `ResolveCaseRoundAt` (and re-check inside `Run`'s atomic `cfg.Book.Change` Tx):
       - Rounds `1..3` proceed normally (`!hasSame` → Round 1; `latestSame.Round < MaxSpecReviewRounds` → `latestSame.Round + 1`).
       - **Zero Round 4:** If `hasSame && latestSame.Round >= MaxSpecReviewRounds`, ALWAYS fail closed with `fault.New("SPEC_REVIEW_ROUND_CAP", ...)` — both pre-launch AND inside the atomic commit transaction, even if owner decisions exist!
       - **Non-pass R3 handoff without permanent wedge:** In the open-case anti-reset check (`cid != caseID && latest.Project == project && latest.SpecPath == cleanSpec && latest.Status != "pass"`), keep `SPEC_REVIEW_OPEN_CASE_EXISTS` active unconditionally for `latest.Round < MaxSpecReviewRounds`, AND for a capped case (`latest.Round >= MaxSpecReviewRounds`) allow opening a fresh `CaseID` at Round 1 **ONLY** when an active, unrevoked, unexpired owner `book.Decision` exists in `s.Decisions` at `now` with `Actor == "owner"`, `Kind == "spec_finding"`, `Project == project`, `CaseID == cid`, `Ref == "ROUND_CAP"`! (Re-checked inside `Run`'s atomic `Book.Change` Tx; `dfc enqueue` continues to strictly require a `pass` `SpecReview`.)
       - Preserve `ResolveCaseRound(s, project, cleanSpec, reqCaseID, reqPrevID)` signature (delegating to `ResolveCaseRoundAt(..., time.Now().UnixMilli())`) while `Run` and deterministic tests call `ResolveCaseRoundAt(..., now)`.
     - Update `BuildReviewPrompt` (and helper `BuildReviewPromptWithSkill(pkt, plan, ownerDecisions, reviewerDocPath)`):
       - When `reviewerDocPath != ""`, mandate reading the exact verified mounted checklist file at `reviewerDocPath` BEFORE issuing a verdict (NEVER advertising an unverified `$AGENT_CATALOG_ROOT/current/...` path!).
       - State the calibrated rules explicitly: 5 defect categories, concrete counterexamples, checklist resolution markers (`Restore agreement` | `User decision needed` | `Verify fact`, plus local convention `Author fix` for concrete technical defects), **P2 nits NEVER block `status: "pass"`**.
       - On **BOTH Round 2 AND Round 3 (`plan.Round >= 2`)**: enforce **delta-only review scope** against prior open findings plus any new P0/P1 introduced by the revision!
       - On **Round 3 (`plan.Round == MaxSpecReviewRounds`)**: enforce final convergence sign-off — return `pass` if zero concrete P0/P1 remain, or emit `ResolutionMarker: "User decision needed"` for any unresolved product/scope conflict (since no Round 4 exists on this case).
  3. **`v3/internal/specreview/sandbox.go` (Canonical Verified `reviewer.md` Mount + Fail-Closed Invalid Catalog, `W2A2-R1-03`):**
     - Add optional `StagedReviewerDoc string` field on `SandboxSpec` and helper `ResolveCatalogReviewerDoc(catalogRoot string) (canonicalRoot string, canonicalDoc string, err error)`:
       - Validates `catalogRoot` is a real non-symlink directory, `<catalogRoot>/current` is a symlink (`os.Lstat` `ModeSymlink != 0`), `filepath.EvalSymlinks(<catalogRoot>/current)` resolves to a directory strictly inside `<canonicalRoot>/releases/`, and `filepath.EvalSymlinks(<current>/library/ops/spec-review/vendor/skills/engineering/spec-review/references/reviewer.md)` resolves to a regular file strictly inside that verified release directory.
       - Returns `(canonicalRoot, canonicalDoc, nil)` on success, or `("", "", fault.New("SPEC_REVIEW_SKILL_INVALID", ...))` if `catalogRoot` exists/is configured yet `current` is missing, a real non-symlink directory, escapes `releases/`, or the checklist file is missing/escaping!
     - In `BuildSandboxArgv`: when `spec.StagedReviewerDoc != ""`, validate it is a clean regular file (not a symlink or sensitive host path) and mount it read-only via `--ro-bind-extra` (for `pi-runner --sandbox bwrap-ro`) AND `--ro-bind <path> <path>` (for controller minimal-mount `bwrap` used by `agy`/`devin`/fallback `pi`).
     - In `HerdrExecutor.Execute`:
       - If `os.Getenv("AGENT_CATALOG_ROOT")` is explicitly set, validate it via `ResolveCatalogReviewerDoc` — failing closed with `SPEC_REVIEW_SKILL_INVALID` if invalid!
       - Else if default `$HOME/.local/share/agent-catalog` exists on disk, validate it via `ResolveCatalogReviewerDoc` — failing closed with `SPEC_REVIEW_SKILL_INVALID` if invalid! (If neither is set nor exists on disk, e.g. isolated unit tests with temp `HOME`, proceed with `StagedReviewerDoc = ""` and do NOT export `AGENT_CATALOG_ROOT` or advertise any checklist path!)
       - When valid: export canonical `env["AGENT_CATALOG_ROOT"] = canonicalRoot`, pass `StagedReviewerDoc = canonicalDoc` into `SandboxSpec`, and prepend `Read-only Stage 3 checklist: <canonicalDoc>` to `promptWithPaths`!
  4. **`v3/internal/runtime/cli.go` (Verified Stage 5 Skill Checklist Paths, `W2A2-R1-03`):**
     - Add helper `ResolveCatalogSkillFile(catalogRoot, relPath string) string` (matching `ResolveCatalogReviewerDoc`: requires `catalogRoot` non-symlink dir, `current` symlink resolving strictly inside `<canonicalRoot>/releases/`, and canonical regular file strictly inside that release dir; returns `""` if absent/invalid, NEVER returning an unverified `current` path!).
     - In `newLaunch` (checking canonical `os.Getenv("AGENT_CATALOG_ROOT")` else `$HOME/.local/share/agent-catalog`):
       - `case "spec_critic":` instruct reading the verified Stage 5A checklists (`review/SKILL.md` and `review/vendor/skills/engineering/review/references/behavior.md`) — using `~/.agents/skills/...` for confined `pi-runner` launches and the **verified canonical release path** (from `ResolveCatalogSkillFile`, when available) for host/non-sandboxed seats like `agy` — and state that P2 nits NEVER block `APPROVE`.
       - `default:` (`critic` / `arbiter`): instruct reading the verified Stage 5B checklists (`review/vendor/skills/engineering/review/references/tests-and-standards.md` and `code-quality/SKILL.md`) — using `~/.agents/skills/...` for confined `pi-runner` launches and the **verified canonical release path** (when available) for host seats like `agy` — and state that P2 nits NEVER block `APPROVE`.
       - NEVER emit unverified `$AGENT_CATALOG_ROOT/current/...` strings when `current` is a non-symlink directory or fails verification!
  5. **Tests (`specreview_test.go`, `cli_test.go`, `bwrap_linux_test.go`):**
     - `specreview_test.go`: Round 1..3 allowed; zero-open `revise`/`block` rejected (`SPEC_REVIEW_NO_OPEN_FINDINGS`); Round 4 ALWAYS rejected (`SPEC_REVIEW_ROUND_CAP`) pre-launch AND at commit even with owner decisions; R3 non-pass without `ROUND_CAP` owner decision blocks fresh `CaseID` (`SPEC_REVIEW_OPEN_CASE_EXISTS`); R3 non-pass WITH active owner `ROUND_CAP` decision permits fresh `CaseID` at Round 1 while `enqueue` still requires `pass`; `BuildReviewPrompt` delta scope on R2 AND R3 + R3 convergence; `ResolveCatalogReviewerDoc` accepts `current -> releases/<40-hex>` and rejects non-symlink `current` dir / symlink escape (`SPEC_REVIEW_SKILL_INVALID`); `BuildSandboxArgv` mounts `StagedReviewerDoc` RO for both `pi-runner` and `agy` controller `bwrap`; `HerdrExecutor.Execute` fails closed on invalid configured `AGENT_CATALOG_ROOT`, exports canonical `AGENT_CATALOG_ROOT` on valid catalog, and proves actual readability of the mounted `reviewer.md` inside the sandbox!
     - `cli_test.go`: assert Stage 5 `spec_critic`, `critic`, and `arbiter` prompts cite verified readable checklist paths (actual `os.ReadFile` check on resolved path in fixture!), reject non-symlink `current` dir (never emitting unverified paths), and include the P2 non-blocking rule.
     - `bwrap_linux_test.go`: real Linux `bwrap-ro` AND `bwrap-rw` tests reading all 3 mounted checklists (`/tmp/sandbox-home/.agents/skills/{review/SKILL.md,spec-review/vendor/skills/engineering/spec-review/references/reviewer.md,code-quality/SKILL.md}`), proving write fails `EROFS`, and proving a real non-symlink `current` dir (even containing readable checklist files!) is NOT mounted and NOT readable inside the sandbox!
- **Verification (L1):** `cd v3 && go vet ./... && go test -race -count=1 ./internal/specreview/... ./internal/runtime/... && go test -race -count=1 -tags=bwrap ./internal/runtime/...`.

---

### Ticket 2: `W2A2-02` — Adopt `Gemini Helium` (`D-145`) in `dfc` & `fleet-prod.json` + Record `D-146` Wave 2 Backlog
- **Depends on:** `W2A2-01`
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

### Ticket 3: `W2A2-03a` — `ops/herdr 0.1.21` Self-Contained Mods (`df-status/`, `new-menu/`) & `df-status.quote` Dot-Notation (`D-103` Split 1/2)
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
  1. Copy canonical helpers verbatim into each consuming mod directory so every mod under `ops/herdr/app/mods/` is 100% self-contained:
     - `ops/herdr/app/mods/df-status/quote.js` (exact copy of `ops/herdr/app/mods/df-menu/quote.js`)
     - `ops/herdr/app/mods/df-status/df3-model.js` (exact copy of `ops/herdr/app/mods/factory-map/df3-model.js`)
     - `ops/herdr/app/mods/df-status/df3-view.js` (exact copy of `ops/herdr/app/mods/factory-map/df3-view.js`)
     - `ops/herdr/app/mods/new-menu/roles.js` (exact copy of `ops/herdr/app/mods/spaces/roles.js`)
  2. Update `ops/herdr/app/mods/df-status/main.js` to import `./quote.js`, `./df3-model.js`, `./df3-view.js` and `ops/herdr/app/mods/new-menu/main.js` to import `./roles.js` (ZERO `../` imports).
  3. Replace `"df-status:quote"` with `"df-status.quote"` in `ops/herdr/app/keys.json` (`alt-q`, `alt-c`) and `ops/herdr/app/mods/df-menu/main.js` (`QUOTE_COMMAND`).
  4. Update `instant-quote.test.mjs`, `quote-comment.test.mjs`, `herdr-ops.test.mjs`, and `herdr-map-v4.test.mjs` to assert `"df-status.quote"`.
- **Verification (L1):** `node --test ops/herdr/*.test.mjs`.

---

### Ticket 4: `W2A2-03b` — Comment-Aware `ops/herdr 0.1.21` Mechanical Deploy/Test Gate & `gemini-helium` Telemetry (`D-103` Split 2/2, `D-145`)
- **Depends on:** `W2A2-03a`
- **Allowed Paths (3 primary JS/MJS source files + 2 test files):**
  - `ops/herdr/deploy-herdr.mjs`
  - `ops/herdr/pi-gemini-ultra-telemetry.mjs`
  - `ops/herdr/app/mods/factory-map/main.js`
  - `ops/herdr/herdr-df3-panel.test.mjs`
  - `ops/herdr/herdr-ops.test.mjs`
- **Requirements:**
  1. **`gemini-helium` in Pi Gemini Ultra Telemetry (`D-145`):**
     - Add `'gemini-helium'` to `PILOT_MODELS` in `ops/herdr/pi-gemini-ultra-telemetry.mjs` (alongside `'gemini-4-neon'`, `'gemini-4-carbon'`, `'gemini-4-hydrogen'`, `'gemini-3.5-flash-lite'`).
     - Add `"gemini-helium"` to `PI_ULTRA_MODELS` in `ops/herdr/app/mods/factory-map/main.js`.
     - Update `ops/herdr/herdr-ops.test.mjs` `PILOT_MODELS` assertions accordingly.
  2. **Comment-Aware One-Bug Mechanical Gate (`deploy-herdr.mjs` + `herdr-df3-panel.test.mjs`, `W2A2-R1-04`):**
     - Implement a deterministic JS comment-stripper helper (stripping `/* ... */` block comments and `// ...` line comments while preserving single-quoted, double-quoted, and template string literals, handling escapes) shared/exported from `deploy-herdr.mjs` (or used identically in both `deploy-herdr.mjs` and `herdr-df3-panel.test.mjs`).
     - In `ops/herdr/deploy-herdr.mjs` (`planAppDeploy` / `validateRenderedContent`), fail closed on:
       1. Any `.js`/`.mjs` file under `mods/<modName>/` whose comment-stripped source matches `/(?:\b(?:from|import)\s*|\bimport\s*\(\s*)["'`]\.\.\//` (catching `from "../..."`, spaceless `from"../..."`, side-effect `import "../..."`, comment-separated `import {x} from /* helper */ "../other/x.js";`, `export ... from "../..."`, and dynamic `import(/* c */ "../...")`), throwing `mod_parent_import:<name>`.
       2. Any command in `keys.json` using `<modDir>:<cmd>` syntax where `<modDir>` matches a mod directory under `mods/` (while preserving built-in Herdr parameterized commands like `space.select:1`, `pane.go:left`, `layout.toggle:sidebar`, `mod.open:picker`, `send:...`), throwing `mod_colon_command:<action>`.
     - In `ops/herdr/herdr-df3-panel.test.mjs`:
       - Expand the static hygiene check to ALL `.js`/`.mjs` files under `ops/herdr/app/mods/*/` using the same comment-aware parent-specifier check.
       - Assert byte-for-byte parity between each self-contained helper copy and its canonical source (`df-status/{quote,df3-model,df3-view}.js`, `new-menu/roles.js`) so copies can NEVER silently drift!
       - Assert `ops/herdr/app/keys.json` contains ZERO `<modDir>:<cmd>` colon actions for any mod directory under `ops/herdr/app/mods/`.
       - Assert BOTH `planAppDeploy` AND the static test helper reject: (a) `from "../other/x.js"`, (b) side-effect `import "../df-menu/quote.js";`, (c) spaceless `import{quoteSelectionIntoTerminal}from"../df-menu/quote.js";`, (d) comment-separated `import {x} from /* helper */ "../other/x.js";`, AND (e) `keys.json` containing `"df-status:quote"`.
- **Verification (L1):** `node --test ops/herdr/*.test.mjs`.

---

## 2. Cutover, Live Deploy & Verification (`D-116`, `D-118`, `W2A2-R1-05`, `W2A2-R1-06`, `W2A2-R1-07`)

1. Execute the serialized chain `W2A2-01` → `W2A2-02` → `W2A2-03a` → `W2A2-03b` where every ticket starts from its predecessor's promoted `ff-only` SHA, earns green L1 + independent cross-family blind `5A+5B APPROVE` + `0` hygiene hits on the exact promoted SHA (no unreviewed rebase!).
2. Run full candidate gates on the final promoted SHA: `dfc hygiene-check` (`0 hits`), `node --test ops/herdr/*.test.mjs`, `cd v3 && make check`, Linux `-tags=bwrap ./internal/runtime/...` (`0 SKIP`), `go test -tags=herdr -c -o /dev/null ./internal/runtime/...`.
3. Backup current `~/.local/bin/dfc`, `~/.agents/bin/pi-runner`, and `~/.config/df3/fleet-prod.yaml`; build & atomically install `dfc`, `pi-runner`, and regenerated validated `~/.config/df3/fleet-prod.yaml`; restart `df3-*`; verify:
   - `4/4` services `active` with exact `/proc/<MainPID>/exe` SHA-256 match,
   - `/healthz` (`{"ok":true}`) and authenticated `/api/state` (`HTTP 200`),
   - `~/.config/df3/fleet-prod.yaml` active seats (`5` enabled including `agy/gemini-helium`, `2` parked) and roles (`Neon` strictly `teamlead` + `arbiter`).
4. **Live Installed-Runner `bwrap-ro` Sandbox Probe (`W2A2-R1-06`):**
   - Preflight `--dry-run` with explicit absolute `--cwd` and canonical `AGENT_CATALOG_ROOT`.
   - Real installed-runner `bwrap-ro` probe (`PI_BIN` probe script with canonical `AGENT_CATALOG_ROOT` and valid `--cwd`) verifying all 3 mounted checklists under `/tmp/sandbox-home/.agents/skills/{review/SKILL.md,spec-review/vendor/skills/engineering/spec-review/references/reviewer.md,code-quality/SKILL.md}` are readable AND write attempts fail with `EROFS`!
5. **Live `opencode-usage.json` Feed Check (`W2A2-R1-05`):**
   - Inspect `~/.local/state/darkfactory/opencode-usage.json` (`<= 5m` fresh, complete `rolling`/`weekly`/`monthly`). If present and fresh, verify `book.db` `subscription:pi/deepseek-v4.1-flash` matches `min(rolling, weekly, monthly)`. If not yet synced from `cloud-hub`, verify `probe:pi = QUOTA_UNAVAILABLE` (fail-closed) and report `AWAITING_LIVE_OPENCODE_USAGE_FEED` honestly!
6. **Live Laptop Deploy (`D-118`):** Deploy updated `ops/herdr/app` to online `laptop` via `deploy-herdr.mjs --apply --df-web-url ...` (and `pi-gemini-ultra-telemetry.mjs` on `cloud-worker`), confirming zero `../` imports, `df-status.quote`, and `gemini-helium` telemetry live.
7. Push verified `main` to `github/main` (`D-116`), then immediately proceed to **Wave B** (Disjoint-`AllowedPaths` Merge Queue + mechanical auto-rebase + `slots: 4` + worktree GC + mandatory live parallel proof).
