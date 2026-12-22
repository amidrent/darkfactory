#!/usr/bin/env bash
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INPUT="${SCRIPT_DIR}/fleet-prod.json"
OUTPUT=""
TARGET_HOME="${HOME}"
REGISTRY=""
SPACE_MACHINE=""
SPACE_HOME=""
TOOLS_DIR=""
SANDBOX_IMAGE=""
RESOLVE_IMAGE=0
USE_HC_RPC=0
HC_BIN=""
VALIDATE_ONLY=0
CHECK_REGISTRY=0
ENSURE_SPACES=0
HEAL_ALL=0
MKDIRS=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --input)
      INPUT="$2"; shift 2 ;;
    --output)
      OUTPUT="$2"; shift 2 ;;
    --home)
      TARGET_HOME="$2"; shift 2 ;;
    --registry)
      REGISTRY="$2"; shift 2 ;;
    --space-machine|--space-home)
      if [[ -z "${2:-}" || "$2" == -* ]]; then
        echo "Supply a value for $1" >&2
        exit 2
      fi
      if [[ "$1" == --space-machine ]]; then
        SPACE_MACHINE="$2"
      else
        SPACE_HOME="$2"
      fi
      shift 2 ;;
    --tools)
      TOOLS_DIR="$2"; shift 2 ;;
    --image)
      SANDBOX_IMAGE="$2"; shift 2 ;;
    --resolve-image)
      RESOLVE_IMAGE=1; shift ;;
    --use-hc-rpc)
      USE_HC_RPC=1; shift ;;
    --hc-bin)
      HC_BIN="$2"; shift 2 ;;
    --validate-only)
      VALIDATE_ONLY=1; shift ;;
    --check-registry)
      CHECK_REGISTRY=1; shift ;;
    --ensure-spaces)
      ENSURE_SPACES=1; shift ;;
    --heal-all)
      HEAL_ALL=1; shift ;;
    --mkdirs)
      MKDIRS=1; shift ;;
    -h|--help)
      cat <<'EOF'
Usage: generate-fleet.sh [options]
  --input FILE         Path to fleet-prod.json (default: alongside script)
  --output FILE        Destination 0600 df3 portfolio YAML
  --home DIR           Target user home directory (default: $HOME)
  --registry FILE      Path to Herdr docs.json
  --space-machine HOST Remote Herdr machine for --check-registry and --ensure-spaces
  --space-home DIR     Absolute home on that machine. Supply both Space options together.
  --tools DIR          Override read-only L1 tools mount directory
  --image SHA256       Pinned rootless Docker image ID (sha256:...) for L1 checks
  --resolve-image      Resolve sandbox_image_tag via rootless docker image inspect
  --use-hc-rpc         Force Herdr Core doc.get/doc.set optimistic-concurrency RPC
  --hc-bin PATH        Override hc executable path for Herdr RPC
  --validate-only      Validate fleet-prod.json without writing YAML
  --check-registry     Inspect Herdr docs.json space bindings (read-only)
  --ensure-spaces      Repair known project bindings and create permitted missing Spaces
  --mkdirs             Create 0700 df3 state/spool/tree/port/cli/tools directories under --home

Publication (no discovery or network I/O): set publish=true, local_merge=false,
scope_mode=strict, verify_remote=true, smoke_cmd, release_binding and optionally
smoke_timeout_seconds (1..300, default 60). The opaque ID must match the private
0600 binding.json in $HOME/.config/df/release-bindings/<project>/ (0700).
Required keys: id, project, repo (absolute), owner, remote, visibility, branch,
machine, terminalmachine, lastverified, sha256 (askpass/ci/deploy/smoke/rollback
→ hex digests of the adjacent 0700 executables), artifacts (absolute installed
baseline paths → hex digests). Never put bindings or credentials in fleet JSON.
EOF
      exit 0 ;;
    *)
      echo "Unknown option: $1" >&2
      exit 2 ;;
  esac
done

if [ "$VALIDATE_ONLY" -eq 0 ] && [ -z "$OUTPUT" ] && [ "$CHECK_REGISTRY" -eq 0 ] && [ "$ENSURE_SPACES" -eq 0 ]; then
  echo "Supply --output FILE, --validate-only, --check-registry, or --ensure-spaces" >&2
  exit 2
fi

python3 - "$INPUT" "$OUTPUT" "$TARGET_HOME" "$REGISTRY" "$SPACE_MACHINE" "$SPACE_HOME" \
  "$TOOLS_DIR" "$SANDBOX_IMAGE" "$RESOLVE_IMAGE" "$USE_HC_RPC" "$HC_BIN" \
  "$VALIDATE_ONLY" "$CHECK_REGISTRY" "$ENSURE_SPACES" "$HEAL_ALL" "$MKDIRS" <<'PY'
import fcntl
import hashlib
import json
import os
import pathlib
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time
from collections import defaultdict

(
    input_path,
    output_path,
    target_home,
    registry_path,
    space_machine,
    space_home_arg,
    tools_override,
    sandbox_image,
    resolve_image,
    use_hc_rpc,
    hc_bin_arg,
    validate_only,
    check_registry,
    ensure_spaces,
    heal_all,
    mkdirs,
) = sys.argv[1:]

resolve_image = resolve_image == "1"
use_hc_rpc = use_hc_rpc == "1"
validate_only = validate_only == "1"
check_registry = check_registry == "1"
ensure_spaces = ensure_spaces == "1"
heal_all = heal_all == "1"
mkdirs = mkdirs == "1"

