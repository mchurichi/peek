#!/usr/bin/env python3
"""Opt-in, Linux end-to-end transport experiment #99 (aiohttp required).

Uses two independently built Peek executables and disposable DBs. TCP proxy
counts actual HTTP/1.1/WebSocket/SSE byte streams, excluding TCP/IP overhead.
Load is paced, not a saturation-throughput test. A/A and A/B interleave.
"""
import argparse
import asyncio
import json
import os
import random
import resource
import signal
import socket
import statistics
import tempfile
import time
from pathlib import Path

import aiohttp

def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1",0))
        return s.getsockname()[1]

def quantile(xs, q):
    xs=sorted(xs)
    return xs[min(len(xs)-1,max(0,int(len(xs)*q+0.99999)-1))]

def proc_metrics(pid):
    vals={}
    for l in Path(f"/proc/{pid}/status").read_text().splitlines():
        if l.startswith(("VmRSS:", "VmHWM:")):
            k, v, _ = l.split()
            vals[k[:-1]]=int(v)/1024
    stat=Path(f"/proc/{pid}/stat").read_text().split(") ",1)[1].split()
    vals["cpu_s"]=(int(stat[11])+int(stat[12]))/os.sysconf("SC_CLK_TCK")
    return vals

class MeterProxy:
    def __init__(self, port):
        self.port=port
        self.count=[0,0]
        self.tasks=set()
        self.server=None
    async def start(self):
        self.server=await asyncio.start_server(self.accept,"127.0.0.1",0)
        return self.server.sockets[0].getsockname()[1]
    async def accept(self, r1,w1):
        task=asyncio.current_task()
        self.tasks.add(task)
        w2=None
        workers=[]
        try:
            r2,w2=await asyncio.open_connection("127.0.0.1",self.port)
            async def pump(reader,writer,idx):
                while data:=await reader.read(65536):
                    self.count[idx]+=len(data)
                    writer.write(data)
                    await writer.drain()
            workers=[asyncio.create_task(pump(r1,w2,0)),asyncio.create_task(pump(r2,w1,1))]
            await asyncio.wait(workers,return_when=asyncio.FIRST_COMPLETED)
        finally:
            for w in workers:
                w.cancel()
            await asyncio.gather(*workers,return_exceptions=True)
            for w in (w1,w2):
                if w:
                    w.close()
                    try: await w.wait_closed()
                    except Exception: pass
            self.tasks.discard(task)
    async def close(self):
        self.server.close()
        await self.server.wait_closed()
        pending=list(self.tasks)
        for t in pending:t.cancel()
        await asyncio.gather(*pending,return_exceptions=True)

class Subscriber:
    def __init__(self, session, url, mode):
        self.session=session
        self.url=url
        self.mode=mode
        self.ws=None
        self.sse=None
    async def subscribe(self, query="*"):
        msg={"action":"subscribe","query":query}
        if self.mode=="ws":
            if self.ws is None:
                self.ws=await self.session.ws_connect(self.url+"/logs",compress=0,max_msg_size=2**23)
            await self.ws.send_json(msg)
        else:
            if self.sse:
                self.sse.close()
            self.sse=await self.session.post(self.url+"/logs/sse",json=msg,headers={"Accept":"text/event-stream"})
            assert self.sse.status==200,self.sse.status
        result=await self.receive()
        assert result["type"]=="results",result["type"]
        return result
    async def receive(self):
        if self.mode=="ws":
            return await self.ws.receive_json(timeout=10)
        while True:
            line=await asyncio.wait_for(self.sse.content.readline(),10)
            if not line:
                raise EOFError("SSE disconnected")
            if line.startswith(b"data: "):
                return json.loads(line[6:])
    async def close(self):
        if self.ws is not None:
            await self.ws.close()
            self.ws=None
        if self.sse is not None:
            self.sse.close()
            self.sse=None

