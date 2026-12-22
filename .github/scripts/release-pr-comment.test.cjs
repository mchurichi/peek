const { test } = require('node:test');
const assert = require('node:assert/strict');
const { commentOnReleaseSuggestion } = require('./release-pr-comment.cjs');
const { releaseLabels, suggestBump } = require('./release-utils.cjs');

function fixture(overrides = {}) {
  const pr = {
    number: 73, state: 'open', title: 'chore: bump testing dependencies',
    body: '', head: { sha: 'head', ref: 'dependabot/test', repo: { id: 42 } },
    base: { ref: 'main', repo: { full_name: 'owner/peek' } },
    ...overrides.pr,
  };
  const run = {
    event: 'pull_request', path: '.github/workflows/release-validate-labels-and-suggest-bump.yml',
    head_branch: pr.head.ref, head_sha: pr.head.sha,
    head_repository: { id: 42, owner: { login: 'owner' } },
    ...overrides.run,
  };
  const calls = [];
  const github = {
    rest: {
      pulls: { list: 'pulls.list', listCommits: 'pulls.listCommits',
        get: async () => ({ data: overrides.current || pr }) },
      repos: { listTags: 'repos.listTags' },
      issues: {
        listComments: 'issues.listComments',
        createComment: async input => calls.push(['create', input]),
        updateComment: async input => calls.push(['update', input]),
      },
    },
    paginate: async (method) => ({
      'pulls.list': overrides.candidates ?? [pr],
      'pulls.listCommits': overrides.commits ?? [],
      'repos.listTags': [{ name: 'v0.6.7' }],
      'issues.listComments': overrides.comments ?? [],
    })[method],
  };
  const context = { repo: { owner: 'owner', repo: 'peek' },
    payload: { repository: { default_branch: 'main' }, workflow_run: run } };
  const core = { info() {} };
  return { calls, pr, input: { github, context, core } };
}

test('only explicit release labels count toward required policy', () => {
  const labels = (...names) => names.map(name => ({ name }));
  assert.deepEqual(releaseLabels(labels('dependencies')), []);
  assert.deepEqual(releaseLabels(labels('dependencies', 'skip-release')), ['skip-release']);
  assert.equal(releaseLabels(labels('release:patch', 'skip-release')).length, 2);
});

test('advisory comment includes skip release and does not create a tag', async () => {
  const x = fixture();
  await commentOnReleaseSuggestion(x.input);
  assert.equal(x.calls.length, 1);
  assert.equal(x.calls[0][0], 'create');
  assert.equal(x.calls[0][1].issue_number, 73);
  assert.match(x.calls[0][1].body, /Suggested label: `skip-release`/);
  assert.match(x.calls[0][1].body, /no tag \(skip-release\)/);
});

test('updates only its own existing comment for a changed suggestion', async () => {
  const x = fixture({ comments: [
    { id: 1, user: { login: 'other[bot]' }, body: '<!-- peek-release-label-suggestion -->' },
    { id: 2, user: { login: 'github-actions[bot]' }, body: '<!-- peek-release-label-suggestion -->\n<!-- signature:old -->' },
  ], commits: [{ commit: { message: 'fix: correct behavior' } }] });
  await commentOnReleaseSuggestion(x.input);
  assert.equal(x.calls.length, 1);
  assert.equal(x.calls[0][0], 'update');
  assert.equal(x.calls[0][1].comment_id, 2);
  assert.match(x.calls[0][1].body, /v0\.6\.8/);
});

test('unchanged signature does not repeat comment', async () => {
  const x = fixture();
  await commentOnReleaseSuggestion(x.input);
  const y = fixture({ comments: [{ id: 1, user: { login: 'github-actions[bot]' }, body: x.calls[0][1].body }] });
  await commentOnReleaseSuggestion(y.input);
  assert.equal(y.calls.length, 0);
});

test('unrelated, ambiguous or stale runs never write', async () => {
  const baseline = fixture();
  for (const overrides of [
    { run: { event: 'push' } },
    { run: { path: '.github/workflows/unrelated.yml' } },
    { run: { head_sha: 'old' } },
    { candidates: [baseline.pr, { ...baseline.pr, number: 74 }] },
    { current: { ...baseline.pr, state: 'closed' } },
    { current: { ...baseline.pr, title: 'fix: revised title' } },
  ]) {
    const x = fixture(overrides);
    await commentOnReleaseSuggestion(x.input);
    assert.deepEqual(x.calls, []);
  }
});


test('Dependabot recommendations match ecosystem policy for individual and grouped upgrades', () => {
  const cases = [
    ['dependabot/go_modules/github.com/klauspost/compress-1.20.2', 'patch'],
    ['dependabot/go_modules/go-patch-abc', 'patch'],
    ['dependabot/npm_and_yarn/npm-all-abc', 'skip'],
    ['dependabot/github_actions/actions-all-abc', 'skip'],
  ];
  for (const [headRef, bump] of cases) {
    const result = suggestBump({
      title: 'chore: bump dependencies', commits: [],
      authorLogin: 'dependabot[bot]', headRef,
    });
    assert.equal(result.bump, bump);
    assert.equal(result.source, 'Dependabot ecosystem policy');
  }
});

test('human and unknown ecosystem PRs retain conventional commit rules', () => {
  const headRef = 'dependabot/go_modules/example';
  assert.equal(suggestBump({ title: 'chore: update docs', authorLogin: 'human', headRef }).bump, 'skip');
  assert.equal(suggestBump({ title: 'feat: new feature', authorLogin: 'human', headRef }).bump, 'minor');
  assert.equal(suggestBump({
    title: 'fix: update package', authorLogin: 'dependabot[bot]',
    headRef: 'dependabot/unknown/example',
  }).bump, 'patch');
});

test('Go Dependabot advisory predicts patch even with chore title', async () => {
  const x = fixture({ pr: {
    user: { login: 'dependabot[bot]' },
    head: { sha: 'head', ref: 'dependabot/go_modules/github.com/klauspost/compress-1.20.2', repo: { id: 42 } },
  } });
  await commentOnReleaseSuggestion(x.input);
  assert.equal(x.calls.length, 1);
  assert.match(x.calls[0][1].body, /Suggested label: `release:patch`/);
  assert.match(x.calls[0][1].body, /v0\.6\.8/);
});
