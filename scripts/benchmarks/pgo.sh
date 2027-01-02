#!/usr/bin/env bash
# Build two otherwise identical binaries, train PGO on independent component
# fixtures, and evaluate both with the CLI storage/recovery oracle.
set -eu
if [ "$#" -ne 1 ]; then
    echo "usage: $0 /absolute/path/to/new-results-directory" >&2
    exit 2
fi
case "$1" in /*) ;; *) echo 'results directory must be absolute' >&2; exit 2;; esac
if [ -e "$1" ]; then
    echo 'results directory already exists; choose a fresh directory' >&2
    exit 2
fi
out="$1"
mkdir -p "$out"
cd "$(dirname "$0")/../.."
export GOMAXPROCS=2 CGO_ENABLED=0
git rev-parse HEAD > "$out/source-sha.txt"
git status --short > "$out/source-status.txt"
mise exec -- go version > "$out/go-version.txt"
uname -a > "$out/host.txt"
# Training is intentionally separate from CLI measurement.
mise exec -- go test -pgo=off -run '^$' -bench 'Benchmark(Parse|Codec|Query|Storage|ParserTrials)$' -benchtime=500ms -cpuprofile "$out/train.pgo" -o "$out/train.test" ./internal/benchmark > "$out/train.log"
# Matching release flag set, except the single treatment switch.
# Bash time measures compilation wall and CPU; cache state is not a release benchmark.
{ time -p mise exec -- go build -pgo=off -trimpath -ldflags '-s -w -X main.version=experiment' -o "$out/peek-a" ./cmd/peek; } 2> "$out/build-a.time"
{ time -p mise exec -- go build -pgo="$out/train.pgo" -trimpath -ldflags '-s -w -X main.version=experiment' -o "$out/peek-b" ./cmd/peek; } 2> "$out/build-b.time"
mise exec -- go version -m "$out/peek-a" > "$out/build-a.txt"
mise exec -- go version -m "$out/peek-b" > "$out/build-b.txt"
mise exec -- go test -pgo=off ./... > "$out/tests-a.log"
mise exec -- go test -pgo="$out/train.pgo" ./... > "$out/tests-b.log"
# Each arm uses a fresh store, exact contents checks, and for file following
# the existing restart, crash/rotation, and post-commit live delivery oracle.
for suite in stdin-small-mixed follow-structured follow-text-heavy follow-large-mixed; do
    scale=1
    [ "$suite" != follow-large-mixed ] || scale=.2
    python3 scripts/benchmarks/storage.py "$out/peek-a" --variant "$out/peek-b" --suite "$suite" --scale "$scale" --aa 1 --ab 3 --root "$out" > "$out/$suite.jsonl"
done