def fixture(n):
    rng=random.Random(99)
    rows=[]
    for i in range(n):
        # Deterministic message, realistic nested field and variable sizes.
        # Unique deterministic timestamps fix the snapshot contents across arms; ingestion-side publication order is
        # independent of event time.
        size=rng.choice((16,64,128,256,512,1024))
        data={"timestamp":f"2026-12-29T00:00:00.{i*37:09d}Z","level":"ERROR" if i%2==0 else "INFO",
              "msg":f"seq_{i:06d} "+("x"*size),"service":rng.choice(("api","worker","cache")),
              "meta":{"attempt":rng.randrange(4),"host":"local"},"seq":i}
        rows.append((json.dumps(data,separators=(",",":"),ensure_ascii=False)+"\n").encode())
    return rows

async def wait_ready(port):
    for i in range(200):
        try:
            r,w=await asyncio.open_connection("127.0.0.1",port)
            w.close()
            await w.wait_closed()
            return
        except OSError:
            await asyncio.sleep(.05)
    raise TimeoutError("server not ready")

async def run(binary,mode,clients,rate,per_phase,db_root):
    port=free_port()
    fixture_rows=fixture(per_phase*2)
    usage0=resource.getrusage(resource.RUSAGE_CHILDREN)
    with tempfile.TemporaryDirectory(prefix="peek-exp099-",dir=db_root) as d:
        temp=Path(d)
        (temp/"config.toml").touch()
        proc=await asyncio.create_subprocess_exec(binary,"--no-browser","--all","--config",str(temp/"config.toml"),
                       "--db-path",str(temp/"db"),"--port",str(port),"--retention-days","0",
                       stdin=asyncio.subprocess.PIPE,stdout=asyncio.subprocess.DEVNULL,stderr=asyncio.subprocess.PIPE,
                       env={**os.environ,"GOMAXPROCS":"2"})
        stderr=asyncio.create_task(proc.stderr.read())
        meter=MeterProxy(port)
        phases=[]
        try:
            await wait_ready(port)
            metered=await meter.start()
            async with aiohttp.ClientSession(read_bufsize=2**20,timeout=aiohttp.ClientTimeout(total=40)) as session:
                subs=[Subscriber(session,f"http://127.0.0.1:{metered}",mode) for _ in range(clients)]
                start=time.perf_counter()
                initial=await asyncio.gather(*(c.subscribe() for c in subs))
                assert all(x["total"]==0 for x in initial),initial
                setup_time=(time.perf_counter()-start)*1000
                setup_bytes=meter.count.copy()
                m0=proc_metrics(proc.pid)
                emitted={}
                for phase in range(2):
                    offset=phase*per_phase
                    if phase:
                        control_start=time.perf_counter()
                        count_before=meter.count.copy()
                        results=await asyncio.gather(*(c.subscribe("level:ERROR") for c in subs))
                        assert all(x["total"]==per_phase//2 and [int(l["fields"]["seq"]) for l in x["logs"] or []]==list(range(0,per_phase,2))[:100] for x in results)
                        control_time=(time.perf_counter()-control_start)*1000
                        control_bytes=[a-b for a,b in zip(meter.count,count_before)]
                    expect=[i for i in range(offset,offset+per_phase) if not phase or i%2==0]
                    async def read(c):
                        seen=[]
                        lat=[]
                        for seq in expect:
                            m=await c.receive()
                            assert m["type"]=="log",m["type"]
                            identity=int(m["entry"]["fields"]["seq"])
                            assert identity==seq,(identity,seq)
                            assert m["entry"]["message"].startswith(f"seq_{seq:06d} ")
                            seen.append(identity)
                            lat.append((time.perf_counter()-emitted[identity])*1000)
                        assert seen==expect
                        return lat
                    before=meter.count.copy()
                    start=time.perf_counter()
                    reader=asyncio.gather(*(read(c) for c in subs))
                    for i in range(offset,offset+per_phase):
                        goal=start+(i-offset)/rate
                        await asyncio.sleep(max(0,goal-time.perf_counter()))
                        emitted[i]=time.perf_counter()
                        proc.stdin.write(fixture_rows[i])
                        await proc.stdin.drain()
                    result=await asyncio.wait_for(reader,15)
                    elapsed=time.perf_counter()-start
                    lats=[x for row in result for x in row]
                    phases.append({"delivered":len(lats),"ingested":per_phase,"elapsed_s":elapsed,
                                   "delivery_per_s":len(lats)/elapsed,"lat_p50_ms":quantile(lats,.5),"lat_p95_ms":quantile(lats,.95),
                                   "bytes":[a-b for a,b in zip(meter.count,before)]})
                m1=proc_metrics(proc.pid)
                await asyncio.gather(*(c.close() for c in subs))
                # Reconnection snapshot: meter the client reconnect, verify
                # persisted query result (same all/error semantics as baseline).
                reconnect_before=meter.count.copy()
                reconnect_start=time.perf_counter()
                reopened=await asyncio.gather(*(c.subscribe("level:ERROR") for c in subs))
                assert all(x["total"]==per_phase and [int(l["fields"]["seq"]) for l in x["logs"] or []]==list(range(0,2*per_phase,2))[:100] for x in reopened)
                reconnect_ms=(time.perf_counter()-reconnect_start)*1000
                reconnect_bytes=[a-b for a,b in zip(meter.count,reconnect_before)]
                await asyncio.gather(*(c.close() for c in subs))
                # Direct storage query post-timing catches tail hidden filters.
                async with session.post(f"http://127.0.0.1:{port}/query",json={"query":"*","limit":1}) as resp:
                    actual=await resp.json()
                    assert actual["total"]==per_phase*2,actual["total"]
            result={"mode":mode,"clients":clients,"rate":rate,"per_phase":per_phase,
                    "setup_ms":setup_time,"setup_bytes":setup_bytes,"control_ms":control_time,"control_bytes":control_bytes,
                    "reconnect_ms":reconnect_ms,"reconnect_bytes":reconnect_bytes,
                    "cpu_live_s":m1["cpu_s"]-m0["cpu_s"],"rss_mib":m1["VmRSS"],"peak_rss_mib":m1["VmHWM"],
                    "wire_total_bytes":meter.count,"phases":phases}
        finally:
            if meter.server:
                await meter.close()
            if proc.returncode is None:
                proc.send_signal(signal.SIGTERM)
            try:
                await asyncio.wait_for(proc.wait(),12)
            except TimeoutError:
                proc.kill()
                await proc.wait()
            logs=await stderr
        if proc.returncode:
            raise RuntimeError(f"Peek exited {proc.returncode}: {logs.decode(errors='replace')[-2000:]}")
        usage1=resource.getrusage(resource.RUSAGE_CHILDREN)
        result["cpu_process_s"]=(usage1.ru_utime+usage1.ru_stime)-(usage0.ru_utime+usage0.ru_stime)
        return result

async def main(args):
    # Separate A/A same baseline controls before A/B. Interleave orientations
    # with identical workloads and fresh scratch DBs. Warmups also validate.
    for clients,rate in [(1,150),(8,250)]:
        for binary,mode in [(args.base,"ws"),(args.variant,"sse")]:
            await run(binary,mode,clients,rate,100,args.db_root)
        for pair in range(args.aa+args.pairs):
            aa=pair<args.aa
            arms=[("A",args.base,"ws"),("A2" if aa else "B",args.base if aa else args.variant,"ws" if aa else "sse")]
            if pair%2: arms.reverse()
            for label,binary,mode in arms:
                r=await run(binary,mode,clients,rate,args.per_phase,args.db_root)
                r.update(pair=pair,kind="AA" if aa else "AB",arm=label)
                print(json.dumps(r,separators=(",",":")),flush=True)

if __name__=="__main__":
    p=argparse.ArgumentParser()
    p.add_argument("base")
    p.add_argument("variant")
    p.add_argument("--aa",type=int,default=2)
    p.add_argument("--pairs",type=int,default=5)
    p.add_argument("--per-phase",type=int,default=400)
    p.add_argument("--db-root",type=Path,help="scratch parent for disposable databases; defaults to baseline binary directory")
    args=p.parse_args()
    if args.db_root is None: args.db_root=Path(args.base).resolve().parent
    assert args.per_phase%2==0
    asyncio.run(main(args))
