#!/usr/bin/env python3
"""Strict, unit-aware parser for the standard Peek Go benchmark artifact."""

import argparse
import html
import math
import re
from pathlib import Path
from statistics import median

EXPECTED_CASES = (
    "Parse/JSON", "Parse/Logfmt", "Parse/DetectJSON", "Parse/DetectLogfmt",
    "Parse/DetectText", "Codec/Encode", "Codec/Decode", "Query/Parse",
    "Query/Match", "Storage/Store", "Storage/CommitSource16", "Storage/Query",
    "ParserTrials/JSON90", "ParserTrials/Mixed", "ParserTrials/Text70",
    "StoredEnvelope/JSON/Encode", "StoredEnvelope/JSON/Decode",
    "StoredEnvelope/Binary/Encode", "StoredEnvelope/Binary/Decode",
)
CORE_UNITS = ("ns/op", "B/op", "allocs/op")
NAME = re.compile(r"Benchmark(.+?)(?:-[0-9]+)?\Z")
ITERATIONS = re.compile(r"[1-9][0-9]*\Z")


def parse_samples(lines, repeats, expected=EXPECTED_CASES):
    """Check exact case names, repetition counts, and compatible metric sets."""
    if repeats < 1:
        raise ValueError("repeats must be positive")
    samples = {name: [] for name in expected}
    for line_number, line in enumerate(lines, 1):
        if not line.startswith("Benchmark"):
            continue
        fields = line.split()
        if (len(fields) < 4 or (len(fields)-2) % 2
                or not ITERATIONS.fullmatch(fields[1])):
            raise ValueError(f"malformed benchmark row at line {line_number}")
        name_match = NAME.fullmatch(fields[0])
        name = name_match[1] if name_match else ""
        if name not in samples:
            raise ValueError(f"unexpected benchmark {fields[0]!r} at line {line_number}")
        row = {}
        for value, unit in zip(fields[2::2], fields[3::2]):
            if unit in row:
                raise ValueError(f"duplicate unit {unit!r} at line {line_number}")
            try:
                numeric = float(value)
            except ValueError as exc:
                raise ValueError(f"invalid metric {value!r} at line {line_number}") from exc
            if not math.isfinite(numeric) or (unit in CORE_UNITS and numeric < 0):
                raise ValueError(f"invalid metric {value!r} at line {line_number}")
            row[unit] = numeric
        required = set(CORE_UNITS)
        if name.startswith("ParserTrials/"):
            required.add("MB/s")
        if name.startswith("StoredEnvelope/"):
            required.add("value_B/row")
        if not required <= row.keys():
            raise ValueError(f"{name} missing units {sorted(required - row.keys())}")
        if samples[name] and row.keys() != samples[name][0].keys():
            raise ValueError(f"{name} has inconsistent metric units")
        samples[name].append(row)
    bad_counts = [f"{name}: {len(rows)}" for name, rows in samples.items()
                  if len(rows) != repeats]
    if bad_counts:
        raise ValueError(f"expected {repeats} repetitions each; counts: " + ", ".join(bad_counts))
    return samples


def markdown_cell(value):
    return html.escape(str(value)).replace("|", r"\|").replace("`", "&#96;")


def render(samples, revision, repeats):
    """Units are columns, not positional assumptions; absent optional units are —."""
    units = set().union(*(row[0].keys() for row in samples.values()))
    extra = sorted(units - set(CORE_UNITS))
    columns = (*CORE_UNITS, *extra)
    lines = [
        f"### Component benchmarks · `{markdown_cell(revision)}`",
        "",
        f"Hosted Linux runner. Informational medians of {repeats} runs. "
        "See metadata before comparing.",
        "",
        "| Component | " + " | ".join(map(markdown_cell, columns)) + " |",
        "|---|" + "|".join("---:" for _ in columns) + "|",
    ]
    for name, rows in samples.items():
        values = [f"{median(row[unit] for row in rows):,.8g}" if unit in rows[0] else "—"
                  for unit in columns]
        lines.append("| " + markdown_cell(name) + " | " + " | ".join(values) + " |")
    return "\n".join(lines)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("raw", type=Path)
    parser.add_argument("--revision", required=True)
    parser.add_argument("--repeats", type=int, default=3)
    args = parser.parse_args()
    try:
        samples = parse_samples(args.raw.read_text(encoding="utf-8").splitlines(), args.repeats)
    except (OSError, ValueError) as exc:
        print("**Incomplete or invalid benchmark measurements.**")
        print()
        print(markdown_cell(str(exc)))
        return 1
    print(render(samples, args.revision, args.repeats))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
