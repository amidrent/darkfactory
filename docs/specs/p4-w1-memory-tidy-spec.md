# P4-W1A: Platform v4 Wave 1 — Standalone `df-memory-tidy` CLI and `D-150` Runtime Cleanup (`darkfactory`)

## 1. Context and Goal

This is the repository-relative Stage 2 specification for **Platform v4 Wave 1A** (§0.1, §1.1, §1.3, and §5 of the owner-approved Platform v4 master contract `v1.3`, plus `D-150`). It delivers the standalone, toolless nightly memory tidy-up CLI (`ops/memory-tidy/` -> `~/.local/bin/df-memory-tidy`) with single-writer `append` lock serialization and crash-safe two-phase commits, and removes the banned `deepseek-v4-pro` mapping from `v3/internal/runtime/cli.go` (`D-150`).

Host-local `hc-space` (`~/.local/bin/hc-space`) `LESSONS.md` read-hook changes are strictly separated into a standalone host plan (Plan 1B) and are NOT part of this repository `EnqueuePlan`.

## 2. Hard Architectural Invariants & Boundary Rules

1. **ZERO modifications to `v3/internal/book/` or `v3/internal/engine/`:**
   - Mechanical gate on every ticket and final merge: `git diff --name-only <base>..HEAD -- v3/internal/book/ v3/internal/engine/` MUST output `0` lines.
   - `ops/memory-tidy/` is a standalone zero-dependency Go module (`module df-memory-tidy`, Go 1.27 stdlib only), making imports from `df3/internal/book` or `df3/internal/engine` structurally impossible (also verified by an automated Go import-boundary test in `ops/memory-tidy/tidy_test.go`).
2. **Do NOT touch `hilbert-agent`:** `df-memory-tidy` is strictly standalone for `LESSONS.md` targets and never touches `hilbert-agent/scripts/memory/night.ts`.
3. **Zero secrets/PII & `0600`/`0700` permissions:**
   - All directories created/managed by `df-memory-tidy` (`.tidy-backups/`, `memory/`, receipts parent dir) MUST enforce mode `0700`.
   - All files created/written by `df-memory-tidy` (target source, `<stem>.archive.md`, `memory/<topic>.md`, `<target>.tidy.lock`, `.tidy-tx-<run_id>.json`, temp files, backups in `.tidy-backups/`, receipts JSONL) MUST enforce mode `0600`.
   - Never print or log credentials, HTTP auth headers, or raw provider credential store values.

## 3. Functional Specification (`ops/memory-tidy/`)

### 3.1. CLI Surface & Exit Codes
- Binary: `df-memory-tidy` built from `ops/memory-tidy/`.
- Exit codes (deterministic, fail-closed):
  - `0`: success (`ok`, `noop`, or `dry_run`).
  - `2`: invalid arguments, banned model (`deepseek-v4-pro`), or forbidden / non-owned target path.
  - `3`: provider HTTP error, timeout, malformed JSON, schema violation, or cap rejection (fail-closed, zero mutations).
  - `4`: `secret_detected` pre-flight abort (zero HTTP calls, zero mutations).
  - `5`: `unsafe_path` symlink, hardlink (`st_nlink != 1`), or non-regular file violation.
  - `6`: `aborted_concurrent_edit` full-snapshot CAS mismatch (zero source mutations).
- Subcommands:
  1. **`df-memory-tidy append <target> --entry "<text>" [--host-role worker|hub] [--json]`:**
     - Validates single-writer host ownership and hard-exclusions (exit `2` on violation).
     - Enforces dirfd `O_DIRECTORY | O_NOFOLLOW` confinement + `O_NOFOLLOW`/`S_ISREG`/`st_nlink == 1`/`0600` (exit `5` on violation).
     - Acquires exclusive `flock` on dirfd-opened `<target>.tidy.lock` (`0600`) so automated writers serialize with `tidy`.
     - Rejects entries containing secrets (`exit 4`) or empty text (`exit 2`).
     - Normalizes entry as a logical top-level Markdown bullet (`- ...`), appends cleanly via temp-file + `fsync` + `renameat` + `fsync(parent_dirfd)` (`0600`), releases lock, and prints JSON receipt.
  2. **`df-memory-tidy tidy <target> [--dry-run] [--host-role worker|hub] [--receipts <path>] [--model <id>] [--endpoint <url>] [--api-key-env <VAR>] [--auth-file <path>] [--json]`:**
     - Default `--host-role` from `DF_TIDY_HOST_ROLE` (or `worker` when unset); default `--receipts`: `~/.local/state/darkfactory/tidy-up-receipts.jsonl`; default `--model`: `deepseek-v4.1-flash`; default `--endpoint`: `https://opencode.ai/inference/go/openai/v1/chat/completions`.
     - Runs the full Fail-Closed Tidy Protocol (§3.3).

