# Peek

Minimalist CLI log collector and web UI. Single Go binary — reads structured logs from stdin or local files, stores in compressed durable segments, serves a real-time web dashboard.

## Build & Run

```bash
# Build
mise exec -- go build -o peek ./cmd/peek

# Print binary version (supports ldflags injection)
mise exec -- go run ./cmd/peek version

# Collect mode (pipe stdin + web UI)
cat app.log | mise exec -- go run ./cmd/peek --port 8080

# Follow files (history visible, resume saved checkpoints)
mise exec -- go run ./cmd/peek --follow 'logs/*.log'

# Standalone mode (browse stored logs without starting configured file inputs)
mise exec -- go run ./cmd/peek --no-follow

# E2E tests (requires Playwright)
mise exec -- npm run test:e2e
mise exec -- ./e2e/run.sh --headless --parallel 3

# Single E2E spec
mise exec -- npx playwright test e2e/follow.spec.mjs
mise exec -- npx playwright test e2e/field-exclude-button.spec.mjs
mise exec -- npx playwright test e2e/table.spec.mjs
mise exec -- npx playwright test e2e/resize.spec.mjs
mise exec -- npx playwright test e2e/search.spec.mjs
mise exec -- npx playwright test e2e/search-caret.spec.mjs
mise exec -- npx playwright test e2e/sliding-window.spec.mjs
mise exec -- npx playwright test e2e/field-filter-append.spec.mjs
mise exec -- npx playwright test e2e/query-history.spec.mjs
mise exec -- npx playwright test e2e/datetime.spec.mjs
mise exec -- npx playwright test e2e/levelless.spec.mjs
mise exec -- npx playwright test e2e/copy.spec.mjs
mise exec -- npx playwright test e2e/ui-prefs.spec.mjs
mise exec -- npx playwright test e2e/lucene-query.spec.mjs

# Component benchmark smoke (see docs/README.md for fixture checks)
mise exec -- go test -run '^$' -bench . -benchmem -benchtime=10x ./internal/benchmark

# Manual test log generation
mise exec -- node e2e/loggen.mjs --count 200
mise exec -- bash -lc 'node e2e/loggen.mjs --follow --rate 20 | go run ./cmd/peek --all --no-browser'

# Linux install script (release binaries)
curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- install
curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- uninstall
curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- uninstall --purge --force
```

Use `mise exec -- gofmt` on changed Go files and `mise exec -- go vet ./...` for basic checks; no separate linter is configured.

## Project Structure

