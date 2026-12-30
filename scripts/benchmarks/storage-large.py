#!/usr/bin/env python3
"""Repeatable, bounded-memory Linux CLI benchmark for Peek storage.

Both binaries consume the same generated log files with retention disabled.
Timed phases are distinct from exhaustive, paginated verification. The fixture
contains JSON, logfmt and raw lines, with varied sizes and entropy. Each source
record and its durable offsets are verified, including after restart; the
browser-facing HTTP and WebSocket paths are exercised without a browser process.
Use --smoke for a small functional test. Large runs require adequate free disk
and time; choose --binary for one independently scheduled runner arm.
"""
import argparse
import collections
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import random
import re
import shutil
import socket
import sqlite3
import statistics
import subprocess
import tempfile
import threading
import time
import urllib.request

from storage import WS, ns, port

UTC = dt.timezone.utc
EPOCH = dt.datetime(2025, 1, 1, tzinfo=UTC)
MARKER = re.compile(r'\brow-(\d{10})\b')
SERVICES = ('api', 'database', 'worker', 'scheduler', 'gateway', 'auth')
LEVELS = ('INFO', 'INFO', 'INFO', 'DEBUG', 'INFO', 'WARN', 'INFO', 'ERROR', 'INFO', 'DEBUG')
OPERATIONS = ('GET /v1/items', 'POST /v1/orders', 'poll queue', 'refresh identity',
              'open connection', 'flush metrics', 'load configuration', 'write record')
SEED = 1182026


def emit(value):
    print(json.dumps(value, sort_keys=True), flush=True)


def stamp(i):
    return (EPOCH + dt.timedelta(milliseconds=i)).isoformat(timespec='milliseconds').replace('+00:00', 'Z')


def kind(i, initial):
    # The first append is a JSON WebSocket probe with a deterministic request ID.
    return 'json' if i == initial or i % 10 < 6 else ('logfmt' if i % 10 < 9 else 'plain')


