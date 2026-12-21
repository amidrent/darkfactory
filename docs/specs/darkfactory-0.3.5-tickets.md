# Darkfactory 0.3.5 — atomic ticket DAG

**2026-12-21 · DRAFT FOR STAGE 3 REVIEW** · [master specification](darkfactory-0.3.5-master-spec.md) · baseline `30c9f37b7dfb630848cf79be2799c272697d3fa1`. **M1: 67 tickets. M2: 14 tickets.** Stage 2 only. No implementation, installation, live task or promotion is authorized by this document alone.

## Dispatch contract

- Each card is one repository, one outcome, one isolated worktree. `AllowedPaths` are exact root-relative filenames, **not** globs. `(new)` means absent at the specification baseline, including files created by a predecessor. Strip annotations when forming `allowed_paths`. No private paths, deployment output, credentials or evidence files in a worker fence. If the base differs, a required path is missing or an intended new path collides, stop and repin the reviewed packet; do not broaden scope silently.
- `deps` are portfolio gates. Use **one strict single-ticket plan per card**, `plan_id` = lower-case ID prefixed `df035-`, `id_ref` = card ID, `review_mode:dual`, `priority:2`, `field:brownfield` for existing systems, actual stack, title and DoD below. Use `new_service:true` for a new service. Include dossier hashes of satisfied external dependencies in the reviewed intake; within each such plan use `deps:[]`. Never pass cross-request IDs to `engine.Enqueue`, concatenate the whole graph into a plan (limit 25), or rely on a multi-ticket plan creating a publishing role. Run §3.3.1 with project-local spec/plan/tickets and full session, distinct review families and current enrolled model restrictions. New helper flags are usable only after their own activation. Do not invoke code through `track`.
- A dependency means accepted, integrated, clean prerequisite SHA with proof and any named **live gate** met. For the two locked local-only projects, require pinned local acceptance instead, never an automatic merge or push. IDs are stable labels; dispatch by the graph, not numeric order. Independent branches may run in parallel; integrate under the project lock, reverify actual disjoint diffs, tests and lineage after base movement. Shared files always have ordered writers. Deploy cohesive sets only at the indicated gates; earlier component D-118 criteria are collected there, **not** blockers requiring deployment of an incomplete set. Keep the previously verified controller installed until the replacement can pass its cohort gate. Never install from L1. Unverified code remains `[CODE ONLY — NOT ENABLED LIVE]`.
- L1 lines are executable from the named repository root on the worker, **in addition** to its enrolled trusted checks, scoped diff, clean SHA and `dfc hygiene-check` (0 hits). Prepare locked dependencies first (`cd v3 && make deps` for Darkfactory), compatible Node with SQLite, Go, browser, and for relevant cards provision private SDK, Java, local jar and Linux namespaces. New scripts/tests and their exact `--self-test` contracts are deliverables, not commands claimed present today. Pin required additional checks to the trusted verifier before dispatch; deny missing tools, empty or skipped mandatory suites and unexpected exits. Run `cd v3 && go vet ./... && go test -race -count=1 ./...` for Darkfactory code, plus `cd v3 && make check` at phase gates. Heavy checks never on hub.
- Android (M1-52/53): preflight `ANDROID_HOME` (SDK 36, pinned build tools), `JAVA_HOME` (manifest-pinned JDK 17), pinned Gradle on PATH and cached offline Gradle/Maven dependencies. Clean L1 uses only the synthetic unsigned properties below, **no** release config, passwords or keystore. Only an authorized private build may select the §3.5.3 `0600` properties file outside Git via `DF_TWA_BUILD_CONFIG` or `-PtwaConfig=/abs/path` (exactly one). `v3/web/package.json` stays unversioned.
- Every durable map change extends M1-01's `reducer.go` for ordered validation, deep clone, replay and projection equality. For new internal maps the same ticket must strip them in `api.Project()` before embedding `Snapshot.State` and extend `redaction_test.go` (§5). Seed populated maps; require successful authenticated raw JSON from `/api/state?mode=live` and mini (`mode=mini` projection via `/miniapp/api/state?mode=live`), assert forbidden keys and sentinel values absent, not null, and source maps intact. A denied literal `?mode=mini` query does not count.
- Rollback below always means isolate failing capability, preserve the Book/outboxes and evidence, return to last compatible signed manifest or use a separately reviewed revert. No force, destructive reset, arbitrary deployment, simultaneous writers or downgrade over new events. Operations cards deliver **tested executable gates/runbooks**; the operator performs the live part outside Git under existing authorization. Every D-118 line requires timestamp, installed SHA/digest, observed outcome and private evidence hash, not a fixture. Never self-approve.

## Dependency graph

Arrows are all immediate prerequisites, left to right within each branch; forks with a common join are parallel diamonds. Orange nodes mark a longest prerequisite chain by ticket count, **not** a wall-clock estimate. The six project lanes can overlap after their respective gates. `M1-19 → M1-18` and `M1-37 → M1-45` serialize `api/server.go` changes so maps are redacted at introduction, not at activation. M2 has precisely one entrance, M1-67.

```mermaid
flowchart TD
  subgraph M1["M1 · Live portfolio cutover"]
    M1-01 --> M1-08 --> M1-09
    M1-02 --> M1-13
    M1-03 --> M1-04 & M1-05
    M1-09 & M1-10 --> M1-11
    M1-09 --> M1-12
    M1-09 & M1-13 --> M1-14
    M1-14 --> M1-15 --> M1-16 --> M1-17
    M1-12 & M1-17 & M1-26 --> M1-19
    M1-11 & M1-12 & M1-17 & M1-19 --> M1-18
    M1-18 & M1-19 --> M1-20
    M1-18 & M1-20 --> M1-21
    M1-03 & M1-09 --> M1-22
    M1-04 & M1-05 & M1-22 --> M1-23
    M1-17 & M1-23 --> M1-24 & M1-25
    M1-22 --> M1-26
    M1-18 & M1-19 & M1-23 --> M1-27
    M1-20 & M1-27 --> M1-28
    M1-28 --> M1-29
    M1-18 & M1-29 --> M1-30
    M1-21 & M1-24 & M1-25 & M1-30 --> M1-31
    M1-20 & M1-24 & M1-25 --> M1-32
    M1-12 --> M1-33
    M1-31 & M1-32 & M1-33 --> M1-34
    M1-32 & M1-33 --> M1-35
    M1-27 & M1-35 --> M1-36
    M1-35 --> M1-37
    M1-36 & M1-37 --> M1-38
    M1-38 --> M1-39 --> M1-40 --> M1-41
    M1-36 --> M1-42
    M1-34 & M1-41 & M1-42 --> M1-43
    M1-43 --> M1-44
    M1-30 & M1-32 & M1-37 --> M1-45
    M1-28 & M1-36 & M1-45 --> M1-46
    M1-06 --> M1-47 & M1-50 & M1-52
    M1-06 & M1-32 --> M1-48 & M1-49
    M1-30 & M1-45 & M1-47 & M1-48 & M1-49 & M1-50 --> M1-51
    M1-51 & M1-52 --> M1-53
    M1-34 & M1-46 & M1-53 --> M1-54
    M1-30 & M1-41 --> M1-55
    M1-31 --> M1-56
    M1-07 --> M1-57
    M1-34 & M1-35 --> M1-60
    M1-44 --> M1-61 & M1-62 & M1-64 & M1-65
    M1-34 --> M1-63 & M1-66
    M1-54 & M1-61 & M1-62 & M1-64 & M1-65 --> M1-58
    M1-55 & M1-56 & M1-57 & M1-58 --> M1-59
    M1-59 & M1-60 & M1-63 & M1-66 --> M1-67
  end
  M1-67 --> M2-01 & M2-03 & M2-05 & M2-10
  subgraph M2["M2 · Formal and self-healing completeness"]
    M2-01 --> M2-02
    M2-03 --> M2-04
    M2-05 --> M2-06
    M2-04 & M2-06 --> M2-07
    M2-06 --> M2-08 --> M2-09
    M2-10 --> M2-11 --> M2-12
    M2-02 & M2-04 & M2-07 & M2-09 & M2-12 --> M2-13
    M2-13 --> M2-14
  end
  classDef critical stroke:#b45309,stroke-width:3px
  class M1-01,M1-08,M1-09,M1-14,M1-15,M1-16,M1-17,M1-19,M1-18,M1-20,M1-32,M1-35,M1-36,M1-38,M1-39,M1-40,M1-41,M1-43,M1-44,M1-61,M1-58,M1-59,M1-67,M2-05,M2-06,M2-08,M2-09,M2-13,M2-14 critical
```

## M1 — live portfolio cutover

### M1-01 — Canonical Book reducer
- Repo: `darkfactory` · Profile: `hardened` · deps: []
- AllowedPaths: `v3/internal/book/book.go`, `v3/internal/book/reducer.go` (new), `v3/internal/book/reducer_test.go` (new), `v3/internal/book/mixed_test.go`
- Scope & DoD (§3.1.1–2): factor ordered, deterministic application of serialized maps; preserve legacy validation, Changes, History, transient trimming, composite transactions and deep clones. Add the optional queue decision digest field for M1-14. Reject unsupported fact loss.
- L1: `cd v3 && go test -race -count=1 ./internal/book`
- Rollback: revert reducer before format switch; retain legacy replay reader.
- D-118: every protected map and transition matches on a private copy of the live chain at M1-21.

### M1-02 — Bounded operational SQLite writer
- Repo: `darkfactory` · Profile: `hardened` · deps: []
- AllowedPaths: `v3/internal/telemetry/store.go` (new), `v3/internal/telemetry/schema.go` (new), `v3/internal/telemetry/store_test.go` (new)
- Scope & DoD (§3.1.3): implement all seven tables, private WAL setup, page bounds, generation, isolated connections, validation, short transactions and revision counters. No dependency from Book to its telemetry consumer.
- L1: `cd v3 && go test -race -count=1 ./internal/telemetry/...`
- Rollback: close and quarantine operational generation; mark observations unavailable.
- D-118: simultaneous daemon/serve writers operate on the verified sibling store with Book intact.

### M1-03 — Host usage contract and tariff math
- Repo: `darkfactory` · Profile: `hardened` · deps: []
- AllowedPaths: `v3/internal/usage/usage.go` (new), `v3/internal/usage/pricing.go` (new), `v3/internal/usage/usage_test.go` (new)
- Scope & DoD (§3.2.1): typed presence, scoped attestations, exact integer micro-USD and tariff versions; reject malformed, duplicate-conflicting or incomplete accounting. Separate billed charge from allocation.
- L1: `cd v3 && go test -race -count=1 ./internal/usage`
- Rollback: disable tariff estimates, retain authenticated measurements and unknown fields.
- D-118: recompute provider and tariff examples independently from real bounded receipts at M1-34.