```
cmd/peek/main.go          CLI entry point, flag parsing, collect/standalone routing
internal/benchmark/        Test-only deterministic fixtures, oracle and Go component benchmarks
internal/follow/           File reconciliation, framing, recovery and diagnostics
internal/ingest/           Shared parser, storage and post-commit publication
pkg/storage/segment_format.go  Checksummed transaction frame format
internal/config/config.go  TOML config, defaults, size parsing
pkg/parser/detector.go     Auto-detection of log formats (JSON, logfmt)
pkg/parser/parser.go       JSON and logfmt parsers
pkg/storage/types.go       LogEntry and FieldInfo
pkg/storage/common.go      Shared storage types, filters and status
pkg/storage/segments.go    Durable append, replay, checkpoints and lifecycle
pkg/storage/segments_query.go  Query, Scan, GetFields, retention and compaction
pkg/query/lucene.go        Lucene query parser (AND/OR/NOT, field:value, wildcards, ranges)
pkg/server/server.go       HTTP server, /query, /fields, WebSocket /logs, broadcast
pkg/server/index.html      Web UI (embedded via //go:embed)
playwright.config.mjs      Playwright Test runner config (Chromium, retries, artifacts)
e2e/run.sh                 Compatibility wrapper for Playwright Test invocations
e2e/helpers.mjs            Shared E2E helpers (server lifecycle, deterministic ports, DOM utils)
e2e/follow.spec.mjs        Live file inputs, filters, restart and rotation gaps
e2e/table.spec.mjs         Table rendering, expand/collapse, pinned columns
e2e/resize.spec.mjs        Column resize behavior
e2e/search.spec.mjs        Search syntax highlighting and field autocompletion
e2e/search-caret.spec.mjs  Search caret/overlay alignment
e2e/sliding-window.spec.mjs Sliding time presets via client-side window pruning
e2e/field-filter-append.spec.mjs Field-value click appends safe Lucene token to query
e2e/field-exclude-button.spec.mjs Field-value exclusion appends a safe NOT filter
e2e/query-history.spec.mjs Query history and starred queries (localStorage, shortcuts, dropdowns)
e2e/datetime.spec.mjs      Datetime range picker UI and API integration
e2e/levelless.spec.mjs     Levelless log entries rendering and filtering
e2e/copy.spec.mjs          Row copy button and field-value click-to-filter
e2e/ui-prefs.spec.mjs      Persistent UI preferences (columns, widths, time preset, reset)
e2e/lucene-query.spec.mjs  Lucene query features: existence (field:*), regex, FTS, +/-, wildcard
e2e/screenshot.mjs         Screenshot generator with realistic data
e2e/loggen.mjs             Manual test-data log generator (json/logfmt/mixed)
.github/workflows/ci-component-benchmarks.yml   Independent Linux PR and main measurements (see docs/README.md#benchmark-artifacts)
.github/scripts/component_benchmark_summary.py Validate and report benchmark metrics
.github/workflows/ci-build-test.yml   CI pipeline (Linux race/E2E and Windows/Intel macOS native build, vet, tests)
.github/actions/compute-release-context/action.yml Composite action that computes release-label policy and SemVer context
.github/workflows/release-validate-labels-and-suggest-bump.yml Read-only PR release-label check and suggestion summary
.github/workflows/release-comment-suggestion.yml Trusted post-check suggestion comment
.github/scripts/release-pr-comment.cjs Resolve the current PR and upsert its advisory release suggestion
.github/scripts/release-pr-comment.test.cjs Unit tests for release-label and comment handling
.github/scripts/release-reliability.cjs Resolve/create release tags and validate publication retries
.github/scripts/release-reliability.test.cjs Mocked release allocation/publication recovery tests
.github/workflows/release-create-tag-from-merged-pr-label.yml Queue full main CI, idempotent SemVer tag and publication from merged PR label
.github/workflows/release-publish-artifacts-from-tag.yml Publish GitHub Release artifacts for exact tags (called, tag push, or manual recovery)
.github/scripts/release-utils.cjs Shared release-label and SemVer helper functions for workflows
scripts/get-peek.sh        Linux install/uninstall script for GitHub release binaries
.goreleaser.yml            GoReleaser build/archive/checksum config
```

## Dependencies

- Go 1.27.3 (pinned in `go.mod` and `mise.toml`; CI and release builds use `go.mod`)
- klauspost/compress (Zstandard), Gorilla WebSocket, BurntSushi/toml, golang.org/x/sys for OS-specific file handles, locking and free-space checks
- Frontend: VanJS (~1KB, bundled in binary), no build step
- E2E: `@playwright/test` runner + `playwright` (Node.js)
- Release: GoReleaser via GitHub Actions

## Architecture

```
stdin or file follower → internal/ingest → segments (~/.peek/segments)
                                         ↕
                              HTTP Server (localhost:8080)
                              ├─ GET  /sources (file diagnostics)
                              ├─ GET  /health
                              ├─ GET  /stats
                              ├─ GET  /fields (distinct field names + top values)
                              ├─ POST /query
                              ├─ WS   /logs (real-time)
                              └─ Web UI (embedded)
```

Storage index references committed transaction frames; source checkpoints are separate metadata. Never automatically migrate or overwrite unrecognised stores.

## Code Conventions

