#!/usr/bin/env python3
"""Linux synthetic server/retention A/A and A/B harness. No real data."""
import argparse
import collections
import datetime as dt
import hashlib
import json
import os
import pathlib
import random
import socket
import statistics
import string
import subprocess
import tempfile
import threading
import time
import urllib.request


def fixture(n, seed=117):
    rng = random.Random(seed)
    begin = dt.datetime(2026, 12, 29, 12, tzinfo=dt.timezone.utc)
    # Fixed high-entropy field makes repeated writes exceed the target despite
    # compression; short messages prevent the browser rendering giant strings.
    return [json.dumps({"time": (begin + dt.timedelta(milliseconds=i)).isoformat(),
                        "msg": f"retention-{i:05d}", "level": "INFO",
                        "service": "api" if i % 2 else "worker",
                        "request_id": f"req-{i:05d}",
                        "payload": ''.join(rng.choices(string.ascii_letters + string.digits, k=4096))},
                       separators=(',', ':')) for i in range(n)]


def port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


def request(p, path, data=None):
    body = json.dumps(data).encode() if data is not None else None
    r = urllib.request.Request(f'http://127.0.0.1:{p}{path}', data=body,
                               headers={'Content-Type': 'application/json'})
    with urllib.request.urlopen(r, timeout=15) as resp:
        return json.load(resp)


def metrics(pid):
    stat = pathlib.Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()
    cpu = (int(stat[11]) + int(stat[12])) / os.sysconf('SC_CLK_TCK')
    status = pathlib.Path(f'/proc/{pid}/status').read_text()
    rss = int(next(line.split()[1] for line in status.splitlines() if line.startswith('VmHWM:')))
    return cpu, rss


def disk(path):
    physical = apparent = 0
    for name in path.iterdir() if path.exists() else []:
        try:
            s = name.stat()
            if name.is_file():
                physical += s.st_blocks * 512
                apparent += s.st_size
        except FileNotFoundError:
            pass
    return physical, apparent


def p95(values):
    return sorted(values)[max(0, int(len(values)*.95 + .9999)-1)] if values else None


def launch(bin, d, f, age, size):
    p = port()
    cfg = d/'config.toml'
    cfg.write_text(f'[storage]\nretention_days={age}\nretention_size="{size}"\n')
    log = (d/'process.log').open('a')
    proc = subprocess.Popen([str(bin), '--db-path', str(d/'db'), '--config', str(cfg),
                             '--follow', str(f), '--from-start', '--port', str(p),
                             '--no-browser', '--all'],
                            stdin=subprocess.DEVNULL, stdout=log, stderr=log,
                            env=dict(os.environ, GOMAXPROCS='2'))
    log.close()
    return proc, p


def wait_offset(proc, p, end, deadline=70):
    finish = time.monotonic() + deadline
    while time.monotonic() < finish:
        if proc.poll() is not None:
            raise RuntimeError(f'Peek exited {proc.returncode}')
        try:
            src = request(p, '/sources')['sources']
            if len(src) == 1 and len(src[0]['generations']) == 1:
                if src[0]['generations'][0]['offset'] == end:
                    return src[0]
        except (OSError, ValueError, KeyError):
            pass
        time.sleep(.02)
    try: diagnosis=request(p,'/retention')
    except Exception: diagnosis=None
    raise RuntimeError(f'offset timeout {end}: {src if "src" in locals() else "unavailable"}; retention={diagnosis}')


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        if proc.wait(timeout=30) != 0:
            raise RuntimeError('nonzero shutdown')