REQUIRED_PROJECTS = {
    "darkfactory",
    "optimization",
    "armwrestling-world-model",
    "hilbert-agent",
    "autoresearcher",
    "lh-interview-coach",
    "music-restoration",
    "personal-intel",
    "bsu-cabinet-skill",
    "agent-catalog",
}
PRIVATE_LOCKED = {"personal-intel", "optimization", "moml-course"}
SMOKE_ACTIONS = {
    "darkfactory": "factory-live",
    "agent-catalog": "catalog-read",
    "bsu-cabinet-skill": "cabinet-read",
    "lh-interview-coach": "coach-read",
    "hilbert-agent": "hilbert-read",
    "music-restoration": "audio-read",
    "autoresearcher": "research-read",
    "armwrestling-world-model": "model-read",
}
RELEASE_KEYS = {"smoke_cmd", "smoke_timeout_seconds", "verify_remote", "release_binding"}
PROJECT_KEYS = RELEASE_KEYS | {
    "project", "name", "space", "repo_rel", "rank", "slots", "branch", "scope_mode",
    "l1_cmd", "default_profile", "external_sandbox", "agy_mode", "agy_fallback",
    "codex_backend", "stage3_cutover_at", "publish", "publish_locked", "local_merge",
    "create_space_if_missing", "wall_seconds", "idle_seconds", "check_timeout_seconds",
}
HOOKS = ("ci", "deploy", "smoke", "rollback")
CORE_RE = re.compile(r"[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}")
VALID_PROFILES = {"quick", "feature", "hardened", "research"}
VALID_AGY_MODES = {"interactive_persist", "headless_persist"}
VALID_CODEX_BACKENDS = {"codex", "pi", "auto", "pi-persistent"}
VALID_BRANCHES = {"main", "master"}
VALID_SCOPE_MODES = {"warn", "strict"}
RETIRED_RE = re.compile(
    r"(?i)(?:"
    + "gemini" + r"[-_]4[-_]" + "argon|"
    + "gpt" + r"[-_]6\.2[-_](?:" + "astra|" + "sol)|"
    + "claude" + r"[-_]" + "sonnet"
    + r")(?:\b|_)"
)
SPACE_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$")
SPACE_MACHINE_RE = re.compile(r"[A-Za-z0-9](?:[A-Za-z0-9._-]{0,126}[A-Za-z0-9])?")
SPACE_HOME_METACHARS = frozenset(";|&$`'\"\\<>(){}[]*?!#~")
PROJECT_ID_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,63}$")
IMAGE_ID_RE = re.compile(r"^sha256:[a-f0-9]{64}$")

home = pathlib.Path(target_home).resolve()
space_home = home
if bool(space_machine) != bool(space_home_arg):
    sys.exit("FATAL: supply --space-machine and --space-home together")
if space_machine:
    # Match Herdr's machine aliases and reject unresolved deployment placeholders.
    if (
        not SPACE_MACHINE_RE.fullmatch(space_machine)
        or space_machine.lower() == "local"
        or "__DF_" in space_machine
    ):
        sys.exit("FATAL: invalid --space-machine host")
    space_home_arg = space_home_arg.removesuffix("/")
    if (
        not space_home_arg.startswith("/")
        or any(part.strip() in ("", ".", "..") for part in space_home_arg.split("/")[1:])
        or not space_home_arg.isprintable() or space_home_arg != space_home_arg.strip()
        or not SPACE_HOME_METACHARS.isdisjoint(space_home_arg)
        or "__DF_" in space_home_arg
    ):
        sys.exit("FATAL: --space-home must be a clean, absolute, non-root directory")
    space_home = pathlib.PurePosixPath(space_home_arg)

raw = pathlib.Path(input_path).read_text(encoding="utf-8")
if RETIRED_RE.search(raw):
    sys.exit("FATAL: fleet-prod.json contains a retired model ID")

def unique_object(pairs):
    result = dict(pairs)
    if len({k.upper() for k in result}) != len(pairs):
        raise ValueError("duplicate key")
    return result


try:
    cfg = json.loads(raw, object_pairs_hook=unique_object)
except (ValueError, RecursionError):
    sys.exit("FATAL: invalid JSON or duplicate fleet key")
if not isinstance(cfg, dict) or cfg.keys() & (RELEASE_KEYS | {"release_bindings", "hooks", "native", "askpass", "remote", "terminalmachine"}):
    sys.exit("FATAL: use per-project publication fields and private bindings only")

slots = int(cfg.get("slots", 0))
slot_mib = int(cfg.get("memory_per_slot_mib", 0))
machine = str(cfg.get("machine", "")).strip()
if slots < 1 or slot_mib < 256 or not machine:
    sys.exit("FATAL: invalid global slots, memory_per_slot_mib, or machine")

VALID_SEAT_ROLES = {"teamlead", "worker", "spec_critic", "critic", "spec_review", "arbiter"}
SEAT_ROLE_ORDER = ["teamlead", "worker", "critic", "spec_critic", "spec_review", "arbiter"]
VALID_BILLING_MODES = {"subscription", "free"}
FREE_BILLING_SEATS = {"devin/swe-2.1", "pi/deepseek-v4.1-flash-free"}
SEAT_KEYS = {"provider", "family", "model", "enabled", "roles", "billing_mode"}
seats = cfg.get("seats") or []
if not isinstance(seats, list) or not seats:
    sys.exit("FATAL: seats must be non-empty")
active_seats = []
seat_providers = set()
seat_families = set()
seat_keys = set()
seat_role_merges = []
seat_billing_modes = {}
seen_seat_ids = set()
for s in seats:
    if not isinstance(s, dict):
        sys.exit(f"FATAL: invalid seat entry: {s}")
    for key in s:
        if key not in SEAT_KEYS:
            sys.exit(f"FATAL: unknown seat key {key!r} in seat entry: {s}")
    prov = s.get("provider")
    fam = s.get("family")
    model = s.get("model")
    if (
        not isinstance(prov, str)
        or not isinstance(fam, str)
        or not isinstance(model, str)
        or not prov
        or not fam
        or not model
        or RETIRED_RE.search(model)
    ):
        sys.exit(f"FATAL: invalid or retired seat: {s}")
    seat_id = f"{prov}/{model}"
    if seat_id in seen_seat_ids:
        sys.exit(f"FATAL: duplicate seat {seat_id}")
    seen_seat_ids.add(seat_id)
    if "enabled" in s:
        enabled = s["enabled"]
        if not isinstance(enabled, bool):
            sys.exit(
                f"FATAL: seat {prov}/{model} field 'enabled' must be JSON boolean, "
                f"got {type(enabled).__name__} ({enabled!r})"
            )
    else:
        enabled = True
    roles = []
    if "roles" in s:
        raw_roles = s["roles"]
        if not isinstance(raw_roles, list):
            sys.exit(
                f"FATAL: seat {prov}/{model} field 'roles' must be JSON list, "
                f"got {type(raw_roles).__name__} ({raw_roles!r})"
            )
        seen_roles = set()
        for role in raw_roles:
            if not isinstance(role, str) or role not in VALID_SEAT_ROLES:
                sys.exit(f"FATAL: seat {prov}/{model} has invalid role {role!r}")
            if role not in seen_roles:
                seen_roles.add(role)
                roles.append(role)
    billing_mode = None
    if "billing_mode" in s:
        billing_mode = s["billing_mode"]
        if not isinstance(billing_mode, str) or billing_mode not in VALID_BILLING_MODES:
            sys.exit(
                f"FATAL: seat {seat_id} field 'billing_mode' must be one of "
                f"{sorted(VALID_BILLING_MODES)}, got {billing_mode!r}"
            )
        if billing_mode == "free" and seat_id not in FREE_BILLING_SEATS:
            sys.exit(f"FATAL: seat {seat_id} cannot use billing_mode 'free'")
    if not enabled:
        continue
    if billing_mode is None:
        sys.exit(
            f"FATAL: active seat {seat_id} requires explicit 'billing_mode' "
            f"({sorted(VALID_BILLING_MODES)})"
        )
    active_seats.append(s)
    seat_providers.add(prov)
    seat_families.add(fam)
    seat_keys.add(seat_id)
    seat_billing_modes[seat_id] = billing_mode
    if roles:
        seat_role_merges.append((seat_id, roles))