### 3.2. Single-Writer Host Ownership & Hard-Exclusions (`exit 2`)
- **Hard-excluded paths (NEVER writable regardless of `--host-role`):**
  - Any path under `~/.config/darkfactory/canon/` (read-only mirrors).
  - Any owner canon filename: `owner-decisions-active.md`, `owner-decisions-history.md`, `owner-taste.md`, `NORTH_STAR.md` (at any directory depth).
- **Single-writer host allowlist (using configurable `--hub-root`, default `~/darkfactory-hub`, and `--state-root`, default `~/.local/state`, so tests supply temp directories cleanly while production runs use defaults):**
  - When `--host-role hub`: ONLY `<hub_root>/LESSONS.md` is permitted.
  - When `--host-role worker`: ONLY `<state_root>/<repo_slug>/LESSONS.md` (where `<repo_slug>` matches `^[a-z0-9][a-z0-9._-]{0,63}$`, and explicitly excludes `canon`) is permitted.
  - Any target outside the owning host's allowlist or matching a hard-excluded path aborts immediately with `exit 2` before opening any lock or network connection.

### 3.3. End-to-End Filesystem Confinement (`exit 5: unsafe_path`)
- Open the trusted parent directory of `<target>` (and the trusted parent directory of `--receipts`, plus `.tidy-backups` and `memory` subdirectories created via `mkdirat(..., 0700)`) using `openat` with `O_DIRECTORY | O_NOFOLLOW` (descending component-by-component without following any symlink).
- On EVERY read or written file — target source, `<stem>.archive.md`, `memory/<topic>.md`, `<target>.tidy.lock`, `.tidy-tx-<run_id>.json`, `<target>.tmp.<run_id>`, `.tidy-backups/<stem>.<run_id>.bak`, and `tidy-up-receipts.jsonl`:
  - Open via `openat(dirfd, name, flags | O_NOFOLLOW, 0600)`.
  - `fstat` the opened fd and verify `S_ISREG(st.Mode)` AND `st.Nlink == 1`.
  - Enforce `0600` file permissions via `fchmod(fd, 0600)` on created/written files (and reject/fail-closed if symlink `ELOOP` or `st.Nlink != 1` or non-regular file).
  - Any symlink or hardlink alias anywhere aborts fail-closed with `exit 5` (`unsafe_path`).

### 3.4. Fail-Closed Tidy Protocol
1. **Acquire Lock & Crash Recovery First (all 3 commit boundaries):**
   - Acquire exclusive `flock` on dirfd-opened `<target>.tidy.lock`.
   - Scan parent dirfd for any leftover `.tidy-tx-<prev_run_id>.json` (strictly matching `^\.tidy-tx-[A-Za-z0-9_-]+\.json$`). For each leftover transaction file:
     - Read via `O_NOFOLLOW`, parse `{run_id, pre_sha256, post_sha256, archive_file, archive_block_sha256, demote_targets: [{file, block_sha256}]}`.
     - Inspect current target source SHA-256 and `tidy-up-receipts.jsonl` (checking whether `prev_run_id` is already recorded):
       - **Boundary 3 (post-receipt, pre-cleanup):** If `prev_run_id` is already present in `tidy-up-receipts.jsonl` -> remove `.tidy-tx-<prev_run_id>.json` cleanly (`unlinkat` + `fsync(dirfd)`), no-op on source/archive/demote.
       - **Boundary 2 (post-rename, pre-receipt):** Else if current target `sha256 == tx.post_sha256` -> append the idempotent receipt for `prev_run_id` (`0600`, `fsync`) to `tidy-up-receipts.jsonl` and remove `.tidy-tx-<prev_run_id>.json` without re-appending archive/demote blocks.
       - **Boundary 1 (pre-rename crash):** Else (target was NOT swapped): for `<stem>.archive.md` and every `demote_targets[].file`, inspect framed markers `<!-- tidy-run:<prev_run_id>:begin -->` and `<!-- tidy-run:<prev_run_id>:end sha256=<hex> -->`:
         - Any `:begin` frame lacking a matching `:end sha256=<expected_hex>` (partial write crash) OR any complete `:begin`..`:end` frame whose source swap never occurred is rolled back by truncating/removing the `<prev_run_id>` frame cleanly via temp-file + `fsync` + `renameat` + `fsync(dirfd)` (preserving all prior content byte-for-byte!).
         - Remove `.tidy-tx-<prev_run_id>.json` (`unlinkat` + `fsync(dirfd)`).
