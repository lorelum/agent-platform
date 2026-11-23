import { expect, test } from 'bun:test';
import { requirePublishJob, requireSuccessfulReleaseRun } from '../src/release';

const source = { repo: 'fixture/source', sha: 'a'.repeat(40) };
const run = {
  head_sha: source.sha, head_branch: 'main', event: 'push', status: 'completed', conclusion: 'success',
  html_url: 'https://github.com/fixture/source/actions/runs/42',
  repository: { full_name: source.repo },
};

test('queued, failed, and mismatched runs cannot enter image verification', () => {
  requireSuccessfulReleaseRun(source, run, 'main');
  expect(() => requireSuccessfulReleaseRun(source, { ...run, status: 'queued', conclusion: null }, 'main')).toThrow('queued');
  expect(() => requireSuccessfulReleaseRun(source, { ...run, conclusion: 'failure' }, 'main')).toThrow('failure');
  expect(() => requireSuccessfulReleaseRun(source, { ...run, head_sha: 'b'.repeat(40) }, 'main')).toThrow('requested source commit');
  expect(() => requireSuccessfulReleaseRun(source, run, 'another-branch')).toThrow('publishing branch');
});

test('a successful build that skipped publication cannot qualify an existing registry tag', () => {
  expect(() => requirePublishJob([{
    name: 'Build / publish GHCR image', conclusion: 'success',
    steps: [{ name: 'Build image and publish from main', conclusion: 'success' }, { name: 'Publish immutable reference', conclusion: 'skipped' }],
  }])).toThrow('no recorded successful publish step');
});