### M1-04 — Pi and native Codex readers
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-03]
- AllowedPaths: `v3/internal/usage/pi.go` (new), `v3/internal/usage/codex.go` (new), `v3/internal/usage/jsonl_test.go` (new)
- Scope & DoD (§3.2.1): decode versioned assistant usage vs cumulative deltas. Test cached input, resumed turns, interleaving, repeated snapshots, resets, truncated logs and forged message content.
- L1: `cd v3 && go test -race -count=1 ./internal/usage`
- Rollback: disable affected decoder by version, never substitute transcript totals.
- D-118: one real Pi and one native Codex session reconcile exactly to host counters, no double-counted wrapper.

### M1-05 — AGY and OpenCode adapters
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-03]
- AllowedPaths: `v3/internal/usage/agy.go` (new), `v3/internal/usage/opencode.go` (new), `v3/internal/usage/native_test.go` (new)
- Scope & DoD (§3.2.1): pin real structured metadata versions, cache/reasoning dimensions, unique completed request IDs, rate provenance, absent-price and untrusted-source cases. Unsupported exports remain unknown.
- L1: `cd v3 && go test -race -count=1 ./internal/usage`
- Rollback: disable unverified decoder and retain measured coverage gaps.
- D-118: authenticated AGY and OpenCode runs produce independently reconciled usage; no inferred subscription charge.

### M1-06 — Production design tokens and DAG identity
- Repo: `darkfactory` · Profile: `feature` · deps: []
- AllowedPaths: `v3/web/DESIGN.md`, `v3/web/src/theme.ts`, `v3/web/src/styles.css`, `v3/web/public/icons/icon.svg`, `v3/web/scripts/gen-pwa-icons.mjs`, `v3/web/src/theme.test.ts` (new)
- Scope & DoD (§3.5.2, §6): apply recorded presentation decision to four palettes × three modes, dynamic theme and accessible focus. Attach the recorded owner decision ID closing the §6 Web v2.1 UDN (logo, palette, inbox layout) before locking production icons or defaults. Generate consistent geometric icons, never commit rasters.
- L1: `cd v3/web && npm run typecheck && npm test && npm run build`
- Rollback: restore previous theme resolver and icon manifest together.
- D-118: link the §6 owner decision ID to installed phone and desktop evidence; both follow OS changes and match the approved icons/layout, all modes meet the contrast bound.

### M1-07 — Repair security-watch and ledger drill contract
- Repo: `darkfactory` · Profile: `hardened` · deps: []
- AllowedPaths: `ops/df-sec-watch.mjs`, `ops/df-sec-watch.test.mjs`, `ops/local/df-sec-watch.service.in`, `ops/local/ledger-backup.mjs`, `ops/local/ledger-drill.service.in` (new), `ops/local/ledger-drill.timer.in` (new)
- Scope & DoD (§3.7.5): retire board metadata/expectations, separate real restore drill and verify fresh authenticated receipt in dry-run. Preserve drift failures. Document reviewed private host-key re-pin in unit comments; no auto-baseline.
- L1: `node --test ops/df-sec-watch.test.mjs && node --check ops/local/ledger-backup.mjs`
- Rollback: restore previous watcher and reviewed pins, keep unresolved drift red.
- D-118: real `df-sec-watch.service` returns 0 with approved fingerprints and valid drill; altered private test pin still returns 2.

### M1-08 — Atomic projection writer
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-01]
- AllowedPaths: `v3/internal/book/book.go`, `v3/internal/book/projection.go` (new), `v3/internal/book/projection_test.go` (new), `v3/internal/book/scale_test.go`
- Scope & DoD (§3.1.2): install singleton schema for new Books, hash envelope and restored non-JSON fields; event and compare-and-swap projection share a transaction. Rollback, concurrent writer, empty patch, callback mutation and process death tests; preserve explicit legacy-reader mode.
- L1: `cd v3 && go test -race -count=1 ./internal/book`
- Rollback: do not open new format with old writer; disable activation until M1-21.
- D-118: no split heads after fault rehearsal on actual migrated state; projection checksum agrees with replay.

### M1-09 — Verified hot reads and maintenance fence
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-08]
- AllowedPaths: `v3/internal/book/book.go`, `v3/internal/book/current.go` (new), `v3/internal/book/current_test.go` (new), `v3/internal/book/events.go`, `v3/internal/book/events_test.go`, `v3/internal/book/book_test.go`
- Scope & DoD (§3.1.2, §3.1.4): validate schema, inode, head, tail and snapshot on open/write; implement shared read-only current loader and detached `View(0)` cache. Provide a read-only accessor for the pinned Book directory so M1-16/17 can resolve the sibling store without exposing DB handles. Fence maintenance, preserve historical replay, event prefix verification and FD locking. Include `TestRejectProjectionHeadDrift`.
- L1: `cd v3 && go test -race -count=1 ./internal/book && MODERNC_SQLITE_OFD_LOCK=0 go test -count=1 ./internal/book`
- Rollback: isolate suspect generation and return to compatible fully verified reader.
- D-118: 200-read latency/plan report on worker, corrupt copy denied and live history still exact.

### M1-10 — Make policy-sensitive fixtures explicit
- Repo: `darkfactory` · Profile: `quick` · deps: []
- AllowedPaths: `v3/internal/engine/engine_test.go`, `v3/internal/engine/full_lifecycle_test.go`, `v3/internal/engine/merge_queue_test.go`, `v3/internal/engine/simplify_test.go`, `v3/internal/engine/profile_test.go`, `v3/internal/api/server_test.go`, `v3/internal/release/release_test.go`
- Scope & DoD (§3.4.1): stage positive publication/local-merge fixtures using enrolled IDs on isolated temp remotes. In `profile_test.go` align the publishing helper, intake and bound task IDs when `Push`/`Publish` are true; retain nonpublishing, negative and historical cases. No production allowlist exceptions, no network writes or weakened assertions.
- L1: `cd v3 && go test -race -count=1 ./internal/engine ./internal/api ./internal/release`
- Rollback: revert test-only patch as a unit before allowlist change.
- D-118: acceptance pack links these same scenarios to real allow/deny outcomes at M1-58; tests alone are not live proof.

### M1-11 — Remove duplicate current-state scans
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-09, M1-10]
- AllowedPaths: `v3/cmd/df3/status.go`, `v3/cmd/df3/status_test.go`, `v3/internal/bridge/bridge.go`, `v3/internal/bridge/bridge_test.go`, `v3/internal/scorecard/scorecard.go`, `v3/internal/scorecard/scorecard_test.go`
- Scope & DoD (§3.1.2): migrate `projectStatus`, `ReadOnlyState`, `LoadReadOnly` to verified read-only snapshots without changing filters, permission checks, chain errors or existing JSON contracts. Use an enrolled positive publication fixture in scorecard tests ahead of M1-35.
- L1: `cd v3 && go test -race -count=1 ./cmd/df3 ./internal/bridge ./internal/scorecard`
- Rollback: reinstate verified full scans, never unverified JSON fallback.
- D-118: identical counts, head and filter results via actual status, bridge and scorecard on worker.

### M1-12 — Genesis verifier and `dfc book` entry point
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-09]
- AllowedPaths: `v3/internal/book/verify.go` (new), `v3/internal/book/verify_test.go` (new), `v3/cmd/df3/main.go`, `v3/cmd/df3/book.go` (new), `v3/cmd/df3/book_test.go` (new)
- Scope & DoD (§3.1.2): full replay and reducer equality without cache; CLI checks `release.Green`, current vs explicit legacy modes, head receipt continuity, phase errors and no writes on corruption. Validate current reader before serve warmup.
- L1: `cd v3 && go test -race -count=1 ./internal/book ./cmd/df3`
- Rollback: block activation; use pinned last verified reader on matching generation.
- D-118: verified private legacy head and all original proof IDs; altered interior event fails on test copy.

### M1-13 — Retention, downsampling and disk ceiling
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-02]
- AllowedPaths: `v3/internal/telemetry/retention.go` (new), `v3/internal/telemetry/retention_test.go` (new), `v3/internal/telemetry/store.go` (new), `v3/ops/cutover/telemetry-budget.sh` (new)
- Scope & DoD (§3.1.3): implement restart-safe 24 h raw → 5 min aggregates, 14-day TTL, short reads, bounded WAL/checkpoint/vacuum and separate hard quota preflight. Test 28-day design load, oldest timestamps, blocked checkpoint and full disk.
- L1: `bash -n v3/ops/cutover/telemetry-budget.sh && cd v3 && go test -race -count=1 ./internal/telemetry/...`
- Rollback: suspend operational ingest and isolate failed volume; no Book vacuum.
- D-118: measured file-set bytes ≤20 MiB under live cadence, retained history and no lost design-load observations.

### M1-14 — Deterministic queue decision suppression
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-09, M1-13]
- AllowedPaths: `v3/internal/scheduler/queue.go`, `v3/internal/scheduler/queue_test.go`, `v3/internal/engine/portfolio.go`, `v3/internal/engine/portfolio_test.go`, `v3/internal/engine/engine.go`, `v3/internal/engine/dispatch_test.go` (new)
- Scope & DoD (§3.1.1): remove time-based re-emission, share stable comparison key including foreign-winner and slot ownership. Preserve atomic task/grant/deviation changes. 10,000 no-op ticks → zero rows after baseline.
- L1: `cd v3 && go test -race -count=1 ./internal/scheduler ./internal/engine`
- Rollback: disable dispatch pending prior compatible comparison policy.
- D-118: stable idle window has no dispatch writes; actual grant and release change exactly once.

### M1-15 — Controller-owned lease renewals and restart fencing
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-14]
- AllowedPaths: `v3/internal/scheduler/queue.go`, `v3/internal/scheduler/queue_test.go`, `v3/internal/engine/engine.go`, `v3/internal/engine/reconcile.go`, `v3/internal/engine/lease.go` (new), `v3/internal/engine/lease_test.go` (new)
- Scope & DoD (§3.1.1): separate monotonic renewal from durable grants/run bindings/expiry; serialize token checks, recover orphaned tabs conservatively, keep merge and Simplify fences. Include `TestRejectStaleAttemptToken`, competing controller and lost-clock cases.
- L1: `cd v3 && go test -race -count=1 ./internal/scheduler ./internal/engine`
- Rollback: freeze scheduling, reconcile live owners before restoring prior compatible lease logic.
- D-118: run beyond several 30 s intervals and restart controller under supervision; no duplicate writer or pure renewal event.

### M1-16 — Daemon pulses and independent sample acceptor
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-15]
- AllowedPaths: `v3/internal/engine/daemon.go`, `v3/internal/engine/portfolio.go`, `v3/internal/engine/daemon_test.go`, `v3/internal/telemetry/agent.go`, `v3/internal/telemetry/agent_test.go`, `v3/internal/engine/pulse.go` (new)
- Scope & DoD (§3.1.1, §3.1.3): move `Engine.Run` and `Portfolio.pulse` heartbeats/ticks to `telemetry.db`, preserve atomic spool and real `miss` facts. Implement `telemetry.AcceptToStore` with pinned Book **read** for run checks, HMAC, strict bounds and transactional per-machine replay rejection. Race-test concurrent submissions, invalid vs unavailable, revision vs Book seq and `TestDaemonAdmission` without `pulse:` signals. Keep the old `Accept` caller buildable until M1-18; no HTTP/CLI switch or standalone activation here.
- L1: `cd v3 && go test -race -count=1 ./internal/telemetry/... ./internal/engine`
- Rollback: suspend pulse writer, preserve private spool and durable miss evidence.
- D-118: at M1-21 verify live daemon/spool cadence and telemetry heartbeats without recurring Book pulses. M1-18 owns real meter ingress evidence.

