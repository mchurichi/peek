# Peek Docs

This folder contains deeper documentation for Peek.

## Architecture

```text
                    Peek (single Go process)
 stdin scanner ────┐
                   ├── internal/ingest ── BadgerDB (~/.peek/db)
 local files ──────┘       │                  ↕
 internal/follow           └──── post-commit publication
         │                                  │
         └── GET /sources      Embedded HTTP server + web UI
                               GET /health, /stats, /fields
                               POST /query, WS /logs
```

Standalone mode without configured inputs browses the same database. Use `peek --no-follow` to suppress configured file inputs. No external server is required.

## File recovery

`cmd/peek` binds the server before starting producers. In file mode the listener uses IPv4 loopback. Standalone and stdin-only modes retain the existing listener address. File paths are stored with records and can appear in historical queries, so only expose the database to trusted clients.

```text
stdin scanner ──────────────────────┐
local files → internal/follow ──────┴→ internal/ingest → Badger → WS /logs
                   │                       │
              GET /sources             pkg/parser
```

### State and persistence

A concrete absolute path identifies one source in the selected database. A source has a single JSON snapshot under `follow:v1:<path>`. The first generation owns the active path. The snapshot also contains draining and recently retired generations, baseline archive exclusions, gap history and counters. File IDs come from the opened object (Unix device/inode or Windows volume serial/file index). Windows opens permit read, write and delete sharing. Each logical generation has a separate random ID, including after a truncate or reset.

| State | Meaning |
|---|---|
| active | Current primary file |
| draining | Superseded or inferred archive, still eligible for reads |
| retired | Stable EOF for five seconds. A verified late append can reopen it |
| missing | Previously identified file currently unavailable or deferred at the handle limit |
| lost | Truncation or conflicting content invalidated the old byte sequence |

The read cursor can run ahead of the committed position. Framing uses byte offsets and separate per-generation buffers. Only complete LF-delimited records advance the saved offset after initialization. Parsing strips the optional CR. Oversized input is discarded in bounded chunks up to LF. An initial EOF that ends mid-line sets a persisted skip flag. A retiring fragment stays behind its checkpoint and generates a diagnostic.

`CommitSource` compares the exact previous snapshot inside a synced Badger update. The update stores all accepted records under the unchanged `log:{timestamp_nano}:{id}` keys and the next snapshot, including any explicit rejections. Rotation installs the replacement and the old generation states together. A failed or ambiguous commit forces a reload before retry. There is no separate checkpoint flush. Never use event timestamps, message equality, a file descriptor position or WebSocket acknowledgements to infer progress.

| Crash point | Restart result, assuming unchanged readable bytes |
|---|---|
| After durable initial EOF | Resume the saved baseline, even if new bytes arrived |
| After framing, before commit | Parse from the previous complete boundary |
| After commit, before acknowledgement | Resume from the new checkpoint without replay |
| After commit, before WebSocket delivery | Query retained records or reconnect |
| During a generation transition | Recover either the previous snapshot or the complete transition |

The embedded UI gets direct post-commit updates. Slow clients reconnect and refresh. Live delivery is best effort. Queries, retention, database cleaning and field discovery only scan log keys. Database size reporting still includes checkpoint metadata. Resetting one exact path removes its entire snapshot without deleting logs.

### Discovery and gaps

Discovery polls every 250 ms. Retry delays grow up to five seconds. A glob uses Go filepath matching. Overlapping paths are normalized and sorted. Live aliases share an owner by filesystem identity. The source name is the original primary basename. Changing configured paths or moving the database can change which checkpoints are available.

Recovery checks size and SHA-256 samples of up to 128 bytes each at the beginning and immediately before the committed offset. The first encounter inventories existing numeric siblings without tailing them. A verified prior active generation at suffix N permits inference of unseen, unclaimed decimal suffixes N−1 through 1. This requires exact positive integers without padding. Archives are processed fairly alongside the current file. There is no total ordering guarantee across generations.

A gap is a historical warning. `offset` and `observed_end` refer to the affected or anchoring generation. For a missing **known** generation, a positive difference measures previously observed unread bytes. For an **unseen** missing suffix the length is unknown. An inferred archive is marked `inferred`. Excluded identities, missing numbers, truncated data, incomplete inventories, limits and ambiguous aliases can prevent inference. A manually restored intermediate backup can still pass the naming heuristic. Identity reuse and truncate/regrow with matching samples cannot always be distinguished. Copytruncate can erase bytes between copy and truncate even with perfect detection.

### Bounds and lifecycle

- One scheduler reads one 64 KiB chunk or up to 256 lines per generation per round. There is no unbounded producer queue. Synchronous commits pause the reader. A blocked filesystem call can delay the whole scheduler, so use local regular files.
- Up to 32 tracked paths and 64 retained file descriptors, plus temporary inspection handles. The file line limit is 256 KiB before LF. Discovery expands globs in memory, so target specific directories.
- Up to 4,096 directory entries per sibling scan, a numeric anchor up to 128, 128 excluded identities, 64 generations per source (including the active file) and the latest 32 gap details plus a total count. Incomplete initial inventories disable inference. Checkpoints for inactive primary paths remain until explicitly reset. Very old generations outside the history window may no longer be recoverable.
- Shutdown stops scheduling reads, waits for the current transaction, closes descriptors, shuts down HTTP and WebSockets, and syncs and closes storage. The stdin scanner cannot hold the database open while blocked on an idle pipe.

### Verification

```bash
mise exec -- go test -race -count=1 ./...
mise exec -- go test -count=10 ./internal/follow
mise exec -- go vet ./...
mise exec -- npx playwright test e2e/follow.spec.mjs
```

