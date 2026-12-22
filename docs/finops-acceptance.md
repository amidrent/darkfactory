# M1-34 · Combined code, tracking and FinOps gate

**Default: RED — [CODE ONLY — NOT ENABLED LIVE].** `usage-audit.mjs` compares one
private, signed exercise offline. It does not launch work, read SQLite, contact a
provider, spend money, install hooks, write receipts or authorize activation.
An L1 fixture, a plausible total or a green M1-31 count alone is not D-118.

## Before collecting

- Use the reviewed build and the authenticated **full owner** live API for the
  same local Book. Never use demo, mini, a remote database, UI counters, generated
  sessions or estimates. Confirm the ten IDs in `v3/ops/cutover/fleet-prod.json`
  against the actual strict enrollment and reporter, not just a count of ten.
- Reserve a maintenance interval (at most 24 h). Drain older work and exclude
  unrelated writers. Arrange an independently controlled witness with an
  out-of-band pinned Ed25519 public key. The witness must check producer identity,
  version, native seal, host `usage-v1` verification at ingest, session/turn
  binding, original admission policy and actual incremental liability. A worker
  cannot attest these facts. The comparison signature protects the export; it
  does **not** replace those checks, the Book chain or the milestone signer.
- Confirm capture capability **before** launching. In particular a start/finish
  from `track-hook.py` alone is not an authenticated `usage_receipt`. If a native
  exporter, measured track, billing confirmation, enrollment or witness is
  unavailable, stop red. Never retrofit a finish, raise a cap, enable a paid
  route, generate a signing identity on demand or translate an unknown into zero.
- On the service account set `umask 077`; use a new local `0700` directory
  `$E` **outside Git**, with single-link `0600` regular files. The pinned public
  key `$PUB` is a separate `0600` SPKI PEM in a different private directory.
  No symlinks. Keep operator logs and raw native evidence separate. Disable shell
  tracing; never print the documents, grants, private keys or session handles.
  All input files below are UTF-8 JSON except `manifest.sig`. Preserve original
  bytes (including trailing newlines). Limit 64 MiB/file, 192 MiB total; unsafe
  integers, duplicate keys, malformed data and missing sources block the gate.

## Capture in order

1. Save owner `GET /api/state?mode=live` as `baseline.json`. Start a **new**
   reviewed code request (or an unused matching intake/waiting request) with
   a useful, bounded dual-review plan. Research changing code goes here too.
   For publishing enrollment use one release ticket. No fast-track. Bracket
   each of draft, validate and immediate replay separately with read-only
   `dfc status --book "$DB" --json` snapshots. In `intake-heads.json` store
   `{draft:[pre,post],validate:[pre,post],replay:[pre,post]}` where each item
   is exactly the projection `{seq,head}`. Pause dispatch through replay.
   Each pair must be identical; Stage 3 and the first enqueue must advance the head.

   ```sh
   dfc enqueue --draft --fleet "$FLEET" --project "$P" --input - --json \
     < "$INPUT" > "$E/plan.json" 2> "$E/draft.json"
   ```

   Save these exact plan bytes at the reviewed repo-relative `$PLAN`. Use the
   complete session with `dfc spec-review --write --book "$DB" --fleet "$FLEET"
   --project "$P" --spec "$SPEC" --plan "$PLAN" --session-id "$SESSION" --json`
   (include `--tickets` when specified). Keep the review output private. Resolve
   findings normally; bind `$SR` to the latest passing case. If reviewed bytes
   changed, restart the capture, never patch evidence. With authorized writes:

   ```sh
   args=(--book "$DB" --fleet "$FLEET" --project "$P" --plan-file "$PLAN" --spec-review-id "$SR" --json)
   # For an existing intake request append the same --request-id to args once.
   dfc enqueue --validate "${args[@]}" > "$E/validate.json"
   dfc enqueue --write    "${args[@]}" > "$E/enqueue.json"
   dfc enqueue --write    "${args[@]}" > "$E/replay.json"
   ```

   Resolve Simplify in the draft, not with later flags. Release dispatch only
   for this plan. Retain every attempt, panel member, failure and retry. Finish
   and quiesce code dispatch. Save the next owner state as `before.json` and
   the live all-window scorecard **at that state's `At`** as `api-code.json`.
   This is the code-only quality control for the tracking exercise.

