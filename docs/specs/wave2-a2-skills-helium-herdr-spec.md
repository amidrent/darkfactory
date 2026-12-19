# Spec: Wave A-2 (`W2A2`) — Stage 3/5 Skills & Cap-3 (`D-142`), `Gemini Helium` (`D-145`), `ops/herdr 0.1.21` Self-Contained Mods & `D-146` Backlog

- **Project:** `darkfactory` (`~/projects/darkfactory`)
- **Profile:** `feature` (3 file-disjoint tickets: `W2A2-01`, `W2A2-02`, `W2A2-03` — zero overlapping `AllowedPaths`, runnable in parallel!)
- **Owner Decisions:**
  - `D-142`: Inject single-catalog SDLC review skills (`spec-review/references/reviewer.md`, `review/references/{behavior.md,tests-and-standards.md}`, `code-quality/SKILL.md`) into `dfc` Stage 3 & Stage 5 prompts, mount verified RO catalog skills in `ops/bin/pi-runner` for BOTH `bwrap-ro` AND `bwrap-rw`, and enforce a **programmatic max-3-round cap** (`MaxSpecReviewRounds = 3`) in `dfc spec-review` (preventing runaway multi-round nit loops).
  - `D-145`: Adopt `gemini-helium` (`$1.50/$7.50`, ~2.5–3× lighter on `AGY Gemini 7d` than `gemini-4-neon`) as the default fast 4th-gen Google model: add `agy/google/gemini-helium` & `pi/google/gemini-helium` to `dfc` runtime `pool`, keep `agy/gemini-4-neon` strictly in `teamlead` and fallback `arbiter` in `fleet-prod.json`, enroll `agy/gemini-helium` (Lego-toggleable `enabled: true`) for `worker`, `spec_critic`, `critic`, `spec_review`, and include `gemini-helium` in `ops/herdr/pi-gemini-ultra-telemetry.mjs` & `factory-map/main.js`.
  - `herdr-app 0.1.21` One-Bug Mechanical Gate: Eliminate ALL cross-mod `../` imports across `ops/herdr/app/mods/*/` (`df-status/` and `new-menu/` become 100% self-contained), replace `df-status:quote` → `df-status.quote` in `ops/herdr/app/keys.json` and `df-menu/main.js`, enforce both invariants fail-closed in `deploy-herdr.mjs` AND `ops/herdr/herdr-df3-panel.test.mjs` (plus byte-for-byte drift tests for self-contained copies). Preserve teal `bwrap` color unchanged.
  - `D-146`: Record the Wave 2 post-Wave-A/B goal to consolidate `darkfactory/ops/bin/pi-runner`, `autoresearcher/scripts/ar-*-runner.py`, and `hc-space --sandbox` into one unified platform `bwrap+Pi` sandbox runner with declarative per-project policy in `docs/STATUS.md`.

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
     - ALSO mirror verified single-catalog review skills (`review`, `spec-review`, `code-quality`) directly from `${CATALOG_ROOT_REAL}/current/library/ops/<skill>` (independent of host `HOME`, so isolated `tmpHome` in Stage 3 still gets them!) ONLY when `realpath -e` resolves to a directory strictly inside `${CATALOG_ROOT_REAL}/releases/` (rejecting any symlink escape or path outside `${CATALOG_ROOT_REAL}/releases/`), creating symlinks at `/tmp/sandbox-home/.agents/skills/<skill>`.
  2. **`v3/internal/specreview/controller.go` (Programmatic Cap-3 + Skill-Aware Prompt):**
     - Export `const MaxSpecReviewRounds = 3`.
     - Enforce the programmatic round cap in `ResolveCaseRound` (and re-check inside `Run`'s atomic `cfg.Book.Change` transaction):
       - Rounds `1..3` proceed normally (`latestSame.Round < MaxSpecReviewRounds`).
       - If `latestSame.Round >= MaxSpecReviewRounds` and `latestSame.Status != "pass"`:
         - Allow **at most one** post-decision sign-off round (`Round == MaxSpecReviewRounds + 1`, i.e., Round 4) **ONLY** when `latestSame.Round == MaxSpecReviewRounds` AND `latestSame` has `>= 1` open/still_open finding AND **every** open/still_open finding in `latestSame` carries `ResolutionMarker == "User decision needed"` AND **every** such finding has an active, unrevoked, unexpired owner `book.Decision` (`Actor == "owner"`, `Kind == "spec_finding"`, matching `Project`, `CaseID`, `Ref`) in `s.Decisions` at `now`!
         - Otherwise fail closed with `fault.New("SPEC_REVIEW_ROUND_CAP", ...)` (blocking infinite technical/nit revision loops at Round 3, and NEVER allowing Round 5+!).
       - Note: `ResolveCaseRound(s, project, cleanSpec, reqCaseID, reqPrevID)` can take `now` or call a helper `ResolveCaseRoundAt(s, project, cleanSpec, reqCaseID, reqPrevID, now)` so existing `ResolveCaseRound` callers keep exact compatibility (defaulting `now = time.Now().UnixMilli()`) while `Run` and deterministic tests pass `now`.
     - Update `BuildReviewPrompt(pkt, plan, ownerDecisions)` (and optional `reviewerDocPath` / `BuildReviewPromptWithSkill`):
       - Mandate reading the mounted `spec-review` checklist (`reviewer.md` at the exact mounted path when available, or `~/.agents/skills/spec-review/vendor/skills/engineering/spec-review/references/reviewer.md`) BEFORE issuing a verdict.
       - State the calibrated rules explicitly: 5 defect categories, concrete counterexamples, resolution markers (`Author fix` / `Restore agreement` / `User decision needed` / `Verify fact`), **P2 nits NEVER block `status: "pass"`**.
       - On `plan.Round == 2`: delta review on prior open findings + any new P0/P1 introduced by the revision.
       - On `plan.Round >= MaxSpecReviewRounds`: final convergence round — return `pass` if zero concrete P0/P1 remain, or emit `ResolutionMarker: "User decision needed"` for any unresolved product/scope conflict.
  3. **`v3/internal/specreview/sandbox.go` (Mount `reviewer.md` RO + Export `AGENT_CATALOG_ROOT`):**
     - Add optional `StagedReviewerDoc string` field on `SandboxSpec` and helper `ResolveCatalogReviewerDoc(catalogRoot string) string` that locates `<catalogRoot>/current/library/ops/spec-review/vendor/skills/engineering/spec-review/references/reviewer.md` ONLY when `<catalogRoot>` is a real non-symlink directory and the resolved `filepath.EvalSymlinks` regular file path lies strictly inside `<catalogRoot>/releases/` (returning `""` fail-safe if absent or escaping!).
     - In `BuildSandboxArgv`: when `spec.StagedReviewerDoc != ""`, validate it is a clean regular file (rejecting symlinks/sensitive host paths) and mount it read-only via `--ro-bind-extra` (for `pi-runner --sandbox bwrap-ro`) AND `--ro-bind <path> <path>` (for controller minimal-mount `bwrap` used by `agy`/`devin`/fallback `pi`).
     - In `HerdrExecutor.Execute`: resolve host `AGENT_CATALOG_ROOT` (checking `os.Getenv("AGENT_CATALOG_ROOT")` else `$HOME/.local/share/agent-catalog`, non-symlink dir), export `env["AGENT_CATALOG_ROOT"]` when valid so `pi-runner --sandbox bwrap-ro` mounts `/tmp/sandbox-home/.agents/skills/{review,spec-review,code-quality}`, resolve `StagedReviewerDoc`, pass it into `SandboxSpec`, and prepend its exact read-only path in `promptWithPaths` when present!
  4. **`v3/internal/runtime/cli.go` (Stage 5 Skill Checklist Prompts):**
     - In `newLaunch`:
       - `case "spec_critic":` explicitly instruct reading `~/.agents/skills/review/SKILL.md` and `review/vendor/skills/engineering/review/references/behavior.md` (when mounted under `~/.agents/skills/` or `$AGENT_CATALOG_ROOT/current/library/ops/`) before issuing a verdict, and state that P2 nits NEVER block `APPROVE`.
       - `default:` (`critic` / `arbiter`): explicitly instruct reading `~/.agents/skills/review/vendor/skills/engineering/review/references/tests-and-standards.md` and `~/.agents/skills/code-quality/SKILL.md` (when mounted) before issuing a verdict, and state that P2 nits NEVER block `APPROVE`.
  5. **Tests (`specreview_test.go`, `cli_test.go`, `bwrap_linux_test.go`):**
     - `specreview_test.go`: Round 1..3 allowed; Round 4 with technical/Author-fix open findings blocked (`SPEC_REVIEW_ROUND_CAP`); Round 4 with `User decision needed` + missing/revoked/expired owner decision blocked (`SPEC_REVIEW_ROUND_CAP`); Round 4 with `User decision needed` + valid active owner decision allowed; Round 5 ALWAYS blocked (`SPEC_REVIEW_ROUND_CAP`); `BuildReviewPrompt` includes checklist & convergence rules for R1/R2/R3; `ResolveCatalogReviewerDoc` accepts verified release file and rejects symlink escape; `BuildSandboxArgv` mounts `StagedReviewerDoc` RO for both `pi-runner` and `agy` controller `bwrap`; `HerdrExecutor.Execute` exports `AGENT_CATALOG_ROOT` and stages `StagedReviewerDoc`.
     - `cli_test.go`: assert Stage 5 `spec_critic`, `critic`, and `arbiter` prompts reference the respective review/code-quality checklists and P2 non-blocking rule.
     - `bwrap_linux_test.go`: real Linux `bwrap-ro` AND `bwrap-rw` tests proving `/tmp/sandbox-home/.agents/skills/{review,spec-review,code-quality}` are mounted read-only (readable, write fails EROFS, symlink escape outside `CATALOG_ROOT_REAL/releases/` rejected).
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
     - Add `{"agy", "google", "gemini-helium"}` and `{"pi", "google", "gemini-helium"}` to `pool` (keeping all existing seats).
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
     - Add a concise Wave 2 backlog note recording `D-146`: after Wave A & Wave B are `[LIVE VERIFIED]`, consolidate `darkfactory/ops/bin/pi-runner`, `autoresearcher/scripts/ar-*-runner.py`, and `hc-space --sandbox` into a single unified platform `bwrap+Pi` sandbox runner accepting declarative per-project sandbox policies (RO/RW mounts, bash/network disable, domain sockets/extensions).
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
     - Preserve the teal `bwrap` color untouched!
  2. **Mod Command Dot-Notation (`df-status.quote`):**
     - Replace `"df-status:quote"` with `"df-status.quote"` in `ops/herdr/app/keys.json` (`alt-q`, `alt-c`) and `ops/herdr/app/mods/df-menu/main.js` (`QUOTE_COMMAND`).
  3. **`gemini-helium` in Pi Gemini Ultra Telemetry (`D-145`):**
     - Add `'gemini-helium'` to `PILOT_MODELS` in `ops/herdr/pi-gemini-ultra-telemetry.mjs` (alongside `'gemini-4-neon'`, `'gemini-4-carbon'`, `'gemini-4-hydrogen'`, `'gemini-3.5-flash-lite'`).
     - Add `"gemini-helium"` to `PI_ULTRA_MODELS` in `ops/herdr/app/mods/factory-map/main.js`.
  4. **One-Bug Mechanical Gate (`deploy-herdr.mjs` + `ops/herdr/*.test.mjs`):**
     - In `ops/herdr/deploy-herdr.mjs` (`planAppDeploy` / `validateRenderedContent`): fail closed on:
       1. Any `.js`/`.mjs` file under `mods/<modName>/` containing a cross-mod parent relative import (`/(?:from\s+|import\s*\(\s*)["']\.\.\//`), throwing `mod_parent_import:<name>`.
       2. Any command in `keys.json` using `<modDir>:<cmd>` syntax where `<modDir>` matches a mod directory under `mods/` (e.g. `df-status:quote` — while preserving built-in Herdr parameterized commands like `space.select:1`, `pane.go:left`, `layout.toggle:sidebar`, `mod.open:picker`, `send:...`), throwing `mod_colon_command:<action>`.
     - In `ops/herdr/herdr-df3-panel.test.mjs`:
       - Expand the static hygiene check to ALL `.js`/`.mjs` files under `ops/herdr/app/mods/*/` asserting ZERO `../` imports (static `from` AND dynamic `import()`).
       - Assert byte-for-byte parity between each self-contained helper copy and its canonical source (`df-status/{quote,df3-model,df3-view}.js`, `new-menu/roles.js`) so copies can NEVER silently drift!
       - Assert `ops/herdr/app/keys.json` contains ZERO `<modDir>:<cmd>` colon actions for any mod directory under `ops/herdr/app/mods/`.
       - Assert `planAppDeploy` rejects both a mod containing `from "../other/x.js"` AND a `keys.json` containing `"df-status:quote"`.
     - Update existing test expectations in `instant-quote.test.mjs`, `quote-comment.test.mjs`, `herdr-ops.test.mjs`, and `herdr-map-v4.test.mjs` for `df-status.quote` and `PILOT_MODELS` including `'gemini-helium'`.
- **Verification (L1):** `node --test ops/herdr/*.test.mjs`.

---

## 2. Cutover, Live Deploy & Verification (`D-116`, `D-118`)

1. All 3 file-disjoint tickets (`W2A2-01`, `W2A2-02`, `W2A2-03`) complete with green L1 + independent cross-family blind `5A+5B APPROVE` + `0` hygiene hits, then merge cleanly via `ff-only` / mechanical rebase onto `main`.
2. Full candidate gates: `dfc hygiene-check` (`0 hits`), `node --test ops/herdr/*.test.mjs`, `cd v3 && make check`, Linux `-tags=bwrap ./internal/runtime/...` (`0 SKIP`), `go test -tags=herdr -c`.
3. Backup current `dfc`, `pi-runner`, and `fleet-prod.yaml`; build & atomically install `dfc`, `pi-runner`, and regenerated validated `fleet-prod.yaml`; restart `df3-*`; verify `4/4 active`, `/proc/<MainPID>/exe` match, `/healthz`, `/api/state`, and `book.db` `enroll`!
4. Deploy updated `ops/herdr/app` to online `laptop` via `deploy-herdr.mjs --apply --df-web-url ...` (plus `pi-gemini-ultra-telemetry.mjs` on `cloud-worker`), verifying zero `../` imports, `df-status.quote`, and `gemini-helium` telemetry live (`D-118`)!
5. Push verified `main` to `github/main` (`D-116`), then immediately proceed to **Wave B** (Disjoint-`AllowedPaths` Merge Queue + auto-rebase + `slots: 4` + worktree GC + mandatory live parallel proof).
