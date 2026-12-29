---
description: 'JavaScript conventions for peek — VanJS web UI and Playwright E2E tests'
applyTo: '**/*.js,**/*.mjs,**/*.cjs,**/index.html'
---

# JavaScript Instructions for Peek

## Web UI (index.html)

### Framework

- VanJS is bundled in the binary (`pkg/server/van.min.js`, served from `/van.min.js`). No CDN, external runtime JS packages, build tools or bundlers in the UI.
- All UI code lives inline in `<script>` tags inside the HTML file
- The single UI source of truth is `pkg/server/index.html`, embedded via `//go:embed`

### VanJS State Rules

- Create state with `van.state(initialValue)`
- Derive computed values with `van.derive(() => expr)`
- **Never mutate state** — always replace:
  ```javascript
  // CORRECT
  logs.val = [...logs.val, newEntry]

  // WRONG — mutation
  logs.val.push(newEntry)
  ```
- Use `van.add(parent, ...children)` to attach elements

### Table / Layout

- The log table uses **CSS Grid** with `display: contents` rows — no `<table>` elements
- Column widths are controlled via `gridTemplateColumns` on the grid container
- Column pinning: users click field keys in expanded detail rows
- Column resize: drag handles on column headers manipulate `gridTemplateColumns`
- Retain existing row nodes on appends and update only affected pinned columns; materialize detail fields on expansion and discard them on collapse. Keep every logical main row attached for document search and keyboard navigation. Keep focus/selection on surviving rows.

### Scroll Preservation

- Expanding/collapsing rows and adding/removing columns must **not** reset scroll position
- This is a critical UX invariant — test any layout change against it

### Styling

- All CSS is inline in `<style>` tags inside the HTML
- Level colors use classes: `.level-ERROR`, `.level-WARN`, `.level-INFO`, `.level-DEBUG`, `.level-TRACE`
- Dark theme by default (`background: #1a1a2e`)

## E2E Tests (e2e/)

### Framework and pattern

- Playwright Test (`@playwright/test`) with Chromium; configuration lives in `playwright.config.mjs`.
- Use `test` and `expect` from `@playwright/test`, browser fixtures and shared helpers from `e2e/helpers.mjs`.
- Follow existing specs: per-spec lifecycle hooks with isolated server and database, or per-test cleanup for specialised lifecycle scenarios (see `e2e/follow.spec.mjs`).
- Use `portForTestFile(testInfo)`: base `9997` (override `PEEK_E2E_BASE_PORT`) + worker index * 100 + file offset. Never hard-code a shared port.
- Prefer locator assertions and bounded polling rather than fixed sleeps. Clean up only your own processes and test data even on failure.
- Screenshots: `/tmp/peek-test-*.png`; CI retains Playwright failure artifacts.

### Commands

```bash
mise exec -- npm run test:e2e
mise exec -- ./e2e/run.sh --headless --parallel 3
mise exec -- npx playwright test e2e/table.spec.mjs
```

The wrapper delegates to Playwright Test. Do not run specs as standalone Node scripts. Linux CI runs the browser suite; Windows and Intel macOS run the native Go suite.

### New UI features need E2E tests

- Every user-visible UI feature must have at least one E2E assertion.
- Preserve scroll position, safe field filtering (including escaped source metadata) and existing UI preferences.
- Follow the issue-first and documentation review rules in `AGENTS.md`. Update affected user documentation and applicable agent instructions in the same PR.

## Release automation scripts (.github/scripts/)

- Keep ecosystem suggestion defaults aligned with `.github/dependabot.yml` and retain the trusted-workflow boundary described in `docs/README.md`.
- Release allocation and publication recovery use exact commit SHAs, require the preceding version to be fully published before allocating a new tag, never mutate an existing tag, and fail closed on ambiguous or partially published releases, including a same-SHA tag whose PR is later relabelled `skip-release`. Keep GitHub API write effects in mocked tests and maintain the release recovery guidance in `docs/README.md`.
- Test changes with `mise exec -- node --test .github/scripts/*.test.cjs`.
