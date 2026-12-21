import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import {
  chmodSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readFileSync, readdirSync,
  readlinkSync, rmSync, statSync, symlinkSync, writeFileSync,
} from 'node:fs';
import { tmpdir } from 'node:os';
import { basename, dirname, join } from 'node:path';
import { spawnSync } from 'node:child_process';

const here = import.meta.dirname;
const wrapperPath = join(here, 'df-evolution-deliver.sh');
const RETIRED_UNITS = [
  'df-dream.service',
  'df-dream.timer',
  'df-evolution-deliver.service',
  'df-evolution-deliver.timer',
];
const RETIRED_TIMERS = ['df-dream.timer', 'df-evolution-deliver.timer'];
const RETIRED_SERVICES = ['df-dream.service', 'df-evolution-deliver.service'];
const TEMPLATES = [
  'df-dream.service.in',
  'df-dream.timer.in',
  'df-evolution-deliver.service.in',
  'df-evolution-deliver.timer.in',
];
const sha256 = value => createHash('sha256').update(value).digest('hex');
const read = path => readFileSync(path, 'utf8');
const template = name => read(join(here, name));
const writePrivate = (path, content) => {
  mkdirSync(dirname(path), { recursive: true, mode: 0o700 });
  writeFileSync(path, content, { mode: 0o600 });
  chmodSync(path, 0o600);
};

const FAKE_SYSTEMCTL = `#!/usr/bin/env bash
set -euo pipefail
state=\${FAKE_SYSTEMCTL_STATE:?}
log=\${FAKE_SYSTEMCTL_LOG:?}
unit_dir=\${FAKE_UNIT_DIR:?}
printf '%s\\n' "$*" >> "$log"
[[ \${1:-} == --user ]] || { echo "expected --user" >&2; exit 64; }
shift
cmd=\${1:-}
shift || true
allowed=" df-dream.service df-dream.timer df-evolution-deliver.service df-evolution-deliver.timer "
check_unit() {
  local unit=$1
  [[ $allowed == *" $unit "* ]] || { echo "unexpected unit: $unit" >&2; exit 65; }
}
if [[ $cmd == show && " $* " == *" --property=Version "* && -n \${FAKE_FAIL_REACHABILITY:-} ]]; then
  echo "injected unreachable manager" >&2
  exit 76
fi
if [[ -e $state/reloaded ]]; then
  if [[ $cmd == show && $1 == --property="\${FAKE_FAIL_SHOW_AFTER_RELOAD:-}" ]]; then
    echo "injected show transport failure" >&2
    exit 76
  fi
  if [[ $cmd == is-enabled && -n \${FAKE_FAIL_IS_ENABLED_AFTER_RELOAD:-} ]]; then
    echo "injected is-enabled transport failure" >&2
    printf '%s' "\${FAKE_ENABLED_ERROR_OUTPUT:-}"
    exit "$FAKE_FAIL_IS_ENABLED_AFTER_RELOAD"
  fi
fi
case $cmd in
  show)
    if [[ " $* " == *" --property=Version "* ]]; then
      [[ " $* " == *" --value "* ]] || { echo "expected --value" >&2; exit 78; }
      printf '255.4-fake\\n'
      exit 0
    fi
    unit=\${*: -1}
    check_unit "$unit"
    path=$unit_dir/$unit
    if [[ -L $path && $(readlink -- "$path") == /dev/null ]]; then
      load=masked
    elif [[ -e $state/active/$unit || -e $path || -e $state/enabled/$unit ]]; then
      load=loaded
    else
      load=not-found
    fi
    case $1 in
      --property=LoadState)
        [[ $2 == --value ]] || exit 78
        printf '%s\\n' "$load"
        ;;
      --property=LoadState,ActiveState)
        if [[ -n \${FAKE_ACTIVE_QUERY_EXIT:-} ]]; then exit "$FAKE_ACTIVE_QUERY_EXIT"; fi
        active=inactive
        if [[ -e $state/drain.$unit ]]; then
          n=$(<"$state/drain.$unit")
          if (( n == 0 )); then
            rm -f -- "$state/active/$unit" "$state/drain.$unit"
          else
            printf '%s\\n' "$((n - 1))" > "$state/drain.$unit"
          fi
        fi
        if [[ -e $state/active/$unit ]]; then active=$(<"$state/active/$unit"); fi
        printf 'LoadState=%s\\nActiveState=%s\\n' "$load" "$active"
        ;;
      --property=UnitFileState)
        [[ $2 == --value ]] || exit 78
        if [[ -n \${FAKE_UNIT_FILE_STATE:-} ]]; then printf '%s\\n' "$FAKE_UNIT_FILE_STATE"
        elif [[ $load == masked ]]; then printf 'masked\\n'
        elif [[ -e $state/enabled/$unit ]]; then printf 'enabled\\n'
        elif [[ $load == loaded ]]; then printf 'disabled\\n'
        fi
        ;;
      *) echo "unsupported show args: $*" >&2; exit 78 ;;
    esac
    ;;
  list-dependencies)
    [[ " $* " == *" --reverse "* && " $* " == *" --plain "* && " $* " == *" --no-legend "* ]] || { echo "unsupported list-dependencies args: $*" >&2; exit 79; }
    unit=\${*: -1}
    check_unit "$unit"
    if [[ -n \${FAKE_FAIL_LIST_DEPS:-} ]]; then
      echo "injected dependency query failure" >&2
      exit 80
    fi
    printf '%s\\n' "$unit"
    if [[ $unit == "\${FAKE_DEPENDENT_OF:-}" ]]; then printf '  %s\\n' "$FAKE_EXTRA_DEPENDENT"; fi
    ;;
  disable)
    [[ \${1:-} == --now ]] || { echo "expected --now" >&2; exit 66; }
    shift
    [[ $# -eq 1 ]] || { echo "one timer per disable" >&2; exit 66; }
    check_unit "$1"
    [[ $1 == *.timer ]] || { echo "only timers may be disabled" >&2; exit 67; }
    rm -f -- "$state/active/$1" "$state/enabled/$1"
    ;;
  stop)
    [[ $# -eq 1 ]] || { echo "one unit per stop" >&2; exit 68; }
    check_unit "$1"
    [[ $1 == *.service ]] || { echo "only services may be stopped after timers" >&2; exit 67; }
    if [[ -e $state/active/df-dream.timer || -e $state/active/df-evolution-deliver.timer ]]; then
      echo "timer still active before service stop" >&2
      exit 69
    fi
    if [[ \${FAKE_FAIL_STOP:-} == "$1" ]]; then
      echo "injected stop failure" >&2
      exit 70
    fi
    if [[ -e $state/drain.df-dream.service || -e $state/drain.df-evolution-deliver.service ]]; then
      echo "service stopped before drain completed" >&2
      exit 70
    fi
    rm -f -- "$state/active/$1"
    ;;
  daemon-reload)
    for unit in df-dream.service df-dream.timer df-evolution-deliver.service df-evolution-deliver.timer; do
      path=$unit_dir/$unit
      if [[ -e $path || -L $path ]]; then
        if [[ ! -L $path || $(readlink -- "$path") != /dev/null ]]; then
          echo "unit file still present: $unit" >&2
          exit 71
        fi
      fi
      for enablement in "$unit_dir"/*.wants "$unit_dir"/*.requires; do
        [[ -e $enablement || -L $enablement ]] || continue
        if [[ -e $enablement/$unit || -L $enablement/$unit ]]; then
          echo "enablement link still present: $unit" >&2
          exit 72
        fi
      done
      if [[ -e $state/active/$unit || -e $state/enabled/$unit ]]; then
        echo "unit still active or enabled: $unit" >&2
        exit 73
      fi
    done
    touch "$state/reloaded"
    ;;
  is-enabled)
    [[ $# -eq 1 ]] || exit 74
    check_unit "$1"
    if [[ -e $state/enabled/$1 ]]; then echo enabled; exit 0; fi
    if [[ -L $unit_dir/$1 && $(readlink -- "$unit_dir/$1") == /dev/null ]]; then echo masked; exit 1; fi
    if [[ -e $unit_dir/$1 ]]; then echo disabled; exit 1; fi
    exit 4
    ;;
  *)
    echo "unsupported fake command: $cmd" >&2
    exit 75
    ;;
esac
`;