if not active_seats:
    sys.exit("FATAL: seats must contain at least one enabled seat")
if len(seat_families) < 2:
    sys.exit("FATAL: fleet seats must provide at least 2 independent model families for blind cross-family L2")

if "role_providers" in cfg:
    role_providers = cfg["role_providers"]
else:
    role_providers = {}
if not isinstance(role_providers, dict):
    sys.exit("FATAL: role_providers must be a JSON object")
for role in role_providers:
    if not isinstance(role, str) or role not in VALID_SEAT_ROLES:
        sys.exit(f"FATAL: unknown role_providers key {role!r}")
for role, provs in role_providers.items():
    if not isinstance(provs, list) or not provs:
        sys.exit(f"FATAL: role_providers[{role}] must be a non-empty list")
    for p in provs:
        if not isinstance(p, str) or (p not in seat_providers and p not in seat_keys):
            sys.exit(f"FATAL: role_providers[{role}] references unenrolled provider or seat {p}")

effective_role_providers = {}
for role, provs in role_providers.items():
    merged = []
    for p in provs:
        if p not in merged:
            merged.append(p)
    effective_role_providers[role] = merged
for seat_key, roles in seat_role_merges:
    for role in roles:
        merged = effective_role_providers.setdefault(role, [])
        if seat_key not in merged:
            merged.append(seat_key)

projects = cfg.get("projects") or []
seen_ids = set()
seen_spaces = set()
seen_names = set()
seen_repos = set()

def require_bool(mapping: dict, key: str, default: bool, label: str) -> bool:
    if key not in mapping:
        return default
    val = mapping[key]
    if not isinstance(val, bool):
        sys.exit(f"FATAL: {label} field {key!r} must be JSON boolean, got {type(val).__name__} ({val!r})")
    return val

def require_int(mapping: dict, key: str, default: int, label: str) -> int:
    if key not in mapping:
        return default
    val = mapping[key]
    if isinstance(val, bool) or not isinstance(val, int):
        sys.exit(f"FATAL: {label} field {key!r} must be JSON integer, got {type(val).__name__} ({val!r})")
    return val

def protected(path, mode, directory=False):
    st = path.lstat()
    return (path.resolve(strict=True) == path and st.st_uid == os.geteuid()
            and stat.S_IMODE(st.st_mode) == mode
            and (stat.S_ISDIR(st.st_mode) if directory else stat.S_ISREG(st.st_mode) and st.st_nlink == 1))


def matches_digest(path, digest):
    if not isinstance(digest, str) or not re.fullmatch(r"[0-9a-f]{64}", digest):
        return False
    with path.open("rb") as stream:
        h = hashlib.sha256()
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest() == digest


def publication(p, pid):
    # The ID is data, never a path. There is one independent pin per allowed project.
    root = home / ".config/df/release-bindings"
    directory = root / pid
    manifest = directory / "binding.json"
    repo = home / p["repo_rel"]
    branch = "master" if pid == "music-restoration" else "main"
    visibility = "private" if pid == "armwrestling-world-model" else "public"
    timeout = require_int(p, "smoke_timeout_seconds", 60, f"project {pid}")
    if (p.get("smoke_cmd") != SMOKE_ACTIONS[pid] or not 1 <= timeout <= 300
            or p.get("verify_remote") is not True or p.get("branch") != branch
            or not isinstance(p.get("release_binding"), str)
            or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,63}", p["release_binding"])
            or cfg["machine"] != machine or not CORE_RE.fullmatch(machine)):
        sys.exit(f"FATAL: invalid publication policy for {pid}")
    try:
        for parent in (root.parent, root.parent.parent):
            st = parent.lstat()
            if not stat.S_ISDIR(st.st_mode) or st.st_uid != os.geteuid() or st.st_mode & 0o022:
                raise ValueError()
        if (not repo.is_dir() or repo.resolve(strict=True) != repo or root.is_relative_to(repo)
                or repo.is_relative_to(root) or not protected(root, 0o700, directory=True)
                or not protected(directory, 0o700, directory=True)
                or not protected(manifest, 0o600) or manifest.stat().st_size > 65536):
            raise ValueError()
        b = json.loads(manifest.read_text(encoding="utf-8"), object_pairs_hook=unique_object)
        if set(b) != {"id", "project", "repo", "owner", "remote", "visibility", "branch", "machine",
                      "terminalmachine", "lastverified", "sha256", "artifacts"}:
            raise ValueError()
        terminal = b["terminalmachine"]
        if (b["id"] != p["release_binding"] or b["project"] != pid or b["repo"] != str(repo)
                or b["machine"] != machine or not CORE_RE.fullmatch(terminal)
                or terminal.lower() in ("local", "localhost", machine.lower())
                or b["branch"] != branch or b["visibility"] != visibility
                or len(b["owner"]) > 39 or not re.fullmatch(r"[a-z0-9]+(?:-[a-z0-9]+)*", b["owner"])
                or b["remote"] != f"https://github.com/{b['owner']}/{pid}.git"
                or not re.fullmatch(r"[0-9a-f]{40}", b["lastverified"]) or b["lastverified"] == "0" * 40
                or set(b["sha256"]) != {"askpass", *HOOKS} or not b["artifacts"]):
            raise ValueError()
        for name, digest in b["sha256"].items():
            path = directory / name
            if not protected(path, 0o700) or not matches_digest(path, digest):
                raise ValueError()
        for target, digest in b["artifacts"].items():
            path = pathlib.Path(target)
            if (not path.is_absolute() or str(path) != target or path.resolve(strict=True) != path
                    or path.is_relative_to(repo) or path.is_relative_to(root) or not path.is_file()
                    or not matches_digest(path, digest)):
                raise ValueError()
    except (OSError, KeyError, TypeError, ValueError, AttributeError, RuntimeError):
        sys.exit(f"FATAL: missing, unsafe or mismatched private release binding for {pid}")
    return {
        "release_binding": b["id"], "smoke_cmd": SMOKE_ACTIONS[pid], "smoke_timeout_seconds": timeout,
        "verify_remote": True, "lastverified": b["lastverified"], "terminalmachine": terminal,
        "native": {"remote": b["remote"], "askpass": str(directory / "askpass")},
        "hooks": {stage: str(directory / stage) for stage in HOOKS},
    }