### M1-17 — Quota capture, attestation and routing parity
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-16]
- AllowedPaths: `v3/internal/engine/collector.go`, `v3/internal/engine/collector_test.go`, `v3/internal/engine/portfolio.go`, `v3/internal/engine/portfolio_test.go`, `v3/internal/engine/quota.go`, `v3/internal/engine/quota_test.go`, `v3/internal/specreview/controller.go`, `v3/internal/specreview/specreview_test.go`, `v3/internal/telemetry/quota.go` (new), `v3/cmd/df3/spec_review.go`, `v3/cmd/df3/portfolio_test.go`
- Scope & DoD (§3.1.1–3): inject the telemetry store into `Portfolio.Run`'s `Collector`, persist latest subscriptions with a host-only MAC and bucketed quota, retain only first/changed probe signals. Wire `spec_review.go`'s `QuotaFile` → `specreview.Config.Quota`/`QuotaAt` and both routing readers to fresh verified observations on detached copies; no unsigned override may grant capacity. Preserve distinct 15 min/1 h windows and direct-zero priority; reject omitted seats, stale, future or forged data. Replace recurring `subscription:` Book expectations in collector, both portfolio, quota and panel tests with store assertions and negative Book checks; retain legacy replay tests.
- L1: `cd v3 && go test -race -count=1 ./internal/engine ./internal/telemetry/... ./internal/specreview ./cmd/df3`
- Rollback: pause affected seats and require a fresh trusted probe.
- D-118: current quotas and cooldowns agree for a real spec panel and worker; no recurring subscription rows in Book.

### M1-18 — Wire signed meter ingress and join Observatory snapshots
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-11, M1-12, M1-17, M1-19]
- AllowedPaths: `v3/internal/api/server.go`, `v3/internal/api/clock_test.go`, `v3/internal/api/telemetry_test.go` (new), `v3/internal/telemetry/read.go` (new), `v3/internal/telemetry/agent.go`, `v3/internal/telemetry/agent_test.go`, `v3/cmd/df3/status.go`, `v3/cmd/df3/main.go`, `v3/cmd/df3/meter_test.go`
- Scope & DoD (§3.1.3): in `dfc serve` open/close the matching store and inject `Server.Telemetry`. Switch loopback `POST /api/sample` to M1-16's `AcceptToStore`, retire the Book-writing `Accept` and test 204 only on commit, 403 invalid and 503 unavailable with no fallback. Test signed meter → live Hosts, revision and unchanged Book seq. Join bounded series, generation/freshness and guards; mark stale on loss. Keep `at` isolated and Book-only SSE distinct.
- L1: `cd v3 && go test -race -count=1 ./internal/api ./internal/telemetry/... ./cmd/df3`
- Rollback: present explicit unavailable telemetry, keep trusted current reader.
- D-118: at M1-21 a real `df-meter` sample advances telemetry revision, not Book seq; stale/invalid samples cannot revive a host. Live state, historical state and scorecard align without future points or raw operational data.

### M1-19 — One-time compactor and equality gate
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-12, M1-17, M1-26]
- AllowedPaths: `v3/internal/book/migrate.go` (new), `v3/internal/book/migrate_test.go` (new), `v3/internal/book/book.go`, `v3/internal/book/reducer.go` (new), `v3/internal/api/server.go`, `v3/internal/api/redaction_test.go` (new), `v3/cmd/df3/book.go` (new), `v3/cmd/df3/migrate.go` (new), `v3/cmd/df3/migrate_test.go` (new)
- Scope & DoD (§3.1.4): implement offline modes, private verified backup, mixed-patch classifier, deterministic re-chain and telemetry seed, immutable receipt, protected map and proof equality and journaled generation swaps. Reuse queue key; no destructive source edits. Reduce `MigrationReceipts` and set `s.MigrationReceipts = nil` in `api.Project()` with live/mini JSON-absence tests before M1-18 → M1-20 → M1-21.
- L1: `cd v3 && go test -race -count=1 ./internal/book ./internal/api ./cmd/df3`
- Rollback: abort before admission and execute §3.1.4 swap-back; retain both generations.
- D-118: operator dry-run and rehearsal against real source explain every row and preserve all proof verdicts.

### M1-20 — Cursor generation handover
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-18, M1-19]
- AllowedPaths: `v3/internal/book/events.go`, `v3/internal/book/events_test.go`, `v3/internal/bridge/bridge.go`, `v3/internal/bridge/bridge_test.go`, `v3/internal/notify/notify.go`, `v3/internal/api/server.go`, `v3/internal/api/server_test.go`
- Scope & DoD (§3.1.4 step 5): freeze/drain, map confirmed positions and require rebootstrap even for in-range old cursors. Test loopback API and bridge `GET /api/factory-events` plus every bridge `POST /api/factory-events/ack`. Without `MigrationReceipt`, omit `X-Book-Generation`, accept absent/empty and reject nonempty. After migration bootstrap `0:0` returns `source_head_sha256`; every non-bootstrap GET and every ack requires that single exact header. Missing required, wrong or duplicate → `409 CURSOR_GENERATION`, neither served nor acked cursor advances. Test correct retries, unchanged ack body and no duplicate webhook delivery.
- L1: `cd v3 && go test -race -count=1 ./internal/book ./internal/bridge ./internal/notify ./internal/api`
- Rollback: keep pumps paused and restore matching old cursors with previous unopened generation.
- D-118: actual consumer acknowledges first new event exactly once without replaying prior deliveries.

### M1-21 — Live Book cutover gate
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-18, M1-20]
- AllowedPaths: `v3/ops/cutover/book-cutover.sh` (new), `v3/ops/cutover/book_cutover_test.go` (new), `v3/internal/book/latency_test.go` (new), `docs/book-cutover.md` (new), `v3/ops/cutover/systemd/df-book-verify.service` (new), `v3/ops/cutover/systemd/df-book-verify.timer` (new)
- Scope & DoD (§3.1, §5): enforce quiescence, free-space, generation, backup, equality, timing, nightly full verification and admission checklist. Rehearse interruption at every phase and report actual p50/p95, event counts and disk bytes. No unit replacement during L1.
- L1: `bash -n v3/ops/cutover/book-cutover.sh && cd v3 && go test -race -count=1 ./ops/cutover ./internal/book && make check`
- Rollback: timed <60 s pre-write restoration; after admission preserve tail and repair forward.
- D-118: actual source → ~5 MiB main, 64/64 original plus all intervening green proofs, full verify, measured ~5 ms hot reads, bounded telemetry, M1-16 daemon pulse and M1-18 signed meter revision/Book-seq evidence, idle and first-task checks. **Live gate.**

### M1-22 — Backward-compatible measurement fields
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-03, M1-09]
- AllowedPaths: `v3/internal/book/book.go`, `v3/internal/book/reducer.go` (new), `v3/internal/book/usage_test.go` (new), `v3/internal/runtime/run.go`, `v3/internal/runtime/provider.go`, `v3/internal/runtime/provider_test.go`
- Scope & DoD (§3.2): add optional cached tokens, presence, charge, provenance and rate fields; strip untrusted gateway content. Legacy serialized events and signed result replay unchanged; known zero remains distinguishable.
- L1: `cd v3 && go test -race -count=1 ./internal/book ./internal/runtime ./internal/usage`
- Rollback: leave readers compatible, disable new field emission only.
- D-118: live old runs stay identical and new authenticated runs carry the intended presence flags.

### M1-23 — Trusted capture across Herdr interactive lifecycle
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-04, M1-05, M1-22]
- AllowedPaths: `v3/internal/runtime/core.go`, `v3/internal/runtime/cli.go`, `v3/internal/runtime/cli_test.go`, `v3/internal/runtime/persist.go`, `v3/internal/runtime/persist_test.go`, `v3/internal/runtime/runtime_test.go`, `v3/internal/runtime/herdr.go`, `v3/internal/runtime/usage.go` (new), `v3/internal/runtime/usage_test.go` (new), `v3/internal/runtime/submit.go`
- Scope & DoD (§3.2.1): resolve actual backend including persistent routes; discover the protected host session/artifact stream before `t.start` via host environment and metadata sidecar. Preserve and test exact CLI `Argv` prefixes and prompt placement. Seal usage before final result, bind nonce/session/attempt and verify signed receipt on restart. Reject agent-writable lookalikes, replay, malicious submission counters and final-line truncation.
- L1: `cd v3 && go test -race -count=1 ./internal/runtime ./internal/usage`
- Rollback: turn off collector, record unknown rather than inferred usage; preserve submission checks.
- D-118: live interactive wrapper and native runs reconcile after graceful finish and timeout; no prompt or host identity in results.

### M1-24 — Execution accounting without spend bypass
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-17, M1-23]
- AllowedPaths: `v3/internal/engine/engine.go`, `v3/internal/engine/quota.go`, `v3/internal/engine/reconcile.go`, `v3/internal/engine/accounting_test.go` (new), `v3/cmd/df3/controller.go`, `v3/cmd/df3/portfolio_test.go`
- Scope & DoD (§3.2.2): trusted billing mode and reservations gate launch. Copy validated metrics once even on failure, cancellation and reconciliation; preserve old metered behavior and reject zero-cap liabilities with explicit stop.
- L1: `cd v3 && go test -race -count=1 ./internal/engine ./cmd/df3`
- Rollback: close chargeable routes, restore previous strict reservation checks.
- D-118: real subscription usage is visible without new spend; over-cap fixture fails before transport on deployed build.

### M1-25 — Measure independent Stage 3 panel runs
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-17, M1-23]
- AllowedPaths: `v3/internal/specreview/sandbox.go`, `v3/internal/specreview/controller.go`, `v3/internal/specreview/specreview_test.go`, `v3/internal/specreview/usage_test.go` (new)
- Scope & DoD (§3.2.1): discover each panel member's protected session/artifact stream on the host before launch using environment and metadata sidecar, not CLI flags. Preserve and test exact `BuildSandboxArgv`/CLI `Argv` prefixes, per-seat failure accounting and blindness. Distinct panel members cannot share usage or verdict channels.
- L1: `cd v3 && go test -race -count=1 ./internal/specreview ./internal/usage`
- Rollback: leave panel isolated, suppress unavailable usage only.
- D-118: real review run IDs in the Book match independently measured member receipts.