const FAKE_HC = `#!/usr/bin/env bash
printf '%s\\n' "$*" >> "\${HC_LOG:?}"
printf '{"terminals":[]}\\n'
`;

const FAKE_NODE = `#!/usr/bin/env bash
printf '%s\\n' "$*" >> "\${NODE_LOG:?}"
exit 99
`;

const LEGACY_UNITS = {
  'df-dream.service': '[Unit]\nDescription=Legacy nightly dream fixture\n\n[Service]\nType=oneshot\nExecStart=/bin/true legacy-dream\n',
  'df-dream.timer': '[Unit]\nDescription=Legacy nightly timer fixture\n\n[Timer]\nUnit=df-dream.service\nOnCalendar=*-*-* 02:00:00 UTC\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n',
  'df-evolution-deliver.service': '[Unit]\nDescription=Legacy weekly delivery fixture\n\n[Service]\nType=oneshot\nExecStart=/bin/true legacy-delivery\n',
  'df-evolution-deliver.timer': '[Unit]\nDescription=Legacy weekly timer fixture\n\n[Timer]\nUnit=df-evolution-deliver.service\nOnCalendar=Sun *-*-* 07:00:00 UTC\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n',
};

function sandbox(t, { distinctState = false, homePrefix = 'df-nightly-retire-' } = {}) {
  const home = mkdtempSync(join(tmpdir(), homePrefix));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  const configHome = join(home, '.config');
  const homeState = join(home, '.local', 'state');
  const stateHome = distinctState ? join(home, 'xdg-state') : homeState;
  const unitDir = join(configHome, 'systemd', 'user');
  const fakeState = join(home, 'fake-systemd');
  const binDir = join(home, 'bin');
  const fakeScript = join(home, 'fake-systemctl');
  const logPath = join(home, 'systemctl.log');
  const hcLog = join(home, 'hc.log');
  const nodeLog = join(home, 'node.log');
  // Never inherit the host PATH, shell startup hooks, or user manager environment.
  mkdirSync(binDir, { mode: 0o700 });
  for (const tool of ['bash', 'basename', 'cat', 'chmod', 'cmp', 'cp', 'date', 'diff', 'find', 'grep',
    'mkdir', 'mktemp', 'mv', 'readlink', 'rm', 'sha256sum', 'sleep', 'sort', 'stat', 'touch', 'xargs']) {
    symlinkSync(join('/usr/bin', tool), join(binDir, tool));
  }
  writePrivate(fakeScript, FAKE_SYSTEMCTL);
  writeFileSync(join(binDir, 'hc'), FAKE_HC, { mode: 0o755 });
  writeFileSync(join(binDir, 'node'), FAKE_NODE, { mode: 0o755 });
  return {
    home, configHome, stateHome, homeState, unitDir, binDir, fakeState, fakeScript, logPath, hcLog, nodeLog,
    env: {
      HOME: home, XDG_CONFIG_HOME: configHome, XDG_STATE_HOME: stateHome, PATH: binDir,
      DF_SYSTEMCTL_SCRIPT: fakeScript, FAKE_SYSTEMCTL_STATE: fakeState, FAKE_SYSTEMCTL_LOG: logPath,
      FAKE_UNIT_DIR: unitDir, HC_LOG: hcLog, NODE_LOG: nodeLog,
    },
  };
}

