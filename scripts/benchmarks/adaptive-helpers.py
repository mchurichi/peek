#!/usr/bin/env python3
"""Paired follower CLI benchmark helpers: exact source checkpoints, no /health in timed interval."""
import argparse
import datetime as dt
import hashlib
import json
import os
import pathlib
import random
import socket
import statistics
import subprocess
import tempfile
import time
import urllib.request
from collections import Counter
import math
import threading

def fixture(n, mix, seed=94):
    rng = random.Random(seed)
    kinds = (['json'] * 9 + ['logfmt']) if mix == 'json90' else (['json'] * 6 + ['logfmt'] * 3 + ['text'])
    rows = []
    for i in range(n):
        kind = kinds[i % 10]
        ts = (dt.datetime(2025, 1, 1, tzinfo=dt.timezone.utc) + dt.timedelta(seconds=i // 20, milliseconds=(i % 20) * 50)).isoformat().replace('+00:00','Z')
        # Variable payload size, severity, service, nested arrays and Unicode.
        msg = f'row-{i} ' + rng.choice(['request completed', 'cache miss', 'retry', 'worker active']) + ' ' + 'x' * rng.choice([24, 80, 180, 400, 900])
        level = rng.choice(['INFO','INFO','WARN','ERROR'])
        service = rng.choice(['api','worker','web'])
        if kind == 'json':
            line = json.dumps(dict(timestamp=ts, level=level, message=msg, service=service, request_id=f'req-{i}', nested={'number':i,'ok':True,'tags':['edge','café']}), ensure_ascii=False, separators=(',',':'))
        elif kind == 'logfmt':
            line = f'time={ts} level={level} service={service} request_id=req-{i} msg="{msg}"'
        else:
            line = msg
        rows.append(line)
    # Deterministic shuffled arrival order, still unique records and timestamps.
    rng.shuffle(rows)
    return rows

def free_port():
    with socket.socket() as s:
        s.bind(('127.0.0.1',0))
        return s.getsockname()[1]

def request(port, path, data=None):
    body = json.dumps(data).encode() if data is not None else None
    req = urllib.request.Request(f'http://127.0.0.1:{port}{path}', data=body, headers={'Content-Type':'application/json'})
    with urllib.request.urlopen(req, timeout=180) as r:
        return json.load(r)

def process_metrics(pid):
    stat = pathlib.Path(f'/proc/{pid}/stat').read_text().rsplit(')',1)[1].split()
    cpu = (int(stat[11])+int(stat[12])) / os.sysconf('SC_CLK_TCK')
    status = pathlib.Path(f'/proc/{pid}/status').read_text()
    rss = int(next(line.split()[1] for line in status.splitlines() if line.startswith('VmHWM:')))
    return cpu, rss

def verify(port, rows, follow=False):
    start = time.perf_counter()
    q = request(port, '/query', {'query':'*', 'limit':len(rows)+1})
    latency = time.perf_counter()-start
    if q['total'] != len(rows) or len(q['logs']) != len(rows):
        raise AssertionError(f'wrong count: {q["total"]}, {len(q["logs"])} != {len(rows)}')
    if len({x['id'] for x in q['logs']}) != len(rows):
        raise AssertionError('duplicate IDs')
    if Counter(x['raw'] for x in q['logs']) != Counter(rows):
        raise AssertionError('raw data differs')
    if follow:
        expected = {}
        offset = 0
        for row in rows:
            end = offset + len(row.encode()) + 1
            expected[row] = (offset,end)
            offset = end
        generations = set()
        for x in q['logs']:
            src = x['source']
            if (src['offset'],src['end']) != expected[x['raw']]:
                raise AssertionError(f'bad source offset {src}')
            generations.add(src['generation'])
        if len(generations) != 1:
            raise AssertionError('unexpected file generation count')
    # Verify nested JSON survives and exact request ID query returns expected record.
    target = next(json.loads(x) for x in rows if x.startswith('{'))
    result = request(port,'/query',{'query': 'request_id:"'+target['request_id']+'"','limit':2})
    if result['total'] != 1 or result['logs'][0]['fields']['nested'] != target['nested']:
        raise AssertionError('nested JSON query wrong')
    return latency, {x['id'] for x in q['logs']}

def p95(v):
    return sorted(v)[max(0,math.ceil(len(v)*.95)-1)] if v else None