### M1-26 — Validated `TrackRun` transitions
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-22]
- AllowedPaths: `v3/internal/book/book.go`, `v3/internal/book/reducer.go` (new), `v3/internal/book/track.go` (new), `v3/internal/book/track_test.go` (new), `v3/internal/api/server.go`, `v3/internal/api/redaction_test.go` (new)
- Scope & DoD (§3.3.2, §5): durable phase digests, start/terminal validation, ordering, linked continuation, immutable finish, nullable exit, clone and replay. No proof, task, owner or quota authority. Set `s.TrackRuns = nil` in `api.Project()` and test raw JSON absence in live and mini from introduction; M1-32 alone adds sanitized owner output.
- L1: `cd v3 && go test -race -count=1 ./internal/book ./internal/api`
- Rollback: stop new track writes, retain schema-aware reads.
- D-118: actual research start/finish survives restart and duplicate resubmission creates no extra event.

### M1-27 — `dfc track` CLI and durable sender
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-18, M1-19, M1-23]
- AllowedPaths: `v3/cmd/df3/main.go`, `v3/cmd/df3/track.go` (new), `v3/cmd/df3/track_test.go` (new), `v3/internal/tracking/outbox.go` (new), `v3/internal/tracking/outbox_test.go` (new)
- Scope & DoD (§3.3.2–3): strict stdin and target selection, no arbitrary execution; durable ordered start/finish/flush, bounded retry, reserved space, quarantine, secure remote adapter and safe exit envelope.
- L1: `cd v3 && go test -race -count=1 ./cmd/df3 ./internal/tracking`
- Rollback: stop sender, retain unsigned/unverified data in quarantine and pending signed records for retry.
- D-118: actual bridge outage, restart and ordered flush produce one logical run and a drained spool.

### M1-28 — Isolated reporter bridge endpoint
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-20, M1-27]
- AllowedPaths: `v3/internal/bridge/bridge.go`, `v3/internal/bridge/track.go` (new), `v3/internal/bridge/track_test.go` (new), `v3/cmd/df3/main.go`, `v3/cmd/df3/bridge_test.go`, `v3/ops/cutover/systemd/df3-hilbert-bridge.service`
- Scope & DoD (§3.3.2): separate reporter grant for `POST /api/track`, project scope and host measurements, write guard and exact response codes. No other operator route accessible with reporting credentials.
- L1: `cd v3 && go test -race -count=1 ./internal/bridge ./cmd/df3`
- Rollback: withdraw reporter grant and preserve existing loopback bridge clients; spool while disabled.
- D-118: enrolled host writes exactly its own track; controlled wrong-project and operator attempts denied with no mutation.

### M1-29 — Hook both `hc-space` execution paths
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-28]
- AllowedPaths: `ops/herdr/track-install.py` (new), `ops/herdr/track-hook.py` (new), `ops/herdr/track-hook.test.mjs` (new), `ops/herdr/track-run.sh` (new)
- Scope & DoD (§3.3.3): digest-guarded installer on copies, parse `--track-project`/kind, resolve enrollment, reserve identity and bind real model. Hook interactive/legacy/foreground/background and wrapper pre-linger. Preserve policy, locks, nonce, PID and exit, exclude attested controller work.
- L1: `node --test ops/herdr/track-hook.test.mjs && bash -n ops/herdr/track-run.sh`
- Rollback: restore paired pinned launcher copies atomically, retain delivery intents and original registry.
- D-118: real linked worktree, explicit Colab and shell command launches have correct project, start and pre-linger end; installed launcher self-test passes.

### M1-30 — Turn reconciliation and circuit escalation handover
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-18, M1-29]
- AllowedPaths: `ops/herdr/track-hook.py` (new), `ops/herdr/track-install.py` (new), `ops/herdr/track-reconcile.test.mjs` (new), `v3/internal/bridge/track.go` (new), `v3/internal/bridge/track_test.go` (new), `v3/internal/api/incidents.go` (new)
- Scope & DoD (§3.3.3, §3.7.2): replace `df-items` RPC with restricted circuit incident reporting and owner-only acknowledgement. Preserve pending records and threshold; resolve aborted launch, dormant, settled, abandoned, continued, late and orphan turns exactly once. No terminal-done success inference.
- L1: `node --test ops/herdr/track-reconcile.test.mjs && cd v3 && go test -race -count=1 ./internal/bridge ./internal/api`
- Rollback: pause escalation drain, retain pending IDs and mapping; never deliver into two backends.
- D-118: real circuit mapping and one reconciled continued task are visible in Book; uncertain or recycled tab never marked successful.

### M1-31 — Automatic reporting activation gate
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-21, M1-24, M1-25, M1-30]
- AllowedPaths: `ops/local/df-track-reconcile.service.in` (new), `ops/local/df-track-reconcile.timer.in` (new), `ops/herdr/track-audit.mjs` (new), `ops/herdr/track-audit.test.mjs` (new)
- Scope & DoD (§3.3.3): install plan for reporter reconcile/flush timer, compare registry/wrapper start and terminal ID sets, identify unresolved gaps, duplicates and stale queues, fail on missing producers.
- L1: `node --test ops/herdr/track-*.test.mjs`
- Rollback: suspend timer, preserve queue, revert launcher and adapter together and block unreportable launches.
- D-118: launch accounting reconciles across ten actual projects including offline/restart and continuation, no duplicate `book.Run` charges. **Live gate.**

### M1-32 — Unified scorecard and owner projections
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-20, M1-24, M1-25]
- AllowedPaths: `v3/internal/scorecard/scorecard.go`, `v3/internal/scorecard/scorecard_test.go`, `v3/internal/api/server.go`, `v3/internal/api/server_test.go`, `v3/internal/api/redaction_test.go` (new), `v3/cmd/df3/status.go`, `v3/cmd/df3/status_test.go`
- Scope & DoD (§3.2.2, §3.3.2, §5): independent known counters, combined time series and scoped project filter, preserve code-only quality, nullable legacy values and separate status counts. Keep `s.TrackRuns = nil` in `api.Project()`; add only a separate sanitized live-owner `TrackRuns` projection. Update exact schema and raw JSON tests: owner sees approved fields without receipt digests or host metadata, mini omits `TrackRuns` entirely.
- L1: `cd v3 && go test -race -count=1 ./internal/scorecard ./internal/api ./cmd/df3`
- Rollback: hide additive series while preserving stored data and older readers.
- D-118: CLI, JSON API and Book agree on real partial, unknown and measured runs across windows and projects.

### M1-33 — Ergonomic strict intake
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-12]
- AllowedPaths: `v3/cmd/df3/enqueue.go`, `v3/cmd/df3/enqueue_test.go`, `v3/internal/engine/enqueue.go`, `v3/internal/engine/enqueue_test.go`, `docs/lead-intake.md`
- Scope & DoD (§3.3.1): draft/validate without mutation, shared validation, project profile resolution, actionable errors and explicit publish-single guard. Test scope omissions, digest drift, fast-track misuse, missing review and idempotency.
- L1: `cd v3 && go test -race -count=1 ./cmd/df3 ./internal/engine`
- Rollback: revert helpers; require full explicit validated plans and prevent ambiguous publish intake.
- D-118: lead drafts and validates, reviews exact saved bytes, enqueues once and replays safely without bypassing any gate.

### M1-34 — Combined code, tracking and FinOps gate
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-31, M1-32, M1-33]
- AllowedPaths: `v3/ops/cutover/usage-audit.mjs` (new), `v3/ops/cutover/usage-audit.test.mjs` (new), `docs/finops-acceptance.md` (new)
- Scope & DoD (§3.2–3, §5): deterministic private comparison of independent receipts, combined totals, coverage, caps and ten-project registry. Report anomalies without exposing payloads. Verify both intake paths and real measurements, no synthetic fills.
- L1: `node --test v3/ops/cutover/usage-audit.test.mjs && cd v3 && go test -race -count=1 ./internal/usage ./internal/scorecard`
- Rollback: leave activation red and disable untrusted measurements, not proof checks.
- D-118: four real adapters reconciled, at least one measured cost and subscription unknown demonstrated, ten-project ID sets and scorecard agree. **Live gate.**

### M1-35 — Deny-by-default publication and remote binding
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-32, M1-33]
- AllowedPaths: `v3/internal/release/release.go`, `v3/internal/release/native.go`, `v3/internal/release/native_test.go`, `v3/internal/release/health_test.go`, `v3/internal/release/publication_test.go`, `v3/internal/engine/profile_test.go`, `v3/internal/telegram/delivery_test.go`, `v3/internal/telegram/telegram_test.go`, `v3/internal/demo/story.go`
- Scope & DoD (§3.4.1): allow exactly eight IDs; bind normalized remote to pinned destination and visibility. Reject `personal-intel`, `optimization`, `moml-course`, all unlisted, redirected, coerced and tag/force targets before I/O. Separate cloud identifiers. In `v3/internal/demo/story.go` change only `"index"` → `"agent-catalog"`; keep `"sound"` and `"atlas"` unchanged for `v3/web/e2e/visual.spec.tsx`, `v3/web/tests/smoke.mjs` and `v3/internal/api/server_test.go`. Match `TestForum`'s project and topic 6 shipment now; M1-55 changes topic policy later. Use enrolled positive publication/remote and delivery fixtures, verify M1-10 profile bindings and add denial coverage for `"demo"`/`"lab"`/`"index"`. No allowlist exceptions or real transport.
- L1: `cd v3 && go test -race -count=1 ./internal/release ./internal/telegram ./internal/engine ./internal/api ./internal/scorecard`
- Rollback: switch off native publication fleet-wide, never return to permissive validation.
- D-118: installed transport preflight allows only registered eight; two private and unlisted projects produce zero remote invocations.

### M1-36 — Strict publication enrollment generator
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-27, M1-35]
- AllowedPaths: `v3/ops/cutover/generate-fleet.sh`, `v3/cmd/df3/cutover_test.go`, `v3/cmd/df3/controller.go`, `v3/cmd/df3/portfolio_test.go`, `v3/internal/engine/engine.go`, `v3/internal/engine/engine_test.go`
- Scope & DoD (§3.4.1): private bindings → known YAML fields, fixed action/timeouts, `lastverified`, isolated terminal target and trusted hooks. Enforce lock and strict scope at both layers. Preserve older non-publishing enrollment. Suppress identical project writes.
- L1: `bash -n v3/ops/cutover/generate-fleet.sh && cd v3 && go test -race -count=1 ./cmd/df3 ./internal/engine`
- Rollback: restore verified non-publishing policy generation, leave failed projects stopped.
- D-118: private regenerated YAML for ten opens through actual `openSite`; wrong terminal, remote or visibility fails before work.

### M1-37 — Durable release intent journal
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-35]
- AllowedPaths: `v3/internal/book/book.go`, `v3/internal/book/reducer.go` (new), `v3/internal/api/server.go`, `v3/internal/api/redaction_test.go` (new), `v3/internal/book/release_steps.go` (new), `v3/internal/book/release_steps_test.go` (new), `v3/internal/release/intent.go` (new), `v3/internal/release/intent_test.go` (new)
- Scope & DoD (§3.4.2): immutable `ReleaseStep`, target manifest, stage keys, candidate binding, pre-effect intent and post-effect evidence. Persist rollback-commit and failure-digest fields with backward reads. Reject out-of-order completion, different digest and duplicate compensation. In `api.Project()` set `s.ReleaseSteps = nil` and test live/mini raw JSON absence before M1-38 effects and M1-43 activation.
- L1: `cd v3 && go test -race -count=1 ./internal/book ./internal/release ./internal/api`
- Rollback: freeze incomplete roots, keep schema-aware reader and exact stage evidence.
- D-118: real rollout stage records replay identically and each external action has one matching prior intent.