2. **Secret Pre-Flight (`exit 4: secret_detected`):**
   - Snapshot full target file bytes and stat metadata `(pre_sha256, st_ino, st_size, st_mtime_ns)` via confined dirfd.
   - Scan full source with the `personal-intel/src/memory/sanitize.mjs` credential pattern set (private key PEM headers, `Bearer`/`Basic` auth tokens, URL embedded `user:pass@`, credential key/token/password/secret assignments, provider prefixes `AIza`/`sk-`/`ghp_`/`gho_`/`ghu_`/`ghs_`/`ghr_`/`github_pat_`/`glpat-`/`xox[baprs]-`, AWS `AKIA`/`ASIA`, JWT `eyJ...`, Telegram bot token `\d{7,12}:[A-Za-z0-9_-]{20,}`).
   - Any match aborts immediately with `exit 4` (`secret_detected`) BEFORE any outbound HTTP request and with zero file modifications.
3. **Logical-Entry Parser & Closed `keep(entry)` Predicate:**
   - Parse target into immutable structural blocks (top-level/section headings `#`..`###`, blockquotes, blank separators) and logical bullet entries: each top-level bullet line starting with `- ` plus any immediately following indented continuation lines (`  ...` or `\t...`).
   - Assign each logical entry a deterministic ID `E<idx>#<sha256_first6>` (1-based `idx`, first 6 lowercase hex chars of SHA-256 of the exact entry text).
   - Closed ordered `keep(entry)` regex list (protected iff ANY matches):
     1. `\bD-\d+\b`
     2. `Hard Red Stop`
     3. `\bNEVER\b`
     4. `\bALWAYS\b`
     5. `\[PINNED\]`
     6. `\[OWNER\]`
   - If protected entries alone exceed 80 lines, keep ALL entries untouched, set `protected_overflow: true`, and either skip proposing deletions/demotions on protected entries or emit `"protected_overflow": true` in the result/receipt without modifying protected lines.
4. **Direct Zero-Tool HTTP JSON Proposal:**
   - Generate a random cryptographic hex nonce `<nonce>` and wrap source entries inside `<<<DATA_ONLY_<nonce>>>` ... `<<<END_DATA_ONLY_<nonce>>>`.
   - Call the configured OpenAI-compatible chat-completions endpoint (`https://opencode.ai/inference/go/openai/v1/chat/completions` by default, model `deepseek-v4.1-flash`, NEVER `deepseek-v4-pro` — reject `deepseek-v4-pro` fail-closed with `exit 2`!) with:
     - `tools: []` (explicit empty slice in JSON payload, NEVER an agent CLI),
     - `response_format: {"type": "json_object"}`,
     - `max_tokens: 2048` (strictly `<= 2048`),
     - HTTP timeout `45s`,
     - headers: standard HTTP auth header using the provider credential, `Content-Type: application/json`, and `x-opencode-session: <uuid>` (required by `opencode-go`).
   - Read credential from `--api-key-env` (default `OPENCODE_GO_API_KEY`) or fallback `--auth-file` (defaulting to the Pi agent provider credentials file under `~/.pi/agent/`, `opencode-go` entry, opened `O_NOFOLLOW`, never logged).
