#!/usr/bin/env python3
"""Pair independently linked Go test binaries on unchanged synthetic stores.

Linux only for wait4 peak RSS. Timed reopen excludes identity verification;
external CPU and peak RSS cover the whole process, including verification.
"""
import argparse
import hashlib
import json
import os
import pathlib
import re
import subprocess
import tempfile


def fingerprint(root):
    return {
        str(p.relative_to(root)): hashlib.sha256(p.read_bytes()).hexdigest()
        for p in sorted(root.rglob("*.dat"))
    }


def run(binary, root, count, batch, mode):
    env = dict(os.environ, GOMAXPROCS="2", PEEK_REPLAY_BENCH_MODE=mode,
               PEEK_REPLAY_BENCH_PATH=str(root), PEEK_REPLAY_BENCH_COUNT=str(count),
               PEEK_REPLAY_BENCH_BATCH=str(batch))
    with tempfile.TemporaryFile() as stdout, tempfile.TemporaryFile() as stderr:
        child = subprocess.Popen(
            [str(binary), "-test.run", "^TestReplayBenchmarkHarness$"],
            env=env, stdout=stdout, stderr=stderr)
        _, status, usage = os.wait4(child.pid, 0)
        child.returncode = os.waitstatus_to_exitcode(status)
        stdout.seek(0)
        stderr.seek(0)
        out, err = stdout.read().decode(), stderr.read().decode()
    if child.returncode:
        raise RuntimeError(out + err)
    if mode == "create":
        return None
    match = re.search(r"REPLAY_BENCH wall_ns=(\d+) alloc_bytes=(\d+) mallocs=(\d+) heap_inuse=(\d+)", out)
    if not match:
        raise RuntimeError(out + err)
    wall, allocated, mallocs, heap = map(int, match.groups())
    user, system, rss = usage.ru_utime, usage.ru_stime, usage.ru_maxrss
    return dict(wall_ms=wall/1e6, alloc_bytes=allocated, mallocs=mallocs,
                heap_inuse=heap, process_cpu_s=user+system, peak_rss_kib=int(rss))


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("base", type=pathlib.Path)
    p.add_argument("variant", type=pathlib.Path)
    p.add_argument("root", type=pathlib.Path)
    p.add_argument("--aa", type=int, default=3)
    p.add_argument("--ab", type=int, default=7)
    p.add_argument("--reuse-fixtures", action="store_true")
    args = p.parse_args()
    args.root.mkdir(parents=True, exist_ok=True)
    binaries = {"A": args.base.resolve(), "B": args.variant.resolve()}
    for case, count, batch in [("single", 10000, 1), ("batch", 200000, 64)]:
        root = (args.root / case).resolve()
        if not args.reuse_fixtures:
            run(binaries["A"], root, count, batch, "create")
        before = fingerprint(root)
        if not before:
            raise RuntimeError("empty fixture")
        for arm in "AB":
            run(binaries[arm], root, count, batch, "reopen")
        for kind, pairs in [("AA", args.aa), ("AB", args.ab)]:
            for i in range(pairs):
                order = kind if i % 2 == 0 else kind[::-1]
                for arm in order:
                    row = dict(case=case, kind=kind, pair=i, arm=arm)
                    row.update(run(binaries[arm], root, count, batch, "reopen"))
                    print(json.dumps(row), flush=True)
        if fingerprint(root) != before:
            raise RuntimeError("measurement changed committed fixture")
    # Raw individual arms (including A/A controls) are the primary evidence.


if __name__ == "__main__":
    main()
