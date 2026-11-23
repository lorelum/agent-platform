import { expect, test } from 'bun:test';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { deploymentEvidence } from '../src/rollout';

test('missing observation identity retains the confirmed GitHub merge', async () => {
  const path = mkdtempSync(join(tmpdir(), 'cluster-ops-no-identity-'));
  const previous = process.env.CLUSTER_OPS_SA_DIR;
  process.env.CLUSTER_OPS_SA_DIR = path;
  try {
    const merge = { sha: 'a'.repeat(40), url: 'https://github.com/fixture/demo/pull/1' };
    const digest = `sha256:${'b'.repeat(64)}`;
    const report = await deploymentEvidence(path, 'fixture/demo', 'main', merge,
      { image: `ghcr.io/fixture/demo@${digest}`, source: merge.sha, run: 'fixture', releaseTag: 'fixture', platformDigest: digest, configDigest: digest },
      { fluxNamespace: 'flux-system', source: 'fixture', kustomization: 'apps', namespace: 'test', kind: 'Deployment', name: 'demo', container: 'app', address: 'https://demo.example.invalid/' });
    expect(report.github).toEqual(merge);
    expect(report.flux).toEqual({ status: 'unverified', reason: 'Kubernetes observation identity is unavailable' });
    expect(report.workload.status).toBe('unverified');
    expect(report.access).toMatchObject({ status: 'reachability-unverified', address: 'https://demo.example.invalid/' });
  } finally {
    if (previous === undefined) delete process.env.CLUSTER_OPS_SA_DIR;
    else process.env.CLUSTER_OPS_SA_DIR = previous;
    rmSync(path, { recursive: true, force: true });
  }
});
