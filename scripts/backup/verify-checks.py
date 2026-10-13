#!/usr/bin/env python3
"""The checks of scripts/backup/verify-backup-set.sh that are logic rather than docker.

    verify-checks.py schema ARCHIVE RESTORED  the restored schema equals the archive's, up to two deparse forms
    verify-checks.py readyz API NETWORKS      poll the api container's /readyz and judge the answer
    verify-checks.py balances API LEDGER      the api's balances equal the ledger (key in BACKUP_VERIFY_KEY)
    verify-checks.py changed BEFORE AFTER     restore-contract lines that moved: task_health, or an empty catalog
    verify-checks.py selftest                 every check refuses a broken input

Each check prints one line and exits 1 when it fails.
"""
import io
import json
import os
import re
import subprocess
import sys
import tempfile
import time
from decimal import Decimal

ITEM = r"'[^']*'::character varying"
ANY_ARRAY = re.compile(r"\(ARRAY\[(" + ITEM + r"(?:, " + ITEM + r")*)\]\)::text\[\]")
# Random per dump, comment rules, and the closing comment, whichever object happens to come last.
NOISE = re.compile(r'^(\\(restrict|unrestrict) .*|--|-- PostgreSQL database dump complete|)$')
QUIET_TABLES = {'task_health'}
# The api seeds its reference catalog on every start; only a database that never booted lacks it.
SEED_TABLES = {'coins', 'chains', 'blockchains', 'tokens'}
READYZ_TIMEOUT = 120


def rewrite(text):
    """`col IN (...)` on varchar deparses with the array cast whole; once restored, with the cast per element."""
    return ANY_ARRAY.sub(lambda m: 'ARRAY[' + ', '.join(
        f'({item})::text' for item in re.findall(ITEM, m.group(1))) + ']', text)


def or_flattened(a, b):
    """A trigger WHEN of left-nested ORs restores flattened: one predicate when OR is its only operator."""
    if any(op in line for line in (a, b) for op in (' AND ', ' NOT ')):
        return False
    return a.replace('(', '').replace(')', '') == b.replace('(', '').replace(')', '')


def objects(text):
    """The dump's lines per object, keyed by its `-- Name:` comment; order-free, as statistics reorder the TOC."""
    found, key, lines = {}, 'preamble', []
    for line in text.splitlines():
        if line.startswith('-- Name: '):
            found.setdefault(key, []).append(lines)
            key, lines = line[len('-- Name: '):], []
        elif not NOISE.match(line):
            lines.append(line)
    found.setdefault(key, []).append(lines)
    return found


def compare_schema(archive, restored):
    a, b = objects(rewrite(archive)), objects(restored)
    flattened, unexplained = 0, []
    for key in sorted(a.keys() | b.keys()):
        if len(a.get(key, [])) != len(b.get(key, [])):
            unexplained.append(f'{key[:100]}: {len(a.get(key, []))} in the archive, {len(b.get(key, []))} restored')
            continue
        for x, y in zip(a[key], b[key]):
            if len(x) != len(y):
                unexplained.append(f'{key[:100]}: {len(x)} lines in the archive, {len(y)} restored')
                continue
            for p, r in zip(x, y):
                if p == r:
                    continue
                if or_flattened(p, r):
                    flattened += 1
                    continue
                unexplained.append(f'{key[:100]}: archive "{p.strip()[:100]}", restored "{r.strip()[:100]}"')
    if unexplained:
        return False, f'{len(unexplained)} unexplained difference(s); first: {unexplained[0]}'
    count = sum(len(blocks) for blocks in a.values())
    rewrites = len(ANY_ARRAY.findall(archive))
    return True, f'{count} objects equal up to {rewrites} ANY-array rewrites and {flattened} OR-flattened lines'


def read_response(out):
    """One HTTP/1.1 response, framed by Content-Length or chunks: nc never sees EOF while its stdin is open."""
    status = out.readline().split()
    headers = {}
    while line := out.readline().strip():
        name, _, value = line.decode('latin-1').partition(':')
        headers[name.strip().lower()] = value.strip()
    if 'content-length' in headers:
        body = out.read(int(headers['content-length']))
    elif headers.get('transfer-encoding') == 'chunked':
        body = b''
        while size := int(out.readline().strip() or b'0', 16):
            body += out.read(size)
            out.readline()
    else:
        body = out.read()
    try:
        return int(status[1]), body.decode()
    except (IndexError, ValueError):
        return 0, ''


def http_get(api, path, key=None):
    """GET through busybox nc inside the api's own container: its image is Alpine, a Debian postgres image has no nc."""
    request = f'GET {path} HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n'
    if key:
        request += f'Authorization: Bearer {key}\r\n'
    command = ['timeout', '30', 'docker', 'exec', '-i', api, 'nc', '127.0.0.1', '8080']
    with subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL) as proc:
        proc.stdin.write((request + '\r\n').encode())
        proc.stdin.flush()
        # stdin closes only after the answer: Go cancels the request of a client that half-closes.
        answer = read_response(proc.stdout)
        proc.stdin.close()
    return answer


