# Four-host service acceptance · M1-59

**[CODE ONLY — NOT ENABLED LIVE]** No live four-host receipts are attached. This gate verifies evidence offline; it does not contact a manager, install anything, reset failures or authorize a restart. A fixture or self-test is not D-118. Run verification on the worker; **no heavy suites on the hub**.

## Pin before collecting

1. Confirm M1-55–58 handovers, the approved build, a staffed restart window and a single-writer fence. Archive previous status, units, drop-ins, enablement links, executables and configuration outside active search paths. Pin the signed manifest and checksums independently. Keep the command logs, findings, resolution and backup digests private.
2. Resolve `hub`, `worker`, `peer-1`, `peer-2` through the protected inventory only. Verify each machine fingerprint and independent Ed25519 public key out of band. Only its trusted collector holds the signing key. Never accept keys, requirements or time limits supplied by a receipt. Use separate operator-owned `0700` enrollment and inbox directories outside Git, `umask 077`, absolute canonical paths and single-link regular `0600` files (no symlinks).
3. Freeze `{schema:"df-fleet-enrollment.v1",round,hosts}`. Use a fresh random 32-byte lowercase hex `round` per window. `hosts` maps exactly those four IDs to `{machineSha256,publicKey,restartUnit,units}`: private machine fingerprint digest, canonical base64 DER SPKI, controlled daemon name and required unit map. Do not auto-learn the observed inventory.

`units` keys are canonical unit names. Each value pins `kind,state,aliases,reverse,dropIns,fragmentSha256`: enablement state, ordered alias and reverse dependency names, ordered drop-in digests and the resolved fragment digest. Pin `enabled` (also `static` for non-timers, `disabled` for timer-driven oneshots). Add only the following kind-specific fields:

- `daemon`: `execSha256` over resolved executable and arguments, `writer` (null or exclusive resource ID; exactly one `book` across the fleet), `ports` mapping `tcp:PORT` or `udp:PORT` to `loopback` or `private`.
- `oneshot`: `maxAgeMs` from the approved cadence including jitter, at most eight days.
- `timer`: `target` oneshot and `cycleMs` (full affected period); at least one per host. `path` and `socket`: `target` service.

## Collect twice on each host

Use synchronized UTC Unix milliseconds. Take A, perform the separately authorized controlled restart of `restartUnit` under the fence, then wait **at least one full period of every affected timer after recovery**. Observe real triggers crossing A's next schedules and successful new target invocations. Take B only after that; verify within 15 minutes of B, with A at most eight days old. A cleared failed list, a manual oneshot alone or a repeated invocation ID is not proof.

The authenticated collector produces `{at,reachable,...probes}` per observation. `at` is completion; every named probe below is `{at,exit,data}` taken in the preceding five minutes, with successful collection (`exit:0`). Preserve all raw records separately. Include all affected units, aliases, transient units, unexpected writers, callers, triggers and listeners, **not** just expected matches. Reject incomplete queries or duplicate map keys at source. Never filter the failed list.

| Probe | Source and normalized `data` |
| --- | --- |
| `failed` | `systemctl --user --failed --no-legend --plain`: require exit 0 and exactly empty stdout (`""`), without trimming. Do not sign a clean observation on failure. |
| `unitFiles`, `timers` | `systemctl --user list-unit-files` → name to state (include aliases as `alias`); `systemctl --user list-timers --all` → timer to `{target,last,next}`. Reconcile the full lists before scoping. |
| `show` | `systemctl --user show` → unit to `{kind,load,active,sub,result,fragmentSha256,aliases}` plus `target` for triggers or `{pid,execMainStatus,invocationId,startedAt,successAt}` for services. Require loaded, `Result=success`, `ExecMainStatus=0`. Correlate journal invocation ID (32 hex) and start with successful active entry for daemons or successful completion for oneshots. Never substitute collection time. |
| `reverse`, `dropIns`, `enablement` | Per unit: `list-dependencies --reverse`, resolved `DropInPaths` checksums, `UnitFileState` checked against `is-enabled`; maps to lists, lists and states respectively. |
| `processes`, `ports` | Inspect scoped process tree, executable, argv, writer locks and listener owners independently. Map PID to `{unit,execSha256,writer}` and protocol:port to `{pid,scope}`. Include unexpected processes and check preview port `7321` is free. |
| `cron`, `recipes`, `consumers`, `retired` | Separate conflict lists, all `[]` only after inspecting scheduling, deployment/reinstallation, callers and all §3.7 retirements (items, nightly, promoters, previews and audit, including aliases and triggers). |

## Seal and verify

Use compact UTF-8 `JSON.stringify` in original key order (optional final LF on files only), SHA-256 in lowercase hex. Per host build `payload` = `{schema:"df-fleet-host.v1",id,machineSha256,enrollmentSha256,observations:[A,B],restart:{unit,at,exit,invocationId}}`. Hash the frozen enrollment without LF; record request time, zero exit and the new daemon invocation ID immediately after restart. It must still match B. Write `{payload,sha256,signature}`: hash and Ed25519-sign the **same payload bytes** without LF, signature in lowercase hex. See `ops/local/fleet-health.test.mjs` for an executable synthetic wire example. Never copy private keys or raw logs into receipts.

```sh
ops/local/fleet-health.mjs --self-test
ops/local/fleet-health.mjs --verify "$ENROLLMENT" "$HUB" "$WORKER" "$PEER_1" "$PEER_2"
```

Only `df-fleet-acceptance.v1` with exit 0, `code:pass` and `passed:4` qualifies. Keep the signed originals privately with the sanitized digest report. Self-test checks signature verification and rejection of altered bytes only. Any missing host, unresolved drift or nonzero exit blocks release.

## Rollback

Keep ingress and competing writers stopped. Preserve failed evidence; identify the harmful change and verify the pinned archive signature and checksums. Under separate approval restore only necessary noncompeting fragments, drop-ins, links and last safe build in reverse change order; reload the user manager. Never restore superseded automation or a second writer. Reset only a specifically resolved historical failed unit after recording evidence. Repeat the entire window with a fresh round; stay stopped on uncertainty.
