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
   - `cloud-worker` NEVER opens or replicates `work-items.db`; in production it runs strictly as an authenticated remote SSH client invoking `ssh -o BatchMode=yes -o ConnectTimeout=5 cloud-hub ~/.local/bin/df-items --json ...` with POSIX single-quoted arguments and a finite post-connect execution deadline (`15s` default, configurable in Go test `Config`) so a stalled post-login SSH session fails closed with `exit 3` (`hub_unreachable`) without creating or touching any local DB.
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
     - `hc_worker`: `ref` MUST match **`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,119}$`** (shared Wave 2A/2B `worker_id` alphabet, `<= 120` chars, no dots or spaces), guaranteeing that every valid `worker_id` produces a valid `circuit:<worker_id>` idempotency key (`8 + <=120 = <=128` chars matching `^[a-zA-Z0-9][a-zA-Z0-9:_-]{7,127}$`).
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
   - **Mandatory Key on Remote Mutations:** Every remote mutating subcommand invoked from `cloud-worker` (`add`, `link`, `comment`, `set`, `ack-checkback`, `reopen`, `done`) MUST carry a validated `--idempotency-key <key>` before SSH dispatch; omitting `--idempotency-key` on a remote mutation fails closed locally with `exit 2` (`invalid_argument`) before contacting `cloud-hub`, ensuring every logical retry after a lost SSH reply is guaranteed idempotent.

### 3.2. Project Allowlist (`fleet-prod.yaml` Sequence + Hub Static Projects)
- Load `projects[].project` from the YAML sequence in `~/.config/df3/fleet-prod.yaml` (using `gopkg.in/yaml.v3`, strict non-empty string entries), unioned with static non-fleet hub projects `{"north-star-hub", "pi-persistent"}`.
- Reject any `add` whose `--project` is not in the allowlist (`exit 2`, `unknown_project`). If `fleet-prod.yaml` is missing or malformed on `hub`, fail closed (`exit 2`).

### 3.3. Strict State Machine, Atomic Optimistic Versioning & Waiting Clock
- **Atomic Optimistic Versioning:** Every guarded mutation (`set`, `link`, `ack-checkback`, `done`, `reopen`) MUST check `version == expected_version` AND atomically execute `SET version = version + 1, updated_utc = now_utc` inside `BEGIN IMMEDIATE` (returning `exit 4` `version_conflict` on mismatch). This prevents stale `ack-checkback` or concurrent `link`-vs-`done` races across waiting episodes.
- **Permitted Transitions:**
  - Non-terminal states `{open, in_progress, waiting, needs_you}` transition freely among themselves and to `cancelled` via `df-items set`.
  - Transitioning to `done` is allowed **ONLY** via `df-items done` (`df-items set --status done` unconditionally returns `exit 2`).
  - Terminal states `{done, cancelled}` **REJECT** `set`, `link`, `ack-checkback`, and `done` (`exit 2`, `item_terminal`). Only `comment` (post-closure audit note, does not bump `version` or change `status`) and explicit `df-items reopen <n> --expected-version <v> --reason "<non-empty>"` (`done|cancelled -> in_progress`, clears `closed_utc`/`close_reason`, bumps `version`, logs `reopen` event) are permitted!