### M1-38 — Fenced push, CI, deployment and smoke pipeline
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-36, M1-37]
- AllowedPaths: `v3/internal/release/release.go`, `v3/internal/release/native.go`, `v3/internal/release/publication_test.go`, `v3/internal/release/smoke.go` (new), `v3/internal/release/smoke_test.go` (new), `v3/cmd/df3/controller.go`
- Scope & DoD (§3.4.2): enforce expected branch and base, proof/hygiene, clean FF and exact branch push; independently observe remote, CI, activation and installed SHA. Bind action to typed trusted runner with timeout. No bare HTTP 200 success or unreviewed shell fallback.
- L1: `cd v3 && go test -race -count=1 ./internal/release ./cmd/df3`
- Rollback: deny further pushes and reconcile nonterminal intents against actual heads.
- D-118: real approved SHA reaches remote and installed target, then independent smoke returns matching evidence.

### M1-39 — One safe compensation per failed root
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-38]
- AllowedPaths: `v3/internal/release/rollback.go` (new), `v3/internal/release/rollback_test.go` (new), `v3/internal/release/release.go`, `v3/internal/release/native.go`, `v3/internal/release/native_test.go`
- Scope & DoD (§3.4.2): distinguish not pushed, uncertain and pushed states. Clean local-only reset or new reviewed mechanical revert R, tree B, ordinary FF and verified artifact restoration. Handle multi-commit/mainline, dirty ref, timeout and concurrent remote movement safely.
- L1: `cd v3 && go test -race -count=1 ./internal/release`
- Rollback: quarantine partial effects, prohibit a second compensation and reconcile exact observed deployment manually.
- D-118: authorized disposable pushed failure creates one forward revert with restored artifact digest, no tag/ref rewrite.

### M1-40 — Proof-bound one-shot `d-fix`
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-39]
- AllowedPaths: `v3/internal/release/release.go`, `v3/internal/release/release_test.go`, `v3/internal/scheduler/queue.go`, `v3/internal/scheduler/queue_test.go`, `v3/internal/engine/engine.go`, `v3/internal/engine/profile_test.go`
- Scope & DoD (§3.4.2): `Record`, `Proven` and `prepare` agree on failed S, deployed B, new checkout R, inherited reviewed scope and feedback digest. At most one parent-linked child and decision; escalation on repeat. Include `TestNoRecoveryGrandchild`.
- L1: `cd v3 && go test -race -count=1 ./internal/release ./internal/scheduler ./internal/engine`
- Rollback: hold recovery tasks and preserve immutable failed proofs for manual disposition.
- D-118: real drill permits one independent repair, second failure opens exactly one owner stop with no grandchild.

### M1-41 — Integrate and resume the release state machine
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-40]
- AllowedPaths: `v3/internal/engine/merge_queue.go`, `v3/internal/engine/merge_queue_test.go`, `v3/internal/engine/reconcile.go`, `v3/internal/engine/release_resume.go` (new), `v3/internal/engine/full_lifecycle_test.go`, `v3/internal/engine/engine.go`
- Scope & DoD (§3.4.2): wire durable effects under integration/lease fence, actual baseline and hardened confirmation, re-check full chain before release. Recover or stop at every crash boundary; keep sibling, rebase and Simplify rules. Old proofs remain Green after enrollment changes or block enablement.
- L1: `cd v3 && go test -race -count=1 ./internal/engine ./internal/release ./internal/scheduler`
- Rollback: disable publication, finish reconciliation before reopening a project, preserve rollback lineage.
- D-118: restart during authorized staged rollout demonstrates no duplicate push, activation, smoke or recovery child.

### M1-42 — Trusted manifest and eight smoke actions
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-36]
- AllowedPaths: `v3/ops/cutover/release-hook/main.go` (new), `v3/ops/cutover/release-hook/actions.go` (new), `v3/ops/cutover/release-hook/main_test.go` (new), `v3/ops/cutover/release-hook/actions_test.go` (new), `docs/native-release.md` (new)
- Scope & DoD (§3.4.1–2): fixed command registry and trusted site-binding schema for all eight probes, CI/deploy/restore evidence, private model visibility and separate self-upgrade supervisor handshake. No untrusted command interpolation. Negative wrong-SHA and stale-install cases for every action.
- L1: `cd v3 && go test -race -count=1 ./ops/cutover/release-hook && go vet ./ops/cutover/release-hook`
- Rollback: remove launch authority for unverified hooks and restore pinned prior manifest.
- D-118: each installed action reads its own deployed target and rejects a mismatched expected digest.

### M1-43 — Staged fleet activation and single publisher fence
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-34, M1-41, M1-42]
- AllowedPaths: `v3/ops/cutover/fleet-prod.json`, `v3/ops/cutover/systemd/df3-daemon.service`, `v3/ops/cutover/publish-preflight.sh` (new), `v3/ops/cutover/publish_preflight_test.go` (new), `v3/cmd/df3/cutover_test.go`
- Scope & DoD (§3.4, §3.7): strict scope for ten, native `publish:true` plus action bindings for eight, locked false for two, no competing local merges. Verify effective critic and arbiter pools after generator merges. Enforce reviewed private JSON parity, prior-proof parity, verified baseline, artifact digests and old promoter freeze before switching. Fail on missing prerequisites.
- L1: `bash -n v3/ops/cutover/publish-preflight.sh && cd v3 && go test -race -count=1 ./ops/cutover ./cmd/df3 && make check`
- Rollback: stop new publisher, restore prior no-push generation and retain competing units disabled.
- D-118: daemon restart sees eight explicit eligible and two locked sites; first authorized native canary verified before expanding. **Live gate.**

### M1-44 — Live smoke failure and recovery drill
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-43]
- AllowedPaths: `v3/ops/cutover/release-drill.sh` (new), `v3/ops/cutover/release_drill_test.go` (new), `docs/release-drill.md` (new)
- Scope & DoD (§3.4.2): operator-controlled disposable remote/target only, exact manifest checks, inject probe failure outside production, test single rollback, recovery success and separate repeat-failure stop. Never inject a production proof or alter remote authority.
- L1: `bash -n v3/ops/cutover/release-drill.sh && cd v3 && go test -race -count=1 ./ops/cutover ./internal/release ./internal/engine`
- Rollback: freeze drill target and preserve all refs, disable new automation pending investigation.
- D-118: installed controller, separate private drill Book and real disposable transport produce B/S/R evidence, one child and repeat-failure escalation. **Live gate.**

### M1-45 — Split owner auth and exact DAL handler
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-30, M1-32, M1-37]
- AllowedPaths: `v3/internal/api/server.go`, `v3/internal/api/server_test.go`, `v3/cmd/df3/serve_test.go`, `v3/internal/api/tailnet.go` (new), `v3/internal/api/tailnet_test.go` (new), `v3/internal/api/assetlinks.go` (new), `v3/internal/api/assetlinks_test.go` (new)
- Scope & DoD (§3.5.1): immutable loopback vs peer-verified tailnet profiles, exact owner match before shell/API, strict Origin/write contract, wire incident acknowledgement from M1-30. Exact GET/HEAD DAL only, no query or encoded aliases, peer/host enforcement, login-free association but no other exception. Move existing public-host success tests to verified peer or owner-key loopback as applicable; preserve both machine-key assertions in `serve_test.go` and deny header-only loopback auth.
- L1: `cd v3 && go test -race -count=1 ./internal/api ./cmd/df3`
- Rollback: close tailnet routes, retain authenticated local API and signed meter.
- D-118: authenticated owner succeeds; nonowner and direct-header calls denied, correct JSON/HEAD and no sibling access via real route.

### M1-46 — Hub relay and worker tailnet listener
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-28, M1-36, M1-45]
- AllowedPaths: `v3/cmd/df3/main.go`, `v3/cmd/df3/serve_test.go`, `v3/cmd/df3/tailnet.go` (new), `v3/cmd/df3/tailnet_test.go` (new), `v3/internal/api/relay.go` (new), `v3/internal/api/relay_test.go` (new), `v3/ops/cutover/systemd/df-tailnet-relay.service` (new)
- Scope & DoD (§3.5.1): pin exact addresses, mTLS peers, isolated Serve-to-relay connection, canonical headers and unbuffered SSE. Refuse collisions, broad binding and fallback; local keys and meter remain loopback only. Test `--public-origin` / `DF_PUBLIC_ORIGIN` and `--tailscale-owner` / `DF_TAILSCALE_OWNER` including legacy aliases as assertions only on the pinned `--tailnet-config` listener. Missing config, incompatible/public mode or mismatch → `SERVE_TAILNET_CONFIG` before binding; retain malformed-origin and alias-conflict faults. Loopback rejects unsigned public Host/Origin and never accepts Tailscale header auth.
- L1: `cd v3 && go test -race -count=1 ./cmd/df3 ./internal/api`
- Rollback: remove only new hub mapping and stop relay/listener; keep worker HTTPS service and loopback intact.
- D-118: owner path through hub 443 reaches worker 7313, off-tailnet/direct callers fail, worker 443 unchanged.

### M1-47 — Structured Inbox and request sheet
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-06]
- AllowedPaths: `v3/web/src/components/ActionInbox.tsx`, `v3/web/src/components/SpecReviewActions.tsx`, `v3/web/src/components/RequestSheet.tsx` (new), `v3/web/src/components/ActionInbox.test.tsx`, `v3/web/src/specReviews.test.tsx`, `v3/web/src/inbox.css` (new)
- Scope & DoD (§3.5.2): three clear consequence sections, accessible archive and revoke grouping, two-line request buttons and proof-linked slide-over. Classify and group inside the fenced components using existing `model.ts` exports (`actionableSpecReviews`); M1-48 alone edits that file. Keep original evidence, supersession, cap, confirmation and focus behavior. No age-based closure.
- L1: `cd v3/web && npm run typecheck && npm test`
- Rollback: restore previous action renderer without changing facts.
- D-118: owner finds a current decision, old finding and real long request on phone, understands effect before confirmation.

### M1-48 — Accessible live pipeline and research lane
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-06, M1-32]
- AllowedPaths: `v3/web/src/components/LivePipeline.tsx`, `v3/web/src/components/PipelineGraph.tsx` (new), `v3/web/src/pipeline.ts`, `v3/web/src/pipeline.test.ts` (new), `v3/web/src/model.ts`, `v3/web/src/graph.css` (new)
- Scope & DoD (§3.5.2, §3.6): extend state types, render six steps and directed DAG including long chains, missing branches and status conflicts, separate measured R&D lane, keyboard inspection, ten projects and vertical 390 px.
- L1: `cd v3/web && npm run typecheck && npm test && node --test checks/model.test.mjs`
- Rollback: retain accessible list view and disable graph rendering.
- D-118: trace a real diamond from request to proofs and a measured track to its project on desktop and touch.

