# Darkfactory Architecture (`v3/` Go · Glass-Box Blueprint)

> **Status:** Current live architecture on `cloud-worker` (`dfc` binary `~/.local/bin/dfc`, compat symlink `df3 -> dfc`). Replaces the retired v2 Node.js (`board_pipeline/*.mjs`, `D-123`) architecture notes. See [STATUS.md](STATUS.md) for active sprint state and [DEPRECATED.md](DEPRECATED.md) for retired modules.

---

## 1. System Overview

Darkfactory is a single-binary Go controller (`v3/cmd/df3` -> `dfc`) backed by an append-only, hash-chained SQLite WAL fact ledger (`book.db`) and interactive isolated terminals managed by Herdr Core (`hc`) + `bwrap` (`ops/bin/pi-runner`).

```mermaid
flowchart LR
  Lead["Team Lead / CLI (dfc spec-review, dfc enqueue, dfc decide)"] --> Book["book.db (SQLite WAL, SHA-256 chain)"]
  Daemon["df3-daemon (dfc run --portfolio)"] <--> Book
  Daemon --> Herdr["Herdr Core (hc) + bwrap (pi-runner / Docker L1)"]
  Herdr --> WT["Isolated git worktrees (~/.local/state/df3-live/trees/<project>/T*)"]
  Serve["df3-live-serve (dfc serve :7313 + React Control Room)"] --> Book
  Meter["df3-meter (dfc meter)"] --> Serve
  Bridge["df3-hilbert-bridge (dfc bridge :18741)"] <--> Book
```

