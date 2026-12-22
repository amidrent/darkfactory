# Book cutover — M1-21

**Offline, authorized operator only.** The gate observes user units; it never installs, stops or starts them. Keep a persistent external startup/ingress fence through `--live`. Neither a successful rehearsal nor the CLI's `.migration.enabled` releases writers. No second controller.

**Deployment stop at this revision:** `telemetry-budget.sh` requires a dedicated 20 MiB project-quota directory, while `telemetry.BookStorePath` and `status` resolve a sibling `telemetry.db` next to the Book. Before live use, prove that daemon, quota, serve and status resolve that **same quota-bound store** (dedicated 20 MiB quota directory vs sibling `telemetry.db` path). Pulse, collector, portfolio and `telemetry.RoutingQuota` already bind to the migrated `SourceHeadSHA256` generation via `OpenForBook`/`bookGeneration` (post-M1-20b `61960509`). Do not substitute a second store, symlink, mocked quota check or unverified generation. A lab pass is not D-118.

## Pre-flight

1. Require the approved SHA, independent reviews, release authorization and a staffed rollback window. Record UTC, build and previous executable digests, actual `FragmentPath`, drop-ins, arguments, fleet/config and unit states privately. Save the previous binary/config/unit set and consumer cursors, delivered IDs and outbox state. Inventory **all** automation and timers, including other names and hosts.
2. Preflight generation support on every consumer. Freeze submissions, finish accepted runs/integrations, drain deliveries through the last notification, freeze ACKs, webhooks and pumps. Require a verified `Book.FreezeDeliveries` seal for registered consumers (including webhook); there is no `dfc` freeze subcommand. If the previous controller cannot seal their checkpoints, **stop**. Never synthesize an ACK or edit a fact.
3. Inhibit reactivation and concurrent commands; stop timers, meter, bridge, serve and daemon in that order. Require no leases, runs, pending merges or unresolved deliveries. Close readers and writers. On closed databases require SQLite `PRAGMA wal_checkpoint(TRUNCATE)` → `0|0|0`, then close the checkpoint connection. Never copy or remove open WAL/SHM files. A busy checkpoint, unknown unit or changed source aborts the window.
4. Use Linux with file leases, Python 3.11+, the pinned Go toolchain and canonical absolute paths. Owner-only directories `0700`, data `0600`, no links. Provision `$BACKUPS` on independent durable storage (different device; independently confirm failure domain), `$TELEM` in the enforced 20 MiB project, `$TOOLS` outside Git and a fresh `$GATE` with `guard/`. Reserve space for original, restore, scratch, WAL, backup and rollback; `--reserve-bytes N` adds headroom per filesystem. Ensure the supervisor denies opens on an incomplete journal, missing admission, failed head continuity or `guard/quarantine`, including after reboot.
5. From independent inventory supply `$GATE/baseline.json` with `proofs` (the 64 **original** proof IDs) and `consumers` (exact supported IDs, `[]` only if none), both JSON string arrays. Protect the frozen source head `$SOURCE_HEAD` off-DB. Compare full source verification to that pin and expected proof count, including **all** intervening proofs. Never derive the baseline from the candidate alone.

## Rehearse, swap, admit

From the reviewed checkout, with `$TOOLS`, `$BACKUPS`, `$TELEM` and `$SOURCE_HEAD` set as above:

```bash
set -euo pipefail
umask 077
DB="$HOME/.local/state/df-live/book.db"
GATE="$HOME/.local/state/df-book-gate"
OPS="$PWD/v3/ops/cutover"
(cd v3 && go build -o "$TOOLS/dfc" ./cmd/df3 && go test -c -o "$TOOLS/probe" ./internal/book)
legacy=(--legacy)  # format 0 only; use legacy=() for a format 1 source
"$TOOLS/dfc" book verify --book "$DB" "${legacy[@]}" --json
args=(--book "$DB" --telemetry "$TELEM" --backup-dir "$BACKUPS" --state-dir "$GATE"
      --generation "$SOURCE_HEAD" --dfc "$TOOLS/dfc" --probe "$TOOLS/probe" "${legacy[@]}")
# Append --timer NAME.timer for each additional timer outside the discovered families.
"$OPS/book-cutover.sh" --dry-run "${args[@]}"
```

