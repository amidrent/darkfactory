#!/usr/bin/env bash
# Operator interlock, not a deployer. See docs/private-control-plane.md.
# As in book-cutover.sh, use isolated stdlib parsers, never source private data.
set -euo pipefail
umask 077
here=$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]:-.}")" && pwd)
exec /usr/bin/python3 -I - "$here" "$@" <<'PY'
import configparser
import errno
import fcntl
import hashlib
import http.client
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import socket
import ssl
import stat
import subprocess
import sys
import time

HERE = Path(sys.argv[1])
UNITS = {'worker': 'df3-live-serve.service', 'hub': 'df-tailnet-relay.service'}
LOCAL = '127.0.0.1:7313'
RELAY = '127.0.0.1:17314'
DAL = '/.well-known/assetlinks.json'
STATE = '/api/state?mode=live'
WRITE = '/api/request?mode=live'
FORWARD = ('preflight', 'worker', 'relay', 'mapping', 'probe', 'phone')
ROLLBACK = ('rollback-start', 'close-relay', 'unmap', 'restore')
CHECKLIST = ('physical-owner-usb', 'toolbar-free-cold', 'toolbar-free-warm', 'deep-link-back',
             'theme-talkback-keyboard', 'protected-read-action', 'loss-no-cached-data', 'rejoin', 'custom-tab-fallback')


def require(ok, code):
    if not ok:
        sys.exit('CONTROL_PLANE: ' + code)


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


def decode(raw):
    def unique(pairs):
        obj = dict(pairs)
        require(len(obj) == len(pairs), 'DUPLICATE_KEY')
        return obj
    return json.loads(raw, object_pairs_hook=unique)


def private(path, directory=False):
    st = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True) == path and st.st_uid == os.geteuid() and
            not any(os.path.lexists(p/'.git') for p in path.parents) and
            (st.st_mode == stat.S_IFDIR | 0o700 if directory else
             st.st_mode == stat.S_IFREG | 0o600 and st.st_nlink == 1 and 0 < st.st_size <= 4 << 20), 'PRIVATE_FILE')
    if not directory:
        with open(path, 'rb', opener=lambda p, f: os.open(p, f | os.O_NOFOLLOW | os.O_NONBLOCK)) as stream:
            require(os.path.samestat(st, os.fstat(stream.fileno())), 'FILE_CHANGED')
            data = stream.read(st.st_size + 1)
            require(len(data) == st.st_size, 'FILE_CHANGED')
            return data


def run(*cmd, data=None):
    result = subprocess.run(cmd, input=data or b'', capture_output=True, timeout=35, env=dict(os.environ, LC_ALL='C'))
    require(result.returncode == 0, 'COMMAND_FAILED')
    return result.stdout


def units():
    files = {role: HERE/'systemd'/name for role, name in UNITS.items()}
    for role, path in files.items():
        cfg = configparser.ConfigParser(interpolation=None, delimiters=('=',))
        cfg.optionxform = str
        cfg.read_string(path.read_text())
        svc = cfg['Service']
        expected = ('%h/.local/bin/df3 serve --book %h/.local/state/df3-live/book.db --addr ' + LOCAL +
                    ' --write --meter-keys-file %h/.config/df3/meter-keys.json --tailnet-config %h/.config/darkfactory/tailnet-worker.json'
                    if role == 'worker' else '%h/.local/bin/dfc tailnet-relay --config %h/.config/darkfactory/tailnet-relay.json')
        allowed = {'Type', 'UMask', 'NoNewPrivileges', 'ExecStart', 'Restart', 'RestartSec', 'TimeoutStopSec'}
        if role == 'worker':
            allowed.update(('Environment', 'EnvironmentFile', 'KillMode', 'StandardOutput', 'StandardError'))
            require(svc.get('EnvironmentFile') == '%h/.local/state/df3-live/serve.env', 'UNIT')
        require(set(svc) == allowed and svc.get('UMask') == '0077' and svc.get('NoNewPrivileges') == 'true' and
                svc.get('ExecStart') == expected and svc.get('Type') == 'simple', 'UNIT')
    return {k: sha(p.read_bytes()) for k, p in files.items()}


