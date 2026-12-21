# Darkfactory

**Darkfactory** is an autonomous software engineering factory built around a single-binary Go controller (**`dfc`**), a cryptographically hash-chained SQLite WAL fact ledger (**`book.db`**), and isolated interactive agent workers managed via **Herdr Core (`hc` / `hc-space`)** inside dedicated `git worktree` sandboxes.

Every non-trivial change moves through a deterministic **6-stage SDLC** backed by exact Git SHA attestation, hard `AllowedPaths` scope fencing, offline L1 sandboxes (`bwrap` / Docker), parallel 2-family blind specification review, dual blind cross-family L2 code review, a fenced 1-shot `Simplify` pass, and an immutable `book.Proof` receipt before integration.

See [docs/STATUS.md](docs/STATUS.md) for current subsystem maturity and [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the package-level blueprint.

---

## Architecture (`v3` Go Kernel)

```mermaid
flowchart TD
    Intake["Stage 1-2: Grill, Spec, and Atomic plan.json (AllowedPaths + Draft Hygiene)"] --> SpecRev["Stage 3: Parallel 2-Family Blind spec-review (bwrap-ro, cap 5 rounds)"]
    SpecRev -->|"PASS + ManifestSHA256"| Enqueue["dfc enqueue -> book.db (SQLite WAL, SHA-256 chain)"]
    SpecRev -->|"User decision needed"| Owner["Owner Desk (dfc serve Web v2 + PWA / dfc decide)"]
    Owner --> SpecRev
    Enqueue --> Sched["Portfolio Scheduler + Disjoint-Scope Slot Allocator"]
    Sched --> Worker["Stage 4: Isolated git worktree Worker (Herdr hc-space + bwrap-rw)"]
    Worker -->|"Clean Git SHA"| L1["Trusted L1 Verification (Docker / bwrap) + Scope Fence + Tamper/Hygiene Gates"]
    L1 -->|"Pass"| L2["Stage 5: Parallel Blind Cross-Family Review (5A spec_critic + 5B critic + Arbiter)"]
    L1 -->|"Fail"| Rework["Bounded Rework Loop"]
    L2 -->|"REQUEST_CHANGES"| Rework
    Rework --> Worker
    L2 -->|"APPROVE"| Simplify["Built-In 1-Shot Fenced Simplify (Re-verify L1 + Hygiene, Auto-Rollback on Fail)"]
    Simplify --> Proof["Immutable book.Proof Receipt + Disjoint-AllowedPaths Merge Queue (Auto-Rebase)"]
    Proof --> Live["Stage 6: Owner Acceptance + Live Post-Deploy Verification"]
    Book[("book.db — Append-Only SHA-256 Event Ledger")] <--> Enqueue
    Book <--> Sched
    Book <--> Proof
    Book --> Serve["dfc serve (HTTP/SSE API + Embedded React 19 PWA)"]
```

### Core Components

- **Unified Go Controller (`v3/cmd/df3` -> `dfc`):** Single statically compiled binary serving the portfolio daemon (`dfc run --portfolio`), Stage 3 review runner (`dfc spec-review`), DAG enqueuer (`dfc enqueue`), authenticated web/SSE observatory (`dfc serve`), local webhook bridge (`dfc bridge`), host resource meter (`dfc meter`), fast verified status (`dfc status --project <id> --json`), hygiene scanner (`dfc hygiene-check`), and worktree-side submission/verdict commands.
- **Append-Only Hash-Chained Ledger (`v3/internal/book` -> `book.db`):** SQLite WAL database protected by `sequential`, `immutable`, and `permanent` triggers plus per-row SHA-256 chaining (`seq`, `ts`, `entity_type`, `entity_id`, `event_kind`, `payload_json`, `sha256_prev`, `sha256`). Every read projection replays through a single deterministic Go reducer; live event polling runs on an isolated read-only SQLite connection (`OFD`/`POSIX` lock-safe via `bookFDState` retirement) with full genesis-to-head hash verification and background startup warmup.
- **Herdr Interactive Execution & Linux Sandboxing (`v3/internal/runtime`, `ops/bin/pi-runner`):** Workers and reviewers execute in visible, inspectable **Herdr Core** terminal spaces inside isolated per-task `git worktree` checkouts. Stage 3 `spec-review` wraps reviewers in controller-enforced `bwrap-ro`; interactive `pi`/`codex` runs execute through `ops/bin/pi-runner` (`bwrap-rw` / `bwrap-ro` with single-provider filtered credentials and read-only pinned skills), while `agy` sessions run in isolated Herdr workspaces verified by host-side git, Scope Fence, and signed receipt gates.
- **Web v2 Observatory + Mobile PWA (`v3/web`):** Embedded React 19 + Vite + TypeScript + Tailwind v4 SPA (`//go:embed`) with three operator screens (Action Inbox with 1-click `ROUND_CAP` / `/api/decide` / `/api/answer`, Live Pipeline, Book & Scorecard), strict CSP (`default-src 'none'`, zero `unsafe-inline`), self-hosted `@fontsource/onest` typography, and an app-shell-only Service Worker (`sw.js`, zero caching of `/api/*`).
- **Single-Writer Work-Item Tracker (`v3/cmd/df-items`):** Dedicated Go CLI/store for lightweight operational tracking alongside `book.db`.

---

## 6-Stage SDLC & Engineering Guarantees

| Stage / Gate | What Is Enforced |
|---|---|
| **Draft Hygiene Gate (`HYGIENE_SPEC_DRAFT` / `HYGIENE_PLAN_DRAFT`)** | Fail-closed pre-flight scan of spec, plan, and ticket drafts in both `dfc spec-review` and `dfc enqueue` before any sandbox launches or ledger write occurs (blocks secrets, PII, binaries, bundles, and retired model references). |
| **Parallel 2-Family Stage 3 `spec-review`** | Launches two independent non-author model families in parallel `bwrap-ro` sandboxes by default (`--panel 2`; `--panel 1` restricted to `quick` profile), pins immutable `ManifestSHA256`, preserves per-reviewer provenance, and enforces `MaxSpecReviewRounds = 5` with explicit owner `ROUND_CAP` reopen via `dfc decide`. |
| **Scope Fence & Tamper / Hygiene Gates** | Verifies every committed file against the ticket's `allowed_paths` allowlist, rejects dirty trees, base-branch drift, binary artifacts, secrets/PII, and retired model strings on the exact submitted Git SHA. |
| **Isolated L1 Verification (`bwrap` / Docker)** | Executes the project's trusted `l1_cmd` in a pinned offline Docker sandbox or confined runtime with structured pass/fail check receipts bound to the candidate SHA. |
| **Dual Blind Cross-Family L2 Review (`5A` + `5B`)** | Parallel independent `5A` (`spec_critic`: spec/plan/DoD compliance) and `5B` (`critic`: code, security, tests, standards) reviewers strictly excluding the worker's model family (`5A.Family != worker.Family`, `5B.Family != worker.Family`), with a conditional independent arbiter. |
| **Built-In 1-Shot Fenced `Simplify`** | Post-approval simplification pass (`v3/internal/engine/simplify.go`) gated by lease fencing; re-runs L1 and hygiene checks on the simplified SHA and automatically rolls back to the approved SHA on any regression or crash during recovery. |
| **Disjoint-`AllowedPaths` Merge Queue & `book.Proof`** | Enables parallel multi-branch execution on non-overlapping paths with mechanical auto-rebase, `DiffSHA256` verification, and immutable `book.Proof` attestation separating local acceptance from authorized external publication. |

---

## Verified Repository Metrics & Honest Boundaries

All numbers below are measured directly against `main` (`v3` Go codebase, December 2026):

- **Go Kernel (`v3/`):** **26** Go packages, **29,858 LOC** non-test Go source, **51,076 LOC** Go tests (**495** `Test*` functions), including `-race` concurrency tests, cross-process SQLite OFD/POSIX lock durability tests, and real Linux `bwrap` sandbox tests (`-tags=bwrap`).
- **Web Observatory & PWA (`v3/web/`):** **4,290 LOC** non-test TypeScript/TSX/CSS across a modular React 19 SPA with **7** automated test suites (Vitest component/API tests, Node model/scorecard checks, and Playwright visual/E2E checks in `v3/web/e2e/visual.spec.tsx`).
- **Formal Protocol Specifications (`specs/tla/`):** **6** TLA+ specifications (`ControllerProtocol.tla`, `CanonDelivery.tla`, `OwnerPreview.tla`, `OwnerTwin.tla`, `RecoveryAudit.tla`, `V14Activation.tla`), **5** mutant-catching model configurations (`Mutant1_SingleLiveWriter.cfg`, `Mutant2_NoDuplicateSpawn.cfg`, `Mutant3_NoStaleCommit.cfg`, `Mutant4_NoWatermarkRegression.cfg`, `Mutant5_NoBlindRoundClose.cfg`), and a trace validator (`specs/tla/trace-validate.mjs`).
- **Production Ledger (`book.db`):** **184,843** hash-chained append-only events recorded across **10** enrolled repositories, **65** requests, **135** tasks, and **64/64** green immutable `book.Proof` receipts (spanning both Darkfactory itself and external repositories).

### Verification Boundary (What Is and Is Not Proven)

- **`TLA+` / `TLC` verifies the abstract controller protocol**, not a mechanized proof of the Go implementation. The 6 `.tla` models and 5 mutant configs check protocol-level safety invariants (`SingleLiveWriter`, `NoDuplicateSpawn`, `NoStaleCommit`, `NoWatermarkRegression`, `NoBlindRoundClose`) and trace properties via `npm run test:tla`; updating the TLA+ model directly to the latest v3 Go state machine is tracked separately.
- **The Go kernel and Web SPA are verified empirically** by deterministic unit, `-race`, cross-process SQLite durability, real `bwrap` isolation (`-tags=bwrap`), hygiene, and Playwright E2E tests (`cd v3 && make check`), plus live post-deploy verification against real services.
- **No live side effects from building or testing:** running tests uses isolated temporary directories and synthetic books; it never modifies an installed production `book.db`, restarts live services, or invokes external paid LLM APIs.

---

## Quick Start & Verification

Prerequisites: **Go 1.27+** (`v3/go.mod`), **Node.js 22.18+** (`package.json`), **Linux `bwrap`** (for `-tags=bwrap` sandbox tests), and **Java + `tla2tools.jar`** (optional, for `npm run test:tla`).

```bash
# 1. Build unified Go binary (includes embedded Web v2 + build-time PWA icons)
cd v3
make build

# 2. Run Go vet and full race-detector test suite
go vet ./...
go test -race -count=1 ./...

# 3. Run real Linux bubblewrap confinement tests
go test -race -count=1 -tags=bwrap ./internal/runtime/...

# 4. Run full repository check (Go + Web unit/checks + Playwright E2E + smoke)
make check

# 5. Launch local interactive demo Observatory (synthetic in-memory data)
make demo
```

Additional repository checks from the root directory:

```bash
# Fleet updater, capability radar, and release radar test suites
node --test ops/local/df-auto-update.test.mjs ops/tool-capability-radar.test.mjs \
  ops/tool-radar-store.test.mjs ops/df-release-radar.test.mjs

# Herdr desktop mods & deployment gate tests
node --test ops/herdr/*.test.mjs

# TLA+ model checker & 5 mutant-catching invariant checks (requires TLA_TOOLS_JAR)
npm run test:tla
```

---

## Repository Map

| Path | Description |
|---|---|
| [`v3/cmd/df3/`](v3/cmd/df3/) | Unified `dfc` CLI entrypoint: `run --portfolio`, `spec-review`, `enqueue`, `decide`, `serve`, `bridge`, `meter`, `status`, `scorecard`, `hygiene-check`, `snapshot`, and worker commands (`context`, `plan`, `submit`, `verdict`). |
| [`v3/cmd/df-items/`](v3/cmd/df-items/) | Single-writer Go CLI for structured operational work-item tracking. |
| [`v3/internal/book/`](v3/internal/book/) | Append-only SQLite WAL `Book`, SHA-256 event chain, deterministic state reducer, `MaxSpecReviewRounds = 5`, and isolated OFD/POSIX-safe event reader. |
| [`v3/internal/specreview/`](v3/internal/specreview/) | Stage 3 parallel 2-family blind specification reviewer, session-log ingestion, immutable manifest hashing, and `bwrap-ro` execution. |
| [`v3/internal/engine/`](v3/internal/engine/) | Portfolio controller, DAG admission (`enqueue.go`), quota tracking, dual `5A+5B` review orchestration, fenced 1-shot `Simplify`, crash reconciliation, and Disjoint-`AllowedPaths` Merge Queue. |
| [`v3/internal/runtime/`](v3/internal/runtime/) | Git confinement, Scope Fence, hygiene/draft scanner (`hygiene.go`, `gates.go`), signed run receipts, provider seat routing, and Herdr/`bwrap` runners. |
| [`v3/internal/release/`](v3/internal/release/) | Immutable `book.Proof` validator (`Green`, `Verified`), private-repo publish locks, and fast-forward integration/release gates. |
| [`v3/internal/api/`](v3/internal/api/) & [`v3/web/`](v3/web/) | Authenticated HTTP/SSE Observatory API and embedded React 19 + Tailwind v4 Web v2 PWA. |
| [`ops/bin/pi-runner`](ops/bin/pi-runner) | Linux `bwrap-rw` / `bwrap-ro` sandbox wrapper with single-provider credential filtering and read-only pinned skill mounts. |
| [`ops/herdr/`](ops/herdr/) | Herdr desktop app mods (`factory-map`, `df-status`, `df-menu`, `spaces`) and deployment gate tests. |
| [`ops/local/df-auto-update.mjs`](ops/local/df-auto-update.mjs) | Per-component fleet auto-updater with `hc ls --json` worker guards, fail-closed `colab usage` checks, pin-file support, and tool capability radar. |
| [`specs/tla/`](specs/tla/) | 6 TLA+ specifications, 5 mutant-catching invariant configs, and trace validator. |
| [`docs/`](docs/) | [Architecture](docs/ARCHITECTURE.md), [Status](docs/STATUS.md), [Autonomous v3 Spec](docs/DARKFACTORY_V3_AUTONOMOUS_SPEC.md), [Lead Intake](docs/lead-intake.md), [Team Lead Contract](docs/TEAM_LEAD_ROLE_CONTRACT.md), and [Deprecated Modules](docs/DEPRECATED.md). |
| [`.agents/skills/`](.agents/skills/) | Repository skills for feature blueprints, owner decisions, and model prompting. |

---

## Security & Trust Boundaries

- **Credentials and runtime state stay outside Git:** production `book.db` ledgers, OAuth/API tokens, provider auth stores, worker sessions, worktrees, and build artifacts live strictly outside the repository under `0700`/`0600` directories.
- **Explicit publication boundaries:** local SHA acceptance (`book.Proof`), fast-forward integration, and external `git push` are separated. Strictly private repositories are hard-blocked from publication inside `v3/internal/release`.
- **Untrusted input isolation:** issue text, card payloads, and worker outputs are treated strictly as data (`DATA_ONLY`) and never grant owner decision or publication authority.