- **Durable Waiting Clock, Episode Boundary & Exact `--due-waiting` Predicate:**
  - **New waiting episode (transition from non-`waiting` -> `waiting`):** Requires non-empty `--note`, sets `waiting_since_utc = now_utc`, sets `waiting_note = note`, clears `waiting_checkback_acked_utc = NULL`, and if `--wake-ref` is omitted auto-generates `waiting_wake_ref = "checkback:" + (now_utc + 72h in RFC3339 UTC)`.
  - **Same-state update (`waiting` -> `waiting`):** Updating an already-`waiting` item with `set --status waiting --note "..." [--wake-ref "..."]` updates `waiting_note` (and `waiting_wake_ref` only if explicitly passed) and increments `version`, **WITHOUT resetting `waiting_since_utc` and WITHOUT clearing `waiting_checkback_acked_utc`** (so an acknowledged reminder does not re-fire without leaving and re-entering `waiting`).
  - `comment` and `link` NEVER modify `waiting_since_utc`, `waiting_wake_ref`, or `waiting_checkback_acked_utc`.
  - Leaving `waiting` to any non-`waiting` status clears `waiting_note`, `waiting_since_utc`, `waiting_wake_ref`, and `waiting_checkback_acked_utc`.
  - `ack-checkback` requires `status == 'waiting'`, checks `version == expected_version`, sets `waiting_checkback_acked_utc = now_utc`, bumps `version`, and logs `ack_checkback` event.
  - `--due-waiting` returns items where `status == 'waiting'` AND `waiting_checkback_acked_utc IS NULL` AND:
    - if `waiting_wake_ref` matches `^(checkback|timer):(.+)$` where the suffix parses as a valid ISO8601 UTC timestamp — accepting BOTH extended UTC (`RFC3339` / `2006-01-02T15:04:05Z` with optional fractional seconds) AND basic UTC (`20060102T150405Z`): `now_utc >= parsed_timestamp`;
    - otherwise (custom wake ref such as `pr:...` or `handoff:...`): `now_utc >= waiting_since_utc + 72h`.

### 3.4. Positive Fail-Closed Closure Guard (`df-items done`)
- Re-checks `version == expected_version` and `status NOT IN ('done','cancelled')` inside `BEGIN IMMEDIATE` (after running external blocker checks, re-reading `item_links` + `version` inside `BEGIN IMMEDIATE` so any concurrent `link` added during blocker probing triggers `version_conflict` and re-evaluation — never bypassing a newly added blocker!).
- Evaluates EVERY linked blocker positively (unless `--force --reason "<non-empty>"` is provided, in which case EVERY bypassed ref + reason is recorded in `item_events`):
  1. `hc_worker:<worker_id>`: queries `ssh -o BatchMode=yes -o ConnectTimeout=8 cloud-worker ~/.local/bin/hc-space worker status <worker_id> --json` (injectable probe interface in Go tests). **Eligible ONLY IF** JSON parses cleanly AND `"worker_id"` is present and **strictly equals `<worker_id>`** AND `task_outcome ∈ {"settled_ok", "settled_failed", "abandoned"}` AND `process_liveness == "exited_confirmed"`. Explicitly rejects missing or mismatched `worker_id`, `launching`, `running`, `infra_failed` with live/unverifiable process, `live`, `unverifiable`, absent worker, malformed JSON, or SSH error (`exit 4`, `closure_blocked`, leaving `status` and `version` unchanged).
  2. `owner_interaction:<thread_id>:<interaction_id>`: queries `bb thread interactions list <thread_id> --json` locally on `cloud-hub` (injectable probe interface in Go tests). **Eligible ONLY IF** matching `interaction_id` exists with `status ∈ {"answered", "resolved", "dismissed"}`. Missing/open/malformed/command error -> fail-closed `exit 4` (`closure_blocked`).
  3. `pr_url:<url>`: queries `gh pr view <url> --json state` (injectable probe interface in Go tests). **Eligible ONLY IF** `state ∈ {"MERGED", "CLOSED"}`. Missing `gh`, unauthenticated, `OPEN`, malformed JSON, or error -> fail-closed `exit 4` (`unverifiable_pr` / `closure_blocked`).
  4. `bb_thread`, `df3_task`, `artifact_path`, `handoff_id`: non-blocking informational links.

### 3.5. CLI Commands, Machine-Readable JSON Contract & Exit Codes (`v3/cmd/df-items/`)
- Global flag placement: `--json` MUST be accepted BOTH before the subcommand (`df-items --json <subcmd> ...`) AND after the subcommand (`df-items <subcmd> ... --json`) so remote SSH calls (`df-items --json ...`) and direct CLI calls parse identically.
- Commands:
  - `df-items [--json] add --project <p> --title "<t>" --done-means "<d>" [--idempotency-key <k>] [--json]`
  - `df-items [--json] list [--project <p>] [--status s1,s2] [--due-waiting] [--json]`
  - `df-items [--json] show <id> [--json]`
  - `df-items [--json] link <id> <kind:ref> --expected-version <v> [--idempotency-key <k>] [--json]`
  - `df-items [--json] comment <id> --text "<t>" [--idempotency-key <k>] [--json]`
  - `df-items [--json] set <id> --expected-version <v> --status <open|in_progress|waiting|needs_you|cancelled> [--note "<n>"] [--wake-ref "<r>"] [--idempotency-key <k>] [--json]`
  - `df-items [--json] ack-checkback <id> --expected-version <v> [--idempotency-key <k>] [--json]`
  - `df-items [--json] reopen <id> --expected-version <v> --reason "<r>" [--idempotency-key <k>] [--json]`
  - `df-items [--json] done <id> --expected-version <v> [--force --reason "<r>"] [--idempotency-key <k>] [--json]`