`--dry-run` plans against the closed source, writes and rolls back **only a private copy**, and saves `rehearsal.json`. Check `kept + dropped = source`, `new = kept + 1`, split members, full equality, all proofs green, cursor mapping, backup digest and restore time. Inspect actual bytes (~5 MiB main; stop and investigate >8 MiB), 20 warmups + 200 reads per path (p50 ≤5 ms, p95 ≤15 ms), cold status, serialization, historical replay and isolated HTTP separately. Review `TestCurrentReadPlan` for singleton/tail plans. Time the entire operator rollback drill too, not just `rollback_ms`.

Only after those checks and a <60 s drill, run **one command at a time**:

1. `"$OPS/book-cutover.sh" --live "${args[@]}"` — repeats the plan, checks rehearsal identity and quota, saves intent and delegates the journaled backup, restore test, staged equality and swap to `dfc book migrate --write`. Require `phase=verified`. Keep the fence. Inspect the private `migration-*/{book.db,manifest.json,cursors.jsonl}`, retained originals, `gate.json` and protected `head.json`. Do not remove staging paths.
2. Check the deployed digest, resolved paths and supervisor. Verify actual read-only status and API/cursor canary, no write-capable clients. Bootstrap `after=0:0` must return `X-Book-Generation: $SOURCE_HEAD`, not the moving head. Non-bootstrap GETs and **all** bridge ACKs need exactly that header; wrong/missing/duplicate → 409 without cursor movement. Reconcile stable identities and delivered IDs, not numeric cursors. Close the canary.
3. With explicit admission authority, `"$OPS/book-cutover.sh" --admit "${args[@]}"` rechecks the pair and pin and durably marks **forward-only**. Only then release the fence and start the approved daemon, serve (with `--head-receipt "$GATE/head.json"`), bridge, meter and timers in dependency order. Rebootstrap consumers before resuming delivery.

## Recovery

**Before admission and before any new write**, including interruption at `prepared`, `backed_up`, `staged`, either rename, `swapped`, `verified` or `enabled`:

- **0–10 s:** keep ingress and starts fenced; stop canary and close all handles. Check the supervisor marker, both journals and production write history.
- **10–25 s:** `"$OPS/book-cutover.sh" --rollback "${args[@]}"` with the same paths, source pin and candidate. `dfc book rollback` recognizes both sides by digest, retains the displaced pair and restores the checkpointed originals. On interruption recheck the journal and retry recovery, never `--live`. Restore the matching saved binary/config/cursor set.
- **25–45 s:** require `rolled_back`, pinned bytes, old head, full verification and previous read-only status. Resume a sealed old generation via the previous controller's `ResumeDeliveries` only after verification.
- **45–59 s:** restart only previous authorized units, prove health and record wall time. A missed deadline, uncertain admission, unmatched pair or nonempty WAL is a stop, not permission to force a copy.

**After admission or any new production write:** quarantine, stop ingress/writers, preserve both heads, WALs, receipts, cursor maps and the complete new tail. Never swap back, delete a journal, or roll back to a retired controller. Repair forward or obtain separate approval for verified lossless tail conversion.

## Nightly verification and D-118

Verify templates with `systemd-analyze --user verify "$OPS"/systemd/df-book-verify.{service,timer}`. Under separate installation authority install both in the user unit directory, reload, run `systemctl --user start df-book-verify.service`, inspect the result and enable `systemctl --user enable --now df-book-verify.timer`. Check `list-timers` and the next actual run (03:15 UTC + ≤10 min jitter, persistent). The service checks the off-DB prefix and full genesis/projection/proofs. Failure requests a stop and latches `guard/quarantine`; verify isolation independently. Never repin a failed head. Repeat full verification on anomaly and before release.

Archive private evidence with UTC, command, exit status, exact SHA and sanitized counts/digests. Complete the emitted checklist: real source and all 64+ proofs, timings and bytes; bounded telemetry including WAL/SHM, zero premature loss; fresh daemon pulse and trusted quotas; signed meter 204 advancing telemetry revision **without changing Book seq**, stale/invalid sample rejected; idle no-churn, wake, first real task green, exactly one consumer ACK with no replay. Record independent owner acceptance separately. Missing evidence means **[CODE ONLY — NOT ENABLED LIVE]**.
