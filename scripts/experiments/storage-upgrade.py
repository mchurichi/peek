#!/usr/bin/env python3
"""Exercise the v0.7.3/new CLI compatibility and interrupted conversion.
Uses only synthetic files in a fresh scratch tree. Requires Linux paths/processes;
OLD is the checksum-verified released binary, NEW is the guarded candidate.
"""
import argparse
import collections
import hashlib
import json
import os
import pathlib
import socket
import subprocess
import tempfile
import time
import urllib.request


def request(port, path, data=None):
    body = None if data is None else json.dumps(data).encode()
    req = urllib.request.Request(f"http://127.0.0.1:{port}{path}", data=body,
                                 headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=3) as response:
        return json.load(response)


def fingerprint(path):
    return {str(p.relative_to(path)): hashlib.sha256(p.read_bytes()).hexdigest()
            for p in path.rglob("*") if p.is_file() and p.name != "LOCK"}


def command(binary, *args, ok=True):
    result = subprocess.run([str(binary), *map(str, args)], stdin=subprocess.DEVNULL,
                            capture_output=True, text=True, timeout=90)
    if (result.returncode == 0) != ok:
        raise AssertionError(f"{args}: {result.returncode} {result.stdout} {result.stderr}")
    return result.stdout + result.stderr


def collect(binary, path, config, file, expected, previous=(), extras=()):
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
    args = [str(binary), "--config", str(config), "--db-path", str(path),
            "--port", str(port), "--no-browser", "--all", "--follow",
            str(file), "--from-start", "--retention-days", "0"]
    with tempfile.TemporaryFile() as log:
        proc = subprocess.Popen(args, stdin=subprocess.DEVNULL, stdout=log,
                                stderr=log, env=dict(os.environ, GOMAXPROCS="2"))
        try:
            deadline = time.monotonic() + 80
            while time.monotonic() < deadline:
                if proc.poll() is not None:
                    break
                try:
                    sources = request(port, "/sources")["sources"]
                    if len(sources) == 1 and sources[0]["lag"] == 0:
                        gens = sources[0]["generations"]
                        if len(gens) == 1 and gens[0]["offset"] == file.stat().st_size:
                            break
                except (OSError, ValueError):
                    pass
                time.sleep(.02)
            else:
                raise AssertionError("checkpoint not caught up")
            if proc.poll() is not None:
                log.seek(0)
                raise AssertionError(log.read().decode(errors="replace"))
            result = request(port, "/query", {"query": "*", "limit": len(expected) + len(extras) + 1})
            rows = result["logs"]
            assert result["total"] == len(expected) + len(extras) == len(rows)
            assert collections.Counter(r["raw"] for r in rows) == collections.Counter(list(expected) + list(extras))
            actual = {r["raw"]: r for r in rows}
            for r in previous:
                assert actual[r["raw"]] == r, "previous record or source metadata changed"
            for raw in extras:
                assert not actual[raw].get("source"), "stdin record acquired a file source"
                reqid = json.loads(raw)["request_id"]
                exact = request(port, "/query", {"query": 'request_id:"' + reqid + '"', "limit": 2})
                assert exact["total"] == 1 and exact["logs"] == [actual[raw]], "stdin query mismatch"
            offset = 0
            generations = set()
            for raw in expected:
                r = actual[raw]
                end = offset + len(raw.encode()) + 1
                assert (r["source"]["offset"], r["source"]["end"]) == (offset, end)
                generations.add(r["source"]["generation"])
                offset = end
            assert len(generations) == 1
            assert len({r["id"] for r in rows}) == len(rows)
            proc.terminate()
            assert proc.wait(timeout=20) == 0
            return rows
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()


def ingest_stdin(binary, path, config, raw):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    args = [str(binary), "--config", str(config), "--db-path", str(path),
            "--port", str(port), "--no-browser", "--all", "--no-follow",
            "--retention-days", "0"]
    # The row exists only in the stdin stream, never the followed file.
    with tempfile.TemporaryFile() as log:
        proc = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=log, stderr=log)
        try:
            proc.stdin.write((raw + "\n").encode())
            proc.stdin.close()
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                if proc.poll() is not None:
                    raise AssertionError("stdin collection terminated early")
                try:
                    q = request(port, "/query", {"query": 'request_id:"post-cutover-stdin"', "limit": 2})
                    if q["total"] == 1:
                        row = q["logs"][0]
                        assert row["raw"] == raw and not row.get("source")
                        assert row["fields"]["nested"] == {"unique": ["stdin", 42, True]}
                        proc.terminate()
                        assert proc.wait(timeout=20) == 0
                        return row
                except (OSError, ValueError):
                    pass
                time.sleep(.02)
            raise AssertionError("stdin-only record not persisted")
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()


def physical_bytes(path):
    return sum(p.stat().st_blocks * 512 for p in path.rglob("*") if p.is_file())


def convert(binary, source, output, compact=True):
    start = time.perf_counter()
    result = command(binary, "db", "convert", "--db-path", source,
                     "--output", output, "--format", "binary" if compact else "json")
    print(result.strip(), flush=True)
    print(json.dumps({"conversion_s": time.perf_counter() - start,
                      "source_disk_bytes": physical_bytes(source),
                      "destination_disk_bytes": physical_bytes(output),
                      "format": "binary" if compact else "json"}), flush=True)