publications = {}
seen_bindings = set()
default_agy_fallback = require_bool(cfg, "default_agy_fallback", True, "fleet config")
stage3_cutover_at = require_int(cfg, "stage3_cutover_at", 0, "fleet config")
if stage3_cutover_at <= 0:
    sys.exit(f"FATAL: fleet config field 'stage3_cutover_at' must be a positive Unix-ms integer, got {stage3_cutover_at!r}")

for idx, p in enumerate(projects, start=1):
    if not isinstance(p, dict) or not p.keys() <= PROJECT_KEYS:
        sys.exit(f"FATAL: unknown or invalid project fields at #{idx}")
    pid = str(p.get("project", "")).strip()
    name = str(p.get("name", "")).strip()
    space = str(p.get("space", "")).strip()
    repo_rel = str(p.get("repo_rel", "")).strip()
    branch = str(p.get("branch", "")).strip()
    l1_cmd = str(p.get("l1_cmd", "")).strip()
    scope_mode = str(p.get("scope_mode", "warn")).strip()
    profile = str(p.get("default_profile", "feature")).strip()
    agy_mode = str(p.get("agy_mode", cfg.get("default_agy_mode", "interactive_persist"))).strip()
    external_sandbox = require_bool(p, "external_sandbox", False, f"project {pid or idx}")
    default_cb = "codex" if (profile == "hardened" and not external_sandbox) else str(cfg.get("default_codex_backend", "auto")).strip()
    codex_backend = str(p.get("codex_backend", default_cb)).strip()
    pslots = int(p.get("slots", 1))
    publish = require_bool(p, "publish", False, f"project {pid or idx}")
    local_merge = require_bool(p, "local_merge", False, f"project {pid or idx}")
    require_bool(p, "agy_fallback", default_agy_fallback, f"project {pid or idx}")
    require_bool(p, "create_space_if_missing", False, f"project {pid or idx}")
    locked = require_bool(p, "publish_locked", pid in PRIVATE_LOCKED, f"project {pid or idx}")
    p_cutover = require_int(p, "stage3_cutover_at", stage3_cutover_at, f"project {pid or idx}")
    if p_cutover <= 0:
        sys.exit(f"FATAL: project {pid or idx} stage3_cutover_at must be a positive Unix-ms integer, got {p_cutover!r}")

    if pid != p.get("project") or not PROJECT_ID_RE.fullmatch(pid):
        sys.exit(f"FATAL: project #{idx} invalid id: {pid!r}")
    if pid in seen_ids:
        sys.exit(f"FATAL: duplicate project id: {pid}")
    if not name or name in seen_names:
        sys.exit(f"FATAL: project {pid} missing or duplicate Herdr Space name: {name!r}")
    if not SPACE_ID_RE.match(space) or space in seen_spaces:
        sys.exit(f"FATAL: project {pid} missing, invalid, or duplicate Herdr Space ID: {space!r}")
    if not repo_rel or repo_rel.startswith("/") or ".." in pathlib.PurePosixPath(repo_rel).parts:
        sys.exit(f"FATAL: project {pid} must use clean relative repo_rel, got {repo_rel!r}")
    if space_machine and len(str(space_home / repo_rel)) > 4096:
        sys.exit(f"FATAL: --space-home makes the Herdr folder for {pid} too long")
    if repo_rel in seen_repos:
        sys.exit(f"FATAL: duplicate repo_rel: {repo_rel}")
    if branch not in VALID_BRANCHES:
        sys.exit(f"FATAL: project {pid} invalid branch {branch!r}")
    if not l1_cmd:
        sys.exit(f"FATAL: project {pid} missing l1_cmd")
    if scope_mode not in VALID_SCOPE_MODES:
        sys.exit(f"FATAL: project {pid} invalid scope_mode {scope_mode!r}")
    if profile not in VALID_PROFILES:
        sys.exit(f"FATAL: project {pid} invalid default_profile {profile!r}")
    if agy_mode not in VALID_AGY_MODES:
        sys.exit(f"FATAL: project {pid} invalid agy_mode {agy_mode!r}")
    if codex_backend not in VALID_CODEX_BACKENDS:
        sys.exit(f"FATAL: project {pid} invalid codex_backend {codex_backend!r}")
    if profile == "hardened" and not external_sandbox and codex_backend != "codex":
        sys.exit(f"FATAL: hardened project {pid} without external_sandbox must use codex_backend='codex', got {codex_backend!r}")
    if pslots < 1:
        sys.exit(f"FATAL: project {pid} slots must be >= 1")
    if pid in PRIVATE_LOCKED and publish:
        sys.exit(f"FATAL: strictly private project {pid} must have publish=false")
    if pid in PRIVATE_LOCKED and local_merge:
        sys.exit(f"FATAL: strictly private project {pid} must have local_merge=false")

    # Upgrade the old local-only format; an explicit unlock is never a migration.
    if pid in PRIVATE_LOCKED and "publish_locked" not in p:
        p["scope_mode"] = "strict"
    if (pid in PRIVATE_LOCKED and not locked) or (locked and (publish or local_merge)):
        sys.exit(f"FATAL: publication lock violation for {pid}")
    if (locked or publish) and p.get("scope_mode") != "strict":
        sys.exit(f"FATAL: project {pid} requires scope_mode=strict")
    if (publish or local_merge) and pid not in SMOKE_ACTIONS:
        sys.exit(f"FATAL: project {pid} is not authorized for publication or local merge")
    if publish:
        if (p.get("local_merge") is not False or not isinstance(p.get("release_binding"), str)
                or p["release_binding"] in seen_bindings):
            sys.exit(f"FATAL: publication requires local_merge=false and a unique binding for {pid}")
        publications[pid] = publication(p, pid)
        seen_bindings.add(p["release_binding"])
    elif p.keys() & RELEASE_KEYS:
        sys.exit(f"FATAL: project {pid} cannot carry inactive publication fields")
    p["publish_locked"] = locked

    seen_ids.add(pid)
    seen_names.add(name)
    seen_spaces.add(space)
    seen_repos.add(repo_rel)