5. **Closed Op Schema & Exact Cap Validation (`exit 3` on any violation, zero writes):**
   - Expected JSON object: `{"ops": [...]}`. Reject unknown op kinds (NO `add`, NO `reword`, ONLY `merge`, `retire`, `demote`).
   - Op rules:
     - `{"op":"merge","entries":[...],"keep":"E..."}`: `len(entries) >= 2`, `keep ∈ entries`, all entries distinct (`len(set) == len(entries)`). Keeps the exact verbatim text of `keep` and retires the other `len(entries)-1` entries to archive.
     - `{"op":"retire","entry":"E...","reason":"stale|done|superseded|duplicate"}`: closed enum for `reason`; archives the entry.
     - `{"op":"demote","entries":[...],"topic":"^[a-z0-9][a-z0-9-]{0,40}$"}`: `len(entries) >= 1`, all entries distinct; moves entries verbatim to `memory/<topic>.md`.
   - **Global Disjointness:** Every `E<idx>#<hash6>` may appear in **AT MOST ONE** op across the entire batch AND at most once inside its own op!
   - **Integrity & Protection:** Every referenced ID MUST exist in the current parsed entry table with exact hash match, and MUST have `keep(entry) == false`.
   - **Exact Caps (`N = total logical entries BEFORE tidy`):**
     - Loss count (`total_removed` = sum of `len(entries)-1` across `merge` + count of `retire`): MUST satisfy `total_removed <= (0 if N <= 5 else 2 if N < 20 else floor(0.15 * N))`.
     - Demote count (`total_demoted` = sum of `len(entries)` across `demote`): MUST satisfy `total_demoted <= (0 if N <= 5 else max(2, floor(0.25 * N)))`.
   - If `--dry-run` is set: stop after validation, write ZERO files, and emit JSON summary including `status: "dry_run"`, `protected_overflow`, `ops`, `total_removed`, `total_demoted`.
   - If `len(ops) == 0`: emit JSON summary with `status: "noop"`, `protected_overflow`, exit `0` without mutating source.
6. **Full-Snapshot CAS + Backup + Two-Phase Commit:**
   - Re-open/re-stat/re-hash target source via confined dirfd (`O_NOFOLLOW`) AFTER receiving the HTTP response. Verify `(sha256, st_ino, st_size, st_mtime_ns)` STILL match the pre-call snapshot. On any mismatch -> abort cleanly with `exit 6` (`aborted_concurrent_edit`) and zero writes!
   - Step 1: Write backup copy of original bytes to `.tidy-backups/<stem>.<run_id>.bak` (`0600`, `fsync`).
   - Step 2: Compute new source bytes (`post_sha256`) and exact framed blocks (`<!-- tidy-run:<run_id>:begin -->\n<content>\n<!-- tidy-run:<run_id>:end sha256=<block_sha256> -->\n`) for `<stem>.archive.md` and each `memory/<topic>.md`. Persist `.tidy-tx-<run_id>.json` (`0600`, `fsync`).
   - Step 3: Append framed blocks to `<stem>.archive.md` and `memory/<topic>.md` (`0600`, `fsync`), then **read back from disk and verify** the exact `:begin`..`:end sha256=<hex>` framing and SHA-256 BEFORE touching source!
   - Step 4: Write new source to `<target>.tmp.<run_id>` (`O_NOFOLLOW`, `0600`, `fsync`), re-verify `(st_ino, st_size, st_mtime_ns)` of live target right before `renameat` (if modified by an unlocked manual edit -> remove temp file, leave `.bak` intact, abort `exit 6` `aborted_concurrent_edit`!), atomically `renameat` + `fsync(parent_dirfd)`.
   - Step 5: Append JSONL receipt (`run_id`, `target`, `host_role`, `status`, `pre_sha256`, `post_sha256`, `total_entries`, `total_removed`, `total_demoted`, `protected_overflow`, `at_utc`) to `tidy-up-receipts.jsonl` (`0600`, `fsync`) and delete `.tidy-tx-<run_id>.json` (`unlinkat` + `fsync(parent_dirfd)`).

