// Shared release decisions. Every write is tied to a validated, immutable commit.
const { LABEL_TO_BUMP, releaseLabels, nextTag } = require('./release-utils.cjs');

const SEMVER = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/;
const SHA = /^[a-f0-9]{40}$/;

function compareVersions(a, b) {
  const left = a.slice(1).split('.').map(BigInt);
  const right = b.slice(1).split('.').map(BigInt);
  for (let i = 0; i < 3; i++) {
    if (left[i] !== right[i]) return left[i] > right[i] ? 1 : -1;
  }
  return 0;
}

function semverTags(tags) {
  return tags.filter(t => SEMVER.test(t.name))
    .sort((a, b) => compareVersions(b.name, a.name));
}

function validSha(sha) {
  if (!SHA.test(sha || '')) throw new Error('Expected a full commit SHA');
  return sha;
}

function validTag(tag) {
  if (!SEMVER.test(tag || '')) throw new Error('Expected a stable vMAJOR.MINOR.PATCH tag');
  return tag;
}

async function resolveTag(github, repo, tag) {
  validTag(tag);
  let ref;
  try {
    ({ data: ref } = await github.rest.git.getRef({ ...repo, ref: 'tags/' + tag }));
  } catch (err) {
    if (err.status === 404) return null;
    throw err;
  }
  let object = ref.object;
  // Resolve annotated tags as well as lightweight tags; bound malformed nesting.
  for (let depth = 0; object?.type === 'tag' && depth < 8; depth++) {
    const { data } = await github.rest.git.getTag({ ...repo, tag_sha: validSha(object.sha) });
    object = data.object;
  }
  if (object?.type !== 'commit') throw new Error('Tag does not resolve to a commit: ' + tag);
  return validSha(object.sha);
}

async function ensureAncestor(github, repo, base, head, message) {
  if (base === head) return;
  const { data } = await github.rest.repos.compareCommitsWithBasehead({
    ...repo, basehead: base + '...' + head
  });
  if (data.status !== 'ahead' && data.status !== 'identical') throw new Error(message);
}

async function listSemverTags(github, repo) {
  return semverTags(await github.paginate(github.rest.repos.listTags, { ...repo, per_page: 100 }));
}

async function tagMergedRelease({ github, context, core }) {
  const repo = context.repo;
  const sha = validSha(context.sha);
  const candidates = await github.paginate(github.rest.repos.listPullRequestsAssociatedWithCommit, {
    ...repo, commit_sha: sha, per_page: 100
  });
  const merged = candidates.filter(pr => pr.merged_at && pr.base?.ref === 'main' && pr.merge_commit_sha === sha);
  if (!merged.length) {
    core.warning('No merged main PR with this merge SHA; skipping release tag.');
    return null;
  }
  if (merged.length !== 1) throw new Error('Ambiguous merged PR for this commit');
  const labels = releaseLabels(merged[0].labels);
  if (labels.length !== 1) throw new Error('Expected exactly one release label on merged PR.');
  const bump = LABEL_TO_BUMP[labels[0]];
  const tags = await listSemverTags(github, repo);
  const existing = tags.filter(t => t.commit?.sha === sha);
  if (existing.length > 1) throw new Error('Multiple release tags already point at this merge; resolve manually.');
  if (existing.length === 1) {
    const tag = existing[0].name;
    if (await resolveTag(github, repo, tag) !== sha) throw new Error('Tag moved during retry: ' + tag);
    if (bump === 'skip') {
      throw new Error('A tag ' + tag + ' already exists for this merge ' + sha +
        ' but skip-release is now selected. Inspect the original publication and recover only this same tag if authorised; no automatic publication or tag change.');
    }
    core.info('Reusing existing tag ' + tag + ' for ' + sha);
    return tag;
  }
  if (bump === 'skip') {
    core.info('skip-release label selected; no tag will be created.');
    return null;
  }

  if (tags.length) {
    const previous = await resolveTag(github, repo, tags[0].name);
    if (!previous || previous !== tags[0].commit?.sha) throw new Error('Latest version tag changed; retry safely.');
    // A queued/retried older merge must never get a newer version than a descendant.
    await ensureAncestor(github, repo, previous, sha,
      'Merge is older than or diverges from the latest version tag; stop and reconcile releases.');
    // Do not allocate a successor while the previous published version is incomplete.
    // Otherwise a later tag could prevent safe recovery of the earlier one.
    try {
      if (!await hasCompletePublication(github, repo, tags[0].name)) {
        throw new Error('No publication exists for the previous version');
      }
    } catch (err) {
      throw new Error('Complete publication of ' + tags[0].name + ' before allocating another tag: ' + err.message, { cause: err });
    }
  }
  const tag = validTag(nextTag(tags.map(t => t.name), bump));
  try {
    await github.rest.git.createRef({ ...repo, ref: 'refs/tags/' + tag, sha });
  } catch (err) {
    if (err.status !== 422) throw err;
    // A 422 is not necessarily "already exists". Inspect the ref and only accept our exact commit.
    if (await resolveTag(github, repo, tag) !== sha) {
      throw new Error('Cannot allocate ' + tag + ': tag collision or rejected ref; retry/reconcile manually.');
    }
    core.info('Accepted existing identical tag ' + tag);
    return tag;
  }
  if (await resolveTag(github, repo, tag) !== sha) throw new Error('New tag does not resolve to expected commit');
  core.info('Created tag ' + tag + ' at ' + sha);
  return tag;
}