function seedFixture(t, { withPending = true, masked = [], ...options } = {}) {
  const box = sandbox(t, options);
  const { home, homeState, stateHome, fakeState, unitDir } = box;
  for (const dir of [homeState, stateHome, join(fakeState, 'active'), join(fakeState, 'enabled'), join(unitDir, 'timers.target.wants')]) {
    mkdirSync(dir, { recursive: true, mode: 0o700 });
  }
  const fx = {
    ...box,
    archiveRoot: join(stateHome, 'darkfactory-nightly-retired'),
    reportsDir: join(stateHome, 'darkfactory', 'reports'),
    homeReportsDir: join(homeState, 'darkfactory', 'reports'),
    dreamDir: join(stateHome, 'darkfactory-dream'),
    legacyUnits: {}, dropins: {}, enablement: {}, unrelated: {}, reportsFiles: {}, dreamFiles: {},
  };
  const recordUnrelated = (rel, content) => {
    const path = join(home, rel);
    writePrivate(path, content);
    fx.unrelated[rel] = { content, mode: statSync(path).mode & 0o777 };
  };
  for (const [name, content] of Object.entries(LEGACY_UNITS)) {
    const path = join(unitDir, name);
    if (masked.includes(name)) {
      symlinkSync('/dev/null', path);
      continue;
    }
    writeFileSync(path, content, { mode: 0o600 });
    chmodSync(path, 0o600);
    fx.legacyUnits[name] = content;
    if (RETIRED_TIMERS.includes(name)) {
      writeFileSync(join(fakeState, 'active', name), 'active');
      writeFileSync(join(fakeState, 'enabled', name), '');
    }
  }
  const dropins = {
    'df-dream.service.d/override.conf': '[Service]\nEnvironment="DF_FIXTURE=1"\n',
    'df-evolution-deliver.service.d/pin.conf': '[Service]\nTimeoutStartSec=30\n',
  };
  for (const [rel, content] of Object.entries(dropins)) {
    writePrivate(join(unitDir, rel), content);
    fx.dropins[rel] = content;
  }
  for (const timer of RETIRED_TIMERS) {
    const target = `/etc/systemd/user/${timer}`;
    symlinkSync(target, join(unitDir, 'timers.target.wants', timer));
    fx.enablement[timer] = target;
  }
  for (const [name, content] of Object.entries({
    'df-sec-watch.service': '[Unit]\nDescription=Protected watcher service\n',
    'df-sec-watch.timer': '[Unit]\nDescription=Protected watcher timer\n',
    'df-weekly-audit.service': '[Unit]\nDescription=Protected audit service\n',
    'df-weekly-audit.timer': '[Unit]\nDescription=Protected audit timer\n',
    'ledger-drill.service': '[Unit]\nDescription=Protected ledger drill\n',
    'df-dream-extra.timer': '[Unit]\nDescription=Unrelated similarly named timer\n',
    'df-evolution-deliver-extra.service': '[Unit]\nDescription=Unrelated similarly named service\n',
  })) {
    recordUnrelated(join('.config/systemd/user', name), content);
  }
  recordUnrelated('.config/systemd/user/df-sec-watch.timer.d/env.conf', '[Service]\nEnvironment="PIN=1"\n');
  recordUnrelated('.config/darkfactory/df-sec-baseline.v1', '{"known_hosts":"pinned"}\n');
  recordUnrelated('.local/state/df-sec-watch/state.json', '{"status":"healthy"}\n');
  recordUnrelated('.local/state/darkfactory/other-job.json', '{"job":"unrelated"}\n');
  if (withPending) {
    for (const [rel, content] of Object.entries({
      '20261221T020000Z/weekly-audit.json': '{"proposals":[{"status":"pending_owner_approval","kind":"taste_rule"}]}\n',
      '20261221T020000Z/dream.json': '{"schema":"df-dream.v2","tasteCandidates":[{"status":"pending_owner_approval"}]}\n',
      '20261221T020000Z/release-radar.json': '{"schema":"df-release-radar.v1"}\n',
    })) {
      writePrivate(join(fx.reportsDir, rel), content);
      fx.reportsFiles[rel] = content;
    }
    for (const [rel, content] of Object.entries({
      'morning.json': '{"schema":"df-dream.v2","morning":true}\n',
      'morning.pending': '{"partial":true}\n',
      'lessons-pending.jsonl': '{"schema":1,"lesson":{"rule":"Preserve pending evidence."}}\n',
      'memory/topics/security.md': '# memory topic fixture\n',
    })) {
      writePrivate(join(fx.dreamDir, rel), content);
      fx.dreamFiles[rel] = content;
    }
  }
  return fx;
}

const runBash = (fx, args, extraEnv = {}) =>
  spawnSync('/bin/bash', args, { encoding: 'utf8', env: { ...extraEnv, ...fx.env } });
const runWrapper = (fx, args, extraEnv) => runBash(fx, [wrapperPath, ...args], extraEnv);
const logLines = fx => existsSync(fx.logPath)
  ? read(fx.logPath).split('\n').filter(Boolean)
  : [];
const runDirs = fx => existsSync(fx.archiveRoot)
  ? readdirSync(fx.archiveRoot).filter(name => name.startsWith('retire-')).sort()
  : [];

function walkFiles(dir, base = dir, out = []) {
  if (!existsSync(dir)) return out;
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) walkFiles(full, base, out);
    else if (entry.isFile()) out.push(full.slice(base.length + 1));
  }
  return out.sort();
}

function retireSuccessfully(fx) {
  const result = runWrapper(fx, ['--retire']);
  assert.equal(result.status, 0, `${result.stderr}\nLOG:\n${logLines(fx).join('\n')}`);
  assert.equal(result.stderr, '');
  const payload = JSON.parse(result.stdout);
  assert.equal(payload.schema, 'df-nightly-retirement.v1');
  assert.equal(payload.status, 'retired');
  const runDir = payload.archive;
  assert.equal(dirname(runDir), fx.archiveRoot);
  assert.match(basename(runDir), /^retire-\d{8}T\d{6}Z\.[A-Za-z0-9]+$/);
  assert.ok(runDirs(fx).includes(basename(runDir)), 'archive run directory created');
  return { result, payload, runDir };
}