- **Machine-Readable JSON Contract (preserved verbatim over SSH):**
  - `show <id> --json` MUST emit all item fields required by automated callers (including Wave 2B's `flush_pending_escalations()`): `{"id", "project", "title", "done_means", "status", "version", "waiting_note", "waiting_since_utc", "waiting_wake_ref", "waiting_checkback_acked_utc", "created_utc", "updated_utc", "closed_utc", "close_reason", "links": [...], "events": [...]}`.
  - Every error under `--json` MUST emit `{"error": {"code": "<machine_code>", "message": "...", "exit_code": <int>}}` with distinct machine codes (`version_conflict`, `idempotency_conflict`, `closure_blocked`, `unverifiable_pr`, `item_terminal`, `unknown_project`, `invalid_argument`, `hub_unreachable`, `unsafe_path`), preserved transparently across the SSH client so callers distinguish retryable `version_conflict` from `idempotency_conflict` or `closure_blocked`.
- Exit codes:
  - `0`: success (including idempotent replay).
  - `2`: invalid usage, missing remote `--idempotency-key`, unknown project, invalid link/idempotency key format, `set --status done`, `item_terminal`, unrecognized hostname.
  - `3`: `hub_unreachable` (SSH/network timeout, post-connect deadline timeout, or remote hub transport failure from `cloud-worker`).
  - `4`: `version_conflict`, `idempotency_conflict`, or `closure_blocked` / `unverifiable_pr`.
  - `5`: `unsafe_path` (symlink/hardlink/permissive mode on state dir or DB).

## 4. Ticket Breakdown (3 Cohesive Atomic Tickets, Strict `EnqueueTicket` Schema)

1. **`P4W2-01` (4 files):** `v3/internal/workitems/{store.go,allowlist.go,guard.go,remote.go}` — SQLite WAL single-writer store (`BEGIN IMMEDIATE`, atomic optimistic versioning, terminal/reopen rules, waiting episode boundary + extended/basic ISO8601 UTC `--due-waiting`, `idempotency_keys` replay/conflict, strict `0600`/`0700` confinement), `fleet-prod.yaml` sequence allowlist, positive fail-closed closure guards with strict `worker_id` identity binding, and authenticated SSH remote client (POSIX shell quoting, finite post-connect deadline, mandatory remote `--idempotency-key`, preserved machine-readable JSON errors, `exit 3 hub_unreachable`).
2. **`P4W2-02` (`deps: ["P4W2-01"]`, 2 files):** `v3/cmd/df-items/{main.go,main_test.go}` — CLI entrypoint resolving production mode solely from `os.Hostname()`, accepting `--json` both before and after subcommands, all 9 subcommands, exact `show` / error JSON contract and exit codes `0/2/3/4/5`, plus end-to-end CLI and real `/bin/sh -c` SSH transport round-trip tests (verifying prefixed `--json`, spaces/quotes/punctuation in `--note "circuit_broken: w1"`, stale-version escalation retry with `circuit:<wid>`, lost-reply remote retry idempotency, and post-connect stall returning `3/hub_unreachable` with zero local DB access).
3. **`P4W2-03` (`deps: ["P4W2-02"]`, 2 files):** `v3/internal/workitems/{workitems_test.go,import_boundary_test.go}` — comprehensive `-race` test suite covering: state machine & terminal/reopen rules, atomic version bump on all guarded mutations, stale `ack-checkback`, concurrent `link`-vs-`done` race, waiting episode boundary (same-state `waiting -> waiting` preserves clock & ack; re-entering `waiting` resets), `--due-waiting` (extended AND basic ISO8601 UTC `checkback:`/`timer:` at `deadline-1s` and `deadline`, plus custom `+72h` fallback), the two `night-watchdog` list query shapes (`list --status open,in_progress,needs_you,waiting --json` and `list --due-waiting --json` due vs acked), shared `worker_id` alphabet & 120-byte suffix boundary (`1` char, `120` chars pass; `121` chars and `build.1` reject on both `hc_worker` and `circuit:` keys), committed idempotency key replay & mismatch conflict across BOTH UUIDv4 and `circuit:<wid>` key families (exact replay returns original response `exit 0`; reusing a committed key with a changed payload OR different command returns `4/idempotency_conflict` with zero new mutation or event), `show -> stale version_conflict -> refreshed version retry` escalation flow with same `circuit:<wid>` key, remote lost-reply retry idempotency (1 item/event), positive AND negative closure guard matrix (`hc_worker` matching settled+exited pass, PLUS fail-closed `4/closure_blocked` with unchanged `status` and `version` for missing/mismatched `worker_id`, `launching`, `running`, `infra_failed` with live/unverifiable process, `live`/`unverifiable` liveness, absent worker, malformed JSON, and SSH error; `owner_interaction` resolved pass + open/missing/errored fail-closed `4/closure_blocked`; `pr_url` `MERGED`/`CLOSED` pass + `OPEN`/missing-`gh`/errored/malformed fail-closed `4/unverifiable_pr`; plus `--force --reason` audit), `fleet-prod.yaml` sequence parsing (incl. `personal-intel` + static hub projects), `0600`/`0700` & symlink confinement, AND AST `import_boundary_test.go` proving zero imports of `df3/internal/book` or `df3/internal/engine` across `v3/internal/workitems` and `v3/cmd/df-items`!

## 5. Verification, Deployment & Rollback Runbook

- **Per-Ticket L1 & Hard Invariants (matched to each ticket's actual tree):**
  - On EVERY ticket (`P4W2-01`, `P4W2-02`, `P4W2-03`):
    - `git diff --name-only <base>..<candidate_sha> -- v3/internal/book/ v3/internal/engine/` outputs `0` lines.
    - `dfc hygiene-check --repo <dir> --range <base>..<candidate_sha>` exits `0` (`0` hits).
    - Full `cd v3 && go vet ./... && go test -race -count=1 ./...` exits `0`.
  - Focused package test per ticket:
    - `P4W2-01`: `cd v3 && go test -race -count=1 ./internal/workitems/...`
    - `P4W2-02` & `P4W2-03`: `cd v3 && go test -race -count=1 ./internal/workitems/... ./cmd/df-items/...`
- **Post-merge Live Deployment & Hub Watchdog Gate (`D-118`):**
  1. Build `~/.local/bin/df-items` from `v3/cmd/df-items` on `cloud-worker` (remote SSH client mode; verify `cloud-worker` never creates a local `work-items.db`).
  2. **Separate Hub-Side Deployment & `night-watchdog` Gate (`cloud-hub`, host files outside this repo plan):**
     - Install `~/.local/bin/df-items` on `cloud-hub` and verify `stat -c '%a'` is `700`/`600` on `~/.local/state/darkfactory` and `~/.local/state/darkfactory/work-items.db`.
     - Wire the `cloud-hub` `night-watchdog` fail-soft hook: accept `pending-handoffs.json` entries both with and without optional `item_id`; in the morning report invoke BOTH `df-items list --status open,in_progress,needs_you,waiting --json` AND `df-items list --due-waiting --json` with a `5s` timeout (logging exactly 1 warning line on missing binary, error, or timeout and continuing the normal tick fail-soft).
     - Require `night-watchdog self-test` (covering due vs acknowledged reminders, optional `item_id` present/absent, and missing-binary/error/5s-timeout fail-soft single warning + continuing tick) PLUS live E2E lifecycle proof (`add -> link -> set waiting -> ack-checkback -> done` across `cloud-hub` and `cloud-worker` SSH). Record hub-side deployment honestly as pending until executed and evidenced on `cloud-hub`.
- **Rollback:**
  - Remove or restore prior `~/.local/bin/df-items` binary on `cloud-worker` and `cloud-hub`; disable `night-watchdog` `df-items` hook if active; preserve `~/.local/state/darkfactory/work-items.db` backup; revert via a new `git revert` commit (never `git push --force`).
