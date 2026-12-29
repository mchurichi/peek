#!/usr/bin/env python3
"""Linux, opt-in independent parser experiments. No user data/network.
Compare binaries built from exact baseline/variant sources. Measures component
Go benchmark fixed work and CLI completion before querying. Standard library.
Run on an isolated host or serialize builds and benchmark subprocesses.
"""
import argparse
from collections import Counter
from datetime import datetime, timezone, timedelta
import hashlib
import json
import os
from pathlib import Path
import random
import re
import resource
import socket
import statistics
import subprocess
import tempfile
import time
import urllib.request

def median(xs):
    return statistics.median(xs)

def emit(obj):
    print(json.dumps(obj,sort_keys=True),flush=True)

def bench(binary, n):
    cmd = [str(binary),'-test.run','^$','-test.bench','^(BenchmarkParse|BenchmarkParserTrials)$','-test.benchmem',f'-test.benchtime={n}x','-test.cpu=2']
    t = time.perf_counter()
    before = resource.getrusage(resource.RUSAGE_CHILDREN)
    result = subprocess.run(cmd,capture_output=True,text=True,check=True)
    after = resource.getrusage(resource.RUSAGE_CHILDREN)
    rows = {}
    for line in result.stdout.splitlines():
        match = re.match(r'^(Benchmark\S+)-2\s+\d+\s+(\d+(?:\.\d+)?) ns/op(?:\s+\d+(?:\.\d+)? MB/s)?\s+(\d+) B/op\s+(\d+) allocs/op',line)
        if match:
            name,ns,allocated,allocs = match.groups()
            rows[name] = {'ns_op':float(ns),'bytes_op':int(allocated),'allocs_op':int(allocs)}
    assert len(rows)==8,(rows,result.stdout)
    return {'benchmarks':rows,'elapsed':time.perf_counter()-t,
            'cpu':after.ru_utime+after.ru_stime-before.ru_utime-before.ru_stime}

