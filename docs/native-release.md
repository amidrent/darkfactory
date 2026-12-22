# Native release hooks and retirement: operator contract (M1-42, M1-58)

`v3/ops/cutover/release-hook` verifies one enrolled project and one approved attempt. It does **not** authorize publication, push Git refs, start CI jobs, restart itself, or write the Book. Keep publication off until the controller, independent site adapters and activation service have passed the staged cutover gate. A test fixture is not live evidence.

Use three different revisions throughout: **B** = verified installed baseline, **S** = approved candidate, **R** = later forward revert commit whose tree equals B. After compensation the branch is **R**, but the installed bytes and smoke result must be **B**.

## Prepare the private site

1. In the reviewed source, run `cd v3 && go test -race -count=1 ./ops/cutover/release-hook && go vet ./ops/cutover/release-hook`. Build `./ops/cutover/release-hook` with `go build -trimpath` into private staging, not into a running installation. Use Linux with `openat2`, procfs and Unix peer credentials. Review and record the binary's SHA-256 before promotion.
2. Use the controller account's real home. Under `$HOME/.config/df/release-bindings/<project>/` install **separate regular copies** of the binary named `ci`, `deploy`, `smoke` and `rollback`. Install the controller's protected `askpass` and three independently reviewed native site adapters: `observe`, `checks` and the **one** action name from the table below. The adapters are site prerequisites, not scripts from the release or paths selected by a task. Do not enable a site missing any of them.
3. The service owns the home, `.config` and `df` (no group/other writes), `release-bindings` and the project directory (`0700`), executables (`0700`), JSON files, reference input and socket (`0600`). No symlinks, hard-linked files, worker mounts, writable checkouts or shared L1 tools here. Keep activation signing material in the separate service. Never put credentials, host identifiers, private deployment data or real manifests in Git or fleet JSON.
4. Independently verify B and **every** deployed artifact before generating the fleet. Stage the two files below atomically under the publication fence. Use exact lowercase JSON keys, no extras, omissions, duplicates, nulls or trailing values. Each file is at most 64 KiB. Git revisions are 40 lowercase hex characters; SHA-256 pins are 64 lowercase hex characters. Neither may be all zeros.

### `binding.json` — unchanged generator/controller enrollment

| Required keys | Value |
|---|---|
| `id`, `project`, `repo` | Unique opaque `release_binding`, exact enrolled slug, canonical absolute checkout directory outside the private root. |
| `owner`, `remote`, `visibility`, `branch` | Exact lowercase GitHub owner, `https://github.com/<owner>/<project>.git`, and the policy below. No aliases or redirects. |
| `machine`, `terminalmachine` | Controller machine ID and distinct enrolled isolated Core ID, never a local fallback. |
| `lastverified`, `artifacts` | B and a nonempty object mapping **absolute installed file paths** to independently measured baseline SHA-256 digests. |
| `sha256` | Object mapping exactly `askpass`, `ci`, `deploy`, `smoke`, `rollback` to the adjacent executable digests. Never add adapter keys here. |

Set `publish:true`, `local_merge:false`, `scope_mode:strict`, `verify_remote:true`, `release_binding` and the exact `smoke_cmd` in the **staging** enrollment for an eligible project only. The controller enforces `smoke_timeout_seconds` (default 60, range 1–300). Validate `generate-fleet.sh --validate-only` against the private staged input and verify the generated YAML through the controller before activation. Keep private-only and unlisted projects out of this flow.

### `site.json` — one D-116 target manifest per attempt

Pin SHA-256 of its **exact file bytes** as `TargetManifestSHA256` in the release journal and activation service. Keep both files immutable for the whole attempt, including recovery. A new attempt needs new approval, not an edit during a stage.

