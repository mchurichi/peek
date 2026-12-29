#!/usr/bin/env python3
"""Paired CLI experiments: exact source checkpoints, no /health in timed interval."""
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
    with urllib.request.urlopen(req, timeout=15) as r:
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

def run(binary, rows, mode, root, inspect=None, live_query=True):
    with tempfile.TemporaryDirectory(prefix='peek-storage-exp-',dir=root) as temp:
        d=pathlib.Path(temp); file=d/'input.log'
        payload=('\n'.join(rows)+'\n').encode()
        file.write_bytes(b'' if mode=='burst' else payload)
        port=free_port(); logpath=d/'server.log'
        args=[str(binary),'--config',str(d/'absent.toml'),'--db-path',str(d/'db'),'--port',str(port),'--no-browser','--all','--retention-days','0','--format','auto']
        args += ['--no-follow'] if mode=='stdin' else ['--follow',str(file),'--from-start']
        def launch(stdin=False):
            with logpath.open('wb') as log, file.open('rb') as inp:
                return subprocess.Popen(args,stdin=inp if stdin else subprocess.DEVNULL,stdout=log,stderr=log,env=dict(os.environ,GOMAXPROCS='2'))
        def await_offset(p, offset, stdin=False):
            deadline=time.perf_counter()+120
            while time.perf_counter()<deadline:
                if p.poll() is not None:
                    raise RuntimeError(logpath.read_text()[-4000:])
                if stdin:
                    logs=logpath.read_text(errors='replace')
                    if 'Stdin complete. Server still running.' in logs:
                        if 'Stdin store failed' in logs or 'Skipping invalid stdin line' in logs: raise RuntimeError(logs[-4000:])
                        return
                else:
                    try:
                        sources=request(port,'/sources')['sources']
                        if len(sources)==1 and sources[0]['state']=='following' and sources[0]['lag']==0:
                            gens=sources[0]['generations']
                            if len(gens)==1 and gens[0]['offset']==offset: return
                    except (OSError,ValueError): pass
                time.sleep(.005)
            raise RuntimeError('timeout '+logpath.read_text()[-4000:])
        def stop(p):
            if p.poll() is None:
                p.terminate()
                if p.wait(timeout=20)!=0: raise RuntimeError('nonzero shutdown')
        done=threading.Event(); live_queries=[]; errors=[]
        def reader():
            # Fixed 5 Hz target, sequential request per client. No full health scans.
            while not done.is_set():
                start=time.perf_counter()
                try:
                    request(port,'/query',{'query':'service:api','limit':10})
                    live_queries.append(time.perf_counter()-start)
                except OSError:
                    # Expected before listener is bound. Exclude connection refusals.
                    pass
                except Exception as e: errors.append(str(e))
                done.wait(max(0,.2-(time.perf_counter()-start)))
        start=time.perf_counter()
        p=launch(mode=='stdin')
        th=threading.Thread(target=reader,daemon=True) if live_query else None
        if th: th.start()
        visibility=[]
        try:
            if mode=='burst':
                await_offset(p,0)
                measured_start=time.perf_counter()
                offset=0
                for i in range(0,len(rows),30):
                    batch=('\n'.join(rows[i:i+30])+'\n').encode()
                    tick=time.perf_counter()
                    with file.open('ab') as f: f.write(batch)
                    offset+=len(batch)
                    await_offset(p,offset)
                    visibility.append(time.perf_counter()-tick)
            else:
                measured_start=start
                await_offset(p,len(payload),mode=='stdin')
            elapsed=time.perf_counter()-measured_start
            cpu,rss=process_metrics(p.pid)
            done.set()
            if th: th.join(timeout=20)
            if errors or (th and th.is_alive()): raise RuntimeError(errors)
            # Full count and exact offsets checked only outside timed interval.
            _,ids=verify(port,rows,mode!='stdin')
            qlat=[]
            for q in ['service:api','service:worker','level:WARN','*','request_id:"req-1"']*3:
                tick=time.perf_counter(); request(port,'/query',{'query':q,'limit':10})
                qlat.append(time.perf_counter()-tick)
            stop(p)
            # Physical allocated file blocks after graceful close.
            disk_bytes=sum(f.stat().st_blocks*512 for f in (d/'db').rglob('*') if f.is_file())
            size_bytes=sum(f.stat().st_size for f in (d/'db').rglob('*') if f.is_file())
            live={}
            if inspect:
                live=json.loads(subprocess.check_output([str(inspect),str(d/'db')]))
                if live.pop('records')!=len(rows):raise AssertionError('live record count differs')
            if mode!='stdin':
                extra='{"timestamp":"2025-01-01T03:00:00Z","message":"recovered offline append","request_id":"restart","nested":{"ok":true}}'
                with file.open('ab') as f: f.write((extra+'\n').encode())
                p=launch()
                await_offset(p,len(payload)+len(extra.encode())+1)
                _,new_ids=verify(port,rows+[extra],True)
                if not ids < new_ids: raise AssertionError('existing IDs did not persist')
                stop(p)
            return dict(elapsed_s=elapsed,cpu_s=cpu,rss_kib=rss,logs_s=len(rows)/elapsed,
                query_p95_s=p95(qlat), concurrent_p95_s=p95(live_queries),concurrent_queries=len(live_queries),
                visibility_p95_s=p95(visibility),disk_bytes=disk_bytes,apparent_bytes=size_bytes,
                records=len(rows),recovery_verified=mode!='stdin',**live)
        finally:
            done.set()
            if p.poll() is None: p.kill();p.wait()
            if th: th.join(timeout=20)