### M1-49 — SVG FinOps, quality and quota trends
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-06, M1-32]
- AllowedPaths: `v3/web/src/components/BookScorecard.tsx`, `v3/web/src/components/BookScorecard.test.tsx`, `v3/web/src/components/Charts.tsx` (new), `v3/web/src/charts.css` (new), `v3/web/src/api.ts`, `v3/web/checks/scorecard.test.mjs`
- Scope & DoD (§3.2.2, §3.5.2): additive scorecard wire types local to `api.ts`, connected SVG and accessible table, project/window filtering, all measured dimensions and coverage gaps. Separate pass/rework/remaining, global quotas and replenishment, proof vs shipment and conditional controls.
- L1: `cd v3/web && npm run typecheck && npm test && node --test checks/scorecard.test.mjs`
- Rollback: use matching server totals and table only, never synthesized history.
- D-118: selected visible points reconcile against real scoped scorecard and measured charges; null and zero differ.

### M1-50 — Shared picker, profile and diagnostic controls
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-06]
- AllowedPaths: `v3/web/src/components/Shared.tsx`, `v3/web/src/components/NewTaskSheet.tsx`, `v3/web/src/components/DiagnosticsSheet.tsx`, `v3/web/src/components/AppShell.tsx`, `v3/web/src/widgets.css`, `v3/web/e2e/visual.spec.tsx`
- Scope & DoD (§3.5.2): replace all three native selects; project search and reselection, supported profiles, accessible theme switch, validation, request-on-confirm scrubber and modal keyboard behavior. Keep touch targets and disabled explanations; replace native `selectOption` interactions in the existing browser test in the same change.
- L1: `cd v3 && make build && cd web && npm run typecheck && npm test && npm run e2e && ! grep -RE '<select([[:space:]>]|$)' src --include='*.tsx'`
- Rollback: restore prior control bundle without changing backend validation.
- D-118: real project selection, date navigation and return-live work via keyboard and touch with no native select.

### M1-51 — Production Web/PWA integration and browser acceptance
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-30, M1-45, M1-47, M1-48, M1-49, M1-50]
- AllowedPaths: `v3/web/src/App.tsx`, `v3/web/src/sync.ts`, `v3/web/src/owner.ts`, `v3/web/public/sw.js`, `v3/web/public/manifest.webmanifest`, `v3/web/e2e/visual.spec.tsx`
- Scope & DoD (§3.5.1–2): integrate private auth state, operator incidents, fresh telemetry invalidation, polling/SSE, historical UI, no API cache/replayed writes, all screen widths, themes, loss and recovery. No prototype payload or hidden origin.
- L1: `cd v3 && make check`
- Rollback: restore previous compatible embedded assets, evict obsolete service-worker caches.
- D-118: fresh and previously installed private PWA both see live facts and safe reauth behavior on owner devices.

### M1-52 — Android resource and Gradle foundation
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-06]
- AllowedPaths: `v3/android-twa/settings.gradle` (new), `v3/android-twa/gradle.properties` (new), `v3/android-twa/.gitignore` (new), `v3/android-twa/app/build.gradle` (new), `v3/android-twa/app/icons.gradle` (new), `v3/android-twa/app/src/main/res/values/values.xml` (new)
- Scope & DoD (§3.5.3): single-app toolchain, release optimization, generated launcher and adaptive layers from Web artifacts. Require exactly one private config selector (`DF_TWA_BUILD_CONFIG` or `-PtwaConfig=/abs/path`) for signed builds: external `0600` properties, exactly `appId`, `twaHost`, `versionName`, `versionCode`, `keystorePath`, `keystoreAlias`, `keystorePasswordFile`, `keyPasswordFile`. Validate against approved manifest (`0.3.5`, monotone `3005`), never `v3/web/package.json`. Reject missing/extra/duplicate keys, unsafe paths and mixed modes. Only the complete unsigned L1 tuple below bypasses private inputs, with signing disabled. No production identity, keys, SDK state, APK or generated files in Git.
- L1: `cd v3/web && npm run build && cd ../android-twa && gradle --offline -PtwaAppId=io.darkfactory.l1test -PtwaHost=twa-l1.invalid -PtwaVersionName=0.3.5-l1 -PtwaVersionCode=1 -PtwaUnsignedL1=true :app:tasks --all`
- Rollback: withdraw private build manifest; keep PWA functioning.
- D-118: private build resolves pinned versions and icon source; owner handset icon and splash match approved design.

### M1-53 — Private TWA manifest, signing and DAL attestation
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-51, M1-52]
- AllowedPaths: `v3/android-twa/app/src/main/AndroidManifest.xml` (new), `v3/android-twa/app/src/main/res/mipmap-anydpi-v26/ic_launcher.xml` (new), `v3/android-twa/app/src/main/res/mipmap-anydpi-v26/ic_launcher_round.xml` (new), `v3/android-twa/app/src/main/res/xml/file_paths.xml` (new), `v3/android-twa/app/src/main/res/xml/data_extraction_rules.xml` (new), `v3/android-twa/verify-release.sh` (new)
- Scope & DoD (§3.5.3): exact host relationship both ways, minimum exports and splash access, disabled extraction. Validate merged manifest, actual APK package/host/version against M1-52's private config and release manifest, DAL template, certificate vs APK hashes and signing workflow. `verify-release.sh` must fail closed on unsigned mode, missing/invalid signature or any `l1test`/`.invalid`/`-l1` marker, even if signed. Self-test each rejection without production inputs; the L1 APK must never qualify. No public distribution.
- L1: `cd v3/web && npm run build && cd ../android-twa && gradle --offline -PtwaAppId=io.darkfactory.l1test -PtwaHost=twa-l1.invalid -PtwaVersionName=0.3.5-l1 -PtwaVersionCode=1 -PtwaUnsignedL1=true :app:assembleRelease && bash verify-release.sh --self-test`
- Rollback: withhold unsigned/unverified APK, preserve prior signing identity and private build.
- D-118: independently verified privately signed release (~1 MB measured) installed via adb; certificate matches actual DAL response.

### M1-54 — Owner-only control plane live gate
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-34, M1-46, M1-53]
- AllowedPaths: `v3/ops/cutover/systemd/df3-live-serve.service`, `v3/ops/cutover/control-plane.sh` (new), `v3/ops/cutover/control_plane_test.go` (new), `docs/private-control-plane.md` (new)
- Scope & DoD (§3.5, §5): enforce hub mapping, peer isolation, port and old-service pre/post checks, private deployment order and off-tailnet denial. Verify user action path, correct DAL and physical-device association, not emulator-only.
- L1: `bash -n v3/ops/cutover/control-plane.sh && cd v3 && go test -race -count=1 ./ops/cutover ./internal/api && make check`
- Rollback: close private relay first, revert only new listener and Web manifest, retain safe fallback browser access through last verified private route.
- D-118: authorized phone launches toolbar-free, protected reads/actions and network recovery pass, no public exposure and no change on worker 443. **Live gate.**

### M1-55 — Quiet notification allowlist
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-30, M1-41]
- AllowedPaths: `v3/internal/telegram/telegram.go`, `v3/internal/telegram/cards.go`, `v3/internal/telegram/delivery.go`, `v3/internal/telegram/bot.go`, `v3/internal/telegram/delivery_test.go`, `v3/internal/telegram/portfolio_test.go`, `v3/internal/telegram/telegram_test.go`
- Scope & DoD (§3.5.3): allow actionable questions/owner stops and verified shipments only. Update `TestForum` (after M1-35) and `portfolio_test.go` to assert the exact two-topic allowlist: `#Needs-You` (5) and `#Shipped` (6) only, no Cockpit/Alerts; retain callback, short proof and no-flood checks. Recheck on retry, deduplicate, no cockpit/probe/task chatter or private links. Inventory downstream consumers and disable duplicate external delivery before enabling.
- L1: `cd v3 && go test -race -count=1 ./internal/telegram ./internal/notify`
- Rollback: stop outbound pump, preserve delivery receipts; no replay flood.
- D-118: approved actual question and shipment receipts once each; routine cycles, local proof and failed first smoke yield no noisy delivery.

### M1-56 — Retire the standalone work-item writer
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-31]
- AllowedPaths: `v3/cmd/df-items/main.go`, `v3/cmd/df-items/main_test.go`, `v3/ops/cutover/items-retire.sh` (new), `v3/ops/cutover/items_retire_test.go` (new), `docs/STATUS.md`, `docs/DEPRECATED.md`
- Scope & DoD (§3.7.2): gated deprecation and installation removal, idempotent item→Book mapping, no active consumers/timers, pending escalation drain and verified recoverable archive. Do not delete the historical database.
- L1: `bash -n v3/ops/cutover/items-retire.sh && cd v3 && go test -race -count=1 ./cmd/df-items ./internal/workitems ./ops/cutover`
- Rollback: restore archive reader under freeze, never re-enable simultaneous writers.
- D-118: all open records accounted for, no installed writer/trigger or failed caller, actual escalation reaches Book only.

### M1-57 — Retire legacy nightly automation
- Repo: `darkfactory` · Profile: `quick` · deps: [M1-07]
- AllowedPaths: `ops/local/df-dream.service.in`, `ops/local/df-dream.timer.in`, `ops/local/df-evolution-deliver.service.in`, `ops/local/df-evolution-deliver.timer.in`, `ops/local/df-evolution-deliver.sh`, `ops/local/nightly-retirement.test.mjs` (new)
- Scope & DoD (§3.7.3–4): prevent reinstallation/activation, archive pending proposals, remove triggers and external delivery authority in controlled sequence. Protect unrelated jobs and watcher pins.
- L1: `node --test ops/local/nightly-retirement.test.mjs ops/df-dream.test.mjs ops/df-evolution-deliver.test.mjs`
- Rollback: preserve archived rules and pending evidence, keep obsolete emitters stopped.
- D-118: next actual timer cycle and restart show neither legacy job, no messages or broken dependent units.

### M1-58 — Verify eight native publishers, retire promoters and previews
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-54, M1-61, M1-62, M1-64, M1-65]
- AllowedPaths: `v3/ops/cutover/retire-units.sh` (new), `v3/ops/cutover/retire_units_test.go` (new), `docs/native-release.md` (new)
- Scope & DoD (§3.4, §3.7.3–4): collect all eight true installed `Verified` matrices including the four previously covered projects. No old promoter removal before native smoke. Require the same recorded §6 owner decision ID as M1-06 (Web v2.1 logo, palette, layout) and the M1-54 live receipt before retiring comparison previews. Inventory aliases, timers, service-only units and audit listener.
- L1: `bash -n v3/ops/cutover/retire-units.sh && cd v3 && go test -race -count=1 ./ops/cutover ./internal/release`
- Rollback: freeze publisher on conflict, never revive competing pushers; restore only needed loopback preview under authorization.
- D-118: attach §6 owner decision ID and M1-54 receipt to preview retirement evidence; eight native receipts, no active duplicate promoters/triggers, old previews and port 7321 gone, no regression after restart. **Live gate.**