| Required keys | Value |
|---|---|
| `binding_sha256` | SHA-256 of the exact `binding.json` bytes, including any final newline. |
| `task`, `attempt`, `candidate`, `l1_sha256` | Book task and attempt IDs, S (not B), digest of the independent passing L1 receipt for S. |
| `artifacts` | Approved S digests for **exactly the same paths** as B. Include every release component, not just a marker. |
| `revision`, `primary` | Two distinct absolute keys in both artifact maps. `revision` is an installed file containing exactly the full revision plus one LF. `primary` is the actual product file identified below. No links, checkout or binding-root targets. Files must be regular, owned by the service or root and not group/other writable. |
| `tools` | Exactly `observe`, `checks` and the project's action ID mapped to SHA-256 of the adjacent ELF executables. No argv, paths, environment or URLs. |
| `probe` | Object of additional SHA-256 pins from the table; `{}` where none are listed. `baseline` and `candidate` here are expected **output digests**, not Git revisions. |
| `activation_key` | Hex encoding of the 32-byte Ed25519 **public** verification key of the site's activator or factory supervisor. |

## Controller and observer wire contracts

The controller runs the absolute stage executable with its project directory as cwd. There are exactly **two positional arguments** and no flags. In the notation below substitute the full revision and literal action; do not run stages by hand to bypass a journal intent.

| Executable | Arguments | Success means |
|---|---|---|
| `ci` | `ci S` | Branch at S, installed B intact, passing trusted L1 and remote checks both for S. |
| `deploy` | `deploy S` | Rechecked gates, signed activation, all installed files match S. |
| `smoke` | `<action> S` | Independently measured S before and after a healthy project probe. |
| `rollback` | `rollback B` | Verified R permit, signed restore and every B digest matched. |
| `smoke` | `<action> B` | Separate post-restore probe of B while remote remains R. |

Success is exit 0 and exactly the requested SHA plus LF on stdout. Failure is nonzero with no success output. Adapters run via their checked file descriptors with empty environment, no shell, no stdin or release credentials. Only exit 0 and one exact JSON object count. Combined output is limited to 64 KiB; streams are never forwarded. Do not return raw state, user content or logs. A plain SHA echo, HTTP 200 or cached health flag is not evidence.

* `observe <nonce>`: independently read the actual enrolled GitHub repository and exact branch head on every call, with no redirects, using only separate read-only authority where required. Return `nonce` (the fresh challenge), `full_name` (`owner/project`), `clone_url`, `visibility`, `private` (boolean), `redirects` (0), `ref` (`refs/heads/<branch>`) and `sha` (actual head). The hook supplies **no expected answer**. This runs before and after every stage, including restoration, in addition to the controller's own remote check. A private model needs both `visibility:"private"` and `private:true` before local access.
* `checks S`: read the authoritative L1 receipt and remote check results; never submit a build. Return `clone_url`, `ref`, `l1_sha`, `l1_sha256`, `l1_passed`, `checks_sha`, `checks_passed`. Both SHAs must equal S, both booleans must be true and the L1 digest must equal the approved pin.

### Fixed smoke registry

Every invocation below must return `sha` from the actual installed/running target and `healthy:true`, **plus exactly** the fields shown. No probe receives the expected SHA. Pin the real primary file and enforce read-only permissions and network restrictions on the adapter itself. All branches are `main` and public except where noted.

