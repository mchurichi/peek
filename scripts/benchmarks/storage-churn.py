#!/usr/bin/env python3
"""Repeat equivalent age-prune cycles on two real CLI builds, keeping all surviving offsets/IDs."""
import argparse
import importlib.util
import os
from pathlib import Path
import resource
import subprocess
import tempfile
import time

spec=importlib.util.spec_from_file_location('storage_benchmark',Path(__file__).with_name('storage.py'))
m=importlib.util.module_from_spec(spec); spec.loader.exec_module(m)

def run(binary,root,cycles):
    with tempfile.TemporaryDirectory(prefix='peek-segment-churn-',dir=root) as scratch:
        d=Path(scratch);db=d/'db';log=d/'process.log';path=d/'app.log';cfg=d/'config.toml'
        cfg.write_text('[storage]\nretention_size = "0KB"\nretention_days = 0\n')
        path.touch();p=m.port()
        args=[str(binary),'--config',str(cfg),'--db-path',str(db),'--port',str(p),'--no-browser','--all','--retention-days','0','--retention-size','0KB','--follow',str(path),'--from-start']
        env=dict(os.environ,GOMAXPROCS='2');offsets={}; survivors=[]; ids={}; offset=0
        def launch():
            with log.open('wb') as f:
                return subprocess.Popen(args,stdin=subprocess.DEVNULL,stdout=f,stderr=f,env=env)
        def stop(proc):
            proc.terminate();rc=proc.wait(timeout=30);assert rc==0,(rc,log.read_text()[-1000:])
        for cycle in range(cycles):
            old=m.fixture(4000,'structured')
            # Historical structured logs and fresh plain logs are separated
            # by years and therefore safely outside the relative 24h edge.
            fresh=[(f'fresh-{cycle}-{i} ' + 'x'*256,f'fresh-{cycle}-{i} ' + 'x'*256,'',{},i,'plain') for i in range(1000)]
            for r in old+fresh:
                end=offset+len(r[0].encode())+1;offsets[r[0]]=(offset,end);offset=end
            proc=launch()
            try:
                m.await_ready(proc,p,log);m.await_done(proc,p,path,log,True)
                before=m.metrics(proc.pid);t=time.perf_counter()
                with path.open('ab') as f:
                    f.write(''.join(r[0]+'\n' for r in old+fresh).encode());f.flush()
                m.await_done(proc,p,path,log,True)
                elapsed=time.perf_counter()-t;after=m.metrics(proc.pid)
                allrows=survivors+old+fresh
                ids=m.verify(p,allrows,True,offsets,ids)
                stop(proc)
                disk_before=m.disk(db)
                t=time.perf_counter();ru=resource.getrusage(resource.RUSAGE_CHILDREN)
                clean=subprocess.run([str(binary),'db','clean','--config',str(cfg),'--db-path',str(db),'--older-than','24h','--force'],capture_output=True,text=True,env=env,timeout=240)
                ra=resource.getrusage(resource.RUSAGE_CHILDREN)
                delete_elapsed=time.perf_counter()-t;delete_cpu=ra.ru_utime+ra.ru_stime-ru.ru_utime-ru.ru_stime
                assert clean.returncode==0,(clean.stdout,clean.stderr)
                disk_after=m.disk(db);survivors+=fresh
                ids={r[0]:ids[r[0]] for r in survivors}
                proc=launch();m.await_ready(proc,p,log);m.await_done(proc,p,path,log,True)
                ids=m.verify(p,survivors,True,offsets,ids);stop(proc)
                yield {'cycle':cycle,'records_ingested':len(old)+len(fresh),'records_deleted':len(old),'records_retained':len(survivors),'oracle':True,
                       'ingest_cpu_s':after['cpu_s']-before['cpu_s'],'ingest_elapsed_s':elapsed,'ingest_peak_rss_kib':after['peak_rss_kib'],
                       'delete_elapsed_s':delete_elapsed,'delete_cpu_s':delete_cpu,'disk_before':disk_before,'disk_after':disk_after}
            finally:
                if proc.poll() is None:proc.kill();proc.wait()

def main():
    a=argparse.ArgumentParser();a.add_argument('baseline',type=Path);a.add_argument('candidate',type=Path)
    a.add_argument('--root',type=Path,default=Path('/tmp'));a.add_argument('--cycles',type=int,default=4);a.add_argument('--pairs',type=int,default=2)
    a=a.parse_args();b={'A':a.baseline.resolve(),'B':a.candidate.resolve()}
    for rep in range(a.pairs):
        for arm in ('A','B') if rep%2==0 else ('B','A'):
            for sample in run(b[arm],a.root,a.cycles):m.emit({'pair':rep,'arm':arm,**sample})
if __name__=='__main__':main()
