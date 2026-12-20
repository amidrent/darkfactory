# P4-W2A: Platform v4 Wave 2A — Single-Writer `df-items` Go Tracker (`darkfactory`)

## 1. Context, Goal & Pre-Enqueue Wave Gate (Stage 2 Pre-Flight)

This is the repository-relative Stage 2 specification for **Platform v4 Wave 2A** (§0.1, §0.2, §2, and §5 of the owner-approved Platform v4 master contract `v1.3`). It implements the standalone single-writer Work Items tracker (`df-items`) inside the repository's live Go module root `v3/` (`v3/internal/workitems/` and `v3/cmd/df-items/`, mapping the master contract's `darkfactory/internal/workitems` and `darkfactory/cmd/df-items` into `v3/go.mod` so existing offline `modernc.org/sqlite` and `gopkg.in/yaml.v3` dependencies and Docker L1 `cd v3 && go vet ./... && go test -race -count=1 ./...` work with zero new module dependencies).

Host-local `hc-space` / `hc-reap` 3-state teardown scripts (`~/.local/bin/{hc-space,hc-reap}`) are strictly separated into a standalone host plan (Wave 2B) and are NOT part of this repository `EnqueuePlan`.

### Pre-Enqueue Wave Gate (Outside `plan.json` Schema)
Stage 3 spec review of Wave 2A may proceed independently, **but Stage 4 `dfc enqueue` of Wave 2A MUST remain held** until ALL prior wave gates are verified on disk:
1. **External 2-repo `dfc` proof (`D-148`, satisfied):** `lh-interview-coach` (`P50`, `52d5c99e`) and `agent-catalog` (`P51`/`P52`, `12c5f48`).
2. **Glass-Box `docs/ARCHITECTURE.md` gate (`D-148`, satisfied):** `main @ bd40a865` (`grep -c 'board_pipeline' docs/ARCHITECTURE.md == 0`).
3. **Wave 0 (`agent-catalog`) exit evidence:** Merged `P4W0-01..05`, passing Go/lint/routing checks and 3-host revision-matched `catalog status` receipts.
4. **Wave 1 (`df-memory-tidy` + `hc-space` `LESSONS.md` hook) exit evidence:** Merged Wave 1A (`SR97 PASS`) and verified Wave 1B host hook.

## 2. Hard Architectural Invariants & Boundary Rules

1. **ZERO modifications to `v3/internal/book/` or `v3/internal/engine/`:**
   - Mechanical gate on every ticket and final merge: `git diff --name-only <base>..<candidate_sha> -- v3/internal/book/ v3/internal/engine/` MUST output `0` lines.
   - Automated Go AST import-boundary test (`v3/internal/workitems/import_boundary_test.go`) parsing every `.go` file under `v3/internal/workitems/` and `v3/cmd/df-items/` MUST prove **zero imports** of `df3/internal/book` or `df3/internal/engine` (direct or transitive within `df3/internal/`).
   - `df-items` NEVER opens, reads, or writes `book.db`; `df3_task` links are strictly display-only in Wave 2.
2. **Single-Writer Hub Architecture (Zero SQLite Replication):**
   - `cloud-hub` is the sole SQLite writer (`~/.local/state/darkfactory/work-items.db`, `0600` file, `0700` parent dir, SQLite WAL, `BEGIN IMMEDIATE`, `PRAGMA foreign_keys = ON`, `PRAGMA busy_timeout = 5000`).
   - `cloud-worker` NEVER opens or replicates `work-items.db`; in production it runs strictly as an authenticated remote SSH client invoking `ssh -o BatchMode=yes -o ConnectTimeout=5 cloud-hub ~/.local/bin/df-items --json ...`.
   - Production host mode (`hub` vs `worker`) is resolved solely from `os.Hostname()` (`cloud-hub` -> local writer; `cloud-worker` -> remote SSH client; any unrecognized/empty hostname fails closed with `exit 2`, ignoring caller env vars and exposing NO production CLI flags to spoof host role, DB path, or SSH target — test fixtures inject via Go `Config` struct only!).
3. **Strict `0600`/`0700` Permissions & Confinement:**
   - On `hub`, parent directory `~/.local/state/darkfactory` MUST be `0700` (non-symlink `O_NOFOLLOW`), and `work-items.db` (plus `-wal`/`-shm` when present) MUST be `0600` (non-symlink, `st_nlink == 1`). Permissive existing dir/file modes fail closed with `exit 5` (`unsafe_path`) without silent `chmod`.

## 3. Data Schema, Allowlist & Strict State Machine (`v3/internal/workitems/`)