### M1-59 — Four-host service acceptance
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-55, M1-56, M1-57, M1-58]
- AllowedPaths: `ops/local/fleet-health.mjs` (new), `ops/local/fleet-health.test.mjs` (new), `docs/fleet-health.md` (new)
- Scope & DoD (§3.7): consume exactly four authenticated inventory receipts, fail on unreachable/missing host, stale oneshot, hidden failed timer or competing process. Require two observations around restart and timer cycle.
- L1: `node --test ops/local/fleet-health.test.mjs ops/df-sec-watch.test.mjs`
- Rollback: revert harmful unit change from pinned archive, retain stop on unresolved drift and prevent duplicate writers.
- D-118: all four actual `systemctl --user --failed --no-legend --plain` outputs empty with exit 0 and required services independently healthy. **Live gate.**

### M1-60 — Conditional third-family arbitration evidence
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-34, M1-35]
- AllowedPaths: `v3/internal/engine/dual_review_test.go`, `v3/internal/release/arbiter_evidence.go` (new), `v3/internal/release/arbiter_evidence_test.go` (new), `v3/cmd/df3/book.go` (new), `v3/cmd/df3/book_test.go` (new)
- Scope & DoD (§3.6): expose sanitized arbitration evidence via `dfc book verify --arbitration`. Check family/time/target/attempt/manifest and sibling approval, including dual deadlock and ordinary rework negatives. Never change routing to force a verdict.
- L1: `cd v3 && go test -race -count=1 ./internal/engine ./internal/release ./cmd/df3`
- Rollback: withdraw evidence formatter; preserve original verdicts and fail gate without qualifying proof.
- D-118: genuine disputed task → actual `DEADLOCK` → independent targeted arbitration → matching green proof. No scripted disagreement. **Live gate.**

### The six useful project tickets

These are **new single-repository deliverables**, not claims about existing files outside this checkout. Before dispatch each local lead verifies the proposed root filenames are free, pins the equivalent real input and consumers, validates the enrollment's `l1_cmd` from `v3/ops/cutover/fleet-prod.json` against the actual checkout, and obtains Stage 3 on the local packet. Implement the named small read-only utility and its `--self-test` using the repository's local conventions. Self-tests must reject malformed input and demonstrate the failure being prevented, not merely print success. D-118 requires using the result in an actual project workflow in addition to the §3.6 evidence matrix. If the need is already solved or the trusted L1 is stale, re-scope that local packet through review rather than manufacturing a proof. No external project source is modified in this stage.

### M1-61 — Reproducibility check for research result bundles
- Repo: `autoresearcher` · Profile: `feature` · deps: [M1-44]
- AllowedPaths: `verify_run_manifest.py` (new), `test_verify_run_manifest.py` (new)
- Scope & DoD (§3.6): validate the project’s actual run manifest against locally resolved input/output digests, revision, seed and environment identity; detect missing or substituted artifacts without launching compute.
- L1: `python3 -m unittest test_verify_run_manifest && python3 verify_run_manifest.py --self-test && make verify-ci`
- Rollback: remove the extra preflight via reviewed revert, retain existing results.
- D-118: verify one real completed experiment and detect a changed private copy; new Green and native installed smoke receipt.

### M1-62 — Restoration output integrity check
- Repo: `music-restoration` · Profile: `feature` · deps: [M1-44]
- AllowedPaths: `check_restoration_audio.py` (new), `test_restoration_audio.py` (new)
- Scope & DoD (§3.6): inspect supported project PCM output for truncation, unexpected channel/rate changes, silence and clipping against a pinned input and documented tolerances; return frame counts and bounded metrics only.
- L1: `python3 check_restoration_audio.py --self-test && pytest -q`
- Rollback: revert optional check without modifying source audio or outputs.
- D-118: run against an actual local restoration, diagnose a deliberately truncated copy, new Green and verified `master` shipment.

### M1-63 — Local export privacy preflight
- Repo: `personal-intel` · Profile: `hardened` · deps: [M1-34]
- AllowedPaths: `check-export-boundary.mjs` (new), `check-export-boundary.test.mjs` (new)
- Scope & DoD (§3.6): offline allowlist validator for an existing local export format, reject unexpected identifying columns and linked files, report field counts/error classes only. No upload, content log, remote or automatic merge.
- L1: `node --test check-export-boundary.test.mjs && node check-export-boundary.mjs --self-test && npm test`
- Rollback: retain previous local workflow with export disabled pending review.
- D-118: actual private export inspected locally with sanitized counts, forbidden-column control rejected; new Green, no external push, artifact or identifying evidence.

### M1-64 — Factory notification continuity checker
- Repo: `hilbert-agent` · Profile: `hardened` · deps: [M1-44]
- AllowedPaths: `check-factory-cursor.mjs` (new), `check-factory-cursor.test.mjs` (new)
- Scope & DoD (§3.1.4, §3.6): read-only checker for actual bridge consumer pages and checkpoint. Distinguish bootstrap, gaps in event-free sequences, invalid generation, repeated deliveries and cursor regression. No operator actions or acknowledgement writes.
- L1: `node --test check-factory-cursor.test.mjs && node check-factory-cursor.mjs --self-test && npm test`
- Rollback: disable checker, leave real delivery cursor untouched.
- D-118: actual private consumer page/checkpoint reconciles after migration and regression control fails; owner-confirmed Green release and installed smoke.

### M1-65 — Dataset split leakage guard
- Repo: `armwrestling-world-model` · Profile: `feature` · deps: [M1-44]
- AllowedPaths: `check_split_overlap.py` (new), `test_split_overlap.py` (new)
- Scope & DoD (§3.6): validate actual train/evaluation manifests for shared source records and duplicate content digests before training. Fail on unknown IDs or incomplete partitions, expose counts only, never transfer datasets.
- L1: `python3 check_split_overlap.py --self-test && pytest -q`
- Rollback: keep training held on ambiguous split, revert checker through verified private lane.
- D-118: real private split audited and injected local overlap detected; new Green and verified private-only destination plus local model smoke.

### M1-66 — Local benchmark comparability gate
- Repo: `optimization` · Profile: `hardened` · deps: [M1-34]
- AllowedPaths: `check_benchmark_pair.py` (new), `test_benchmark_pair.py` (new)
- Scope & DoD (§3.6): compare two existing benchmark outputs only for identical problem, seed schedule, metric direction and budget. Reject nonfinite metrics, unpaired cases and false improvements. Local read-only, no remote or automatic merge.
- L1: `python3 -m unittest test_benchmark_pair && python3 check_benchmark_pair.py --self-test && make test`
- Rollback: revert optional local check, keep incompatible comparisons disabled.
- D-118: actual paired benchmark report used locally, mismatched budget rejected, new Green and independently confirmed absence of publication.

### M1-67 — Sealed M1 exit and M2 admission
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-59, M1-60, M1-63, M1-66]
- AllowedPaths: `v3/cmd/df3/milestone.go` (new), `v3/cmd/df3/milestone_test.go` (new), `v3/cmd/df3/main.go`, `v3/internal/book/milestone.go` (new), `v3/internal/book/book.go`, `v3/internal/book/reducer.go` (new), `v3/internal/api/server.go`, `v3/internal/api/redaction_test.go` (new), `docs/milestone-acceptance.md` (new)
- Scope & DoD (§3.6, §5): implement `dfc milestone` and verify complete M1 AND-matrix against pinned Book view, private manifest and authenticated live receipts. Reject duplicates, proxy counters, old six-project proofs, missing approvals or deployment evidence. Persist immutable keyed milestone receipt only on authorized success, not a synthetic task proof. Set `s.Milestones = nil` in `api.Project()` and test live/mini raw JSON absence for both phases.
- L1: `cd v3 && go test -race -count=1 ./cmd/df3 ./internal/book ./internal/api && make check`
- Rollback: withhold admission; mark superseded receipt by linked fact rather than rewriting Book.
- D-118: signed matrix, six new useful proofs, 10/10 Green projects, eight shipped, two locked, real arbiter, Web/TWA, Book and four-host evidence. **Sole M2 entrance.**

## M2 — formal and self-healing completeness

### M2-01 — Model the real controller protocol
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-67]
- AllowedPaths: `specs/tla/DfController.tla` (new), `specs/tla/DfController.cfg` (new), `specs/tla/DfController.md` (new)
- Scope & DoD (§3.8.1): finite state model with source mapping, proof lineage, concurrency, expiry/crash, publication, private denial and bounded recovery. Include explicit action coverage and five disabled mutation switches, no silent assumptions of provider fairness.
- L1: `cd specs/tla && java -Xmx512m -jar "$HOME/.local/share/tlaplus/tla2tools.jar" -workers 1 -metadir "$(mktemp -d)" -config DfController.cfg DfController.tla`
- Rollback: keep previous models and halt new gate admission pending correction.
- D-118: full positive exploration and coverage evidence on actual worker toolchain tied to deployed controller SHA.

### M2-02 — Five named TLA+ counterexamples
- Repo: `darkfactory` · Profile: `hardened` · deps: [M2-01]
- AllowedPaths: `specs/tla/DfMutant1.cfg` (new), `specs/tla/DfMutant2.cfg` (new), `specs/tla/DfMutant3.cfg` (new), `specs/tla/DfMutant4.cfg` (new), `specs/tla/DfMutant5.cfg` (new), `specs/tla/check-df.mjs` (new)
- Scope & DoD (§3.8.1): local jar pin, positive baseline, one mutation per configuration, invariant-specific exit 12/trace verification, watchdog and scratch cleanup. Reject wrong invariant, vacuity, missing jar, skip and timeout. Keep previous `check.mjs` expectations independent.
- L1: `TLA_TOOLS_JAR="$HOME/.local/share/tlaplus/tla2tools.jar" node specs/tla/check-df.mjs`
- Rollback: preserve prior gate, keep M2 blocked on any incomplete model check.
- D-118: worker gate reports five expected counterexamples with trace digests and fails on a missing jar.

### M2-03 — Bind the five Go guard oracles
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-67]
- AllowedPaths: `v3/internal/book/current_test.go` (new), `v3/internal/engine/lease_test.go` (new), `v3/internal/engine/enqueue_test.go`, `v3/internal/release/release_test.go`, `v3/internal/release/mutation_test.go` (new)
- Scope & DoD (§3.8.1): exact five named independent positive/negative tests with stable assertion markers. Exercise real validation sites, no accidental second guard preventing the targeted bad result; pin baseline success.
- L1: `cd v3 && go test -race -count=1 ./internal/book ./internal/engine ./internal/release`
- Rollback: restore stronger prior regression coverage, never delete a failing gate to ship.
- D-118: actual worker run names all five passing oracles before mutation and links each to its source site.