The follower tests advance scheduler time deterministically and use real temporary files. The crash test exits a child process without cleanup on both sides of a Badger commit, then reopens the database. Permission tests skip when the test user can read a mode-000 file. Run native rotation tests on each target OS to exercise actual sharing and rename semantics.

## API Endpoints

### GET /sources

Returns a snapshot with `sources`, `discovery_errors`, `open` and `limits` when following. Each row reports path, current state, last error, byte lag, generation progress and gaps. Lag includes pending fragments and is measured against observed sizes. A source may retry while others continue. Outside file mode, the endpoint returns an empty source list.

### GET /health
Health check endpoint
```json
{
  "status": "ok",
  "logs_stored": 12534,
  "db_size_bytes": 245235000
}
```

### GET /stats
Statistics endpoint
```json
{
  "total_logs": 12534,
  "db_size_mb": 234.5,
  "levels": {
    "ERROR": 245,
    "WARN": 1234,
    "INFO": 10320,
    "DEBUG": 735
  }
}
```

### POST /query
Execute a query
```json
{
  "query": "level:ERROR AND service:api",
  "limit": 100,
  "offset": 0
}
```

Response:
```json
{
  "logs": [...],
  "total": 5000,
  "took_ms": 45
}
```

### WS /logs
WebSocket endpoint for real-time log streaming

## Datetime Sliding Behavior

- Relative presets (`15m`, `1h`, `6h`, `24h`, `7d`) use a single query/subscribe setup, then slide client-side.
- Sliding is maintained by pruning stale rows in the UI every 1 second.
- No periodic HTTP `/query` polling is used for sliding windows.
- A 2-minute grace (`120000ms`) is applied before eviction to reduce drops caused by clock skew or late-arriving events.
- Fixed presets (`all`, `today`, `yesterday`, `custom`) do not use sliding pruning.

## Performance

No reproducible throughput, latency, resource-use or capacity benchmarks are published yet. Performance depends on the input format, hardware, storage, retention, query selectivity and concurrent ingestion. Do not treat prior informal figures as guarantees.

- BadgerDB provides local compressed storage.
- Both `/health` and `/stats` call `GetStats`, which scans and decodes stored log entries; these are not constant-time readiness probes. For measurement, use a lightweight listener check and separately measure query readiness and file-source activation.
- Measure release archive and executable sizes from the relevant build rather than assuming a fixed size.

### Component benchmarks

