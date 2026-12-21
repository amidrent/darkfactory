#!/usr/bin/env bash
# RETIRED — M1-57 (Darkfactory 0.3.5 §3.7.3–4).
# Legacy weekly evolution delivery and nightly df-dream automation are
# permanently retired. External delivery authority (hc/CTO briefs, Telegram or
# any other channel) is removed: legacy invocations fail closed with
# evolution_deliver_retired and do no work.
#
# The only supported operator entry point is:
#   df-evolution-deliver.sh --retire [--dry-run]
# It runs the controlled retirement sequence:
#   1. backup the four legacy unit files, their drop-ins and enablement links
#      privately with SHA-256 checksums;
#   2. disable and stop schedulers (timers) before stopping their services;
#   3. move outstanding pending proposals/dream evidence into the private
#      archive outside the active state and systemd search paths;
#   4. verify the archived fragments, then remove them from the unit search
#      path and remove legacy enablement links;
#   5. daemon-reload and verify every retired unit is inactive, disabled and
#      absent, leaving unrelated jobs and watcher pins untouched;
#   6. write a private manifest, SHA256SUMS and symlink record for rollback
#      and audit evidence. Rollback restores from this archive and never
#      re-enables obsolete emitters.
set -euo pipefail
umask 077

fail() { printf 'evolution_deliver_%s\n' "$1" >&2; exit 2; }

retire=false
dry_run=false
if [[ $# -eq 0 ]]; then fail 'retired'; fi
for arg in "$@"; do
  case $arg in
    --retire)
      [[ $retire == false ]] || fail 'usage: df-evolution-deliver.sh --retire [--dry-run]'
      retire=true
      ;;
    --dry-run)
      [[ $dry_run == false ]] || fail 'usage: df-evolution-deliver.sh --retire [--dry-run]'
      dry_run=true
      ;;
    --send|--offline)
      fail 'retired'
      ;;
    *)
      fail 'usage: df-evolution-deliver.sh --retire [--dry-run]'
      ;;
  esac
done
if [[ $retire == false ]]; then
  if [[ $dry_run == true ]]; then fail 'retired'; fi
  fail 'usage: df-evolution-deliver.sh --retire [--dry-run]'
fi