def query_oracle(p, rows):
    # Retention may legitimately commit between independently consistent
    # HTTP snapshots. Wait briefly for a stable count to compare query/stats.
    for _ in range(10):
        q = request(p, '/query', {'query': '*', 'limit': len(rows)+1})
        stats = request(p, '/stats')
        assert q['total'] == len(q['logs'])
        if stats['total_logs'] == len(q['logs']):break
        time.sleep(.1)
    else:
        raise AssertionError(f"query/stats did not settle: {q['total']} / {stats['total_logs']}")
    actual = {}
    raw = {row: i for i, row in enumerate(rows)}
    offset = 0
    offsets = {}
    for row in rows:
        n = offset + len(row.encode())+1
        offsets[row] = (offset,n)
        offset = n
    generations = set()
    for entry in q['logs']:
        assert entry['raw'] in raw and entry['raw'] not in actual, 'unknown or duplicate raw'
        src = entry['source']
        assert (src['offset'],src['end']) == offsets[entry['raw']], 'bad checkpoint offset'
        generations.add(src['generation'])
        actual[entry['raw']] = entry['id']
    assert len(generations) <= 1
    assert len(set(actual.values())) == len(actual)
    kept = sorted(raw[r] for r in actual)
    suffix = kept == list(range(len(rows)-len(kept),len(rows)))
    return {'retained':len(kept),'oldest_index':kept[0] if kept else None,
            'newest_index':kept[-1] if kept else None,'suffix':suffix,
            'badger_reported_MiB':stats['db_size_mb'],
            'identity_sha256':hashlib.sha256(' '.join(str(i) for i in kept).encode()).hexdigest(),
            'retention_status':stats.get('retention')}, actual


def churn(bin, root, rows, per_cycle, size):
    with tempfile.TemporaryDirectory(prefix='peek-retention-wave-', dir=root) as t:
        d = pathlib.Path(t); f = d/'logs'; f.touch()
        proc,p = launch(bin,d,f,0,size)
        done = threading.Event()
        samples=[]; live_queries=[]; errors=[]
        def sample():
            while not done.is_set():
                samples.append(disk(d/'db'))
                done.wait(.10)
        def reader():
            while not done.is_set():
                tick=time.monotonic()
                try:
                    request(p,'/query',{'query':'service:api','limit':10})
                    live_queries.append(time.monotonic()-tick)
                except OSError:
                    pass
                except Exception as exc:
                    errors.append(str(exc))
                done.wait(.25)
        sampler=threading.Thread(target=sample,daemon=True); sampler.start()
        qthread=threading.Thread(target=reader,daemon=True); qthread.start()
        cycles=[]; sent=[]; offset=0
        try:
            wait_offset(proc,p,0)
            start=time.monotonic()
            generation=None
            for i in range(0,len(rows),per_cycle):
                batch=rows[i:i+per_cycle]
                payload=('\n'.join(batch)+'\n').encode()
                tick=time.monotonic()
                with f.open('ab') as out: out.write(payload)
                sent.extend(batch); offset+=len(payload)
                src=wait_offset(proc,p,offset)
                elapsed=time.monotonic()-tick
                if generation is None: generation=src['generations'][0]['id']
                assert generation==src['generations'][0]['id']
                # Give background cleanup time while recording actual peak.
                time.sleep(3)
                stats,_=query_oracle(p,sent)
                phys,app=disk(d/'db')
                cycles.append(dict(cycle=len(cycles)+1,offered=len(sent),committed_offset=offset,
                                   ingest_s=elapsed,disk_bytes=phys,apparent_bytes=app,**stats))
            elapsed=time.monotonic()-start
            # Last idle checkpoint catches stale physical retention.
            time.sleep(5)
            cpu,rss=metrics(proc.pid)
            done.set(); qthread.join(20)
            old_stats, old_ids=query_oracle(p,sent)
            steady,apparent=disk(d/'db')
            if errors or qthread.is_alive(): raise RuntimeError(errors)
            query_times=[]
            for i in range(12):
                tick=time.monotonic();request(p,'/query',{'query':'service:api','limit':20})
                query_times.append(time.monotonic()-tick)
            stop(proc)
            closed_disk=disk(d/'db')
            tick=time.monotonic(); proc,p=launch(bin,d,f,0,size)
            source=wait_offset(proc,p,offset)
            reopen=time.monotonic()-tick
            assert source['generations'][0]['id']==generation
            extra=json.dumps({'time':'2026-12-29T12:01:00Z','msg':'retention-restart','request_id':'restart'})
            with f.open('ab') as out:out.write((extra+'\n').encode())
            src=wait_offset(proc,p,offset+len(extra.encode())+1)
            assert src['generations'][0]['id']==generation
            time.sleep(3)
            restart_stats,new_ids=query_oracle(p,sent+[extra])
            assert extra in new_ids, 'restart append missing'
            assert all(old_ids[r]==new_ids[r] for r in old_ids.keys() & new_ids.keys()), 'surviving ID changed'
            stop(proc)
            return dict(cycles=cycles, elapsed_s=elapsed,
                        ingest_rate=len(rows)/sum(c['ingest_s'] for c in cycles),
                        cpu_s=cpu, peak_rss_kib=rss, ingest_cycle_p95_s=p95([c['ingest_s'] for c in cycles]),
                        query_p50_s=statistics.median(query_times),query_p95_s=p95(query_times),
                        live_query_p95_s=p95(live_queries),live_queries=len(live_queries),
                        peak_disk_bytes=max(x[0] for x in samples),peak_apparent_bytes=max(x[1] for x in samples),
                        steady_disk_bytes=steady,steady_apparent_bytes=apparent,closed_disk_bytes=closed_disk[0],
                        cold_reopen_s=reopen,retained=old_stats['retained'],restart_retained=restart_stats['retained'],
                        suffix=old_stats['suffix'],checkpoint_restart=True,tail_log=(d/'process.log').read_text()[-1000:])
        finally:
            done.set()
            if proc.poll() is None:proc.kill();proc.wait()
            sampler.join(2);qthread.join(20)