def judge_readyz(code, body, networks):
    """networks: (label, id) of each network the set has scanner checkpoints for; either names it."""
    try:
        report = json.loads(body)
        status = report['status']
        checks = {check['name']: check for check in report['checks']}
    except (ValueError, KeyError, TypeError):
        return False, f'HTTP {code} without a readiness report'
    not_ok = sorted(name for name, check in checks.items() if check.get('status') != 'ok')
    if code == 200 and status == 'ready' and not not_ok:
        return True, 'HTTP 200 ready'
    detail = checks.get('chains', {}).get('detail', '')
    unnamed = [label for label, ident in networks if label not in detail and ident not in detail]
    if (code == 503 and status == 'degraded' and not_ok == ['chains'] and 'database' in checks
            and 'schema' in checks and networks and not unnamed):
        labels = ', '.join(label for label, _ in networks)
        return True, (f'HTTP 503 degraded, as a chainless restore must be: every other check ok, chains names '
                      f'all {len(networks)} networks the set has checkpoints for ({labels})')
    problems = [f"{name} {check.get('status')}: {check.get('detail', '')}"
                for name, check in checks.items() if check.get('status') != 'ok']
    if 'chains' in not_ok and unnamed:
        problems.append(f'chains does not name {", ".join(unnamed)}')
    return False, f'HTTP {code} {status}: ' + ('; '.join(problems) or 'no check failed')


def running(name):
    listed = subprocess.run(['docker', 'ps', '-q', '--filter', f'name=^{name}$', '--filter', 'status=running'],
                            capture_output=True, text=True)
    return bool(listed.stdout.strip())


def readyz(api, networks_file):
    networks = [tuple(line.strip().split('|', 1)) for line in open(networks_file) if line.strip()]
    start = time.monotonic()
    message, first = 'the api never answered', None
    while time.monotonic() < start + READYZ_TIMEOUT:
        code, body = http_get(api, '/readyz')
        if code:
            ok, message = judge_readyz(code, body, networks)
            first = first or (time.monotonic() - start, message)
            if ok:
                return True, message if first[1] == message else f'{message}; first answer after {first[0]:.0f}s: {first[1][:200]}'
        elif not running(api):
            return False, f'the api exited after {time.monotonic() - start:.0f}s without answering'
        time.sleep(1)
    return False, f'{message} (still so after {READYZ_TIMEOUT}s)'


def compare_balances(expected, api):
    wrong = [f'{asset} on {network}: api {api.get((network, asset))}, ledger {value}'
             for (network, asset), value in sorted(expected.items()) if api.get((network, asset)) != value]
    extra = [f'{asset} on {network}: api {value}, no ledger account'
             for (network, asset), value in sorted(api.items()) if (network, asset) not in expected and value != (0, 0)]
    problems = wrong + extra
    if problems:
        return False, f'{len(problems)} balance(s) differ from the ledger (confirmed, held); first: {problems[0]}'
    if not expected:
        return True, 'the ledger holds no account to compare; the api answers reads with the key'
    networks = len({network for network, _ in expected})
    return True, f'{len(expected)} balances on {networks} networks equal the ledger: posting net and active holds'


def balances(api, ledger_file):
    key = os.environ['BACKUP_VERIFY_KEY']
    expected = {}
    for line in open(ledger_file):
        if line.strip():
            network, asset, confirmed, held = line.strip().split('|')
            expected[(network, asset)] = (Decimal(confirmed), Decimal(held))
    if not expected:
        code, _ = http_get(api, '/api/v1/networks', key)
        if code != 200:
            return False, f'the ledger holds no account, and GET /api/v1/networks answered HTTP {code}'
    served = {}
    for network in sorted({network for network, _ in expected}):
        code, body = http_get(api, f'/api/v1/balances?network_id={network}', key)
        if code != 200:
            return False, f'GET /api/v1/balances?network_id={network} answered HTTP {code}'
        for row in json.loads(body)['balances']:
            served[(network, row['asset_id'])] = (Decimal(row['confirmed']), Decimal(row['held']))
    return compare_balances(expected, served)