home=${HOME:-}
[[ -n $home && $home == /* && $home != / ]] || fail 'missing_home'
[[ -d $home && ! -L $home && -O $home ]] || fail 'unsafe_home'
config_home=${XDG_CONFIG_HOME:-$home/.config}
state_home=${XDG_STATE_HOME:-$home/.local/state}
[[ $config_home == /* && $config_home != / && $state_home == /* && $state_home != / ]] || fail 'invalid_environment'

# The exact retirement allowlist. Nothing outside these four units is ever
# read, stopped, disabled, removed or reset; unrelated jobs and watcher pins
# (for example df-sec-watch, ledger-drill, df-weekly-audit and private
# baseline pins) are deliberately untouched.
timers=(df-dream.timer df-evolution-deliver.timer)
services=(df-dream.service df-evolution-deliver.service)
units=("${timers[@]}" "${services[@]}")
unit_dir=$config_home/systemd/user
archive_root=$state_home/darkfactory-nightly-retired
reports_dir=$state_home/darkfactory/reports
dream_dir=$state_home/darkfactory-dream

assert_private_dir() {
  local path=$1 label=$2 mode
  [[ ! -L $path && -d $path && -O $path ]] || fail "unsafe_$label"
  mode=$(stat -c %a -- "$path") || fail "unsafe_$label"
  (( (8#$mode & 022) == 0 )) || fail "unsafe_$label"
}

ensure_private_dir() {
  local path=$1 label=$2 rel cur seg
  local -a parts
  if [[ $path == "$home"/* ]]; then
    [[ -d $home && ! -L $home && -O $home ]] || fail "unsafe_$label"
    rel=${path#"$home"/}
    cur=$home
  elif [[ $path == "$state_home"/* ]]; then
    assert_private_dir "$state_home" "$label"
    rel=${path#"$state_home"/}
    cur=$state_home
  else
    assert_private_dir "$path" "$label"
    return 0
  fi
  IFS='/' read -r -a parts <<< "$rel"
  for seg in "${parts[@]}"; do
    [[ -n $seg ]] || continue
    cur=$cur/$seg
    if [[ -L $cur ]]; then fail "unsafe_$label"; fi
    if [[ -e $cur ]]; then
      assert_private_dir "$cur" "$label"
    elif [[ $dry_run == true ]]; then
      return 0
    else
      mkdir -- "$cur" || fail "mkdir_$label"
      chmod 700 -- "$cur" || fail "mkdir_$label"
    fi
  done
}

assert_safe_chain() {
  local base=$1 target=$2 label=$3 rel cur seg
  local -a parts
  [[ $target == "$base"/* ]] || fail "unsafe_$label"
  rel=${target#"$base"/}
  IFS='/' read -r -a parts <<< "$rel"
  cur=$base
  for seg in "${parts[@]}"; do
    [[ -n $seg ]] || continue
    cur=$cur/$seg
    if [[ -L $cur ]]; then fail "unsafe_$label"; fi
  done
}

validate_private_if_exists() {
  local path=$1 label=$2
  assert_safe_chain "$state_home" "$path" "$label"
  [[ ! -L $path ]] || fail "unsafe_$label"
  if [[ -e $path ]]; then assert_private_dir "$path" "$label"; fi
}

unit_file_state() {
  local path=$unit_dir/$1
  if [[ -L $path ]]; then
    if [[ $(readlink -- "$path") == /dev/null ]]; then printf 'mask'; else printf 'file'; fi
  elif [[ -e $path ]]; then
    printf 'file'
  else
    printf 'none'
  fi
}

ensure_private_dir "$state_home" 'state_home'
validate_private_if_exists "$reports_dir" 'pending_reports'
validate_private_if_exists "$dream_dir" 'dream_state'
[[ ! -L $archive_root ]] || fail 'unsafe_archive_root'
if [[ -e $archive_root ]]; then assert_private_dir "$archive_root" 'archive_root'; fi

unit_dir_exists=false
assert_safe_chain "$config_home" "$unit_dir" 'unit_dir'
if [[ -L $unit_dir ]]; then fail 'unsafe_unit_dir'; fi
if [[ -e $unit_dir ]]; then
  assert_private_dir "$unit_dir" 'unit_dir'
  unit_dir_exists=true
fi

json_array() {
  local out='[' sep='' item
  for item in "$@"; do
    out+="${sep}\"$item\""
    sep=','
  done
  printf '%s]' "$out"
}

present_units=()
masked_units=()
for unit in "${units[@]}"; do
  case $(unit_file_state "$unit") in
    file) present_units+=("$unit") ;;
    mask) masked_units+=("$unit") ;;
  esac
done
reports_pending=false
dream_pending=false
if [[ -d $reports_dir ]]; then reports_pending=true; fi
if [[ -d $dream_dir ]]; then dream_pending=true; fi

if [[ $dry_run == true ]]; then
  all_json=$(json_array "${units[@]}")
  present_json=$(json_array ${present_units[@]+"${present_units[@]}"})
  masked_json=$(json_array ${masked_units[@]+"${masked_units[@]}"})
  printf '{"schema":"df-nightly-retirement.v1","status":"planned","dry_run":true,"units":%s,"present_units":%s,"masked_units":%s,"pending":{"reports":%s,"dream_state":%s},"archive_root":"%s"}\n' \
    "$all_json" "$present_json" "$masked_json" "$reports_pending" "$dream_pending" "$archive_root"
  exit 0
fi

ensure_private_dir "$archive_root" 'archive_root'
stamp=$(date -u +%Y%m%dT%H%M%SZ) || fail 'clock_failed'
run_dir=$(mktemp -d -- "$archive_root/retire-$stamp.XXXXXX") || fail 'archive_failed'
chmod 700 -- "$run_dir" || fail 'archive_failed'
mkdir -- "$run_dir/backup" "$run_dir/backup/units" "$run_dir/backup/enablement" "$run_dir/pending" || fail 'archive_failed'
chmod 700 -- "$run_dir/backup" "$run_dir/backup/units" "$run_dir/backup/enablement" "$run_dir/pending" || fail 'archive_failed'

write_evidence_index() {
  (
    cd "$run_dir"
    LC_ALL=C find backup pending -type f -print0 | LC_ALL=C sort -z | xargs -0 -r sha256sum -- > SHA256SUMS
  ) || fail 'checksum_failed'
  (
    cd "$run_dir"
    LC_ALL=C find backup pending -type l -print0 | LC_ALL=C sort -z | while IFS= read -r -d '' link; do
      printf '%s -> %s\n' "$link" "$(readlink -- "$link")"
    done > SYMLINKS.txt
  ) || fail 'checksum_failed'
  chmod 600 -- "$run_dir/SHA256SUMS" "$run_dir/SYMLINKS.txt" || fail 'checksum_failed'
}

# 1. Backup unit files, drop-ins and enablement links with checksums before
#    any mutation. Masked units (symlink to /dev/null) are preserved because
#    they already prevent activation; they are never unmasked.
archived_units=()
if [[ $unit_dir_exists == true ]]; then
  for unit in "${units[@]}"; do
    case $(unit_file_state "$unit") in
      file)
        cp -a -- "$unit_dir/$unit" "$run_dir/backup/units/$unit" || fail 'backup_failed'
        archived_units+=("$unit")
        ;;
    esac
    dropin=$unit_dir/$unit.d
    [[ ! -L $dropin ]] || fail 'unsafe_unit_dropin'
    if [[ -e $dropin ]]; then
      assert_private_dir "$dropin" 'unit_dropin'
      cp -a -- "$dropin" "$run_dir/backup/units/$unit.d" || fail 'backup_failed'
    fi
  done
  for wants in "$unit_dir"/*.wants; do
    [[ -e $wants || -L $wants ]] || continue
    [[ -d $wants && ! -L $wants ]] || fail 'unsafe_enablement_dir'
    wants_name=$(basename -- "$wants")
    for unit in "${units[@]}"; do
      link=$wants/$unit
      [[ -L $link || -e $link ]] || continue
      mkdir -p -- "$run_dir/backup/enablement/$wants_name" || fail 'backup_failed'
      chmod 700 -- "$run_dir/backup/enablement/$wants_name" || fail 'backup_failed'
      cp -a -- "$link" "$run_dir/backup/enablement/$wants_name/$unit" || fail 'backup_failed'
    done
  done
fi
write_evidence_index

# 2. Stop schedulers before services: disable+stop every timer first, then
#    stop the oneshot services (drain). A failure aborts before fragment removal.
manager_unit_loaded() {
  local state rc=0
  state=$(systemctl --user show --property=LoadState --value "$1" 2>/dev/null) || rc=$?
  (( rc == 0 )) || return 1
  [[ $state == loaded ]]
}
for timer in "${timers[@]}"; do
  if manager_unit_loaded "$timer" || [[ $(unit_file_state "$timer") == file ]]; then
    systemctl --user disable --now "$timer" || fail "stop_timer_failed: $timer"
  fi
done
for service in "${services[@]}"; do
  if manager_unit_loaded "$service" || [[ $(unit_file_state "$service") == file ]]; then
    systemctl --user stop "$service" || fail "stop_service_failed: $service"
  fi
done

# 3. Archive outstanding pending proposals and dream evidence out of live state.
reports_archived=false
dream_archived=false
if [[ -d $reports_dir && ! -L $reports_dir ]]; then
  mv -- "$reports_dir" "$run_dir/pending/reports" || fail 'archive_pending_failed'
  reports_archived=true
fi
if [[ -d $dream_dir && ! -L $dream_dir ]]; then
  mv -- "$dream_dir" "$run_dir/pending/darkfactory-dream" || fail 'archive_pending_failed'
  dream_archived=true
fi

# 4. Verify archived copies match, then remove unit fragments and enablement
#    links from the systemd search path.
if [[ $unit_dir_exists == true ]]; then
  for unit in ${archived_units[@]+"${archived_units[@]}"}; do
    u=$unit_dir/$unit
    backup=$run_dir/backup/units/$unit
    if [[ -L $u || -e $u ]]; then
      if [[ -L $u ]]; then
        [[ -L $backup && $(readlink -- "$u") == "$(readlink -- "$backup")" ]] || fail 'archive_mismatch'
      else
        cmp -s -- "$u" "$backup" || fail 'archive_mismatch'
      fi
      rm -f -- "$u" || fail 'remove_unit_failed'
    fi
  done
  for unit in "${units[@]}"; do
    dropin=$unit_dir/$unit.d
    if [[ -L $dropin || -e $dropin ]]; then
      backup=$run_dir/backup/units/$unit.d
      [[ -d $backup && ! -L $backup ]] || fail 'archive_mismatch'
      diff -r --no-dereference -- "$dropin" "$backup" >/dev/null 2>&1 || fail 'archive_mismatch'
      rm -rf -- "$dropin" || fail 'remove_dropin_failed'
    fi
  done
  for wants in "$unit_dir"/*.wants; do
    [[ -e $wants || -L $wants ]] || continue
    [[ -d $wants && ! -L $wants ]] || fail 'unsafe_enablement_dir'
    wants_name=$(basename -- "$wants")
    for unit in "${units[@]}"; do
      link=$wants/$unit
      [[ -L $link || -e $link ]] || continue
      backup=$run_dir/backup/enablement/$wants_name/$unit
      if [[ -L $link ]]; then
        [[ -L $backup && $(readlink -- "$link") == "$(readlink -- "$backup")" ]] || fail 'archive_mismatch'
      else
        cmp -s -- "$link" "$backup" || fail 'archive_mismatch'
      fi
      rm -f -- "$link" || fail 'remove_enablement_failed'
    done
  done
fi

# 5. Reload the user manager and verify inactive/disabled/absent.
systemctl --user daemon-reload || fail 'daemon_reload_failed'
for unit in "${units[@]}"; do
  loaded=$(systemctl --user show --property=LoadState --value "$unit" 2>/dev/null || true)
  case $loaded in
    ''|not-found) ;;
    masked)
      preserved=false
      for masked in ${masked_units[@]+"${masked_units[@]}"}; do
        if [[ $masked == "$unit" ]]; then preserved=true; fi
      done
      $preserved || fail "unit_still_masked: $unit"
      ;;
    *) fail "unit_still_loaded: $unit" ;;
  esac
  if systemctl --user is-active --quiet "$unit" 2>/dev/null; then fail "unit_still_active: $unit"; fi
  if systemctl --user is-enabled --quiet "$unit" 2>/dev/null; then fail "unit_still_enabled: $unit"; fi
  remaining=$(unit_file_state "$unit")
  [[ $remaining == none || $remaining == mask ]] || fail "unit_file_present: $unit"
done

# 6. Private checksums, symlink record and manifest for rollback/audit.
write_evidence_index
archived_json=$(json_array ${archived_units[@]+"${archived_units[@]}"})
masked_json=$(json_array ${masked_units[@]+"${masked_units[@]}"})
all_json=$(json_array "${units[@]}")
cat > "$run_dir/manifest.json" <<EOF
{"schema":"df-nightly-retirement.v1","generated_at":"$stamp","units":$all_json,"archived_units":$archived_json,"masked_units":$masked_json,"pending":{"reports":$reports_archived,"dream_state":$dream_archived},"checksums":"SHA256SUMS","symlinks":"SYMLINKS.txt","sequence":["backup_units","stop_schedulers","stop_services","archive_pending","remove_fragments","daemon_reload","verify_absent"]}
EOF
chmod 600 -- "$run_dir/manifest.json" || fail 'manifest_failed'

printf '{"schema":"df-nightly-retirement.v1","status":"retired","archive":"%s","units":%s}\n' "$run_dir" "$all_json"