def tail_ip(value):
    ip = ipaddress.ip_address(value)
    # Same RFC 6598 and Tailscale ULA allocations as api.tailnetIP.
    prefix = ipaddress.ip_network((bytes([100, 64, 0, 0]), 10)) if ip.version == 4 else ipaddress.ip_network('fd7a:115c:a1e0::/48')
    require(ip in prefix and str(ip) == value and '%' not in value, 'NODE_PIN')
    return ip


def endpoint(ip):
    return ('[' + ip + ']' if ':' in ip else ip) + ':7313'


def https(host, ip):
    # No redirect handler, HTTP proxy, cookie store, identity header or write retry.
    conn = http.client.HTTPSConnection(host, timeout=15, context=ssl.create_default_context())
    conn._create_connection = lambda addr, timeout, source: socket.create_connection((ip, 443), timeout)
    return conn


def fetch(conn, method, path, body=None, headers=None, *, old_service=False):
    try:
        conn.request(method, path, body, {'Connection': 'close', **(headers or {})})
        response = conn.getresponse()
        selected = {}
        for key, value in response.getheaders():
            key = key.lower()
            # Compare all end-to-end DAL headers, not a subset that might hide
            # a change in policy. The unrelated coach has its own HTTP policy.
            if old_service or key in ('date', 'connection', 'keep-alive'):
                continue
            require(key not in ('location', 'set-cookie') and not key.startswith('access-control-'), 'UNSAFE_HEADER')
            require(key not in selected, 'DUPLICATE_HEADER')
            selected[key] = value
        # HTTPResponse.read() silently discards an illegal HEAD body.
        raw = response.fp.read(1) if method == 'HEAD' else response.read((32 << 20) + 1)
        require(len(raw) <= 32 << 20, 'OVERSIZE')
        return response.status, selected, raw
    finally:
        conn.close()


def no_client_cert(cfg):
    # A timeout, bad server certificate or unreachable listener is NOT mTLS evidence.
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_3
    ctx.verify_flags |= ssl.VERIFY_X509_PARTIAL_CHAIN
    ctx.load_verify_locations(cadata=private(Path(cfg['peer_cert_files'][0])).decode())
    ip = cfg['worker_addr'].rsplit(':', 1)[0].strip('[]')
    with socket.create_connection((ip, 7313), 6, (cfg['hub_ip'], 0)) as sock:
        with ctx.wrap_socket(sock, server_hostname=ip) as tls:
            try:
                tls.sendall(b'GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n')
                tls.recv(1)
            except ssl.SSLError as err:
                if err.reason == 'TLSV13_ALERT_CERTIFICATE_REQUIRED':
                    return 'certificate-required'
    require(False, 'DIRECT_WORKER')


