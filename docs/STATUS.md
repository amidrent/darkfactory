# Darkfactory Status (`v3` Go Baseline — December 2026)

> **Source of truth:** `main` (`v3/` Go kernel, unified `dfc` binary, append-only `book.db` SQLite WAL ledger, Herdr Core `hc` / `hc-space`). Legacy v2 Node.js controller modules are retired — see [DEPRECATED.md](DEPRECATED.md).
>
> **Status tags:** `[LIVE]` = deployed and verified against real services and `book.db`; `[CODE ONLY]` = implemented and tested in `main`, not yet enabled or cut over live; `[PLANNED]` = tracked next work, not yet implemented.

---

## Production Snapshot (December 21, 2026)

- **Go kernel (`v3/`):** `26` Go packages, `29,858` non-test LOC, `51,076` test LOC (`495` `Test*` functions).
- **Web v2 + PWA (`v3/web/`):** `4,290` non-test TS/TSX/CSS LOC, `7` test suites (Vitest, Node model/scorecard checks, Playwright E2E).
- **Live `book.db` ledger:** `184,843` hash-chained append-only events, `10` enrolled repositories, `65` requests, `135` tasks, `64/64` green immutable `book.Proof` receipts (including external multi-repo runs).
- **Formal protocol specs (`specs/tla/`):** `6` TLA+ specs (`ControllerProtocol.tla`, `CanonDelivery.tla`, `OwnerPreview.tla`, `OwnerTwin.tla`, `RecoveryAudit.tla`, `V14Activation.tla`) + `5` mutant-catching `.cfg` checks + trace validator.

---

## Verified Subsystem Matrix

