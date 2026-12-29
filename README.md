# Peek

[![CI](https://github.com/mchurichi/peek/actions/workflows/release-create-tag-from-merged-pr-label.yml/badge.svg?branch=main)](https://github.com/mchurichi/peek/actions/workflows/release-create-tag-from-merged-pr-label.yml?query=branch%3Amain)

A minimalist, dev-first CLI log collector and web UI. Follow local files or pipe logs into `peek`, store them locally, and query them through a real-time web dashboard.

```bash
$ kubectl logs -l app=frontdesk -w | peek

2026/02/18 02:30:20 Starting collect mode...
2026/02/18 02:30:20 Web UI available at http://localhost:8080
2026/02/18 02:30:20 Starting server on http://localhost:8080
```

![Peek — Lucene query filtering errors and warnings across microservices](docs/screenshot.png)

## Features

- 🚀 **Single binary** - No external runtime dependencies
- 📁 **Local file following** - Durable checkpoints, glob discovery, rotation recovery and gap diagnostics
- 📊 **Structured log support** - Auto-detects JSON and logfmt (key-value) formats
- 💾 **Local storage** - BadgerDB with configurable retention
- 🔍 **Lucene queries** - Powerful search syntax
- ⚡ **Real-time updates** - WebSocket streaming
- 🎨 **Web UI** - Clean, minimal interface
- ⚙️ **Configurable** - TOML config + CLI flags

## Installation

Download a prebuilt archive from [GitHub Releases](https://github.com/mchurichi/peek/releases/latest) for Linux, macOS (Darwin) or Windows, on either `amd64` (Intel/AMD 64-bit) or `arm64` (including Apple Silicon). Extract the archive and run `peek` (`peek.exe` on Windows); check the archive against `checksums.txt`. The Linux installer below is for Linux only.

```bash
# Linux quick install (latest) to ~/.local/bin
curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- install

# Linux quick install (specific version)
curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- install --version v0.1.0

# Linux system install to /usr/local/bin (uses sudo when needed)
curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- install --system

# Linux uninstall (remove binary only)
curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- uninstall

# Linux uninstall + remove all ~/.peek data/config
curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- uninstall --purge

# Linux uninstall + purge non-interactively
curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- uninstall --purge --force

# Build from source
git clone https://github.com/mchurichi/peek.git
cd peek
go build -o peek ./cmd/peek

# Or install directly
go install github.com/mchurichi/peek/cmd/peek@latest
```

## Quick Start

### Collect & View in Real Time (Fresh Mode)

Pipe logs from any source — the web UI starts automatically and shows only logs from the current session:

```bash
# From a file (fresh mode - only shows logs from this session)
cat application.log | peek

# From a running process
docker logs my-container | peek

# From kubectl
kubectl logs my-pod -f | peek

# With a custom port
kubectl logs my-pod -f | peek --port 8081

# Show all historic logs alongside new ones
kubectl logs my-pod -f | peek --all
```

The browser auto-opens to `http://localhost:8080`. Logs stream to the UI in real time via WebSocket. 

**Fresh Mode (default)**: By default, the UI only shows logs from the current piping session. Historic logs in the database are filtered out. This is ideal for live debugging.

**All Mode (`--all`)**: Use the `--all` flag to see all stored logs alongside newly piped ones.

After stdin closes, the server stays alive so you can keep browsing — press `Ctrl+C` to exit.

### Follow local files

```bash
peek --follow app.log --follow worker.log
peek --follow 'logs/*.log' --from-start
```

Quote globs so Peek can discover new matches. Use regular text files on a local filesystem. Choose patterns for the **active logs**. A broad pattern such as `app.log*` also selects backups as primary inputs.

- **First encounter** starts at the current end of each file, including new glob matches. If the existing file ends mid-line, Peek skips its continuation through the next newline. Use `--from-start` to read the current files from byte zero.
- **Restart** resumes each saved position, even with `--from-start`. Use the same database and primary paths. File mode shows stored history. You can pipe stdin at the same time. Closing stdin leaves the files running.
- **Rotation** starts a replacement at byte zero and drains the old open file. Peek also looks for previously followed files in the same directory after a restart.
- **Shutdown** with Ctrl+C finishes the in-flight file batch. Peek retries complete, uncommitted lines on restart if the original bytes are still available.

To save the same settings in `~/.peek/config.toml`:

```toml
[follow]
paths = ["app.log", "logs/*.log"]
from_start = false
```

Relative TOML paths start at the configuration directory. Relative CLI paths start at the working directory. Any `--follow` arguments replace the configured list. Use `--from-start=false` to override the TOML start policy or `peek --no-follow` to browse without starting configured inputs.

#### Find logs from a file

Expand a row to see source fields, filter by a value or pin it as a column.

```text
@source.name:"app.log" AND level:ERROR
@source.path:"/var/log/my app/worker.log"
@source.generation:*
@source.offset > 4096
```

The path identifies the logical source across renames. Offsets cover the original bytes from `@source.offset` up to, but excluding, `@source.end`, including the newline. Application fields such as `source` are preserved. Prefix literal keys starting with `@source.` or `@fields.` with `@fields.` to query them, e.g. `@fields.@source.name`.

#### Offline recovery and gaps

Suppose Peek stopped at byte 800 in `app.log`. When it restarts, it finds that same file at `app.log.3` and verifies its saved content samples.

| File at restart | What Peek does |
|---|---|
| `app.log.4` | Leaves the older archive alone |
| `app.log.3` | Resumes the previous file at byte 800 |
| `app.log.2` | Reads from zero if previously unseen and unclaimed |
| `app.log.1` | Applies the same rule |
| `app.log` | Reads the replacement from zero |

This works automatically for conventional numeric renames. If `.2` is missing, Peek records a gap and still recovers `.1`. If the previous file cannot be found, Peek reports the uncertainty and skips speculative archive imports. It also excludes existing archives on first startup, including with `--from-start`. A manually restored backup placed in an intermediate slot can look like a real rotation. Peek cannot reconstruct arbitrary archive naming schemes, decompress archives or infer every rotation that happened while offline.

**Copytruncate can lose data.** If the writer copies the file and truncates it in place, Peek starts a new generation on observed shrinkage or changed content samples. It never automatically imports an unverified copy to fill that gap. Bytes written between copying and truncation can disappear. A truncate and rapid regrowth with matching samples can escape detection.

Inspect progress and recent gaps locally while following files:

```bash
curl http://127.0.0.1:8080/sources
```

Check `discovery_errors`, each source's `last_error`, `lag`, `gap_count`, `gaps` and `generations`. A gap reports the affected generation, reason, committed offset and last observed end. These positions describe what Peek knew at detection time. They cannot measure writes Peek never saw. A missing intermediate archive has unknown length. Gap history survives restart, including after a file is later recovered. If an archive is still available, verify its contents before manually importing it to avoid duplicates.

Peek waits for LF or CRLF in file mode. Empty lines, invalid UTF-8, lines over 256 KiB before LF and forced-format mismatches are counted as rejections. Their complete byte ranges are consumed. Check `rejected` and `last_rejection` on each generation. Auto detection keeps the existing raw fallback. An unfinished line stays pending until completed or its generation becomes unavailable.

Peek tracks up to 32 primary paths and 64 retained file handles. Unavailable inputs retry with backoff. If limits are reached, narrow the patterns and check diagnostics. [Recovery details and limits](docs/README.md#file-recovery) describe the discovery and history bounds.

#### Cleaning and intentional re-import

Retention and `peek db clean` remove logs and **preserve file positions**. Old event timestamps can cause imported records to expire under the normal retention policy. Changing the database starts an independent collection history.

#### Automatic retention and disk pressure

The default policy retains up to seven days of event timestamps and targets
1 GB of local disk allocation, with both limits applied independently. Set
`--retention-days 0` to disable age expiry, or `--retention-size 0` to disable
size trimming. Peek periodically checks retention even while idle, removes
the oldest eligible log records in bounded batches, and tries to reclaim
unused value-log space. Checkpoints are never removed by automatic retention.

The size setting is a **disk usage target, not an exact filesystem quota**.
Badger's active write log, metadata and temporary compaction files can make
actual allocation larger than the target. Peek does not repeatedly erase a
viable live history merely to compensate for obsolete or temporary files.
It pauses new durable writes at a higher admission watermark or if the
filesystem's free-space reserve is threatened. The file follower retries
without advancing its checkpoint; piped input pauses while the same record
awaits storage. If interrupted while a stdin record is uncommitted, Peek
reports it as such instead of silently acknowledging it. Remove unrelated
disk usage or increase the target if pressure persists. Badger cannot always
reclaim an active segment while idle; a graceful stop/reopen may reclaim
space after normal engine compaction.

`peek db stats` distinguishes Badger's estimate from sampled actual on-disk
allocation and free space. `GET /retention` reports current watermarks,
cleanup/GC status and any pause/error; the web UI shows a warning when
storage is paused or maintenance fails. Already displayed live rows may
remain visible until a fresh query; expired/evicted history is removed
from durable storage.

To re-import one current file, stop Peek and run:

```bash
peek db reset-source --path app.log --force
peek --follow app.log --from-start
```

Use the exact primary path from `/sources` and the same `--db-path` or `--config` on both commands if applicable. Reset forgets this source's generations, exclusions and diagnostics. Existing logs remain, so re-import can create duplicates. Without `--from-start`, the usual first-encounter policy applies.

### Browse Previously Collected Logs

Start the web UI to browse all stored logs without starting any configured file input:

```bash
peek --no-follow
```

Plain `peek` also browses history when no file inputs are configured and stdin is not piped. If `[follow].paths` is configured, plain `peek` resumes following those files.

### Database Management

View and manage your log database:

```bash
# Show database statistics
peek db stats

# Delete all logs (with confirmation)
peek db clean

# Delete all logs (skip confirmation)
peek db clean --force

# Delete logs older than 7 days
peek db clean --older-than 7d --force

# Delete only DEBUG level logs
peek db clean --level DEBUG --force
```

## Usage

### Version

Print the build version (supports `-ldflags` injection at build/release time):

```bash
peek version
```

### Collect Mode

Collects logs from stdin and/or follows local files, with an embedded web UI for real-time viewing. Stdin-only collection defaults to fresh mode; file following shows stored history.

```bash
cat app.log | peek [OPTIONS]
peek --follow FILE [OPTIONS]

Options:
  --follow PATH          Follow a file or quoted glob (repeatable)
  --from-start           Read new file inputs from byte zero
  --no-follow            Disable configured file inputs
  --all                  Show all historic logs alongside new ones (default: fresh mode)
  --config FILE          Path to config file (default: ~/.peek/config.toml)
  --db-path PATH         Database path (default: ~/.peek/db)
  --retention-size SIZE  Disk usage target (e.g., 1GB, 500MB; 0 disables size trimming)
  --retention-days DAYS  Max age of logs (default: 7)
  --format FORMAT        auto | json | logfmt (default: auto)
  --port PORT            HTTP port for embedded web UI (default: 8080)
  --no-browser           Don't auto-open browser
  --help                 Show help
```

### Standalone Mode

Browse previously collected logs (no stdin required):

```bash
peek --no-follow [OPTIONS]

Options:
  --no-follow        Disable configured file inputs
  --config FILE      Path to config file (default: ~/.peek/config.toml)
  --db-path PATH    Database path (default: ~/.peek/db)
  --port PORT       HTTP port (default: 8080)
  --no-browser      Don't auto-open browser
  --help             Show help
```

### Database Management

Manage your log database:

```bash
# Show database statistics
peek db stats [OPTIONS]

# Delete logs from database
peek db clean [OPTIONS]

# Forget one file checkpoint, keeping existing logs
peek db reset-source --path FILE --force

Options for 'db stats':
  --config FILE      Path to config file (default: ~/.peek/config.toml)
  --db-path PATH     Database path (default: ~/.peek/db)

Options for 'db clean':
  --config FILE          Path to config file (default: ~/.peek/config.toml)
  --db-path PATH         Database path (default: ~/.peek/db)
  --older-than DURATION  Delete logs older than duration (e.g., 24h, 7d, 2w)
  --level LEVEL          Delete only logs matching level (e.g., DEBUG)
  --force                Skip confirmation prompt
```

**Examples:**

```bash
# View database info
peek db stats
# Output:
# Database Statistics
# ===================
# Path:          /home/user/.peek/db
# Total logs:    14,382
# Database size: 238.45 MB
# Oldest entry:  2026-02-01T10:30:45Z
# Newest entry:  2026-02-18T22:15:30Z

# Delete all logs (with confirmation)
peek db clean

# Delete all logs (skip confirmation)
peek db clean --force

# Delete logs older than 7 days
peek db clean --older-than 7d --force

# Delete only DEBUG level logs
peek db clean --level DEBUG --force
```

## Query Syntax

Live records remain available in the page; expand a log row to see its fields. The row chevron supports Enter or Space. Use Peek's search box to query all stored logs, including fields and records outside the displayed snapshot.

Peek supports ElasticSearch Lucene query syntax:

```
# Keyword search
error timeout

# Field-based queries
level:ERROR
service:api
user_id:123

# Boolean operators
level:ERROR AND service:api
level:ERROR OR level:WARN
NOT level:DEBUG

# Wildcards
message:*timeout*
service:api*

# Quoted phrases
message:"connection refused"

# Complex queries
(level:ERROR OR level:CRITICAL) AND service:api
```

## Log Formats

Peek supports structured log formats with auto-detection. The JSON parser accepts common field names (`timestamp`/`time`, `message`/`msg`, `level`/`severity`).

### JSON
```json
{
  "timestamp": "2026-02-17T10:30:45Z",
  "level": "ERROR",
  "message": "Connection timeout",
  "service": "api",
  "attempt": 3
}
```

### Logfmt (key-value pairs)
```
time=2026-02-17T10:30:45Z level=ERROR msg="Connection timeout" service=api attempt=3
```

## Configuration

Default config location: `~/.peek/config.toml`

```toml
[storage]
retention_size = "1GB"
retention_days = 7
db_path = "~/.peek/db"

[server]
port = 8080
auto_open_browser = true

[parsing]
format = "auto"
auto_timestamp = true

[follow]
paths = []
from_start = false
```

CLI flags override config file values.

## Architecture & API

Peek runs as a single process that reads stdin and local files, stores logs locally, and serves a web UI.
Full architecture and API details are in [docs/README.md](docs/README.md).

## Examples

### Collect and view in real time

```bash
# Collect + view in one command
kubectl logs my-pod -f | peek --port 8081

# Browse logs after collection ends, without configured file following
peek --no-follow

# Collect more logs (same database)
cat another-app.log | peek
```

### Filter and search

```bash
# In the web UI:
level:ERROR                    # Show only errors
service:api                    # Filter by service
level:ERROR AND service:auth   # Combine filters
message:*timeout*              # Wildcard search
```

Expand any log row to see its parsed fields. Click a field value to add it as a
filter (`AND field:"value"`). Hover over a field value and click the **−** button
to exclude it (`AND NOT field:"value"`).

## Development

### Requirements

- Go 1.27.3+
- BadgerDB v4
- Gorilla WebSocket

### Build

```bash
go build -o peek ./cmd/peek
```

### Project Structure

```
peek/
├── cmd/peek/           # Main entry point
├── pkg/
│   ├── parser/         # Log format parsers
│   ├── storage/        # BadgerDB storage layer
│   ├── query/          # Lucene query engine
│   └── server/         # HTTP server, WebSocket, embedded UI (index.html)
├── internal/
│   ├── config/         # Configuration management
│   ├── follow/         # File following, checkpoint recovery and diagnostics
│   └── ingest/         # Shared ingestion and post-commit publication
├── scripts/
│   └── get-peek.sh     # Linux install/uninstall script for GitHub release binaries
└── go.mod
```

## Performance & Roadmap

Performance notes and the roadmap live in [docs/README.md](docs/README.md).

## Contributing

Contributions welcome! Please open an issue first to discuss changes.

## License

Apache-2.0 - see [LICENSE](LICENSE) for details

## Credits

Built with:
- [BadgerDB](https://github.com/dgraph-io/badger) - Embedded key-value database
- [Gorilla WebSocket](https://github.com/gorilla/websocket) - WebSocket library
- [BurntSushi/toml](https://github.com/BurntSushi/toml) - TOML parser

---

**Local-first. Security-first. Minimal. Modular.**
