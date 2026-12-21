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
#      (both *.wants and *.requires) privately with SHA-256 checksums;
#   2. verify the user manager is reachable, inventory reverse dependencies /
#      external triggers before any mutation, then disable and stop schedulers
#      (timers), let services drain within a bounded timeout, then stop them;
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
  fail 'retired'
fi

# Optional explicit test hook: never used unless set by the caller. The script
# is invoked through /bin/bash so fixtures do not need an executable bit (for
# example under a noexec /tmp).
systemctl_script=${DF_SYSTEMCTL_SCRIPT:-}
if [[ -n $systemctl_script ]]; then
  [[ $systemctl_script == /* ]] || fail 'invalid_systemctl_hook'
  [[ -f $systemctl_script && ! -L $systemctl_script && -r $systemctl_script ]] || fail 'invalid_systemctl_hook'
fi
systemctl_user() {
  if [[ -n $systemctl_script ]]; then
    /bin/bash "$systemctl_script" "$@"
  else
    command systemctl "$@"
  fi
}

home=${HOME:-}
[[ -n $home && $home == /* && $home != / ]] || fail 'missing_home'
[[ -d $home && ! -L $home && -O $home ]] || fail 'unsafe_home'
config_home=${XDG_CONFIG_HOME:-$home/.config}
state_home=${XDG_STATE_HOME:-$home/.local/state}
[[ $config_home == /* && $config_home != / && $state_home == /* && $state_home != / ]] || fail 'invalid_environment'

# The exact retirement allowlist. Nothing outside these four units is ever
# stopped, disabled, removed or reset; unrelated jobs and watcher pins
# (for example df-sec-watch, ledger-drill, df-weekly-audit and private
# baseline pins) are deliberately untouched.
timers=(df-dream.timer df-evolution-deliver.timer)
services=(df-dream.service df-evolution-deliver.service)
units=("${timers[@]}" "${services[@]}")
unit_dir=$config_home/systemd/user
archive_root=$state_home/darkfactory-nightly-retired
home_state=$home/.local/state
state_reports_dir=$state_home/darkfactory/reports
home_reports_dir=$home_state/darkfactory/reports
if [[ $state_reports_dir == "$home_reports_dir" ]]; then
  reports_dirs=("$state_reports_dir")
  reports_archive_names=(reports)
else
  reports_dirs=("$state_reports_dir" "$home_reports_dir")
  reports_archive_names=(reports reports-home)
fi
dream_dir=$state_home/darkfactory-dream

assert_private_dir() {
  local path=$1 label=$2 mode
  [[ ! -L $path && -d $path && -O $path ]] || fail "unsafe_$label"
  mode=$(stat -c %a -- "$path") || fail "unsafe_$label"
  (( (8#$mode & 022) == 0 )) || fail "unsafe_$label"
}

ensure_private_dir() {
  local path=$1 label=$2 action=$3 rel cur seg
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
    elif [[ $action != create ]]; then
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

validate_private_path() {
  local base=$1 target=$2 label=$3
  assert_safe_chain "$base" "$target" "$label"
  [[ ! -L $target ]] || fail "unsafe_$label"
  if [[ -e $target ]]; then assert_private_dir "$target" "$label"; fi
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

# Do not create a missing state tree until dependency preflight passes.
ensure_private_dir "$state_home" 'state_home' check
validate_private_path "$state_home" "$state_reports_dir" 'pending_reports'
validate_private_path "$home" "$home_reports_dir" 'pending_reports'
validate_private_path "$state_home" "$dream_dir" 'dream_state'
[[ ! -L $archive_root ]] || fail 'unsafe_archive_root'
if [[ -e $archive_root ]]; then assert_private_dir "$archive_root" 'archive_root'; fi

unit_dir_exists=false
assert_safe_chain "$config_home" "$unit_dir" 'unit_dir'
if [[ -L $unit_dir ]]; then fail 'unsafe_unit_dir'; fi
if [[ -e $unit_dir ]]; then
  assert_private_dir "$unit_dir" 'unit_dir'
  unit_dir_exists=true
fi

json_escape() {
  local value=$1
  value=${value//\\/\\\\}
  value=${value//\"/\\\"}
  value=${value//$'\n'/\\n}
  value=${value//$'\r'/\\r}
  value=${value//$'\t'/\\t}
  printf '%s' "$value"
}

json_array() {
  local out='[' sep='' item
  for item in "$@"; do
    out+="${sep}\"$(json_escape "$item")\""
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
for reports_dir in "${reports_dirs[@]}"; do
  if [[ -d $reports_dir && ! -L $reports_dir ]]; then reports_pending=true; fi
done
dream_pending=false
if [[ -d $dream_dir && ! -L $dream_dir ]]; then dream_pending=true; fi

if [[ $dry_run == true ]]; then
  all_json=$(json_array "${units[@]}")
  present_json=$(json_array ${present_units[@]+"${present_units[@]}"})
  masked_json=$(json_array ${masked_units[@]+"${masked_units[@]}"})
  printf '{"schema":"df-nightly-retirement.v1","status":"planned","dry_run":true,"units":%s,"present_units":%s,"masked_units":%s,"pending":{"reports":%s,"dream_state":%s},"archive_root":"%s"}\n' \
    "$all_json" "$present_json" "$masked_json" "$reports_pending" "$dream_pending" "$(json_escape "$archive_root")"
  exit 0
fi

# User manager must be reachable before anything is moved or stopped.
manager_reachable() {
  local version rc=0
  version=$(systemctl_user --user show --property=Version --value 2>/dev/null) || rc=$?
  (( rc == 0 )) && [[ -n $version ]]
}
manager_reachable || fail 'manager_unreachable'

refs_retired_unit() {
  local file=$1
  grep -Eq '^[^#;]*(df-dream\.(service|timer)|df-evolution-deliver\.(service|timer))([^[:alnum:]_.-]|$)' -- "$file"
}

# Inventory external dependent/trigger units before any mutation. Triggers
# such as df-dream.path / df-evolution-deliver.path or *.socket, and any other
# external unit referencing a retired target, must not be silently broken.
check_external_dependents() {
  local entry name base sub rel
  [[ $unit_dir_exists == true ]] || return 0
  for entry in "$unit_dir"/*; do
    [[ -e $entry || -L $entry ]] || continue
    name=$(basename -- "$entry")
    case $name in
      df-dream.service|df-dream.timer|df-evolution-deliver.service|df-evolution-deliver.timer) continue ;;
      df-dream.service.d|df-dream.timer.d|df-evolution-deliver.service.d|df-evolution-deliver.timer.d) continue ;;
      *.wants|*.requires) continue ;;
    esac
    base=${name%.*}
    case $base in
      df-dream|df-evolution-deliver)
        fail "unexpected_dependent_unit: $name"
        ;;
    esac
    # Linked unit files can be consumers even when the manager hasn't loaded them.
    if [[ -f $entry ]]; then
      if refs_retired_unit "$entry"; then fail "unexpected_dependent_unit: $name"; fi
    elif [[ -d $entry && ! -L $entry ]]; then
      while IFS= read -r -d '' sub; do
        if refs_retired_unit "$sub"; then
          rel=${sub#"$unit_dir"/}
          fail "unexpected_dependent_unit: $rel"
        fi
      done < <(find "$entry" -xtype f -print0 2>/dev/null)
    fi
  done
}
check_external_dependents

# Both timers and services can have external consumers. Standard aggregate
# targets/slices are expected graph noise.
check_reverse_dependencies() {
  local unit output line
  for unit in "${units[@]}"; do
    output=$(systemctl_user --user list-dependencies --reverse --plain --no-legend -- "$unit") \
      || fail "dependency_query_failed: $unit"
    while IFS= read -r line; do
      line=${line#"${line%%[![:space:]]*}"}
      [[ -n $line ]] || continue
      line=${line%%[[:space:]]*}
      case " ${units[*]} " in *" $line "*) continue ;; esac
      case $line in
        *.target|*.slice) continue ;;
      esac
      fail "unexpected_dependent_unit: $line"
    done <<< "$output"
  done
}
check_reverse_dependencies

ensure_private_dir "$archive_root" 'archive_root' create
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
  for enablement in "$unit_dir"/*.wants "$unit_dir"/*.requires; do
    [[ -e $enablement || -L $enablement ]] || continue
    [[ -d $enablement && ! -L $enablement ]] || fail 'unsafe_enablement_dir'
    enablement_name=$(basename -- "$enablement")
    for unit in "${units[@]}"; do
      link=$enablement/$unit
      [[ -L $link || -e $link ]] || continue
      mkdir -p -- "$run_dir/backup/enablement/$enablement_name" || fail 'backup_failed'
      chmod 700 -- "$run_dir/backup/enablement/$enablement_name" || fail 'backup_failed'
      cp -a -- "$link" "$run_dir/backup/enablement/$enablement_name/$unit" || fail 'backup_failed'
    done
  done
fi
write_evidence_index

# 2. Stop scheduling, drain all in-flight oneshots, then stop services.
#    A failure aborts before pending evidence or fragments are touched.
manager_unit_loaded() {
  local state rc=0
  state=$(systemctl_user --user show --property=LoadState --value "$1" 2>/dev/null) || rc=$?
  (( rc == 0 )) || fail "show_failed: $1"
  [[ -n $state ]] || fail "show_empty: $1"
  [[ $state == loaded ]]
}
for timer in "${timers[@]}"; do
  if manager_unit_loaded "$timer" || [[ $(unit_file_state "$timer") == file ]]; then
    systemctl_user --user disable --now "$timer" || fail "stop_timer_failed: $timer"
  fi
done

# is-active can report nonzero while a Type=oneshot job is still activating.
# Read both properties in one snapshot, independent of their output order.
unit_inactive() {
  local unit=$1 output key value load= active_state=
  output=$(systemctl_user --user show --property=LoadState,ActiveState "$unit" 2>/dev/null) \
    || fail "show_failed: $unit"
  while IFS='=' read -r key value; do
    case $key in
      LoadState) load=$value ;;
      ActiveState) active_state=$value ;;
    esac
  done <<< "$output"
  [[ -n $load && -n $active_state ]] || fail "show_empty: $unit"
  case $active_state in
    inactive|failed) return 0 ;;
    activating|reloading|active|deactivating) return 1 ;;
    *) [[ $load == not-found ]] ;;
  esac
}

assert_unit_inactive() {
  unit_inactive "$1" || fail "unit_still_active: $1"
}

drain_services() {
  local drain_seconds=${DF_RETIRE_DRAIN_SECONDS:-30}
  local poll_ms=${DF_RETIRE_POLL_MS:-500}
  [[ $drain_seconds =~ ^[0-9]+$ ]] || fail 'invalid_drain_seconds'
  [[ $poll_ms =~ ^[0-9]+$ ]] || fail 'invalid_poll_ms'
  drain_seconds=$((10#$drain_seconds))
  poll_ms=$((10#$poll_ms))
  (( poll_ms > 0 )) || fail 'invalid_poll_ms'
  local deadline=$((SECONDS + drain_seconds)) service active sleep_s
  printf -v sleep_s '%d.%03d' "$((poll_ms / 1000))" "$((poll_ms % 1000))"
  while :; do
    active=false
    for service in "${services[@]}"; do
      unit_inactive "$service" || active=true
    done
    if [[ $active == false ]]; then return 0; fi
    (( SECONDS < deadline )) || fail 'drain_timeout'
    sleep "$sleep_s" || fail 'drain_sleep_failed'
  done
}

# Check masked units too: a mask must never hide a still-active legacy unit
# before pending evidence is moved out of live state.
for unit in ${masked_units[@]+"${masked_units[@]}"}; do
  assert_unit_inactive "$unit"
done
drain_services
for service in "${services[@]}"; do
  if manager_unit_loaded "$service" || [[ $(unit_file_state "$service") == file ]]; then
    systemctl_user --user stop "$service" || fail "stop_service_failed: $service"
  fi
done
for unit in "${units[@]}"; do
  assert_unit_inactive "$unit"
done

# 3. Archive outstanding pending proposals and dream evidence out of live state.
reports_archived=false
dream_archived=false
reports_index=0
for reports_dir in "${reports_dirs[@]}"; do
  archive_name=${reports_archive_names[$reports_index]}
  if [[ -d $reports_dir && ! -L $reports_dir ]]; then
    mv -- "$reports_dir" "$run_dir/pending/$archive_name" || fail 'archive_pending_failed'
    reports_archived=true
  fi
  reports_index=$((reports_index + 1))
done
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
  for enablement in "$unit_dir"/*.wants "$unit_dir"/*.requires; do
    [[ -e $enablement || -L $enablement ]] || continue
    [[ -d $enablement && ! -L $enablement ]] || fail 'unsafe_enablement_dir'
    enablement_name=$(basename -- "$enablement")
    for unit in "${units[@]}"; do
      link=$enablement/$unit
      [[ -L $link || -e $link ]] || continue
      backup=$run_dir/backup/enablement/$enablement_name/$unit
      if [[ -L $link ]]; then
        [[ -L $backup && $(readlink -- "$link") == "$(readlink -- "$backup")" ]] || fail 'archive_mismatch'
      else
        cmp -s -- "$link" "$backup" || fail 'archive_mismatch'
      fi
      rm -f -- "$link" || fail 'remove_enablement_failed'
    done
  done
fi

# 5. Reload the user manager and verify inactive/disabled/absent fail-closed.
assert_unit_disabled() {
  local unit=$1 load=$2 file_state enabled rc=0
  file_state=$(systemctl_user --user show --property=UnitFileState --value "$unit" 2>/dev/null) \
    || fail "show_failed: $unit"
  case $file_state in
    disabled|static|indirect|masked) ;;
    '') [[ $load == not-found ]] || fail "show_empty: $unit" ;;
    *) fail "unit_still_enabled: $unit" ;;
  esac

  # Exit 1 alone also covers transport errors. Require a recognized state;
  # only an independently confirmed missing unit may use LSB status 4.
  enabled=$(systemctl_user --user is-enabled "$unit" 2>/dev/null) || rc=$?
  case "$rc:$enabled" in
    1:disabled|1:masked|[01]:static|[01]:indirect) ;;
    4:|4:not-found) [[ $load == not-found ]] || fail "is_enabled_failed: $unit" ;;
    0:*) fail "unit_still_enabled: $unit" ;;
    *) fail "is_enabled_failed: $unit" ;;
  esac
}

systemctl_user --user daemon-reload || fail 'daemon_reload_failed'
for unit in "${units[@]}"; do
  loaded=
  rc=0
  loaded=$(systemctl_user --user show --property=LoadState --value "$unit" 2>/dev/null) || rc=$?
  (( rc == 0 )) || fail "show_failed: $unit"
  case $loaded in
    not-found) ;;
    masked)
      preserved=false
      for masked in ${masked_units[@]+"${masked_units[@]}"}; do
        if [[ $masked == "$unit" ]]; then preserved=true; fi
      done
      $preserved || fail "unit_still_masked: $unit"
      ;;
    '') fail "show_empty: $unit" ;;
    *) fail "unit_still_loaded: $unit" ;;
  esac
  assert_unit_inactive "$unit"
  assert_unit_disabled "$unit" "$loaded"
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

printf '{"schema":"df-nightly-retirement.v1","status":"retired","archive":"%s","units":%s}\n' "$(json_escape "$run_dir")" "$all_json"
