#!/usr/bin/env python3
"""Linux CLI storage comparison. Deterministic data, equivalent durability/retention.
No real data or network beyond the isolated loopback Peek instance.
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
import resource
import socket
import struct
import subprocess
import tempfile
import time
import urllib.request

UTC = dt.timezone.utc
EPOCH = dt.datetime(2025, 1, 1, tzinfo=UTC)
SUITES = [
    ('stdin-small-mixed', 'stdin', 'mixed', 600),
    ('follow-structured', 'follow', 'structured', 20000),
    ('follow-text-heavy', 'follow', 'text', 20000),
    ('follow-large-mixed', 'follow', 'mixed', 100000),
]

def emit(obj): print(json.dumps(obj, sort_keys=True), flush=True)

def stamp(i): return (EPOCH + dt.timedelta(seconds=i//4)).isoformat().replace('+00:00','Z')

def fixture(n, mix):
    rng=random.Random(11802)
    rows=[]
    for i in range(n):
        kind=i%10
        mode='json' if kind < {'structured':10,'mixed':6,'text':1}[mix] else (
             'logfmt' if kind < {'structured':10,'mixed':9,'text':3}[mix] else 'plain')
        width=rng.choice((32,96,256,768,1536))
        # Mixed repeatable and seeded high-entropy data; no random clock.
        payload=('x'*width if i%5 else rng.randbytes(width//2).hex())
        msg=f'row-{i} café event {payload}'
        level=['INFO','WARN','ERROR','DEBUG'][i%4]
        if mode=='json':
            fields={'service':['api','db','worker'][i%3],'request_id':f'req-{i}',
                    'tenant':i%127,'nested':{'ok':True,'i':i,'tags':['edge','café']}}
            raw=json.dumps({'time':stamp(i),'level':level,'message':msg,**fields},ensure_ascii=False,separators=(',',':'))
        elif mode=='logfmt':
            fields={'service':['api','db','worker'][i%3],'request_id':f'req-{i}'}
            raw=f'time={stamp(i)} level={level} service={fields["service"]} request_id=req-{i} msg="{msg}"'
        else:
            level='';fields={};raw=msg
        rows.append((raw,msg,level,fields,i,mode))
    # A small out-of-order subset while retaining temporal locality. The
    # baseline's storage key order must still be reproduced exactly.
    for i in range(0,n,97):
        j=min(i+13,n-1); rows[i],rows[j]=rows[j],rows[i]
    return rows

def port():
    with socket.socket() as s:
        s.bind(('127.0.0.1',0));return s.getsockname()[1]

def req(p,path,payload=None,timeout=60):
    data=json.dumps(payload).encode() if payload is not None else None
    r=urllib.request.Request(f'http://127.0.0.1:{p}{path}',data=data,headers={'Content-Type':'application/json'})
    with urllib.request.urlopen(r,timeout=timeout) as resp:
        data=resp.read()
    return json.loads(data) if path!="/" else data

def metrics(pid):
    stat=Path(f'/proc/{pid}/stat').read_text().rsplit(')',1)[1].split()
    status=Path(f'/proc/{pid}/status').read_text().splitlines()
    vals={l.split(':')[0]:int(l.split()[1]) for l in status if l.startswith(('VmRSS:','VmHWM:'))}
    return {'cpu_s':(int(stat[11])+int(stat[12]))/os.sysconf('SC_CLK_TCK'),
            'rss_kib':vals.get('VmRSS',0),'peak_rss_kib':vals.get('VmHWM',0)}

def disk(path):
    files=[p.stat() for p in path.rglob('*') if p.is_file()]
    return {'logical_bytes':sum(x.st_size for x in files),'allocated_bytes':sum(x.st_blocks*512 for x in files),'files':len(files)}

def await_ready(proc,p,log):
    start=time.perf_counter()
    while time.perf_counter()-start<120:
        if proc.poll() is not None: raise RuntimeError(log.read_text()[-3000:])
        try:
            with socket.create_connection(('127.0.0.1',p),timeout=.2): pass
            return time.perf_counter()-start
        except OSError: time.sleep(.01)
    raise TimeoutError('listener not ready')

def await_done(proc,p,path,log,follow):
    deadline=time.perf_counter()+240
    size=path.stat().st_size
    while time.perf_counter()<deadline:
        if proc.poll() is not None: raise RuntimeError(log.read_text()[-3000:])
        if follow:
            try:
                ss=req(p,'/sources',timeout=.5)['sources']
                if len(ss)==1 and ss[0]['state']=='following':
                    active=next((g for g in ss[0].get('generations',[]) if g['state']=='active'),None)
                    if active and active['offset']==size and active['size']==size and active['rejected']==0 and ss[0]['lag']==0: return
            except (OSError,ValueError,KeyError,StopIteration): pass
        else:
            text=log.read_text(errors='replace')
            if 'Stdin complete. Server still running.' in text:
                assert 'Stdin store failed' not in text and 'Skipping invalid stdin line' not in text
                return
        time.sleep(.01)
    raise TimeoutError('commit completion not observed: '+log.read_text()[-1500:])

def query(p,q='*',limit=100,offset=0,start=None,end=None):
    body={'query':q,'limit':limit,'offset':offset}
    if start is not None: body['start']=start
    if end is not None: body['end']=end
    return req(p,'/query',body)

def ns(ts):
    # Order RFC3339Nano timestamps numerically without rounding ties in ns.
    m=re.fullmatch(r'(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(Z|[+-]\d\d:\d\d)',ts)
    assert m,ts
    secs=int(dt.datetime.fromisoformat(m[1]+m[3].replace('Z','+00:00')).timestamp())
    return secs*1_000_000_000+int((m[2] or '').ljust(9,'0'))

def verify(p,rows,follow,offsets=None,prior=None):
    logs=query(p,limit=len(rows)+1)
    assert logs['total']==len(rows)==len(logs['logs']),(logs['total'],len(logs['logs']),len(rows))
    expected={r[0]:r for r in rows}
    seen=set(); previous=None; ids={}
    for x in logs['logs']:
        raw=x['raw'];r=expected[raw]
        assert raw not in seen,raw[:80];seen.add(raw)
        assert (x['message'],x['level'],x['fields'])==r[1:4],(raw[:80],x['message'][:80],x['fields'],r[3])
        if r[5]!='plain': assert ns(x['timestamp'])==ns(stamp(r[4])),x['timestamp']
        key=(ns(x['timestamp']),x['id'])
        assert previous is None or key>previous,(key,previous)
        previous=key
        ids[raw]=x['id']
        if follow and offsets is not None:
            assert (x['source']['offset'],x['source']['end'])==offsets[raw],x['source']
    assert len(set(ids.values()))==len(ids)
    if prior is not None:
        assert all(ids[k]==v for k,v in prior.items() if k in expected)
    return ids

def p95(xs):
    return sorted(xs)[max(0,(95*len(xs)+99)//100-1)]

def measure_queries(p,rows,proc):
    structured=[r for r in rows if r[5]!='plain']
    target=structured[len(structured)//2]
    n=len(rows); last=(n-1)//4
    ranges=[
      ('all','*',None,None,n,0),
      ('exact',f'request_id:"req-{target[4]}"',None,None,1,0),
      ('level-error','level:ERROR',None,None,sum(r[2]=='ERROR' for r in rows),0),
      ('old-range','*',stamp(0),stamp(39),sum(r[5]!='plain' and r[4]//4<=9 for r in rows),0),
      ('recent-range','*',stamp(max(0,last-9)*4),stamp(last*4),sum(r[5]!='plain' and r[4]//4>=last-9 for r in rows),0),
      ('offset','*',None,None,n,min(200,n//3))
    ]
    data={name:[] for name,*_ in ranges}
    before=metrics(proc.pid)
    for i in range(7):
        for name,q,start,end,total,offset in ranges[i%len(ranges):]+ranges[:i%len(ranges)]:
            t=time.perf_counter()
            result=query(p,q,limit=100,offset=offset,start=start,end=end)
            elapsed=time.perf_counter()-t
            assert result['total']==total,(name,total,result['total'])
            assert len(result['logs'])==min(100,max(0,total-offset))
            data[name].append(elapsed*1000)
    after=metrics(proc.pid)
    return {'p95_ms':{k:p95(v) for k,v in data.items()},'samples_ms':data,
            'cpu_s':after['cpu_s']-before['cpu_s'],'peak_rss_kib':after['peak_rss_kib']}

class WS:
    """Minimal RFC6455 test client for the isolated localhost server."""
    def __init__(self,p):
        import base64
        self.s=socket.create_connection(('127.0.0.1',p),timeout=10)
        self.s.settimeout(15);self.f=self.s.makefile('rb')
        key=base64.b64encode(b'segments-fixture').decode()
        self.s.sendall((f'GET /logs HTTP/1.1\r\nHost: 127.0.0.1:{p}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n').encode())
        assert b'101' in self.f.readline()
        while self.f.readline() not in (b'\r\n',b''): pass
    def send(self,obj):
        buf=json.dumps(obj).encode();assert len(buf)<126
        mask=b'ABCD'
        self.s.sendall(bytes((0x81,0x80|len(buf)))+mask+bytes(b^mask[i%4] for i,b in enumerate(buf)))
    def read(self):
        parts=[]
        while True:
            head=self.f.read(2);assert len(head)==2
            final=bool(head[0]&128);op=head[0]&15;size=head[1]&127
            if size==126:size=struct.unpack('!H',self.f.read(2))[0]
            elif size==127:size=struct.unpack('!Q',self.f.read(8))[0]
            body=self.f.read(size);assert len(body)==size
            if op==9:
                mask=b'ABCD';assert size<126
                self.s.sendall(bytes((0x8a,0x80|size))+mask+bytes(v^mask[i%4] for i,v in enumerate(body)))
                continue
            if op==8:raise RuntimeError('websocket disconnected')
            assert op==(0 if parts else 1),(op,size)
            parts.append(body)
            if final:return json.loads(b''.join(parts))
    def close(self):
        self.f.close();self.s.close()

def run(binary,rows,mode,root,maintenance):
    with tempfile.TemporaryDirectory(prefix='peek-segments-',dir=root) as scratch:
        d=Path(scratch);db=d/'db';log=d/'process.log';path=d/'app.log';cfg=d/'config.toml'
        data=''.join(r[0]+'\n' for r in rows).encode()
        path.write_bytes(data)
        cfg.write_text('[storage]\nretention_size = "0KB"\nretention_days = 0\n')
        offset=0;offsets={}
        for r in rows:
            end=offset+len(r[0].encode())+1;offsets[r[0]]=(offset,end);offset=end
        p=port();follow=mode=='follow'
        args=[str(binary),'--config',str(cfg),'--db-path',str(db),'--port',str(p),'--no-browser','--all','--retention-days','0','--retention-size','0KB']
        if follow:args+=['--follow',str(path),'--from-start']
        else:args+=['--no-follow']
        def launch():
            with log.open('wb') as out,path.open('rb') as inp:
                return subprocess.Popen(args,stdin=subprocess.DEVNULL if follow else inp,stdout=out,stderr=out,env=dict(os.environ,GOMAXPROCS='2'))
        def stop(proc,crash=False):
            (proc.kill if crash else proc.terminate)()
            rc=proc.wait(timeout=30)
            if not crash:assert rc==0,(rc,log.read_text()[-1500:])
        start=time.perf_counter();proc=launch()
        try:
            startup=await_ready(proc,p,log)
            await_done(proc,p,path,log,follow)
            elapsed=time.perf_counter()-start
            result={'startup_s':startup,'elapsed_s':elapsed,'logs_s':len(rows)/elapsed,**metrics(proc.pid),'live_disk':disk(db)}
            result['queries']=measure_queries(p,rows,proc)
            ids=verify(p,rows,follow,offsets if follow else None)
            if follow:
                # Subscribe and verify actual post-commit websocket visibility.
                ws=WS(p);live=[]
                try:
                    ws.send({'action':'subscribe','query':'*'})
                    initial=ws.read()
                    assert initial['type']=='results',initial
                    base_count=len(rows)
                    for i in range(5):
                        msg=f'live-probe-{i}'
                        idx=base_count+i
                        raw=json.dumps({'time':stamp(idx),'message':msg,'level':'INFO','request_id':msg},separators=(',',':'))
                        r=(raw,msg,'INFO',{'request_id':msg},idx,'json')
                        t=time.perf_counter()
                        with path.open('ab') as f:f.write((raw+'\n').encode());f.flush()
                        while True:
                            event=ws.read()
                            if event['type']=='log' and event['entry']['raw']==raw:break
                        live.append((time.perf_counter()-t)*1000)
                        rows=rows+[r]
                        # Index from a dedicated immutable counter instead of growing base count.
                        end=offset+len(raw.encode())+1;offsets[raw]=(offset,end);offset=end
                    await_done(proc,p,path,log,True)
                    ids=verify(p,rows,True,offsets,ids)
                    result['live_p95_ms']=p95(live);result['live_ms']=live
                finally:ws.close()
                stop(proc)
                result['closed_disk']=disk(db)
                # Restart after a known durable checkpoint; then kill without graceful shutdown.
                t=time.perf_counter();proc=launch();await_ready(proc,p,log);await_done(proc,p,path,log,True)
                result['restart_s']=time.perf_counter()-t;result['restart_memory']=metrics(proc.pid)
                verify(p,rows,True,offsets,ids)
                stop(proc,True)
                # Rotate while offline and ensure all old IDs are preserved.
                path.rename(d/'app.log.1')
                idx=len(rows)+10;raw=json.dumps({'time':stamp(idx),'message':'offline-rotation','level':'INFO','request_id':'rotation'},separators=(',',':'))
                r=(raw,'offline-rotation','INFO',{'request_id':'rotation'},idx,'json')
                path.write_bytes((raw+'\n').encode());rows=rows+[r];offsets[raw]=(0,path.stat().st_size)
                proc=launch();await_ready(proc,p,log);await_done(proc,p,path,log,True)
                ids=verify(p,rows,True,offsets,ids)
                stop(proc)
                result['crash_rotation_oracle']=True
                if maintenance:
                    before=disk(db);t=time.perf_counter();ru=resource.getrusage(resource.RUSAGE_CHILDREN)
                    clean=subprocess.run([str(binary),'db','clean','--config',str(cfg),'--db-path',str(db),'--level','DEBUG','--force'],capture_output=True,text=True,env=dict(os.environ,GOMAXPROCS='2'),timeout=240)
                    rafter=resource.getrusage(resource.RUSAGE_CHILDREN)
                    result['delete']={'elapsed_s':time.perf_counter()-t,'cpu_s':rafter.ru_utime+rafter.ru_stime-ru.ru_utime-ru.ru_stime,
                         'returncode':clean.returncode,'before':before,'after':disk(db),'output':(clean.stdout+clean.stderr)[-1000:]}
                    assert clean.returncode==0,result['delete']
                    rows=[r for r in rows if r[2]!='DEBUG']
                    proc=launch();await_ready(proc,p,log);await_done(proc,p,path,log,True)
                    ids=verify(p,rows,True,offsets,ids);stop(proc)
                    result['delete']['retained']=len(rows);result['delete']['oracle']=True
            else:
                stop(proc);result['closed_disk']=disk(db)
            return result
        finally:
            if proc.poll() is None:proc.kill();proc.wait()

def main():
    p=argparse.ArgumentParser();p.add_argument('baseline',type=Path);p.add_argument('--variant',type=Path)
    p.add_argument('--suite',choices=['all']+[s[0] for s in SUITES],default='all')
    p.add_argument('--scale',type=float,default=1);p.add_argument('--aa',type=int,default=1);p.add_argument('--ab',type=int,default=2)
    p.add_argument('--root',type=Path,default=Path('/tmp'))
    a=p.parse_args();binaries={'A':a.baseline.resolve()}
    if a.variant:binaries['B']=a.variant.resolve()
    emit({'kind':'environment','binaries':{k:{'size':v.stat().st_size,'sha256':hashlib.sha256(v.read_bytes()).hexdigest()} for k,v in binaries.items()},
          'uname':list(os.uname()),'affinity':sorted(os.sched_getaffinity(0))})
    for name,mode,mix,count in SUITES:
        if a.suite not in ('all',name):continue
        n=max(100,int(count*a.scale));rows=fixture(n,mix)
        emit({'kind':'fixture','suite':name,'records':n,'bytes':sum(len(r[0].encode())+1 for r in rows),
              'sha256':hashlib.sha256(''.join(r[0]+'\n' for r in rows).encode()).hexdigest()})
        order=[('AA',i,['A','A']) for i in range(a.aa)]+([('AB',i,['A','B'] if i%2==0 else ['B','A']) for i in range(a.ab)] if a.variant else [])
        for group,i,arms in order:
            for j,arm in enumerate(arms):
                emit({'kind':'sample','suite':name,'group':group,'rep':i,'order':j,'arm':arm,
                     **run(binaries[arm],list(rows),mode,a.root,name=='follow-structured')})
if __name__=='__main__':main()
