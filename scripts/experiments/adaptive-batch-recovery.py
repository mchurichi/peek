#!/usr/bin/env python3
"""Actual Peek CLI multi-source, rotation, kill/reopen and live WS regression.

Requires Python websockets (only for this opt-in experiment).
"""
import argparse
from collections import Counter
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import threading
import time
from websockets.sync.client import connect

spec=importlib.util.spec_from_file_location('shared',Path(__file__).with_name('storage-controlled.py'))
shared=importlib.util.module_from_spec(spec);spec.loader.exec_module(shared)

def rows(tag,n,width=300):
    return [json.dumps({'timestamp':'2025-01-01T00:00:00Z','message':f'{tag}-{i} '+('x'*(width+i%30)),'request_id':f'{tag}-{i}','watch':('yes' if i%10==0 else 'no')},separators=(',',':')) for i in range(n)]
def payload(rs):return ('\n'.join(rs)+'\n').encode() if rs else b''

def run(binary,root,mode,retention_size="0KB"):
    with tempfile.TemporaryDirectory(prefix='adaptive-recovery-',dir=root) as t:
        d=Path(t);app=d/'app.log';worker=d/'worker.log';archive=d/'app.log.1'
        app.write_bytes(b'');worker.write_bytes(b'');port=shared.free_port();log=d/'server.log';p=None
        def launch(multi=False):
            argv=[str(binary),'--config',str(d/'absent.toml'),'--db-path',str(d/'db'),'--port',str(port),'--all','--retention-days','0','--retention-size',retention_size,'--no-browser','--from-start','--follow',str(app)]
            if multi:argv+=['--follow',str(worker)]
            with log.open('ab') as f:return subprocess.Popen(argv,stdin=subprocess.DEVNULL,stdout=f,stderr=f,env=dict(os.environ,GOMAXPROCS='2'))
        def await_status(check):
            deadline=time.monotonic()+30
            while time.monotonic()<deadline:
                if p.poll() is not None:raise RuntimeError(log.read_text()[-3000:])
                try:
                    sources=shared.request(port,'/sources')['sources']
                    if check(sources):return sources
                except (OSError,ValueError,KeyError,IndexError):pass
                time.sleep(.005)
            raise TimeoutError(log.read_text()[-3000:])
        def caught(sources,nbytes):
            return len(sources)==1 and len(sources[0]['generations'])>=1 and sources[0]['generations'][0]['offset']==nbytes and sources[0]['lag']==0
        def verify(rs):
            q=shared.request(port,'/query',{'query':'*','limit':len(rs)+1})
            if q['total']!=len(rs) or Counter(r['raw'] for r in q['logs'])!=Counter(rs) or len({r['id'] for r in q['logs']})!=len(rs):raise AssertionError(f'persisted records missing or duplicated: total={q["total"]}, expected={len(rs)}, count={len(q["logs"])}, missing={list((Counter(rs)-Counter(r["raw"] for r in q["logs"])).keys())[:2]}')
            return {r['raw']:r for r in q['logs']}
        def append(path,data):
            with path.open('ab') as f:f.write(data)
        def stop():
            if p.poll() is None:
                p.terminate()
                if p.wait(timeout=30)!=0:raise RuntimeError('shutdown failed')
        try:
            if mode=='multi_rotation':
                hot,cold,new,late=rows('hot',1500),rows('cold',5),rows('new',1100),rows('late',7)
                p=launch(True);await_status(lambda s:len(s)==2 and all(x['state']=='following' for x in s))
                append(app,payload(hot));append(worker,payload(cold));await_status(lambda s:len(s)==2 and all(x['lag']==0 and x['generations'][0]['offset'] in (len(payload(hot)),len(payload(cold))) for x in s))
                first=verify(hot+cold)
                app.rename(archive);app.write_bytes(payload(new));append(archive,payload(late))
                await_status(lambda s:len(s)==2 and any(x['path']==str(app) and len(x['generations'])>=2 and x['generations'][0]['offset']==len(payload(new)) and x['generations'][1]['offset']==len(payload(hot))+len(payload(late)) for x in s))
                final=verify(hot+cold+new+late)
                if any(final[k]['id']!=v['id'] for k,v in first.items()):raise AssertionError('previous ids changed')
                for seq in [hot+late,cold,new]:
                    pos=0;gens=set()
                    for raw in seq:
                        rec=final[raw];end=pos+len(raw.encode())+1;src=rec['source']
                        if [src['offset'],src['end']]!=[pos,end]:raise AssertionError('incorrect offset after rotation')
                        gens.add(src['generation']);pos=end
                    if len(gens)!=1:raise AssertionError('mixed generation')
                stop();return {'mode':mode,'records':len(final),'verified':True}
            if mode=='kill':
                rs=rows('kill',10000);data=payload(rs)
                p=launch();await_status(lambda s:caught(s,0));append(app,data)
                status=await_status(lambda s:len(s)==1 and 0<s[0]['generations'][0]['offset']<len(data))
                offset=status[0]['generations'][0]['offset'];p.kill();p.wait(timeout=10)
                p=launch();await_status(lambda s:caught(s,len(data)));final=verify(rs);pos=0
                for raw in rs:
                    end=pos+len(raw.encode())+1;src=final[raw]['source']
                    if [src['offset'],src['end']]!=[pos,end]:raise AssertionError('wrong recovery offset')
                    pos=end
                stop();return {'mode':mode,'records':len(rs),'interrupted_checkpoint':offset,'file_bytes':len(data),'verified':True}
            if mode=='live_transition':
                initial=rows('arriving',3000,1200);data=payload(initial)
                p=launch();await_status(lambda s:caught(s,0));append(app,data)
                ahead=await_status(lambda s:len(s)==1 and 0<s[0]['generations'][0]['offset']<len(data))[0]['generations'][0]['offset']
                start=time.monotonic()
                with connect(f'ws://127.0.0.1:{port}/logs',open_timeout=10,max_queue=None) as ws:
                    registration_ms=(time.monotonic()-start)*1000
                    ws.send(json.dumps({'action':'subscribe','query':'watch:yes'}));snapshot=json.loads(ws.recv(timeout=10))
                    if snapshot['type']!='results' or snapshot['total']<1 or any(r['fields']['watch']!='yes' for r in snapshot['logs']):raise AssertionError('arriving filtered snapshot incorrect')
                    await_status(lambda s:caught(s,len(data)))
                    live=rows('after-attach',1);append(app,payload(live))
                    target=json.loads(live[0])['request_id'];deadline=time.monotonic()+10
                    while True:
                        msg=json.loads(ws.recv(timeout=max(.01,deadline-time.monotonic())))
                        if msg['type']=='log' and msg['entry']['fields']['request_id']==target:break
                        if time.monotonic()>deadline:raise AssertionError('no post-attach live sentinel')
                after=rows('after-detach',1500,1200);append(app,payload(after))
                total_bytes=len(data)+len(payload(live))+len(payload(after))
                await_status(lambda s:caught(s,total_bytes));final=verify(initial+live+after)
                stop();return {'mode':mode,'records':len(final),'checkpoint_before_registration':ahead,'registration_ms':registration_ms,'snapshot_total':snapshot['total'],'verified_after_attached_and_detached':True}
            if mode in ('live_all','live_filtered','live_wide','live_small'):
                rs=rows('live',600,1200) if mode=='live_wide' else rows('live',64) if mode=='live_small' else rows('live',1500);data=payload(rs);seen=[];errors=[];acked=threading.Event();done=threading.Event()
                expected=rs[::10] if mode=='live_filtered' else rs
                p=launch();await_status(lambda s:caught(s,0))
                def subscriber():
                    try:
                        with connect(f'ws://127.0.0.1:{port}/logs',open_timeout=10,max_queue=None) as ws:
                            ws.send(json.dumps({'action':'subscribe','query':'watch:yes' if mode=='live_filtered' else '*'}))
                            initial=json.loads(ws.recv(timeout=10));assert initial['type']=='results' and initial['total']==0
                            acked.set()
                            while len(seen)<len(expected) and not done.is_set():
                                msg=json.loads(ws.recv(timeout=5))
                                if msg['type']=='log':seen.append(msg['entry'])
                    except Exception as e:errors.append(type(e).__name__+': '+str(e))
                th=threading.Thread(target=subscriber);th.start()
                if not acked.wait(timeout=10):raise RuntimeError(errors)
                append(app,data);await_status(lambda s:caught(s,len(data)));th.join(timeout=8);done.set();th.join(timeout=6)
                if th.is_alive():raise RuntimeError('subscriber did not stop')
                final=verify(rs)
                if len({x['id'] for x in seen})!=len(seen) or any(final[x['raw']]['id']!=x['id'] for x in seen):raise AssertionError('WS duplicate or uncommitted ID')
                if [x['raw'] for x in seen]!=expected[:len(seen)]:raise AssertionError('WS order/filter differs')
                with connect(f'ws://127.0.0.1:{port}/logs',open_timeout=10) as ws:
                    ws.send(json.dumps({'action':'subscribe','query':'watch:yes' if mode=='live_filtered' else '*'}));snapshot=json.loads(ws.recv(timeout=10))
                    if snapshot['type']!='results' or snapshot['total']!=len(expected) or len(snapshot['logs'])!=min(100,len(expected)):raise AssertionError('reconnect snapshot incorrect')
                stop();return {'mode':mode,'records':len(rs),'expected_live':len(expected),'delivered_live':len(seen),'disconnect':errors,'reconnect_verified':True,'storage_verified':True}
            raise ValueError(mode)
        finally:
            if p and p.poll() is None:p.kill();p.wait()

def main():
    ap=argparse.ArgumentParser(description=__doc__);ap.add_argument('--root',required=True,type=Path);ap.add_argument('--base',required=True,type=Path);ap.add_argument('--variant',required=True,type=Path);ap.add_argument('--pairs',type=int,default=3);ap.add_argument('--retention-size',default='0KB');ap.add_argument('--modes',nargs='+',default=['multi_rotation','kill','live_filtered','live_all','live_wide','live_small','live_transition']);a=ap.parse_args()
    for mode in a.modes:
        for i in range(a.pairs):
            arms=[('base',a.base),('variant',a.variant)]
            if i%2:arms.reverse()
            for name,bin in arms:
                print(json.dumps({'arm':name,'pair':i+1,**run(bin.resolve(),a.root,mode,a.retention_size)}),flush=True)
if __name__=='__main__':main()
