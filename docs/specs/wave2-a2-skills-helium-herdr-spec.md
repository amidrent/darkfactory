# Spec: Wave A-2 (`W2A2`) — Stage 3/5 Skills & Cap-3 (`D-142`), `Gemini Helium` (`D-145`), `ops/herdr 0.1.21` Self-Contained Mods & `D-146` Backlog

- **Project:** `darkfactory` (`~/projects/darkfactory`)
- **Profile:** `feature` (3 file-disjoint tickets: `W2A2-01`, `W2A2-02`, `W2A2-03` — zero overlapping `AllowedPaths`, runnable in parallel!)
- **Owner Decisions:**
  - `D-142`: Inject single-catalog SDLC review skills (`spec-review/references/reviewer.md`, `review/references/{behavior.md,tests-and-standards.md}`, `code-quality/SKILL.md`) into `dfc` Stage 3 & Stage 5 prompts, mount verified RO catalog skills in `ops/bin/pi-runner` for BOTH `bwrap-ro` AND `bwrap-rw`, and enforce a **programmatic max-3-round cap** (`MaxSpecReviewRounds = 3`) in `dfc spec-review` (preventing runaway multi-round nit loops).
  - `D-145`: Adopt `gemini-helium` (`$1.50/$7.50`, ~2.5–3× lighter on `AGY Gemini 7d` than `gemini-4-neon`) as the default fast 4th-gen Google model: add `agy/google/gemini-helium` & `pi/google/gemini-helium` to `dfc` runtime `pool`, keep `agy/gemini-4-neon` strictly in `teamlead` and fallback `arbiter` in `fleet-prod.json`, enroll `agy/gemini-helium` (Lego-toggleable `enabled: true`) for `worker`, `spec_critic`, `critic`, `spec_review`, and include `gemini-helium` in `ops/herdr/pi-gemini-ultra-telemetry.mjs` & `factory-map/main.js`.
  - `herdr-app 0.1.21` One-Bug Mechanical Gate: Eliminate ALL cross-mod `../` imports across `ops/herdr/app/mods/*/` (`df-status/` and `new-menu/` become 100% self-contained), replace `df-status:quote` → `df-status.quote` in `ops/herdr/app/keys.json` and `df-menu/main.js`, enforce both invariants fail-closed in `deploy-herdr.mjs` AND `ops/herdr/herdr-df3-panel.test.mjs` (plus byte-for-byte drift tests for self-contained copies).
  - `D-146`: Record the Wave 2 post-Wave-A/B goal to consolidate `darkfactory/ops/bin/pi-runner`, `autoresearcher/scripts/ar-*-runner.py`, and `hc-space --sandbox` into one unified platform `bwrap+Pi` sandbox runner with declarative per-project policy in `docs/STATUS.md`.

---

## Pre-Review Scrub (`w2a2-sr-r1` Resolution Map)

- **`SR-W2A2-01` (Stage 5 `5B`/`arbiter` path fallback):** Added `$AGENT_CATALOG_ROOT/current/library/ops/...` fallback paths alongside `~/.agents/skills/...` in `default:` (`v3/internal/runtime/cli.go:150`) and asserted both paths in `cli_test.go`, so host/project-HOME `agy` critics can open both files directly.
- **`SR-W2A2-02` (Zero-open `revise`/`block` wedge prevention):** `ValidateFindings` (`controller.go`) now rejects `status != "pass"` when `openCount == 0` with `SPEC_REVIEW_NO_OPEN_FINDINGS`, eliminating unreachable wedged cases at/after `MaxSpecReviewRounds`.
- **`SR-W2A2-03` (Complete ESM parent-import gate regex):** Replaced narrow `from\s+` regex with `/(?:\b(?:from|import)\s*|\bimport\s*\(\s*)["'`]\.\.\//` (catching side-effect `import "../x.js"`, spaceless `from"../x.js"`, `export ... from "../x.js"`, and dynamic `import("../x.js")`) in both `deploy-herdr.mjs` and `herdr-df3-panel.test.mjs` with negative tests for both counterexamples.
- **`SR-W2A2-04` (Verified live `current` symlink):** Confirmed on `cloud-worker` that `~/.local/share/agent-catalog/current -> releases/ff146fbe379627022f7ccdef09544925fea52da5` (a real symlink into `releases/<40-hex>`). Added explicit tests in `specreview_test.go` and `bwrap_linux_test.go` verifying a non-symlink `current` directory or symlink escaping `releases/` is rejected fail-closed, and live cutover verifies mounted skills under `/tmp/sandbox-home/.agents/skills/`.
- **P2 clarifications:** Appended new `gemini-helium` seats at the **end** of `pool` in `policy.go` (preserving `pool[1]` in `runtime_test.go`); canonicalize `AGENT_CATALOG_ROOT` before export; clarified checklist markers (`Restore agreement | User decision needed | Verify fact`, plus local `Author fix` for mechanical technical findings); clarified R3 `pass` closes the case (allowing a fresh `CaseID`); used `docs/STATUS.md` canonical `[LIVE]` tag and concrete cutover verification commands.

