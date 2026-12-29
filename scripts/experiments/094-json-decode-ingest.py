#!/usr/bin/env python3
"""Repeatable paired CLI ingestion benchmark for experiment #94 (Linux)."""
import argparse, hashlib, json, os, pathlib, socket, subprocess, tempfile, time, urllib.request


def fixture(n):
    lines = []
    for i in range(n):
        ts = '2025-01-01T00:00:00Z'  # retention disabled; deterministic inputs
        msg = f'row-{i} ' + 'x' * 180
        level = 'ERROR' if i % 10 == 0 else 'INFO'
        if i % 10 <= 5:
            s = json.dumps(dict(timestamp=ts, level=level, message=msg, service='api', request_id=f'req-{i}', nested={'number': i, 'ok': True}), separators=(',', ':'))
        elif i % 10 <= 8:
            s = f'time={ts} level={level} service=api request_id=req-{i} msg="{msg}"'
        else:
            s = msg
        lines.append(s)
    return ('\n'.join(lines) + '\n').encode()


def free_port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]


def trial(binary, payload, n, tag, root):
    with tempfile.TemporaryDirectory(prefix='peek-exp94-', dir=root) as td:
        d = pathlib.Path(td)
        (d/'input').write_bytes(payload)
        port = free_port()
        start = time.perf_counter()
        args = [str(binary), '--config', str(d/'absent.toml'), '--db-path', str(d/'db'), '--port', str(port), '--no-browser', '--no-follow', '--all', '--retention-days', '0', '--format', 'auto']
        with (d/'input').open('rb') as inp, (d/'log').open('w+b') as log:
            p = subprocess.Popen(args, stdin=inp, stdout=log, stderr=log, env=dict(os.environ, GOMAXPROCS='2'))
            try:
                deadline = start + 90
                while True:
                    logs = (d/'log').read_text(errors='replace')
                    if 'Stdin complete. Server still running.' in logs:
                        break
                    if p.poll() is not None or time.perf_counter() > deadline:
                        raise RuntimeError(f'{tag}: failed ingestion: {logs[-3000:]}')
                    time.sleep(.005)
                elapsed = time.perf_counter() - start
                if 'Stdin store failed' in logs or 'Skipping invalid stdin line' in logs:
                    raise RuntimeError(logs[-3000:])
                with urllib.request.urlopen(f'http://127.0.0.1:{port}/health', timeout=5) as resp:
                    health = json.load(resp)
                req = urllib.request.Request(f'http://127.0.0.1:{port}/query', data=json.dumps({'query': 'request_id:"req-1"', 'limit': 10}).encode(), headers={'Content-Type':'application/json'})
                with urllib.request.urlopen(req, timeout=5) as resp:
                    result = json.load(resp)
                if health['logs_stored'] != n or result['total'] != 1 or result['logs'][0]['message'] != f'row-1 ' + 'x'*180 or result['logs'][0]['fields']['nested'] != {'number':1,'ok':True}:
                    raise RuntimeError(f'{tag}: wrong persisted counts/fields: {health} {result}')
                p.terminate()
                deadline = time.perf_counter() + 10
                while True:
                    pid, status, usage = os.wait4(p.pid, os.WNOHANG)
                    if pid:
                        p.returncode = os.waitstatus_to_exitcode(status)
                        break
                    if time.perf_counter() > deadline:
                        raise RuntimeError(f'{tag}: graceful shutdown timed out')
                    time.sleep(.01)
                if p.returncode:
                    raise RuntimeError(f'{tag}: exit {p.returncode}')
                return {'tag':tag,'seconds':elapsed,'cpu_seconds':usage.ru_utime+usage.ru_stime,'rss_kib':usage.ru_maxrss,'stored':health['logs_stored'],'query_matches':result['total']}
            finally:
                if p.returncode is None:
                    p.kill(); p.wait()


def main():
    ap=argparse.ArgumentParser()
    ap.add_argument('baseline',type=pathlib.Path); ap.add_argument('variant',type=pathlib.Path)
    ap.add_argument('--records',type=int,default=2500); ap.add_argument('--pairs',type=int,default=5)
    ap.add_argument('--db-root',type=pathlib.Path,default=pathlib.Path('.'))
    a=ap.parse_args(); payload=fixture(a.records)
    print(json.dumps({'records':a.records,'bytes':len(payload),'sha256':hashlib.sha256(payload).hexdigest(),'pairs':a.pairs,'GOMAXPROCS':2}),flush=True)
    for label,binary in [('baseline',a.baseline),('variant',a.variant)]:
        print(json.dumps(dict(trial(binary.resolve(),payload,a.records,label,a.db_root),warmup=True)),flush=True)
    for i in range(a.pairs):
        order=[('baseline',a.baseline),('variant',a.variant)]
        if i%2: order.reverse()
        for label,binary in order:
            print(json.dumps(dict(trial(binary.resolve(),payload,a.records,label,a.db_root),pair=i+1)),flush=True)

if __name__=='__main__': main()
