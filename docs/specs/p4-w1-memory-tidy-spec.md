# P4-W1A: Platform v4 Wave 1 — Standalone `df-memory-tidy` CLI and `D-150` Runtime Cleanup (`darkfactory`)

## 1. Context, Goal & Pre-Enqueue Wave Gate (Stage 2 Pre-Flight)

This is the repository-relative Stage 2 specification for **Platform v4 Wave 1A** (§0.1, §1.1, §1.3, and §5 of the owner-approved Platform v4 master contract `v1.3`, plus `D-150`). It delivers the standalone, toolless nightly memory tidy-up CLI (`ops/memory-tidy/` -> `~/.local/bin/df-memory-tidy`) with single-writer `append` lock serialization and crash-safe two-phase commits, and removes the banned `deepseek-v4-pro` CLI route (`D-150`).

Host-local `hc-space` (`~/.local/bin/hc-space`) `LESSONS.md` read-hook changes are strictly separated into a standalone host plan (Plan 1B) and are NOT part of this repository `EnqueuePlan`.

### Pre-Enqueue Wave Gate (Outside `plan.json` Schema)
Stage 3 spec review of Wave 1A may proceed independently, **but Stage 4 `dfc enqueue` of Wave 1A MUST remain held** until ALL of the following pre-flight receipts are verified on disk:
1. **External 2-repo `dfc` proof (`D-148`, satisfied):** `lh-interview-coach` (`book.Proof P50`, `main @ 52d5c99e`, 428/428 tests) and `agent-catalog` (`book.Proof P51`/`P52`, `main @ 12c5f48`, 9/9 Go `-race` packages + `lint.py` 0 errors, pushed to `origin/main`).
2. **Glass-Box `docs/ARCHITECTURE.md` gate (`D-148`, satisfied):** `main @ bd40a865` verified `grep -c 'board_pipeline' docs/ARCHITECTURE.md == 0`.
3. **Wave 0 (`agent-catalog`) exit evidence (REQUIRED BEFORE WAVE 1A ENQUEUE):** Wave 0 (`P4W0-01..05`) merged to `agent-catalog` `main`, passing `go test -race ./...`, `python3 scripts/lint.py`, `catalog lint --root .`, routing evals for all 4 ops recipes, AND revision-matched `catalog status` + `catalog sync --verify` receipts across all 3 hosts (`cloud-worker`, `laptop`, `cloud-hub`). Any missing Wave 0 receipt holds Stage 4 `dfc enqueue` of Wave 1A.

## 2. Hard Architectural Invariants & Boundary Rules

1. **ZERO modifications to `v3/internal/book/` or `v3/internal/engine/`:**
   - Mechanical gate on every ticket and final merge: `git diff --name-only <base>..<candidate_sha> -- v3/internal/book/ v3/internal/engine/` MUST output `0` lines.
   - `ops/memory-tidy/` is a standalone zero-dependency Go module (`module df-memory-tidy`, Go 1.27 stdlib only), making imports from `df3/internal/book` or `df3/internal/engine` structurally impossible (also verified by an automated Go import-boundary test in `ops/memory-tidy/tidy_test.go`).
   - `df-memory-tidy` NEVER opens, reads, or writes `book.db`.
2. **Do NOT touch `hilbert-agent`:** `df-memory-tidy` is strictly standalone for `LESSONS.md` targets and never modifies `hilbert-agent/scripts/memory/night.ts`.
3. **Zero secrets/PII & strict `0600`/`0700` permissions (both validation and creation):**
   - Managed directories (`~/.local/state/darkfactory`, `<state_root>/<repo_slug>`, `.tidy-backups/`, `memory/`, hub root when created) MUST have mode `0700` (`st.Mode & 0777 == 0700`).
   - Existing AND newly created managed files (target source, `<stem>.archive.md`, `memory/<topic>.md`, `<target>.tidy.lock`, `.tidy-tx-<run_id>.json`, temp files, backups in `.tidy-backups/`, receipts JSONL) MUST have mode `0600` (`st.Mode & 0777 == 0600`).
   - **Fail-closed mode validation on existing inputs:** Before reading/transmitting source text or performing mutations (including `--dry-run` and `noop`), validate existing target file mode (`== 0600`) and managed parent directory mode (`== 0700`). A permissive file (e.g., `0644`) or directory (e.g., `0755`) MUST abort fail-closed with `exit 5` (`unsafe_path`), zero outbound HTTP calls, and ZERO silent `chmod`!
   - Never print or log credentials, HTTP auth headers, or raw provider credential file contents.