2. Follow `ops/herdr/track-audit.mjs` on the installed reporter. Exercise **both**
   registered turns and plain wrappers across all ten projects, including a
   continuation, a killed command and an offline/restart recovery. Use harmless
   R&D only, no enrolled code edits. Preserve independent outage evidence.
   Wait for terminal outcomes, fence new admissions, reconcile and flush in
   that order, then capture the owner `after.json`. Use the exact same two
   states in M1-31, immediately on that host with its actual registry and queue:

   ```sh
   node ops/herdr/track-audit.mjs --before "$E/before.json" --after "$E/after.json" \
     --reconcile "$RECONCILE" --flush "$FLUSH" > "$E/track-audit.json"
   ```

   Require exit 0, no active jobs, pending entries, quarantine, circuits,
   reservations or gaps. Separately project `registry.json` as `{registry:[...],
   wrapper:[...]}` from actual worker history/current turns and wrapper intents
   **since `before`**, never from `TrackRuns`. Each item has `start`, `finish`,
   `start_ack`, `finish_ack` and optional `settlement`. Retain only v1 start
   `{id,project,kind,provider,family,model,start_ms,parent_id?}` and finish
   `{id,project,end_ms,duration_ms,status,exit,summary_code}`. Keep null exit,
   pending acknowledgements and the original child ID; don't infer success
   from an idle tab. No raw nonce, argv, text, credentials or signed envelope.

3. With writers still stopped, capture the following adjacent cuts. Fail and
   recapture if the Book head changes, a 24h boundary moves past a run between
   status and CLI, or the CLI reads take more than five minutes after `after`.

   ```sh
   dfc status --book "$DB" --json > "$E/status.json"
   for w in 24h 7d 30d all; do
     dfc scorecard --book "$DB" --window "$w" --json > "$E/cli-$w.json"
   done
   dfc book verify --book "$DB" --json > "$E/verify.json"
   ```

   Save the authenticated `GET /api/scorecard?mode=live&window=W&at=STAMP` as
   `api-W.json` for each W above. STAMP is the corresponding CLI `at_ms` in
   RFC3339 UTC with milliseconds, **not** `status.at_ms` (last transaction).
   For each enrolled ID also capture `api-all-ID.json` with `&project=ID` and
   the same all-window timestamp. Do not strip the API freshness envelope.
   The audit rebuilds inclusive closed-run windows, independent nullable sums,
   coverage, unresolved outcomes, dimensions and only observed UTC hour/day/month
   buckets. Tracks do not enter code roles, quality, proof or throughput counts.
   Confirm the displayed live chart points against these same non-null samples;
   retain the visual check privately, not a screenshot in Git.

## Host witness exports

These are **private projections**, not new `dfc` flags. Collect from distinct
sources during the exercise. Never derive a producer from a consumer. Join on
opaque run ID, not an agent name, a provider label or equal totals. The cohort
must include measured worker, panel and tracking runs. For each new model run
(including failures) supply one row in each of the three arrays below. Local
checks and non-model wrappers have no model receipt. Historical rows must
remain unchanged and stay in the scorecard even with wholly unknown usage.

| File | Exact projection |
|---|---|
| `policy.json` | `{projects,tariffs}`. From trusted **pre-launch** enrollment: ten `{project,scope_mode,cap_micro,seats}`; `scope_mode` must be `strict`. Each exercised seat is `{provider,family,model,billing_mode,bound_micro}` from the enrolled mode and per-call bound, never the reported cost. `tariffs` is the actual effective `usage.Tariff[]` (empty only if none). |
| `admissions.json` | Array of `{scope,project,provider,family,model,native_provider,version,transport,billing_mode,bound_micro,reserved_micro,charge_micro}` from the launch journal, sealed close and independent billing confirmation. Seat fields are the Book identity; native fields follow the resolved executable. Transport: `interactive`, `batch`, `panel` or `track`. `metered` needs a positive bounded reservation and confirmed charge. `subscription` requires verified prepaid zero incremental spend. No unknown liability. |
| `usage.json` | Array of `{scope,receipt_sha256,id_sha256,accounting}`. Hash the original verified receipt bytes and separately its record ID; retain `usage.Record.accounting` in Go JSON form (`tokens,cost,charge` with `omitempty`, including exact fractions when present). Do not export the MAC or key. An omitted amount is a measured zero only with its known flag **and** independent confirming evidence. |
| `native.json` | Array of `{scope,version,provider,records}` from the independent version-pinned native observations. `provider` is the native billing provider. Keep completed entries only, each `{id_sha256,at_ms,usage,billed_usd?}` at its native accounting timestamp. Hash the bound entry ID, preserve exact duplicates; never include request/response content. A failed, cancelled or killed model run with zero completed native requests keeps `records: []` with `TokensKnown: false`, `CostKnown: false`, null Book counters and unknown accounting (`{tokens:{},cost:{source:"unknown"},charge:{}}`), never synthesized zeroes; its full reservation stays held. |