def observe(role, active):
    # Runs as the service user on the respective node. Never export key bytes,
    # request headers, owner logins or response bodies, even on failure.
    worker = role == 'worker'
    config = 'tailnet-worker.json' if worker else 'tailnet-relay.json'
    raw = private(Path.home()/'.config/darkfactory'/config)
    cfg = decode(raw)
    node = decode(run('/usr/bin/tailscale', 'status', '--json'))
    local = cfg['worker_addr'].rsplit(':', 1)[0].strip('[]') if worker else cfg['hub_ip']
    host = node['Self']['DNSName'].removesuffix('.')
    require(node['BackendState'] == 'Running' and local in node['Self']['TailscaleIPs'] and
            host in node['CertDomains'], 'TAILNET_HTTPS')
    def leaf(path):
        return sha(ssl.PEM_cert_to_DER_cert(private(Path(path)).decode()))
    pins = dict(config=sha(raw), id=node['Self']['ID'], host=host, ip=local, origin=cfg['origin'],
                owner=sha(cfg['owner_login'].encode()), hub_ip=cfg['hub_ip'], worker_addr=cfg['worker_addr'],
                leaf=leaf(cfg['cert_file']), peer=leaf(cfg['peer_cert_files'][0]))
    if worker:
        pins['dal'] = sha(private(Path(cfg['asset_links_file'])))
    else:
        service = Path('/sys/fs/cgroup/system.slice/tailscaled.service')
        procs = [Path('/proc')/pid for pid in (service/'cgroup.procs').read_text().split()]
        require(any((p/'comm').read_text().strip() == 'tailscaled' and p.stat().st_uid == cfg['serve_uid'] for p in procs) and
                cfg['serve_replaces_identity'] is True and cfg['listen'] == RELAY, 'SERVE_ISOLATION')
        pins['serve_uid'] = cfg['serve_uid']
    props = dict(line.split('=', 1) for line in run('/usr/bin/systemctl', '--user', 'show', UNITS[role],
                 '--property=ActiveState,MainPID,FragmentPath,DropInPaths,NeedDaemonReload').decode().splitlines())
    pid = int(props['MainPID'])
    require(not props['DropInPaths'] and props['NeedDaemonReload'] == 'no' and
            (pid > 0 and props['ActiveState'] == 'active' or not worker and pid == 0 and props['ActiveState'] == 'inactive'), 'SERVICE')
    ports, old = [], []
    for row in run('/usr/bin/ss', '-Hlnpt').decode().splitlines():
        addr = row.split()[3]
        port = addr.rsplit(':', 1)[-1]
        if port == ('7313' if worker else '17314'):
            require(pid and re.findall(r'pid=(\d+),', row) == [str(pid)], 'PORT_OWNER')
            ports.append(addr)
        if port == '443':
            old.append(' '.join(row.split()[3:]))
    serve = decode(run('/usr/bin/tailscale', 'serve', 'status', '--json'))
    require(serve is None or isinstance(serve, dict), 'SERVE_STATUS')
    state = dict(pins=pins, unit=sha(Path(props['FragmentPath']).read_bytes()), ports=sorted(ports),
                 https=sorted(old), serve=serve or {}, binary='')
    if pid:
        with open('/proc/%d/exe' % pid, 'rb') as binary:
            state['binary'] = hashlib.file_digest(binary, 'sha256').hexdigest()
    if worker:
        def loop(path, headers=None):
            return fetch(http.client.HTTPConnection(LOCAL, timeout=6), 'GET', path, headers=headers)
        require(loop('/healthz')[0] == 200 and loop('/')[0] == 200, 'LOCAL_PROFILE')
        for header in ({'Tailscale-User-Login': cfg['owner_login']}, {'Host': cfg['origin'].removeprefix('https://')}):
            code, _, body = loop(STATE, header)
            require(code == 403 and not body, 'LOCAL_PROFILE')
        code, _, data = loop('/manifest.webmanifest')
        require(code == 200 and data, 'LOCAL_MANIFEST')
        state['manifest'] = sha(data)
        code, _, data = fetch(https(host, local), 'GET', '/', old_service=True)
        require(code == 200 and data, 'OLD_SERVICE')
        state['coach'] = sha(data)
    else:
        if active:
            state['direct_worker'] = no_client_cert(cfg)
        if pid:
            with socket.create_connection(('127.0.0.1', 17314), 5) as sock:
                try:
                    sock.sendall(('GET ' + DAL + ' HTTP/1.1\r\nHost: ' + host + '\r\n\r\n').encode())
                    require(not sock.recv(1), 'DIRECT_RELAY')
                except ConnectionResetError:
                    pass
            state['direct_relay'] = 'closed'
    return state


def serve_routes(status, host, mapped):
    # Only the new top-level HTTPS mapping may differ. Do not flatten nested
    # foreground sessions, path-specific handlers, raw TCP or Funnel into it.
    require(set(status) <= {'TCP', 'Web', 'AllowFunnel'} and
            all(v is False for v in status.get('AllowFunnel', {}).values()), 'FUNNEL')
    tcp, web = dict(status.get('TCP', {})), dict(status.get('Web', {}))
    key = host + ':443'
    if mapped:
        require(tcp.pop('443', None) == {'HTTPS': True} and
                web.pop(key, None) == {'Handlers': {'/': {'Proxy': 'http://' + RELAY}}}, 'HUB_MAPPING')
    require('443' not in tcp and not any(k.endswith(':443') for k in web), 'HUB_COLLISION')
    return tcp, web