test('retired nightly templates are non-installable tombstones with inert activation', () => {
  for (const name of TEMPLATES) {
    const text = template(name);
    assert.match(text, /^# RETIRED/m, name);
    assert.match(text, /^RefuseManualStart=true$/m, name);
    assert.match(text, /^ConditionPathExists=!\/dev\/null$/m, name);
    assert.doesNotMatch(text, /^\s*\[Install\]/m, name);
    assert.doesNotMatch(text, /^\s*WantedBy=/m, name);
    assert.doesNotMatch(text, /^\s*OnCalendar=/m, name);
    assert.doesNotMatch(text, /^\s*Persistent=/m, name);
    assert.doesNotMatch(text, /^\s*Unit=(?:df-|@)/m, name);
    assert.doesNotMatch(text, /@NODE@|@REPO@|@ARCHIVE@|@CTO_SPACE@|DF_CTO_SPACE|DF_ALLOW_RELEASE_LOOKUP/, name);
    assert.doesNotMatch(text, /hc\s+send|df-dream\.mjs|df-weekly-audit\.mjs|df-release-radar\.mjs|df-evolution-deliver\.(?:mjs|sh)/, name);
  }
  for (const name of ['df-dream.timer.in', 'df-evolution-deliver.timer.in']) {
    assert.doesNotMatch(template(name), /^\s*\[Timer\]/m, name);
  }
  for (const name of ['df-dream.service.in', 'df-evolution-deliver.service.in']) {
    const text = template(name);
    const execStart = text.split('\n').find(line => line.startsWith('ExecStart='));
    assert.ok(execStart, name);
    assert.match(execStart, /^ExecStart=\/bin\/false\b/, name);
    assert.doesNotMatch(execStart, /(?:node|bash|python|\.mjs|\.sh)\b/, name);
  }
  const dream = template('df-dream.service.in');
  const dreamExec = dream.split('\n').find(line => line.startsWith('ExecStart='));
  assert.ok(!dreamExec.includes('--owner-session'));
  assert.ok(dreamExec.includes('@BOARD_ARGS@'));
  assert.ok(dream.includes('--board-url'));
  assert.ok(dream.includes('--board-tasks'));
  assert.match(dream, /dynamic owner-session discovery/i);
});

test('delivery wrapper removes external delivery authority and refuses legacy activation', t => {
  const source = read(wrapperPath);
  const fx = sandbox(t);
  assert.equal(runBash(fx, ['-n', wrapperPath]).status, 0);
  assert.match(source, /--retire/);
  assert.match(source, /evolution_deliver_%s/);
  assert.doesNotMatch(source, /hc\s+send|DF_CTO_SPACE|DF_ALLOW_RELEASE_LOOKUP|DF_ARCHIVE_DB|DF_TELEMETRY/);
  assert.doesNotMatch(source, /df-dream\.mjs|df-weekly-audit\.mjs|df-release-radar\.mjs|df-evolution-deliver\.mjs/);

  for (const args of [[], ['--send'], ['--dry-run'], ['--offline'], ['--retire', '--send']]) {
    const result = runWrapper(fx, args);
    assert.equal(result.status, 2, args.join(' '));
    assert.equal(result.stdout, '', args.join(' '));
    assert.equal(result.stderr, 'evolution_deliver_retired\n', args.join(' '));
  }
  const bogus = runWrapper(fx, ['--bogus']);
  assert.equal(bogus.status, 2);
  assert.match(bogus.stderr, /^evolution_deliver_usage:/);
  assert.equal(existsSync(join(fx.home, '.local')), false);
  assert.deepEqual(logLines(fx), []);
  assert.equal(existsSync(fx.hcLog), false);
  assert.equal(existsSync(fx.nodeLog), false);
});

test('controlled retirement archives evidence, stops schedulers first and protects unrelated jobs', t => {
  const fx = seedFixture(t);
  const { runDir } = retireSuccessfully(fx);
  const log = logLines(fx);
  const allowed = new Set(RETIRED_UNITS);

  for (const line of log) {
    for (const unit of line.match(/df-[a-z0-9-]+\.(?:service|timer)/g) ?? []) {
      assert.ok(allowed.has(unit), `unexpected unit in systemctl log: ${line}`);
    }
    assert.doesNotMatch(line, /reset-failed|daemon-reexec|mask|unmask|kill|restart|reload-or/);
  }

  const timerDisables = log.map((line, i) => (/^--user disable --now df-/.test(line) ? i : -1)).filter(i => i >= 0);
  const serviceStops = log.map((line, i) => (/^--user stop df-/.test(line) ? i : -1)).filter(i => i >= 0);
  assert.equal(timerDisables.length, 2);
  assert.equal(serviceStops.length, 2);
  assert.ok(Math.max(...timerDisables) < Math.min(...serviceStops), 'schedulers stop before services');
  const reload = log.findIndex(line => line === '--user daemon-reload');
  assert.ok(reload > Math.max(...serviceStops));
  assert.equal(log.filter(line => line === '--user daemon-reload').length, 1);
  for (const unit of RETIRED_UNITS) {
    assert.ok(log.slice(0, timerDisables[0]).includes(`--user list-dependencies --reverse --plain --no-legend -- ${unit}`));
    assert.ok(log.slice(reload + 1).includes(`--user show --property=LoadState,ActiveState ${unit}`));
    assert.ok(log.slice(reload + 1).includes(`--user show --property=UnitFileState --value ${unit}`));
    assert.ok(log.slice(reload + 1).includes(`--user is-enabled ${unit}`));
    assert.ok(log.some((line, i) => i > reload && line === `--user show --property=LoadState --value ${unit}`), `show ${unit}`);
  }

  assert.equal(statSync(fx.archiveRoot).mode & 0o077, 0);
  assert.equal(statSync(runDir).mode & 0o077, 0);
  for (const unit of RETIRED_UNITS) {
    assert.equal(existsSync(join(fx.unitDir, unit)), false, unit);
    assert.equal(existsSync(join(fx.fakeState, 'active', unit)), false, `active ${unit}`);
    assert.equal(existsSync(join(fx.fakeState, 'enabled', unit)), false, `enabled ${unit}`);
  }
  for (const timer of RETIRED_TIMERS) {
    assert.equal(lstatSync(join(fx.unitDir, 'timers.target.wants', timer), { throwIfNoEntry: false }), undefined, timer);
  }
  assert.equal(existsSync(join(fx.unitDir, 'df-dream.service.d')), false);
  assert.equal(existsSync(join(fx.unitDir, 'df-evolution-deliver.service.d')), false);

  for (const [name, content] of Object.entries(fx.legacyUnits)) {
    assert.equal(read(join(runDir, 'backup', 'units', name)), content, name);
  }
  for (const [rel, content] of Object.entries(fx.dropins)) {
    assert.equal(read(join(runDir, 'backup', 'units', rel)), content, rel);
  }
  for (const [timer, target] of Object.entries(fx.enablement)) {
    const link = join(runDir, 'backup', 'enablement', 'timers.target.wants', timer);
    assert.ok(lstatSync(link).isSymbolicLink(), timer);
    assert.equal(readlinkSync(link), target);
  }

  assert.equal(existsSync(fx.reportsDir), false);
  assert.equal(existsSync(fx.dreamDir), false);
  for (const [rel, content] of Object.entries(fx.reportsFiles)) {
    assert.equal(read(join(runDir, 'pending', 'reports', rel)), content);
  }
  for (const [rel, content] of Object.entries(fx.dreamFiles)) {
    assert.equal(read(join(runDir, 'pending', 'darkfactory-dream', rel)), content);
  }

  for (const [rel, expected] of Object.entries(fx.unrelated)) {
    const path = join(fx.home, rel);
    assert.ok(existsSync(path), `protected path removed: ${rel}`);
    assert.equal(read(path), expected.content, `protected content changed: ${rel}`);
    assert.equal(statSync(path).mode & 0o777, expected.mode, `protected mode changed: ${rel}`);
  }
  assert.equal(existsSync(fx.hcLog), false);
  assert.equal(existsSync(fx.nodeLog), false);

  const manifestPath = join(runDir, 'manifest.json');
  const manifest = JSON.parse(read(manifestPath));
  assert.equal(manifest.schema, 'df-nightly-retirement.v1');
  assert.match(manifest.generated_at, /^\d{8}T\d{6}Z$/);
  assert.deepEqual([...manifest.units].sort(), [...RETIRED_UNITS].sort());
  assert.deepEqual([...manifest.archived_units].sort(), [...RETIRED_UNITS].sort());
  assert.deepEqual(manifest.masked_units, []);
  assert.deepEqual(manifest.pending, { reports: true, dream_state: true });
  assert.equal(manifest.checksums, 'SHA256SUMS');
  assert.equal(manifest.symlinks, 'SYMLINKS.txt');
  assert.deepEqual(manifest.sequence, [
    'backup_units', 'stop_schedulers', 'stop_services', 'archive_pending',
    'remove_fragments', 'daemon_reload', 'verify_absent',
  ]);
  for (const file of ['manifest.json', 'SHA256SUMS', 'SYMLINKS.txt']) {
    assert.equal(statSync(join(runDir, file)).mode & 0o077, 0, file);
  }
  const sums = read(join(runDir, 'SHA256SUMS')).trim().split('\n').map(line => {
    const match = line.match(/^([0-9a-f]{64})  (.+)$/);
    assert.ok(match, `malformed checksum line: ${line}`);
    return { hash: match[1], path: match[2] };
  });
  const expectedFiles = [...walkFiles(join(runDir, 'backup')), ...walkFiles(join(runDir, 'pending'))]
    .map(rel => {
      const prefix = existsSync(join(runDir, 'backup', rel)) ? 'backup' : 'pending';
      return `${prefix}/${rel}`;
    })
    .sort();
  assert.deepEqual(sums.map(row => row.path).sort(), expectedFiles);
  for (const row of sums) assert.equal(sha256(readFileSync(join(runDir, row.path))), row.hash, row.path);
  assert.match(read(join(runDir, 'SYMLINKS.txt')), /backup\/enablement\/timers\.target\.wants\/df-dream\.timer -> \/etc\/systemd\/user\/df-dream\.timer/);
});

test('retirement dry-run validates without mutating files or contacting systemd', t => {
  const fx = seedFixture(t);
  const result = runWrapper(fx, ['--retire', '--dry-run']);
  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stderr, '');
  const plan = JSON.parse(result.stdout);
  assert.equal(plan.schema, 'df-nightly-retirement.v1');
  assert.equal(plan.status, 'planned');
  assert.equal(plan.dry_run, true);
  assert.deepEqual([...plan.units].sort(), [...RETIRED_UNITS].sort());
  assert.deepEqual([...plan.present_units].sort(), [...RETIRED_UNITS].sort());
  assert.deepEqual(plan.masked_units, []);
  assert.deepEqual(plan.pending, { reports: true, dream_state: true });
  assert.equal(plan.archive_root, fx.archiveRoot);
  assert.equal(existsSync(fx.archiveRoot), false);
  assert.equal(logLines(fx).length, 0);
  for (const [name, content] of Object.entries(fx.legacyUnits)) {
    assert.equal(read(join(fx.unitDir, name)), content);
  }
  for (const [rel, content] of Object.entries(fx.reportsFiles)) {
    assert.equal(read(join(fx.reportsDir, rel)), content);
  }
  for (const [rel, content] of Object.entries(fx.dreamFiles)) {
    assert.equal(read(join(fx.dreamDir, rel)), content);
  }
  assert.equal(existsSync(fx.hcLog), false);
  assert.equal(existsSync(fx.nodeLog), false);
});