def fixture(n, mix):
    r = random.Random(103101)
    jc, lc = {'JSON90':(9,1),'Mixed':(6,3),'Text70':(1,2)}[mix]
    rows = []
    for i in range(n):
        k=i%10
        ts = (datetime(2025,1,1,tzinfo=timezone.utc)+timedelta(seconds=i//20,milliseconds=(i%20)*50)).isoformat().replace('+00:00','Z')
        msg = f'row-{i} café event ' + 'x'*r.choice([24,80,180,400,900])
        level = ['INFO','WARN','ERROR','DEBUG'][i%4]
        fields = {'request_id':f'req-{i}','service':'worker'}
        if k < jc:
            fields.update({f'field{j}':i+j for j in range(i%13)})
            if i%3==0: fields['nested']={'ok':True,'n':i,'tags':['edge','café']}
            raw=json.dumps({'timestamp':ts,'level':level,'message':msg,**fields},ensure_ascii=False,separators=(',',':'))
        elif k < jc+lc:
            raw=f'time={ts} level={level} service=worker request_id=req-{i} msg="{msg}"'
        else:
            raw=msg
            fields={}
            level=''
        rows.append((raw,msg,level,fields))
    r.shuffle(rows)
    return rows

def port():
    with socket.socket() as s:
        s.bind(('127.0.0.1',0))
        return s.getsockname()[1]

def request(p,path,payload=None):
    data=json.dumps(payload).encode() if payload is not None else None
    req=urllib.request.Request(f'http://127.0.0.1:{p}{path}',data=data,headers={'Content-Type':'application/json'})
    with urllib.request.urlopen(req,timeout=15) as resp:
        return json.load(resp)

def process_metrics(pid):
    stat=Path(f'/proc/{pid}/stat').read_text().rsplit(')',1)[1].split()
    cpu=(int(stat[11])+int(stat[12]))/os.sysconf('SC_CLK_TCK')
    rss=int(next(l.split()[1] for l in Path(f'/proc/{pid}/status').read_text().splitlines() if l.startswith('VmHWM:')))
    return cpu,rss

def verify(p, rows, follow):
    start=time.perf_counter()
    result=request(p,'/query',{'query':'*','limit':len(rows)+1})
    seconds=time.perf_counter()-start
    logs=result['logs']
    assert result['total']==len(rows)==len(logs),(result['total'],len(logs),len(rows))
    assert len({x['id'] for x in logs})==len(rows)
    expected={row[0]:row[1:] for row in rows}
    assert Counter(x['raw'] for x in logs)==Counter(row[0] for row in rows)
    offsets={}
    byte_offset=0
    for raw,*_ in rows:
        end=byte_offset+len(raw.encode())+1
        offsets[raw]=(byte_offset,end)
        byte_offset=end
    for x in logs:
        raw=x['raw']
        msg,level,fields=expected[raw]
        assert (x['message'],x['level'],x['fields'])==(msg,level,fields),(raw,x)
        if follow:
            assert (x['source']['offset'],x['source']['end'])==offsets[raw],x
    if follow:
        assert len({x['source']['generation'] for x in logs})==1
    target=next((r for r in rows if r[0].startswith('{') and 'request_id' in r[3]),None)
    if target:
        req=target[3]['request_id']
        q=request(p,'/query',{'query':f'request_id:"{req}"','limit':2})
        assert q['total']==1 and q['logs'][0]['fields']==target[3]
    return {x['id'] for x in logs},seconds

def cli(binary, rows, mode, dbroot, pending=None):
    with tempfile.TemporaryDirectory(dir=dbroot,prefix='parser-trial-') as d0:
        d=Path(d0)
        file=d/'input.log'
        file.write_text(''.join(row[0]+'\n' for row in rows),encoding='utf-8')
        initial_bytes=file.stat().st_size
        if pending:
            with file.open('a',encoding='utf-8') as f: f.write(pending[0])
        p=port()
        log=d/'server.log'
        args=[str(binary),'--config',str(d/'absent.toml'),'--db-path',str(d/'db'),'--port',str(p),'--no-browser','--all','--retention-days','0','--format','auto']
        follow=mode=='follow'
        args+=['--follow',str(file),'--from-start'] if follow else ['--no-follow']
        def launch():
            with log.open('wb') as out,file.open('rb') as inp:
                return subprocess.Popen(args,stdin=subprocess.DEVNULL if follow else inp,stdout=out,stderr=out,env=dict(os.environ,GOMAXPROCS='2'))
        def await_complete(proc, completed_bytes=None):
            deadline=time.perf_counter()+90
            while time.perf_counter()<deadline:
                if proc.poll() is not None: raise RuntimeError(log.read_text())
                if follow:
                    try:
                        sources=request(p,'/sources')['sources']
                        # /sources serves an immutable checkpoint snapshot, no DB scan.
                        # Exact byte progress guards against initial empty lag=0.
                        if len(sources)==1 and sources[0]['state']=='following':
                            gens=sources[0].get('generations',[])
                            size=file.stat().st_size
                            expected_bytes=size if completed_bytes is None else completed_bytes
                            if len(gens)==1 and gens[0]['offset']==expected_bytes and gens[0]['size']==size and sources[0]['lag']==size-expected_bytes and gens[0]['rejected']==0 and not gens[0].get('skip_fragment'):
                                return
                    except (OSError,ValueError): pass
                else:
                    data=log.read_text(errors='replace')
                    if 'Stdin complete. Server still running.' in data:
                        assert 'Stdin store failed' not in data and 'Skipping invalid stdin line' not in data
                        return
                time.sleep(.01)
            raise RuntimeError('timed out: '+log.read_text()[-2000:])
        def stop(proc):
            proc.terminate()
            assert proc.wait(timeout=15)==0
        start=time.perf_counter()
        proc=launch()
        try:
            await_complete(proc,initial_bytes if pending else None)
            elapsed=time.perf_counter()-start
            cpu,rss=process_metrics(proc.pid)
            # Correctness and query are not included in the measured ingestion.
            ids,query=verify(p,rows,follow)
            if pending:
                partial,suffix,record=pending
                assert partial+suffix==record[0]+'\n'
                with file.open('a',encoding='utf-8') as fp: fp.write(suffix)
                await_complete(proc)
                rows=rows+[record]
                new_ids,_=verify(p,rows,True)
                assert ids<new_ids
                ids=new_ids
            stop(proc)
            if follow:
                extra=json.dumps({'timestamp':'2025-01-01T03:00:00Z','message':'offline append','request_id':'restart','nested':{'ok':True}},separators=(',',':'))
                with file.open('a',encoding='utf-8') as fp: fp.write(extra+'\n')
                proc=launch()
                await_complete(proc)
                new_ids,_=verify(p,rows+[(extra,'offline append','',{'request_id':'restart','nested':{'ok':True}})],True)
                assert ids<new_ids
                stop(proc)
            return {'elapsed':elapsed,'cpu':cpu,'rss_kib':rss,'logs_s':len(rows)/elapsed,'query_s':query}
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()

def pairs(run,binaries,aa,ab,suite=None):
    # Each variant tested only against exact same baseline; never cumulative.
    for arm,binary in binaries.items():
        emit(dict(run(binary),kind='warmup',arm=arm,suite=suite))
    for i in range(max(aa,ab)):
        groups=(['AA'] if i<aa else [])+([a for a in binaries if a!='A'] if i<ab else [])
        for g in groups:
            other='A' if g=='AA' else g
            order=[('left','A'),('right',other)]
            if (i+(g!='AA'))%2: order.reverse()
            data={}
            for label,arm in order:
                data[label]=run(binaries[arm])
            # Include raw values and exact order for independent analysis.
            emit({'kind':'pair','suite':suite,'group':g,'pair':i+1,'order':order,**data})

def main():
    p=argparse.ArgumentParser()
    p.add_argument('mode',choices=['bench','cli','adversarial'])
    p.add_argument('base',type=Path);p.add_argument('variants',nargs='+',help='label:path, e.g. 103:/tmp/map-peek')
    p.add_argument('--aa',type=int,default=3);p.add_argument('--ab',type=int,default=5)
    p.add_argument('--iterations',type=int,default=20000)
    p.add_argument('--stdin-records',type=int,default=600);p.add_argument('--follow-records',type=int,default=5000)
    p.add_argument('--db-root',type=Path,default=Path('/tmp'))
    p.add_argument('--suite',choices=['all','stdin-Mixed','follow-JSON90','follow-Text70'],default='all')
    a=p.parse_args()
    binaries={'A':a.base.resolve()}
    for variant in a.variants:
        label,pth=variant.split(':',1)
        assert label not in binaries and label!='AA',label
        binaries[label]=Path(pth).resolve()
    emit({'kind':'environment','binary_sha256':{k:hashlib.sha256(v.read_bytes()).hexdigest() for k,v in binaries.items()},'sizes':{k:v.stat().st_size for k,v in binaries.items()},'uname':list(os.uname()),'affinity':sorted(os.sched_getaffinity(0))})
    if a.mode=='bench':
        pairs(lambda b:bench(b,a.iterations),binaries,a.aa,a.ab,suite='component')
    elif a.mode=='adversarial':
        long="x"*(220<<10)
        deep=[0]
        for _ in range(127): deep=[deep]
        deep_raw=json.dumps({"nest":deep},separators=(',',':'))
        rows=[("null","", "", {}),(" \tnull ","","",{}),("[]","[]","",{}),
              ('"scalar"','"scalar"','',{}),("42","42","",{}),("true","true","",{}),
              ("{","{","",{}),('{"message":"bad"} trailing','{"message":"bad"} trailing','',{}),
              ('{"message":"one","message":"two","field":null}','two','',{'field':None}),
              (deep_raw,'','',{'nest':deep}),
              ('{"message":"'+long+'"}',long,'',{}),
              ("r"+long,"r"+long,"",{})]
        pending=('{"message":"incomplete',' done"}\n',('{"message":"incomplete done"}','incomplete done','',{}))
        for label,binary in binaries.items():
            emit(dict(cli(binary,rows,'follow',a.db_root,pending),kind='adversarial',arm=label,
                      cases=len(rows)+1,description='long/deep/null/scalar/malformed/partial + restart'))
    else:
        for mode,mix,n in [('stdin','Mixed',a.stdin_records),('follow','JSON90',a.follow_records),('follow','Text70',a.follow_records)]:
            suite=f'{mode}-{mix}'
            if a.suite not in ['all',suite]: continue
            rows=fixture(n,mix)
            emit({'kind':'fixture','suite':suite,'records':n,'sha256':hashlib.sha256(''.join(r[0]+'\n' for r in rows).encode()).hexdigest()})
            pairs(lambda b:cli(b,rows,mode,a.db_root),binaries,a.aa,a.ab,suite=suite)

if __name__=='__main__': main()
