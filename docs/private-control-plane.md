# Owner-only control plane · M1-54

**[CODE ONLY — NOT ENABLED LIVE]**. No release, route, phone association or owner acceptance is claimed. Run only under an approved D-116 change window for the exact clean revision, after both reviews. D-118 and the signed §5 milestone are separate. Keep all identities, node addresses, config, hashes of private material, APKs and observations **outside Git**.

`v3/ops/cutover/control-plane.sh` is an interactive **gate**, not an unattended installer. It observes both hosts over pinned SSH, stops on the first failed check and prompts **before** each operator change. Only a separate authorized operator terminal changes services or Serve. The HTTP probe can create **one real Book request**; use an explicitly approved, unique, non-sensitive intake on a controlled project with downstream work held. Never run it as a health check.

## Trust boundary and prerequisites

```text
owner device → private HTTPS hub:443 (Tailscale Serve, never Funnel)
             → http://127.0.0.1:17314 on hub (tailscaled UID + cgroup only)
             → mTLS 1.3 → pinned worker tailnet IP:7313
local dfc + meter → 127.0.0.1:7313 on worker → same Book, separate handler
```

* Reserve hub HTTPS and the exact relay port. Do not proxy Serve directly to the worker. No wildcard listeners, alternate DNS, public firewall opening or unsigned public-host route. **Worker 443 belongs to `lh-interview-coach`**: never run a Serve change there. Require a stable, valid HTTPS `GET /` on that service. Its response digest, listeners and Serve inventory, and unrelated hub mappings must survive every step.
* Independently verify both node IDs, addresses, DNS names, HTTPS capability and SSH host keys. Require device ACLs for owner → hub only, hub → worker only on the private listener, plus the narrowly approved management path. Inspect firewall policy and prove denial from a disallowed device. Verify this Serve version strips/replaces caller identity headers, the exact owner login, and the service UID and cgroup v2 isolation of the local hop. Record the policy exports, negative results and authorization references privately. **Stop** if isolation, replacement or the prior private browser path is unproven. A loopback source, a DNS failure or a login string alone proves nothing.
* Use the tracked user units, not a system service or privileged sandbox directives. Keep `serve.env` and meter keys local to the worker. Remove obsolete origin/login settings; any remaining `DF_` or `DF3_` assertions must exactly match the pinned hub HTTPS origin and owner. No key, password or identity header is supplied to the hub by an owner client.
* Stage non-linked, regular `0600` files owned by each service user outside all checkouts. Under `~/.config/darkfactory/`, `tailnet-worker.json` and `tailnet-relay.json` both contain `origin` (canonical `https://<hub-host>`), `owner_login`, `hub_ip`, `worker_addr` (exact tailnet IP and port 7313), `cert_file`, `key_file`, `peer_cert_files` (absolute private paths). Use distinct current IP-SAN leaves with server/client usage, each pinning the other's leaf. For rotation use `[current, previous]` with `overlap_until` UTC RFC3339 at most 24 h ahead; restart, check both peers and retire the old pin. Recheck isolation and restart the relay if the tailscaled cgroup changes.
* Worker only: `asset_links_file` points at the exact approved DAL bytes. Hub only: `listen` is `127.0.0.1:17314`, `serve_uid` is the observed numeric UID, `serve_replaces_identity` is `true` only after independent proof. The binaries enforce strict role-specific schemas, key/leaf checks and actual interface ownership. Missing private material is fatal, not permission for a broad bind or partial startup.

## Prepare the pinned window

Use a trusted Linux owner workstation on the tailnet, distinct from both servers, with a TTY, OpenSSH, systemd user tools, Tailscale, Git, Bash, Python 3.11+ and `adb`. Both Linux servers need Bash, Python 3.11+, `ss`, Tailscale and working user managers. Use the approved binaries in the unit paths. Set `umask 077` on **every** machine. `$D` below is a fresh absolute private `0700` directory; files are `0600`, not links. Use an uncomplicated path without spaces or SSH substitutions. `$G` is the absolute path to `v3/ops/cutover/control-plane.sh` in the reviewed checkout.