## 3. Functional Specification (`ops/memory-tidy/`)

### 3.1. CLI Surface, Precedence & Exit Codes
- Binary: `df-memory-tidy` built from `ops/memory-tidy/`.
- Exit codes (deterministic, fail-closed):
  - `0`: success (`ok`, `noop`, or `dry_run` with zero mutations).
  - `2`: invalid arguments, unrecognized/missing host identity, unapproved/banned model or provider destination, forbidden/hard-excluded path, or non-owned / non-canonical target.
  - `3`: provider HTTP error, redirect rejection, timeout, malformed JSON, schema violation, or cap rejection (fail-closed, zero source mutations).
  - `4`: `secret_detected` abort — zero HTTP calls and zero new tidy commit/backup/journal/frame/receipt writes (Phase 0 pre-flight abort performs strictly zero filesystem writes including no lock creation; Phase 1 post-lock abort occurs only if a secret is injected into a previously clean file between Phase 0 and the locked post-recovery snapshot, in which case only lock acquisition and any pre-existing prior-run recovery may have occurred).
  - `5`: `unsafe_path` symlink, hardlink (`st_nlink != 1`), non-regular file, permissive file/dir mode (`!= 0600`/`0700`), or out-of-scope auxiliary/journal destination.
  - `6`: `aborted_concurrent_edit` (early or late full-snapshot CAS mismatch) or `recovery_diverged` (unknown post-crash source hash).