def idle_age(bin, root):
    with tempfile.TemporaryDirectory(prefix='peek-retention-age-',dir=root) as t:
        d=pathlib.Path(t);f=d/'logs';f.touch()
        proc,p=launch(bin,d,f,1,'0MB')
        try:
            wait_offset(proc,p,0)
            # Local runner UTC; retention is based on event timestamp.
            now=dt.datetime.now(dt.timezone.utc)
            soon=now-dt.timedelta(days=1)+dt.timedelta(seconds=8)
            rows=[json.dumps({'time':ts.isoformat(),'msg':name}) for ts,name in
                  [(soon,'expiring'),(now,'current')]]
            payload=('\n'.join(rows)+'\n').encode(); f.write_bytes(payload)
            wait_offset(proc,p,len(payload))
            start,_=query_oracle(p,rows)
            deadline=time.monotonic()+14
            expired=None
            while time.monotonic()<deadline:
                q=request(p,'/query',{'query':'*','limit':3})
                if q['total']==1 and q['logs'][0]['raw']==rows[1]:
                    expired=time.monotonic();break
                time.sleep(.3)
            end,_=query_oracle(p,rows)
            stop(proc)
            return {'initial':start['retained'],'idle_retained':end['retained'],
                    'expired_without_writes':expired is not None}
        finally:
            if proc.poll() is None:proc.kill();proc.wait()


def main():
    ap=argparse.ArgumentParser()
    ap.add_argument('baseline',type=pathlib.Path)
    ap.add_argument('candidate',type=pathlib.Path)
    ap.add_argument('--db-root',type=pathlib.Path,required=True)
    ap.add_argument('--records-per-cycle',type=int,default=1600)
    ap.add_argument('--cycles',type=int,default=3)
    ap.add_argument('--size',default='8MB')
    ap.add_argument('--aa-pairs',type=int,default=3)
    ap.add_argument('--ab-pairs',type=int,default=3)
    ap.add_argument('--age-only',action='store_true')
    a=ap.parse_args()
    base,var=a.baseline.resolve(),a.candidate.resolve()
    rows=fixture(a.records_per_cycle*a.cycles)
    print(json.dumps({'fixture_sha256':hashlib.sha256(('\n'.join(rows)+'\n').encode()).hexdigest(),
                      'records':len(rows),'input_bytes':sum(len(r.encode())+1 for r in rows),
                      'size':a.size,'binaries_bytes':[base.stat().st_size,var.stat().st_size]}),flush=True)
    if a.age_only:
        for label,b in [('baseline',base),('candidate',var)]:
            print(json.dumps(dict(idle_age(b,a.db_root),label=label)),flush=True)
        return
    for i in range(max(a.aa_pairs,a.ab_pairs)):
        for group,n,other in [('AA',a.aa_pairs,base),('AB',a.ab_pairs,var)]:
            if i>=n:continue
            order=[('left',base),('right',other)]
            if (i+(group=='AB'))%2:order.reverse()
            for label,b in order:
                out=churn(b,a.db_root,rows,a.records_per_cycle,a.size)
                print(json.dumps(dict(out,group=group,pair=i+1,arm=label)),flush=True)


if __name__=='__main__':main()