missing_req = sorted(REQUIRED_PROJECTS - seen_ids)
if missing_req:
    sys.exit(f"FATAL: missing required portfolio projects: {', '.join(missing_req)}")

state_root = home / cfg["state_rel"]
bin_path = home / cfg["bin_rel"]
agy_persist_bin = home / cfg["agy_persist_bin_rel"]
pi_runner_bin = home / cfg.get("pi_runner_bin_rel", ".agents/bin/pi-runner")
pi_codex_bin = home / cfg.get("pi_codex_bin_rel", ".agents/bin/pi-codex")
reg_file = pathlib.Path(registry_path) if registry_path else (home / cfg["registry_rel"])
tools_rel = str(cfg.get("tools_rel", "")).strip()
tools_dir = pathlib.Path(tools_override).resolve() if tools_override else ((home / tools_rel) if tools_rel else None)

if publications:
    private_root = home / ".config/df/release-bindings"
    exposed = [state_root, home / ".df3p", *(home / p["repo_rel"] for p in projects)]
    if tools_dir is not None:
        exposed.append(tools_dir)
    for path in exposed:
        real = path.resolve()
        if real.is_relative_to(private_root) or private_root.is_relative_to(real):
            sys.exit("FATAL: private release bindings overlap worker paths")

if resolve_image and not sandbox_image:
    tag = str(cfg.get("sandbox_image_tag", "")).strip()
    if not tag:
        sys.exit("FATAL: --resolve-image requested but sandbox_image_tag is empty in fleet-prod.json")
    env = os.environ.copy()
    if "DOCKER_HOST" not in env:
        rt = env.get("XDG_RUNTIME_DIR") or f"/run/user/{os.getuid()}"
        sock = pathlib.Path(rt) / "docker.sock"
        if sock.exists():
            env["DOCKER_HOST"] = f"unix://{sock}"
    try:
        res = subprocess.run(
            ["docker", "image", "inspect", "--format", "{{.Id}}", tag],
            capture_output=True,
            text=True,
            env=env,
            timeout=15,
            check=False,
        )
    except OSError as exc:
        sys.exit(f"FATAL: failed to run docker image inspect for {tag}: {exc}")
    if res.returncode != 0:
        sys.exit(f"FATAL: rootless Docker image {tag} not found; run prepare-l1-sandbox.sh first")
    sandbox_image = res.stdout.strip()

if sandbox_image and not IMAGE_ID_RE.match(sandbox_image):
    sys.exit(f"FATAL: invalid sandbox image ID {sandbox_image!r} (expected sha256:<64 hex>)")


def normalized_machine(value):
    return "" if value in (None, "", "local") else str(value)


def space_path(path, existing_machine=""):
    # Only local-to-local comparisons may resolve a registry path on this host.
    if space_machine or existing_machine:
        return pathlib.PurePosixPath(path)
    return pathlib.Path(path).resolve()


def is_linked_worktree_of(raw_folder_str, repo_path):
    if not isinstance(raw_folder_str, str) or not raw_folder_str:
        return False
    raw_path = pathlib.Path(raw_folder_str)
    if not raw_path.is_absolute() or ".." in raw_path.parts:
        return False
    try:
        if raw_path.is_symlink() or raw_path.resolve() != raw_path or not raw_path.is_dir():
            return False
        gitfile = raw_path / ".git"
        if gitfile.is_symlink() or not gitfile.is_file():
            return False
        # Inherited Git overrides must not identify a different checkout as this project.
        result = subprocess.run(
            ["git", "-C", str(raw_path), "rev-parse", "--path-format=absolute", "--git-common-dir"],
            env={k: v for k, v in os.environ.items() if not k.startswith("GIT_")},
            capture_output=True, text=True, timeout=5, check=False,
        )
        common = pathlib.Path(result.stdout.strip())
        return (
            result.returncode == 0 and common.is_absolute()
            and common.resolve() == (repo_path.resolve() / ".git").resolve()
        )
    except (OSError, RuntimeError, ValueError, subprocess.TimeoutExpired):
        return False


def known_project_folder(p, folder, existing_machine, raw_folder=""):
    if not folder or ".." in folder.parts:
        return False
    tree_rel = pathlib.PurePosixPath(cfg["state_rel"]) / "trees" / p["project"]

    # A partial rebind can leave the hub path on the requested machine.
    roots = {space_home, home, pathlib.PurePosixPath(target_home)}
    if any(folder == root / p["repo_rel"] for root in roots):
        return True
    known_tree = any(folder.is_relative_to(root / tree_rel) for root in roots)
    if normalized_machine(existing_machine):
        return known_tree
    # Only a local source can have a checkout or tree resolved by the hub.
    repo_path = home / p["repo_rel"]
    if folder == repo_path.resolve():
        return True
    if known_tree or folder.is_relative_to((home / tree_rel).resolve()):
        # Preserve stale managed bindings, but never trust a foreign checkout by location.
        if not os.path.lexists(pathlib.Path(raw_folder) / ".git"):
            return True
    return is_linked_worktree_of(raw_folder, repo_path)


def index_spaces(spaces_list):
    if not isinstance(spaces_list, list):
        sys.exit("FATAL: unexpected Herdr registry format (spaces is not a list)")
    by_id = {}
    name_ids = defaultdict(set)
    folder_ids = defaultdict(set)
    for s in spaces_list:
        if not isinstance(s, dict):
            continue
        sid = s.get("id")
        if sid in seen_spaces and sid in by_id:
            sys.exit(f"FATAL: duplicate Herdr Space ID {sid}")
        machine_key = normalized_machine(s.get("machine"))
        folder = None
        raw_folder = s.get("folder")
        if isinstance(raw_folder, str) and raw_folder:
            try:
                folder = space_path(raw_folder, machine_key)
            except (OSError, RuntimeError, ValueError):
                folder = None
        by_id[sid] = (s, folder, raw_folder)
        name_ids[s.get("name")].add(sid)
        folder_ids[machine_key, folder].add(sid)
    return by_id, name_ids, folder_ids