test('retirement is idempotent and works without pending evidence', t => {
  const fx = seedFixture(t);
  const first = retireSuccessfully(fx);
  const firstUnit = read(join(first.runDir, 'backup', 'units', 'df-dream.service'));
  writeFileSync(fx.logPath, '');
  const second = retireSuccessfully(fx);
  const dirs = runDirs(fx);
  assert.equal(dirs.length, 2);
  assert.notEqual(first.runDir, second.runDir);
  assert.equal(read(join(first.runDir, 'backup', 'units', 'df-dream.service')), firstUnit);
  const secondManifest = JSON.parse(read(join(second.runDir, 'manifest.json')));
  assert.deepEqual(secondManifest.archived_units, []);
  assert.deepEqual(secondManifest.pending, { reports: false, dream_state: false });
  const secondLog = logLines(fx);
  assert.equal(secondLog.some(line => /^--user (?:disable|stop)\b/.test(line)), false);
  assert.ok(secondLog.includes('--user daemon-reload'));
  assert.equal(existsSync(fx.hcLog), false);
  assert.equal(existsSync(fx.nodeLog), false);

  const bare = seedFixture(t, { withPending: false });
  const bareResult = runWrapper(bare, ['--retire']);
  assert.equal(bareResult.status, 0, bareResult.stderr);
  const barePayload = JSON.parse(bareResult.stdout);
  const bareManifest = JSON.parse(read(join(barePayload.archive, 'manifest.json')));
  assert.deepEqual(bareManifest.pending, { reports: false, dream_state: false });
  assert.deepEqual([...bareManifest.archived_units].sort(), [...RETIRED_UNITS].sort());
});