### 3.1. SQLite Schema (`PRAGMA foreign_keys = ON`, WAL, `BEGIN IMMEDIATE`)
1. **`items`:**
   - `id INTEGER PRIMARY KEY AUTOINCREMENT`
   - `project TEXT NOT NULL`
   - `title TEXT NOT NULL`
   - `done_means TEXT NOT NULL`
   - `status TEXT NOT NULL CHECK(status IN ('open','in_progress','waiting','needs_you','done','cancelled'))`
   - `version INTEGER NOT NULL DEFAULT 1`
   - `waiting_note TEXT`
   - `waiting_since_utc TEXT`
   - `waiting_wake_ref TEXT`
   - `waiting_checkback_acked_utc TEXT`
   - `created_utc TEXT NOT NULL`
   - `updated_utc TEXT NOT NULL`
   - `closed_utc TEXT`
   - `close_reason TEXT`
2. **`item_links`:**
   - `id INTEGER PRIMARY KEY AUTOINCREMENT`
   - `item_id INTEGER NOT NULL REFERENCES items(id)`
   - `kind TEXT NOT NULL CHECK(kind IN ('bb_thread','hc_worker','df3_task','pr_url','artifact_path','handoff_id','owner_interaction'))`
   - `ref TEXT NOT NULL`
   - `created_utc TEXT NOT NULL`
   - `UNIQUE(item_id, kind, ref)`
   - Reference validation rules:
     - `owner_interaction`: `ref` MUST match `^thr_[a-z0-9]+:pint_[a-z0-9]+$` (carries target thread ID + interaction ID).
     - `hc_worker`: `ref` MUST match `^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`.
     - `pr_url`: `ref` MUST be a valid `https://github.com/<owner>/<repo>/pull/<number>` URL.
     - `bb_thread`: `ref` MUST match `^thr_[a-z0-9]+$`.
     - `df3_task`, `artifact_path`, `handoff_id`: non-empty trimmed strings (`<= 512` bytes, no control chars / NUL). `df3_task` is strictly display-only (zero `book.db` access).
3. **`item_events` (append-only audit):**
   - `seq INTEGER PRIMARY KEY AUTOINCREMENT`
   - `item_id INTEGER NOT NULL REFERENCES items(id)`
   - `actor TEXT NOT NULL`
   - `event_kind TEXT NOT NULL`
   - `payload_json TEXT NOT NULL`
   - `created_utc TEXT NOT NULL`
4. **`idempotency_keys` (in the exact mutation transaction):**
   - `key TEXT PRIMARY KEY`
   - `command TEXT NOT NULL`
   - `request_sha256 TEXT NOT NULL`
   - `response_json TEXT NOT NULL`
   - `created_utc TEXT NOT NULL`
   - `--idempotency-key <key>` is validated uniformly on both local and remote paths against **`^[a-zA-Z0-9][a-zA-Z0-9:_-]{7,127}$`** (accepting both UUIDv4s and deterministic keys such as `circuit:<worker_id>`).
   - **Replay vs Conflict:** Re-sending the same `key` with the exact same `(command, request_sha256)` returns the stored `response_json` (`exit 0`, idempotent replay, zero duplicate mutations/events); re-sending the same `key` with a DIFFERENT `command` or `request_sha256` fails closed with `exit 4` (`idempotency_conflict`).

### 3.2. Project Allowlist (`fleet-prod.yaml` Sequence + Hub Static Projects)
- Load `projects[].project` from the YAML sequence in `~/.config/df3/fleet-prod.yaml` (using `gopkg.in/yaml.v3`, strict non-empty string entries), unioned with static non-fleet hub projects `{"north-star-hub", "pi-persistent"}`.
- Reject any `add` whose `--project` is not in the allowlist (`exit 2`, `unknown_project`). If `fleet-prod.yaml` is missing or malformed on `hub`, fail closed (`exit 2`).

### 3.3. Strict State Machine, Atomic Optimistic Versioning & Waiting Clock
- **Atomic Optimistic Versioning:** Every guarded mutation (`set`, `link`, `ack-checkback`, `done`, `reopen`) MUST check `version == expected_version` AND atomically execute `SET version = version + 1, updated_utc = now_utc` inside `BEGIN IMMEDIATE` (returning `exit 4` `version_conflict` on mismatch). This prevents stale `ack-checkback` or concurrent `link`-vs-`done` races across waiting episodes.
- **Permitted Transitions:**
  - Non-terminal states `{open, in_progress, waiting, needs_you}` transition freely among themselves and to `cancelled` via `df-items set`.
  - Transitioning to `done` is allowed **ONLY** via `df-items done` (`df-items set --status done` unconditionally returns `exit 2`).
  - Terminal states `{done, cancelled}` **REJECT** `set`, `link`, `ack-checkback`, and `done` (`exit 2`, `item_terminal`). Only `comment` (post-closure audit note, does not bump `version` or change `status`) and explicit `df-items reopen <n> --expected-version <v> --reason "<non-empty>"` (`done|cancelled -> in_progress`, clears `closed_utc`/`close_reason`, bumps `version`, logs `reopen` event) are permitted!
