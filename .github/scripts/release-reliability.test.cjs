const assert = require('node:assert/strict');
const { test } = require('node:test');
const { tagMergedRelease, inspectPublication, expectedAssets } = require('./release-reliability.cjs');

const SHA1 = '1'.repeat(40);
const SHA2 = '2'.repeat(40);
const SHA3 = '3'.repeat(40);
const repo = { owner: 'mchurichi', repo: 'peek' };
const err = status => Object.assign(new Error('API error ' + status), { status });
const pr = (label = 'release:patch', sha = SHA2) => ({
  number: 90, merged_at: '2026-12-23T10:00:00Z', base: { ref: 'main' },
  merge_commit_sha: sha, labels: [{ name: label }]
});
const tag = (name, sha) => ({ name, commit: { sha } });
const assets = name => expectedAssets(name).map(name => ({ name, state: 'uploaded', size: 100 }));

function fixture({ tags = [tag('v0.7.0', SHA1)], prs = [pr()], compare = 'ahead',
  createConflict, releases, releaseAssets, annotated = false } = {}) {
  // By default, initial tags represent previously complete historical releases.
  releases ??= tags.map((t, index) => ({ id: 12 + index, tag_name: t.name, draft: false }));
  const refs = new Map(tags.map(t => [t.name, t.commit.sha]));
  const calls = [];
  const git = {
    async getRef({ ref }) {
      const name = ref.slice('tags/'.length);
      if (!refs.has(name)) throw err(404);
      return { data: { object: { type: annotated && name === 'v0.7.0' ? 'tag' : 'commit',
        sha: annotated && name === 'v0.7.0' ? SHA3 : refs.get(name) } } };
    },
    async getTag({ tag_sha }) {
      assert.equal(tag_sha, SHA3);
      return { data: { object: { type: 'commit', sha: SHA1 } } };
    },
    async createRef({ ref, sha }) {
      const name = ref.slice('refs/tags/'.length);
      calls.push(['create', name, sha]);
      if (createConflict) {
        if (createConflict === 'same') refs.set(name, sha);
        if (createConflict === 'other') refs.set(name, SHA3);
        throw err(422);
      }
      refs.set(name, sha);
    }
  };
  const repos = {
    async listPullRequestsAssociatedWithCommit(args) {
      assert.equal(args.commit_sha, SHA2);
      return { data: prs };
    },
    async listTags() {
      calls.push(['listTags']);
      return { data: [...refs].map(([name, sha]) => tag(name, sha)) };
    },
    async compareCommitsWithBasehead({ basehead }) {
      calls.push(['compare', basehead]);
      return { data: { status: compare } };
    },
    async listReleases() { return { data: releases }; },
    async listReleaseAssets({ release_id }) {
      const release = releases.find(r => r.id === release_id);
      assert.ok(release);
      return { data: releaseAssets ?? assets(release.tag_name) };
    }
  };
  const github = { rest: { git, repos }, paginate: async (fn, args) => (await fn(args)).data };
  const context = { repo, sha: SHA2 };
  const core = { info() {}, warning() {} };
  return {
    calls, refs,
    allocate: () => tagMergedRelease({ github, context, core }),
    inspect: (name = 'v0.7.1', sha = SHA2) => inspectPublication({ github, repo, tag: name, expectedSha: sha })
  };
}

test('normal path allocates one new tag from exact merged PR and same-SHA retry reuses it', async () => {
  const x = fixture();
  assert.equal(await x.allocate(), 'v0.7.1');
  assert.equal(await x.allocate(), 'v0.7.1');
  assert.deepEqual(x.calls.filter(([type]) => type === 'create'), [['create', 'v0.7.1', SHA2]]);
});

test('minor/major labels and initial tag preserve release label policy', async () => {
  for (const [label, expected] of [['release:minor', 'v0.8.0'], ['release:major', 'v1.0.0']]) {
    const x = fixture({ prs: [pr(label)] });
    assert.equal(await x.allocate(), expected);
  }
  assert.equal(await fixture({ tags: [] }).allocate(), 'v0.0.1');
});

test('ordinary skip-release without a same-SHA tag does not create or publish', async () => {
  const x = fixture({ prs: [pr('skip-release')] });
  assert.equal(await x.allocate(), null);
  assert.deepEqual(x.calls, [['listTags']]);
});

test('changed skip-release after tag allocation stops with exact same-tag recovery guidance', async () => {
  const x = fixture({ prs: [pr('skip-release')], tags: [tag('v0.7.1', SHA2)], releases: [] });
  await assert.rejects(x.allocate(), err => {
    assert.match(err.message, /v0\.7\.1 already exists/);
    assert.ok(err.message.includes(SHA2));
    assert.match(err.message, /skip-release is now selected/);
    assert.match(err.message, /recover only this same tag if authorised/);
    return true;
  });
  assert.deepEqual(x.calls, [['listTags']]);
  assert.equal(x.refs.get('v0.7.1'), SHA2);
});

test('no associated exact merged PR never creates a tag; ambiguous exact matches fail', async () => {
  const missing = fixture({ prs: [pr('release:minor', SHA1)] });
  assert.equal(await missing.allocate(), null);
  assert.deepEqual(missing.calls, []);
  await assert.rejects(fixture({ prs: [pr(), pr()] }).allocate(), /Ambiguous/);
});