test('symlinked state, unit or archive paths fail closed before any mutation', t => {
  const fx = seedFixture(t);
  const outside = mkdtempSync(join(tmpdir(), 'df-nightly-outside-'));
  t.after(() => rmSync(outside, { recursive: true, force: true }));
  const sentinel = join(outside, 'secret.json');
  writeFileSync(sentinel, '{"preserve":true}\n');
  rmSync(fx.reportsDir, { recursive: true, force: true });
  symlinkSync(outside, fx.reportsDir);
  const result = runWrapper(fx, ['--retire']);
  assert.equal(result.status, 2);
  assert.match(result.stderr, /^evolution_deliver_unsafe_pending_reports\n$/);
  assert.equal(read(sentinel), '{"preserve":true}\n');
  assert.equal(logLines(fx).length, 0);
  assert.equal(existsSync(fx.archiveRoot), false);
  for (const name of RETIRED_UNITS) assert.ok(existsSync(join(fx.unitDir, name)), name);

  const unitBox = sandbox(t);
  const { configHome, stateHome } = unitBox;
  const systemdRoot = join(configHome, 'systemd');
  mkdirSync(stateHome, { recursive: true, mode: 0o700 });
  mkdirSync(systemdRoot, { recursive: true, mode: 0o700 });
  const outsideUnits = join(outside, 'units');
  mkdirSync(outsideUnits, { recursive: true, mode: 0o700 });
  writeFileSync(join(outsideUnits, 'df-dream.service'), 'outside unit\n');
  symlinkSync(outsideUnits, join(systemdRoot, 'user'));
  const unitResult = runWrapper(unitBox, ['--retire']);
  assert.deepEqual(logLines(unitBox), []);
  assert.equal(unitResult.status, 2);
  assert.match(unitResult.stderr, /^evolution_deliver_unsafe_unit_dir\n$/);
  assert.equal(read(join(outsideUnits, 'df-dream.service')), 'outside unit\n');
  assert.equal(existsSync(join(stateHome, 'darkfactory-nightly-retired')), false);
});

test('a manager stop failure aborts before reload while preserving backup evidence and pending state', t => {
  const fx = seedFixture(t);
  const result = runWrapper(fx, ['--retire'], { FAKE_FAIL_STOP: 'df-evolution-deliver.service', DF_RETIRE_DRAIN_SECONDS: '0' });
  assert.equal(result.status, 2);
  assert.ok(result.stderr.trimEnd().endsWith('evolution_deliver_stop_service_failed: df-evolution-deliver.service'), result.stderr);
  const log = logLines(fx);
  assert.equal(log.includes('--user daemon-reload'), false);
  const dirs = runDirs(fx);
  assert.equal(dirs.length, 1);
  const runDir = join(fx.archiveRoot, dirs[0]);
  assert.ok(existsSync(join(runDir, 'SHA256SUMS')));
  assert.equal(existsSync(join(runDir, 'manifest.json')), false);
  for (const [name, content] of Object.entries(fx.legacyUnits)) {
    assert.equal(read(join(runDir, 'backup', 'units', name)), content, name);
    assert.ok(existsSync(join(fx.unitDir, name)), `${name} remains in place`);
  }
  for (const [rel, content] of Object.entries(fx.reportsFiles)) {
    assert.equal(read(join(fx.reportsDir, rel)), content);
  }
  for (const [rel, content] of Object.entries(fx.dreamFiles)) {
    assert.equal(read(join(fx.dreamDir, rel)), content);
  }
  assert.equal(existsSync(fx.hcLog), false);
});

test('masked legacy units are preserved as masks and never unmasked or restarted', t => {
  const fx = seedFixture(t, { masked: ['df-dream.timer'] });
  const { runDir } = retireSuccessfully(fx);
  const maskPath = join(fx.unitDir, 'df-dream.timer');
  assert.ok(lstatSync(maskPath).isSymbolicLink());
  assert.equal(readlinkSync(maskPath), '/dev/null');
  const manifest = JSON.parse(read(join(runDir, 'manifest.json')));
  assert.deepEqual(manifest.masked_units, ['df-dream.timer']);
  assert.equal(manifest.archived_units.includes('df-dream.timer'), false);
  assert.equal(manifest.archived_units.includes('df-dream.service'), true);
  const log = logLines(fx);
  assert.equal(log.includes('--user disable --now df-dream.timer'), false);
  assert.ok(log.includes('--user disable --now df-evolution-deliver.timer'));
  assert.ok(log.includes('--user stop df-dream.service'));
});

test('fixture fake systemctl is invoked via /bin/bash without +x and without host PATH fallback', t => {
  const fx = seedFixture(t);
  assert.equal(statSync(fx.fakeScript).mode & 0o111, 0);
  assert.equal(fx.env.DF_SYSTEMCTL_SCRIPT, fx.fakeScript);
  assert.equal(fx.env.PATH, fx.binDir);
  assert.equal(existsSync(join(fx.binDir, 'systemctl')), false);
  const source = read(wrapperPath);
  assert.match(source, /DF_SYSTEMCTL_SCRIPT/);
  assert.match(source, /\/bin\/bash "\$systemctl_script"/);
  const { runDir } = retireSuccessfully(fx);
  assert.ok(existsSync(join(runDir, 'manifest.json')));
});