def changed(before_lines, after_lines):
    def entries(lines):
        out = {}
        for line in lines:
            words = line.split()
            if words:
                out[' '.join(words[:2]) if words[0] == 'table' else words[0]] = line.strip()
        return out
    a, b = entries(before_lines), entries(after_lines)
    moved = sorted(key for key in a.keys() | b.keys() if a.get(key) != b.get(key))
    seeded = [key for key in moved if key.removeprefix('table ') in SEED_TABLES and ' rows=0 ' in a.get(key, '')]
    unexpected = [key for key in moved if key.removeprefix('table ') not in QUIET_TABLES and key not in seeded]
    if unexpected:
        return False, (f'the api changed {", ".join(unexpected)}; only {", ".join(sorted(QUIET_TABLES))} may move, '
                       f'and the catalog ({", ".join(sorted(SEED_TABLES))}) only when it was empty')
    if not moved:
        return True, 'no table changed'
    return True, f'only {", ".join(moved)} changed' + (' (a never-booted database: the api seeded its catalog)' if seeded else '')


def selftest():
    src = "(status)::text = ANY ((ARRAY['a'::character varying, 'b'::character varying])::text[])"
    want = "(status)::text = ANY (ARRAY[('a'::character varying)::text, ('b'::character varying)::text])"
    assert rewrite(src) == want, rewrite(src)
    other = "(x)::text = ANY ((ARRAY['a'::text, 'b'::text])) AND (y = 'c'::character varying)"
    assert rewrite(other) == other, 'must leave other text alone'
    assert or_flattened('WHEN ((((a IS DISTINCT FROM b) OR (c)) OR (d)))', 'WHEN (((a IS DISTINCT FROM b) OR (c) OR (d)))')
    assert not or_flattened('WHEN (((a) OR (b)) AND (c))', 'WHEN ((a) OR ((b) AND (c)))'), 'AND regrouping must fail'
    assert not or_flattened('WHEN ((a) OR (b))', 'WHEN ((a) OR (e))'), 'a changed atom must fail'
    head, check, trigger, acl = ('SET x = 0;\n', f'--\n-- Name: t c; Type: CONSTRAINT\n--\n\nCHECK ({{}});\n\n',
                                 '--\n-- Name: t g; Type: TRIGGER\n--\n\nWHEN ({});\n\n',
                                 '--\n-- Name: TABLE t; Type: ACL\n--\n\nGRANT SELECT ON t TO r;\n\n')
    archive = '\\restrict K1\n' + head + check.format(src) + trigger.format('(((a) OR (b)) OR (c))') + acl
    restored = ('\\restrict K2\n' + head + acl + trigger.format('((a) OR (b) OR (c))') + check.format(want) +
                '--\n-- PostgreSQL database dump complete\n--\n\n\\unrestrict K2\n')
    assert compare_schema(archive, restored)[0], compare_schema(archive, restored)
    assert not compare_schema(archive, restored.replace('(c)', '(d)'))[0], 'an edited trigger must fail'
    assert not compare_schema(archive, restored.replace('TO r;', 'TO r;\nGRANT ALL ON t TO s;'))[0], 'an extra grant must fail'
    assert not compare_schema(archive, restored.replace(acl, ''))[0], 'a lost object must fail'
    assert not compare_schema(archive + acl, restored)[0], 'a duplicated object must fail'
    assert not compare_schema(archive.replace('SET x = 0', 'SET x = 1'), restored)[0], 'an edited preamble must fail'

    sized = b'HTTP/1.1 503 Service Unavailable\r\nContent-Length: 4\r\n\r\n{}\r\nnever read'
    chunked = b'HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n3\r\n{"a\r\n2\r\n"}\r\n0\r\n\r\n'
    assert read_response(io.BytesIO(sized)) == (503, '{}\r\n'), read_response(io.BytesIO(sized))
    assert read_response(io.BytesIO(chunked)) == (200, '{"a"}'), read_response(io.BytesIO(chunked))
    assert read_response(io.BytesIO(b'')) == (0, ''), 'no answer must read as no answer'

    nets = [('Tron NILE', 'ad16e7b1'), ('Binance Smart Chain TESTNET', '88304b08')]
    def report(status, **checks):
        return json.dumps({'status': status, 'checks': [
            {'name': name, 'status': state, 'detail': detail} for name, (state, detail) in checks.items()]})
    ok = ('ok', '')
    chains = ('failed', 'scanned before but not run here, so their deposits are not being watched -- Tron NILE '
                        '(ad16e7b1), Binance Smart Chain TESTNET (88304b08); configure each and restart, or retire it')
    by_id = ('failed', 'deposits are not watched on ad16e7b1, 88304b08')
    assert judge_readyz(200, report('ready', database=ok, schema=ok, chains=ok, tasks=ok, money_lanes=ok), nets)[0]
    assert judge_readyz(503, report('degraded', database=ok, schema=ok, chains=chains, tasks=ok, money_lanes=ok), nets)[0]
    assert judge_readyz(503, report('degraded', database=ok, schema=ok, chains=by_id, tasks=ok), nets)[0]
    for name, code, body, networks in (
        ('one network unnamed', 503, report('degraded', database=ok, schema=ok, chains=('failed', 'Tron NILE (ad16e7b1)'), tasks=ok), nets),
        ('schema failed too', 503, report('degraded', database=ok, schema=('failed', 'behind'), chains=chains, tasks=ok), nets),
        ('tasks failed too', 503, report('degraded', database=ok, schema=ok, chains=chains, tasks=('failed', 'stale')), nets),
        ('tasks still starting', 503, report('degraded', database=ok, schema=ok, chains=chains, tasks=('starting', '')), nets),
        ('schema not reported', 503, report('degraded', database=ok, chains=chains, tasks=ok), nets),
        ('tasks failed, not chains', 503, report('degraded', database=ok, schema=ok, chains=ok, tasks=('failed', 'stale')), nets),
        ('still starting', 503, report('starting', database=ok, schema=ok, chains=ok, tasks=('starting', '')), nets),
        ('degraded with no checkpoint', 503, report('degraded', database=ok, schema=ok, chains=chains, tasks=ok), []),
        ('database down', 503, report('degraded', database=('failed', 'no answer')), nets),
        ('not a report', 502, 'Bad Gateway', nets),
    ):
        assert not judge_readyz(code, body, networks)[0], f'readyz must fail when {name}'

    d = Decimal
    ledger = {('n1', 'a1'): (d('5'), d('0')), ('n1', 'a2'): (d('0.47204702703151146'), d('1.5'))}
    api = {('n1', 'a1'): (d('5.000'), d('0')), ('n1', 'a2'): (d('0.47204702703151146'), d('1.50')), ('n1', 'a3'): (d('0'), d('0'))}
    assert compare_balances(ledger, api)[0], compare_balances(ledger, api)
    for name, broken in (
        ('a confirmed balance moved', {**api, ('n1', 'a1'): (d('5.000001'), d('0'))}),
        ('a hold is lost', {**api, ('n1', 'a2'): (d('0.47204702703151146'), d('0'))}),
        ('an asset is missing', {k: v for k, v in api.items() if k != ('n1', 'a1')}),
        ('an unknown asset holds money', {**api, ('n2', 'a9'): (d('1'), d('0'))}),
    ):
        assert not compare_balances(ledger, broken)[0], f'balances must fail when {name}'
    # balances() whole, with the api answered from memory: it must ask the api container it is given.
    global http_get
    real_get, os.environ['BACKUP_VERIFY_KEY'] = http_get, 'k'
    body = json.dumps({'balances': [{'asset_id': 'a1', 'confirmed': '5.000', 'held': '0'}]})
    http_get = lambda api, path, key=None: (200, body) if (api, key) == ('the-api', 'k') else (0, '')
    with tempfile.NamedTemporaryFile('w') as ledger_file:
        print('n1|a1|5|0', file=ledger_file, flush=True)
        assert balances('the-api', ledger_file.name)[0], balances('the-api', ledger_file.name)
    http_get = real_get

    before = ['schema_version 101 dirty=false', 'relations abc', 'table task_health rows=3 digest=x',
              'table withdrawals rows=16 digest=y']
    assert changed(before, [*before[:2], 'table task_health rows=4 digest=z', before[3]])[0]
    assert not changed(before, [*before[:3], 'table withdrawals rows=17 digest=w'])[0], 'a moved money table must fail'
    assert not changed(before, ['schema_version 102 dirty=false', *before[1:]])[0], 'a moved schema version must fail'
    assert not changed(before, before[:3])[0], 'a vanished table must fail'
    fresh = [*before, 'table coins rows=0 digest=empty', 'table tokens rows=23 digest=t']
    assert changed(fresh, [*before, 'table coins rows=8 digest=c', 'table tokens rows=23 digest=t'])[0], 'seeding an empty catalog'
    assert not changed(fresh, [*before, 'table coins rows=0 digest=empty', 'table tokens rows=24 digest=u'])[0], \
        'a restored catalog that moves must fail'
    print('verify-checks selftest ok: schema, readyz, balances and changed each refuse a broken input')


def main(argv):
    if argv[1:] == ['selftest']:
        selftest()
        return 0
    if len(argv) == 4 and argv[1] == 'schema':
        ok, message = compare_schema(open(argv[2]).read(), open(argv[3]).read())
    elif len(argv) == 4 and argv[1] == 'readyz':
        ok, message = readyz(argv[2], argv[3])
    elif len(argv) == 4 and argv[1] == 'balances':
        ok, message = balances(argv[2], argv[3])
    elif len(argv) == 4 and argv[1] == 'changed':
        ok, message = changed(open(argv[2]).readlines(), open(argv[3]).readlines())
    else:
        sys.exit(__doc__)
    print(message)
    return 0 if ok else 1


if __name__ == '__main__':
    sys.exit(main(sys.argv))