| Project / action | Fixed adapter arguments | Required additional evidence and pins |
|---|---|---|
| `darkfactory` / `factory-live` | `service-health`, then `state`, then `scorecard` | First: `pid`, `build_sha` from the healthy running build. The hook hashes the running executable against `primary` before and after the reads. Each authenticated live API read: `authenticated:true`, `mode:"live"`, `resource` equal to the verb. |
| `agent-catalog` / `catalog-read` | `search team-lead-contract`, then `show team-lead-contract` | Both: `entry:"team-lead-contract"`; search adds `found:true`, show adds `entry_sha256` matching the installed entry file (`primary`). |
| `bsu-cabinet-skill` / `cabinet-read` | `load --read-only --non-personal` | `skill_sha256` matching the deployed skill (`primary`), `loaded:true`, `personal:false`, `submissions:0`. No real personal data or submissions. |
| `lh-interview-coach` / `coach-read` | `owner-health` | `listener_sha256` matching `probe.listener` (pre-cutover HTTPS listener identity), `https:true`, `redirects:0`, `owner_status:200`, `anonymous_denied:true`. Check both access paths on the unchanged listener. |
| `hilbert-agent` / `hilbert-read` | `factory-status --read-only` | `version` equal to the deployed Git revision, `connected:true`, `read_only:true` from the actual factory status read. |
| `music-restoration` / `audio-read` (**master**) | `reference --offline --frames 16000` | `input_sha256` = `probe.reference` for adjacent `reference.pcm` (32,000 bytes, mono signed 16-bit LE), `output_sha256` = `probe.baseline` or `probe.candidate`, `frames:16000`, `uploads:0`. Local processing only, 10 s maximum. |
| `autoresearcher` / `research-read` | `plan --offline --dry-run` twice | Both runs: `plan_sha256` matching the same approved `probe.baseline` or `probe.candidate`, `offline:true`, `jobs:0`. No paid job. |
| `armwrestling-world-model` / `model-read` (**private**) | `metadata --local-only` | `metadata_sha256` matching local metadata (`primary`), `local_only:true`, `transfers:0`. No model or dataset transfer. |

## Activation, resumption and rollback

Provision a separate service-owned Unix stream socket: `activate.sock` for ordinary sites, **only** `supervisor.sock` for Darkfactory. The supervisor must run independently of the controller and hook. The service verifies the outstanding Book intent, project fence, consent, manifest and actual branch immediately before applying the approved artifacts. It persists the stage key before effects and the signed observation afterwards. A duplicate key is for reconciliation only, never a second activation.

1. The hook sends one compact JSON line and half-closes its write side. Fields: `stage` (`deploy` or `restore`), `key` (`book.ReleaseBinding.StageKey(stage)` using project, task, attempt and **S**), `manifest` (site digest), `sha` (S or B), `head` (S or R), `nonce` (fresh hex challenge), `previous` (old controller PID for self-upgrade, otherwise 0).
2. Reply with exactly `key`, `sha`, `state`, `pid`, `signature`, then close. Echo the request key and target SHA. Sign the **original request line including LF**, followed by `state`, LF, decimal `pid`, LF, with Ed25519. `signature` is hex. Ordinary success requires `active` and PID 0. For self-upgrade the supervisor must hand off the journal to the replacement controller and attest **`resumed`** with its different live PID; the hook checks the running executable digest. `queued`, a stale signature, an old PID or a generic activation acknowledgement cannot authorize self-upgrade.
3. Only after the authorized forward revert R is pushed, independently observed and proven tree-equal to B, the fenced service may atomically provide `restore.json` with exactly `manifest` (same site digest), `key` (the **restore** stage key), `commit` (R, distinct from B and S), `tree_equal:true`. Its presence blocks candidate stages. Journal the restore and the independent B probe separately. Do not equate R with B or mark the failed release verified.
4. On timeout, disconnect, process replacement or uncertain effect, **freeze**. Reconcile the journal, private signed receipts, actual local/remote heads and installed digests. Never retry a mutation based on missing stdout. Revoke unverified launch authority and restore only the previously verified manifest and matching tools under the fence. No force push, history rewrite, second publisher or speculative second rollback.

At the authorized live gate, capture private timestamps, exact installed hashes, observed results and evidence digests for each of the eight real actions, including rejection of a mismatched expected digest in an isolated verification copy. Rotate the baseline and regenerate enrollment only after reconciliation. Until then: **[CODE ONLY — NOT ENABLED LIVE]**.

## M1-58 · Retire the old publishers and comparison previews