---

## 1. Ticket Specifications (100% File-Disjoint)

### Ticket 1: `W2A2-01` — Stage 3/5 Review Skills, `bwrap-ro` Catalog Skill Mounts & Programmatic Cap-3 in `dfc spec-review` (`D-142`)
- **Allowed Paths (4 primary source files + 3 test files):**
  - `v3/internal/specreview/controller.go`
  - `v3/internal/specreview/sandbox.go`
  - `v3/internal/runtime/cli.go`
  - `ops/bin/pi-runner`
  - `v3/internal/specreview/specreview_test.go`
  - `v3/internal/runtime/cli_test.go`
  - `v3/internal/runtime/bwrap_linux_test.go`
- **Requirements:**
  1. **`ops/bin/pi-runner` (RO skills in BOTH `bwrap-ro` AND `bwrap-rw`):**
     - Remove the `if [ "${SANDBOX_MODE}" = "bwrap-rw" ]` restriction at lines 1848–1862 so verified catalog skills are mirrored into `/tmp/sandbox-home/.agents/skills/` for **BOTH `bwrap-ro` AND `bwrap-rw`**.
     - Keep mounting `${CATALOG_ROOT_REAL}` read-only (`add_ro_bind "${CATALOG_ROOT_REAL}" "${CATALOG_ROOT_REAL}"`) and mirroring verified host active routers (`catalog-router`, `design-router`, `sdlc-router`) from `${HOME}/.agents/skills/<name>` when symlink realpath resolves strictly inside `${CATALOG_ROOT_REAL}/releases/`.
     - ALSO mirror verified single-catalog review skills (`review`, `spec-review`, `code-quality`) directly from `${CATALOG_ROOT_REAL}/current/library/ops/<skill>` (independent of host `HOME`, so isolated `tmpHome` in Stage 3 still gets them; verified on host that `current -> releases/<40-hex>` is a symlink into `releases/`) ONLY when `${CATALOG_ROOT_REAL}/current` is a symlink (`-L`) and `realpath -e` of the skill directory resolves strictly inside `${CATALOG_ROOT_REAL}/releases/` (rejecting any non-symlink `current` directory, symlink escape, or path outside `${CATALOG_ROOT_REAL}/releases/`), creating symlinks at `/tmp/sandbox-home/.agents/skills/<skill>`.
  2. **`v3/internal/specreview/controller.go` (Programmatic Cap-3 + Zero-Open Guard + Skill-Aware Prompt):**
     - Export `const MaxSpecReviewRounds = 3`.
     - In `ValidateFindings` (`SR-W2A2-02`): alongside the existing `openCount > 0 && out.Status == "pass"` rejection, reject `openCount == 0 && out.Status != "pass"` with `fault.New("SPEC_REVIEW_NO_OPEN_FINDINGS", "Non-pass spec review verdict requires at least one open or still_open finding")` so a zero-open `revise`/`block` verdict can NEVER be committed or wedge a case at Round 3/4.
     - Enforce the programmatic round cap in `ResolveCaseRound` / `ResolveCaseRoundAt` (and re-check inside `Run`'s atomic `cfg.Book.Change` transaction):
       - Rounds `1..3` proceed normally (`latestSame.Round < MaxSpecReviewRounds`).
       - If `latestSame.Round >= MaxSpecReviewRounds`:
         - If `latestSame.Status == "pass"`: fail closed with `SPEC_REVIEW_ROUND_CAP` on the same `CaseID` (the case is already closed as `pass`; a future re-review uses a fresh `CaseID`, which `SPEC_REVIEW_OPEN_CASE_EXISTS` permits when status is `pass`).
         - If `latestSame.Status != "pass"`: allow **at most one** post-decision sign-off round (`Round == MaxSpecReviewRounds + 1`, i.e., Round 4) **ONLY** when `latestSame.Round == MaxSpecReviewRounds` AND `latestSame` has `>= 1` open/still_open finding AND **every** open/still_open finding in `latestSame` carries `ResolutionMarker == "User decision needed"` AND **every** such finding has an active, unrevoked, unexpired owner `book.Decision` (`Actor == "owner"`, `Kind == "spec_finding"`, matching `Project`, `CaseID`, `Ref`) in `s.Decisions` at `now`!
         - Otherwise fail closed with `fault.New("SPEC_REVIEW_ROUND_CAP", ...)` (blocking infinite technical/nit revision loops at Round 3, and NEVER allowing Round 5+!).
       - Keep `ResolveCaseRound(s, project, cleanSpec, reqCaseID, reqPrevID)` backward-compatible (delegating to `ResolveCaseRoundAt(..., time.Now().UnixMilli())`) while `Run` and deterministic tests call `ResolveCaseRoundAt(..., now)`.
     - Update `BuildReviewPrompt(pkt, plan, ownerDecisions)` (and optional `BuildReviewPromptWithSkill` / `reviewerDocPath`):
       - Mandate reading the mounted `spec-review` checklist (`reviewer.md` at the exact mounted path when available, or `~/.agents/skills/spec-review/vendor/skills/engineering/spec-review/references/reviewer.md` / `$AGENT_CATALOG_ROOT/current/library/ops/spec-review/vendor/skills/engineering/spec-review/references/reviewer.md`) BEFORE issuing a verdict.
       - State the calibrated rules explicitly: 5 defect categories, concrete counterexamples, checklist resolution markers (`Restore agreement` | `User decision needed` | `Verify fact`, plus local convention `Author fix` for concrete technical defects), **P2 nits NEVER block `status: "pass"`**.
       - On `plan.Round == 2`: delta review on prior open findings + any new P0/P1 introduced by the revision.
       - On `plan.Round >= MaxSpecReviewRounds`: final convergence round — return `pass` if zero concrete P0/P1 remain, or emit `ResolutionMarker: "User decision needed"` for any unresolved product/scope conflict.
  3. **`v3/internal/specreview/sandbox.go` (Mount `reviewer.md` RO + Export Canonical `AGENT_CATALOG_ROOT`):**
     - Add optional `StagedReviewerDoc string` field on `SandboxSpec` and helper `ResolveCatalogReviewerDoc(catalogRoot string) string` that locates `<catalogRoot>/current/library/ops/spec-review/vendor/skills/engineering/spec-review/references/reviewer.md` ONLY when `<catalogRoot>` is a real non-symlink directory, `<catalogRoot>/current` is a symlink (`os.Lstat` `ModeSymlink != 0`), and the resolved `filepath.EvalSymlinks` regular file path lies strictly inside `<canonicalCatalogRoot>/releases/` (returning `""` fail-safe if absent, non-symlink `current`, or escaping!).
     - In `BuildSandboxArgv`: when `spec.StagedReviewerDoc != ""`, validate it is a clean regular file (rejecting symlinks/sensitive host paths) and mount it read-only via `--ro-bind-extra` (for `pi-runner --sandbox bwrap-ro`) AND `--ro-bind <path> <path>` (for controller minimal-mount `bwrap` used by `agy`/`devin`/fallback `pi`).
     - In `HerdrExecutor.Execute`: resolve and **canonicalize** (`filepath.EvalSymlinks` + `filepath.Clean`) host `AGENT_CATALOG_ROOT` (checking `os.Getenv("AGENT_CATALOG_ROOT")` else `$HOME/.local/share/agent-catalog`, non-symlink dir), export canonical `env["AGENT_CATALOG_ROOT"]` when valid so `pi-runner --sandbox bwrap-ro` (lines 510–517) accepts it and mounts `/tmp/sandbox-home/.agents/skills/{review,spec-review,code-quality}`, resolve `StagedReviewerDoc`, pass it into `SandboxSpec`, and prepend its exact read-only path in `promptWithPaths` when present!
  4. **`v3/internal/runtime/cli.go` (Stage 5 Skill Checklist Prompts, `SR-W2A2-01`):**
     - In `newLaunch`:
       - `case "spec_critic":` explicitly instruct reading `~/.agents/skills/review/SKILL.md` and `~/.agents/skills/review/vendor/skills/engineering/review/references/behavior.md` (or `$AGENT_CATALOG_ROOT/current/library/ops/review/SKILL.md` and `$AGENT_CATALOG_ROOT/current/library/ops/review/vendor/skills/engineering/review/references/behavior.md`) before issuing a verdict, and state that P2 nits NEVER block `APPROVE`.
       - `default:` (`critic` / `arbiter`): explicitly instruct reading `~/.agents/skills/review/vendor/skills/engineering/review/references/tests-and-standards.md` and `~/.agents/skills/code-quality/SKILL.md` (or `$AGENT_CATALOG_ROOT/current/library/ops/review/vendor/skills/engineering/review/references/tests-and-standards.md` and `$AGENT_CATALOG_ROOT/current/library/ops/code-quality/SKILL.md`) before issuing a verdict, and state that P2 nits NEVER block `APPROVE`.
  5. **Tests (`specreview_test.go`, `cli_test.go`, `bwrap_linux_test.go`):**
     - `specreview_test.go`: Round 1..3 allowed; zero-open `revise`/`block` rejected with `SPEC_REVIEW_NO_OPEN_FINDINGS` (`SR-W2A2-02`); Round 4 with technical/Author-fix open findings or after R3 `pass` blocked (`SPEC_REVIEW_ROUND_CAP`); Round 4 with `User decision needed` + missing/revoked/expired owner decision blocked (`SPEC_REVIEW_ROUND_CAP`); Round 4 with `User decision needed` + valid active owner decision allowed; Round 5 ALWAYS blocked (`SPEC_REVIEW_ROUND_CAP`); `BuildReviewPrompt` includes checklist & convergence rules for R1/R2/R3; `ResolveCatalogReviewerDoc` accepts verified `current -> releases/<sha>` file and rejects non-symlink `current` dir and symlink escape; `BuildSandboxArgv` mounts `StagedReviewerDoc` RO for both `pi-runner` and `agy` controller `bwrap`; `HerdrExecutor.Execute` exports canonical `AGENT_CATALOG_ROOT` and stages `StagedReviewerDoc`.
     - `cli_test.go`: assert Stage 5 `spec_critic`, `critic`, and `arbiter` prompts include BOTH `~/.agents/skills/...` AND `$AGENT_CATALOG_ROOT/current/library/ops/...` checklist paths (`SR-W2A2-01`) plus the P2 non-blocking rule.
     - `bwrap_linux_test.go`: real Linux `bwrap-ro` AND `bwrap-rw` tests proving `/tmp/sandbox-home/.agents/skills/{review,spec-review,code-quality}` are mounted read-only (readable, write fails EROFS, non-symlink `current` dir and symlink escape outside `CATALOG_ROOT_REAL/releases/` rejected).
- **Verification (L1):** `cd v3 && go vet ./... && go test -race -count=1 ./internal/specreview/... ./internal/runtime/...` + Linux `-tags=bwrap ./internal/runtime/...` (`0 SKIP`).

---

### Ticket 2: `W2A2-02` — Adopt `Gemini Helium` (`D-145`) in `dfc` & `fleet-prod.json` + Record `D-146` Wave 2 Backlog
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
     - **Append** `{"agy", "google", "gemini-helium"}` and `{"pi", "google", "gemini-helium"}` **at the end of `pool`** (so existing positional indexes such as `pool[1]` in `runtime_test.go` remain unchanged!).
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
     - Add a concise Wave 2 backlog note (using `docs/STATUS.md`'s canonical `[LIVE]` / `[CODE ONLY]` conventions) recording `D-146`: after Wave A & Wave B are `[LIVE]`, consolidate `darkfactory/ops/bin/pi-runner`, `autoresearcher/scripts/ar-*-runner.py`, and `hc-space --sandbox` into a single unified platform `bwrap+Pi` sandbox runner accepting declarative per-project sandbox policies (RO/RW mounts, bash/network disable, domain sockets/extensions).
  4. **Tests (`persist_test.go`, `portfolio_test.go`, `cutover_test.go`, `quota_test.go`):**
     - `persist_test.go`: verify `Valid`, `MatchesRoleEntry`, `Eligible`, `AgyCLIModel`, `AgyCLIEffort`, and `PiModelSpec` for `agy/google/gemini-helium` and `pi/google/gemini-helium`.
     - `portfolio_test.go`, `cutover_test.go`, `quota_test.go`: update active fleet assertions for the 5 enabled seats (`agy/claude-opus-5.5`, `agy/gemini-4-neon`, `codex/gpt-6.3-astra`, `pi/deepseek-v4.1-flash`, `agy/gemini-helium`) + 2 parked seats (`v4-pro`, `devin/swe-2.1`), verify Neon is strictly in `teamlead` + `arbiter`, verify `agy/gemini-helium` is in `worker`/`spec_critic`/`critic`/`spec_review`, and test 1-line Lego disable/enable on `agy/gemini-helium`!
- **Verification (L1):** `cd v3 && go vet ./... && go test -race -count=1 ./internal/runtime/... ./internal/engine/... ./cmd/df3/...`.

---

### Ticket 3: `W2A2-03` — `ops/herdr 0.1.21` Self-Contained Mods, `df-status.quote`, Mechanical Gate & `gemini-helium` Telemetry (`D-145`)
- **Allowed Paths (`ops/herdr/` only — 100% disjoint from `v3/`!):**
  - `ops/herdr/app/mods/df-status/main.js`
  - `ops/herdr/app/mods/df-status/quote.js`
  - `ops/herdr/app/mods/df-status/df3-model.js`
  - `ops/herdr/app/mods/df-status/df3-view.js`
  - `ops/herdr/app/mods/new-menu/main.js`
  - `ops/herdr/app/mods/new-menu/roles.js`
  - `ops/herdr/app/keys.json`
  - `ops/herdr/app/mods/df-menu/main.js`
  - `ops/herdr/pi-gemini-ultra-telemetry.mjs`
  - `ops/herdr/app/mods/factory-map/main.js`
  - `ops/herdr/deploy-herdr.mjs`
  - `ops/herdr/herdr-df3-panel.test.mjs`
  - `ops/herdr/herdr-ops.test.mjs`
  - `ops/herdr/instant-quote.test.mjs`
  - `ops/herdr/quote-comment.test.mjs`
  - `ops/herdr/herdr-map-v4.test.mjs`
- **Requirements:**
  1. **Self-Contained Mods (Zero Cross-Mod `../` Imports for `herdr-app 0.1.21`):**
     - Copy canonical helpers into each consuming mod directory so every mod is 100% self-contained:
       - `ops/herdr/app/mods/df-status/quote.js` (exact copy of `ops/herdr/app/mods/df-menu/quote.js`)
       - `ops/herdr/app/mods/df-status/df3-model.js` (exact copy of `ops/herdr/app/mods/factory-map/df3-model.js`)
       - `ops/herdr/app/mods/df-status/df3-view.js` (exact copy of `ops/herdr/app/mods/factory-map/df3-view.js`)
       - `ops/herdr/app/mods/new-menu/roles.js` (exact copy of `ops/herdr/app/mods/spaces/roles.js`)
     - Update `ops/herdr/app/mods/df-status/main.js` to import from `./quote.js`, `./df3-model.js`, `./df3-view.js` (ZERO `../` imports!).
     - Update `ops/herdr/app/mods/new-menu/main.js` to import from `./roles.js` (ZERO `../` imports!).
  2. **Mod Command Dot-Notation (`df-status.quote`):**
     - Replace `"df-status:quote"` with `"df-status.quote"` in `ops/herdr/app/keys.json` (`alt-q`, `alt-c`) and `ops/herdr/app/mods/df-menu/main.js` (`QUOTE_COMMAND`).
  3. **`gemini-helium` in Pi Gemini Ultra Telemetry (`D-145`):**
     - Add `'gemini-helium'` to `PILOT_MODELS` in `ops/herdr/pi-gemini-ultra-telemetry.mjs` (alongside `'gemini-4-neon'`, `'gemini-4-carbon'`, `'gemini-4-hydrogen'`, `'gemini-3.5-flash-lite'`).
     - Add `"gemini-helium"` to `PI_ULTRA_MODELS` in `ops/herdr/app/mods/factory-map/main.js`.
  4. **One-Bug Mechanical Gate (`deploy-herdr.mjs` + `ops/herdr/*.test.mjs`, `SR-W2A2-03`):**
     - In `ops/herdr/deploy-herdr.mjs` (`planAppDeploy` / `validateRenderedContent`): fail closed on:
       1. Any `.js`/`.mjs` file under `mods/<modName>/` containing ANY cross-mod parent relative ESM specifier matching `/(?:\b(?:from|import)\s*|\bimport\s*\(\s*)["'`]\.\.\//` (catching `import "../x.js"`, `import{a}from"../x.js"`, `export ... from "../x.js"`, and dynamic `import("../x.js")`), throwing `mod_parent_import:<name>`.
       2. Any command in `keys.json` using `<modDir>:<cmd>` syntax where `<modDir>` matches a mod directory under `mods/` (e.g. `df-status:quote` — while preserving built-in Herdr parameterized commands like `space.select:1`, `pane.go:left`, `layout.toggle:sidebar`, `mod.open:picker`, `send:...`), throwing `mod_colon_command:<action>`.
     - In `ops/herdr/herdr-df3-panel.test.mjs`:
       - Expand the static hygiene check to ALL `.js`/`.mjs` files under `ops/herdr/app/mods/*/` asserting ZERO parent relative ESM specifiers (`/(?:\b(?:from|import)\s*|\bimport\s*\(\s*)["'`]\.\.\//`).
       - Assert byte-for-byte parity between each self-contained helper copy and its canonical source (`df-status/{quote,df3-model,df3-view}.js`, `new-menu/roles.js`) so copies can NEVER silently drift!
       - Assert `ops/herdr/app/keys.json` contains ZERO `<modDir>:<cmd>` colon actions for any mod directory under `ops/herdr/app/mods/`.
       - Assert `planAppDeploy` rejects: (a) `from "../other/x.js"`, (b) side-effect `import "../df-menu/quote.js";`, (c) spaceless `import{quoteSelectionIntoTerminal}from"../df-menu/quote.js";`, AND (d) `keys.json` containing `"df-status:quote"`.
     - Update existing test expectations in `instant-quote.test.mjs`, `quote-comment.test.mjs`, `herdr-ops.test.mjs`, and `herdr-map-v4.test.mjs` for `df-status.quote` and `PILOT_MODELS` including `'gemini-helium'`.
- **Verification (L1):** `node --test ops/herdr/*.test.mjs`.

---

## 2. Cutover, Live Deploy & Verification (`D-116`, `D-118`)

1. All 3 file-disjoint tickets (`W2A2-01`, `W2A2-02`, `W2A2-03`) complete with green L1 + independent cross-family blind `5A+5B APPROVE` + `0` hygiene hits, then merge cleanly via `ff-only` / mechanical rebase onto `main`.
2. Full candidate gates: `dfc hygiene-check` (`0 hits`), `node --test ops/herdr/*.test.mjs`, `cd v3 && make check`, Linux `-tags=bwrap ./internal/runtime/...` (`0 SKIP`), `go test -tags=herdr -c`.
3. Backup current `dfc`, `pi-runner`, and `fleet-prod.yaml`; build & atomically install `dfc`, `pi-runner`, and regenerated validated `fleet-prod.yaml`; restart `df3-*`; verify `4/4 active`, `/proc/<MainPID>/exe` match, `/healthz` (`{"ok":true}`), authenticated `/api/state` (`HTTP 200`), `~/.config/df3/fleet-prod.yaml` active seats & roles (`5` enabled seats including `agy/gemini-helium`), AND a live `pi-runner --sandbox bwrap-ro --dry-run` check verifying `/tmp/sandbox-home/.agents/skills/{review,spec-review,code-quality}` RO mounts!
4. Deploy updated `ops/herdr/app` to online `laptop` via `deploy-herdr.mjs --apply --df-web-url ...` (plus `pi-gemini-ultra-telemetry.mjs` on `cloud-worker`), verifying zero `../` imports, `df-status.quote`, and `gemini-helium` telemetry live (`D-118`)!
5. Push verified `main` to `github/main` (`D-116`), then immediately proceed to **Wave B** (Disjoint-`AllowedPaths` Merge Queue + auto-rebase + `slots: 4` + worktree GC + mandatory live parallel proof).