def make_rows(start, n):
    # Intentionally old timestamps: an unprotected old 'db stats' could
    # apply default retention before reporting. Verify byte-level no mutation.
    return [json.dumps(dict(timestamp="2025-01-01T00:00:00Z", level="INFO",
                            message=f"row-{i} café " + "x" * (i % 200),
                            request_id=f"req-{i}", nested={"array": [i, True, None]}),
                       ensure_ascii=False, separators=(",", ":"))
            for i in range(start, start + n)]


def add_rows(file, rows):
    with file.open("ab") as f:
        f.write(("\n".join(rows) + "\n").encode())


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("old", type=pathlib.Path)
    ap.add_argument("new", type=pathlib.Path)
    ap.add_argument("--db-root", type=pathlib.Path, required=True)
    ap.add_argument("--records", type=int, default=4000)
    args = ap.parse_args()
    old, new = args.old.resolve(), args.new.resolve()
    with tempfile.TemporaryDirectory(prefix="peek-format-upgrade-", dir=args.db_root) as tmp:
        root = pathlib.Path(tmp)
        config = root / "config.toml"
        config.write_text('[storage]\nretention_days = 0\nretention_size = "1GB"\n')
        absent = root / "absent.toml"
        legacy, compact, rollback = (root / n for n in ("legacy", "compact", "rollback"))
        file = root / "input.log"
        rows = make_rows(0, args.records)
        add_rows(file, rows)
        previous = collect(old, legacy, config, file, rows)
        extra = make_rows(len(rows), 17)
        add_rows(file, extra); rows += extra
        previous = collect(new, legacy, config, file, rows, previous)
        stats = command(new, "db", "stats", "--config", config, "--db-path", legacy)
        assert "json (legacy)" in stats
        # Actual release can read *all* rows written by the candidate into the legacy store.
        previous = collect(old, legacy, config, file, rows, previous)
        print("legacy upgrade + old CLI still reads all", len(rows), flush=True)

        before = fingerprint(legacy)
        interrupted = root / "interrupted"
        proc = subprocess.Popen([str(new), "db", "convert", "--db-path", str(legacy),
                                 "--output", str(interrupted)], stdin=subprocess.DEVNULL,
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        deadline = time.monotonic() + 20
        while proc.poll() is None and not list(root.glob(".peek-convert-*")) and time.monotonic() < deadline:
            time.sleep(.001)
        assert proc.poll() is None and list(root.glob(".peek-convert-*")), "did not observe staged conversion"
        proc.kill(); proc.wait(timeout=20)
        assert not interrupted.exists() and fingerprint(legacy) == before
        print("SIGKILL during staged conversion: no published DB; source byte-identical", flush=True)

        convert(new, legacy, compact)
        assert fingerprint(legacy) == before
        extra = make_rows(len(rows), 23); add_rows(file, extra); rows += extra
        previous = collect(new, compact, config, file, rows, previous)
        stdin_raw = json.dumps({"timestamp": "2025-01-01T00:00:00Z", "level": "WARN",
                                "message": "only recorded after cutover via stdin",
                                "request_id": "post-cutover-stdin", "nested": {"unique": ["stdin", 42, True]}},
                               separators=(",", ":"))
        stdin_row = ingest_stdin(new, compact, config, stdin_raw)
        previous = collect(new, compact, config, file, rows, previous + [stdin_row], [stdin_raw])
        stats = command(new, "db", "stats", "--config", config, "--db-path", compact)
        assert "binary (v1)" in stats and f"Total logs:    {len(previous)}" in stats
        before = fingerprint(compact)
        for suffix in [
            ["db", "stats", "--config", absent, "--db-path", compact],
            ["db", "clean", "--config", absent, "--db-path", compact, "--force"],
            ["db", "reset-source", "--config", absent, "--db-path", compact, "--path", file, "--force"],
            ["--config", absent, "--db-path", compact, "--no-browser", "--no-follow"],
            ["--config", absent, "--db-path", compact, "--no-browser", "--follow", file, "--from-start"],
        ]:
            error = command(old, *suffix, ok=False)
            assert "external magic" in error, error
            assert fingerprint(compact) == before, "rejected command modified compact files"
            print("v0.7.3 rejected:", " ".join(map(str, suffix[:2])), flush=True)
        convert(new, compact, rollback, False)
        assert fingerprint(compact) == before
        extra = make_rows(len(rows), 29); add_rows(file, extra); rows += extra
        previous = collect(old, rollback, config, file, rows, previous, [stdin_raw])
        print("downgrade preserved post-cutover stdin exact ID/raw/fields; resumed exact original checkpoint:", len(previous), flush=True)
        # New store defaults to compact; exercise normal stats and clean entry points.
        created = root / "new"
        assert "binary (v1)" in command(new, "db", "stats", "--config", config, "--db-path", created)
        assert "external magic" in command(old, "db", "stats", "--config", absent, "--db-path", created, ok=False)
        command(new, "db", "clean", "--config", config, "--db-path", created, "--force")
        print("new default compact, legacy rejects, new db clean works", flush=True)
        print("PASS", flush=True)


if __name__ == "__main__":
    main()