**[CODE ONLY — NOT ENABLED LIVE]**. No host retirement, native shipment or restart is claimed here. `v3/ops/cutover/retire-units.sh` is a staged operator gate, not a service installer. It measures and records; only an authorized operator in a separate terminal changes units or routes. This is one combined window: **both** handovers must pass before the first removal instruction. Never remove legacy promoters to make a failing check pass.

### Required installed matrix (8/8)

| Project | Branch | Live smoke | Proof to include |
|---|---|---|---|
| `darkfactory` | `main` | `factory-live` | Previously covered; same revision and running image as M1-54 |
| `agent-catalog` | `main` | `catalog-read` | Previously covered; installed entry |
| `bsu-cabinet-skill` | `main` | `cabinet-read` | Previously covered; deployed skill |
| `lh-interview-coach` | `main` | `coach-read` | Previously covered; original private HTTPS listener |
| `hilbert-agent` | `main` | `hilbert-read` | M1-64, factory connection |
| `music-restoration` | `master` | `audio-read` | M1-62, reference processing |
| `autoresearcher` | `main` | `research-read` | M1-61, deterministic dry run |
| `armwrestling-world-model` | `main` | `model-read` | M1-65, private destination and local metadata only |

No grandfathering. Each row needs its own final Book proof, `Merge = Push = CI = Deploy = Smoke = S`, no failure or rollback, and the latest journal result must be successful smoke for that task, attempt, S and target manifest with local, remote and deployed heads all S. `dfc status --json` must report **both** `accepted` (Green) **and** `published` (`release.Verified`) on the same head as `dfc book verify` and the checksum-verified Book projection. Historical local proofs and old journal successes behind a newer intent do not count. The two locked projects must remain unpublished.

The gate rechecks each completed release using **only** its pinned read-only `smoke` executable and the fixed registry above, not a replay of deploy or a new release. Keep the matching `binding.json`, `site.json`, hooks and installed targets in place. The journal smoke, proof and control observations must be less than 24 hours old and not future-dated at each check. If stale, hold the window and obtain fresh authorized evidence; never edit timestamps or repeat a real owner action to manufacture a receipt.

### Private preparation

1. **Before native enablement**, freeze every legacy promotion trigger, drain and persistently mask its service (including service-only installations) on all four hosts per `publish-preflight.sh`. Retain the original fragments, links, drop-ins, prior state, last successful invocation, consumer/deployment recipe inventory and checksums in a tested private archive. Do not discard them during canary. After eight actual native shipments, hold new work and publication under the single-publisher fence. Keep the installed services available for read-only probes. Obtain D-116 approval for the exact change set, backup manifest, restart and recovery channel.
2. Use the service account on the worker, from a clean reviewed checkout at the installed Darkfactory S, in a maintenance session that survives the controlled manager restart. Use Bash, Python 3.11+, Git, OpenSSH and the installed `~/.local/bin/dfc` with `~/.local/state/df3-live/book.db`. All four Linux hosts need their user manager, `systemd-analyze`, `crontab`, `ps`, `ss` and Tailscale. Set `umask 077`. `$D` is a fresh absolute `0700` directory outside Git with a simple path; private directories `0700`, regular input files `0600`, service-owned, no links. Keep host identities, commands, receipts and archives out of Git.
3. The recorded [M1-06 decision](../v3/web/DESIGN.md) closing §6 is **`OWNER-035-UDN-20261221-L1-GRAPHITE-FOCUS`** (L1 DAG, Graphite, Focus, System mode). A recommendation or another ID is insufficient. Independently obtain the [M1-54 live forward package](private-control-plane.md) as `$D/control/`: exact `plan.json`, `observations.json`, `phone.evidence`, `challenge.json` and `outside.json`. Verify provenance and no subsequent rollback with its custodian. Require the six ordered steps through `phone`, matching plan, image, revision, physical evidence digest and nonce-bound off-tailnet denial. `rollback.json`, offline results or a browser-only check cannot qualify.
4. On each host, `retire-units.sh --inspect` redirected to a private file inventories without changing service state. Review the actual aliases, reverse dependencies, timers, paths, sockets, transient units, drop-ins, processes, cron, routes and listener ownership. Reconcile any opaque wrappers manually. Stage `$D/backups/<sha256>` for every reported backup digest: exact fragment/drop-in bytes or the literal link target bytes without an added newline. Preserve the separate path-to-digest and authorization manifest. Pin the three peers' verified SSH host keys in `$D/known_hosts`; no auto-learning.
5. Assemble `$D/plan.json` with **exactly** the following fields. All digests are lowercase SHA-256 of exact bytes; S is 40 lowercase hex characters. An independent release authority reviews the complete plan against trusted originals and supplies its raw digest `$PIN` out of band. A digest computed from unreviewed input grants no authority.

