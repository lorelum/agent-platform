import { expect, test } from 'bun:test';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { deploymentImpact, reviewApprovedMerge, saveApprovedRelease } from '../src/candidate';
import { git, head, snapshot } from '../src/worktree';

test('merge review restores the approved environment and access for the confirmation', () => {
  const cwd = mkdtempSync(join(tmpdir(), 'cluster-ops-merge-review-'));
  const grants = process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES;
  process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES = 'test:infra-test';
  const digest = `sha256:${'a'.repeat(64)}`;
  const image = `ghcr.io/fixture/demo@${digest}`;
  try {
    git(cwd, ['init', '-b', 'main']);
    mkdirSync(join(cwd, 'apps'));
    const root = join(cwd, 'apps', 'kustomization.yaml');
    writeFileSync(root, 'resources: []\n');
    git(cwd, ['add', 'apps']);
    git(cwd, ['-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-m', 'base']);
    const base = head(cwd);
    writeFileSync(root, 'resources: [demo.yaml]\n');
    writeFileSync(join(cwd, 'apps', 'demo.yaml'), `apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: demo, namespace: infra-test}\nspec:\n  template:\n    metadata: {labels: {app: demo}}\n    spec:\n      containers: [{name: app, image: '${image}'}]\n`);
    const { tree } = snapshot(cwd, base);
    saveApprovedRelease(cwd, tree, {
      environment: 'test', summary: `Environment test\nImage ${image}\nInternal ingress none`,
      artifact: { image, source: 'b'.repeat(40), run: 'fixture', releaseTag: 'fixture', platformDigest: digest, configDigest: digest },
      target: { fluxNamespace: 'flux-system', source: 'fixture', kustomization: 'apps', namespace: 'infra-test', kind: 'Deployment', name: 'demo', container: 'app' },
    });
    const staleModelImpact = { environment: 'prod', access: 'public', downtime: 'none', data: 'none', ci: 'none' };
    const text = deploymentImpact(reviewApprovedMerge(cwd, base, tree), staleModelImpact);
    expect(text).toContain('Environment test');
    expect(text).toContain(`Image ${image}\nInternal ingress none`);
    expect(text).not.toMatch(/prod|public/);
    expect(() => reviewApprovedMerge(cwd, base, base)).toThrow('unavailable for this PR head');
  } finally {
    if (grants === undefined) delete process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES;
    else process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES = grants;
    rmSync(cwd, { recursive: true, force: true });
  }
});
