---
description: 'Go conventions for peek — log collector CLI and storage engine'
applyTo: '**/*.go,**/go.mod,**/go.sum'
---

# Go Instructions for Peek

These instructions follow [Effective Go](https://go.dev/doc/effective_go) and idiomatic Go conventions, tailored to the peek codebase.

## Project Layout

- CLI entry point in `cmd/peek/main.go`
- Public packages in `pkg/` (parser, query, storage, server)
- Internal packages in `internal/` (`config`, `follow` for file reconciliation/framing/recovery, and `ingest` for shared parsing, storage and post-commit publication)
- Test-only component benchmarks and versioned fixture checks live in `internal/benchmark/`. See `docs/README.md#component-benchmarks` for commands and measurement scope.
- Follow the issue-first and same-PR documentation review requirements in `AGENTS.md`; update affected README, developer documentation and agent instructions when behaviour, architecture or conventions change.

## Formatting

- Always use `gofmt` / `goimports` — never manually align code
- Use tabs for indentation (the `gofmt` default)
- No hard line length limit, but wrap long lines and indent continuations with an extra tab
- Opening brace of control structures (`if`, `for`, `switch`, `select`) must be on the same line — never on the next line (semicolon insertion will break it)

## Naming

- Use `MixedCaps` / `mixedCaps` — never underscores in names
- Exported names start uppercase, unexported start lowercase
- Package names are lowercase, single-word, no underscores or mixedCaps
- Avoid package name stuttering: `storage.Storage` is fine, `storage.StorageStore` is not — use `storage.Store`
- Getters: use `Owner()` not `GetOwner()`; setters: `SetOwner()`
- One-method interfaces use `-er` suffix: `Reader`, `Writer`, `Formatter`
- Don't reuse well-known method names (`Read`, `Write`, `Close`, `String`) unless the signature and semantics match

## Error Handling

- Check errors immediately after the call — never defer error checking
- Don't ignore errors with `_` unless documented why
- Wrap errors with context: `fmt.Errorf("context: %w", err)`
- Error messages are lowercase, no trailing punctuation
- Return early on error — keep the happy path left-aligned, eliminate unnecessary `else`
- Error return is always the last return value
- Create custom error types when callers need to inspect specific errors (type switches / `errors.As`)
- Library code should not `panic` — return errors instead. Use `panic` only for truly unrecoverable programmer errors (e.g., impossible states)

## Control Structures

- `if` and `switch` accept init statements — use them to scope variables: `if err := f(); err != nil { return err }`
- When the body ends in `break`, `continue`, `goto`, or `return`, omit the `else`
- Prefer `switch` over `if-else` chains — expressionless `switch` (`switch { case ...: }`) replaces `if-else-if`
- No automatic fallthrough in `switch` — use comma-separated cases: `case ' ', '?', '&':`
- Use `for range` over slices, maps, and channels; use blank identifier `_` to discard unwanted index/value
- Use labeled `break` / `continue` when breaking out of an outer loop from inside a `switch` or inner `for`

## Functions

- Use multiple return values — return `(result, error)` not in-band sentinel values
- Use named return parameters for documentation when it clarifies which value is which, but avoid bare `return` in long functions
- Use `defer` for resource cleanup (file close, mutex unlock) — it runs on all return paths
- Remember: deferred functions execute LIFO, and arguments are evaluated at the `defer` call, not at execution

## Data Structures

- Make the zero value useful — design structs so `new(T)` or `var t T` is ready to use without an `Init()` call
- Use `new(T)` for allocation when zero value suffices; use `make()` for slices, maps, and channels
- Prefer composite literals with named fields: `&Config{Port: 8080}` not `&Config{8080}`
- Use the comma-ok idiom for map lookups: `v, ok := m[key]`
- Use `append` — never manually manage slice growth
- Prefer slices over arrays; pass slices not array pointers

## Interfaces

- Keep interfaces small — one or two methods is ideal
- Accept interfaces, return concrete types
- Interfaces are satisfied implicitly — no `implements` keyword
- Use compile-time interface checks when there are no static conversions: `var _ Filter = (*FieldFilter)(nil)`
- Don't export a type if it only exists to implement an interface — export the interface, return it from constructors

## Storage maintenance

- Keep physical disk samples and admission accounting separate from Badger's
  cached size; do not walk the filesystem per record.
- Serialize maintenance independently of query/write transactions. Use bounded
  scan and delete batches, preserve checkpoint/metadata keys, and surface
  errors/pressure without acknowledging refused commits.

## Concurrency

- Prefer channels for coordination; use mutexes only for simple shared counters or state where channels are overkill
- "Do not communicate by sharing memory; instead, share memory by communicating"
- Use the existing `sync.RWMutex` for shared storage lifecycle and counters; use Badger transactions for atomic data updates.
- Keep lock ownership explicit and consistent with existing storage lifecycle rules. Avoid holding locks over long scans when a safe database reference can be copied first.
- WebSocket broadcast uses a channel-based worker, not direct writes from handlers
- Use buffered channels as semaphores to limit concurrency
- Launch goroutines only when the caller has a way to observe completion (channel, `sync.WaitGroup`, or context)

## Storage (BadgerDB)

- Primary key format: `log:{timestamp_nano}:{id}` — time-range optimizations depend on this; do not change
- `log:` values are JSON-serialized `LogEntry` structs; `follow:v1:<absolute path>` holds a versioned source snapshot. Never include checkpoint metadata in log scans, retention or ordinary cleaning.
- File following must compare and commit the previous snapshot, accepted records and next byte boundary atomically in a synced transaction. Publish after commit; retry from durable progress on ambiguity. Preserve generation identity, explicit rejections and gap diagnostics. Do not infer progress from event timestamps or descriptor offsets. See `docs/README.md#file-recovery`.
- Use `t.TempDir()` for BadgerDB paths in tests — automatic cleanup, no collisions
- Run `db.RunValueLogGC(0.5)` after bulk deletes to reclaim disk space

## Query Engine

- All query filters implement the `Filter` interface: `Match(*LogEntry) bool`
- New query features must add a struct implementing `Filter` in `pkg/query/`
- Field resolution handles the core fields and uses `LogEntry.QueryField`/`QueryFields` for application and source fields. Preserve the `@source.*` metadata namespace and `@fields.` escaping for literal collisions.

## Embedded Assets

- The production UI is embedded via `//go:embed` in `pkg/server/server.go`
- Do not add build steps, generated files, or binary assets that break the single-binary model

## Testing

- Standard `*_test.go` files alongside source
- Table-driven tests where applicable
- No external test dependencies — stdlib `testing` package only
- Run `mise exec -- go test -race -count=1 ./...` and `mise exec -- go vet ./...` locally; exercise recovery with `mise exec -- go test -count=10 ./internal/follow` when relevant.
- Keep the Linux component benchmark workflow independent of correctness and release jobs. Check the sample summary when adding benchmarks and keep the documented workload in `docs/README.md#benchmark-artifacts` current.
- CI runs Linux race tests and native Go build, vet and unit tests on Windows and Intel macOS. Keep filesystem and signal tests portable, use production share-delete semantics on Windows and bounded waits. Use deterministic scheduler time and real temporary files for recovery tests. Do not silently skip failures; explain genuinely OS-specific cases.

## Comments & Documentation

- Doc comments on all exported types, functions, methods, and packages
- Doc comments start with the name of the thing: `// Store saves a log entry`
- Package comments: `// Package storage provides BadgerDB-backed log storage.`
- Use line comments (`//`) for most comments; block comments (`/* */`) mainly for package docs
- Document *why*, not *what*, unless the logic is non-obvious
- Use `String() string` method to control `%v` / `Println` output for custom types

## Dependencies

- Keep dependencies minimal — prefer the standard library
- Use Go modules (`go.mod` / `go.sum`)
- Avoid import `.` (dot imports)
- Side-effect imports use blank identifier: `import _ "net/http/pprof"`
