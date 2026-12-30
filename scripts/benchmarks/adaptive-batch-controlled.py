#!/usr/bin/env python3
"""Peek catch-up experiment: equal offered query schedule and fixed historical scan.

Compare separately built, exact-source binaries; this Linux harness never opens real DBs.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import datetime as dt
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import random
import statistics
import subprocess
import tempfile
import time

spec = importlib.util.spec_from_file_location('shared', Path(__file__).with_name('adaptive-helpers.py'))
shared = importlib.util.module_from_spec(spec)
spec.loader.exec_module(shared)


def historical_fixture(n=2048):
    rng = random.Random(102)
    rows = []
    for i in range(n):
        ts = (dt.datetime(2024, 1, 1, tzinfo=dt.timezone.utc) + dt.timedelta(seconds=i)).isoformat().replace('+00:00', 'Z')
        rows.append(json.dumps({'timestamp': ts, 'level': 'INFO', 'message': 'historical ' + str(i) + ' x' * rng.randrange(16, 150), 'service': ('api' if i % 2 == 0 else 'web'), 'request_id': f'history-{i}', 'nested': {'number': i, 'ok': True}}, separators=(',', ':')))
    return rows


def payload(rows):
    return ('\n'.join(rows)+'\n').encode()


def run(binary, history, backlog, root, count, interval):
    history_data, backlog_data = payload(history), payload(backlog)
    with tempfile.TemporaryDirectory(prefix='adaptive-', dir=root) as tmp:
        d = Path(tmp)
        src = d / 'app.log'; src.write_bytes(history_data)
        port = shared.free_port()
        log = d / 'peek.log'
        argv = [str(binary), '--config', str(d/'missing.toml'), '--db-path', str(d/'db'), '--port', str(port), '--no-browser', '--all', '--retention-days', '0', '--retention-size', '0KB', '--format', 'auto', '--follow', str(src), '--from-start']
        with log.open('wb') as f:
            p = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=f, stderr=f, env=dict(os.environ, GOMAXPROCS='2'))
        target = len(history_data) + len(backlog_data)
        def offset():
            status = shared.request(port, '/sources')['sources']
            return status[0]['generations'][0]['offset'] if len(status) == 1 and status[0].get('generations') else -1
        def wait_offset(target_offset):
            deadline = time.monotonic()+120
            while time.monotonic()<deadline:
                if p.poll() is not None:
                    raise RuntimeError(log.read_text()[-2000:])
                try:
                    if offset() == target_offset:
                        return time.perf_counter()
                except (OSError, ValueError, KeyError, IndexError):
                    pass
                time.sleep(.01)
            raise TimeoutError(log.read_text()[-2000:])
        request = {'query':'service:api', 'start':'2024-01-01T00:00:00Z','end':'2024-01-02T00:00:00Z','limit':10}
        expected = len(history)//2
        def query_at(scheduled):
            time.sleep(max(0,scheduled-time.perf_counter()))
            start = time.perf_counter()
            result = shared.request(port, '/query', request)
            end = time.perf_counter()
            if result['total'] != expected or len(result['logs']) != 10 or any(not x['fields']['request_id'].startswith('history-') for x in result['logs']):
                raise AssertionError('historical query oracle differs')
            return {'scheduled':scheduled,'start':start,'end':end,'response_ms':(end-start)*1000,'offered_ms':(end-scheduled)*1000,'server_ms':result['took_ms']}
        try:
            wait_offset(len(history_data))
            # Warm the identical historical query and verify result before timed append.
            for _ in range(3): query_at(time.perf_counter())
            cpu_start,_ = shared.process_metrics(p.pid)
            t0=time.perf_counter()
            with src.open('ab') as f: f.write(backlog_data)
            # Fixed count/rate of offered queries, independent of ingestion speed.
            # Executor caps client concurrency; offer→completion includes queuing.
            with ThreadPoolExecutor(max_workers=4) as pool:
                futs=[pool.submit(query_at,t0+.05+i*interval) for i in range(count)]
                complete=wait_offset(target)
                cpu_end,rss=shared.process_metrics(p.pid)
                samples=[f.result(timeout=120) for f in futs]
            cpu_total,rss_total=shared.process_metrics(p.pid)
            active=[q for q in samples if q['start'] < complete]
            # Active-start cohort is descriptive: completion depends on variant.
            disk_stats = [path.stat() for path in (d / 'db').rglob('*') if path.is_file()]
            _, ids=shared.verify(port, history+backlog, True)
            if len(ids) != len(history)+len(backlog): raise AssertionError('incorrect count')
            p.terminate()
            if p.wait(timeout=25)!=0: raise RuntimeError('non-zero shutdown')
            elapsed=complete-t0
            return {'db_logical_bytes':sum(s.st_size for s in disk_stats),'db_allocated_bytes':sum(s.st_blocks*512 for s in disk_stats),'elapsed_s':elapsed,'cpu_s':cpu_end-cpu_start,'cpu_full_s':cpu_total-cpu_start,'rss_kib':rss,'rss_full_kib':rss_total,'logs_s':len(backlog)/elapsed,'active_query_count':len(active),'query_count':len(samples),'offered_p95_ms':shared.p95([q['offered_ms'] for q in samples]),'response_p95_ms':shared.p95([q['response_ms'] for q in samples]),'active_p95_ms':shared.p95([q['response_ms'] for q in active]),'server_p95_ms':shared.p95([q['server_ms'] for q in samples]),'schedule_delay_max_ms':max(((q['start']-q['scheduled'])*1000 for q in samples),default=0),'raw_queries':[dict(scheduled_ms=(q['scheduled']-t0)*1000,start_ms=(q['start']-t0)*1000,end_ms=(q['end']-t0)*1000,response_ms=q['response_ms'],offered_ms=q['offered_ms'],server_ms=q['server_ms']) for q in samples]}
        finally:
            if p.poll() is None: p.kill();p.wait()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--root', type=Path, required=True)
    parser.add_argument('--base', type=Path, required=True)
    parser.add_argument('variants', nargs='+', metavar='LABEL=PATH')
    parser.add_argument('--records',type=int,default=8000)
    parser.add_argument('--queries',type=int,default=24)
    parser.add_argument('--interval',type=float,default=.15)
    parser.add_argument('--aa',type=int,default=3)
    parser.add_argument('--pairs',type=int,default=3)
    args=parser.parse_args()
    history=historical_fixture(); backlog=shared.fixture(args.records,'mixed',102)
    binaries={'A':args.base.resolve(), **{v.split('=',1)[0]:Path(v.split('=',1)[1]).resolve() for v in args.variants}}
    print(json.dumps({'meta':{'history_records':len(history),'history_sha256':hashlib.sha256(payload(history)).hexdigest(),'backlog_records':len(backlog),'backlog_sha256':hashlib.sha256(payload(backlog)).hexdigest(),'backlog_bytes':len(payload(backlog)),'queries':args.queries,'interval_s':args.interval,'binaries':{n:{'sha256':hashlib.sha256(p.read_bytes()).hexdigest(),'bytes':p.stat().st_size} for n,p in binaries.items()}}}),flush=True)
    for label,binary in binaries.items():
        print(json.dumps({'warmup':label, **run(binary,history,backlog,args.root,args.queries,args.interval)}),flush=True)
    groups=['AA']+list(binaries.keys())[1:]
    for i in range(max(args.aa,args.pairs)):
        # Rotate candidate order each round and alternate A/B ordering.
        order=groups[i%len(groups):]+groups[:i%len(groups)]
        for group in order:
            if i>=(args.aa if group=='AA' else args.pairs):continue
            arms=[('left',binaries['A']),('right',binaries['A' if group=='AA' else group])]
            if (i+groups.index(group))%2: arms.reverse()
            for arm,binary in arms:
                result=run(binary,history,backlog,args.root,args.queries,args.interval)
                print(json.dumps({'group':group,'pair':i+1,'arm':arm,**result}),flush=True)

if __name__=='__main__':main()