- Production CLI subcommands (NO production CLI flags or caller-spoofable env vars to override host role, `--hub-root`, `--state-root`, `--receipts`, or `--endpoint` — fixture overrides live strictly on the internal Go `Config` struct used by `tidy_test.go` so production callers cannot spoof host identity, redirect receipts to another project's `LESSONS.md`, or exfiltrate credentials to an arbitrary URL!):
  1. **`df-memory-tidy append <target> --entry "<text>" [--json]`:**
     - Resolves trusted production host identity solely from `os.Hostname()` (`cloud-hub` -> `hub`, `cloud-worker` -> `worker`; any unrecognized/empty hostname fails closed with `exit 2`, ignoring any caller env vars like `DF_TIDY_HOST_ROLE`).
     - Runs read-only validation BEFORE lock creation: trusted host ownership & canonical repo check (`exit 2`), secret scan on `--entry` (`exit 4`) and empty-entry check (`exit 2`), existing parent/target mode & dirfd `O_NOFOLLOW` / `S_ISREG` / `st_nlink == 1` check (`exit 5`).
     - Acquires exclusive `flock` on dirfd-opened `<target>.tidy.lock` (`0600`).
     - Resolves any pending `.tidy-tx-*.json` under lock via the exact 3-boundary recovery protocol (§3.4.2) BEFORE appending — if recovery finds a diverged/unknown source hash, refuses to append (`exit 6`) while preserving all committed frames!
     - Normalizes entry as a logical top-level Markdown bullet (`- ...`), writes temp file (`0600`, `fsync`), re-verifies target stat, atomically `renameat` + `fsync(parent_dirfd)`, releases lock, and prints JSON receipt.
  2. **`df-memory-tidy tidy <target> [--dry-run] [--model deepseek-v4.1-flash] [--json]`:**
     - Resolves trusted production host identity solely from `os.Hostname()` (`cloud-hub` -> `hub`, `cloud-worker` -> `worker`; unknown hostname -> `exit 2`) and runs the exact precedence and Fail-Closed Tidy Protocol (§3.4).
  3. **`df-memory-tidy tidy-all [--dry-run] [--json]`:**
     - Resolves trusted production host identity solely from `os.Hostname()` (`cloud-hub` -> `hub`, `cloud-worker` -> `worker`; unknown hostname -> `exit 2`):
       - On `cloud-worker` (`worker` role): scans canonical Git repositories under `~/projects/` (resolving each canonical repo basename via `git -C <dir> rev-parse --git-common-dir`), selects every enrolled project whose `~/.local/state/<repo_slug>/LESSONS.md` exists (ignoring legacy aliases like `armwrestling`), runs `tidy` sequentially on each, and prints a JSON array of per-target results (host, target, timestamp, status/outcome including `noop`).
       - On `cloud-hub` (`hub` role): runs `tidy` on `~/darkfactory-hub/LESSONS.md` and prints the structured result.

### 3.2. Single-Writer Host Ownership, Canonical Repo Mapping & Output Scope (`exit 2` / `exit 5`)
- **Hard-excluded paths (NEVER writable regardless of host role, `exit 2`):**
  - Any path under `~/.config/darkfactory/canon/` (read-only mirrors).
  - Any owner canon filename: `owner-decisions-active.md`, `owner-decisions-history.md`, `owner-taste.md`, `NORTH_STAR.md` (at any directory depth).
  - `book.db` or any path outside the owning target directory and canonical receipts path.
- **Trusted host binding & canonical `<repo_slug>`:**
  - `hub` host role permits ONLY `<hub_root>/LESSONS.md` (`~/darkfactory-hub/LESSONS.md` in production).
  - `worker` host role permits ONLY `<state_root>/<repo_slug>/LESSONS.md` (`~/.local/state/<repo_slug>/LESSONS.md` in production) WHERE `<repo_slug>` matches `^[a-z0-9][a-z0-9._-]{0,63}$`, is NOT `canon`, AND resolves to a real canonical repository basename under `<projects_root>` (`~/projects/` in production) verified via `git rev-parse --git-common-dir` (stripping `.git`, fallback `realpath` only when the candidate directory is a direct non-git project dir under `<projects_root>` — explicitly rejecting the retired legacy alias `armwrestling` once migrated to `armwrestling-world-model`, and rejecting any unrelated slug that has no matching canonical repository!).
- **Strict auxiliary & journal output binding (`exit 5: unsafe_path`):**
  - Production receipts path is fixed to `<state_root>/darkfactory/tidy-up-receipts.jsonl` (never a caller-supplied path; must NOT collide with any target, archive, topic, or `book.db` file).
  - Derived archive filename is strictly `<stem>.archive.md` (i.e. `LESSONS.archive.md`) in the target's parent dirfd.
  - Derived demote filename is strictly `memory/<topic>.md` where `<topic>` matches `^[a-z0-9][a-z0-9-]{0,40}$` inside the target's parent dirfd.
  - During crash recovery, validate every `archive_file` and `demote_targets[].file` stored inside `.tidy-tx-<run_id>.json` against those exact derived filename rules (rejecting `..`, `/`, collisions, or non-topic names with `exit 5` before touching any file!).

### 3.3. End-to-End Filesystem Confinement & Strict Mode Validation (`exit 5: unsafe_path`)
- Open every managed directory (target parent dir, `.tidy-backups/`, `memory/`, receipts parent dir) by component-wise `openat(..., O_DIRECTORY | O_NOFOLLOW)` (zero symlink traversal).
- On EVERY read or written file (target source, `LESSONS.archive.md`, `memory/<topic>.md`, `<target>.tidy.lock`, `.tidy-tx-<run_id>.json`, `<target>.tmp.<run_id>`, `.tidy-backups/<stem>.<run_id>.bak`, and `tidy-up-receipts.jsonl`):
  - Open via `openat(dirfd, name, flags | O_NOFOLLOW, 0600)`.
  - `fstat` the opened fd and require `S_ISREG(st.Mode)`, `st.Nlink == 1`, AND `(st.Mode & 0777) == 0600`.
  - On managed parent/subdirectories (`fstat` on dirfd): require `S_ISDIR(st.Mode)` AND `(st.Mode & 0777) == 0700`.
  - Never silently `chmod` a permissive existing file or directory; fail closed with `exit 5` (`unsafe_path`).

### 3.4. Strict Precedence, Zero-Write Guarantees & Fail-Closed Tidy Protocol
Execution order is strictly deterministic:
1. **Phase 0 — Pure Read-Only Pre-Flight (ZERO filesystem writes — NO lock creation, NO temp files, NO receipt writes, NO HTTP calls):**
   - Validate arguments, model allowlist (`deepseek-v4.1-flash` ONLY; reject `deepseek-v4-pro` and any unapproved model with `exit 2`), and endpoint allowlist (`https://opencode.ai/inference/go/openai/v1/chat/completions` ONLY in production).
   - Validate single-writer host ownership, canonical `<repo_slug>`, hard-exclusions (`exit 2`), and auxiliary output path non-collision (`exit 5`).
   - Open target parent dirfd (`O_DIRECTORY | O_NOFOLLOW`, verify `0700`) and target source (`O_RDONLY | O_NOFOLLOW`, verify `S_ISREG`, `st_nlink == 1`, `0600`). Snapshot full bytes and `(pre_sha256, st_ino, st_size, st_mtime_ns)`.
   - Run full-file secret pre-flight scan (exact `personal-intel/src/memory/sanitize.mjs` regex set: PEM private keys, `Bearer`/`Basic` auth patterns, embedded URL credentials, key/token/password/secret assignments, provider prefixes `AIza`/`sk-`/`gh[pousr]_`/`github_pat_`/`glpat-`/`xox[baprs]-`, AWS `AKIA`/`ASIA`, JWT `eyJ...`, Telegram bot tokens). Any hit aborts immediately with `exit 4` (`secret_detected`), **zero files created/modified (not even `.tidy.lock`) and zero HTTP requests**.
   - If `--dry-run`: scan parent dirfd read-only for any pending `.tidy-tx-*.json`. If a pending journal exists during `--dry-run`, do **NOT** append receipts or unlink the journal — emit `status: "dry_run_pending_tx"` with **zero filesystem mutations** and exit `0`! Otherwise proceed to Parse -> HTTP Proposal -> Schema/Cap Validation -> emit `status: "dry_run"` with **zero filesystem mutations (not even creating a missing `.tidy.lock`)** and exit `0`.
2. **Phase 1 — Exclusive Lock, Shared Receipt Lock & 3-Boundary Crash Recovery (mutating runs only):**
   - Acquire exclusive `flock` on dirfd-opened `<target>.tidy.lock` (`0600`, `fsync(parent_dirfd)` if newly created).
   - Scan parent dirfd for any leftover `.tidy-tx-<prev_run_id>.json` (`^\.tidy-tx-[A-Za-z0-9_-]+\.json$`). Validate all stored filenames inside the journal against §3.2 rules (`exit 5` on invalid names). Each journal records full deterministic receipt metadata: `{run_id, target, host_role, receipt_path, pre_sha256, post_sha256, total_entries, total_removed, total_demoted, protected_overflow, started_utc, archive_file, archive_block_sha256, demote_targets: [{file, block_sha256}]}`.
   - **Shared Receipt Lock Serialization:** Acquire exclusive `flock` on dirfd-opened `<state_root>/darkfactory/tidy-up-receipts.lock` (`0600`, `O_NOFOLLOW`, `S_ISREG`, `st_nlink == 1`, `fsync(receipts_dirfd)` if created) around EVERY receipt tail-repair, `run_id` lookup, and append across BOTH crash recovery AND normal commits (so concurrent targets A and B can NEVER interleave or append onto a torn prefix!).
   - Under `tidy-up-receipts.lock`, validate `tx.receipt_path` equals the host's fixed canonical receipts path; if the canonical receipt file ends with a torn/incomplete trailing JSONL line (lacking `\n` or failing JSON parse), safely truncate ONLY that malformed trailing line via temp+`fsync`+`renameat`+`fsync(receipts_dirfd)` before scanning for `prev_run_id`:
     - **Boundary 3 (post-receipt, pre-cleanup):** If `prev_run_id` is already recorded as a complete JSONL line in the canonical receipt file -> durably **`fsync(receipts_fd)` AND `fsync(receipts_dirfd)`** (closing any complete-but-unsynced page-cache window; if either sync fails, abort WITHOUT unlinking the journal!), release `tidy-up-receipts.lock`, and ONLY THEN `unlinkat(parent_dirfd, tx_name)` + `fsync(parent_dirfd)`.
     - **Boundary 2 (post-rename, pre-receipt):** Else if current target `sha256 == tx.post_sha256` -> append the exact idempotent receipt from the journal (`0600`, `fsync(receipts_fd)` + `fsync(receipts_dirfd)`), release `tidy-up-receipts.lock`, and ONLY THEN `unlinkat(tx_name)` + `fsync(parent_dirfd)` WITHOUT re-appending archive/demote frames!
     - **Boundary 1 (proven pre-rename crash):** Else if current target `sha256 == tx.pre_sha256` -> release `tidy-up-receipts.lock`, remove any partial or complete `<!-- tidy-run:<prev_run_id>:begin -->` .. `<!-- tidy-run:<prev_run_id>:end sha256=<hex> -->` frame from `tx.archive_file` and every `tx.demote_targets[]` cleanly via temp+`fsync`+`renameat`+`fsync(dirfd)` (preserving all prior bytes), then `unlinkat(tx_name)` + `fsync(parent_dirfd)`.
     - **Diverged/Unknown Hash (`current_sha != tx.pre_sha256 && current_sha != tx.post_sha256`):** Release `tidy-up-receipts.lock`; NEVER delete committed archive/demote frames or backups! Preserve all archive/demote frames, backup, and journal intact and abort fail-closed with `exit 6` (`recovery_diverged`) so zero committed lessons or new manual edits can ever be lost!
   - Re-snapshot `(pre_sha256, st_ino, st_size, st_mtime_ns)` after recovery and re-run secret pre-flight if bytes changed: if a secret was injected between Phase 0 and Phase 1, abort fail-closed with `exit 4` (`secret_detected_post_lock`), zero HTTP calls, and zero new backup/journal/frame/source/receipt writes for the current run!
3. **Phase 2 — Logical-Entry Parser & Closed `keep(entry)` Predicate:**
   - Parse target into immutable structural blocks (headings `#`..`###`, blockquotes, blank separators) and logical bullet entries (top-level `- ` line plus immediately following indented continuation lines).
   - Assign deterministic ID `E<idx>#<sha256_first6>` (1-based `idx`, first 6 lowercase hex chars of SHA-256 of exact entry text).
   - Closed ordered `keep(entry)` regex list (protected iff ANY matches): `\bD-\d+\b`, `Hard Red Stop`, `\bNEVER\b`, `\bALWAYS\b`, `\[PINNED\]`, `\[OWNER\]`.
   - If protected entries alone exceed 80 lines, preserve all protected entries untouched and set `protected_overflow: true`.
4. **Phase 3 — Direct Zero-Tool HTTP JSON Proposal (Pinned Provider & No Redirects):**
   - Generate random cryptographic hex nonce `<nonce>` and wrap entries inside `<<<DATA_ONLY_<nonce>>>` ... `<<<END_DATA_ONLY_<nonce>>>`.
   - Send direct HTTP POST to the pinned `opencode-go` chat-completions URL (`https://opencode.ai/inference/go/openai/v1/chat/completions`; HTTP client `CheckRedirect` unconditionally returns an error to block credential/data exfiltration via 3xx redirects; timeout `45s`) with JSON payload `{model: "deepseek-v4.1-flash", tools: [], response_format: {type: "json_object"}, max_tokens: 2048, messages: [...]}` and headers (`Authorization` header built in memory from `OPENCODE_GO_API_KEY` env or `O_NOFOLLOW`-opened Pi provider auth file, `Content-Type: application/json`, `x-opencode-session: <uuid>`).
   - In unit tests, `Config.HTTPClient` / `Config.TestEndpoint` injects a local mock `httptest.Server` with synthetic test keys ONLY (completely decoupled from real production credentials).
5. **Phase 4 — Closed Op Schema, Merge Semantics & Exact Cap Validation (`exit 3`, zero writes):**
   - Expected JSON: `{"ops": [...]}`. Reject unknown op kinds (NO `add`, NO `reword`; ONLY `merge`, `retire`, `demote`).
   - Op definitions:
     - `{"op":"merge","entries":[...],"keep":"E..."}`: `len(entries) >= 2`, `keep ∈ entries`, all elements in `entries` distinct (`len(set(entries)) == len(entries)`). **`keep` selects which member of `entries` stays verbatim in the source and is NOT counted as a second consumption of that ID!** The remaining `len(entries)-1` members are archived.
     - `{"op":"retire","entry":"E...","reason":"stale|done|superseded|duplicate"}`: archives the entry.
     - `{"op":"demote","entries":[...],"topic":"^[a-z0-9][a-z0-9-]{0,40}$"}`: `len(entries) >= 1`, all elements in `entries` distinct; moves entries verbatim to `memory/<topic>.md`.
   - **Global Disjointness:** Across all ops in the batch, the set of consumed IDs (`entries` for `merge`/`demote`, `{entry}` for `retire`) MUST be pairwise disjoint (no ID appears in more than one op, nor twice inside one op's `entries` list).
   - **Integrity & Protection:** Every referenced ID MUST exist in the parsed table with exact hash match and `keep(entry) == false`.
   - **Exact Caps (`N = total logical entries BEFORE tidy`):**
     - `total_removed` (= sum of `len(entries)-1` for `merge` + count of `retire`) `<= (0 if N <= 5 else 2 if N < 20 else floor(0.15 * N))`.
     - `total_demoted` (= sum of `len(entries)` for `demote`) `<= (0 if N <= 5 else max(2, floor(0.25 * N)))`.
   - If `len(ops) == 0`: release lock, emit JSON summary (`status: "noop"`, `protected_overflow`), exit `0` with zero source/archive/backup mutations.
6. **Phase 5 — Early CAS + Durable Backup-First Two-Phase Commit + Late CAS:**
   - **Early CAS (before ANY backup, journal, or frame write):** Re-open/re-stat/re-hash target source via confined dirfd (`O_NOFOLLOW`, `0600`). If `(sha256, st_ino, st_size, st_mtime_ns)` differs from Phase 1 snapshot -> abort cleanly with `exit 6` (`aborted_concurrent_edit`) and **ZERO backup/journal/frame/source writes**!
   - **Durability Fence 1 (Durable Backup First — per master contract §1.3):** Ensure `.tidy-backups/` (`mkdirat(..., 0700)` + `fsync(parent_dirfd)` if newly created) and write original source bytes to `.tidy-backups/<stem>.<run_id>.bak` (`0600`, `fsync(bak)` + `fsync(backups_dirfd)`) BEFORE publishing any transaction journal!
   - **Durability Fence 2 (Durable Journal Second):** Compute `post_sha256` and exact framed blocks (`<!-- tidy-run:<run_id>:begin -->\n<content>\n<!-- tidy-run:<run_id>:end sha256=<block_sha256> -->\n`). Write `.tidy-tx-<run_id>.json` (`0600`, `fsync(tx)`) and **`fsync(parent_dirfd)`** BEFORE writing any archive or demote frame!
   - **Durability Fence 3 (Durable Framed Destinations + Read-Back Third):**
     - Append framed archive block to `LESSONS.archive.md` (`0600`, `fsync(archive)` + `fsync(parent_dirfd)`).
     - For each demote target, ensure `memory/` (`mkdirat(..., 0700)` + `fsync(parent_dirfd)` if newly created) and append framed block to `memory/<topic>.md` (`0600`, `fsync(topic)` + `fsync(memory_dirfd)`).
     - **Read back from disk and verify** exact `:begin`..`:end sha256=<expected_hex>` framing and SHA-256 on every written archive/topic file BEFORE touching source!
   - **Durability Fence 4 (Late CAS + Atomic Source Swap Fourth):**
     - Write new source to `<target>.tmp.<run_id>` (`O_NOFOLLOW`, `0600`, `fsync(tmp)`).
     - **Late CAS:** Re-stat live target source right before `renameat` — if `(st_ino, st_size, st_mtime_ns)` changed (unlocked concurrent manual edit) -> `unlinkat(tmp)` + `fsync(parent_dirfd)`, leave `.bak` and `.tidy-tx` intact for safe inspection/recovery (never overwriting the manual edit!), and abort with `exit 6` (`aborted_concurrent_edit`).
     - Atomically `renameat(parent_dirfd, tmp, parent_dirfd, target_name)` + **`fsync(parent_dirfd)`**.
   - **Durability Fence 5 (Shared-Lock Receipt Repair + Durable Receipt Fifth -> Unlink Journal Sixth):**
     - Ensure canonical receipts dir (`0700`, `fsync` if created), acquire exclusive `flock` on `tidy-up-receipts.lock`, repair any torn trailing JSONL line if present, append JSONL receipt (`0600`, `fsync(receipts_fd)` + **`fsync(receipts_dirfd)`**), release `tidy-up-receipts.lock`.
     - ONLY after receipt file and directory durability succeed: `unlinkat(parent_dirfd, tx_name)` + **`fsync(parent_dirfd)`**.

### 3.5. `D-150` Runtime Cleanup (`v3/internal/runtime/cli.go`)
- Remove `"deepseek-v4-pro"` from `PiModelSpec` in `v3/internal/runtime/cli.go` so ONLY `"deepseek-v4.1-flash"` maps to `"opencode-go/" + s.Model` (preserving `"deepseek-v4.1-flash-free"` -> `"opencode-zen/"`).
- Update `v3/internal/runtime/persist_test.go` (`TestPiModelSpecAndDeepSeekLaunch`), `v3/internal/runtime/bwrap_linux_test.go`, and `v3/internal/specreview/specreview_test.go` (`TestBuildSandboxArgvOpenCodeGo`) to verify `deepseek-v4.1-flash` still routes to `opencode-go/deepseek-v4.1-flash` while `deepseek-v4-pro` cannot take the banned `opencode-go/deepseek-v4-pro` route.
- Leave `v3/internal/book/`, `v3/internal/engine/`, `v3/internal/runtime/policy.go`, and `v3/ops/cutover/fleet-prod.json` 100% untouched (`0` diff lines in `v3/internal/{book,engine}/`).

## 4. Ticket Breakdown (3 Cohesive Atomic Tickets, Strict `EnqueueTicket` Schema)

1. **`P4W1-01` (4 files):** `ops/memory-tidy/{go.mod,fsutil.go,protocol.go,main.go}` — standalone zero-dep Go CLI (`append`, `tidy`, `tidy-all`).
2. **`P4W1-02` (`deps: ["P4W1-01"]`, 3 files):** `ops/memory-tidy/tidy_test.go` + `ops/memory-tidy/systemd/df-memory-tidy.{service,timer}` — comprehensive `-race` unit, durability-order, and fault-injection test suite + `03:30 UTC` systemd units.
3. **`P4W1-03` (independent parallel ticket, 4 files):** `v3/internal/runtime/{cli.go,persist_test.go,bwrap_linux_test.go}` + `v3/internal/specreview/specreview_test.go` — `D-150` removal of banned `deepseek-v4-pro` CLI route with zero edits to `v3/internal/{book,engine}/`.

## 5. Verification, Live Timer Proof & Rollback Runbook

- **Per-ticket L1 & Hard Invariants:**
  - `git diff --name-only <base>..<candidate_sha> -- v3/internal/book/ v3/internal/engine/` outputs `0` lines.
  - `cd v3 && go vet ./... && go test -race -count=1 ./...` exits `0` (including `TestBuildSandboxArgvOpenCodeGo`).
  - For `P4W1-01` and `P4W1-02`: `cd ops/memory-tidy && go vet ./... && go test -race -count=1 ./...` exits `0`.
  - `dfc hygiene-check --repo <dir> --range <base>..<candidate_sha>` exits `0` (`0` hits).
- **Post-merge Live Deployment & Timer Proof (`D-118`, `cloud-worker`):**
  1. Build `~/.local/bin/df-memory-tidy` from `ops/memory-tidy/`.
  2. Migrate legacy `~/.local/state/armwrestling/LESSONS.md` to canonical `~/.local/state/armwrestling-world-model/LESSONS.md` (`0700` dir, `0600` file, byte-identical), verify `df-memory-tidy` rejects legacy `armwrestling` path (`exit 2`), and verify `stat -c '%a'` is `700`/`600` on all managed state dirs/files.
  3. Run live `df-memory-tidy tidy ~/.local/state/autoresearcher/LESSONS.md --dry-run --json` against real `opencode-go/deepseek-v4.1-flash` (`0` filesystem mutations, valid JSON output).
  4. Install, enable, and start `df-memory-tidy.timer` (`OnCalendar=*-*-* 03:30:00 UTC`) invoking `df-memory-tidy tidy-all --json` on `cloud-worker`: verify `systemctl --user is-active df-memory-tidy.timer == active`, verify `systemctl --user list-timers df-memory-tidy.timer` shows `03:30:00 UTC`, trigger a live run via `systemctl --user start df-memory-tidy.service` (and capture the first scheduled timer run receipt), and verify structured run output / receipt tied to `host=cloud-worker`, canonical targets, timestamp, and outcome (`ok`/`noop`).
  5. Record the `cloud-hub` single-writer timer deployment for `~/darkfactory-hub/LESSONS.md` explicitly as a separate hub-side deployment dependency — documentation alone NEVER closes hub live acceptance until an actual hub-side run receipt is captured.
- **Rollback:**
  - `systemctl --user disable --now df-memory-tidy.timer`, restore prior binary (or remove `~/.local/bin/df-memory-tidy`), restore any `LESSONS.md` from `.tidy-backups/<stem>.<run_id>.bak` if needed, and revert via a new `git revert` commit (never `git push --force`).