def validate_plan(plan):
    w, h = plan['before']['worker'], plan['before']['hub']
    wp, hp = w['pins'], h['pins']
    hub, worker = tail_ip(hp['ip']), tail_ip(wp['ip'])
    require(hub != worker and hub.version == worker.version and hp['id'] and wp['id'] and hp['id'] != wp['id'] and
            hp['host'] != wp['host'] and all(re.fullmatch(r'[a-z0-9-]+(?:\.[a-z0-9-]+)+', p['host']) for p in (hp, wp)), 'NODE_PIN')
    for p in (wp, hp):
        require(p['origin'] == 'https://' + hp['host'] and p['hub_ip'] == str(hub) and
                p['worker_addr'] == endpoint(str(worker)) and p['owner'] == hp['owner'], 'ROUTE_PIN')
    require(wp['leaf'] != hp['leaf'] and wp['leaf'] == hp['peer'] and hp['leaf'] == wp['peer'] and
            type(hp['serve_uid']) is int and hp['serve_uid'] >= 0, 'PEER_PIN')
    require(re.fullmatch('[0-9a-f]{40}', plan['revision']) and all(re.fullmatch('[0-9a-f]{64}', value) for value in
            (hp['config'], wp['config'], hp['owner'], wp['leaf'], hp['leaf'], wp['dal'], w['coach'], w['manifest'],
             w['binary'], w['unit'], plan['binary'], plan['manifest'], plan['policy'], plan['release'])), 'APPROVAL_PIN')
    require(not h['https'] and h['ports'] == [] and not h['binary'] and w['ports'] == [LOCAL], 'PORT_COLLISION')
    require(w['https'] or '443' in w['serve'].get('TCP', {}), 'WORKER_443')
    require(re.fullmatch(r'[a-z0-9-]+(?:\.[a-z0-9-]+)+', plan['control']) and
            plan['control'] not in (wp['host'], hp['host']), 'OUTSIDE_CONTROL')
    serve_routes(h['serve'], hp['host'], False)
    for old in (h['serve'], w['serve']):
        require(not {'17314', '7313'}.intersection(old.get('TCP', {})) and
                not re.search(r':(?:17314|7313)\b', json.dumps(old)), 'OLD_ROUTE')


def check_stage(plan, hashes, name, current, start):
    w, h = current['worker'], current['hub']
    bw, bh = plan['before']['worker'], plan['before']['hub']
    require(w['pins'] == bw['pins'] and h['pins'] == bh['pins'], 'PIN_DRIFT')
    require(w['https'] == bw['https'] and w['serve'] == bw['serve'] and w['coach'] == bw['coach'], 'WORKER_443')
    require(not h['https'], 'HUB_COLLISION')
    # Tailscale Serve terminates in userspace. There is no hub kernel :443 listener.
    worker = name not in ('preflight', 'restore')
    relay = name in ('relay', 'mapping', 'probe', 'phone')
    mapped = name in ('mapping', 'probe', 'phone')
    if name in ROLLBACK:
        # Freeze the observed starting point. Even on a partial deployment, a
        # step cannot remove the mapping/listener before its predecessor.
        worker = name != 'restore' and start['worker']['ports'] != [LOCAL]
        relay = name == 'rollback-start' and bool(start['hub']['ports'])
        mapped = name in ('rollback-start', 'close-relay') and '443' in start['hub']['serve'].get('TCP', {})
        require(worker or not (relay or mapped), 'ROLLBACK_ORDER')
    host = h['pins']['host']
    require(serve_routes(h['serve'], host, mapped) == serve_routes(bh['serve'], host, False), 'OLD_ROUTE')
    require(sorted(w['ports']) == sorted([LOCAL] + ([w['pins']['worker_addr']] if worker else [])) and
            h['ports'] == ([RELAY] if relay else []), 'BIND_OR_ORDER')
    require(w['unit'] == (hashes['worker'] if worker else bw['unit']) and h['unit'] == hashes['hub'] and
            w['binary'] == (plan['binary'] if worker else bw['binary']) and
            h['binary'] == (plan['binary'] if relay else ''), 'SERVICE_DRIFT')
    require(w['manifest'] == (plan['manifest'] if worker else bw['manifest']), 'WEB_MANIFEST')
    if worker and name in FORWARD:
        require(w.get('owner_tcp') == 'denied', 'WORKER_ACL')
        require(h.get('direct_worker') == 'certificate-required', 'DIRECT_WORKER')
    if relay:
        require(h.get('direct_relay') == 'closed', 'DIRECT_RELAY')