### M2-04 — Deterministic `dfc mutate-check`
- Repo: `darkfactory` · Profile: `hardened` · deps: [M2-03]
- AllowedPaths: `v3/cmd/df3/main.go`, `v3/cmd/df3/mutate.go` (new), `v3/internal/mutation/runner.go` (new), `v3/internal/mutation/sites.go` (new), `v3/internal/mutation/runner_test.go` (new)
- Scope & DoD (§3.8.1): exactly five AST replacements, isolated overlays, JSON test proof and deterministic exit. Reject drift, build error, survivor, skip, unrelated assertion, timeout and dirty base. Leave files and runtime untouched.
- L1: `cd v3 && go test -race -count=1 ./internal/mutation ./cmd/df3 && go run ./cmd/df3 mutate-check --repo .. --json`
- Rollback: preserve prior green build, block promotion until mutation suite is repaired.
- D-118: real clean worker checkout returns 5/5 intended kills, unchanged worktree and nonzero on altered oracle.

### M2-05 — Deterministic Nightly Analyzer reducer
- Repo: `darkfactory` · Profile: `feature` · deps: [M1-67]
- AllowedPaths: `v3/internal/analyzer/digest.go` (new), `v3/internal/analyzer/rules.go` (new), `v3/internal/analyzer/digest_test.go` (new)
- Scope & DoD (§3.8.2): closed UTC windows, attribution parity, measured failure/rework/token/latency trends, coverage, thresholds, nearest-rank statistics and stable proposal ordering. No executable recommendation or raw logs.
- L1: `cd v3 && go test -race -count=1 ./internal/analyzer ./internal/scorecard`
- Rollback: disable proposal creation and keep original measurements readable.
- D-118: read-only digest for a real completed day independently reconciles to Book and telemetry values.

### M2-06 — Immutable digest and proposal lifecycle
- Repo: `darkfactory` · Profile: `hardened` · deps: [M2-05]
- AllowedPaths: `v3/internal/book/book.go`, `v3/internal/book/reducer.go` (new), `v3/internal/api/server.go`, `v3/internal/api/redaction_test.go` (new), `v3/internal/book/analysis.go` (new), `v3/internal/book/analysis_test.go` (new), `v3/internal/analyzer/persist.go` (new), `v3/internal/analyzer/persist_test.go` (new)
- Scope & DoD (§3.8.2): validated digest and proposal maps, evidence IDs, uniqueness, suppression and replay, CAS dismiss/request, explicit revision and owner linkage. No automatic task, release or notification authority. In `api.Project()` set `s.Analyses = nil` and `s.Proposals = nil`; assert both maps absent from live/mini raw JSON before M2-07 can write.
- L1: `cd v3 && go test -race -count=1 ./internal/book ./internal/analyzer ./internal/api`
- Rollback: stop new facts, retain compatible reader and immutable history.
- D-118: second real invocation for same day/version is a no-op; linked proposal cannot be applied twice.

### M2-07 — Nightly CLI and worker timer
- Repo: `darkfactory` · Profile: `feature` · deps: [M2-04, M2-06]
- AllowedPaths: `v3/cmd/df3/main.go`, `v3/cmd/df3/analyze.go` (new), `v3/cmd/df3/analyze_test.go` (new), `v3/ops/cutover/systemd/df-analyzer.service` (new), `v3/ops/cutover/systemd/df-analyzer.timer` (new)
- Scope & DoD (§3.8.2): default dry read, explicit write, pinned verified inputs and persistent 02:15 UTC single-run schedule, deterministic catch-up and failure visibility. No legacy trigger or automatic message.
- L1: `cd v3 && go test -race -count=1 ./cmd/df3 ./internal/analyzer && go run ./cmd/df3 analyze --help`
- Rollback: disable timer and stop writer; keep legacy schedulers retired.
- D-118: two real scheduled UTC days, one retry, no duplicate or missing digest; record service exits and timer state.

### M2-08 — Owner analysis API and conversion guard
- Repo: `darkfactory` · Profile: `hardened` · deps: [M2-06]
- AllowedPaths: `v3/internal/api/server.go`, `v3/internal/api/analysis.go` (new), `v3/internal/api/analysis_test.go` (new), `v3/internal/api/redaction_test.go` (new), `v3/internal/api/tailnet.go` (new)
- Scope & DoD (§3.8.2): exact authenticated GET and POST, strict date/body/Origin, no historical or mini writes, explicit dismiss/request CAS and intake linkage. Test the dedicated owner-only response alongside M2-06's live/mini JSON-absence checks; never expose raw analysis maps through embedded state.
- L1: `cd v3 && go test -race -count=1 ./internal/api ./internal/analyzer`
- Rollback: close new routes; retain immutable proposal history.
- D-118: real owner sees private digest, approved action creates at most one waiting intake, unauthorized and stale actions fail.

### M2-09 — Digest and structured proposal cards
- Repo: `darkfactory` · Profile: `feature` · deps: [M2-08]
- AllowedPaths: `v3/web/src/components/Analysis.tsx` (new), `v3/web/src/components/Analysis.test.tsx` (new), `v3/web/src/components/BookScorecard.tsx`, `v3/web/src/components/ActionInbox.tsx`, `v3/web/src/api.ts`, `v3/web/src/owner.ts`
- Scope & DoD (§3.8.2): accessible daily trends, n/coverage, private evidence links, action explanation, partial/empty states and explicit dismiss/request. No automatic owner count inflation or suggestion-as-approval.
- L1: `cd v3/web && npm run typecheck && npm test && npm run build`
- Rollback: hide advice cards without touching owner actions or evidence.
- D-118: real daily report visible on desktop and phone, action state survives refresh with no autonomous execution.

### M2-10 — Minimal AGY Linux boundary and broker
- Repo: `darkfactory` · Profile: `hardened` · deps: [M1-67]
- AllowedPaths: `v3/internal/runtime/agy_linux.go` (new), `v3/internal/runtime/agy_other.go` (new), `v3/internal/runtime/agy_broker.go` (new), `v3/internal/runtime/agy_boundary_test.go` (new), `v3/internal/runtime/sandbox.go`
- Scope & DoD (§3.8.3): attest launcher and minimal mounts, namespaces and scoped authenticated mediation, no broad credential/socket access. Disposable confined Git for writers, strict RO for all review roles, fail closed on unsupported hosts and broken preconditions.
- L1: `cd v3 && go test -race -count=1 ./internal/runtime`
- Rollback: make AGY unavailable; reroute only if independent approved capacity remains.
- D-118: actual target Core proves isolation, working scoped provider auth and no private sentinel exposure.

### M2-11 — Enforce confinement on every AGY launch
- Repo: `darkfactory` · Profile: `hardened` · deps: [M2-10]
- AllowedPaths: `v3/internal/runtime/cli.go`, `v3/internal/runtime/core.go`, `v3/internal/runtime/persist.go`, `v3/internal/runtime/submit.go`, `v3/internal/specreview/sandbox.go`, `ops/herdr/track-install.py` (new)
- Scope & DoD (§3.8.3): route interactive, persisted, fallback and launcher entry through one attested policy, preserve Stage 3 RO and 5A vs 5B separation. Bind per-run mailbox, bundle handoff, process cleanup and usage, no unwrapped fallback.
- L1: `cd v3 && go test -race -count=1 ./internal/runtime ./internal/specreview && cd .. && node --test ops/herdr/track-*.test.mjs`
- Rollback: disable provider admission and restore last proven confined route only.
- D-118: authenticated worker commits via controlled bundle, independent reviewer returns verdict from read-only mount and fallback remains confined.

### M2-12 — Real OS-level confinement test matrix
- Repo: `darkfactory` · Profile: `hardened` · deps: [M2-11]
- AllowedPaths: `v3/internal/runtime/bwrap_linux_test.go`, `v3/internal/runtime/agy_bwrap_linux_test.go` (new), `v3/internal/runtime/cli_test.go`, `v3/internal/runtime/persist_test.go`, `v3/internal/specreview/specreview_test.go`, `ops/herdr/agy-boundary.test.mjs` (new)
- Scope & DoD (§3.8.3): enforce all positive/negative filesystem, process, egress, mailbox, blind-snapshot and termination checks on real Linux. Mandatory test canaries cannot skip when prerequisites are absent. Verify the installed launcher path and non-AGY isolation regressions.
- L1: `node --test ops/herdr/agy-boundary.test.mjs && cd v3 && go test -tags=bwrap -race -count=1 ./internal/runtime ./internal/specreview`
- Rollback: hold affected route disabled until a clean rerun; retain OS diagnostics privately.
- D-118: observed namespace, RO denials, permitted submit/verdict, real login and zero leaked child or mount after termination on enrolled worker.

### M2-13 — Fail-closed `make check` integration
- Repo: `darkfactory` · Profile: `hardened` · deps: [M2-02, M2-04, M2-07, M2-09, M2-12]
- AllowedPaths: `v3/Makefile`, `v3/ops/cutover/formal-gates.sh` (new), `v3/ops/cutover/formal_gates_test.go` (new), `v3/ops/cutover/prepare-l1-sandbox.sh`, `v3/ops/cutover/Dockerfile.l1`
- Scope & DoD (§3.8, §5): require positive controller model + exact five mutants, built `bin/dfc mutate-check` and non-skipped tagged confinement in addition to existing gates. Provision approved local tooling on worker, run namespace tests in trusted host verifier, never grant privileged container access. Fail on missing jar/tools or test count drift. Fix `prepare-l1-sandbox.sh`'s pre-existing `--help` heredoc (baseline lines 33–40): remove the stray `agy-persist` install command from help, keep tool setup in the executable provisioning branch only. Regression-test clean help text and side-effect-free exit 0 without Docker.
- L1: `bash -n v3/ops/cutover/prepare-l1-sandbox.sh && cd v3 && TLA_TOOLS_JAR="$HOME/.local/share/tlaplus/tla2tools.jar" make check`
- Rollback: halt candidate promotion; do not mark the prior partial gate complete.
- D-118: installed production verification job passes full suite on clean candidate and rejects each deliberately missing prerequisite on an isolated copy.

### M2-14 — Final acceptance and fleet continuity
- Repo: `darkfactory` · Profile: `hardened` · deps: [M2-13]
- AllowedPaths: `v3/cmd/df3/milestone.go` (new), `v3/cmd/df3/milestone_test.go` (new), `docs/milestone-acceptance.md` (new), `docs/STATUS.md`
- Scope & DoD (§5): extend milestone gate with both 5/5 matrices, actual analyzer/owner path, authenticated AGY proofs, previous coverage and no unit regression. Never infer release from Green or update live status without receipts.
- L1: `cd v3 && go test -race -count=1 ./cmd/df3 && TLA_TOOLS_JAR="$HOME/.local/share/tlaplus/tla2tools.jar" make check`
- Rollback: withhold final sign-off, disable failing new capability and retain accepted M1 evidence.
- D-118: exact deployed SHA and private evidence hashes, two scheduled analyses, verified confinement, 10/10 Green, four healthy hosts and full Book verification. Record independent owner acceptance separately. **Final live gate.**