The experimental JSON routing benchmark and CLI comparison are opt-in; see [experiment #94](https://github.com/mchurichi/peek/issues/94). `go test -tags experiment094 -run '^
Run from the repository root with the pinned Go toolchain. The first command prints the four JSON manifests. The second checks fixture verification, timestamp ties and input boundaries. The last two run a short smoke check and Go's calibrated benchmarks.

```bash
mise exec -- go test -count=1 -v -run '^TestFixtures$' ./internal/benchmark
mise exec -- go test -count=1 ./internal/benchmark ./internal/follow ./cmd/peek
mise exec -- go test -run '^$' -bench . -benchmem -benchtime=10x ./internal/benchmark
mise exec -- go test -run '^$' -bench . -benchmem ./internal/benchmark
```

Version 1 generates 100 records in memory with PCG seed 42. Standard uses 512-byte JSON lines. Mixed uses 60 JSON, 30 logfmt (256 bytes) and 10 plain text (128 bytes). Sizes include LF. Standard variants independently change service cardinality from 10 to 100 or replace repeated padding with seeded letters. Structured events start at 2025-01-01 UTC and advance one second per pair of input positions. Raw text uses the parser's ingestion time and is excluded from historical assertions. Every message starts with the producer and sequence token `p0-N`, independent of generated storage IDs or reporting runs.

Each manifest records the profile, origin, record and byte counts, SHA-256, line-size and format histograms, structured level and service distributions, and expected sequence lists per query. List lengths give match counts. The verifier checks actual parsing and matching, including `request_id:"req-1"` versus longer prefixes. Fixture tests pin the digests and compare independent generations. Version intentional fixture changes and review the new digests. The manual Node generator below uses wall-clock timestamps even with a seed.

Separate LF and CRLF tests count bytes before LF (including CR). At 64 KiB the default stdin scanner stops with an error. File following accepts 256 KiB, rejects larger completed lines, advances the checkpoint and continues.

Read ns/op, B/op and allocs/op per named operation. Setup and fixture checks run outside the benchmark loop. Storage uses fresh temporary Badger databases with normal synchronous writes. Store cycles through 100 keys. CommitSource16 measures one 16-record transaction with a synthetic checkpoint. Both overwrite keys on repetition. Query searches 100 stored entries for one exact identifier. These are component costs only. They do not establish sustained ingestion rates, process memory, browser performance or capacity.

For comparisons use a quiet Linux amd64 host (suggested reference: four cores, 8 GiB RAM, local SSD). Record revision, Go version, CPU, GOMAXPROCS, resource limits, filesystem and cache conditions. Keep them fixed across repeated runs. Treat short smoke timings as execution checks only.

### Benchmark artifacts

The independent **CI: Component benchmarks** workflow runs on PR heads targeting main and on pushes to main. Linux runs all 12 benchmarks without the race detector. Each of three repetitions calibrates to a 500 ms target per operation type. The measurement step has five minutes within an eight-minute job. Execution errors or incomplete measurements fail that job. Neither timing thresholds nor a dependency from the release or correctness workflows are configured.

To reproduce on Linux, start in the repository root on a device-backed filesystem. This command gives Go a fresh scratch directory on that volume. Go removes its temporary databases and the subshell removes the empty directory on exit.

```bash
(
  set -e
  TMPDIR=$(mktemp -d "$PWD/peek-bench.XXXXXXXX")
  export TMPDIR
  trap 'rmdir "$TMPDIR"' EXIT
  findmnt -T "$TMPDIR" -o SOURCE,FSTYPE,TARGET
  GOMAXPROCS=$(nproc) mise exec -- go test -run '^$' -bench . -benchmem -count=3 -benchtime=500ms ./internal/benchmark
)
```

Open **Actions → CI: Component benchmarks → run → Summary** for medians. Under **Artifacts**, download `components-<commit>-<run-id>-<attempt>` within 30 days. Extract each revision separately. Check `metadata.txt` for the checkout SHA, Go version, runner image, CPU count, GOMAXPROCS and scratch mount. Compare the same rows in `summary.md` and inspect all three samples in `bench.txt` for spread. Failed runs retain available output when the upload step can run.

The job checks that the scratch mount has a device source. Physical storage, cache warmth and host contention can still vary. Treat these measurements as a reference for that run and reproduce suspected regressions on matched hardware before drawing conclusions.

## Linux Installer Script

`scripts/get-peek.sh` provides Linux install/uninstall for release artifacts published on GitHub Releases.

- Shell target: POSIX `sh` (do not introduce bash-only syntax).
- Supported architectures: `amd64` and `arm64`.
- Default install directory: `~/.local/bin`.
- System install: `--system` targets `/usr/local/bin` (uses `sudo` when needed).
- `uninstall` command removes the installed binary.
- Optional `--purge` removes all `~/.peek` data and config after confirmation.
- Use `--purge --force` for non-interactive purge automation.

The installer depends on GoReleaser archive naming and checksums:

- Release tag: `vX.Y.Z`
- Primary archive lookup: `peek_X.Y.Z_linux_<arch>.tar.gz` (no `v` prefix)
- Fallback archive lookup: `peek_vX.Y.Z_linux_<arch>.tar.gz`
- Checksums file: `checksums.txt`

If `.goreleaser.yml` changes these names, update `scripts/get-peek.sh` in the same change.

## Developer Test Data Generator

This section is for development/testing workflows only; end-user usage stays in `/README.md`.

Use `e2e/loggen.mjs` to generate structured logs with varied levels, levelless rows, and mixed fields for local testing.

### Examples

```bash
# Generate 200 mixed-format logs to stdout
node e2e/loggen.mjs

# Same via npm script
npm run logs:gen -- --count 200

# Generate a finite batch and ingest directly into peek
node e2e/loggen.mjs --count 500 --format mixed | go run ./cmd/peek --all --no-browser

# Rate-limited generation (50 logs/sec)
node e2e/loggen.mjs --count 300 --rate 50 --format json

# Continuous stream (until Ctrl+C)
node e2e/loggen.mjs --follow --rate 20 --format mixed | go run ./cmd/peek --all --no-browser

# Write logs to file and replay later
node e2e/loggen.mjs --count 1000 --out /tmp/peek-sample.log
cat /tmp/peek-sample.log | go run ./cmd/peek --all --no-browser
```

### Options

```text
--count <n>                Number of logs to emit in finite mode (default: 200)
--rate <n>                 Fixed emit rate in logs/sec
--follow                   Stream continuously until Ctrl+C
--format <mixed|json|logfmt>
                           Output format (default: mixed)
--profile <feature>        Data profile (default: feature)
--out <path>               Write output to file (default: stdout)
--seed <n|string>          Deterministic seed for repeatable datasets
--help                     Show usage
```

## Continuous Integration

Every PR and the main release workflow run the existing Linux build, vet, Go race tests, release-helper tests and Chromium E2E tests. A parallel native matrix runs build, vet and all Go tests on `windows-latest` and `macos-26-intel`. Intel tests Darwin filesystem and runtime behaviour; it does not replace ARM64 execution tests. Release builds still compile both architectures. Keep test timeouts bounded and fix portability failures rather than silently skipping them.

### Merge protection

The [main GitHub ruleset](https://github.com/mchurichi/peek/rules/12946591) is active and was configured in repository settings (outside the workflow files). It requires changes to go through pull requests with an up-to-date base and these four successful GitHub Actions check contexts:

- `build-and-test` (Linux build, vet, race and Chromium E2E).
- `Native Go (windows-latest)`.
- `Native Go (macos-26-intel)`.
- `Validate Release Labels And Suggest Bump`.

The check source is restricted to the GitHub Actions integration (ID 15368); a similarly named check from another integration cannot satisfy the rule. No minimum approving-review count is imposed for this personal repository. Deletion and non-fast-forward updates to main are prohibited. CodeQL and benchmark jobs are not required status contexts under this ruleset; continue to inspect their results and do not ignore genuine failures. Keep the named required check contexts stable or deliberately coordinate any workflow rename with the repository ruleset.

Before starting new Peek implementation, bug fixes, CI or documentation changes, open or identify an issue with explicit acceptance criteria. Link the PR to the issue (e.g. `Closes #81`) and verify those criteria before merge. Review the documentation and agent instructions for every PR; update affected files in the same PR, or explicitly note why no documentation change is needed.

## Release Automation

Peek uses label-driven release automation in GitHub Actions:

- `release:patch`, `release:minor`, `release:major`, or `skip-release` must be set on every PR (exactly one).
- A read-only pull-request check validates exactly one label and shows the bump suggestion in its job summary. A separate, non-required workflow posts the suggestion comment from trusted default-branch code after validation finishes. It does not load pull-request code or artifacts. CI also runs `node --test .github/scripts/*.test.cjs` to cover the comment handler, label rules, tag allocation, and publication recovery.
- Recommended Conventional Commit types for PR titles/commits: `feat`, `fix`, `docs`, `chore`, `refactor`, `test`, `perf`, `ci`, `build`, `style`, `revert` (optionally with scope, and `!` for breaking changes).
- Suggestion priority is:
  1. Authenticated `dependabot[bot]` PRs with recognised ecosystem branches use the defaults aligned with `.github/dependabot.yml`: `go_modules` → `release:patch`; `npm_and_yarn` and `github_actions` → `skip-release`.
  2. Other PRs use the conventional PR title, then a `BREAKING CHANGE:` marker in the PR body when no title signal exists.
  3. Conventional commit messages in the PR (highest inferred bump).
  4. Default to `skip-release`.
- Suggestions are advisory; the selected release label determines the release.
- Each main push runs the full native/Chromium CI matrix before a tag can be created. The exact merged main PR supplies the release label; ordinary `skip-release` creates no tag and does not publish. If a previous attempt already allocated a tag for that merge but the PR was then relabelled `skip-release`, the retry fails with the exact tag and SHA instead of silently leaving it unfinished or publishing unexpectedly. An authorised maintainer must inspect the existing publication and explicitly recover only that same tag, without moving or inventing a tag.
- The entire test/tag/publish workflow uses GitHub Actions `queue: max`; up to 100 pending runs are preserved FIFO by when they started waiting (not guaranteed merge order). A newer version may not be minted from an older or diverged commit. Queue overflow or an out-of-order untagged merge requires explicit operator review; inspect canceled/failed runs before further merges.
- A unique existing stable SemVer tag on a merge SHA is reused on retry. Before allocating a successor, the latest version must have a complete, non-draft release with all expected nonempty uploaded assets. This blocks later allocations while a prior publication is unfinished; recover that earlier tag first, then rerun queued/failed main workflows in merge order. An existing candidate tag on another commit, ambiguous tags, or a moved tag is a hard failure, never a forced update.
- The main workflow calls the publisher directly with the allocated tag and expected commit SHA, so publishing stays in the serialized chain. Tag pushes (`v*.*.*`) and manual dispatch from `main` can also publish an existing tag. These entry points remain available for recovery/manual tagging; they do not rerun the main CI matrix and are not a substitute for the tested automatic path. All publish attempts for a given tag serialize; the publisher verifies the tag, exact source commit, and main ancestry for fresh releases before invoking GoReleaser. It skips an already published release with all six expected archives plus `checksums.txt`; it never overwrites an incomplete published release automatically.

### Release recovery

1. If the main tag job failed or was canceled, inspect its exact SHA and PR label before rerunning that workflow. If a tag already points to the exact tested merge, reuse it. Never delete/move a tag to retry a release. If a newer version has already been allocated and the earlier merge is untagged, stop; review the version history and release policy manually rather than tagging old code with a higher version.
2. If publishing failed, the next new version allocation is blocked until the latest published release is complete. Inspect the release page and assets for the original tag. First prefer rerunning the failed publish job of the original main workflow. Alternatively run **Release: Publish Artifacts From Tag** manually from `main` with the existing tag and its original commit SHA (recommended to supply both). The workflow only publishes the tag and never allocates a new version.
3. If a previous attempt left an unpublished draft, verify the draft tag/commit and assets. An authorised maintainer can delete only that unfinished draft (not the tag), then retry the same tag. Do not delete published releases or overwrite their assets. An incomplete published release requires manual review. If a newer tag exists, a missing older publication also requires manual review to avoid moving the latest release backwards.
4. Review the actual GoReleaser result, all six expected archives and checksum file. Do not use real tags or publication to test these changes; use the mocked test suite.

## Roadmap

### Phase 2 (Future)
- UI support for multiple collectors
- Log export/download
- TLS/HTTPS support
- Additional log formats
 -bench '^(BenchmarkParse|BenchmarkExperiment094)
Run from the repository root with the pinned Go toolchain. The first command prints the four JSON manifests. The second checks fixture verification, timestamp ties and input boundaries. The last two run a short smoke check and Go's calibrated benchmarks.

```bash
mise exec -- go test -count=1 -v -run '^TestFixtures$' ./internal/benchmark
mise exec -- go test -count=1 ./internal/benchmark ./internal/follow ./cmd/peek
mise exec -- go test -run '^$' -bench . -benchmem -benchtime=10x ./internal/benchmark
mise exec -- go test -run '^$' -bench . -benchmem ./internal/benchmark
```

Version 1 generates 100 records in memory with PCG seed 42. Standard uses 512-byte JSON lines. Mixed uses 60 JSON, 30 logfmt (256 bytes) and 10 plain text (128 bytes). Sizes include LF. Standard variants independently change service cardinality from 10 to 100 or replace repeated padding with seeded letters. Structured events start at 2025-01-01 UTC and advance one second per pair of input positions. Raw text uses the parser's ingestion time and is excluded from historical assertions. Every message starts with the producer and sequence token `p0-N`, independent of generated storage IDs or reporting runs.

Each manifest records the profile, origin, record and byte counts, SHA-256, line-size and format histograms, structured level and service distributions, and expected sequence lists per query. List lengths give match counts. The verifier checks actual parsing and matching, including `request_id:"req-1"` versus longer prefixes. Fixture tests pin the digests and compare independent generations. Version intentional fixture changes and review the new digests. The manual Node generator below uses wall-clock timestamps even with a seed.

Separate LF and CRLF tests count bytes before LF (including CR). At 64 KiB the default stdin scanner stops with an error. File following accepts 256 KiB, rejects larger completed lines, advances the checkpoint and continues.

Read ns/op, B/op and allocs/op per named operation. Setup and fixture checks run outside the benchmark loop. Storage uses fresh temporary Badger databases with normal synchronous writes. Store cycles through 100 keys. CommitSource16 measures one 16-record transaction with a synthetic checkpoint. Both overwrite keys on repetition. Query searches 100 stored entries for one exact identifier. These are component costs only. They do not establish sustained ingestion rates, process memory, browser performance or capacity.

For comparisons use a quiet Linux amd64 host (suggested reference: four cores, 8 GiB RAM, local SSD). Record revision, Go version, CPU, GOMAXPROCS, resource limits, filesystem and cache conditions. Keep them fixed across repeated runs. Treat short smoke timings as execution checks only.

### Benchmark artifacts

The independent **CI: Component benchmarks** workflow runs on PR heads targeting main and on pushes to main. Linux runs all 12 benchmarks without the race detector. Each of three repetitions calibrates to a 500 ms target per operation type. The measurement step has five minutes within an eight-minute job. Execution errors or incomplete measurements fail that job. Neither timing thresholds nor a dependency from the release or correctness workflows are configured.

To reproduce on Linux, start in the repository root on a device-backed filesystem. This command gives Go a fresh scratch directory on that volume. Go removes its temporary databases and the subshell removes the empty directory on exit.

```bash
(
  set -e
  TMPDIR=$(mktemp -d "$PWD/peek-bench.XXXXXXXX")
  export TMPDIR
  trap 'rmdir "$TMPDIR"' EXIT
  findmnt -T "$TMPDIR" -o SOURCE,FSTYPE,TARGET
  GOMAXPROCS=$(nproc) mise exec -- go test -run '^$' -bench . -benchmem -count=3 -benchtime=500ms ./internal/benchmark
)
```

Open **Actions → CI: Component benchmarks → run → Summary** for medians. Under **Artifacts**, download `components-<commit>-<run-id>-<attempt>` within 30 days. Extract each revision separately. Check `metadata.txt` for the checkout SHA, Go version, runner image, CPU count, GOMAXPROCS and scratch mount. Compare the same rows in `summary.md` and inspect all three samples in `bench.txt` for spread. Failed runs retain available output when the upload step can run.

The job checks that the scratch mount has a device source. Physical storage, cache warmth and host contention can still vary. Treat these measurements as a reference for that run and reproduce suspected regressions on matched hardware before drawing conclusions.

## Linux Installer Script

`scripts/get-peek.sh` provides Linux install/uninstall for release artifacts published on GitHub Releases.

- Shell target: POSIX `sh` (do not introduce bash-only syntax).
- Supported architectures: `amd64` and `arm64`.
- Default install directory: `~/.local/bin`.
- System install: `--system` targets `/usr/local/bin` (uses `sudo` when needed).
- `uninstall` command removes the installed binary.
- Optional `--purge` removes all `~/.peek` data and config after confirmation.
- Use `--purge --force` for non-interactive purge automation.

The installer depends on GoReleaser archive naming and checksums:

- Release tag: `vX.Y.Z`
- Primary archive lookup: `peek_X.Y.Z_linux_<arch>.tar.gz` (no `v` prefix)
- Fallback archive lookup: `peek_vX.Y.Z_linux_<arch>.tar.gz`
- Checksums file: `checksums.txt`

If `.goreleaser.yml` changes these names, update `scripts/get-peek.sh` in the same change.

## Developer Test Data Generator

This section is for development/testing workflows only; end-user usage stays in `/README.md`.

Use `e2e/loggen.mjs` to generate structured logs with varied levels, levelless rows, and mixed fields for local testing.

### Examples

```bash
# Generate 200 mixed-format logs to stdout
node e2e/loggen.mjs

# Same via npm script
npm run logs:gen -- --count 200

# Generate a finite batch and ingest directly into peek
node e2e/loggen.mjs --count 500 --format mixed | go run ./cmd/peek --all --no-browser

# Rate-limited generation (50 logs/sec)
node e2e/loggen.mjs --count 300 --rate 50 --format json

# Continuous stream (until Ctrl+C)
node e2e/loggen.mjs --follow --rate 20 --format mixed | go run ./cmd/peek --all --no-browser

# Write logs to file and replay later
node e2e/loggen.mjs --count 1000 --out /tmp/peek-sample.log
cat /tmp/peek-sample.log | go run ./cmd/peek --all --no-browser
```

### Options

```text
--count <n>                Number of logs to emit in finite mode (default: 200)
--rate <n>                 Fixed emit rate in logs/sec
--follow                   Stream continuously until Ctrl+C
--format <mixed|json|logfmt>
                           Output format (default: mixed)
--profile <feature>        Data profile (default: feature)
--out <path>               Write output to file (default: stdout)
--seed <n|string>          Deterministic seed for repeatable datasets
--help                     Show usage
```

## Continuous Integration

Every PR and the main release workflow run the existing Linux build, vet, Go race tests, release-helper tests and Chromium E2E tests. A parallel native matrix runs build, vet and all Go tests on `windows-latest` and `macos-26-intel`. Intel tests Darwin filesystem and runtime behaviour; it does not replace ARM64 execution tests. Release builds still compile both architectures. Keep test timeouts bounded and fix portability failures rather than silently skipping them.

### Merge protection

The [main GitHub ruleset](https://github.com/mchurichi/peek/rules/12946591) is active and was configured in repository settings (outside the workflow files). It requires changes to go through pull requests with an up-to-date base and these four successful GitHub Actions check contexts:

- `build-and-test` (Linux build, vet, race and Chromium E2E).
- `Native Go (windows-latest)`.
- `Native Go (macos-26-intel)`.
- `Validate Release Labels And Suggest Bump`.

The check source is restricted to the GitHub Actions integration (ID 15368); a similarly named check from another integration cannot satisfy the rule. No minimum approving-review count is imposed for this personal repository. Deletion and non-fast-forward updates to main are prohibited. CodeQL and benchmark jobs are not required status contexts under this ruleset; continue to inspect their results and do not ignore genuine failures. Keep the named required check contexts stable or deliberately coordinate any workflow rename with the repository ruleset.

Before starting new Peek implementation, bug fixes, CI or documentation changes, open or identify an issue with explicit acceptance criteria. Link the PR to the issue (e.g. `Closes #81`) and verify those criteria before merge. Review the documentation and agent instructions for every PR; update affected files in the same PR, or explicitly note why no documentation change is needed.

## Release Automation

Peek uses label-driven release automation in GitHub Actions:

- `release:patch`, `release:minor`, `release:major`, or `skip-release` must be set on every PR (exactly one).
- A read-only pull-request check validates exactly one label and shows the bump suggestion in its job summary. A separate, non-required workflow posts the suggestion comment from trusted default-branch code after validation finishes. It does not load pull-request code or artifacts. CI also runs `node --test .github/scripts/*.test.cjs` to cover the comment handler, label rules, tag allocation, and publication recovery.
- Recommended Conventional Commit types for PR titles/commits: `feat`, `fix`, `docs`, `chore`, `refactor`, `test`, `perf`, `ci`, `build`, `style`, `revert` (optionally with scope, and `!` for breaking changes).
- Suggestion priority is:
  1. Authenticated `dependabot[bot]` PRs with recognised ecosystem branches use the defaults aligned with `.github/dependabot.yml`: `go_modules` → `release:patch`; `npm_and_yarn` and `github_actions` → `skip-release`.
  2. Other PRs use the conventional PR title, then a `BREAKING CHANGE:` marker in the PR body when no title signal exists.
  3. Conventional commit messages in the PR (highest inferred bump).
  4. Default to `skip-release`.
- Suggestions are advisory; the selected release label determines the release.
- Each main push runs the full native/Chromium CI matrix before a tag can be created. The exact merged main PR supplies the release label; ordinary `skip-release` creates no tag and does not publish. If a previous attempt already allocated a tag for that merge but the PR was then relabelled `skip-release`, the retry fails with the exact tag and SHA instead of silently leaving it unfinished or publishing unexpectedly. An authorised maintainer must inspect the existing publication and explicitly recover only that same tag, without moving or inventing a tag.
- The entire test/tag/publish workflow uses GitHub Actions `queue: max`; up to 100 pending runs are preserved FIFO by when they started waiting (not guaranteed merge order). A newer version may not be minted from an older or diverged commit. Queue overflow or an out-of-order untagged merge requires explicit operator review; inspect canceled/failed runs before further merges.
- A unique existing stable SemVer tag on a merge SHA is reused on retry. Before allocating a successor, the latest version must have a complete, non-draft release with all expected nonempty uploaded assets. This blocks later allocations while a prior publication is unfinished; recover that earlier tag first, then rerun queued/failed main workflows in merge order. An existing candidate tag on another commit, ambiguous tags, or a moved tag is a hard failure, never a forced update.
- The main workflow calls the publisher directly with the allocated tag and expected commit SHA, so publishing stays in the serialized chain. Tag pushes (`v*.*.*`) and manual dispatch from `main` can also publish an existing tag. These entry points remain available for recovery/manual tagging; they do not rerun the main CI matrix and are not a substitute for the tested automatic path. All publish attempts for a given tag serialize; the publisher verifies the tag, exact source commit, and main ancestry for fresh releases before invoking GoReleaser. It skips an already published release with all six expected archives plus `checksums.txt`; it never overwrites an incomplete published release automatically.

### Release recovery

1. If the main tag job failed or was canceled, inspect its exact SHA and PR label before rerunning that workflow. If a tag already points to the exact tested merge, reuse it. Never delete/move a tag to retry a release. If a newer version has already been allocated and the earlier merge is untagged, stop; review the version history and release policy manually rather than tagging old code with a higher version.
2. If publishing failed, the next new version allocation is blocked until the latest published release is complete. Inspect the release page and assets for the original tag. First prefer rerunning the failed publish job of the original main workflow. Alternatively run **Release: Publish Artifacts From Tag** manually from `main` with the existing tag and its original commit SHA (recommended to supply both). The workflow only publishes the tag and never allocates a new version.
3. If a previous attempt left an unpublished draft, verify the draft tag/commit and assets. An authorised maintainer can delete only that unfinished draft (not the tag), then retry the same tag. Do not delete published releases or overwrite their assets. An incomplete published release requires manual review. If a newer tag exists, a missing older publication also requires manual review to avoid moving the latest release backwards.
4. Review the actual GoReleaser result, all six expected archives and checksum file. Do not use real tags or publication to test these changes; use the mocked test suite.

## Roadmap

### Phase 2 (Future)
- UI support for multiple collectors
- Log export/download
- TLS/HTTPS support
- Additional log formats
 -benchmem ./internal/benchmark` runs the additional cases. The CLI harness is `python3 scripts/experiments/094-json-decode-ingest.py BASELINE_BINARY VARIANT_BINARY` (Linux, synthetic temporary DBs only). Neither changes the standard CI benchmark set.

Run from the repository root with the pinned Go toolchain. The first command prints the four JSON manifests. The second checks fixture verification, timestamp ties and input boundaries. The last two run a short smoke check and Go's calibrated benchmarks.

```bash
mise exec -- go test -count=1 -v -run '^TestFixtures$' ./internal/benchmark
mise exec -- go test -count=1 ./internal/benchmark ./internal/follow ./cmd/peek
mise exec -- go test -run '^$' -bench . -benchmem -benchtime=10x ./internal/benchmark
mise exec -- go test -run '^$' -bench . -benchmem ./internal/benchmark
```

Version 1 generates 100 records in memory with PCG seed 42. Standard uses 512-byte JSON lines. Mixed uses 60 JSON, 30 logfmt (256 bytes) and 10 plain text (128 bytes). Sizes include LF. Standard variants independently change service cardinality from 10 to 100 or replace repeated padding with seeded letters. Structured events start at 2025-01-01 UTC and advance one second per pair of input positions. Raw text uses the parser's ingestion time and is excluded from historical assertions. Every message starts with the producer and sequence token `p0-N`, independent of generated storage IDs or reporting runs.

Each manifest records the profile, origin, record and byte counts, SHA-256, line-size and format histograms, structured level and service distributions, and expected sequence lists per query. List lengths give match counts. The verifier checks actual parsing and matching, including `request_id:"req-1"` versus longer prefixes. Fixture tests pin the digests and compare independent generations. Version intentional fixture changes and review the new digests. The manual Node generator below uses wall-clock timestamps even with a seed.

Separate LF and CRLF tests count bytes before LF (including CR). At 64 KiB the default stdin scanner stops with an error. File following accepts 256 KiB, rejects larger completed lines, advances the checkpoint and continues.

Read ns/op, B/op and allocs/op per named operation. Setup and fixture checks run outside the benchmark loop. Storage uses fresh temporary Badger databases with normal synchronous writes. Store cycles through 100 keys. CommitSource16 measures one 16-record transaction with a synthetic checkpoint. Both overwrite keys on repetition. Query searches 100 stored entries for one exact identifier. These are component costs only. They do not establish sustained ingestion rates, process memory, browser performance or capacity.

For comparisons use a quiet Linux amd64 host (suggested reference: four cores, 8 GiB RAM, local SSD). Record revision, Go version, CPU, GOMAXPROCS, resource limits, filesystem and cache conditions. Keep them fixed across repeated runs. Treat short smoke timings as execution checks only.

### Benchmark artifacts

The independent **CI: Component benchmarks** workflow runs on PR heads targeting main and on pushes to main. Linux runs all 12 benchmarks without the race detector. Each of three repetitions calibrates to a 500 ms target per operation type. The measurement step has five minutes within an eight-minute job. Execution errors or incomplete measurements fail that job. Neither timing thresholds nor a dependency from the release or correctness workflows are configured.

To reproduce on Linux, start in the repository root on a device-backed filesystem. This command gives Go a fresh scratch directory on that volume. Go removes its temporary databases and the subshell removes the empty directory on exit.

```bash
(
  set -e
  TMPDIR=$(mktemp -d "$PWD/peek-bench.XXXXXXXX")
  export TMPDIR
  trap 'rmdir "$TMPDIR"' EXIT
  findmnt -T "$TMPDIR" -o SOURCE,FSTYPE,TARGET
  GOMAXPROCS=$(nproc) mise exec -- go test -run '^$' -bench . -benchmem -count=3 -benchtime=500ms ./internal/benchmark
)
```

Open **Actions → CI: Component benchmarks → run → Summary** for medians. Under **Artifacts**, download `components-<commit>-<run-id>-<attempt>` within 30 days. Extract each revision separately. Check `metadata.txt` for the checkout SHA, Go version, runner image, CPU count, GOMAXPROCS and scratch mount. Compare the same rows in `summary.md` and inspect all three samples in `bench.txt` for spread. Failed runs retain available output when the upload step can run.

The job checks that the scratch mount has a device source. Physical storage, cache warmth and host contention can still vary. Treat these measurements as a reference for that run and reproduce suspected regressions on matched hardware before drawing conclusions.

## Linux Installer Script

`scripts/get-peek.sh` provides Linux install/uninstall for release artifacts published on GitHub Releases.

- Shell target: POSIX `sh` (do not introduce bash-only syntax).
- Supported architectures: `amd64` and `arm64`.
- Default install directory: `~/.local/bin`.
- System install: `--system` targets `/usr/local/bin` (uses `sudo` when needed).
- `uninstall` command removes the installed binary.
- Optional `--purge` removes all `~/.peek` data and config after confirmation.
- Use `--purge --force` for non-interactive purge automation.

The installer depends on GoReleaser archive naming and checksums:

- Release tag: `vX.Y.Z`
- Primary archive lookup: `peek_X.Y.Z_linux_<arch>.tar.gz` (no `v` prefix)
- Fallback archive lookup: `peek_vX.Y.Z_linux_<arch>.tar.gz`
- Checksums file: `checksums.txt`

If `.goreleaser.yml` changes these names, update `scripts/get-peek.sh` in the same change.

## Developer Test Data Generator

This section is for development/testing workflows only; end-user usage stays in `/README.md`.

Use `e2e/loggen.mjs` to generate structured logs with varied levels, levelless rows, and mixed fields for local testing.

### Examples

```bash
# Generate 200 mixed-format logs to stdout
node e2e/loggen.mjs

# Same via npm script
npm run logs:gen -- --count 200

# Generate a finite batch and ingest directly into peek
node e2e/loggen.mjs --count 500 --format mixed | go run ./cmd/peek --all --no-browser

# Rate-limited generation (50 logs/sec)
node e2e/loggen.mjs --count 300 --rate 50 --format json

# Continuous stream (until Ctrl+C)
node e2e/loggen.mjs --follow --rate 20 --format mixed | go run ./cmd/peek --all --no-browser

# Write logs to file and replay later
node e2e/loggen.mjs --count 1000 --out /tmp/peek-sample.log
cat /tmp/peek-sample.log | go run ./cmd/peek --all --no-browser
```

### Options

```text
--count <n>                Number of logs to emit in finite mode (default: 200)
--rate <n>                 Fixed emit rate in logs/sec
--follow                   Stream continuously until Ctrl+C
--format <mixed|json|logfmt>
                           Output format (default: mixed)
--profile <feature>        Data profile (default: feature)
--out <path>               Write output to file (default: stdout)
--seed <n|string>          Deterministic seed for repeatable datasets
--help                     Show usage
```

## Continuous Integration

Every PR and the main release workflow run the existing Linux build, vet, Go race tests, release-helper tests and Chromium E2E tests. A parallel native matrix runs build, vet and all Go tests on `windows-latest` and `macos-26-intel`. Intel tests Darwin filesystem and runtime behaviour; it does not replace ARM64 execution tests. Release builds still compile both architectures. Keep test timeouts bounded and fix portability failures rather than silently skipping them.

### Merge protection

The [main GitHub ruleset](https://github.com/mchurichi/peek/rules/12946591) is active and was configured in repository settings (outside the workflow files). It requires changes to go through pull requests with an up-to-date base and these four successful GitHub Actions check contexts:

- `build-and-test` (Linux build, vet, race and Chromium E2E).
- `Native Go (windows-latest)`.
- `Native Go (macos-26-intel)`.
- `Validate Release Labels And Suggest Bump`.

The check source is restricted to the GitHub Actions integration (ID 15368); a similarly named check from another integration cannot satisfy the rule. No minimum approving-review count is imposed for this personal repository. Deletion and non-fast-forward updates to main are prohibited. CodeQL and benchmark jobs are not required status contexts under this ruleset; continue to inspect their results and do not ignore genuine failures. Keep the named required check contexts stable or deliberately coordinate any workflow rename with the repository ruleset.

Before starting new Peek implementation, bug fixes, CI or documentation changes, open or identify an issue with explicit acceptance criteria. Link the PR to the issue (e.g. `Closes #81`) and verify those criteria before merge. Review the documentation and agent instructions for every PR; update affected files in the same PR, or explicitly note why no documentation change is needed.

## Release Automation

Peek uses label-driven release automation in GitHub Actions:

- `release:patch`, `release:minor`, `release:major`, or `skip-release` must be set on every PR (exactly one).
- A read-only pull-request check validates exactly one label and shows the bump suggestion in its job summary. A separate, non-required workflow posts the suggestion comment from trusted default-branch code after validation finishes. It does not load pull-request code or artifacts. CI also runs `node --test .github/scripts/*.test.cjs` to cover the comment handler, label rules, tag allocation, and publication recovery.
- Recommended Conventional Commit types for PR titles/commits: `feat`, `fix`, `docs`, `chore`, `refactor`, `test`, `perf`, `ci`, `build`, `style`, `revert` (optionally with scope, and `!` for breaking changes).
- Suggestion priority is:
  1. Authenticated `dependabot[bot]` PRs with recognised ecosystem branches use the defaults aligned with `.github/dependabot.yml`: `go_modules` → `release:patch`; `npm_and_yarn` and `github_actions` → `skip-release`.
  2. Other PRs use the conventional PR title, then a `BREAKING CHANGE:` marker in the PR body when no title signal exists.
  3. Conventional commit messages in the PR (highest inferred bump).
  4. Default to `skip-release`.
- Suggestions are advisory; the selected release label determines the release.
- Each main push runs the full native/Chromium CI matrix before a tag can be created. The exact merged main PR supplies the release label; ordinary `skip-release` creates no tag and does not publish. If a previous attempt already allocated a tag for that merge but the PR was then relabelled `skip-release`, the retry fails with the exact tag and SHA instead of silently leaving it unfinished or publishing unexpectedly. An authorised maintainer must inspect the existing publication and explicitly recover only that same tag, without moving or inventing a tag.
- The entire test/tag/publish workflow uses GitHub Actions `queue: max`; up to 100 pending runs are preserved FIFO by when they started waiting (not guaranteed merge order). A newer version may not be minted from an older or diverged commit. Queue overflow or an out-of-order untagged merge requires explicit operator review; inspect canceled/failed runs before further merges.
- A unique existing stable SemVer tag on a merge SHA is reused on retry. Before allocating a successor, the latest version must have a complete, non-draft release with all expected nonempty uploaded assets. This blocks later allocations while a prior publication is unfinished; recover that earlier tag first, then rerun queued/failed main workflows in merge order. An existing candidate tag on another commit, ambiguous tags, or a moved tag is a hard failure, never a forced update.
- The main workflow calls the publisher directly with the allocated tag and expected commit SHA, so publishing stays in the serialized chain. Tag pushes (`v*.*.*`) and manual dispatch from `main` can also publish an existing tag. These entry points remain available for recovery/manual tagging; they do not rerun the main CI matrix and are not a substitute for the tested automatic path. All publish attempts for a given tag serialize; the publisher verifies the tag, exact source commit, and main ancestry for fresh releases before invoking GoReleaser. It skips an already published release with all six expected archives plus `checksums.txt`; it never overwrites an incomplete published release automatically.

### Release recovery

1. If the main tag job failed or was canceled, inspect its exact SHA and PR label before rerunning that workflow. If a tag already points to the exact tested merge, reuse it. Never delete/move a tag to retry a release. If a newer version has already been allocated and the earlier merge is untagged, stop; review the version history and release policy manually rather than tagging old code with a higher version.
2. If publishing failed, the next new version allocation is blocked until the latest published release is complete. Inspect the release page and assets for the original tag. First prefer rerunning the failed publish job of the original main workflow. Alternatively run **Release: Publish Artifacts From Tag** manually from `main` with the existing tag and its original commit SHA (recommended to supply both). The workflow only publishes the tag and never allocates a new version.
3. If a previous attempt left an unpublished draft, verify the draft tag/commit and assets. An authorised maintainer can delete only that unfinished draft (not the tag), then retry the same tag. Do not delete published releases or overwrite their assets. An incomplete published release requires manual review. If a newer tag exists, a missing older publication also requires manual review to avoid moving the latest release backwards.
4. Review the actual GoReleaser result, all six expected archives and checksum file. Do not use real tags or publication to test these changes; use the mocked test suite.

## Roadmap

### Phase 2 (Future)
- UI support for multiple collectors
- Log export/download
- TLS/HTTPS support
- Additional log formats