def signing(plan, raw):
    require(sha(raw) == plan['release'], 'RELEASE_PIN')
    receipt = re.fullmatch(r'VERIFIED versionName=0\.3\.5 versionCode=3005 bytes=([1-9]\d*) apk_sha256=([0-9A-F]{64}) '
                           r'cert_der_sha256=((?:[0-9A-F]{2}:){31}[0-9A-F]{2}) schemes=v2(?:\+v3)?\n?', raw.decode())
    require(receipt and int(receipt[1]) <= 64 << 20 and receipt[3].replace(':', '') != receipt[2], 'RELEASE_CERT')
    return receipt[2], receipt[3]


def dal(plan, cert, get, head):
    code, headers, body = get
    require(code == head[0] == 200 and not head[2] and headers == head[1] and 0 < len(body) <= 65536 and
            headers.get('content-type') == 'application/json' and headers.get('content-length') == str(len(body)) and
            headers.get('x-content-type-options') == 'nosniff' and 'content-encoding' not in headers and
            'transfer-encoding' not in headers and sha(body) == plan['before']['worker']['pins']['dal'], 'DAL_HTTP')
    statement(plan, cert, body)


def statement(plan, cert, body):
    statements = decode(body)
    app = plan['app_id']
    require(re.fullmatch(r'[A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z][A-Za-z0-9_]*)+', app) and
            not re.search(r'l1test|\.invalid|-l1', app, re.I) and
            isinstance(statements, list) and len(statements) == 1, 'DAL_CERT')
    fingerprints = statements[0].get('target', {}).get('sha256_cert_fingerprints', [])
    require(len(fingerprints) == 1 and fingerprints[0].upper() == cert and
            statements == [{'relation': ['delegate_permission/common.handle_all_urls'], 'target': {
                'namespace': 'android_app', 'package_name': app, 'sha256_cert_fingerprints': fingerprints}}], 'DAL_CERT')


def probe(plan, cert, request, intent):
    origin = plan['before']['hub']['pins']['origin']
    dal(plan, cert, request('GET', DAL), request('HEAD', DAL))
    for method, path in [('GET', DAL + s) for s in ('/', '?', '?v=1', '.bak')] + [
            ('GET', '/.well-known/%61ssetlinks.json'), ('POST', DAL), ('GET', '/healthz'), ('GET', '/miniapp/')]:
        code, _, data = request(method, path)
        require(code in (403, 404) and not data, 'ROUTE_DENIAL')
    code, headers, shell = request('GET', '/')
    require(code == 200 and headers.get('cache-control') == 'no-store' and headers.get('x-frame-options') == 'DENY'
            and b'<html' in shell.lower(), 'OWNER_SHELL')
    code, _, manifest = request('GET', '/manifest.webmanifest')
    require(code == 200 and sha(manifest) == plan['manifest'], 'WEB_MANIFEST')
    action = plan['request']
    require(set(action) == {'Project', 'Text', 'Outcome'} and all(isinstance(s, str) and s.strip() for s in action.values()) and
            len(action['Text']) <= 90 and '\n' not in action['Text'], 'ACTION')
    def reads():
        code, headers, data = request('GET', STATE)
        require(code == 200 and headers.get('content-type') == 'application/json' and
                headers.get('cache-control') == 'no-store' and headers.get('x-frame-options') == 'DENY', 'OWNER_READ')
        state = decode(data)
        require(state['Writable'] is True and state['Demo'] is False and action['Project'] in state['Projects'], 'OWNER_READ')
        return [key for key, row in state.get('Requests', {}).items() if row['Project'] == action['Project'] and
                row['Title'] == action['Text'] and row['Outcome'] == action['Outcome']]
    require(not reads(), 'ACTION_REPLAY')
    payload = json.dumps(action).encode()
    require(len(payload) <= 65536, 'ACTION')
    headers = {'Content-Type': 'application/json', 'Sec-Fetch-Site': 'same-origin', 'Origin': origin}
    intent()  # before even the negative writes: a broken guard might commit one
    wrong = 'https://' + plan['before']['worker']['pins']['host']
    for key, bad in (('Origin', None), ('Origin', wrong), ('Origin', 'null'), ('Sec-Fetch-Site', 'cross-site'),
                     ('Sec-Fetch-Site', None), ('Content-Type', 'text/plain')):
        test = {**headers, key: bad}
        code, _, data = request('POST', WRITE, payload, {k: v for k, v in test.items() if v})
        require(code == 403 and not data, 'CSRF')
    require(not reads(), 'DENIED_WRITE')
    code, _, body = request('POST', WRITE, payload, headers)
    require(code == 204 and not body and len(reads()) == 1, 'OWNER_WRITE')