test('external dependent units and path/socket triggers fail closed before any mutation', t => {
  {
    const fx = seedFixture(t);
    writeFileSync(join(fx.unitDir, 'df-dream.path'), '[Path]\nPathChanged=/tmp/x\nUnit=df-dream.service\n', { mode: 0o600 });
    const result = runWrapper(fx, ['--retire']);
    assert.equal(result.status, 2);
    assert.equal(result.stderr, 'evolution_deliver_unexpected_dependent_unit: df-dream.path\n');
    assert.equal(existsSync(fx.archiveRoot), false);
    assert.equal(logLines(fx).some(line => /--user (?:disable|stop|daemon-reload)\b/.test(line)), false);
    for (const [name, content] of Object.entries(fx.legacyUnits)) {
      assert.equal(read(join(fx.unitDir, name)), content, name);
    }
    for (const [rel, content] of Object.entries(fx.reportsFiles)) {
      assert.equal(read(join(fx.reportsDir, rel)), content);
    }
  }
  {
    const fx = seedFixture(t);
    writeFileSync(join(fx.unitDir, 'external.service'), '[Unit]\nRequires=df-evolution-deliver.service\n', { mode: 0o600 });
    const result = runWrapper(fx, ['--retire']);
    assert.equal(result.status, 2);
    assert.equal(result.stderr, 'evolution_deliver_unexpected_dependent_unit: external.service\n');
    assert.equal(existsSync(fx.archiveRoot), false);
    assert.equal(logLines(fx).some(line => /--user (?:disable|stop|daemon-reload)\b/.test(line)), false);
  }
  for (const name of ['external.service', 'external.service.d/override.conf']) {
    const fx = sandbox(t);
    const linkedUnit = join(fx.home, 'external.service');
    const link = join(fx.unitDir, name);
    mkdirSync(dirname(link), { recursive: true, mode: 0o700 });
    writePrivate(linkedUnit, '[Unit]\nWants=df-dream.timer\n');
    symlinkSync(linkedUnit, link);
    const result = runWrapper(fx, ['--retire']);
    assert.equal(result.status, 2);
    assert.equal(result.stderr, `evolution_deliver_unexpected_dependent_unit: ${name}\n`);
    assert.equal(existsSync(fx.stateHome), false);
    assert.equal(logLines(fx).some(line => /--user (?:disable|stop|daemon-reload)\b/.test(line)), false);
  }
  for (const unit of RETIRED_UNITS) {
    const fx = seedFixture(t);
    const result = runWrapper(fx, ['--retire'], { FAKE_DEPENDENT_OF: unit, FAKE_EXTRA_DEPENDENT: 'external.service' });
    assert.equal(result.status, 2, unit);
    assert.equal(result.stderr, 'evolution_deliver_unexpected_dependent_unit: external.service\n');
    assert.ok(logLines(fx).includes(`--user list-dependencies --reverse --plain --no-legend -- ${unit}`));
    assert.equal(existsSync(fx.archiveRoot), false);
    assert.equal(logLines(fx).some(line => /--user (?:disable|stop|daemon-reload)\b/.test(line)), false);
  }
});

test('retirement archives and removes both *.wants and *.requires enablement links', t => {
  const fx = seedFixture(t);
  mkdirSync(join(fx.unitDir, 'multi-user.target.requires'), { recursive: true, mode: 0o700 });
  symlinkSync('/etc/systemd/user/df-dream.service', join(fx.unitDir, 'multi-user.target.requires', 'df-dream.service'));
  const { runDir } = retireSuccessfully(fx);
  assert.equal(lstatSync(join(fx.unitDir, 'multi-user.target.requires', 'df-dream.service'), { throwIfNoEntry: false }), undefined);
  const backup = join(runDir, 'backup', 'enablement', 'multi-user.target.requires', 'df-dream.service');
  assert.ok(lstatSync(backup).isSymbolicLink());
  assert.equal(readlinkSync(backup), '/etc/systemd/user/df-dream.service');
  assert.match(read(join(runDir, 'SYMLINKS.txt')), /backup\/enablement\/multi-user\.target\.requires\/df-dream\.service -> \/etc\/systemd\/user\/df-dream\.service/);
});

test('activating oneshots drain after both timers and before the first service stop', t => {
  const fx = seedFixture(t);
  for (const service of RETIRED_SERVICES) {
    writePrivate(join(fx.fakeState, 'active', service), 'activating');
    writePrivate(join(fx.fakeState, `drain.${service}`), '2');
  }
  const result = runWrapper(fx, ['--retire'], { DF_RETIRE_DRAIN_SECONDS: '08', DF_RETIRE_POLL_MS: '009' });
  assert.equal(result.status, 0, result.stderr);
  assert.ok(existsSync(join(JSON.parse(result.stdout).archive, 'manifest.json')));
  const log = logLines(fx);
  const lastDisable = log.findLastIndex(line => line.startsWith('--user disable --now '));
  const firstStop = log.findIndex(line => line.startsWith('--user stop '));
  assert.ok(lastDisable >= 0 && firstStop > lastDisable);
  for (const service of RETIRED_SERVICES) {
    const polls = log.slice(lastDisable + 1, firstStop).filter(line => line === `--user show --property=LoadState,ActiveState ${service}`);
    assert.equal(polls.length, 3, `two activating polls then inactive before stop: ${service}`);
    assert.equal(existsSync(join(fx.fakeState, `drain.${service}`)), false);
  }
});

test('drain timeout never stops either service or moves pending evidence', t => {
  for (const state of ['activating', 'reloading', 'active', 'deactivating']) {
    const fx = seedFixture(t);
    const service = 'df-evolution-deliver.service';
    writePrivate(join(fx.fakeState, 'active', service), state);
    writePrivate(join(fx.fakeState, `drain.${service}`), '2');
    const result = runWrapper(fx, ['--retire'], { DF_RETIRE_DRAIN_SECONDS: '0' });
    assert.equal(result.status, 2, state);
    assert.equal(result.stderr, 'evolution_deliver_drain_timeout\n');
    const log = logLines(fx);
    assert.equal(log.some(line => line.startsWith('--user stop ')), false);
    assert.equal(log.includes('--user daemon-reload'), false);
    assert.equal(read(join(fx.fakeState, 'active', service)), state);
    const dirs = runDirs(fx);
    assert.equal(dirs.length, 1);
    assert.equal(existsSync(join(fx.archiveRoot, dirs[0], 'manifest.json')), false);
    for (const [rel, content] of Object.entries(fx.reportsFiles)) {
      assert.equal(read(join(fx.reportsDir, rel)), content);
    }
    for (const [rel, content] of Object.entries(fx.dreamFiles)) {
      assert.equal(read(join(fx.dreamDir, rel)), content);
    }
    for (const [name, content] of Object.entries(fx.legacyUnits)) {
      assert.equal(read(join(fx.unitDir, name)), content, name);
    }
  }
});