### Repository
- **Issue first**: Before beginning new Peek implementation, fixes, CI, or documentation work, find or create a GitHub issue with clear acceptance criteria. Link the PR to that issue using GitHub's closing keywords; verify the criteria before merging.
- **Native CI**: Linux runs the full race and browser suites. Windows and Intel macOS run build, vet and all Go unit tests in parallel, on PRs and main. Linux and Windows job timeouts are 12 minutes; Intel macOS is 20 minutes to accommodate cold hosted-runner setup, with native Go unit tests still bounded at three minutes. Do not suppress real test failures; inspect timed-out jobs and selectively retry transient runner failures. ARM64 is still cross-built for releases.
- **Merge protection**: the active main ruleset requires a pull request, an up-to-date base, successful Linux and both native Go checks, and release-label validation from GitHub Actions. Do not merge while any required check is missing or failing. The ruleset prohibits branch deletion and non-fast-forward updates. See `docs/README.md#merge-protection` for the exact check contexts and settings.
- Use Conventional Commits for all commit messages and PR titles across the entire repository (Go, UI, docs, CI, tooling): `feat:`, `fix:`, `docs:`, `chore:`, `refactor:`, `test:`, `perf:`, `ci:`, `build:`, `style:`, `revert:`; use `!` for breaking changes, e.g. `feat!:`

### Go
- Standard layout: `cmd/`, `pkg/`, `internal/`
- Wrap errors: `fmt.Errorf("context: %w", err)`
- Keep storage lock ownership and durable frame transaction boundaries explicit. Bound concurrent decoders; long scans use a generation-consistent read snapshot and may delay writes. Never let a queued reader hold a generation lock.
- All query filters implement `Filter` interface: `Match(*LogEntry) bool`
- Keep source progress and gap metadata out of log scans, retention and ordinary cleaning.
- **Storage safety:** Never acknowledge records or file progress before the same synced frame commits. Fail closed on ambiguous write/sync failures, corrupt committed frames, unknown required format versions/types, and incompatible stores. Preserve optional extension bytes on rewrite. Never fall back to an older generation when the newest committed one is corrupt.
- Verify rewritten records and checkpoints before publishing a replacement READY; sync and clear STAGING before accepting writes, then rename old generations to retired names before deleting files. An interrupted retirement must not affect the authoritative generation. A nonempty generation with neither READY nor STAGING is ambiguous; preserve it for recovery. Do not treat a soft retention target or free-space preflight as a physical quota.

### Web UI
- VanJS reactive state via `van.state()` and `van.derive()`
- Immutable state updates only — replace arrays/objects, never mutate
- Grid-based table using CSS Grid with `display: contents` rows, not `<table>`
- Reconcile live log rows by stable entry identity; retain the main row DOM for document search, keyboard focus and selection. Construct hidden detail fields on expansion and release them on collapse. Preserve scroll synchronously when changing rows/columns. Test long sessions, field interactions and capped query snapshots with `e2e/windowed.spec.mjs`. No new JS dependencies.
- Column pinning: click field keys in expanded detail rows
- Column resize: drag handles manipulate `gridTemplateColumns`
- Search bar: transparent `<input>` over a syntax-highlight `<div>` (`.search-highlight`) for Lucene token coloring
- Autocomplete dropdown (`.search-autocomplete`) populated from `/fields` API; dismiss with Escape, navigate with arrow keys, accept with Tab/Enter
- Dropdown portal pattern: `openDropdown(triggerEl, buildFn, opts)` appends to `document.body`, positions via `getBoundingClientRect()`, dismisses on outside click/Escape
- Time presets are dropdown-based buttons (`[data-testid="time-preset"]` with `data-value` attribute), not `<select>` elements
- Theme system: CSS custom properties on `:root` (dark) with `.light` overrides; toggle via `applyTheme()`/`toggleTheme()`
- Density modes: `.density-compact` / `.density-comfortable` CSS classes with per-density token overrides
- Inline SVG icon registry: `ICONS` object with Lucide icon paths, rendered via `icon(name, cls)` helper
- Relative time presets (`15m`, `1h`, `6h`, `24h`, `7d`) slide client-side by pruning stale rows on a 1s timer (2m grace), without periodic `/query` polling