def device(plan, apk, cert, proof):
    host = plan['before']['hub']['pins']['host']
    app = plan['app_id']
    require(proof['usb'] == 'device' and proof['qemu'] in ('', '0') and proof['boot_qemu'] in ('', '0') and
            proof['apk'].upper() == apk, 'PHYSICAL_DEVICE')
    lines = [s.strip() for s in proof['links'].splitlines() if s.strip()]
    require(lines and lines[0] == app + ':' and 'Signatures: [' + cert + ']' in lines and
            'Domain verification state:' in lines and lines[lines.index('Domain verification state:') + 1:] ==
            [host + ': verified'], 'APP_LINKS')
    require(proof['checks'] == list(CHECKLIST), 'PHONE_CHECKLIST')


def tcp_denied(ip, port):
    # Only the exact approved destination. No credentials, HTTP or proxy.
    try:
        with socket.create_connection((str(tail_ip(ip)), port), 6):
            return False
    except OSError as err:
        return isinstance(err, TimeoutError) or err.errno in (errno.EHOSTUNREACH, errno.ENETUNREACH, errno.ECONNREFUSED)


def outside(challenge):
    require(not any(n == 'tailscale0' for _, n in socket.if_nameindex()) and
            socket.getaddrinfo(challenge['control'], 443), 'OUTSIDE_CONTROL')
    try:
        socket.getaddrinfo(challenge['host'], 443)
    except socket.gaierror as err:
        if err.errno == socket.EAI_NONAME and tcp_denied(challenge['ip'], 443):
            return dict(challenge, dns='nxdomain', tcp='denied')
    require(False, 'OFF_TAILNET')


def confirm(message):
    with open('/dev/tty', 'w') as prompt, open('/dev/tty') as tty:
        print(message, '[type yes] ', end='', file=prompt, flush=True)
        require(tty.readline() == 'yes\n', 'NOT_CONFIRMED')