test('retirement archives legacy HOME reports even when XDG_STATE_HOME is distinct', t => {
  const fx = seedFixture(t, { distinctState: true });
  const legacyFiles = {
    '20261221T020000Z/legacy-weekly-audit.json': '{"legacy":true}\n',
    '20261221T020000Z/legacy-dream.json': '{"legacy":"dream"}\n',
  };
  for (const [rel, content] of Object.entries(legacyFiles)) {
    writePrivate(join(fx.homeReportsDir, rel), content);
  }
  const { runDir } = retireSuccessfully(fx);
  assert.equal(existsSync(fx.reportsDir), false);
  assert.equal(existsSync(fx.homeReportsDir), false);
  for (const [rel, content] of Object.entries(fx.reportsFiles)) {
    assert.equal(read(join(runDir, 'pending', 'reports', rel)), content);
  }
  for (const [rel, content] of Object.entries(legacyFiles)) {
    assert.equal(read(join(runDir, 'pending', 'reports-home', rel)), content);
  }
  const manifest = JSON.parse(read(join(runDir, 'manifest.json')));
  assert.deepEqual(manifest.pending, { reports: true, dream_state: true });
});

test('failed services are drained, but missing state is not proof of inactivity', t => {
  const failed = seedFixture(t);
  writePrivate(join(failed.fakeState, 'active', 'df-dream.service'), 'failed');
  const result = runWrapper(failed, ['--retire'], { DF_RETIRE_DRAIN_SECONDS: '0' });
  assert.equal(result.status, 0, result.stderr);
  for (const [rc, reason] of [['0', 'show_empty'], ['76', 'show_failed']]) {
    const fx = seedFixture(t);
    const missing = runWrapper(fx, ['--retire'], { FAKE_ACTIVE_QUERY_EXIT: rc });
    assert.equal(missing.status, 2);
    assert.equal(missing.stderr, `evolution_deliver_${reason}: df-dream.service\n`);
    assert.equal(logLines(fx).some(line => line.startsWith('--user stop ')), false);
  }
});

test('retirement fails closed on manager transport errors and never writes a success manifest', t => {
  for (const [injection, reason] of [
    [{ FAKE_FAIL_SHOW_AFTER_RELOAD: 'LoadState' }, 'show_failed'],
    [{ FAKE_FAIL_SHOW_AFTER_RELOAD: 'LoadState,ActiveState' }, 'show_failed'],
    [{ FAKE_FAIL_SHOW_AFTER_RELOAD: 'UnitFileState' }, 'show_failed'],
    [{ FAKE_UNIT_FILE_STATE: 'enabled' }, 'unit_still_enabled'],
    [{ FAKE_FAIL_IS_ENABLED_AFTER_RELOAD: '78' }, 'is_enabled_failed'],
    [{ FAKE_FAIL_IS_ENABLED_AFTER_RELOAD: '1' }, 'is_enabled_failed'],
    [{ FAKE_FAIL_IS_ENABLED_AFTER_RELOAD: '1', FAKE_ENABLED_ERROR_OUTPUT: 'manager error' }, 'is_enabled_failed'],
  ]) {
    const fx = seedFixture(t);
    const result = runWrapper(fx, ['--retire'], injection);
    assert.equal(result.status, 2, JSON.stringify(injection));
    assert.ok(result.stderr.trimEnd().endsWith(`evolution_deliver_${reason}: df-dream.timer`), result.stderr);
    assert.ok(logLines(fx).includes('--user daemon-reload'));
    const dirs = runDirs(fx);
    assert.equal(dirs.length, 1);
    assert.equal(existsSync(join(fx.archiveRoot, dirs[0], 'manifest.json')), false);
  }
  {
    const fx = seedFixture(t);
    const result = runWrapper(fx, ['--retire'], { FAKE_FAIL_REACHABILITY: '1' });
    assert.equal(result.status, 2);
    assert.equal(result.stderr, 'evolution_deliver_manager_unreachable\n');
    assert.equal(existsSync(fx.archiveRoot), false);
    assert.equal(logLines(fx).some(line => /--user (?:disable|stop|daemon-reload|list-dependencies)\b/.test(line)), false);
    for (const [rel, content] of Object.entries(fx.reportsFiles)) {
      assert.equal(read(join(fx.reportsDir, rel)), content);
    }
  }
});

test('active masked legacy units fail closed before pending evidence is moved', t => {
  const fx = seedFixture(t, { masked: ['df-dream.service'] });
  writeFileSync(join(fx.fakeState, 'active', 'df-dream.service'), 'activating');
  const result = runWrapper(fx, ['--retire']);
  assert.equal(result.status, 2);
  assert.equal(result.stderr, 'evolution_deliver_unit_still_active: df-dream.service\n');
  assert.equal(logLines(fx).some(line => line.startsWith('--user stop ')), false);
  assert.equal(logLines(fx).includes('--user daemon-reload'), false);
  for (const [rel, content] of Object.entries(fx.reportsFiles)) {
    assert.equal(read(join(fx.reportsDir, rel)), content);
  }
  for (const [rel, content] of Object.entries(fx.dreamFiles)) {
    assert.equal(read(join(fx.dreamDir, rel)), content);
  }
  const dirs = runDirs(fx);
  assert.equal(dirs.length, 1);
  assert.equal(existsSync(join(fx.archiveRoot, dirs[0], 'manifest.json')), false);
});

test('JSON output safely escapes quote and backslash characters in paths', t => {
  const fx = seedFixture(t, { homePrefix: 'df "quote-\\-' });
  const { payload } = retireSuccessfully(fx);
  assert.equal(typeof payload.archive, 'string');
  assert.ok(payload.archive.startsWith(fx.home), payload.archive);
  assert.equal(dirname(payload.archive), fx.archiveRoot);
  const manifest = JSON.parse(read(join(payload.archive, 'manifest.json')));
  assert.equal(manifest.schema, 'df-nightly-retirement.v1');
});
