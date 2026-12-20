#!/usr/bin/env bash
set -euo pipefail

# Idempotently seed isolated df3 CLI project homes with host OAuth/auth links,
# Antigravity first-run config, verified Codex post-compaction restore hooks,
# Pi compaction-guard extension, verified agent-catalog router symlinks,
# bounded models.json, trusted pi-persistent package specs, and window-safe
# Pi compaction reserveTokens.
# Walks EVERY component from `/` -> $HOME -> cli_root with O_NOFOLLOW|O_DIRECTORY,
# runs inline Python strictly in isolated mode (`python3 -I`), fails closed if
# canonical hook/extension sources are missing, and verifies + atomically refreshes
# stale hook scripts, extensions, router links, models.json, or settings.json.

HOME_DIR="${HOME:?HOME must be set}"
# Resolve the repository root only for defaults; pass overrides through unchanged.
REPO_ROOT="$(CDPATH= cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../../.." && pwd)"
CODEX_HOOK_SRC="${DF3_CODEX_HOOK_SRC:-${REPO_ROOT}/ops/codex/hooks/post_compact_skill_restore.py}"
CODEX_HOOKS_TPL="${DF3_CODEX_HOOKS_TEMPLATE:-${REPO_ROOT}/ops/codex/hooks/hooks.json}"
PI_COMPACTION_GUARD_SRC="${DF3_PI_COMPACTION_GUARD_SRC:-${REPO_ROOT}/ops/pi/extensions/compaction-guard.ts}"
PI_BUILTIN_MODELS_JSON="${DF3_PI_BUILTIN_MODELS_JSON:-}"
FLEET_JSON="${1:-$HOME_DIR/projects/darkfactory/v3/ops/cutover/fleet-prod.json}"
CLI_ROOT="${2:-$HOME_DIR/.local/state/df3-live/cli}"

umask 077
python3 -I - "$HOME_DIR" "$FLEET_JSON" "$CLI_ROOT" "$CODEX_HOOK_SRC" "$CODEX_HOOKS_TPL" "$PI_COMPACTION_GUARD_SRC" "$PI_BUILTIN_MODELS_JSON" <<'PY'
import errno
import grp
import hashlib
import json
import os
import pathlib
import pwd
import re
import secrets
import shlex
import stat
import subprocess
import sys

home_raw = pathlib.Path(sys.argv[1])
fleet_json = pathlib.Path(sys.argv[2])
cli_root = pathlib.Path(sys.argv[3])
codex_hook_src = pathlib.Path(sys.argv[4])
codex_hooks_tpl = pathlib.Path(sys.argv[5])
pi_compaction_guard_src = pathlib.Path(sys.argv[6])
pi_builtin_models_json = sys.argv[7]
uid = os.geteuid()
DIR_FLAGS = os.O_RDONLY | os.O_DIRECTORY | getattr(os, "O_NOFOLLOW", 0)
FILE_FLAGS = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
SAFE_NAME_RE = re.compile(r"\A[A-Za-z0-9._-]{1,64}\Z")
RELEASE_SHA_RE = re.compile(r"\A[0-9a-f]{40}\Z")
MAX_JSON_BYTES = 65536
MAX_PI_SETTINGS_BYTES = 256 * 1024  # Shared by provisioning reads/writes; matches ops/bin/pi-codex.
MAX_BUILTIN_MODELS_BYTES = 1024 * 1024
MIN_CONTEXT_WINDOW = 8192
PI_DEFAULT_CUSTOM_WINDOW = 128000
PI_DEFAULT_RESERVE_TOKENS = 16384
AGENT_CATALOG_ROUTERS = (
    "catalog-router",
    "design-router",
    "sdlc-router",
)
TRUSTED_PI_PERSISTENT_REMOTE_SPECS = frozenset(
    {
        "npm:pi-persistent",
        "git:github.com/amidrent/pi-persistent",
    }
)
FORBIDDEN_PACKAGE_OBJECT_KEYS = frozenset(
    {
        "extensions",
        "hooks",
        "mcpservers",
        "command",
        "shell",
        "preload",
    }
)
REQUIRED_HOOK_EVENTS = (
    ("SessionStart", "^(startup|resume|compact|clear|fork)$"),
    ("PostToolUse", "^Bash$"),
)
PI_SETTINGS_ALLOWLIST = (
    "defaultProvider",
    "defaultModel",
    "defaultThinkingLevel",
    "theme",
    "compaction",
    "hideThinkingBlock",
    "quietStartup",
    "enabledModels",
    "modelThinkingLevels",
)


def _reject_const(c: str) -> None:
    raise ValueError(f"non-standard JSON constant {c!r}")


def is_strict_int(val: object) -> bool:
    """Strictly match integer value; reject JSON booleans (since bool is a subclass of int in Python)."""
    return isinstance(val, int) and not isinstance(val, bool)


def is_exact_int(val: object, expected: int) -> bool:
    """Strictly match integer value; reject JSON booleans (since bool is a subclass of int in Python)."""
    return is_strict_int(val) and val == expected


