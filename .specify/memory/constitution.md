<!--
Sync Impact Report
Version change: 1.0.0 -> 2.0.0 (MAJOR: removes the obsolete storage-key mandate)
Modified principles:
- II. Storage and Query Compatibility: protect record identity, checkpoint
  atomicity and versioned segment integrity rather than a backend-specific key.
- V. Documentation and Release Discipline: require explicit documentation
  review for every change, with affected files updated or an explained N/A.
Added/removed sections: None
Synced:
- ✅ `.specify/templates/plan-template.md`
- ✅ `.specify/templates/spec-template.md`
- ✅ `.specify/templates/tasks-template.md`
- ✅ `.opencode/command/speckit.plan.md`
- ✅ `.opencode/command/speckit.implement.md`
- ✅ `AGENTS.md`, `docs/README.md`, `.github/pull_request_template.md`
- ✅ `.github/instructions/go.instructions.md`
Reviewed unchanged: remaining generic templates and scoped instructions.
Validation: current source and toolchain comparison, documentation links and
PR review checklist.
Follow-up TODOs:
- None
-->

# Peek Constitution

## Core Principles

### I. Single-Binary Local-First Delivery
Peek MUST ship as a single Go binary that keeps the web UI embedded in
`pkg/server/index.html` via `//go:embed`. Changes MUST preserve local-first
operation, avoid introducing a frontend build step, and keep runtime UI
dependencies bundled with the binary. Rationale: the product promise in
`README.md` and `AGENTS.md` is a self-contained log collector that starts from
stdin and serves its own dashboard without external services.

### II. Storage and Query Compatibility
Changes to parsing, querying, or storage MUST preserve the documented contracts,
including stable timestamp/ID identity, query semantics, and atomic persistence
of accepted file records and their source checkpoints. New query behavior MUST
continue to flow through `Filter.Match(*LogEntry) bool`. Storage MUST validate
versioned segment frames and checksums, publish complete generations before
retirement, keep checkpoints separate from logs, and fail closed on
unrecognised or corrupt data. Format changes require an explicit compatibility
decision, verification steps and data-preservation plan: migration or a
separate fresh store without modifying incompatible data.
Rationale: reliable recovery, time-range access and cross-package
interoperability depend on these invariants. The current format and recovery
contract live in `docs/README.md`.

### III. Embedded UI Invariants
User-facing UI work MUST stay inside the embedded UI architecture and preserve
its interaction guarantees. `pkg/server/index.html` remains the only HTML
source, the log grid MUST continue to use CSS Grid rather than `<table>`, VanJS
state updates MUST be immutable, and changes to expansion or column behavior
MUST preserve scroll position. Rationale: these constraints protect the
zero-build UI model and critical browsing behavior.

### IV. Repo-Native Verification
Every contributor and CI change MUST be verified with the repo's native
commands. Go, Node, and test commands MUST run through `mise exec -- ...`; UI
changes MUST add or update Playwright E2E coverage; and non-UI changes MUST run
the closest relevant automated validation such as `go test`, `go vet`, or
focused command-level verification. Rationale: the repo has no separate lint or
format pipeline, so correctness depends on explicit, repeatable validation,
while end-user docs may still present direct install and usage commands.

### V. Documentation and Release Discipline
Every PR MUST review documentation against the actual change, including
`README.md`, `docs/README.md`, `AGENTS.md`, scoped agent instructions, the
Spec Kit constitution and templates, configuration/CLI examples and any other
affected guidance. Update affected files in the same PR, or explicitly record
why no update is needed. User-facing usage belongs in `README.md` and current
architecture, development and testing in `docs/README.md`. Do not add
historical issue/PR references, experiment narratives or temporary measurement
results to durable guidance; keep evidence in issues and PRs. Commits and PR
titles MUST follow Conventional Commits and every PR MUST carry exactly one
release label from `release:patch`, `release:minor`, `release:major`, or
`skip-release`. Rationale: documentation and label-driven automation are
operational interfaces, not optional polish.

## Implementation Guardrails

- Features and plans MUST respect the existing repo shape: `cmd/`, `internal/`,
  `pkg/`, `e2e/`, `scripts/`, and embedded assets under `pkg/server/`.
- New UI behavior MUST not add npm packages, build tooling, or alternative HTML
  entry points.
- Installer changes MUST remain POSIX `sh` compatible and stay aligned with
  `.goreleaser.yml` archive and checksum naming.
- Any change that alters build commands, project structure, dependencies,
  architecture, conventions, or critical rules MUST update `AGENTS.md` in the
  same change.
- If a proposal needs to break any of these rules, the plan MUST record the
  justification, compatibility and data-preservation steps where applicable,
  and validation needed before implementation begins.

## Delivery Workflow & Quality Gates

- Specifications MUST identify whether a change touches single-binary delivery,
  storage and query invariants, embedded UI behavior, docs boundaries, or
  release automation.
- Implementation plans MUST include a Constitution Check that names the
  affected invariants, the validation commands to run, and any required doc or
  release updates.
- Task lists MUST include constitution-driven work when applicable: Playwright
  coverage for UI changes, `mise`-based verification, docs updates,
  release-label considerations, and synchronization of affected agent
  instructions, Spec Kit templates and other documentation.
- Pull requests and reviews MUST verify constitution compliance explicitly, not
  implicitly. Review the documentation checklist before approval and record
  files updated or the reason no documentation change is required.
- Work that changes governance or these repo-level rules MUST update this
  constitution, the affected templates, and any referenced guidance docs in the
  same change.

## Governance

This constitution is the authoritative source for project-wide engineering
rules in the Peek repository. When guidance conflicts, this document takes
precedence over ad hoc practice, while `AGENTS.md`, `README.md`, and
`docs/README.md` remain the operational references that MUST stay aligned with
it.

Amendments MUST describe the principle or section being changed, the reason for
the change, the downstream templates or docs that need syncing, and the
validation used to confirm the new rule is actionable. A new constitution
without prior ratification history counts as initial adoption rather than an
amendment.

Versioning follows semantic versioning for governance: MAJOR for removing or
redefining a principle in a backward-incompatible way, MINOR for adding a
principle or materially expanding required behavior, and PATCH for
clarifications or wording-only refinements. The original ratification date
remains fixed across amendments.

Compliance review is mandatory for every spec, plan, task list and PR.
Identify applicable principles, including for documentation-only changes.
Reviews MUST name the affected constitutional principles and the verification artifacts that prove
compliance, and MUST confirm that required template updates, docs updates,
AGENTS synchronization, and validation commands are present before approval.

**Version**: 2.0.0 | **Ratified**: 2026-03-11 | **Last Amended**: 2026-12-30