| Key | Content |
|---|---|
| `decision` | Exact §6 ID above |
| `control_sha256` | M1-54 `observations.json` digest |
| `known_hosts` | Digest of this window's `known_hosts` |
| `nodes` | Exactly `worker`, `hub`, `peer-1`, `peer-2`, each with distinct `machine` (digest of the machine ID file including LF); nonlocal entries also have `target` (`user@host` for pinned batch SSH). |
| `projects` | Exactly the eight slugs above, each `{"proof":"<P-number>","sha":"<S>","manifest":"<site.json digest>"}`. Pin the actual deployed attempt, not the review manifest or a baseline. |

### Live sequence and rollback freeze

Run `v3/ops/cutover/retire-units.sh --live "$D" "$PIN"`. Wait for each prompt. Confirm only the named action after it is complete. Do not reset failures or operate on unrelated units.

1. **Before:** verify all hosts and backups, eight live matrices and both preview prerequisites. `before.json` is durably written **before** permission to retire anything. For `df-hub-github-promote` and `df-armwrestling-promote`, active or merely disabled pushers are a conflict. For `df-web-proto-preview`, `df-web-v21-preview-7321`, the actual `df-web-v21-audit.service` and related units, disable/stop only approved timers, paths and sockets first (`systemctl --user disable --now` where applicable); drain outstanding activations. Keep masks and service fragments in place.
2. **Drained:** only after `drained.json`, stop and disable the approved services, withdraw comparison routes, archive authorized fragments, aliases, enablement links, masks and drop-ins outside **all** unit search paths. Do not expose a lower-priority unit behind a mask. Run `systemctl --user daemon-reload`. Check callers and logs.
3. **Retired → restarted:** require no matching units, triggers, leftover aliases, preview routes or listener on `:7321` and no failed consumers. After `retired.json`, perform the authorized controlled user-manager restarts under freeze. A reload alone is insufficient. Require changed manager identity on each host and repeat all checks, including installed smoke. Keep `restarted.json` and its digest with the previous three records. Each live record attaches the exact §6 ID, M1-54 observation and digest, Book head, eight matrices and host inventory evidence. The [M1-59 full-cycle and signed four-host acceptance check](fleet-health.md) remains separate.
4. **Any conflict, timeout or partial change:** stop native publication first, hold the queue, retain all evidence and reconcile the Book, heads, installed bytes and consumers. No automatic retry or replay into a used window. Restore the last safe signed replacement manifest under the fence; restore only necessary noncompeting units in reverse order. Never restart, unmask for use or reinstall a legacy pusher. A necessary preview may return **only** with separate authorization, loopback-only on a checked free port, no private comparison route restored by default. Keep publication frozen until independently reconciled.

For isolated L1 use `--self-test` (registry only) or `--offline "$D" "$PIN"` with the synthetic `offline.json`, `sites/` and separate `installed/` tree defined in `v3/ops/cutover/retire_units_test.go`. Replay consumes four ordered inventories and smoke replies, checks actual fixture bytes and never invokes a manager, SSH or release executable or produces live receipts. Run `cd v3 && go test -race -count=1 ./ops/cutover && go test -race -count=1 ./internal/release` sequentially.