| Subsystem | Status | Verified Behavior & Evidence |
|---|---|---|
| **Unified Go Controller (`dfc` / `v3/cmd/df3`)** | `[LIVE]` | Single binary powering the portfolio daemon (`dfc run --portfolio`), Observatory (`dfc serve`), local bridge (`dfc bridge`), and host meter (`dfc meter`) under user `systemd` (live host units use `df-*` names; checked-in templates under `v3/ops/cutover/systemd/` retain `df3-*` compat names alongside the `df3 -> dfc` symlink). |
| **Hash-Chained SQLite WAL Ledger (`v3/internal/book`)** | `[LIVE]` | Append-only `book_events` with `sequential`/`immutable`/`permanent` triggers and per-row SHA-256 chain. Isolated read-only event reader (`EventsSinceContext`) preserves `OFD`/`POSIX` lock durability (`bookFDState` retirement), full genesis-to-head hash checks, and drains scans on `Book.Close()`. |
| **Fast Verified `dfc status --json` & `--project`** | `[LIVE]` | Genesis-to-head SHA-256 verification on every row with streaming fold skipping redundant telemetry/queue/lease decodes (`~2.5–3.7s` on `168k+` rows, exact byte parity) and `--project <id>` filtering. |
| **`dfc serve` Background Warmup** | `[LIVE]` | Non-blocking startup warmup of `Book.View(0)` and `Book.EventsSinceContext` bound to daemon context; first live `/api/state` responds in `<0.25s` with `0` `CLOSE-WAIT` buildup. |
| **Early Draft Hygiene (`HYGIENE_SPEC_DRAFT` / `HYGIENE_PLAN_DRAFT`)** | `[LIVE]` | Shared canonical scanner (`v3/internal/runtime/hygiene.go`) fails closed in `dfc spec-review` and `dfc enqueue` before sandbox launch or `book.db` writes on secrets, PII, binaries, bundles, or retired models. |
| **Parallel 2-Family Stage 3 `spec-review`** | `[LIVE]` | Default `--panel 2` independent cross-family review in parallel `bwrap-ro` sandboxes (`--panel 1` quick-only), per-reviewer finding provenance, `PanelDegraded` tracking, and `MaxSpecReviewRounds = 5` with owner `ROUND_CAP` reopen via `dfc decide` or 1-click UI. |
| **Built-In 1-Shot Fenced `Simplify`** | `[LIVE]` | Implemented and deployed in `v3/internal/engine/simplify.go` with lease fencing, mandatory post-simplify L1 + hygiene re-check, cold crash recovery, and automatic rollback to approved SHA on failure (`release.Green` enforces strict all-or-none receipts). |
| **Dual Blind Cross-Family L2 (`5A` + `5B` + Arbiter)** | `[LIVE]` | Parallel blind `spec_critic` (`5A`) and `critic` (`5B`) strictly excluding the worker model family, with conditional independent arbiter on exact clean Git SHA. |
| **Disjoint-`AllowedPaths` Merge Queue & Parallelism** | `[LIVE]` | Up to `4` per-project / `8` global slots, mechanical auto-rebase for disjoint `AllowedPaths`, `DiffSHA256` verification, and automatic stale worktree GC. |
| **Linux `bwrap` & Offline Docker Isolation** | `[LIVE]` | Stage 3 `spec-review` confines reviewers via controller `bwrap-ro`; `ops/bin/pi-runner` confines `pi`/`codex` workers (`bwrap-rw`) and reviewers (`bwrap-ro`) with single-provider filtered credentials, read-only pinned skills, and `COLORTERM=truecolor` passthrough (`agy` runs in isolated Herdr workspaces checked by host-side git/receipt gates); L1 tests run in pinned Docker sandbox or confined runtime. Real `-tags=bwrap` suite passes. |
| **4-Family Active Model Pool** | `[LIVE]` | Configured in `v3/ops/cutover/fleet-prod.json` across OpenAI (`codex/gpt-6.3-astra` primary feature worker), DeepSeek (`pi/deepseek-v4.1-flash` quick worker & 5A reviewer via paid OpenCode Go gated on fresh 3-window usage telemetry), Anthropic (`agy/claude-opus-5.5` 5B critic/arbiter), and Google (`agy/gemini-helium` enrolled worker/reviewer seat, `agy/gemini-4-neon` lead/fallback arbiter). |
| **Web v2 Observatory + Mobile PWA (`v3/web`)** | `[LIVE]` | Modular React 19 + Tailwind v4 SPA embedded in `dfc` (Action Inbox, Live Pipeline, Book & Scorecard), 1-click `ROUND_CAP` / `/api/decide` / `/api/answer`, strict CSP, offline app-shell `sw.js`, build-time PNG icons, verified via Playwright on `1440x900` and `390x844`. |
| **Standalone Work Items (`df-items`, M1-56)** | `[CODE ONLY — NOT ENABLED LIVE]` | Historical deployment used a separate `work-items.db`. The source entry point now refuses all commands. The [retirement runbook](DEPRECATED.md#df-items-m1-56) gates removal of both installed copies on a frozen, verified Book mapping, a drained reporter, consumer checks and an encrypted restore drill. No production retirement receipt yet. |
| **Per-Component Fleet Auto-Updater (`ops/local/df-auto-update.mjs`)** | `[LIVE]` | Per-component process guards (no global daemon false-busy), fail-closed `hc ls --json` worker check for Herdr updates/restarts, fail-closed `colab usage` (`Active assignments: 0`) + pin-file support (`auto-update-pins.json`), non-sudo user-writable base CLI updates (`uv`, `rclone`, `yt-dlp`), and legacy radar baseline migration. |
| **TLA+ / TLC Protocol Specs (`specs/tla/`)** | `[LIVE — PROTOCOL MODEL]` | 6 TLA+ specs + 5 mutant-catching configs verifying abstract controller protocol invariants (`npm run test:tla`). Models the abstract protocol rather than the Go source directly. |
| **Web v2.1 Prototype Showcase (DAG Graph, Charts, 4 Palettes)** | `[CODE ONLY]` | Audited interactive prototype in isolated branch (topological pipeline DAG, custom SVG analytics charts, 4 calibrated Light/Dark palettes, custom controls, TWA APK + fail-closed Cloudflare Access JWT blueprint) awaiting owner sign-off before production cutover. |
| **TLA+ v3 Model Refresh + Go Mutation Gate (`W2-B`)** | `[PLANNED]` | Update `specs/tla/` directly to v3 Go controller state transitions and add deterministic Go mutation checks (`dfc mutate-check`) into `make check`. |
| **Nightly Analyzer & Weekly Doctor (`W2-A`)** | `[PLANNED]` | Automated failure/rework pattern analysis over `book.db` with owner-approved improvement proposals. |

---

## Verification Scope & Commands

- **`cd v3 && go vet ./... && go test -race -count=1 ./...`** — deterministic Go unit and race-detector suite across all 26 packages.
- **`cd v3 && go test -race -count=1 -tags=bwrap ./internal/runtime/...`** — real Linux bubblewrap confinement and git-receipt tests.
- **`cd v3 && make check`** — full Go build + embedded frontend + Vitest + Node checks + Playwright E2E + CLI smoke suite.
- **`node --test ops/local/df-auto-update.test.mjs ops/tool-capability-radar.test.mjs ops/tool-radar-store.test.mjs ops/df-release-radar.test.mjs`** — fleet updater and radar regression suites (`165` tests).
- **`node --test ops/herdr/*.test.mjs`** — Herdr desktop mod and deployment gate tests.
- **`bash -n v3/ops/cutover/items-retire.sh && (cd v3 && go test -race -count=1 ./cmd/df-items ./internal/workitems ./ops/cutover)`** — offline retirement tests, not authority to change installations. D-118 still needs the actual mapped count, Book-only circuit, no failed callers and absence of legacy writers/triggers after restart and a timer cycle.
- **`npm run test:tla`** — TLA+/TLC model checking and 5 mutant-catching invariant checks (requires `TLA_TOOLS_JAR`).

---

## Operational Boundaries

- Building or running tests never mutates live `book.db`, systemd services, or remote repositories.
- Production ledgers, credentials, worktrees, and session logs remain outside Git.
- Local acceptance (`book.Proof`), fast-forward integration, and external `git push` are explicitly separated; strictly private repositories remain hard-blocked from push in `v3/internal/release`.
- Legacy v2 modules and historical documents are cataloged in [DEPRECATED.md](DEPRECATED.md) and are not operational guides for `v3`.