- **Durable Waiting Clock & Exact `--due-waiting` Predicate:**
  - Transitioning into `waiting` requires non-empty `--note`, sets `waiting_since_utc = now_utc`, sets `waiting_note = note`, clears `waiting_checkback_acked_utc = NULL`, and if `--wake-ref` is omitted auto-generates `waiting_wake_ref = "checkback:" + (now_utc + 72h in RFC3339 UTC)`.
  - `comment` and `link` NEVER modify `waiting_since_utc` or `waiting_wake_ref`.
  - Leaving `waiting` to another status clears `waiting_note`, `waiting_since_utc`, `waiting_wake_ref`, and `waiting_checkback_acked_utc`.
  - `ack-checkback` requires `status == 'waiting'`, checks `version == expected_version`, sets `waiting_checkback_acked_utc = now_utc`, bumps `version`, and logs `ack_checkback` event.
  - `--due-waiting` returns items where `status == 'waiting'` AND `waiting_checkback_acked_utc IS NULL` AND:
    - if `waiting_wake_ref` matches `^(checkback|timer):(.+)$` where the suffix parses as RFC3339 UTC: `now_utc >= parsed_timestamp`;
    - otherwise (custom wake ref such as `pr:...` or `handoff:...`): `now_utc >= waiting_since_utc + 72h`.

### 3.4. Positive Fail-Closed Closure Guard (`df-items done`)
- Re-checks `version == expected_version` and `status NOT IN ('done','cancelled')` inside `BEGIN IMMEDIATE` (after running external blocker checks, re-reading `item_links` + `version` inside `BEGIN IMMEDIATE` so any concurrent `link` added during blocker probing triggers `version_conflict` and re-evaluation — never bypassing a newly added blocker!).
- Evaluates EVERY linked blocker positively (unless `--force --reason "<non-empty>"` is provided, in which case EVERY bypassed ref + reason is recorded in `item_events`):
  1. `hc_worker:<worker_id>`: queries `ssh -o BatchMode=yes -o ConnectTimeout=8 cloud-worker ~/.local/bin/hc-space worker status <worker_id> --json` (injectable probe interface in Go tests). **Eligible ONLY IF** JSON parses cleanly AND `task_outcome ∈ {"settled_ok", "settled_failed", "abandoned"}` AND `process_liveness == "exited_confirmed"`. Explicitly rejects `launching`, `running`, `infra_failed` with live/unverifiable process, `live`, `unverifiable`, absent worker, malformed JSON, or SSH error (`exit 4`, `closure_blocked`).
  2. `owner_interaction:<thread_id>:<interaction_id>`: queries `bb thread interactions list <thread_id> --json` locally on `cloud-hub` (injectable probe interface in Go tests). **Eligible ONLY IF** matching `interaction_id` exists with `status ∈ {"answered", "resolved", "dismissed"}`. Missing/open/malformed/command error -> fail-closed `exit 4` (`closure_blocked`).
  3. `pr_url:<url>`: queries `gh pr view <url> --json state` (injectable probe interface in Go tests). **Eligible ONLY IF** `state ∈ {"MERGED", "CLOSED"}`. Missing `gh`, unauthenticated, `OPEN`, malformed JSON, or error -> fail-closed `exit 4` (`unverifiable_pr` / `closure_blocked`).
  4. `bb_thread`, `df3_task`, `artifact_path`, `handoff_id`: non-blocking informational links.

### 3.5. CLI Commands & Exit Codes (`v3/cmd/df-items/`)
- Commands:
  - `df-items add --project <p> --title "<t>" --done-means "<d>" [--idempotency-key <k>] [--json]`
  - `df-items list [--project <p>] [--status s1,s2] [--due-waiting] [--json]`
  - `df-items show <id> [--json]`
  - `df-items link <id> <kind:ref> --expected-version <v> [--idempotency-key <k>] [--json]`
  - `df-items comment <id> --text "<t>" [--idempotency-key <k>] [--json]`
  - `df-items set <id> --expected-version <v> --status <open|in_progress|waiting|needs_you|cancelled> [--note "<n>"] [--wake-ref "<r>"] [--idempotency-key <k>] [--json]`
  - `df-items ack-checkback <id> --expected-version <v> [--idempotency-key <k>] [--json]`
  - `df-items reopen <id> --expected-version <v> --reason "<r>" [--idempotency-key <k>] [--json]`
  - `df-items done <id> --expected-version <v> [--force --reason "<r>"] [--idempotency-key <k>] [--json]`