1. Preserve and test the loopback-only serving unit, its exact executable (Web assets including the manifest are embedded), manifest digest and last verified private browser route. The saved unit must still resolve to its pinned serving image on restore, independently of the daemon. Keep a working private operator tunnel to the worker loopback browser, authenticate locally and check the meter. Do not replace a shared controller binary as a rollback mechanism. Stage the tracked **inactive** relay unit on the hub and run `systemctl --user daemon-reload`; do not install the dual-listener worker unit yet. No drop-ins. Verify both units with `systemd-analyze --user verify` in the appropriate user environments.
2. On the authorized signing host, use the private M1-52 inputs and merged release build, **never** the unsigned L1 APK. Run `DF_TWA_BUILD_CONFIG="$CONFIG" v3/android-twa/verify-release.sh "$APK" "$DAL" >"$D/release.txt"`. Transfer the verified receipt and exact `$DAL` as `assetlinks.json` privately to the coordinator, and the identical DAL bytes to the worker. Independently match the approved app ID and hub to the release manifest. DAL requires the SHA-256 of the **DER release certificate** in 32 colon-separated octets from `apksigner verify --verbose --print-certs`, **not** the separate APK file SHA-256. Keep the signing key and passwords offline. Record version, size and private distribution evidence; no public tag or release.
3. On each server as its service user run `"$G" --inspect worker >"$D/worker.json"` or `"$G" --inspect hub >"$D/hub.json"`. Review and privately transfer both baseline objects. Check exact port ownership, old routes, service identity, `tailscale serve status --json` and `ss -Hlnpt`. Establish an independent pinned `known_hosts` file keyed by node IP (batch SSH, port 22, no user SSH config). Save the reviewed policy and approval evidence as `policy`.
4. Assemble `$D/plan.json` as below. Substitute the two **objects**, not filenames. All file digests below are lowercase SHA-256 of exact bytes; `binary` is the same approved executable on both nodes, `manifest` is the new embedded `manifest.webmanifest`. Use a separately approved public DNS control name unrelated to the private service. `Text` is a unique single line of at most 90 characters. Have the release authority independently review the inputs and supply the plan file digest as `$PIN` out of band. Do not derive authority from the candidate's own output.

```json
{
  "revision": "<clean 40-hex Git SHA>",
  "before": {"worker": "<replace with worker object>", "hub": "<replace with hub object>"},
  "users": {"worker": "<service user>", "hub": "<service user>"},
  "known_hosts": "<digest>", "policy": "<digest>", "release": "<release.txt digest>",
  "binary": "<digest>", "manifest": "<digest>", "app_id": "<approved package>",
  "control": "<DNS control>",
  "request": {"Project": "<approved project>", "Text": "<unique title>", "Outcome": "<approved outcome>"}
}
```

## Forward gate

Start `"$G" --live "$D" "$PIN"`. Never advance on an error. Only perform the named step when prompted, then answer `yes` to check it. A failed observation is not a rollback; follow the rollback procedure below.