test('multiple labels or multiple version tags at merge SHA fail closed', async () => {
  const bad = { ...pr(), labels: [{ name: 'skip-release' }, { name: 'release:patch' }] };
  await assert.rejects(fixture({ prs: [bad] }).allocate(), /exactly one/);
  await assert.rejects(fixture({ tags: [tag('v0.7.0', SHA2), tag('v0.7.1', SHA2)] }).allocate(), /Multiple release tags/);
});

test('422 collision accepted only if the candidate tag resolves to the same merge', async () => {
  assert.equal(await fixture({ createConflict: 'same' }).allocate(), 'v0.7.1');
  for (const type of ['other', 'missing']) {
    const x = fixture({ createConflict: type });
    await assert.rejects(x.allocate(), /collision or rejected/);
    assert.equal(x.calls.filter(([name]) => name === 'create').length, 1);
    assert.notEqual(x.refs.get('v0.7.1'), SHA2);
  }
});

test('out-of-order older untagged commit or diverged history cannot mint a newer version', async () => {
  for (const comparison of ['behind', 'diverged']) {
    const x = fixture({ tags: [tag('v0.7.1', SHA3)], compare: comparison });
    await assert.rejects(x.allocate(), /older than or diverges/);
    assert.equal(x.calls.some(([type]) => type === 'create'), false);
  }
});

test('old already-tagged commit can be retried even with a newer version', async () => {
  const x = fixture({ tags: [tag('v0.7.1', SHA2), tag('v0.7.2', SHA3)] });
  assert.equal(await x.allocate(), 'v0.7.1');
  assert.equal(x.calls.some(([type]) => type === 'create'), false);
});

test('supports an annotated previous version tag', async () => {
  assert.equal(await fixture({ annotated: true }).allocate(), 'v0.7.1');
});

test('missing publication on latest exact tag may be retried; incorrect SHA or malformed tag is rejected', async () => {
  const x = fixture({ tags: [tag('v0.7.1', SHA2)], releases: [] });
  assert.deepEqual(await x.inspect(), { sha: SHA2, publish: true });
  // Immediately after merge, the tag may be the tip of main.
  assert.deepEqual(await fixture({ tags: [tag('v0.7.1', SHA2)], compare:'identical', releases: [] }).inspect(), { sha: SHA2, publish: true });
  await assert.rejects(x.inspect('v0.7.1', SHA3), /different commit/);
  await assert.rejects(x.inspect('main', SHA2), /stable vMAJOR/);
  await assert.rejects(x.inspect('v0.7.2', SHA2), /missing/);
});

test('complete published release is a no-op even after newer tag', async () => {
  const x = fixture({
    tags: [tag('v0.7.1', SHA2), tag('v0.7.2', SHA3)],
    releases: [{ id: 12, tag_name: 'v0.7.1', draft: false }],
    releaseAssets: assets('v0.7.1')
  });
  assert.deepEqual(await x.inspect(), { sha: SHA2, publish: false });
});

test('partial draft or published release stops without modifying release or tag', async () => {
  const tags = [tag('v0.7.1', SHA2)];
  await assert.rejects(fixture({ tags, releases: [{ id: 12, tag_name: 'v0.7.1', draft: true }] }).inspect(), /unfinished draft/);
  for (const releaseAssets of [assets('v0.7.1').slice(1), assets('v0.7.1').map(a => ({...a, state:'starter'}))]) {
    const x = fixture({ tags, releases: [{ id: 12, tag_name: 'v0.7.1' }], releaseAssets });
    await assert.rejects(x.inspect(), /incomplete/);
    assert.equal(x.calls.some(([type]) => type === 'create'), false);
  }
});

test('missing older publication and off-main tag require manual review', async () => {
  await assert.rejects(fixture({ tags: [tag('v0.7.1', SHA2), tag('v0.7.2', SHA3)], releases: [] }).inspect(), /later version tag/);
  await assert.rejects(fixture({ tags: [tag('v0.7.1', SHA2)], compare: 'diverged', releases: [] }).inspect(), /not an ancestor/);
});

test('unpublished prior tag blocks successor allocation until same-tag recovery completes', async () => {
  const releases = [];
  const x = fixture({ releases });
  await assert.rejects(x.allocate(), /Complete publication of v0\.7\.0/);
  assert.equal(x.calls.some(([type]) => type === 'create'), false);
  assert.deepEqual(await x.inspect('v0.7.0', SHA1), { sha: SHA1, publish: true });
  releases.push({ id: 12, tag_name: 'v0.7.0', draft: false });
  assert.deepEqual(await x.inspect('v0.7.0', SHA1), { sha: SHA1, publish: false });
  assert.equal(await x.allocate(), 'v0.7.1');
});

test('draft or incomplete prior published release blocks allocation, but existing same-SHA retry remains safe', async () => {
  for (const [release, releaseAssets] of [
    [{ id: 12, tag_name: 'v0.7.0', draft: true }, assets('v0.7.0')],
    [{ id: 12, tag_name: 'v0.7.0', draft: false }, assets('v0.7.0').slice(1)]
  ]) {
    const x = fixture({ releases: [release], releaseAssets });
    await assert.rejects(x.allocate(), /Complete publication of v0\.7\.0/);
    assert.equal(x.calls.some(([type]) => type === 'create'), false);
  }
  const retry = fixture({ tags: [tag('v0.7.1', SHA2)], releases: [] });
  assert.equal(await retry.allocate(), 'v0.7.1');
});
