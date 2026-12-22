# Disposable smoke / d-fix drill (M1-44)

**[CODE ONLY — NOT ENABLED LIVE]**. This is not permission to publish, enable a fleet, or induce an outage. No production Book, target, credentials, Git remote or service is an input. Never import drill facts into another Book.

## Run two independent lanes

Use a reviewed checkout on a Linux worker with Go and its module cache, system Git, `bwrap` (user, PID, mount and network namespaces, `--bind-fd`), Landlock, `openat2`, executable `/tmp` and about 250 MiB per lane plus build space. From the repository root:

```bash
umask 077
script=v3/ops/cutover/release-drill.sh
success=$(mktemp -d /tmp/dfc-drill.XXXXXXXXXX)
repeat=$(mktemp -d /tmp/dfc-drill.XXXXXXXXXX)
printf 'recovery: %s\nrepeat: %s\n' "$success" "$repeat"
"$script" --disposable "$success" recovery
# Inspect the first receipt before starting the second lane.
"$script" --disposable "$repeat" repeat
```

Each directory must be new, empty, owned, `0700` and not a link. Only its new `run/` is mounted writable as `/drill`. The canonical example URL is a schema fixture: inside the networkless namespace Git's pack helper serves only the fresh `remote.git`. No host Git rewrite or fallback. The script builds the hook, a driver linked to the real `release.Execute`/`Record` packages, and `dfc` offline. Stage 3 and reviewer inputs are synthetic. A local signed activator installs the actual Git artifact and revision; the installed catalog's unavailable entry causes a real negative hook probe.

At **each** `approve TASK SHA DIGEST` prompt, inspect the staged files in another terminal (set `lane` to the directory printed above). Check the [native contract](native-release.md), task, attempt, candidate, baseline, artifact and executable pins. Type only the independently measured `site.json` digest plus Enter. No approval on mismatch. The ten-minute limit includes both approvals.

```bash
run="$lane/run"
site="$run/service/.config/df/release-bindings/agent-catalog"
sha256sum "$site"/{binding.json,site.json,l1.json,ci,deploy,smoke,rollback,askpass,observe,checks,catalog-read}
jq . "$site"/{binding.json,site.json}
git -C "$run/remote.git" rev-parse refs/heads/main
sha256sum "$run/installed/"*
```

Before the first approval the head and installation must be **B**. Before the second, check `root-release/restore.json` and the separate `root-release/show-<B>` observation: the branch must be **R**, the installed bytes **B**. The new manifest is for the single reviewed-scope repair based on R. Do not edit a generation or move its permit.

## Inspect and freeze

Exit zero emits only the private `run/receipt.json` on stdout. Compare `head_sha256` with `dfc book verify --book "$run/private/book.db" --json` using the matching reviewed binary. Two Green proofs do **not** imply two shipments.

```bash
jq . "$run/receipt.json"
R=$(jq -r .R "$run/receipt.json"); B=$(jq -r .B "$run/receipt.json")
git -C "$run/remote.git" show -s --format='%P %T' "$R"
git -C "$run/remote.git" rev-parse "$B^{tree}"
git -C "$run/remote.git" reflog show --format='%H' refs/heads/main
```

R must have only parent **S** and exactly B's tree. The reflog, newest first, is `child_sha, R, S, B`. The root proof failed smoke; match its `failure_sha256`, permit and probe evidence. `recovery` requires the child proof verified and no stop. `repeat` requires a child failure digest, exactly one open owner `red_stop_id` and a frozen child; **no second revert, restore or grandchild**. The failed child stays deployed in this isolated lane.

On drift, timeout, missing receipt or ambiguity: withhold approval, run `touch "$run/STOP"`, stop the drill and keep new automation disabled. Preserve the whole private directory, including all refs, Book sidecars, manifests, signed activation records and installed bytes. Reconcile actual heads and hashes with the journal before asking the owner. Never reset, force-push, retry an effect, or reuse the directory. Only start a fresh lane after clearance.

**D-118 remains open.** Only after authorization, repeat both runs with `--installed-sha256 "$approved_pin"` appended, using the independently approved installed `$HOME/.local/bin/dfc` and its matching reviewed source. The pinned binary runs hygiene and full Book verification in isolation; publication uses the linked pipeline and a drill-only SHA-to-action receipt adapter, not a running daemon. Record both chain heads and binary pins privately. A source run or CLI verification alone is not installed-controller live acceptance.
