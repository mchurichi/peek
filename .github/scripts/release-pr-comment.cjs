const releaseUtils = require('./release-utils.cjs');

const marker = '<!-- peek-release-label-suggestion -->';

async function commentOnReleaseSuggestion({ github, context, core }) {
  const run = context.payload.workflow_run;
  const { owner, repo } = context.repo;
  const defaultBranch = context.payload.repository.default_branch;

  if (run.event !== 'pull_request' ||
      run.path !== '.github/workflows/release-validate-labels-and-suggest-bump.yml' ||
      !run.head_repository || !run.head_branch || !run.head_sha) {
    core.info('Ignoring unrelated workflow run.');
    return;
  }

  // workflow_run.pull_requests may be empty for fork PRs. Resolve using API
  // metadata, then require a single open PR matching the exact run head.
  const candidates = await github.paginate(github.rest.pulls.list, {
    owner, repo, state: 'open', base: defaultBranch,
    head: `${run.head_repository.owner.login}:${run.head_branch}`,
    per_page: 100,
  });
  const matches = candidates.filter(pr =>
    pr.head.repo?.id === run.head_repository.id &&
    pr.head.ref === run.head_branch &&
    pr.head.sha === run.head_sha &&
    pr.base.repo?.full_name === `${owner}/${repo}` &&
    pr.base.ref === defaultBranch &&
    pr.state === 'open'
  );
  if (matches.length !== 1) {
    core.info('No unique current PR for this workflow run; skipping comment.');
    return;
  }
  const pr = matches[0];
  const issue_number = pr.number;
  const commits = await github.paginate(github.rest.pulls.listCommits, {
    owner, repo, pull_number: issue_number, per_page: 100,
  });
  const tags = await github.paginate(github.rest.repos.listTags, {
    owner, repo, per_page: 100,
  });
  const suggestion = releaseUtils.suggestBump({
    title: pr.title, body: pr.body, commits,
    authorLogin: pr.user?.login, headRef: pr.head.ref,
  });
  const suggestedLabel = releaseUtils.BUMP_TO_LABEL[suggestion.bump];
  const predictedTag = releaseUtils.nextTag(tags.map(t => t.name), suggestion.bump) ||
    'no tag (skip-release)';
  const signature = `${suggestedLabel}|${predictedTag}|${suggestion.reason}|${suggestion.source}`;
  const body = [
    marker,
    '### Release Label Suggestion',
    '',
    `Suggested label: \`${suggestedLabel}\``,
    `Estimated next tag using suggested label: \`${predictedTag}\``,
    `Why: ${suggestion.reason} (source: ${suggestion.source})`,
    '',
    'You can change this by updating PR labels before merge.',
    '',
    'Allowed labels (exactly one required):',
    '- `release:patch`',
    '- `release:minor`',
    '- `release:major`',
    '- `skip-release`',
    '',
    `<!-- signature:${signature} -->`,
  ].join('\n');

  const comments = await github.paginate(github.rest.issues.listComments, {
    owner, repo, issue_number, per_page: 100,
  });
  const botComment = comments.find(c =>
    c.user?.login === 'github-actions[bot]' &&
    typeof c.body === 'string' && c.body.includes(marker)
  );
  const oldSignature = botComment?.body.match(/<!-- signature:(.*?) -->/)?.[1];
  if (oldSignature === signature) return;

  // Don't post a stale suggestion to a closed or recently updated PR.
  const { data: current } = await github.rest.pulls.get({
    owner, repo, pull_number: issue_number,
  });
  if (current.state !== 'open' || current.head.sha !== run.head_sha ||
      current.base.ref !== defaultBranch || current.title !== pr.title ||
      current.body !== pr.body) {
    core.info('PR changed during comment preparation; skipping stale comment.');
    return;
  }
  if (botComment) {
    await github.rest.issues.updateComment({
      owner, repo, comment_id: botComment.id, body,
    });
  } else {
    await github.rest.issues.createComment({ owner, repo, issue_number, body });
  }
}

module.exports = { commentOnReleaseSuggestion };
