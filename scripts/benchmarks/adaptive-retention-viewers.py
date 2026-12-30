#!/usr/bin/env python3
"""Measure actual WebSocket handshake separately from initial query during retention."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import datetime as dt
import importlib.util
import json
from pathlib import Path
import random
import subprocess
import tempfile
import time
from websockets.sync.client import connect

spec = importlib.util.spec_from_file_location('shared', Path(__file__).with_name('adaptive-helpers.py'))
shared = importlib.util.module_from_spec(spec)
spec.loader.exec_module(shared)

def corpus(n):
    rng = random.Random(102)
    start = dt.datetime(2025, 1, 1, tzinfo=dt.timezone.utc)
    return [json.dumps({'timestamp':(start+dt.timedelta(seconds=i)).isoformat(),
        'level':'INFO','message':rng.randbytes(750).hex(),'request_id':f'ret-{i}',
        'watch':'yes' if i==n-1 else 'no'},separators=(',',':')) for i in range(n)]

def run(binary, rows, root, viewer):
    data=('\n'.join(rows)+'\n').encode()
    with tempfile.TemporaryDirectory(prefix='adaptive-retention-',dir=root) as tmp:
        d=Path(tmp); src=d/'app.log'; src.write_bytes(b''); db=d/'db'; port=shared.free_port(); log=d/'app.log.err'
        argv=[str(binary),'--config',str(d/'missing.toml'),'--db-path',str(db),'--port',str(port),'--all','--retention-days','0','--retention-size','8MB','--format','auto','--no-browser','--from-start','--follow',str(src)]
        def launch():
            with log.open('ab') as f:
                return subprocess.Popen(argv,stdin=subprocess.DEVNULL,stdout=f,stderr=f)
        def wait_offset(want):
            deadline=time.monotonic()+120
            while time.monotonic()<deadline:
                if p.poll() is not None: raise RuntimeError(log.read_text()[-5000:])
                try:
                    sources=shared.request(port,'/sources')['sources']
                    if len(sources)==1 and sources[0]['generations'][0]['offset']==want: return
                except (OSError,ValueError,KeyError,IndexError): pass
                time.sleep(.005)
            raise TimeoutError(log.read_text()[-5000:])
        def stop():
            p.terminate()
            if p.wait(timeout=40)!=0: raise RuntimeError(log.read_text()[-5000:])
        ws_url=f'ws://127.0.0.1:{port}/logs'
        active=None; p=launch()
        try:
            wait_offset(0)
            if viewer:
                active=connect(ws_url,open_timeout=60,max_queue=None)
                active.send(json.dumps({'action':'subscribe','query':'watch:yes'}))
                result=json.loads(active.recv(timeout=60))
                assert result['type']=='results' and result['total']==0, result
            old_ready={path.parent.name for path in db.glob('gen-*/READY')}
            assert len(old_ready)==1,old_ready
            t0=time.perf_counter()
            with src.open('ab') as f: f.write(data)
            # Trigger on an observed, actual copy-on-compact generation,
            # not merely on elapsed time or expected retention thresholds.
            deadline=time.monotonic()+90
            staging=None
            while time.monotonic()<deadline:
                stages=[path for path in db.glob('gen-*/STAGING') if path.parent.name not in old_ready]
                if stages:
                    staging=stages[0]; break
                if p.poll() is not None: raise RuntimeError(log.read_text()[-5000:])
                time.sleep(.001)
            if staging is None: raise AssertionError('no retention compaction observed')
            observed=time.perf_counter()
            def probe(i):
                offer=observed+.008*i
                time.sleep(max(0,offer-time.perf_counter()))
                begin=time.perf_counter()
                compaction_at_start=staging.exists()
                with connect(ws_url,open_timeout=60,max_queue=None) as ws:
                    registered=time.perf_counter()
                    ws.send(json.dumps({'action':'subscribe','query':'watch:never'}))
                    snap=json.loads(ws.recv(timeout=90))
                    completed=time.perf_counter()
                    assert snap['type']=='results' and snap['total']==0 and not snap['logs'],snap
                return dict(handshake_ms=(registered-begin)*1000,snapshot_ms=(completed-registered)*1000,
                    offered_ms=(completed-offer)*1000,compaction_at_start=compaction_at_start)
            with ThreadPoolExecutor(max_workers=4) as pool:
                probes=list(pool.map(probe,range(4)))
            wait_offset(len(data))
            ingested=time.perf_counter()
            if viewer:
                while True:
                    item=json.loads(active.recv(timeout=30))
                    if item['type']=='log':
                        assert item['entry']['fields']['request_id']==f'ret-{len(rows)-1}',item
                        break
                active.close();active=None
            # Query all retained rows. Intentional oldest-first eviction may
            # retain different counts because compression varies by framing.
            # Correctness is the exact raw suffix, unique IDs, source offsets
            # and persistence after reopening, not equal deletion counts.
            q=shared.request(port,'/query',{'query':'*','limit':len(rows)+1})
            total=q['total']
            assert 0<total<len(rows) and len(q['logs'])==total,total
            raw={x['raw']:x for x in q['logs']}
            assert len(raw)==total and set(raw)==set(rows[-total:]),'retained rows are not exact suffix'
            assert len({x['id'] for x in raw.values()})==total,'duplicate IDs'
            pos=len(data)-len(('\n'.join(rows[-total:])+'\n').encode())
            for row in rows[-total:]:
                end=pos+len(row.encode())+1
                assert raw[row]['source']['offset']==pos and raw[row]['source']['end']==end,'checkpoint offset mismatch'
                pos=end
            latest=raw[rows[-1]]['id']; stop()
            p=launch(); wait_offset(len(data))
            q=shared.request(port,'/query',{'query':f'request_id:"ret-{len(rows)-1}"','limit':2})
            assert q['total']==1 and q['logs'][0]['id']==latest,'latest ID changed on reopen'
            stop()
            return dict(active_viewer=viewer,records=len(rows),retained=total,elapsed_s=ingested-t0,
                staging=staging.parent.name,compaction_observed_s=observed-t0,
                probes=probes,verified=True)
        finally:
            if active is not None: active.close()
            if p.poll() is None: p.kill();p.wait()

def main():
    ap=argparse.ArgumentParser(description=__doc__)
    ap.add_argument('--root',type=Path,required=True)
    ap.add_argument('--base',type=Path,required=True)
    ap.add_argument('--variant',type=Path,required=True)
    ap.add_argument('--pairs',type=int,default=3)
    ap.add_argument('--records',type=int,default=20000)
    a=ap.parse_args(); rows=corpus(a.records)
    for viewer in (False,True):
        for i in range(a.pairs):
            arms=[('base',a.base),('variant',a.variant)]
            if i%2: arms.reverse()
            for arm,binary in arms:
                print(json.dumps({'arm':arm,'pair':i+1,**run(binary.resolve(),rows,a.root,viewer)}),flush=True)

if __name__=='__main__': main()