### E2E Tests
- Playwright Test runner (`@playwright/test`) with Chromium project
- Pattern: per-spec `beforeAll/afterAll` starts/stops isolated peek server and runs assertions with `expect`
- Wrapper script: `e2e/run.sh` delegates to `npx playwright test`
- Default base test port: `9997` (override with `PEEK_E2E_BASE_PORT`)
- Deterministic port formula: `base + workerIndex*100 + fileOffset`
- Shared helpers include `selectTimePreset()`, `getTimePresetValue()`, `executeSearch()`, `clickResetPreferences()` for dropdown-based UI interactions
- Screenshots: `/tmp/peek-test-*.png`

## Critical Rules

- **Single UI file**: `pkg/server/index.html` is the only HTML source — embedded via `//go:embed`
- **Scroll preservation**: expanding rows and adding columns must not reset scroll position — this is a critical UX invariant
- **Zero JS dependencies**: no build tools, no npm packages in the UI. VanJS is bundled in the binary (`pkg/server/van.min.js`, served at `/van.min.js`).
- **Single binary**: do not break the `//go:embed` distribution model
- **No `<table>` elements**: the log table is CSS Grid
- **No VanJS state mutation**: always replace (`logs.val = [...logs.val, entry]`)
- **Filter interface**: new query features must implement `Match(*LogEntry) bool`
- **Segment format**: preserve validated frame boundaries, checksums and versioned markers; incompatible data must fail closed, never be overwritten.
- **File recovery**: commit file records and byte progress in one synced frame transaction. Publish only after commit. Preserve checkpoints during log retention and cleaning. See `docs/README.md` for the generation and gap contract.
- **New UI features need E2E tests** following the existing Playwright pattern
- **Run Go and test commands via mise**: use `mise exec -- ...` for `go`, `node`, and `npm` commands documented here
- **Documentation:** Keep README.md user-facing and docs/README.md focused on current architecture, behaviour, setup, development and testing. Do not include historical issue/PR numbers, experiment narratives or temporary benchmarking results. Document durable benchmark commands and reproducible procedures where relevant. Keep experiment evidence and implementation history in GitHub issues and PRs. Update the appropriate documentation when behaviour changes.
- **Technical utilities docs**: document tools like `e2e/loggen.mjs` in `/docs/README.md`, not `/README.md`
- **Installer script compatibility**: keep `scripts/get-peek.sh` POSIX `sh` and aligned with GoReleaser asset names/checksum output
- **Keep documentation and agent instructions up to date**: for every PR, review `README.md`, `docs/README.md`, `AGENTS.md`, applicable `.github/instructions/` and agent guidance, `.specify/memory/constitution.md`, `.specify/templates/`, Spec Kit command guidance, configuration/CLI examples and any other affected docs. Changes to user-visible behaviour, usage, APIs, configuration, build/test commands, architecture, dependencies, CI/release policy, conventions, or critical rules MUST update affected files in the same PR. Compare to actual source and pinned toolchain; avoid duplicate contracts, invented history or mechanical edits to unaffected files. Complete the documentation review in `.github/pull_request_template.md` by naming updated files or explaining why no update is needed. Review this before marking ready or merging. Keep AGENTS curated; do not generate branch-history summaries in it.
- **Release reliability**: serialize the entire tested main tag/publish chain with the bounded non-replacing queue. Require complete publication of the preceding version before allocating a new tag. Reuse an existing unique SemVer tag on the exact merge SHA unless its PR has since been relabelled `skip-release` (fail with same-tag recovery guidance); never force-move tags or automatically overwrite a published release. Recover failed publications using their original tag and SHA; see `docs/README.md#release-automation`. Run `mise exec -- node --test .github/scripts/*.test.cjs` for release changes.
- **Release labels are mandatory for PRs**: exactly one of `release:patch`, `release:minor`, `release:major`, or `skip-release` is required before merge

- **Release label suggestions**: authenticated Dependabot PRs use the ecosystem defaults in `.github/dependabot.yml` (Go runtime → patch; npm test tooling and Actions → skip). Keep the helper policy aligned with that configuration; suggestions are advisory and the selected label determines the release.