- Exit codes:
  - `0`: success (including idempotent replay).
  - `2`: invalid usage, unknown project, invalid link/idempotency key format, `set --status done`, `item_terminal`, unrecognized hostname.
  - `3`: `hub_unreachable` (SSH/network timeout or remote hub transport failure from `cloud-worker`).
  - `4`: `version_conflict`, `idempotency_conflict`, or `closure_blocked` / `unverifiable_pr`.
  - `5`: `unsafe_path` (symlink/hardlink/permissive mode on state dir or DB).

## 4. Ticket Breakdown (3 Cohesive Atomic Tickets, Strict `EnqueueTicket` Schema)

1. **`P4W2-01` (4 files):** `v3/internal/workitems/{store.go,allowlist.go,guard.go,remote.go}` — SQLite WAL single-writer store (`BEGIN IMMEDIATE`, atomic optimistic versioning, terminal/reopen rules, durable waiting clock + `--due-waiting`, `idempotency_keys` replay/conflict, strict `0600`/`0700` dir/file confinement), `fleet-prod.yaml` sequence allowlist, positive fail-closed closure guards (`hc_worker`, `owner_interaction`, `pr_url`), and authenticated SSH remote client (`exit 3 hub_unreachable`, uniform idempotency key validation).
2. **`P4W2-02` (`deps: ["P4W2-01"]`, 2 files):** `v3/cmd/df-items/{main.go,main_test.go}` — CLI entrypoint resolving production mode from `os.Hostname()`, all 9 subcommands, deterministic JSON output and exit codes `0/2/3/4/5`, plus end-to-end CLI & remote SSH mock tests.
3. **`P4W2-03` (`deps: ["P4W2-02"]`, 2 files):** `v3/internal/workitems/{workitems_test.go,import_boundary_test.go}` — comprehensive `-race` test suite covering: state machine & terminal/reopen rules, atomic version bump on all guarded mutations, stale `ack-checkback`, concurrent `link`-vs-`done` race, `--due-waiting` (checkback/timer ISO8601 + custom wake-ref +72h + ack dedup + re-enter waiting), idempotency key validation (UUIDv4 + `circuit:<worker_id>` + replay + conflict), remote SSH client `hub_unreachable` (`exit 3`) & escalation remote-validator test, positive closure guards (`hc_worker`, `owner_interaction`, `pr_url` pass + every fail-closed rejection + `--force --reason` audit), `fleet-prod.yaml` sequence parsing (incl. `personal-intel` + static hub projects), `0600`/`0700` permission & symlink confinement, AND AST `import_boundary_test.go` proving zero imports of `df3/internal/book` or `df3/internal/engine` across `v3/internal/workitems` and `v3/cmd/df-items`!

## 5. Verification, Deployment & Rollback Runbook

- **Per-ticket L1 & Hard Invariants:**
  - `git diff --name-only <base>..<candidate_sha> -- v3/internal/book/ v3/internal/engine/` outputs `0` lines.
  - `cd v3 && go vet ./... && go test -race -count=1 ./internal/workitems/... ./cmd/df-items/...` and full `cd v3 && go vet ./... && go test -race -count=1 ./...` exit `0`.
  - `dfc hygiene-check --repo <dir> --range <base>..<candidate_sha>` exits `0` (`0` hits).
- **Post-merge Live Deployment (`D-118`):**
  1. Build `~/.local/bin/df-items` from `v3/cmd/df-items` on `cloud-worker` (remote SSH client mode; verify `cloud-worker` never creates a local `work-items.db`).
  2. Hub-side deployment dependency (`cloud-hub`): install `~/.local/bin/df-items` on `cloud-hub`, verify `stat -c '%a'` is `700`/`600` on `~/.local/state/darkfactory/work-items.db`, wire the `night-watchdog` fail-soft morning-report hook (`5s` timeout, logs 1 warning line on failure and continues normal tick), and execute live E2E lifecycle (`add -> link -> set waiting -> ack-checkback -> done` from both `cloud-hub` and `cloud-worker` via SSH). Record hub-side deployment honestly as pending until executed on `cloud-hub`.
- **Rollback:**
  - Remove or restore prior `~/.local/bin/df-items` binary on `cloud-worker` and `cloud-hub`; disable `night-watchdog` `df-items` hook if active; preserve `~/.local/state/darkfactory/work-items.db` backup; revert via a new `git revert` commit (never `git push --force`).
