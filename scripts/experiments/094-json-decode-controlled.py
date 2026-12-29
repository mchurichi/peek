#!/usr/bin/env python3
"""Opt-in Linux end-to-end experiment #94. No user data or network service.
Build baseline and variant with identical Go flags; run on a quiet host.
A/A and A/B are paired by fixed fixture and alternating order. Metrics end
before verification; CPU ticks and VmHWM sampled from the actual Peek process.
"""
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
    with urllib.request.urlopen(req, timeout=15) as r:
        return json.load(r)

def process_metrics(pid):
    stat = pathlib.Path(f'/proc/{pid}/stat').read_text().rsplit(')',1)[1].split()
    cpu = (int(stat[11])+int(stat[12])) / os.sysconf('SC_CLK_TCK')
    status = pathlib.Path(f'/proc/{pid}/status').read_text()
    rss = int(next(line.split()[1] for line in status.splitlines() if line.startswith('VmHWM:')))
    return cpu, rss

def follower_complete(snapshot, file, expected_bytes):
    """Use immutable /sources snapshot published after the synced checkpoint.
    Require the actual generation, committed byte offset and observed size,
    not the zero-lag empty initial snapshot or an ingest-count DB scan.
    """
    sources = snapshot.get('sources', [])
    if len(sources) != 1:
        return False
    source = sources[0]
    if source.get('path') != str(file.resolve()) or source.get('state') != 'following' or source.get('lag') != 0:
        return False
    generations = source.get('generations', [])
    return (len(generations) == 1
            and generations[0].get('state') == 'active'
            and generations[0].get('offset') == expected_bytes
            and generations[0].get('size') == expected_bytes)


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

def run(binary, rows, mode, root):
    with tempfile.TemporaryDirectory(prefix='peek-exp94-v2-',dir=root) as temp:
        d = pathlib.Path(temp)
        file = d/'input.log'
        file.write_text('\n'.join(rows)+'\n',encoding='utf-8')
        port = free_port()
        logpath = d/'server.log'
        args = [str(binary),'--config',str(d/'absent.toml'),'--db-path',str(d/'db'),'--port',str(port),'--no-browser','--all','--retention-days','0','--format','auto']
        args += ['--follow',str(file),'--from-start'] if mode=='follow' else ['--no-follow']
        def launch():
            with logpath.open('wb') as log, file.open('rb') as inp:
                return subprocess.Popen(args,stdin=subprocess.DEVNULL if mode=='follow' else inp,stdout=log,stderr=log,env=dict(os.environ,GOMAXPROCS='2'))
        def await_complete(p):
            expected_bytes = file.stat().st_size
            deadline = time.perf_counter()+100
            while time.perf_counter()<deadline:
                if p.poll() is not None:
                    raise RuntimeError(f'Peek exited: {logpath.read_text()[-4000:]}')
                if mode=='stdin':
                    logs = logpath.read_text(errors='replace')
                    if 'Stdin complete. Server still running.' in logs:
                        if 'Stdin store failed' in logs or 'Skipping invalid stdin line' in logs:
                            raise RuntimeError(logs[-4000:])
                        return
                else:
                    try:
                        snapshot = request(port, '/sources')
                        if follower_complete(snapshot, file, expected_bytes):
                            return
                    except (OSError, ValueError):
                        pass
                time.sleep(.01)
            raise RuntimeError('timeout: '+logpath.read_text(errors='replace')[-4000:])
        def stop(p):
            if p.poll() is None:
                p.terminate()
                if p.wait(timeout=15) != 0:
                    raise RuntimeError('nonzero graceful shutdown')
        start=time.perf_counter()
        p=launch()
        try:
            await_complete(p)
            elapsed=time.perf_counter()-start
            cpu,rss=process_metrics(p.pid)
            latency, ids=verify(port,rows,mode=='follow')
            stop(p)
            if mode=='follow':
                extra=json.dumps({'timestamp':'2025-01-01T03:00:00Z','message':'recovered offline append','request_id':'restart','nested':{'ok':True}},separators=(',',':'))
                with file.open('a',encoding='utf-8') as f: f.write(extra+'\n')
                p=launch()
                await_complete(p)
                _, new_ids=verify(port,rows+[extra],True)
                if not ids < new_ids:
                    raise AssertionError('existing IDs did not survive restart')
                stop(p)
            return {'elapsed_s':elapsed,'cpu_s':cpu,'rss_kib':rss,'logs_s':len(rows)/elapsed,'query_s':latency,'records':len(rows),'recovery_verified':mode=='follow'}
        finally:
            if p.poll() is None:
                p.kill()
                p.wait()

def main():
    ap=argparse.ArgumentParser()
    ap.add_argument('baseline',type=pathlib.Path); ap.add_argument('variant',type=pathlib.Path)
    ap.add_argument('--stdin-records',type=int,default=2000); ap.add_argument('--follow-records',type=int,default=8000)
    ap.add_argument('--aa-pairs',type=int,default=3); ap.add_argument('--ab-pairs',type=int,default=5)
    ap.add_argument('--db-root',type=pathlib.Path,default=pathlib.Path('/tmp'))
    a=ap.parse_args()
    b,v=a.baseline.resolve(),a.variant.resolve()
    metrics=['elapsed_s','cpu_s','rss_kib','logs_s','query_s']
    for mode in ['stdin','follow']:
        n=a.stdin_records if mode=='stdin' else a.follow_records
        for mix in ['json90','mixed']:
            rows=fixture(n,mix)
            print(json.dumps({'fixture':mix,'mode':mode,'records':n,'sha256':hashlib.sha256(('\n'.join(rows)+'\n').encode()).hexdigest(),'binary_bytes':[b.stat().st_size,v.stat().st_size]}),flush=True)
            for binary,label in [(b,'A'),(v,'B')]:
                print(json.dumps(dict(run(binary,rows,mode,a.db_root),mode=mode,mix=mix,warmup=label)),flush=True)
            result={'AA':[],'AB':[]}
            # Interleave noise controls and treatment pairs. Seeded order by pair.
            for i in range(max(a.aa_pairs,a.ab_pairs)):
                for group,count,other in [('AA',a.aa_pairs,b),('AB',a.ab_pairs,v)]:
                    if i>=count: continue
                    order=[('left',b),('right',other)]
                    if (i+(group=='AB'))%2: order.reverse()
                    pair={}
                    for label,binary in order:
                        pair[label]=run(binary,rows,mode,a.db_root)
                        print(json.dumps(dict(pair[label],mode=mode,mix=mix,group=group,pair=i+1,arm=label)),flush=True)
                    result[group].append({k:100*(pair['right'][k]/pair['left'][k]-1) if pair['left'][k] else None for k in metrics})
            summary={'mode':mode,'mix':mix}
            for group,pairs in result.items():
                if not pairs: continue
                summary[group]={}
                for k in metrics:
                    values=[z[k] for z in pairs if z[k] is not None]
                    if values:
                        summary[group][k]={'median_delta_pct':statistics.median(values),'min':min(values),'max':max(values)}
            print(json.dumps({'summary':summary}),flush=True)

if __name__=='__main__': main()