function expectedAssets(tag) {
  validTag(tag);
  const names = ['checksums.txt'];
  for (const os of ['linux', 'darwin', 'windows']) {
    for (const arch of ['amd64', 'arm64']) {
      names.push('peek_' + tag.slice(1) + '_' + os + '_' + arch + (os === 'windows' ? '.zip' : '.tar.gz'));
    }
  }
  return names;
}

async function hasCompletePublication(github, repo, tag) {
  // Inspect drafts as well as published releases. getReleaseByTag alone can omit drafts.
  const releases = await github.paginate(github.rest.repos.listReleases, { ...repo, per_page: 100 });
  const matches = releases.filter(r => r.tag_name === tag);
  if (matches.length > 1) throw new Error('Multiple releases exist for this tag; inspect manually.');
  if (!matches.length) return false;
  const release = matches[0];
  if (release.draft) throw new Error('An unfinished draft exists for ' + tag + '; inspect and remove only that draft (keep its tag), then retry.');
  const assets = await github.paginate(github.rest.repos.listReleaseAssets, { ...repo, release_id: release.id, per_page: 100 });
  const uploaded = new Set(assets.filter(a => a.state === 'uploaded' && a.size > 0).map(a => a.name));
  if (release.prerelease || !expectedAssets(tag).every(name => uploaded.has(name))) {
    throw new Error('A published release exists but assets/status are incomplete; do not overwrite it automatically.');
  }
  return true;
}

async function inspectPublication({ github, repo, tag, expectedSha }) {
  validTag(tag);
  if (expectedSha) validSha(expectedSha);
  const sha = await resolveTag(github, repo, tag);
  if (!sha || (expectedSha && sha !== expectedSha)) throw new Error('Release tag is missing or points to a different commit: ' + tag);

  if (await hasCompletePublication(github, repo, tag)) return { sha, publish: false };

  const tags = await listSemverTags(github, repo);
  if (tags.length && tags[0].name !== tag) {
    throw new Error('A later version tag exists; review publishing the missing older release manually to avoid making it latest.');
  }
  await ensureAncestor(github, repo, sha, 'main', 'Tag is not an ancestor of main; refusing publication.');
  return { sha, publish: true };
}

module.exports = { tagMergedRelease, inspectPublication, expectedAssets };