def publish(path, raw):
    with path.open('xb') as f:
        f.write(raw)
        f.flush()
        os.fsync(f.fileno())
    fd = os.open(path.parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


class Live:
    def __init__(self, root, plan):
        self.root, self.plan = root, plan
        self.hub = plan['before']['hub']['pins']
        self.script = (HERE/'control-plane.sh').read_bytes()

    def snapshot(self, name):
        if name not in ('preflight', 'probe', 'phone', 'rollback-start'):
            confirm('Complete ONLY the runbook step: ' + name + '. Check now?')
        nodes = {}
        for role in UNITS:
            ip = self.plan['before'][role]['pins']['ip']
            user = self.plan['users'][role]
            require(re.fullmatch('[a-z_][a-z0-9_-]*', user), 'SSH_USER')
            args = ['-o' + opt for opt in ('BatchMode=yes', 'StrictHostKeyChecking=yes', 'GlobalKnownHostsFile=/dev/null',
                    'UserKnownHostsFile=' + str(self.root/'known_hosts'), 'ConnectTimeout=8', 'ClearAllForwardings=yes')]
            test = 'mtls' if role == 'hub' and name in FORWARD[1:] else 'local'
            nodes[role] = decode(run('/usr/bin/ssh', '-F', '/dev/null', *args, '-l', user, ip,
                                     '/usr/bin/bash', '-s', '--', '--inspect', role, test,
                                     data=self.script))
        if name in FORWARD[1:]:
            require(tcp_denied(self.plan['before']['worker']['pins']['ip'], 7313), 'WORKER_ACL')
            nodes['worker']['owner_tcp'] = 'denied'
        return nodes

    def request(self, method, path, body=None, headers=None):
        return fetch(https(self.hub['host'], self.hub['ip']), method, path, body, headers)

    def intent(self):
        confirm('Authorize CSRF denial checks and exactly one approved owner request? Never replay after uncertainty.')
        publish(self.root/'write.intent', self.plan['revision'].encode())

    def external(self, challenge):
        publish(self.root/'challenge.json', json.dumps(challenge).encode())
        confirm('Run --outside on the independent off-tailnet observer. Imported outside.json?')
        raw = private(self.root/'outside.json')
        self.outside_hash = sha(raw)
        return decode(raw)

    def handset(self):
        confirm('Install the approved APK on the physical owner phone and re-verify App Links per runbook. Ready?')
        def adb(*args):
            return run('adb', '-d', *args).decode().strip()
        app = self.plan['app_id']
        path = adb('shell', 'pm', 'path', app).removeprefix('package:')
        require(re.fullmatch(r'/data/app/[A-Za-z0-9_~=+./-]+/base\.apk', path) and '..' not in path, 'INSTALLED_APK')
        proof = dict(usb=adb('get-state'), qemu=adb('shell', 'getprop', 'ro.kernel.qemu'),
                     boot_qemu=adb('shell', 'getprop', 'ro.boot.qemu'), apk=adb('shell', 'sha256sum', path).split()[0],
                     links=adb('shell', 'pm', 'get-app-links', app), checks=[])
        for item in CHECKLIST:
            confirm('Witnessed and privately recorded: ' + item + '?')
            proof['checks'].append(item)
        self.device_hash = sha(private(self.root/'phone.evidence'))
        return proof


class Offline:
    # No subprocess, sockets, adb, tty or live receipts. Consume every observation
    # and the exact HTTP sequence, not a dictionary of self-reported pass flags.
    def __init__(self, case):
        self.case = case

    def snapshot(self, name):
        entry = self.case['stages'].pop(0)
        require(entry['name'] == name, 'STAGE_ORDER')
        return entry

    def request(self, method, path, body=None, headers=None):
        entry = self.case['http'].pop(0)
        require(entry['method'] == method and entry['path'] == path and entry.get('headers') == headers and
                entry.get('body') == (decode(body) if body else None), 'HTTP_SEQUENCE')
        return entry['status'], entry.get('response_headers', {}), entry.get('response', '').encode()

    def intent(self):
        require(self.case.get('intent') is None, 'ACTION_REPLAY')
        self.case['intent'] = True

    def external(self, challenge):
        return self.case['outside']

    def handset(self):
        return self.case['device']


def gate(plan, hashes, source, rollback, receipt, approved_dal, nonce):
    validate_plan(plan)
    if not rollback:
        apk, cert = signing(plan, receipt)
        require(sha(approved_dal) == plan['before']['worker']['pins']['dal'], 'DAL_PIN')
        statement(plan, cert, approved_dal)
    start = None
    for name in ROLLBACK if rollback else FORWARD:
        if name == 'phone':
            device(plan, apk, cert, source.handset())
        current = source.snapshot(name)
        if name == 'rollback-start':
            start = current
        check_stage(plan, hashes, name, current, start)
        if name == 'mapping':
            hub = plan['before']['hub']['pins']
            challenge = dict(host=hub['host'], ip=hub['ip'], control=plan['control'], nonce=nonce)
            require(source.external(challenge) == dict(challenge, dns='nxdomain', tcp='denied'), 'OFF_TAILNET')
        if name == 'probe':
            probe(plan, cert, source.request, source.intent)
        print('OFFLINE case:' if isinstance(source, Offline) else 'checked:', name, flush=True)


def main(args):
    if len(args) in (2, 3) and args[0] == '--inspect' and args[1] in UNITS:
        require(not sys.stdout.isatty() and args[2:] in ([], ['local'], ['mtls']), 'PRIVATE_OUTPUT')
        print(json.dumps(observe(args[1], args[2:] == ['mtls']), sort_keys=True))
        return
    if len(args) == 2 and args[0] == '--outside':
        require(not sys.stdout.isatty(), 'PRIVATE_OUTPUT')
        print(json.dumps(outside(decode(private(Path(args[1]))))))
        return
    hashes = units()
    if args == ['--self-test']:
        require(serve_routes({'TCP': {'443': {'HTTPS': True}}, 'Web': {'hub.example.test:443': {
            'Handlers': {'/': {'Proxy': 'http://' + RELAY}}}}}, 'hub.example.test', True) == ({}, {}), 'MAPPING')
        print('OFFLINE self-test: units and mapping only; NOT LIVE')
        return
    if len(args) == 2 and args[0] == '--offline':
        case = decode(private(Path(args[1])))
        require(case['mode'] in ('forward', 'rollback'), 'MODE')
        gate(case['plan'], hashes, Offline(case), case['mode'] == 'rollback', case.get('receipt', '').encode(),
             case.get('approved_dal', '').encode(), 'fixture')
        require(not case['stages'] and not case.get('http'), 'EXTRA_EVIDENCE')
        print('OFFLINE: synthetic evidence only; NOT LIVE')
        return
    require(len(args) == 3 and args[0] in ('--live', '--rollback'), 'USE_RUNBOOK')
    root = Path(args[1])
    private(root, directory=True)
    fd = os.open(root, os.O_DIRECTORY | os.O_NOFOLLOW)
    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    raw = private(root/'plan.json')
    require(sha(raw) == args[2], 'PLAN_PIN')
    plan = decode(raw)
    require(re.fullmatch(r'/[A-Za-z0-9_./-]+', str(root)) and sha(private(root/'known_hosts')) == plan['known_hosts'], 'HOST_KEYS')
    rollback = args[0] == '--rollback'
    receipt = approved_dal = b''
    if not rollback:
        require(sha(private(root/'policy')) == plan['policy'] and not any(os.path.lexists(root/name) for name in
                ('write.intent', 'challenge.json', 'outside.json', 'phone.evidence', 'observations.json', 'rollback.json')), 'POLICY_OR_REPLAY')
        require(run('/usr/bin/git', '-C', HERE, 'rev-parse', 'HEAD').decode().strip() == plan['revision'] and
                not run('/usr/bin/git', '-C', HERE, 'status', '--porcelain'), 'REVISION')
        receipt, approved_dal = private(root/'release.txt'), private(root/'assetlinks.json')
        status = decode(run('/usr/bin/tailscale', 'status', '--json'))
        owner = status['User'][str(status['Self']['UserID'])]['LoginName']
        require(status['BackendState'] == 'Running' and sha(owner.encode()) == plan['before']['hub']['pins']['owner'], 'OWNER')
        run('/usr/bin/systemd-analyze', '--user', 'verify', *(HERE/'systemd'/name for name in UNITS.values()))
        confirm('Reviewed pinned ACL, HTTPS, identity replacement, service isolation, fallback and D-116 authorization?')
    source = Live(root, plan)
    gate(plan, hashes, source, rollback, receipt, approved_dal, secrets.token_hex(16))
    record = dict(plan=args[2], revision=plan['revision'], observed_at_ms=time.time_ns() // 1_000_000,
                  steps=ROLLBACK if rollback else FORWARD)
    if not rollback:
        record.update(phone_evidence=source.device_hash, outside=source.outside_hash)
    publish(root/('rollback.json' if rollback else 'observations.json'), json.dumps(record).encode())
    print('Observed rollback' if rollback else 'Observed live checks; archive independent physical evidence for D-118', args[2])


try:
    main(sys.argv[2:])
except Exception:
    # Do not leak exception text: it can contain headers, identities, URLs or file paths.
    sys.exit('CONTROL_PLANE: INVALID_OR_UNAVAILABLE; stop, reconcile writes, follow rollback runbook')
PY