### 3.5. `D-150` Runtime Cleanup (`v3/internal/runtime/cli.go`)
- Remove `"deepseek-v4-pro"` from `PiModelSpec` in `v3/internal/runtime/cli.go` (only `"deepseek-v4.1-flash"` maps to `"opencode-go/" + s.Model`; `"deepseek-v4.1-flash-free"` stays mapped to `"opencode-zen/"`).
- Update `v3/internal/runtime/persist_test.go` (`TestPiModelSpecAndDeepSeekLaunch`) to assert `deepseek-v4-pro` is NOT mapped to `opencode-go/deepseek-v4-pro`, and remove the `"opencode-go/deepseek-v4-pro"` test case from `v3/internal/runtime/bwrap_linux_test.go`.
- Do NOT touch `v3/internal/runtime/policy.go`, `v3/ops/cutover/fleet-prod.json`, `v3/internal/engine/`, or `v3/internal/book/` so `v3/internal/{book,engine}/` remains strictly `0` lines changed and all `v3` Go tests stay 100% green.

## 4. Ticket Breakdown (3 Cohesive Atomic Tickets)

1. **`P4W1-01` (4 files):** `ops/memory-tidy/{go.mod,fsutil.go,protocol.go,main.go}` — standalone zero-dep Go CLI implementing `append` and `tidy` with full dirfd confinement, secret pre-flight, `keep(entry)` protection, closed 3-op schema & caps, direct zero-tool HTTP client, full-snapshot CAS, and 3-boundary crash recovery.
2. **`P4W1-02` (`depends_on: ["P4W1-01"]`, 3 files):** `ops/memory-tidy/tidy_test.go` + `ops/memory-tidy/systemd/df-memory-tidy.{service,timer}` — full `-race` unit + fault-injection test suite (concurrent edit CAS, partial archive crash, post-rename/missing-receipt & post-receipt/present-tx recovery, symlink/hardlink aliases on target/archive/temp/backup/receipt, intra-op & cross-op duplicate IDs, secret canary with 0 HTTP calls, 81-line protected overflow, 15% loss / 25% demote / `N<=5` caps, hard-excluded canon/mirror paths, `0600`/`0700` permissions, `append` lock serialization, zero-tool HTTP mock, and Go import-boundary test) + `03:30 UTC` systemd timer/service units.
3. **`P4W1-03` (independent parallel ticket, 3 files):** `v3/internal/runtime/{cli.go,persist_test.go,bwrap_linux_test.go}` — remove banned `deepseek-v4-pro` mapping per `D-150` without touching `v3/internal/{book,engine}/`.

## 5. Verification, Deployment & Rollback Runbook

- **Per-ticket L1:**
  - `cd v3 && go vet ./... && go test -race -count=1 ./...` exits `0`.
  - For `P4W1-01` and `P4W1-02`: `cd ops/memory-tidy && go vet ./... && go test -race -count=1 ./...` exits `0`.
  - **Hard invariant gate:** `git diff --name-only <base>..<candidate_sha> -- v3/internal/book/ v3/internal/engine/` outputs `0` lines.
  - **Hygiene gate:** `dfc hygiene-check --repo <dir> --range <base>..<candidate_sha>` exits `0` (`0` hits).
- **Post-merge Live Deployment & Verification (`D-118`, `cloud-worker`):**
  1. Build `~/.local/bin/df-memory-tidy` from `ops/memory-tidy/` (`go build -o ~/.local/bin/df-memory-tidy .`).
  2. Migrate legacy `~/.local/state/armwrestling/LESSONS.md` to canonical `~/.local/state/armwrestling-world-model/LESSONS.md` (`0700` dir, `0600` file, preserving content byte-for-byte).
  3. Verify `stat -c '%a'` is `700`/`600` on `~/.local/state/darkfactory` and managed `LESSONS.md` files.
  4. Run live `df-memory-tidy tidy ~/.local/state/autoresearcher/LESSONS.md --dry-run --json` against real `opencode-go/deepseek-v4.1-flash` and verify `0` mutations and valid JSON output.
  5. Install and enable `df-memory-tidy.service` + `df-memory-tidy.timer` (`03:30 UTC`) on `cloud-worker` (`systemctl --user is-enabled df-memory-tidy.timer == enabled`), and document the hub-side timer install for `~/darkfactory-hub/LESSONS.md`.
- **Rollback:**
  - Stop/disable `df-memory-tidy.timer`, remove `~/.local/bin/df-memory-tidy` (or restore prior backup binary), restore any `LESSONS.md` from `.tidy-backups/<stem>.<run_id>.bak` if needed, and revert via a new `git revert` commit (never `git push --force`).