def safe_fallback(win: int) -> int:
    """Return a reserveTokens value guaranteed > 0 and strictly < win // 2 for all win >= 8192."""
    return min(32768, max(1024, win // 4))


def is_safe_reserve(rt: object, eff_win: int) -> bool:
    return is_strict_int(rt) and 0 < rt < (eff_win // 2)


def assert_single_component(name: str) -> None:
    if not SAFE_NAME_RE.fullmatch(name) or name in (".", ".."):
        raise SystemExit(f"FATAL: unsafe path component {name!r}")


def is_untrusted_source_mode(fd: int, st: os.stat_result) -> bool:
    if st.st_uid != uid or (st.st_mode & 0o002) != 0:
        return True
    try:
        if "system.posix_acl_access" in os.listxattr(fd):
            return True
    except OSError as exc:
        if exc.errno not in (errno.ENOTSUP, errno.EOPNOTSUPP, errno.ENOSYS):
            return True
    if (st.st_mode & 0o020) == 0:
        return False
    if st.st_gid != os.getegid():
        return True
    try:
        pw = pwd.getpwuid(uid)
        gr = grp.getgrgid(st.st_gid)
        other_primary = any(p.pw_uid != uid and p.pw_gid == st.st_gid for p in pwd.getpwall())
    except (KeyError, OSError):
        return True
    return not (not other_primary and pw.pw_gid == st.st_gid and gr.gr_name == pw.pw_name and set(gr.gr_mem).issubset({pw.pw_name}))


def read_regular_nofollow_chain(path: pathlib.Path, max_bytes: int = 256 * 1024) -> bytes:
    # Reject parent detours before traversal: collapsing them could hide a missing or symlinked component.
    if not path.is_absolute() or ".." in path.parts or len(path.parts) < 2:
        raise SystemExit(f"FATAL: invalid source path {path}")
    parent_fd = os.open("/", DIR_FLAGS)
    try:
        for comp in path.parts[1:-1]:
            nxt = os.open(comp, DIR_FLAGS, dir_fd=parent_fd)
            os.close(parent_fd)
            parent_fd = nxt
        fd = os.open(path.parts[-1], FILE_FLAGS, dir_fd=parent_fd)
    except OSError as exc:
        raise SystemExit(f"FATAL: required source file unavailable {path}: {exc}")
    finally:
        os.close(parent_fd)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or st.st_size > max_bytes:
            raise SystemExit(f"FATAL: source file {path} is not a bounded regular file")
        if is_untrusted_source_mode(fd, st):
            raise SystemExit(f"FATAL: untrusted source file {path}")
        chunks = []
        total = 0
        while True:
            chunk = os.read(fd, 16384)
            if not chunk:
                break
            total += len(chunk)
            if total > max_bytes:
                raise SystemExit(f"FATAL: source file {path} exceeds limit")
            chunks.append(chunk)
        return b"".join(chunks)
    finally:
        os.close(fd)


def open_dir_nofollow_chain(target: pathlib.Path) -> int:
    if not target.is_absolute() or ".." in target.parts or len(target.parts) < 2:
        raise SystemExit(f"FATAL: invalid directory path {target}")
    cur_fd = os.open("/", DIR_FLAGS)
    try:
        for comp in target.parts[1:]:
            try:
                nxt_fd = os.open(comp, DIR_FLAGS, dir_fd=cur_fd)
            except OSError as exc:
                raise SystemExit(f"FATAL: refusing symlink or invalid directory component {comp!r} in {target}: {exc}")
            os.close(cur_fd)
            cur_fd = nxt_fd
        return cur_fd
    except BaseException:
        os.close(cur_fd)
        raise


def open_sub_dir(parent_fd: int, name: str, create: bool = True, enforce_mode: int | None = 0o700) -> int:
    assert_single_component(name)
    if create:
        try:
            os.mkdir(name, 0o700, dir_fd=parent_fd)
        except FileExistsError:
            pass
    try:
        fd = os.open(name, DIR_FLAGS, dir_fd=parent_fd)
    except OSError as exc:
        raise SystemExit(f"FATAL: untrusted or symlinked directory component {name!r}: {exc}")
    try:
        st = os.fstat(fd)
        if not stat.S_ISDIR(st.st_mode) or st.st_uid != uid or (st.st_mode & 0o022) != 0:
            raise SystemExit(f"FATAL: untrusted or writable directory component {name!r}")
        if enforce_mode is not None:
            os.fchmod(fd, enforce_mode)
        return fd
    except BaseException:
        os.close(fd)
        raise


def open_cli_root_from_home(base: pathlib.Path, target: pathlib.Path) -> tuple[int, int]:
    if not base.is_absolute() or ".." in base.parts:
        raise SystemExit(f"FATAL: invalid HOME {base}")
    if not target.is_absolute() or ".." in target.parts:
        raise SystemExit(f"FATAL: invalid cli_root {target}")
    try:
        rel = target.relative_to(base)
    except ValueError:
        raise SystemExit(f"FATAL: cli_root {target} must lie strictly inside {base}")
    if not rel.parts:
        raise SystemExit("FATAL: cli_root must be a subdirectory under HOME")
    # Walk EVERY parent component from `/` down to HOME with O_NOFOLLOW|O_DIRECTORY.
    home_fd = open_dir_nofollow_chain(base)
    try:
        st = os.fstat(home_fd)
        if st.st_uid != uid or (st.st_mode & 0o022) != 0:
            raise SystemExit(f"FATAL: untrusted home directory {base}")
        cur_fd = os.dup(home_fd)
        try:
            for idx, part in enumerate(rel.parts):
                is_last = idx == len(rel.parts) - 1
                nxt_fd = open_sub_dir(cur_fd, part, create=True, enforce_mode=0o700 if is_last else None)
                os.close(cur_fd)
                cur_fd = nxt_fd
            return home_fd, cur_fd
        except BaseException:
            os.close(cur_fd)
            raise
    except BaseException:
        os.close(home_fd)
        raise


def safe_symlink(parent_fd: int, name: str, target: pathlib.Path, allow_regular_refresh: bool = False) -> bool:
    assert_single_component(name)
    if not target.exists():
        try:
            st = os.lstat(name, dir_fd=parent_fd)
        except FileNotFoundError:
            return False
        if allow_regular_refresh and stat.S_ISREG(st.st_mode) and st.st_uid == uid and (st.st_mode & 0o077) == 0:
            return True
        if not stat.S_ISLNK(st.st_mode) or os.readlink(name, dir_fd=parent_fd) != str(target):
            raise SystemExit(f"FATAL: unexpected entry {name!r} while host credential is absent")
        return False
    try:
        os.symlink(str(target), name, dir_fd=parent_fd)
    except FileExistsError:
        st = os.lstat(name, dir_fd=parent_fd)
        if not stat.S_ISLNK(st.st_mode):
            if allow_regular_refresh and stat.S_ISREG(st.st_mode) and st.st_uid == uid and (st.st_mode & 0o077) == 0:
                return True
            raise SystemExit(f"FATAL: refusing to replace non-symlink entry {name!r}")
        if os.readlink(name, dir_fd=parent_fd) != str(target):
            raise SystemExit(f"FATAL: symlink {name!r} points to unexpected target")
    return True


def read_existing_regular(parent_fd: int, name: str, max_bytes: int = 256 * 1024) -> tuple[bytes, os.stat_result]:
    rfd = os.open(name, FILE_FLAGS, dir_fd=parent_fd)
    try:
        st = os.fstat(rfd)
        if not stat.S_ISREG(st.st_mode) or st.st_uid != uid or (st.st_mode & 0o022) != 0:
            raise SystemExit(f"FATAL: untrusted existing file {name!r}")
        if st.st_size > max_bytes:
            raise SystemExit(f"FATAL: existing {name!r} exceeds limit")
        chunks = []
        total = 0
        while True:
            chunk = os.read(rfd, 16384)
            if not chunk:
                break
            total += len(chunk)
            if total > max_bytes:
                raise SystemExit(f"FATAL: existing {name!r} exceeds limit")
            chunks.append(chunk)
        return b"".join(chunks), st
    finally:
        os.close(rfd)


def verify_existing_file(parent_fd: int, name: str) -> None:
    try:
        data, _ = read_existing_regular(parent_fd, name, max_bytes=MAX_JSON_BYTES if name == "config.json" else 256 * 1024)
    except FileNotFoundError:
        raise
    except OSError as exc:
        raise SystemExit(f"FATAL: untrusted existing config file {name!r}: {exc}")
    if name == "config.json":
        try:
            parsed = json.loads(data.decode("utf-8"), parse_constant=_reject_const)
        except (UnicodeDecodeError, json.JSONDecodeError, ValueError):
            raise SystemExit(f"FATAL: invalid JSON in existing {name!r}")
        if not isinstance(parsed, dict) or parsed.get("hasSeenWelcome") is not True:
            raise SystemExit(f"FATAL: existing {name!r} missing required hasSeenWelcome=true")


def atomic_replace_dirfd(parent_fd: int, name: str, content: bytes, mode: int) -> None:
    assert_single_component(name)
    tmp_name = f".tmp-{secrets.token_hex(8)}"
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(tmp_name, flags, mode, dir_fd=parent_fd)
    try:
        try:
            view = memoryview(content)
            written = 0
            while written < len(view):
                n = os.write(fd, view[written:])
                if n <= 0:
                    raise OSError("short write")
                written += n
            os.fchmod(fd, mode)
            os.fsync(fd)
        finally:
            os.close(fd)
        os.replace(tmp_name, name, src_dir_fd=parent_fd, dst_dir_fd=parent_fd)
        os.fsync(parent_fd)
    except BaseException:
        try:
            os.unlink(tmp_name, dir_fd=parent_fd)
        except FileNotFoundError:
            pass
        raise


def write_if_missing(parent_fd: int, name: str, content: bytes, mode: int = 0o600) -> None:
    assert_single_component(name)
    try:
        verify_existing_file(parent_fd, name)
        return
    except FileNotFoundError:
        pass
    tmp_name = f".tmp-{secrets.token_hex(8)}"
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(tmp_name, flags, mode, dir_fd=parent_fd)
    try:
        try:
            view = memoryview(content)
            written = 0
            while written < len(view):
                n = os.write(fd, view[written:])
                if n <= 0:
                    raise OSError("short write")
                written += n
            os.fchmod(fd, mode)
            os.fsync(fd)
        finally:
            os.close(fd)
        try:
            os.link(tmp_name, name, src_dir_fd=parent_fd, dst_dir_fd=parent_fd)
        except FileExistsError:
            verify_existing_file(parent_fd, name)
    finally:
        try:
            os.unlink(tmp_name, dir_fd=parent_fd)
        except FileNotFoundError:
            pass
        os.fsync(parent_fd)


def sync_regular_file(parent_fd: int, name: str, desired: bytes, mode: int, max_bytes: int = 256 * 1024) -> None:
    """Verify existing regular file SHA-256 + mode and atomically refresh if stale or missing."""
    assert_single_component(name)
    want_sha = hashlib.sha256(desired).hexdigest()
    try:
        existing, st = read_existing_regular(parent_fd, name, max_bytes=max_bytes)
    except FileNotFoundError:
        atomic_replace_dirfd(parent_fd, name, desired, mode)
        return
    except OSError as exc:
        raise SystemExit(f"FATAL: refusing symlink or untrusted entry {name!r}: {exc}")
    if hashlib.sha256(existing).hexdigest() == want_sha and (st.st_mode & 0o777) == mode:
        return
    atomic_replace_dirfd(parent_fd, name, desired, mode)


def git_identity_value(key: str, config: bytes | None = None) -> str:
    # Read the host global config or the exact bytes checked by read_existing_regular.
    env = {k: os.environ[k] for k in ("HOME", "XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL") if k in os.environ}
    env.update(GIT_CONFIG_NOSYSTEM="1", GIT_TERMINAL_PROMPT="0", GIT_ASKPASS="")
    scope = ["--global", "--includes"] if config is None else ["--file", "-", "--no-includes"]
    try:
        result = subprocess.run(
            ["/usr/bin/git", "--no-pager", "config", *scope, "--get", key],
            cwd="/", env=env, input=config, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=2, check=True,
        )
        value = result.stdout.removesuffix(b"\n").decode("utf-8")
    except (OSError, subprocess.SubprocessError, UnicodeDecodeError):
        return ""
    if not value.strip() or re.search(r"[\x00-\x1f\x7f-\x9f]", value):
        return ""
    return value


def host_gitconfig() -> bytes:
    # With control characters rejected, Git and JSON quote backslashes and double quotes identically.
    name = json.dumps(git_identity_value("user.name") or "Factory", ensure_ascii=False)
    email = json.dumps(git_identity_value("user.email") or "factory@localhost", ensure_ascii=False)
    return f"[user]\n\tname = {name}\n\temail = {email}\n".encode("utf-8")


def is_placeholder_gitconfig(config: bytes) -> bool:
    env = {"PATH": "/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM": "1", "GIT_TERMINAL_PROMPT": "0", "GIT_ASKPASS": ""}
    try:
        result = subprocess.run(
            ["/usr/bin/git", "--no-pager", "config", "--file", "-", "--no-includes", "--list", "--null"],
            cwd="/", env=env, input=config, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=2, check=True,
        )
    except (OSError, subprocess.SubprocessError):
        return False
    pairs: list[tuple[str, str]] = []
    for record in result.stdout.split(b"\x00"):
        if not record:
            continue
        if b"\n" not in record:
            return False
        key_b, val_b = record.split(b"\n", 1)
        try:
            pairs.append((key_b.decode("utf-8"), val_b.decode("utf-8")))
        except UnicodeDecodeError:
            return False
    return sorted(pairs) == [("user.email", "factory@localhost"), ("user.name", "Factory")]


def sync_gitconfig(h_fd: int, desired: bytes) -> None:
    try:
        existing, _ = read_existing_regular(h_fd, ".gitconfig")
    except FileNotFoundError:
        write_if_missing(h_fd, ".gitconfig", desired)
        return
    except OSError as exc:
        raise SystemExit(f"FATAL: refusing symlink or untrusted .gitconfig: {exc}")
    if existing != desired and is_placeholder_gitconfig(existing):
        atomic_replace_dirfd(h_fd, ".gitconfig", desired, 0o600)


def sync_codex_hooks_json(cx_fd: int, hook_script_abs: pathlib.Path) -> None:
    """Verify existing hooks.json integrity & additionalContextLimit==0; atomically refresh when stale."""
    cmd = f"python3 -I {shlex.quote(str(hook_script_abs))}"
    doc: dict = {}
    existed = False
    try:
        raw, st = read_existing_regular(cx_fd, "hooks.json", max_bytes=MAX_JSON_BYTES)
        existed = True
    except FileNotFoundError:
        raw = b""
        st = None
    except OSError as exc:
        raise SystemExit(f"FATAL: refusing symlink or untrusted hooks.json: {exc}")

    if existed:
        try:
            doc = json.loads(raw.decode("utf-8"), parse_constant=_reject_const)
        except (UnicodeDecodeError, json.JSONDecodeError, ValueError) as exc:
            raise SystemExit(f"FATAL: invalid JSON in existing hooks.json: {exc}")
        if not isinstance(doc, dict):
            raise SystemExit("FATAL: existing hooks.json must be a JSON object")
    else:
        doc = {
            "description": "Darkfactory Codex post-compaction skill and instruction restore hooks (additionalContextLimit=0).",
        }

    hooks = doc.setdefault("hooks", {})
    if not isinstance(hooks, dict):
        raise SystemExit("FATAL: existing hooks.json missing required hooks object")

    changed = not existed or (st is not None and (st.st_mode & 0o777) != 0o600)

    # Strip stale legacy post_compact_skill_restore.py entries from obsolete PostCompact
    # while preserving any unrelated custom hooks.
    if "PostCompact" in hooks and isinstance(hooks["PostCompact"], list):
        kept_entries = []
        pc_changed = False
        for entry in hooks["PostCompact"]:
            if not isinstance(entry, dict) or not isinstance(entry.get("hooks"), list):
                kept_entries.append(entry)
                continue
            orig_sub = entry["hooks"]
            kept_sub = [
                h
                for h in orig_sub
                if not (isinstance(h, dict) and "post_compact_skill_restore.py" in str(h.get("command", "")))
            ]
            if len(kept_sub) != len(orig_sub):
                pc_changed = True
                if kept_sub:
                    updated_entry = dict(entry)
                    updated_entry["hooks"] = kept_sub
                    kept_entries.append(updated_entry)
            else:
                kept_entries.append(entry)
        if pc_changed:
            changed = True
            if kept_entries:
                hooks["PostCompact"] = kept_entries
            else:
                del hooks["PostCompact"]

    for event_name, matcher in REQUIRED_HOOK_EVENTS:
        entries = hooks.get(event_name)
        if entries is None:
            entries = []
            hooks[event_name] = entries
            changed = True
        if not isinstance(entries, list):
            raise SystemExit(f"FATAL: hooks[{event_name!r}] is not a list")
        found = False
        for entry in entries:
            if not isinstance(entry, dict):
                continue
            sub = entry.get("hooks")
            if not isinstance(sub, list):
                continue
            for h in sub:
                if isinstance(h, dict) and "post_compact_skill_restore.py" in str(h.get("command", "")):
                    found = True
                    if (
                        h.get("type") != "command"
                        or h.get("command") != cmd
                        or not is_exact_int(h.get("timeout"), 15)
                        or not is_exact_int(h.get("additionalContextLimit"), 0)
                        or entry.get("matcher") != matcher
                    ):
                        entry["matcher"] = matcher
                        h["type"] = "command"
                        h["command"] = cmd
                        h["timeout"] = 15
                        h["additionalContextLimit"] = 0
                        changed = True
        if not found:
            entries.append(
                {
                    "matcher": matcher,
                    "hooks": [
                        {
                            "type": "command",
                            "command": cmd,
                            "timeout": 15,
                            "additionalContextLimit": 0,
                        }
                    ],
                }
            )
            changed = True

    if changed:
        rendered = (json.dumps(doc, indent=2, ensure_ascii=False) + "\n").encode("utf-8")
        atomic_replace_dirfd(cx_fd, "hooks.json", rendered, 0o600)


def try_open_rel_dir_nofollow(base_fd: int, parts: tuple[str, ...]) -> int | None:
    """Open relative directory chain under base_fd with O_NOFOLLOW|O_DIRECTORY and uid/perm checks."""
    cur_fd = os.dup(base_fd)
    try:
        for comp in parts:
            if not comp or comp in (".", "..") or "/" in comp:
                return None
            try:
                nxt_fd = os.open(comp, DIR_FLAGS, dir_fd=cur_fd)
            except OSError:
                return None
            os.close(cur_fd)
            cur_fd = nxt_fd
            st = os.fstat(cur_fd)
            if not stat.S_ISDIR(st.st_mode) or is_untrusted_source_mode(cur_fd, st):
                return None
        res = cur_fd
        cur_fd = -1
        return res
    finally:
        if cur_fd >= 0:
            os.close(cur_fd)


def match_canonical_home_relpath(
    target: str,
    home_dir: pathlib.Path,
    rel_depth: int,
) -> tuple[str, ...] | None:
    """Parse target without lexical `..` collapse; allow canonical absolute or leading-`..` home-relative paths."""
    if not target or "\x00" in target or target.startswith("//"):
        return None
    parts = tuple(p for p in target.split("/") if p and p != ".")
    if target.startswith("/"):
        if ".." in parts:
            return None
        home_parts = home_dir.parts[1:]
        if len(parts) <= len(home_parts) or parts[: len(home_parts)] != home_parts:
            return None
        return parts[len(home_parts) :]
    if len(parts) <= rel_depth or any(p != ".." for p in parts[:rel_depth]):
        return None
    tail = parts[rel_depth:]
    if ".." in tail:
        return None
    return tail


def resolve_verified_host_router(home_fd: int, home_dir: pathlib.Path, router: str) -> str | None:
    """Verify host ~/.agents/skills/<router> resolves cleanly into a 40-hex agent-catalog release active dir."""
    host_skills_fd = try_open_rel_dir_nofollow(home_fd, (".agents", "skills"))
    if host_skills_fd is None:
        return None
    try:
        try:
            st = os.lstat(router, dir_fd=host_skills_fd)
        except OSError:
            return None
        if not stat.S_ISLNK(st.st_mode):
            return None
        try:
            link_target = os.readlink(router, dir_fd=host_skills_fd)
        except OSError:
            return None
    finally:
        os.close(host_skills_fd)

    rel_parts = match_canonical_home_relpath(link_target, home_dir, rel_depth=2)
    if rel_parts is None or len(rel_parts) != 7:
        return None
    if rel_parts[:4] != (".local", "share", "agent-catalog", "releases"):
        return None
    sha, lane, name = rel_parts[4], rel_parts[5], rel_parts[6]
    if not RELEASE_SHA_RE.fullmatch(sha) or lane != "active" or name != router:
        return None

    target_dir_fd = try_open_rel_dir_nofollow(home_fd, rel_parts)
    if target_dir_fd is None:
        return None
    try:
        try:
            sfd = os.open("SKILL.md", FILE_FLAGS, dir_fd=target_dir_fd)
        except OSError:
            return None
        try:
            sst = os.fstat(sfd)
            if not stat.S_ISREG(sst.st_mode) or is_untrusted_source_mode(sfd, sst):
                return None
        finally:
            os.close(sfd)
    finally:
        os.close(target_dir_fd)

    return str(home_dir.joinpath(*rel_parts))


def atomic_replace_symlink(parent_fd: int, name: str, target: str) -> None:
    assert_single_component(name)
    tmp_name = f".tmp-{secrets.token_hex(8)}"
    os.symlink(target, tmp_name, dir_fd=parent_fd)
    try:
        os.replace(tmp_name, name, src_dir_fd=parent_fd, dst_dir_fd=parent_fd)
        os.fsync(parent_fd)
    except BaseException:
        try:
            os.unlink(tmp_name, dir_fd=parent_fd)
        except FileNotFoundError:
            pass
        raise


def sync_agent_catalog_routers(skills_fd: int, home_fd: int, home_dir: pathlib.Path) -> None:
    """Provision verified agent-catalog router symlinks and unlink any stale/unverified worker router symlinks."""
    for router in AGENT_CATALOG_ROUTERS:
        verified = resolve_verified_host_router(home_fd, home_dir, router)
        if verified is None:
            try:
                st = os.lstat(router, dir_fd=skills_fd)
            except FileNotFoundError:
                continue
            if stat.S_ISLNK(st.st_mode):
                os.unlink(router, dir_fd=skills_fd)
                os.fsync(skills_fd)
            continue

        try:
            st = os.lstat(router, dir_fd=skills_fd)
        except FileNotFoundError:
            atomic_replace_symlink(skills_fd, router, verified)
            continue
        if not stat.S_ISLNK(st.st_mode):
            raise SystemExit(f"FATAL: refusing to replace non-symlink router entry {router!r}")
        if os.readlink(router, dir_fd=skills_fd) != verified:
            atomic_replace_symlink(skills_fd, router, verified)


def load_builtin_model_windows(path_str: str) -> dict[str, int]:
    """Load optional bounded DF3_PI_BUILTIN_MODELS_JSON ({'<provider>/<id>': <int >= 8192>})."""
    if not path_str:
        return {}
    raw = read_regular_nofollow_chain(pathlib.Path(path_str), max_bytes=MAX_BUILTIN_MODELS_BYTES)
    try:
        doc = json.loads(raw.decode("utf-8"), parse_constant=_reject_const)
    except (UnicodeDecodeError, json.JSONDecodeError, ValueError) as exc:
        raise SystemExit(f"FATAL: invalid JSON in DF3_PI_BUILTIN_MODELS_JSON {path_str}: {exc}")
    if not isinstance(doc, dict):
        raise SystemExit(f"FATAL: DF3_PI_BUILTIN_MODELS_JSON {path_str} must be a JSON object")
    out: dict[str, int] = {}
    for k, v in doc.items():
        if not isinstance(k, str) or not k or "/" not in k:
            raise SystemExit(f"FATAL: invalid model key {k!r} in DF3_PI_BUILTIN_MODELS_JSON {path_str}")
        if not is_strict_int(v) or v < MIN_CONTEXT_WINDOW:
            raise SystemExit(
                f"FATAL: invalid contextWindow {v!r} for {k!r} in DF3_PI_BUILTIN_MODELS_JSON {path_str} (must be int >= {MIN_CONTEXT_WINDOW})"
            )
        out[k] = v
    return out


def parse_pi_models_json(raw: bytes, builtin_windows: dict[str, int], label: str) -> dict[str, int]:
    """Validate Pi models.json and compute effective per-model contextWindow matching Pi 1.10.0 rules."""
    try:
        doc = json.loads(raw.decode("utf-8"), parse_constant=_reject_const)
    except (UnicodeDecodeError, json.JSONDecodeError, ValueError) as exc:
        raise SystemExit(f"FATAL: invalid JSON in {label}: {exc}")
    if not isinstance(doc, dict):
        raise SystemExit(f"FATAL: {label} must be a JSON object")

    providers = doc.get("providers")
    if providers is None:
        return {}
    if not isinstance(providers, dict):
        raise SystemExit(f"FATAL: {label} providers must be a JSON object")

    windows: dict[str, int] = {}
    for provider_name, provider_cfg in providers.items():
        if not isinstance(provider_name, str) or not provider_name:
            raise SystemExit(f"FATAL: {label} contains invalid provider name {provider_name!r}")
        if not isinstance(provider_cfg, dict):
            raise SystemExit(f"FATAL: {label} providers[{provider_name!r}] must be a JSON object")

        models_list = provider_cfg.get("models")
        if models_list is not None:
            if not isinstance(models_list, list):
                raise SystemExit(f"FATAL: {label} providers[{provider_name!r}].models must be a list")
            for idx, entry in enumerate(models_list):
                if not isinstance(entry, dict):
                    raise SystemExit(f"FATAL: {label} providers[{provider_name!r}].models[{idx}] must be an object")
                mid = entry.get("id")
                if not isinstance(mid, str) or not mid:
                    raise SystemExit(f"FATAL: {label} providers[{provider_name!r}].models[{idx}] missing string id")
                full_key = f"{provider_name}/{mid}"
                if "contextWindow" in entry:
                    cw = entry["contextWindow"]
                    if not is_strict_int(cw) or cw < MIN_CONTEXT_WINDOW:
                        raise SystemExit(
                            f"FATAL: {label} model {full_key!r} has invalid contextWindow {cw!r} (must be int >= {MIN_CONTEXT_WINDOW})"
                        )
                    windows[full_key] = cw
                else:
                    windows[full_key] = PI_DEFAULT_CUSTOM_WINDOW

        overrides = provider_cfg.get("modelOverrides")
        if overrides is not None:
            if not isinstance(overrides, dict):
                raise SystemExit(f"FATAL: {label} providers[{provider_name!r}].modelOverrides must be an object")
            for mid, ov in overrides.items():
                if not isinstance(mid, str) or not mid:
                    raise SystemExit(f"FATAL: {label} providers[{provider_name!r}].modelOverrides has invalid model id {mid!r}")
                if not isinstance(ov, dict):
                    raise SystemExit(
                        f"FATAL: {label} providers[{provider_name!r}].modelOverrides[{mid!r}] must be an object"
                    )
                full_key = f"{provider_name}/{mid}"
                if "contextWindow" in ov:
                    cw = ov["contextWindow"]
                    if not is_strict_int(cw) or cw < MIN_CONTEXT_WINDOW:
                        raise SystemExit(
                            f"FATAL: {label} modelOverride {full_key!r} has invalid contextWindow {cw!r} (must be int >= {MIN_CONTEXT_WINDOW})"
                        )
                    windows[full_key] = cw
                elif full_key in windows:
                    # Inherit exact window from models[] in the same models.json.
                    pass
                elif full_key in builtin_windows:
                    windows[full_key] = builtin_windows[full_key]
                else:
                    raise SystemExit(
                        f"FATAL: {label} modelOverride {full_key!r} omits contextWindow and is absent from models[] and DF3_PI_BUILTIN_MODELS_JSON"
                    )
    return windows


def sync_pi_models_json(
    pa_fd: int,
    host_models: pathlib.Path,
    builtin_windows: dict[str, int],
) -> dict[str, int]:
    """Copy and validate bounded host models.json, or validate retained worker models.json when host is absent."""
    if os.path.lexists(host_models):
        raw = read_regular_nofollow_chain(host_models, max_bytes=MAX_JSON_BYTES)
        windows = parse_pi_models_json(raw, builtin_windows, f"host pi models.json {host_models}")
        sync_regular_file(pa_fd, "models.json", raw, mode=0o600, max_bytes=MAX_JSON_BYTES)
        return windows

    try:
        existing, _ = read_existing_regular(pa_fd, "models.json", max_bytes=MAX_JSON_BYTES)
    except FileNotFoundError:
        return {}
    except OSError as exc:
        raise SystemExit(f"FATAL: untrusted retained worker .pi/agent/models.json: {exc}")
    return parse_pi_models_json(existing, builtin_windows, "retained worker .pi/agent/models.json")


def canonicalize_trusted_pi_persistent_spec(
    spec: str,
    home_fd: int,
    home_dir: pathlib.Path,
) -> str | None:
    """Allow only trusted pi-persistent package specs, rewriting local paths to canonical $HOME/projects/pi-persistent."""
    if spec in TRUSTED_PI_PERSISTENT_REMOTE_SPECS:
        return spec
    if not spec or "\x00" in spec:
        return None
    if spec.startswith(("npm:", "git:", "http:", "https:", "ssh:")):
        return None
    if spec.startswith("~/"):
        rest = spec[2:]
        if not rest or rest.startswith("/"):
            return None
        rel_parts = match_canonical_home_relpath(rest, home_dir, rel_depth=0)
    else:
        rel_parts = match_canonical_home_relpath(spec, home_dir, rel_depth=2)
    if rel_parts != ("projects", "pi-persistent"):
        return None
    pkg_fd = try_open_rel_dir_nofollow(home_fd, rel_parts)
    if pkg_fd is None:
        return None
    os.close(pkg_fd)
    return str(home_dir.joinpath(*rel_parts))


def resolve_authoritative_window(
    key: str,
    model_windows: dict[str, int],
    builtin_windows: dict[str, int],
) -> int | None:
    if key in model_windows:
        return model_windows[key]
    base = key[: -len("-persistent")] if key.endswith("-persistent") else None
    if base and base in model_windows:
        return model_windows[base]
    if key in builtin_windows:
        return builtin_windows[key]
    if base and base in builtin_windows:
        return builtin_windows[base]
    return None


def contains_forbidden_key(obj: object, forbidden: frozenset[str]) -> bool:
    if isinstance(obj, dict):
        for k, v in obj.items():
            if k.lower() in forbidden or contains_forbidden_key(v, forbidden):
                return True
    elif isinstance(obj, list):
        for item in obj:
            if contains_forbidden_key(item, forbidden):
                return True
    return False


def sanitize_pi_settings_doc(
    doc: dict,
    home_fd: int,
    home_dir: pathlib.Path,
    model_windows: dict[str, int],
    builtin_windows: dict[str, int],
) -> dict:
    """Sanitize Pi settings.json, preserve trusted pi-persistent specs, and enforce window-safe reserveTokens."""
    sanitized: dict = {k: doc[k] for k in PI_SETTINGS_ALLOWLIST if k in doc}

    # Preserve ONLY trusted pi-persistent package entries, omitting any object containing forbidden keys.
    trusted_packages: list = []
    raw_packages = doc.get("packages")
    if isinstance(raw_packages, list):
        for item in raw_packages:
            if isinstance(item, str):
                norm = canonicalize_trusted_pi_persistent_spec(item, home_fd, home_dir)
                if norm is not None:
                    trusted_packages.append(norm)
            elif isinstance(item, dict):
                if contains_forbidden_key(item, FORBIDDEN_PACKAGE_OBJECT_KEYS):
                    continue
                src = item.get("source")
                if not isinstance(src, str):
                    continue
                norm = canonicalize_trusted_pi_persistent_spec(src, home_fd, home_dir)
                if norm is not None:
                    updated = dict(item)
                    updated["source"] = norm
                    trusted_packages.append(updated)
    if trusted_packages:
        sanitized["packages"] = trusted_packages
        em = sanitized.get("enabledModels")
        if isinstance(em, list) and "openai/gpt-6.3-astra" in em and "openai/gpt-6.3-astra-persistent" not in em:
            sanitized["enabledModels"] = list(em) + ["openai/gpt-6.3-astra-persistent"]

    # Enforce window-safe reserveTokens on top-level compaction and compaction.modelOverrides.
    raw_compaction = sanitized.get("compaction")
    had_compaction = "compaction" in sanitized
    if had_compaction and not isinstance(raw_compaction, dict):
        raise SystemExit("FATAL: pi settings.json compaction must be a JSON object")
    compaction: dict = dict(raw_compaction) if isinstance(raw_compaction, dict) else {}

    if "reserveTokens" in compaction:
        if not is_safe_reserve(compaction["reserveTokens"], PI_DEFAULT_CUSTOM_WINDOW):
            compaction["reserveTokens"] = safe_fallback(PI_DEFAULT_CUSTOM_WINDOW)
        effective_global_reserve = compaction["reserveTokens"]
    else:
        effective_global_reserve = PI_DEFAULT_RESERVE_TOKENS
    trigger_reserve = max(effective_global_reserve, PI_DEFAULT_RESERVE_TOKENS)

    had_model_overrides = "modelOverrides" in compaction
    raw_overrides = compaction.get("modelOverrides")
    if had_model_overrides and not isinstance(raw_overrides, dict):
        raise SystemExit("FATAL: pi settings.json compaction.modelOverrides must be a JSON object")
    overrides: dict[str, dict] = {}
    if isinstance(raw_overrides, dict):
        for key, entry in raw_overrides.items():
            if not isinstance(key, str) or not key or not isinstance(entry, dict):
                raise SystemExit(f"FATAL: invalid pi settings.json compaction.modelOverrides[{key!r}]")
            auth_win = resolve_authoritative_window(key, model_windows, builtin_windows)
            if auth_win is None:
                raise SystemExit(
                    f"FATAL: unresolved authoritative contextWindow for pi settings.json compaction.modelOverrides[{key!r}]"
                )
            eff_win = auth_win
            if "contextWindow" in entry:
                settings_win = entry["contextWindow"]
                if not is_strict_int(settings_win) or settings_win < MIN_CONTEXT_WINDOW:
                    raise SystemExit(
                        f"FATAL: invalid contextWindow {settings_win!r} in pi settings.json compaction.modelOverrides[{key!r}]"
                    )
                eff_win = min(auth_win, settings_win)
            new_entry = dict(entry)
            if "reserveTokens" in new_entry:
                if not is_safe_reserve(new_entry["reserveTokens"], eff_win):
                    new_entry["reserveTokens"] = safe_fallback(eff_win)
            elif trigger_reserve >= (eff_win // 2):
                new_entry["reserveTokens"] = safe_fallback(eff_win)
            overrides[key] = new_entry

    # Collect union of referenced models: (1) models.json, (2) enabledModels, (3) defaultProvider/defaultModel.
    referenced_models: list[str] = []
    seen_models: set[str] = set()

    def add_ref(mkey: str) -> None:
        if mkey not in seen_models:
            seen_models.add(mkey)
            referenced_models.append(mkey)

    for mkey in sorted(model_windows.keys()):
        add_ref(mkey)
    em = sanitized.get("enabledModels")
    if isinstance(em, list):
        for m in em:
            if isinstance(m, str) and "/" in m:
                add_ref(m)
    dp = sanitized.get("defaultProvider")
    dm = sanitized.get("defaultModel")
    if isinstance(dp, str) and dp and isinstance(dm, str) and dm:
        add_ref(f"{dp}/{dm}")

    for mkey in referenced_models:
        auth_win = resolve_authoritative_window(mkey, model_windows, builtin_windows)
        if auth_win is None:
            continue
        eff_win = auth_win
        if mkey in overrides and "contextWindow" in overrides[mkey]:
            eff_win = min(auth_win, overrides[mkey]["contextWindow"])
        if trigger_reserve >= (eff_win // 2):
            entry = dict(overrides[mkey]) if mkey in overrides else {}
            if "reserveTokens" not in entry or not is_safe_reserve(entry["reserveTokens"], eff_win):
                entry["reserveTokens"] = safe_fallback(eff_win)
            overrides[mkey] = entry

    if overrides or had_model_overrides:
        compaction["modelOverrides"] = overrides
    if compaction or had_compaction:
        sanitized["compaction"] = compaction
    return sanitized


def write_pi_settings_if_changed(pa_fd: int, sanitized: dict) -> None:
    rendered = (json.dumps(sanitized, indent=2, ensure_ascii=False) + "\n").encode("utf-8")
    # Synthesized model overrides can expand an otherwise bounded input past the next reader's limit.
    if len(rendered) > MAX_PI_SETTINGS_BYTES:
        rendered = json.dumps(sanitized, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        if len(rendered) > MAX_PI_SETTINGS_BYTES:
            raise SystemExit("FATAL: synthesized pi settings.json exceeds 256 KiB limit")
    want_sha = hashlib.sha256(rendered).hexdigest()

    try:
        st = os.lstat("settings.json", dir_fd=pa_fd)
    except FileNotFoundError:
        atomic_replace_dirfd(pa_fd, "settings.json", rendered, 0o600)
        return

    if stat.S_ISLNK(st.st_mode):
        atomic_replace_dirfd(pa_fd, "settings.json", rendered, 0o600)
        return

    if not stat.S_ISREG(st.st_mode):
        raise SystemExit("FATAL: refusing non-regular existing .pi/agent/settings.json")

    try:
        existing, reg_st = read_existing_regular(pa_fd, "settings.json", max_bytes=MAX_PI_SETTINGS_BYTES)
    except OSError as exc:
        raise SystemExit(f"FATAL: untrusted existing .pi/agent/settings.json: {exc}")

    if hashlib.sha256(existing).hexdigest() == want_sha and (reg_st.st_mode & 0o777) == 0o600:
        return
    atomic_replace_dirfd(pa_fd, "settings.json", rendered, 0o600)


def sync_pi_settings_json(
    pa_fd: int,
    host_settings: pathlib.Path,
    home_fd: int,
    home_dir: pathlib.Path,
    model_windows: dict[str, int],
    builtin_windows: dict[str, int],
) -> None:
    """Safely read host ~/.pi/agent/settings.json (or synthesize when needed) and write a sanitized 0600 regular file."""
    if os.path.lexists(host_settings):
        raw = read_regular_nofollow_chain(host_settings, max_bytes=MAX_PI_SETTINGS_BYTES)
        try:
            doc = json.loads(raw.decode("utf-8"), parse_constant=_reject_const)
        except (UnicodeDecodeError, json.JSONDecodeError, ValueError) as exc:
            raise SystemExit(f"FATAL: invalid JSON in host pi settings {host_settings}: {exc}")
        if not isinstance(doc, dict):
            raise SystemExit(f"FATAL: host pi settings {host_settings} must be a JSON object")
        sanitized = sanitize_pi_settings_doc(doc, home_fd, home_dir, model_windows, builtin_windows)
        write_pi_settings_if_changed(pa_fd, sanitized)
        return

    # Host settings.json is absent: clean up any dangling legacy symlink to host settings.json.
    existing_doc: dict | None = None
    try:
        st = os.lstat("settings.json", dir_fd=pa_fd)
    except FileNotFoundError:
        st = None

    if st is not None:
        if stat.S_ISLNK(st.st_mode):
            if os.readlink("settings.json", dir_fd=pa_fd) == str(host_settings):
                os.unlink("settings.json", dir_fd=pa_fd)
                os.fsync(pa_fd)
            else:
                raise SystemExit("FATAL: refusing unexpected symlink at .pi/agent/settings.json")
        elif stat.S_ISREG(st.st_mode):
            try:
                raw, _ = read_existing_regular(pa_fd, "settings.json", max_bytes=MAX_PI_SETTINGS_BYTES)
            except OSError as exc:
                raise SystemExit(f"FATAL: untrusted existing .pi/agent/settings.json: {exc}")
            try:
                parsed = json.loads(raw.decode("utf-8"), parse_constant=_reject_const)
            except (UnicodeDecodeError, json.JSONDecodeError, ValueError) as exc:
                raise SystemExit(f"FATAL: invalid JSON in existing .pi/agent/settings.json: {exc}")
            if not isinstance(parsed, dict):
                raise SystemExit("FATAL: existing .pi/agent/settings.json must be a JSON object")
            existing_doc = parsed
        else:
            raise SystemExit("FATAL: refusing non-regular existing .pi/agent/settings.json")

    base_doc = existing_doc if existing_doc is not None else {}
    sanitized = sanitize_pi_settings_doc(base_doc, home_fd, home_dir, model_windows, builtin_windows)
    if existing_doc is not None or sanitized:
        write_pi_settings_if_changed(pa_fd, sanitized)


# Fail closed if canonical Codex hook, template, Pi compaction-guard, or builtin models lookup is missing or malformed!
codex_hook_bytes = read_regular_nofollow_chain(codex_hook_src)
codex_tpl_bytes = read_regular_nofollow_chain(codex_hooks_tpl, max_bytes=MAX_JSON_BYTES)
pi_compaction_guard_bytes = read_regular_nofollow_chain(pi_compaction_guard_src)
builtin_model_windows = load_builtin_model_windows(pi_builtin_models_json)
try:
    tpl_doc = json.loads(codex_tpl_bytes.decode("utf-8"), parse_constant=_reject_const)
    tpl_hooks = tpl_doc.get("hooks") if isinstance(tpl_doc, dict) else None
    if not isinstance(tpl_hooks, dict):
        raise ValueError("missing hooks object")
    for ev_name, _ in REQUIRED_HOOK_EVENTS:
        ev_entries = tpl_hooks.get(ev_name)
        if not isinstance(ev_entries, list) or not ev_entries:
            raise ValueError(f"missing {ev_name} in template")
        for entry in ev_entries:
            for h in entry.get("hooks", []):
                if not is_exact_int(h.get("additionalContextLimit"), 0):
                    raise ValueError(f"{ev_name} template missing integer additionalContextLimit=0")
except (UnicodeDecodeError, json.JSONDecodeError, ValueError) as exc:
    raise SystemExit(f"FATAL: invalid canonical Codex hooks.json template {codex_hooks_tpl}: {exc}")

data = json.loads(fleet_json.read_text(encoding="utf-8"))
home_fd, cli_root_fd = open_cli_root_from_home(home_raw, cli_root)
try:
    default_cfg = b'{"hasSeenWelcome":true,"theme":"dark","plugins":{"agy-persist":{"enabled":true}}}\n'
    missing_agy_auth = False
    gitconfig = host_gitconfig()
    for proj in data["projects"]:
        pid = proj["project"]
        h_fd = open_sub_dir(cli_root_fd, pid)
        try:
            g_fd = open_sub_dir(h_fd, ".gemini")
            try:
                ac_fd = open_sub_dir(g_fd, "antigravity-cli")
                try:
                    if not safe_symlink(ac_fd, "antigravity-oauth-token", home_raw / ".gemini" / "antigravity-cli" / "antigravity-oauth-token", allow_regular_refresh=True):
                        missing_agy_auth = True
                    write_if_missing(ac_fd, "settings.json", b'{"altScreenMode":"never","toolPermission":"always-proceed","useG1Credits":false}\n')
                    cache_fd = open_sub_dir(ac_fd, "cache")
                    try:
                        write_if_missing(cache_fd, "onboarding.json", b'{"consumerOnboardingComplete":true,"enterpriseOnboardingComplete":false,"onboardingComplete":true}\n')
                    finally:
                        os.close(cache_fd)
                    pl_fd = open_sub_dir(ac_fd, "plugins")
                    try:
                        safe_symlink(pl_fd, "agy-persist", home_raw / ".gemini" / "antigravity-cli" / "plugins" / "agy-persist")
                    finally:
                        os.close(pl_fd)
                finally:
                    os.close(ac_fd)
                cfg_fd = open_sub_dir(g_fd, "config")
                try:
                    write_if_missing(cfg_fd, "config.json", default_cfg)
                    write_if_missing(cfg_fd, ".migrated", b"")
                    write_if_missing(cfg_fd, "import_manifest.json", b'{"imported":true}\n')
                finally:
                    os.close(cfg_fd)
            finally:
                os.close(g_fd)

            c_fd = open_sub_dir(h_fd, ".config")
            try:
                safe_symlink(c_fd, "antigravity", home_raw / ".config" / "antigravity")
                safe_symlink(c_fd, "devin", home_raw / ".config" / "devin")
            finally:
                os.close(c_fd)

            host_devin_creds = home_raw / ".local" / "share" / "devin" / "credentials.toml"
            if host_devin_creds.exists():
                loc_fd = open_sub_dir(h_fd, ".local")
                try:
                    sh_fd = open_sub_dir(loc_fd, "share")
                    try:
                        dv_fd = open_sub_dir(sh_fd, "devin")
                        try:
                            safe_symlink(dv_fd, "credentials.toml", host_devin_creds, allow_regular_refresh=True)
                        finally:
                            os.close(dv_fd)
                    finally:
                        os.close(sh_fd)
                finally:
                    os.close(loc_fd)

            cx_fd = open_sub_dir(h_fd, ".codex")
            try:
                safe_symlink(cx_fd, "auth.json", home_raw / ".codex" / "auth.json")
                write_if_missing(cx_fd, "config.toml", b"[tui]\nscreen_reader_detection_done = true\n")
                hk_fd = open_sub_dir(cx_fd, "hooks")
                try:
                    sync_regular_file(hk_fd, "post_compact_skill_restore.py", codex_hook_bytes, mode=0o700)
                finally:
                    os.close(hk_fd)
                hook_script_abs = cli_root / pid / ".codex" / "hooks" / "post_compact_skill_restore.py"
                sync_codex_hooks_json(cx_fd, hook_script_abs)
            finally:
                os.close(cx_fd)

            ag_fd = open_sub_dir(h_fd, ".agents")
            try:
                sk_fd = open_sub_dir(ag_fd, "skills")
                try:
                    sync_agent_catalog_routers(sk_fd, home_fd, home_raw)
                finally:
                    os.close(sk_fd)
            finally:
                os.close(ag_fd)

            host_pi_agent = home_raw / ".pi" / "agent"
            pi_fd = open_sub_dir(h_fd, ".pi")
            try:
                pa_fd = open_sub_dir(pi_fd, "agent")
                try:
                    if (host_pi_agent / "auth.json").exists():
                        safe_symlink(pa_fd, "auth.json", host_pi_agent / "auth.json", allow_regular_refresh=True)
                    if (host_pi_agent / "models-store.json").exists():
                        safe_symlink(pa_fd, "models-store.json", host_pi_agent / "models-store.json")
                    ext_fd = open_sub_dir(pa_fd, "extensions")
                    try:
                        sync_regular_file(ext_fd, "compaction-guard.ts", pi_compaction_guard_bytes, mode=0o600)
                    finally:
                        os.close(ext_fd)
                    model_windows = sync_pi_models_json(pa_fd, host_pi_agent / "models.json", builtin_model_windows)
                    sync_pi_settings_json(
                        pa_fd,
                        host_pi_agent / "settings.json",
                        home_fd,
                        home_raw,
                        model_windows,
                        builtin_model_windows,
                    )
                finally:
                    os.close(pa_fd)
            finally:
                os.close(pi_fd)

            sync_gitconfig(h_fd, gitconfig)
        finally:
            os.close(h_fd)
finally:
    os.close(home_fd)
    os.close(cli_root_fd)

status = "provision_cli_homes_warn_missing_agy_auth" if missing_agy_auth else "provision_cli_homes_ok"
print(f"{status} root={cli_root}")
PY