`scope` is `{run_id,attempt,launch_nonce_sha256,backend,model,session_sha256,
start_offset,start_ms,end_ms}`. Use SHA-256 of each original handle's UTF-8
bytes consistently across the three sources, lowercase hex. `model` is the
resolved native ID, including a pinned CLI alias when applicable. Preserve the
actual turn offset and seal interval. Tracks use their start/finish times and
attempt 1. Times are integer Unix milliseconds; amounts are integer micro-USD.
Versions are strings. Project the following native fields verbatim into `usage`:

| Backend / version | Completed entry |
|---|---|
| `pi` / `3` | Assistant `{input,output,cacheRead,cacheWrite}`. A Codex seat using Pi is Pi only. |
| `codex` / `0.177.3`, `0.178.0` | One turn `{before,snapshots}`: pre-turn cumulative `total_token_usage` and ordered cumulative snapshots with `input_tokens,cached_input_tokens,output_tokens` and optional `cache_write_input_tokens`. Use a provable session origin or real baseline, never guess a missing prefix. Subtract once; no last-token or quota events. |
| `agy` / `1.6.1` | Google `{promptTokenCount,candidatesTokenCount,thoughtsTokenCount,cachedContentTokenCount?}` or Anthropic `{input_tokens,output_tokens,cache_read_input_tokens,cache_creation_input_tokens}`. |
| `opencode` / `2.6.3` | Final assistant `{input,output,reasoning,cache:{read,write}}`, not step totals. |

`billed_usd` is an authenticated billed decimal USD **string** on a metered
native completion, never a client estimate or subscription placeholder. Otherwise
resolve the exact provider/model/billing mode (`metered_api` or `subscription`)
and effective interval `[from,to)`; `rates` uses rational `{num,den}` USD per
million for `uncached_input,cache_read,cache_write,output`. Check cache subsets,
sum exact amounts before one half-up rounding per run, and retain unknown for
unattributable costs. A prepaid allocation is not a new charge. Failed calls
retain their full request reservation; a failed/cancelled/killed metered model
run with zero completed native requests retains the full bound as its liability.
Native completion IDs are globally deduplicated across the exercise (per AGY
native provider, or per backend and session for Pi, Codex and OpenCode) so a
replayed completion is a conflict, never extra usage. Require nonempty measured
usage for all four backends across the exercise, a measured cost and an unpriced
measured subscription; a model run with zero completed requests must stay
unknown rather than contributing a measured zero. For the M1-03 handoff preserve
independent provider **and** tariff examples; absence is not permission to
initiate paid work.

## Seal, compare and recover

After checking the original sources, the independent witness builds exactly
`{version:1,mode:"live",head_sha256,files}` as `manifest.json` (≤64 KiB).
Use `verify.json`'s head. `files` maps each of the **36** JSON basenames above
(excluding the manifest) to lowercase SHA-256 of its original bytes. The
witness signs the exact manifest bytes with the approved Ed25519 signer;
`manifest.sig` is the raw 64-byte detached signature. Never accept a key from
the bundle. No timestamps or identities need to appear in the gate output.

```sh
node v3/ops/cutover/usage-audit.mjs --evidence "$E" --witness-key "$PUB"
```

Exit 0 prints only success and aggregate counts. Any nonzero exit blocks
activation: 1 for a failed check, 2 for unavailable/unparseable input or CLI
failure. Only a fixed code is emitted; inspect the named source privately.
`HEAD_*`/`CUT_*`/`SCORECARD_CUT` require a coherent recapture. `TRACK_*`,
`PRODUCER_*` or phase mismatches require reporter reconciliation; preserve the
queue. `COST_CAP`, `CHARGE_UNKNOWN`, missing receipts or counter differences:
close the affected route and disable untrusted measurement, **not** proof
checks. Preserve originals, never edit closed facts or fill a gap. Correct the
producer, repeat with new IDs and obtain a fresh witnessed cut.

Recheck the current verified head before activation; the offline result cannot
establish freshness by itself. Archive UTC, command, exit, source/build SHA,
sanitized counts, evidence hashes, independent approvals and actual visual and
outage evidence privately. D-116 rollout, D-118, signed milestone and owner
acceptance remain distinct. Without that last-mile evidence keep the gate red.