def evaluate_spaces(spaces_list):
    by_id, name_ids, folder_ids = index_spaces(spaces_list)
    missing = []
    repairable = []
    bound = 0
    for p in projects:
        pid = p["project"]
        sid = p["space"]
        sname = p["name"]
        expected_folder = space_path(space_home / p["repo_rel"])
        binding = {"name": sname, "folder": str(expected_folder)}
        if space_machine:
            binding["machine"] = space_machine
        if (name_ids[sname] | folder_ids[space_machine, expected_folder]) - {sid}:
            sys.exit(f"FATAL: Herdr Space name/folder collision for {pid} ({sname})")
        existing, ex_folder, raw_folder = by_id.get(sid, (None, None, None))
        if existing is None:
            missing.append((p, binding))
            continue
        ex_name = existing.get("name", "")
        ex_machine = existing.get("machine")
        # Resolved local aliases count for collisions but cannot authorize a binding.
        canonical = ex_folder is not None and pathlib.PurePosixPath(raw_folder) == ex_folder
        if space_machine:
            matches = all(existing.get(key) == value for key, value in binding.items())
        else:
            matches = (
                ex_machine is None and "machine" not in existing
                and ex_name == sname and ex_folder == expected_folder
            )
        if canonical and matches:
            bound += 1
        elif (
            ensure_spaces and canonical and ex_name in ("", sname)
            and ex_machine in (None, "", "local", space_machine)
            and known_project_folder(p, ex_folder, ex_machine, raw_folder)
        ):
            repairable.append((existing, binding))
        else:
            sys.exit(
                f"FATAL: Herdr Space conflict for {pid} ({sid}): "
                f"registry has name={ex_name!r} folder={str(ex_folder)!r} machine={ex_machine!r}, "
                f"expected {binding!r}"
            )
    return bound, missing, repairable


def apply_space_changes(spaces_list, missing, repairable):
    unresolved = [p["project"] for p, _ in missing if not (heal_all or p.get("create_space_if_missing"))]
    if unresolved:
        sys.exit(f"FATAL: missing non-creatable Herdr Spaces for: {', '.join(unresolved)}")
    for existing, binding in repairable:
        if not space_machine:
            existing.pop("machine", None)
        existing.update(binding)
    to_add = [{"id": p["space"], **binding, "tabs": []} for p, binding in missing]
    spaces_list.extend(to_add)
    summary = f"spaces_created={len(to_add)}"
    if to_add:
        summary += f" ({','.join(s['name'] for s in to_add)})"
    if repairable:
        summary += f" spaces_repaired={len(repairable)}"
    return summary


def try_acquire_offline_core_lock(reg_path: pathlib.Path):
    """Acquire exclusive flock on Herdr's shared core.lock for offline docs.json edits.

    Returns an open, exclusively flocked file descriptor if herdr-core is provably offline,
    or None if herdr-core is live (flock contended, live Unix socket in core.lock, or open error).
    The caller MUST keep the returned fd open and flocked across the entire
    read -> modify -> write -> atomic rename sequence before releasing.
    """
    core_lock = reg_path.parent / "core.lock"
    open_flags = os.O_CREAT | os.O_RDWR
    if hasattr(os, "O_NOFOLLOW"):
        open_flags |= os.O_NOFOLLOW
    for _ in range(3):
        try:
            fd = os.open(str(core_lock), open_flags, 0o600)
        except OSError:
            # Cannot safely open core.lock to prove it is unlocked -> fail closed as live.
            return None
        try:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                os.close(fd)
                return None
            # Verify the locked fd still corresponds to the path on disk (guard against unlink/replace race).
            try:
                st_fd = os.fstat(fd)
                st_path = os.stat(core_lock)
            except OSError:
                fcntl.flock(fd, fcntl.LOCK_UN)
                os.close(fd)
                continue
            if (st_fd.st_dev, st_fd.st_ino) != (st_path.st_dev, st_path.st_ino):
                fcntl.flock(fd, fcntl.LOCK_UN)
                os.close(fd)
                continue
            # Secondary check while holding core.lock: if core.lock points to an existing Unix socket,
            # fail closed as live so we never write offline beside a running daemon.
            try:
                sock_path = os.pread(fd, 4096, 0).decode("utf-8", errors="ignore").strip()
                if sock_path and stat.S_ISSOCK(os.stat(sock_path).st_mode):
                    fcntl.flock(fd, fcntl.LOCK_UN)
                    os.close(fd)
                    return None
            except OSError:
                pass
            return fd
        except BaseException:
            try:
                fcntl.flock(fd, fcntl.LOCK_UN)
            except OSError:
                pass
            os.close(fd)
            raise
    return None