def main():
    ap=argparse.ArgumentParser()
    ap.add_argument('baseline',type=pathlib.Path);ap.add_argument('variant',type=pathlib.Path)
    ap.add_argument('--modes',nargs='+',choices=['follow','burst','stdin'],default=['follow','burst'])
    ap.add_argument('--follow-records',type=int,default=4000);ap.add_argument('--burst-records',type=int,default=240)
    ap.add_argument('--stdin-records',type=int,default=1200)
    ap.add_argument('--aa-pairs',type=int,default=3);ap.add_argument('--ab-pairs',type=int,default=5)
    ap.add_argument('--db-root',type=pathlib.Path,required=True)
    ap.add_argument('--inspect',type=pathlib.Path)
    ap.add_argument('--no-live-query',action='store_true',help='Measure ingestion without concurrent /query requests; still verify all records and post-ingestion query latency')
    a=ap.parse_args();b,v=a.baseline.resolve(),a.variant.resolve()
    metrics=['elapsed_s','cpu_s','rss_kib','logs_s','query_p95_s','concurrent_p95_s','visibility_p95_s','disk_bytes','apparent_bytes']+(['live_value_bytes','live_key_bytes'] if a.inspect else [])
    for mode in a.modes:
        n={'follow':a.follow_records,'burst':a.burst_records,'stdin':a.stdin_records}[mode]
        rows=fixture(n,'mixed',seed=102)
        print(json.dumps(dict(mode=mode,fixture_sha256=hashlib.sha256(('\n'.join(rows)+'\n').encode()).hexdigest(),records=n,live_query=not a.no_live_query,binary_bytes=[b.stat().st_size,v.stat().st_size])),flush=True)
        for bin,label in [(b,'A'),(v,'B')]:
            print(json.dumps(dict(run(bin,rows,mode,a.db_root,a.inspect,not a.no_live_query),mode=mode,warmup=label)),flush=True)
        groups={'AA':[],'AB':[]}
        for i in range(max(a.aa_pairs,a.ab_pairs)):
            for group,count,other in [('AA',a.aa_pairs,b),('AB',a.ab_pairs,v)]:
                if i>=count:continue
                order=[('left',b),('right',other)]
                if (i+(group=='AB'))%2: order.reverse()
                pair={}
                for label,bin in order:
                    pair[label]=run(bin,rows,mode,a.db_root,a.inspect,not a.no_live_query)
                    print(json.dumps(dict(pair[label],mode=mode,group=group,pair=i+1,arm=label)),flush=True)
                groups[group].append(pair)
        summary={}
        for group,pairs in groups.items():
            summary[group]={}
            for k in metrics:
                samples=[(p['left'][k],p['right'][k]) for p in pairs if p['left'][k] and p['right'][k]]
                if not samples:continue
                ds=[100*(r/l-1) for l,r in samples]
                summary[group][k]=dict(left=statistics.median(l for l,r in samples),right=statistics.median(r for l,r in samples),delta=statistics.median(ds),min=min(ds),max=max(ds))
        print(json.dumps(dict(mode=mode,summary=summary)),flush=True)

if __name__=='__main__':main()