def fixture_row(i, initial):
    rng = random.Random(SEED ^ i)
    k = kind(i, initial)
    service = SERVICES[(i // 10 + i) % len(SERVICES)]
    level = LEVELS[i % len(LEVELS)]
    latency = rng.randrange(1, 2500)
    status = (200, 201, 204, 304, 400, 404, 429, 500)[rng.randrange(8)]
    op = OPERATIONS[rng.randrange(len(OPERATIONS))]
    # Mostly short application events, occasional larger diagnostic payloads.
    draw = rng.randrange(100)
    width = rng.choice((16, 32, 64)) if draw < 65 else (
        rng.choice((128, 256, 512)) if draw < 90 else (
            rng.choice((768, 1024, 1536)) if draw < 98 else 4096))
    # Repeated words/paths plus varied high-entropy IDs, not identical filler.
    entropy = rng.randbytes(max(8, width//6)).hex()
    diagnostic = (' cache retry upstream edge response shard ' * (width//42+1))[:width//2]
    msg = f'row-{i:010d} {op} status={status} latency={latency}ms café {entropy}{diagnostic}'.rstrip()
    request_id = f'req-{i:010d}'
    if k == 'json':
        raw = json.dumps({'time': stamp(i), 'level': level, 'message': msg,
                          'service': service, 'request_id': request_id, 'tenant': i % 127,
                          'trace_id': rng.randbytes(8).hex(),
                          'http': {'status': status, 'duration_ms': latency, 'cached': i % 3 == 0}},
                         ensure_ascii=False, separators=(',', ':'))
    elif k == 'logfmt':
        raw = (f'time={stamp(i)} level={level} service={service} request_id={request_id} '
               f'tenant={i % 127} status={status} duration_ms={latency} msg="{msg}"')
    else:
        # Raw text intentionally has no parseable timestamp and no key=value
        # syntax, so the collector assigns its observed ingestion time.
        raw = (f'row-{i:010d} {op} returned HTTP {status} in {latency}ms café '
               f'{entropy}{diagnostic}').rstrip()
    return raw.encode('utf-8') + b'\n'


def write_fixture(path, start, count, initial):
    digest = hashlib.sha256(); size = 0; counts = collections.Counter()
    with path.open('wb') as f:
        for i in range(start, start+count):
            line = fixture_row(i, initial)
            f.write(line); digest.update(line); size += len(line); counts[kind(i, initial)] += 1
    return {'records': count, 'bytes': size, 'sha256': digest.hexdigest(), 'formats': dict(counts)}


def request(p, endpoint, payload=None, timeout=180, cap=96*1024**2, binary=False):
    data = json.dumps(payload).encode() if payload is not None else None
    req = urllib.request.Request(f'http://127.0.0.1:{p}{endpoint}', data=data,
                                 headers={'Content-Type': 'application/json'})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        body = resp.read(cap+1)
    if len(body) > cap:
        raise RuntimeError(f'{endpoint} response exceeded configured {cap} byte cap')
    return body if binary else json.loads(body)


def query(p, args, q='*', limit=100, offset=0, start=None, end=None):
    data = {'query': q, 'limit': limit, 'offset': offset}
    if start is not None: data['start'] = start
    if end is not None: data['end'] = end
    return request(p, '/query', data, timeout=args.timeout, cap=args.max_response_mib*1024**2)


def metrics(pid):
    stat = Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()
    vals = {s.split(':')[0]: int(s.split()[1]) for s in Path(f'/proc/{pid}/status').read_text().splitlines()
            if s.startswith(('VmRSS:', 'VmHWM:', 'RssAnon:', 'RssFile:'))}
    hz = os.sysconf('SC_CLK_TCK')
    return {'cpu_s': (int(stat[11])+int(stat[12]))/hz, 'rss_kib': vals['VmRSS'],
            'peak_rss_kib': vals['VmHWM'], 'anon_kib': vals.get('RssAnon', 0), 'file_kib': vals.get('RssFile', 0)}


def disk(path):
    allocated = logical = count = 0
    for f in path.rglob('*'):
        try:
            if f.is_file():
                s = f.stat(); allocated += s.st_blocks*512; logical += s.st_size; count += 1
        except FileNotFoundError:
            pass  # engine may concurrently rotate/delete a segment
    return {'allocated_bytes': allocated, 'logical_bytes': logical, 'files': count}


def await_ready(proc, p, log, timeout):
    started = time.monotonic()
    while time.monotonic()-started < timeout:
        if proc.poll() is not None: raise RuntimeError(log.read_text(errors='replace')[-2000:])
        try:
            with socket.create_connection(('127.0.0.1', p), timeout=.2): pass
            return time.monotonic()-started
        except OSError: time.sleep(.025)
    raise TimeoutError('server listener not ready')


def await_offset(proc, p, path, log, expected, timeout):
    deadline = time.monotonic()+timeout
    while time.monotonic() < deadline:
        if proc.poll() is not None: raise RuntimeError(log.read_text(errors='replace')[-2000:])
        try:
            src = request(p, '/sources', timeout=2)['sources']
            if len(src) == 1 and src[0]['state'] == 'following':
                generation = next(g for g in src[0]['generations'] if g['state'] == 'active')
                if generation['offset'] == expected and generation['size'] == expected and src[0]['lag'] == 0:
                    if generation['rejected'] != 0 or src[0].get('gap_count', 0):
                        raise AssertionError(f'loss detected: {src[0]}')
                    return {'generation': generation['id'], 'offset': generation['offset'],
                            'size': generation['size'], 'lag': src[0]['lag'], 'rejected': generation['rejected'],
                            'gaps': src[0].get('gap_count', 0)}
        except (OSError, ValueError, KeyError, StopIteration): pass
        time.sleep(.025)
    raise TimeoutError(f'commit offset {expected} not observed: '+log.read_text(errors='replace')[-2000:])


def record_index(entry):
    m = MARKER.search(entry['raw'])
    if m is None: raise AssertionError('missing deterministic marker')
    return int(m[1])


def verify_entry(entry, expected_i, initial, f, generation):
    actual_i = record_index(entry)
    if actual_i != expected_i: raise AssertionError((actual_i, expected_i))
    src = entry['source']; begin, end = src['offset'], src['end']
    if begin < 0 or end <= begin or src['generation'] != generation: raise AssertionError(src)
    raw = entry['raw']; data = raw.encode('utf-8')+b'\n'
    if len(data) != end-begin: raise AssertionError(('offset width', actual_i))
    if begin:
        f.seek(begin-1)
        if f.read(1) != b'\n': raise AssertionError(('offset is not at line boundary', actual_i))
    f.seek(begin)
    if f.read(len(data)) != data: raise AssertionError(('offset body mismatch', actual_i))
    if not entry['id']: raise AssertionError('empty record ID')
    k = kind(actual_i, initial)
    # Verify parser semantics independently from the stored representation.
    if k == 'json':
        expected = json.loads(raw)
        timestamp = expected.pop('time'); level = expected.pop('level'); message = expected.pop('message')
        assert entry['fields'] == expected, ('JSON fields', actual_i)
    elif k == 'logfmt':
        fields, sep, message = raw.partition(' msg="'); assert sep and message.endswith('"')
        expected = dict(x.split('=', 1) for x in fields.split(' '))
        timestamp = expected.pop('time'); level = expected.pop('level'); message = message[:-1]
        assert entry['fields'] == expected, ('logfmt fields', actual_i)
    else:
        timestamp = None; level = ''; message = raw
        assert not entry.get('fields'), ('raw fields', actual_i)
    assert entry['message'] == message and entry.get('level', '') == level, ('message/level', actual_i)
    if timestamp is not None: assert ns(entry['timestamp']) == ns(timestamp), ('timestamp', actual_i)
    return actual_i


def expected_structured(begin, end, initial):
    return sum(kind(i, initial) != 'plain' for i in range(begin, end))


def oracle(p, path, count, checkpoint, args):
    """Every record is fetched once (raw pages require repeated bounded scans).

    One byte per input record detects duplicates/missing records; the response
    and per-page ID set are bounded by oracle_batch, not by corpus size. Digest
    covers every returned ID, timestamp, offset and raw content in query order;
    Global ID uniqueness is checked by a scratch SQLite keyset (not in the
    measured database directory). Its cache is bounded; verification is untimed.
    """
    seen = bytearray(count); h = hashlib.sha256(); initial_h = hashlib.sha256(); sample_ids = {}; previous = None; pages = 0
    initial_n = min(args.records, count)
    samples = {0, count-1, initial_n-1, min(args.records, count-1),
               *(count*i//16 for i in range(16)), *(initial_n*i//16 for i in range(16))}
    total_structured = expected_structured(0, count, args.records)
    raw_count = count-total_structured
    started = time.monotonic()
    with tempfile.TemporaryDirectory(prefix='peek-id-oracle-',dir=path.parent) as idtmp, path.open('rb') as f:
        db = sqlite3.connect(Path(idtmp)/'ids.sqlite')
        # This is disposable, untimed oracle state, not engine durability.
        db.execute('PRAGMA journal_mode=OFF')
        db.execute('PRAGMA synchronous=OFF')
        db.execute('PRAGMA cache_size=-8192')
        db.execute('CREATE TABLE ids (id TEXT PRIMARY KEY) WITHOUT ROWID')
        def consume(result, expected, begin=None, end=None):
            nonlocal previous, pages
            assert result['total'] == expected[0], ('oracle total', result['total'], expected[0])
            records = result.get('logs') or []
            assert len(records) == expected[1], ('oracle page length', len(records), expected[1])
            ids = set()
            for entry in records:
                i = record_index(entry)
                assert 0 <= i < count and not seen[i], ('duplicate/invalid corpus index', i)
                if begin is not None:
                    assert begin <= i < end and kind(i, args.records) != 'plain', ('wrong structured bucket', i)
                else: assert kind(i, args.records) == 'plain', ('unexpected raw time bucket', i)
                verify_entry(entry, i, args.records, f, checkpoint['generation'])
                order = (ns(entry['timestamp']), entry['id'])
                assert previous is None or order > previous, ('storage sort order', i)
                previous = order
                assert entry['id'] not in ids, ('duplicate ID in page', i)
                ids.add(entry['id']); seen[i] = 1
                src = entry['source']
                identity = (f"{i}:{entry['id']}:{entry['timestamp']}:{src['offset']}:{src['end']}:".encode()
                            + hashlib.sha256(entry['raw'].encode()).digest())
                h.update(identity)
                if i < initial_n: initial_h.update(identity)
                if i in samples: sample_ids[str(i)] = entry['id']
            db.executemany('INSERT INTO ids VALUES (?)', ((v,) for v in ids))
            pages += 1
        for begin in range(0, count, args.oracle_batch):
            end = min(count, begin+args.oracle_batch)
            n = expected_structured(begin, end, args.records)
            if n:
                result = query(p, args, limit=args.oracle_batch, start=stamp(begin), end=stamp(end-1))
                consume(result, (n, n), begin, end)
        # Raw entries use the observed wall-clock timestamp, far beyond fixture time.
        # Fetch bounded pages from that range, never a single all-record response.
        for offset in range(0, raw_count, args.oracle_batch):
            n = min(raw_count-offset, args.oracle_batch)
            result = query(p, args, limit=args.oracle_batch, offset=offset, start=stamp(count+1000))
            consume(result, (raw_count, n))
        assert db.execute('SELECT COUNT(*) FROM ids').fetchone()[0] == count, 'global duplicate ID'
        db.close()
    assert all(seen) and len(set(sample_ids.values())) == len(sample_ids), 'missing record or duplicate sample ID'
    stats = request(p, '/stats', timeout=args.timeout)
    assert stats['total_logs'] == count, ('stats total', stats['total_logs'], count)
    return {'count': count, 'structured': total_structured, 'raw': raw_count, 'pages': pages,
            'all_records_verified': True, 'id_order_digest': h.hexdigest(),
            'initial_id_order_digest': initial_h.hexdigest(), 'sample_ids': sample_ids,
            'global_id_uniqueness': True,
            'elapsed_s': time.monotonic()-started}


def percentile95(values):
    return sorted(values)[max(0, (95*len(values)+99)//100-1)]


def measure_queries(proc, p, args, n):
    window = min(args.query_window, n)
    target = next(i for i in range(n//2, n) if kind(i, args.records) != 'plain')
    range_start = n-window
    cases = [
        ('full-all', '*', None, None, n, 0),
        ('full-none', 'request_id:"missing-request-id"', None, None, 0, 0),
        ('full-exact', f'request_id:"req-{target:010d}"', None, None, 1, 0),
        ('full-error', 'level:ERROR', None, None, sum(kind(i, args.records) != 'plain' and LEVELS[i%10]=='ERROR' for i in range(n)), 0),
        ('old-range', '*', stamp(0), stamp(window-1), expected_structured(0, window, args.records), 0),
        ('recent-range', '*', stamp(range_start), stamp(n-1), expected_structured(range_start, n, args.records), 0),
        ('recent-offset', '*', stamp(range_start), stamp(n-1), expected_structured(range_start, n, args.records), min(100, window//3)),
    ]
    samples = {key: [] for key, *_ in cases}; before = metrics(proc.pid)
    start = time.monotonic()
    for rep in range(args.query_samples):
        for name, q, lo, hi, total, offset in cases[rep%len(cases):]+cases[:rep%len(cases)]:
            tick = time.monotonic(); r = query(p, args, q=q, limit=100, offset=offset, start=lo, end=hi)
            samples[name].append((time.monotonic()-tick)*1000)
            assert r['total'] == total and len(r.get('logs') or []) == min(100, max(0, total-offset)), (name, r['total'], total)
    after = metrics(proc.pid)
    return {'samples_ms': samples, 'p95_ms': {k: percentile95(v) for k, v in samples.items()},
            'median_ms': {k: statistics.median(v) for k, v in samples.items()},
            'samples_per_case': args.query_samples, 'elapsed_s': time.monotonic()-start,
            'cpu_s': after['cpu_s']-before['cpu_s'], 'before': before, 'after': after}


def live_append(proc, p, path, append, log, initial, args):
    # Actual browser-facing entry points, not a synthetic direct backend call.
    html = request(p, '/', timeout=args.timeout, binary=True)
    assert b'Peek' in html and b'/query' in html and b'/logs' in html, 'embedded application missing'
    ws = WS(p); ws.s.settimeout(args.timeout)
    try:
        tick = time.monotonic(); ws.send({'action': 'subscribe', 'query': '*'})
        snapshot = ws.read(); ws_initial_ms = (time.monotonic()-tick)*1000
        assert snapshot['type'] == 'results' and snapshot['total'] == initial and len(snapshot.get('logs') or []) == min(initial, 100)
        # Re-subscribe to the targeted live event without overwhelming the WS queue.
        q = f'request_id:"req-{initial:010d}"'
        ws.send({'action': 'subscribe', 'query': q, 'start': stamp(initial)})
        r = ws.read(); assert r['type'] == 'results' and r['total'] == 0
        # Concurrent reader uses a fixed old bounded range unaffected by append.
        window = min(args.query_window, initial); lo = max(0, initial-window); total = expected_structured(lo, initial, initial)
        stop = threading.Event(); errors = []; times = []
        def reader():
            try:
                while not stop.is_set():
                    tick = time.monotonic()
                    r = query(p, args, start=stamp(lo), end=stamp(initial-1), limit=100)
                    assert r['total'] == total and len(r.get('logs') or []) == min(100, total)
                    times.append((time.monotonic()-tick)*1000)
                    stop.wait(.05)
            except Exception as exc: errors.append(str(exc))
        thread = threading.Thread(target=reader, daemon=True)
        before = metrics(proc.pid); initial_bytes = path.stat().st_size; thread.start()
        try:
            tick = time.monotonic()
            with append.open('rb') as inp, path.open('ab') as out:
                probe = inp.readline(); out.write(probe); out.flush()
                while True:
                    event = ws.read()
                    if event['type'] == 'log' and event['entry']['raw'].encode()+b'\n' == probe: break
                live_ms = (time.monotonic()-tick)*1000
                # Stream the remainder in bounded chunks (no giant in-memory concatenation).
                shutil.copyfileobj(inp, out, length=128*1024); out.flush()
            checkpoint = await_offset(proc, p, path, log, initial_bytes+append.stat().st_size, args.timeout)
            elapsed = time.monotonic()-tick; after = metrics(proc.pid)
        finally:
            stop.set(); thread.join(timeout=args.timeout)
        assert not thread.is_alive() and not errors and times, ('concurrent reader failure', errors)
        return {'html_bytes': len(html), 'ws_snapshot_ms': ws_initial_ms, 'ws_append_probe_ms': live_ms,
                'query_samples_ms': times, 'query_p95_ms': percentile95(times), 'append_elapsed_s': elapsed,
                'append_cpu_s': after['cpu_s']-before['cpu_s'], 'before': before, 'after': after,
                'checkpoint': checkpoint, 'browser_entrypoints_verified': True, 'actual_browser_rendered': False}
    finally: ws.close()


def run_arm(binary, initial_file, append_file, args, root):
    with tempfile.TemporaryDirectory(prefix='peek-large-', dir=root) as tmp:
        d = Path(tmp); path = d/'app.log'; db = d/'db'; cfg = d/'config.toml'; log = d/'process.log'
        shutil.copyfile(initial_file, path)
        cfg.write_text('[storage]\nretention_size="0KB"\nretention_days=0\n')
        p = port()
        command = [str(binary), '--config', str(cfg), '--db-path', str(db), '--port', str(p), '--no-browser',
                   '--all', '--retention-days', '0', '--retention-size', '0KB', '--follow', str(path), '--from-start']
        def launch():
            with log.open('ab') as out:
                return subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=out, stderr=out,
                                        env=dict(os.environ, GOMAXPROCS=str(args.gomaxprocs)))
        def stop(proc):
            proc.terminate(); rc = proc.wait(timeout=args.timeout)
            assert rc == 0, (rc, log.read_text(errors='replace')[-1500:])
        started = time.monotonic(); proc = launch(); sample_stop = threading.Event(); samples = []; stage = 'bulk'; sampler = None
        def monitor():
            while not sample_stop.is_set():
                try: samples.append({'stage': stage, 'elapsed_s': time.monotonic()-started,
                                     **metrics(proc.pid), **disk(db)})
                except (OSError, KeyError, IndexError): pass
                sample_stop.wait(args.sample_interval)
        try:
            sampler = threading.Thread(target=monitor, daemon=True); sampler.start()
            startup = await_ready(proc, p, log, args.timeout)
            checkpoint = await_offset(proc, p, path, log, initial_file.stat().st_size, args.timeout)
            bulk_elapsed = time.monotonic()-started; bulk_metrics = metrics(proc.pid); bulk_disk = disk(db)
            stage = 'query'; query_measure = measure_queries(proc, p, args, args.records)
            stage = 'initial-oracle'; first = oracle(p, path, args.records, checkpoint, args)
            stage = 'append'; live = live_append(proc, p, path, append_file, log, args.records, args)
            final_checkpoint = live['checkpoint']; assert final_checkpoint['generation'] == checkpoint['generation']
            stage = 'final-oracle'; final = oracle(p, path, args.records+args.append_records, final_checkpoint, args)
            assert first['id_order_digest'] == final['initial_id_order_digest'], 'initial IDs/content changed during append'
            assert all(final['sample_ids'].get(k) == v for k, v in first['sample_ids'].items()), 'sample IDs changed during append'
            stage = 'idle'; time.sleep(args.idle_seconds); idle = metrics(proc.pid); live_disk = disk(db)
            sample_stop.set(); sampler.join(5); stop(proc); closed = disk(db)
            restart_started = time.monotonic(); proc = launch(); restart_ready = await_ready(proc, p, log, args.timeout)
            after_restart = await_offset(proc, p, path, log, path.stat().st_size, args.timeout)
            restart_elapsed = time.monotonic()-restart_started
            assert final_checkpoint == after_restart, ('checkpoint changed across restart', final_checkpoint, after_restart)
            restart_mem = metrics(proc.pid); reopened = oracle(p, path, args.records+args.append_records, after_restart, args)
            assert final['id_order_digest'] == reopened['id_order_digest'] and final['sample_ids'] == reopened['sample_ids'], 'durable record IDs/content changed on reopen'
            stop(proc)
            phase_peaks = {}
            for s in samples:
                phase_peaks[s['stage']] = max(phase_peaks.get(s['stage'], 0), s['rss_kib'])
            return {'startup_s': startup, 'bulk_elapsed_s': bulk_elapsed, 'bulk_records_s': args.records/bulk_elapsed,
                    'bulk': bulk_metrics, 'bulk_disk': bulk_disk, 'bulk_checkpoint': checkpoint, 'queries': query_measure,
                    'initial_oracle': first, 'live_append': live, 'final_oracle': final, 'idle': idle,
                    'live_disk': live_disk, 'closed_disk': closed,
                    'peak_sampled_disk_bytes': max((s['allocated_bytes'] for s in samples), default=0),
                    'phase_peak_sampled_rss_kib': phase_peaks, 'sample_interval_s': args.sample_interval,
                    'restart_listener_s': restart_ready, 'restart_checkpoint_s': restart_elapsed,
                    'restart_memory': restart_mem, 'restart_oracle': reopened, 'restart_checkpoint_preserved': True,
                    'samples': samples}
        finally:
            sample_stop.set()
            if sampler: sampler.join(2)
            if proc.poll() is None: proc.kill(); proc.wait()


def filehash(path):
    h = hashlib.sha256()
    with path.open('rb') as f:
        for data in iter(lambda: f.read(1024*1024), b''): h.update(data)
    return h.hexdigest()


def main():
    if not __debug__: raise RuntimeError("benchmark correctness assertions require Python without -O")
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--baseline', type=Path); p.add_argument('--candidate', type=Path)
    p.add_argument('--binary', type=Path, help='Single binary for independently scheduled matching arms')
    p.add_argument('--label', default='single'); p.add_argument('--records', type=int, default=1_000_000)
    p.add_argument('--append-records', type=int, default=10_000); p.add_argument('--oracle-batch', type=int, default=5000)
    p.add_argument('--query-window', type=int, default=1000); p.add_argument('--query-samples', type=int, default=3)
    p.add_argument('--repeats', type=int, default=3); p.add_argument('--aa', type=int, default=0, help='Additional A/A controls')
    p.add_argument('--first-arm', choices=('A','B'), default='A', help='Alternate pair order starting here; supports isolated runner scheduling')
    p.add_argument('--gomaxprocs', type=int, default=2); p.add_argument('--sample-interval', type=float, default=.5)
    p.add_argument('--timeout', type=int, default=1800, help='Per-operation timeout seconds')
    p.add_argument('--max-response-mib', type=int, default=96); p.add_argument('--idle-seconds', type=float, default=15)
    p.add_argument('--out', type=Path, default=Path('/tmp'), help='Scratch root; output is streamed as JSONL to stdout')
    p.add_argument('--smoke', action='store_true', help='Functional pilot, not a large performance sample')
    a = p.parse_args()
    if a.smoke:
        a.records, a.append_records, a.oracle_batch, a.query_window, a.query_samples, a.repeats, a.aa = 1000,100,100,100,1,1,0
        a.idle_seconds = .1; a.timeout = min(a.timeout, 60)
    if a.binary and (a.baseline or a.candidate) or not a.binary and not (a.baseline and a.candidate):
        p.error('provide --binary, or both --baseline and --candidate')
    if min(a.records, a.append_records, a.oracle_batch, a.query_window, a.query_samples, a.repeats, a.gomaxprocs) < 1 or a.records < 20:
        p.error('positive counts required, initial records >=20')
    if not 1 <= a.oracle_batch <= 10000 or a.records+a.append_records >= 86_400_000*30:
        p.error('oracle batch must be 1..10000 and fixture timestamps must fit within January 2025')
    if a.sample_interval <= 0 or a.idle_seconds < 0 or a.timeout < 1 or a.max_response_mib < 1:
        p.error('positive sampling, timeout and response bounds required')
    if dt.datetime.now(UTC) <= EPOCH+dt.timedelta(milliseconds=a.records+a.append_records+1000):
        p.error('wall clock overlaps fixture timestamps; raw-time oracle would be ambiguous')
    root = a.out.resolve(); root.mkdir(parents=True, exist_ok=True)
    binaries = {a.label:a.binary.resolve()} if a.binary else {'A':a.baseline.resolve(), 'B':a.candidate.resolve()}
    emit({'kind':'environment', 'binaries':{k:{'sha256':filehash(v), 'size':v.stat().st_size} for k,v in binaries.items()},
          'uname':list(os.uname()), 'affinity':sorted(os.sched_getaffinity(0)), 'gomaxprocs':a.gomaxprocs,
          'smoke':a.smoke, 'retention_disabled':True, 'oracle_batch':a.oracle_batch, 'query_samples':a.query_samples})
    with tempfile.TemporaryDirectory(prefix='peek-large-fixture-', dir=root) as tmp:
        d = Path(tmp); initial = d/'base.log'; append = d/'append.log'
        first = write_fixture(initial, 0, a.records, a.records); second = write_fixture(append, a.records, a.append_records, a.records)
        emit({'kind':'fixture', 'seed':SEED, 'initial':first, 'append':second})
        # At least one further copy plus engine storage, compaction and sparse extent headroom.
        free = shutil.disk_usage(root).free
        if free < 4*(first['bytes']+second['bytes']): raise RuntimeError(f'insufficient free scratch space: {free} bytes')
        arms = [(i,[a.label], 'single') for i in range(a.repeats)] if a.binary else (
            [(i,['A','A'],'AA') for i in range(a.aa)]+[(i,[a.first_arm, 'B' if a.first_arm=='A' else 'A'] if i%2==0 else ['B' if a.first_arm=='A' else 'A',a.first_arm],'AB') for i in range(a.repeats)])
        for rep, order, group in arms:
            for pos, arm in enumerate(order):
                emit({'kind':'start', 'group':group, 'rep':rep, 'order':pos, 'arm':arm})
                result = run_arm(binaries[arm], initial, append, a, root)
                emit({'kind':'sample', 'group':group, 'rep':rep, 'order':pos, 'arm':arm, **result})

if __name__ == '__main__': main()