1. **Preflight.** Confirm the policy and authorization. The gate checks the revision, owner, unit definitions, release, private pins, baseline ports, loopback health and impersonation denial, old HTTPS service and routes. No new listener or mapping is allowed yet.
2. **Worker.** Install the reviewed `df3-live-serve.service`, `systemctl --user daemon-reload`, then `systemctl --user restart df3-live-serve.service`. Wait for admission. Require both the original loopback and only the pinned additional socket under the same PID, the approved image and Web manifest. Direct owner TCP must fail; the hub without its client certificate must receive the TLS certificate-required alert, not just a timeout.
3. **Relay.** On the hub only, `systemctl --user start df-tailnet-relay.service`. Require the exact loopback listener and prove that a non-Serve process is disconnected even for DAL. Do not publish if the isolation check fails.
4. **Mapping.** On the hub only, `tailscale serve --bg --https=443 http://127.0.0.1:17314`. Require a single `/` proxy for the pinned host on 443, HTTPS only, no Funnel, raw forwarding, path overrides or foreground mappings. On an independent authorized Linux observer **outside** the tailnet with working DNS and no overlapping private route, privately import the fresh `challenge.json`. Run `"$G" --outside "$D/challenge.json" >"$D/outside.json"` and return that file privately. Require a successful control lookup, private name unavailable and TCP denial at the pinned destination; the nonce must match this window. Also verify no public ingress in the approved network policy.
5. **Live probe.** Check exact `GET` and `HEAD /.well-known/assetlinks.json` without caller login/cookie: 200, JSON, `nosniff`, same length and headers, exact bytes, empty HEAD. Method, query, encoded and sibling paths must deny, not serve the SPA. Check shell, manifest and writable non-demo `/api/state?mode=live`. After separate confirmation the gate persists `write.intent`, requires empty 403 for missing/wrong Origin, bad fetch metadata and non-JSON writes, checks no matching request, then sends **one** approved same-origin JSON `POST /api/request?mode=live` and verifies 204 and exactly one matching request in fresh state. No retry. If interrupted, inspect the Book and reconcile by the approved title before any new decision. Never erase the intent to rerun a write.
6. **Phone.** Follow the next section. Only after the phone check does the gate repeat the host, isolation and old-service checks and write `observations.json`.

## Physical owner phone, not an emulator

Use a single USB-connected owner handset with supported Android App Links tools, Chrome and active private network access. Independently match the APK digest to the release receipt before installation. With only that handset connected:

```sh
adb install -r "$APK"
adb shell pm verify-app-links --re-verify "$APP_ID"
# Allow Android's verifier to finish; pending is not verified.
adb shell pm get-app-links "$APP_ID"
```

Require the exact package, signer certificate and hub `verified`. The gate uses `adb -d`, checks emulator properties, the installed base APK digest and link state. Those checks cannot establish physical presence alone. Witness and record each prompt: real owner device, toolbar-free Chrome TWA cold and warm launch, deep link and Back, theme, TalkBack, keyboard, protected read and authorized UI action, network loss without cached private data, and rejoin with fresh authenticated state. Do not repeat the probe request. Test the visible Custom Tab fallback separately under unavailable association and re-establish verification. A Custom Tab or PWA is safe fallback, **not** TWA acceptance. Never expose DAL publicly to satisfy a verifier.

During the checklist create `$D/phone.evidence` (private nonempty evidence index, ≤4 MiB) with UTC, window and artifact references, installed identity and independent witness/recording digests. Do not confirm unobserved items. Archive commands, status, revision, timings, policy, approvals, sanitized results and evidence hashes privately. `observations.json` is an observation index, not an owner decision, signed milestone or authority to retire previews.

## Rollback

Use `"$G" --rollback "$D" "$PIN"` with the same reviewed inputs. It observes the current full or partial deployment first. In an emergency or if observation itself fails, **stop the hub relay immediately**; do not wait for a receipt. Record missing evidence as a failure and reconcile manually.

1. **close-relay** — `systemctl --user stop df-tailnet-relay.service` on the hub. Verify the private listener is closed before touching Serve or the worker.
2. **unmap** — remove only this window's verified hub root mapping with `tailscale serve --https=443 off` if present. Never reset Serve or remove other routes. Keep the worker intact until this check passes.
3. **restore** — restore only the saved loopback serving unit and its approved Web manifest/image, reload the worker user manager and restart that serving unit only. Verify the previous hashes, browser via the last verified private path, local auth and meter, no extra bind, unchanged old routes and worker 443. Preserve the Book, keys, signing identity, daemon, unrelated services and write history. Archive `rollback.json` and any unresolved incident; no public fallback.

## Isolated L1

`"$G" --self-test` checks the unit contracts and mapping. `--offline /absolute/private/case.json` consumes the synthetic ordered snapshots and HTTP transcript defined in `v3/ops/cutover/control_plane_test.go`. Neither mode opens ports, contacts hosts, runs adb or emits live evidence. Run `cd v3 && go test -race -count=1 ./ops/cutover && go test -race -count=1 ./internal/api` sequentially.