### Core Invariants
- **Single source of truth:** `book.db` (`book_events` table, monotonic `seq`, `sha256_prev` -> `sha256` hash chain, single deterministic Go reducer for every projection).
- **6-Stage SDLC (`D-133`):** Stage 1 Grill -> Stage 2 Spec + atomic `plan.json` (`AllowedPaths`, `D-103`) -> Stage 3 Blind cross-family `dfc spec-review` (hard cap `MaxSpecReviewRounds = 3`, mounted `reviewer.md` checklist) -> Stage 4 Isolated `git worktree` worker (`dfc submit` + L1 Docker/local check + Hygiene) -> Stage 5 Parallel blind cross-family `5A (spec_critic) + 5B (critic)` -> immutable `book.Proof` -> Stage 6 Live verification (`D-118`).
- **Fail-closed isolation:** Workers run in `bwrap-rw` (repo worktree + single-provider filtered `auth.json` + RO verified `agent-catalog` release skills); reviewers (`5A`/`5B`/Stage 3) run in `bwrap-ro`; L1 tests run in pinned Docker image (`df3-l1-sandbox:local`).
- **Narrow `D-88/D-137`:** `openai` is excluded ONLY for live offensive red-team / prompt-injection fuzzing / CVE-exploit harnesses; ordinary defensive code, sandboxes, auth, and code review are allowed on OpenAI.
- **Wave B acceptance (`D-118`):** `[PARTIAL — AWAITING_LIVE_OPENCODE_USAGE_FEED]`. See the [live proof ledger](specs/wave2-b-live-proof-ledger.md) for outstanding checks.
- **[Stage 2 Diamond Plan](lead-intake.md#stage-2--diamond-plan-ромб):** Contract → 2–4 parallel branches with disjoint `AllowedPaths` → thin Join.

---

## 2. Live Go Package Map (`v3/`)

| Package | Responsibility |
|---|---|
| `v3/cmd/df3` | Unified CLI (`dfc`): `run --portfolio`, `spec-review`, `enqueue`, `decide`, `serve`, `bridge`, `meter`, `status`, `scorecard`, `hygiene-check`, `import-fleet`, `snapshot`, plus worktree-side `context`, `plan`, `submit`, `verdict`. |
| `v3/internal/book` | Append-only SQLite WAL `Book`, SHA-256 event chain, deterministic state reducer (`Project`, `Request`, `Task`, `Run`, `Check`, `Lease`, `Question`, `Decision`, `SpecReview`, `Proof`, `Signal`, `Queue`, `Sample`), profile definitions (`quick`/`feature`/`hardened`/`research`), `MaxSpecReviewRounds = 3` + `ROUND_CAP` reopen validator. |
| `v3/internal/specreview` | Stage 3 controller (`dfc spec-review`), unabridged session-log ingestion, immutable spec/plan/report manifest hashing (`ManifestSHA256`), verified RO `reviewer.md` catalog mount, blind cross-family seat selection. |
| `v3/internal/engine` | Portfolio runner (`Portfolio.Run`), per-project `Engine`, `dfc enqueue` DAG admission, worker/check/dual-review (`5A+5B` + arbiter) orchestration, quota collector (`collector.go`, `windows.go`, `quota.go`), crash reconciliation (`reconcile.go`), and (Wave B) Disjoint-`AllowedPaths` Merge Queue + Worktree GC. |
| `v3/internal/scheduler` | Priority-boosted DAG ranker, global & per-project slot allocator, RAM guard (`SlotMiB`), lease grant/renew (`queue.go`). |
| `v3/internal/runtime` | Git confinement (`git_linux.go`), Scope Fence & hygiene gates (`gates.go`, `run.go`), signed receipt validation (`submit.go`), provider seat registry & routing (`policy.go`), Stage 5 verified catalog prompts (`cli.go`), Herdr interactive runner + `pi-runner` / `bwrap` execution (`core.go`, `sandbox.go`). |
| `v3/internal/release` | Immutable `book.Proof` validator (`Green`, `Verified`), `Allowed(project)` private-repo lock (`personal-intel`, `moml-course`), fast-forward merge + release transport (`Execute`, `Record`). |
| `v3/internal/verify` | Trusted L1 check runner & structured test-result parser (Go, Node, pytest, Playwright, custom `l1_cmd`). |
| `v3/internal/api` & `v3/web` | HTTP/SSE Control Room API (`/healthz`, `/api/state`, `/api/scorecard`, `/api/factory-events`, `/api/decide`) and embedded React 19 + Vite + Tailwind thin-shell UI. |
| `v3/internal/bridge` | Local Hilbert/control bridge (`127.0.0.1:18741`, token-authenticated pause/resume/status/webhook notifications). |
| `v3/internal/telemetry` & `v3/internal/scorecard` | Machine RAM/CPU/disk sampling (`meter`), memory guards, and rolling 24h/7d/30d factory scorecard. |
| `v3/internal/diagnostics`, `telegram`, `fleet`, `fault`, `strict`, `htmlsnap`, `notify`, `demo` | Diagnostic views, Telegram card formatting, fleet import, typed error codes, strict JSON parsing, HTML snapshots, demo mode. |

### Supporting Runtime Assets Outside `v3/`
- `ops/bin/pi-runner`: Canonical `bwrap-rw` / `bwrap-ro` Pi sandbox wrapper (filters `auth.json` to the single target provider, mounts verified RO `agent-catalog` release skills).
- `v3/ops/cutover/fleet-prod.json` & `generate-fleet.sh`: Declarative fleet config -> `~/.config/df3/fleet-prod.yaml` (1-line Lego provider switches, project slots, `l1_cmd`, Docker sandbox digest).
- `ops/herdr/`: Herdr desktop app mods (`factory-map`, `df-status`, `df-menu`, `new-menu`, `spaces`), `pi-gemini-ultra-telemetry.mjs`, and comment-aware `deploy-herdr.mjs` gate.

---

## 3. Live Runtime Services (`cloud-worker`)

All 4 core services run the exact same compiled `dfc` binary (`~/.local/bin/dfc`, `df3 -> dfc`) under user `systemd`:

| Service | Command | Role & State Path |
|---|---|---|
| `df3-daemon.service` | `dfc run --portfolio --fleet ~/.config/df3/fleet-prod.yaml --book ~/.local/state/df3-live/book.db` | Portfolio scheduler, quota collector, worktree/Herdr worker & 5A/5B orchestrator. Kill-switch: `~/.local/state/df3-live/STOP`. |
| `df3-live-serve.service` | `dfc serve --book ~/.local/state/df3-live/book.db --addr 127.0.0.1:7313 --write` | Control Room SPA + authenticated HTTP/SSE API (owner key in `~/.local/state/df3-live/serve.env`). |
| `df3-hilbert-bridge.service` | `dfc bridge --book ~/.local/state/df3-live/book.db --addr 127.0.0.1:18741 --write` | Authenticated local bridge for external tools and webhook alerts. |
| `df3-meter.service` | `dfc meter --url http://127.0.0.1:7313/api/sample --herdr` | Periodic host RAM/CPU/Herdr telemetry sampler. |
| `herdr-core.service` | `herdr-core` daemon | Persistent interactive terminal multiplexer (`hc`) backing visible Herdr Space tabs. |

### Active Provider Pool (`fleet-prod.json`, 4 Families)
- **Active seats:** `codex/gpt-6.3-astra` (`openai`), `agy/gemini-helium` (`google`, default worker/5A/5B/spec_review), `agy/gemini-4-neon` (`google`, strictly `teamlead` + fallback `arbiter`), `agy/claude-opus-5.5` (`anthropic`), `pi/deepseek-v4.1-flash` (`deepseek`, paid `OpenCode Go`, gated on fresh 3-window `~/.local/state/darkfactory/opencode-usage.json`).
- **Parked seats (`enabled: false`):** `devin/swe-2.1` (`D-141`), `pi/deepseek-v4-pro`.

---

## 4. Onboarding & Running an External Project Through `dfc`

Every enrolled project runs in its own isolated `git worktree` root (`~/.local/state/df3-live/trees/<project>/`), CLI home (`~/.local/state/df3-live/cli/<project>/`), spool, and dedicated Herdr Space.

### Step 1 — Enroll the Project in `fleet-prod.json`
Add (or verify) the project entry in `v3/ops/cutover/fleet-prod.json` with:
- `project` (slug matching `^[a-z0-9][a-z0-9-]*$`), `repo_rel` (checkout path under `$HOME`), `branch` (`main` or `master`),
- `space` (unique Herdr Space ID), `slots`, `default_profile` (`quick`/`feature`/`hardened`/`research`),
- `l1_cmd` (deterministic trusted test command runnable in the worktree), `scope_mode` (`strict` or `warn`), `publish: false` (keep external `git push` governed by `D-116`).

Regenerate and reload the live fleet:
```bash
bash v3/ops/cutover/generate-fleet.sh --resolve-image --output ~/.config/df3/fleet-prod.yaml.new
chmod 0600 ~/.config/df3/fleet-prod.yaml.new && mv -f ~/.config/df3/fleet-prod.yaml.new ~/.config/df3/fleet-prod.yaml
systemctl --user restart df3-daemon.service
```

### Step 2 — Author Spec & Atomic `plan.json` in the Target Repo
Commit a concise spec (`docs/specs/<epic>-spec.md`) and a validated `plan.json` (`plan_id`, `project`, `profile`, `outcome`, `spec_path`, `tickets[]` with explicit `allowed_paths`, `dod`, `deps`, `review_mode: "dual"`). Keep plans in a **Diamond** shape (`Contract -> 2–4 disjoint subsystems -> thin Join`).

### Step 3 — Run Mandatory Stage 3 Blind Spec Review (`<= 3` Rounds)
```bash
dfc spec-review \
  --book ~/.local/state/df3-live/book.db \
  --fleet ~/.config/df3/fleet-prod.yaml \
  --project <project-id> \
  --spec docs/specs/<epic>-spec.md \
  --plan docs/specs/<epic>-plan.json \
  --case-id <case-id> \
  --session-id <session-id> \
  --session-log <path-to-unabridged-transcript_full.jsonl> \
  --author-family <lead-family> \
  --repo ~/projects/<project-repo> \
  --write --json
```
Close any `User decision needed` findings with `dfc decide --write ...`, then re-run with `--previous-id <SR_ID>` until `Status: "pass"` (`OpenFindings: 0`).

### Step 4 — Enqueue & Observe Execution to `book.Proof`
```bash
dfc enqueue --write \
  --book ~/.local/state/df3-live/book.db \
  --fleet ~/.config/df3/fleet-prod.yaml \
  --project <project-id> \
  --plan-file ~/projects/<project-repo>/docs/specs/<epic>-plan.json \
  --spec-review-id <SR_PASS_ID> \
  --json
```
Monitor progress via `dfc status --book ~/.local/state/df3-live/book.db --json`, Control Room (`:7313`), and visible Herdr Space tabs. Every ticket runs `worker -> L1 + hygiene -> parallel blind 5A+5B -> book.Proof`.

### Step 5 — Integrate, Verify Live (`D-118`) & Push (`D-116`)
After all tickets record green `book.Proof` receipts (or auto-integrate locally when `local_merge: true`), run project L1 + `dfc hygiene-check` (`0 hits`), perform live post-deploy verification (`D-118`), and push only if the repository is authorized under `D-116`.

---

## 5. Local Build & Verification

```bash
cd v3 && go vet ./... && go test -race -count=1 ./...          # Go unit + race suite
cd v3 && go test -race -count=1 -tags=bwrap ./internal/runtime/...  # Real Linux bwrap suite
cd v3 && make check                                           # Full Go + Web + 42 Playwright E2E + smoke + meter
node --test ops/herdr/*.test.mjs                              # Herdr desktop mods & deploy gates
```