def hc_rpc_session(hc_exe: str, requests: list):
    proc = subprocess.Popen(
        [hc_exe, "connect"],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    assert proc.stdin is not None and proc.stdout is not None
    responses = {}
    try:
        for req in requests:
            proc.stdin.write(json.dumps(req, ensure_ascii=False) + "\n")
        proc.stdin.flush()
        proc.stdin.close()
        target_ids = {r["id"] for r in requests}
        while len(responses) < len(target_ids):
            line = proc.stdout.readline()
            if not line:
                break
            line = line.strip()
            if not line:
                continue
            obj = json.loads(line)
            if isinstance(obj, dict) and obj.get("id") in target_ids:
                responses[obj["id"]] = obj
    finally:
        try:
            proc.terminate()
            proc.wait(timeout=5)
        except Exception:
            proc.kill()
            proc.wait(timeout=5)
    stderr_txt = proc.stderr.read().strip() if proc.stderr else ""
    return responses, stderr_txt


def backup_registry(path: pathlib.Path):
    backup = path.with_name(f"{path.name}.pre-df3-{int(time.time())}.bak")
    shutil.copy2(path, backup)
    os.chmod(backup, 0o600)
    return backup.name


def ensure_spaces_via_hc_rpc(hc_exe: str, reg_path: pathlib.Path):
    backup_name = ""
    max_attempts = 8
    for attempt in range(1, max_attempts + 1):
        resps, stderr_txt = hc_rpc_session(
            hc_exe,
            [
                {"jsonrpc": "2.0", "id": 1, "method": "hello", "params": {"generation": 1}},
                {"jsonrpc": "2.0", "id": 2, "method": "doc.get", "params": {"name": "herdr-app"}},
            ],
        )
        get_resp = resps.get(2)
        if not get_resp or "error" in get_resp or "result" not in get_resp:
            sys.exit(f"FATAL: Herdr doc.get(herdr-app) failed via {hc_exe}: {get_resp or stderr_txt}")
        result = get_resp["result"]
        version = int(result.get("version", 0))
        value = result.get("value")
        if not isinstance(value, dict) or not isinstance(value.get("spaces"), list):
            sys.exit("FATAL: unexpected Herdr doc.get(herdr-app) payload")

        spaces_list = value["spaces"]
        bound_count, missing_spaces, repairable_spaces = evaluate_spaces(spaces_list)
        if not missing_spaces and not repairable_spaces:
            print(f"spaces_created=0 spaces_repaired=0 method=hc_doc_set version={version} bound={bound_count}")
            return

        summary = apply_space_changes(spaces_list, missing_spaces, repairable_spaces)
        if not backup_name and reg_path.exists():
            backup_name = backup_registry(reg_path)
        set_resps, set_stderr = hc_rpc_session(
            hc_exe,
            [
                {"jsonrpc": "2.0", "id": 1, "method": "hello", "params": {"generation": 1}},
                {
                    "jsonrpc": "2.0",
                    "id": 2,
                    "method": "doc.set",
                    "params": {"name": "herdr-app", "value": value, "version": version},
                },
            ],
        )
        set_resp = set_resps.get(2)
        if not set_resp:
            sys.exit(f"FATAL: Herdr doc.set(herdr-app) returned no reply via {hc_exe}: {set_stderr}")
        if "error" in set_resp:
            kind = (set_resp["error"].get("data") or {}).get("kind", "")
            if kind == "conflict" and attempt < max_attempts:
                time.sleep(0.05 * attempt)
                continue
            sys.exit(f"FATAL: Herdr doc.set(herdr-app) failed (attempt {attempt}): {set_resp['error']}")
        new_version = int((set_resp.get("result") or {}).get("version", 0))
        if new_version <= version:
            sys.exit(f"FATAL: Herdr doc.set did not advance version ({version} -> {new_version})")
        print(
            f"{summary} method=hc_doc_set version={new_version}"
            + (f" backup={backup_name}" if backup_name else "")
        )
        return
    sys.exit(f"FATAL: Herdr doc.set(herdr-app) exhausted {max_attempts} CAS conflict retries")


if check_registry or ensure_spaces:
    if not reg_file.exists() and not (ensure_spaces and use_hc_rpc):
        sys.exit(f"FATAL: Herdr registry not found at {reg_file}")

    if ensure_spaces:
        core_lock_fd = None if use_hc_rpc else try_acquire_offline_core_lock(reg_file)
        if use_hc_rpc or core_lock_fd is None:
            hc_exe = hc_bin_arg or shutil.which("hc")
            if not hc_exe:
                sys.exit(
                    f"FATAL: herdr-core is live for {reg_file.parent} (or --use-hc-rpc requested) "
                    "and 'hc' binary is unavailable; refusing unsafe direct docs.json overwrite"
                )
            ensure_spaces_via_hc_rpc(hc_exe, reg_file)
        else:
            # Offline / quiesced file path ONLY: hold Herdr's shared core.lock exclusive flock
            # across the ENTIRE read -> modify -> write -> atomic rename -> dir fsync sequence
            # so herdr-core cannot start concurrently between check and rename.
            try:
                st_before = os.stat(reg_file)
                doc = json.loads(reg_file.read_text(encoding="utf-8"))
                spaces_list = doc.get("herdr-app", {}).get("value", {}).get("spaces")
                bound_count, missing_spaces, repairable_spaces = evaluate_spaces(spaces_list)
                if missing_spaces or repairable_spaces:
                    summary = apply_space_changes(spaces_list, missing_spaces, repairable_spaces)
                    backup_name = backup_registry(reg_file)
                    fd, tmp_name = tempfile.mkstemp(prefix=".docs-", dir=str(reg_file.parent))
                    try:
                        with os.fdopen(fd, "w", encoding="utf-8") as fh:
                            json.dump(doc, fh, ensure_ascii=False, indent=2)
                            fh.write("\n")
                            fh.flush()
                            os.fsync(fh.fileno())
                        os.chmod(tmp_name, 0o600)
                        st_now = os.stat(reg_file)
                        if (st_now.st_ino, st_now.st_mtime_ns, st_now.st_size) != (
                            st_before.st_ino,
                            st_before.st_mtime_ns,
                            st_before.st_size,
                        ):
                            sys.exit("FATAL: concurrent modification detected on docs.json before atomic replace")
                        os.replace(tmp_name, reg_file)
                        dir_fd = os.open(str(reg_file.parent), os.O_RDONLY)
                        try:
                            os.fsync(dir_fd)
                        finally:
                            os.close(dir_fd)
                    finally:
                        if os.path.exists(tmp_name):
                            os.unlink(tmp_name)
                    print(f"{summary} method=locked_offline backup={backup_name}")
                else:
                    print(f"spaces_created=0 method=locked_offline bound={bound_count}")
            finally:
                try:
                    fcntl.flock(core_lock_fd, fcntl.LOCK_UN)
                finally:
                    os.close(core_lock_fd)
    elif check_registry:
        doc = json.loads(reg_file.read_text(encoding="utf-8"))
        spaces_list = doc.get("herdr-app", {}).get("value", {}).get("spaces")
        bound_count, missing_spaces, _ = evaluate_spaces(spaces_list)
        missing_names = [f"{p['project']}:{p['name']}({p['space']})" for p, _ in missing_spaces]
        print(
            f"registry_check projects={len(projects)} bound={bound_count} "
            f"pending={len(missing_spaces)}"
            + (f" to_create={','.join(missing_names)}" if missing_names else "")
        )

if mkdirs:
    ports_base = home / ".df3p"
    dirs_to_create = [
        state_root,
        state_root / "spools",
        state_root / "trees",
        state_root / "cli",
        ports_base,
        home / cfg["config_rel"],
    ]
    if tools_dir is not None:
        dirs_to_create.append(tools_dir)
    for d in dirs_to_create:
        d.mkdir(parents=True, exist_ok=True)
        os.chmod(d, 0o700)
    for p in projects:
        pid = p["project"]
        rank = int(p["rank"])
        for sub in ["spools", "trees", "cli"]:
            d = state_root / sub / pid
            d.mkdir(parents=True, exist_ok=True)
            os.chmod(d, 0o700)
        pdir = ports_base / str(rank)
        pdir.mkdir(parents=True, exist_ok=True)
        os.chmod(pdir, 0o700)

def yq(val: str) -> str:
    return json.dumps(val, ensure_ascii=False)

if output_path and not validate_only:
    out = pathlib.Path(output_path)
    if not out.parent.exists():
        out.parent.mkdir(parents=True, exist_ok=True)
        os.chmod(out.parent, 0o700)
    lines = [
        f"slots: {slots}",
        f"memory_per_slot_mib: {slot_mib}",
        f"killfile: {yq(str(state_root / 'STOP'))}",
        "projects:",
    ]
    wall_default = int(cfg.get("default_wall_seconds", 3600))
    idle_default = int(cfg.get("default_idle_seconds", 600))
    chk_default = int(cfg.get("default_check_timeout_seconds", 480))
    for p in projects:
        pid = p["project"]
        repo_abs = str(home / p["repo_rel"])
        p_ext_sandbox = require_bool(p, "external_sandbox", False, f"project {pid}")
        p_agy_fallback = require_bool(p, "agy_fallback", default_agy_fallback, f"project {pid}")
        p_publish = require_bool(p, "publish", False, f"project {pid}")
        p_local_merge = require_bool(p, "local_merge", False, f"project {pid}")
        p_profile = p.get("default_profile", "feature")
        p_stage3_cutover_at = require_int(p, "stage3_cutover_at", stage3_cutover_at, f"project {pid}")
        p_codex_backend = p.get(
            "codex_backend",
            "codex" if (p_profile == "hardened" and not p_ext_sandbox) else cfg.get("default_codex_backend", "auto"),
        )
        proj_lines = [
            f"  - project: {yq(pid)}",
            f"    name: {yq(p['name'])}",
            f"    space: {yq(p['space'])}",
            f"    default_profile: {yq(p_profile)}",
            f"    rank: {int(p['rank'])}",
            f"    slots: {int(p['slots'])}",
            f"    repo: {yq(repo_abs)}",
            f"    root: {yq(str(state_root / 'trees' / pid))}",
            f"    home: {yq(str(state_root / 'cli' / pid))}",
            f"    machine: {yq(machine)}",
            f"    branch: {yq(p['branch'])}",
            f"    spool: {yq(str(state_root / 'spools' / pid))}",
            '    runner: "interactive"',
            f"    terminalroot: {yq(str(home / '.df3p' / str(int(p['rank']))))}",
            f"    terminal_bin: {yq(str(bin_path))}",
            f"    agy_persist_bin: {yq(str(agy_persist_bin))}",
            f"    pi_runner_bin: {yq(str(pi_runner_bin))}",
            f"    pi_codex_bin: {yq(str(pi_codex_bin))}",
            f"    agy_mode: {yq(p.get('agy_mode', cfg.get('default_agy_mode', 'interactive_persist')))}",
            f"    agy_fallback: {'true' if p_agy_fallback else 'false'}",
            f"    codex_backend: {yq(p_codex_backend)}",
            "    trustcodex: true",
            f"    external_sandbox: {'true' if p_ext_sandbox else 'false'}",
            f"    wallseconds: {int(p.get('wall_seconds', wall_default))}",
            f"    idleseconds: {int(p.get('idle_seconds', idle_default))}",
            f"    scope_mode: {yq(p.get('scope_mode', 'warn'))}",
            f"    l1_cmd: {yq(p['l1_cmd'])}",
            f"    check_timeout_seconds: {int(p.get('check_timeout_seconds', chk_default))}",
            f"    stage3_cutover_at: {p_stage3_cutover_at}",
        ]
        if tools_dir is not None:
            proj_lines.append(f"    tools: {yq(str(tools_dir))}")
        if sandbox_image:
            proj_lines.append(f"    image: {yq(sandbox_image)}")
        proj_lines.append("    seats:")
        lines.extend(proj_lines)
        for s in active_seats:
            lines.append(
                f"      - {{provider: {yq(s['provider'])}, family: {yq(s['family'])}, model: {yq(s['model'])}}}"
            )
        lines.append("    role_providers:")
        for role in SEAT_ROLE_ORDER:
            if role in effective_role_providers:
                items = ", ".join(yq(x) for x in effective_role_providers[role])
                lines.append(f"      {role}: [{items}]")
        if seat_billing_modes:
            lines.append("    billing_modes:")
            for s in active_seats:
                sid = f"{s['provider']}/{s['model']}"
                if sid in seat_billing_modes:
                    lines.append(f"      {yq(sid)}: {yq(seat_billing_modes[sid])}")
        lines.extend([
            "    defaults: false",
            f"    publish: {'true' if p_publish else 'false'}",
            f"    publish_locked: {'true' if p['publish_locked'] else 'false'}",
            f"    local_merge: {'true' if p_local_merge else 'false'}",
            "    capmicro: 0",
        ])
        for key, value in publications.get(pid, {}).items():
            lines.append(f"    {key}: {json.dumps(value)}")

    fd, tmp_name = tempfile.mkstemp(prefix=".fleet-", dir=str(out.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write("\n".join(lines) + "\n")
            fh.flush()
            os.fsync(fh.fileno())
        os.chmod(tmp_name, 0o600)
        os.replace(tmp_name, out)
    finally:
        if os.path.exists(tmp_name):
            os.unlink(tmp_name)
    print(
        f"generated_fleet={out} projects={len(projects)} slots={slots}"
        + (f" image={sandbox_image[:19]}..." if sandbox_image else "")
        + (f" tools={tools_dir}" if tools_dir is not None else "")
    )
elif validate_only:
    print(f"fleet_valid projects={len(projects)} slots={slots} families={len(seat_families)}")
PY
