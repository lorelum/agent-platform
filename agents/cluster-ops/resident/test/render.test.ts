import { expect, test } from 'bun:test';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { git, snapshot } from '../src/worktree';
import { bindAccess, renderTree, requireStateless, workload } from '../src/render';
import { matchesGitHubSource } from '../src/evidence';

const image = `ghcr.io/fixture/demo@sha256:${'a'.repeat(64)}`;
const target = { kind: 'Deployment', namespace: 'test', name: 'demo', container: 'app' };

test('the exact staged candidate renders untracked resources and binds the effective image after Kustomize', () => {
  const cwd = mkdtempSync(join(tmpdir(), 'cluster-ops-test-'));
  try {
    git(cwd, ['init', '-b', 'main']);
    git(cwd, ['-c', 'user.name=Test', '-c', 'user.email=test@example.invalid', 'commit', '--allow-empty', '-m', 'Base']);
    mkdirSync(join(cwd, 'apps'));
    const config = join(cwd, 'apps', 'kustomization.yaml');
    writeFileSync(config, `resources: [deployment.yaml]\nnamespace: test\nimages:\n- name: original\n  newName: ghcr.io/fixture/demo\n  digest: ${image.split('@')[1]}\n`);
    const manifest = join(cwd, 'apps', 'deployment.yaml');
    const stateless = 'apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: demo}\nspec:\n  template:\n    spec:\n      containers:\n      - {name: app, image: original}\n';
    writeFileSync(manifest, stateless);
    const { tree } = snapshot(cwd, 'HEAD');
    writeFileSync(manifest, stateless + '      volumes:\n      - name: storage\n        persistentVolumeClaim: {claimName: data}\n');
    requireStateless(workload(renderTree(cwd, tree, 'apps'), target, image).pod);
    const blocked = renderTree(cwd, snapshot(cwd, 'HEAD').tree, 'apps');
    expect(() => requireStateless(workload(blocked, target, image).pod)).toThrow('runtime prerequisites');
    expect(() => workload(blocked, target, 'original')).toThrow('verified image');
    writeFileSync(config, 'resources: [github.com/fixture/other]\n');
    expect(() => renderTree(cwd, snapshot(cwd, 'HEAD').tree, 'apps')).toThrow('local-only');
  } finally { rmSync(cwd, { recursive: true, force: true }); }
});

test('Flux Git source accepts GitHub SSH and HTTPS without accepting a foreign host or repo', () => {
  const repo = 'lorelum/infra-gitops';
  expect(matchesGitHubSource(`ssh://git@github.com/${repo}`, repo)).toBe(true);
  expect(matchesGitHubSource(`https://github.com/${repo}.git`, repo)).toBe(true);
  expect(matchesGitHubSource(`ssh://git@github.com.attacker.invalid/${repo}`, repo)).toBe(false);
  expect(matchesGitHubSource(`ssh://git@github.com/${repo}-fork`, repo)).toBe(false);
});

test('a probe address must route through the rendered Service to the reviewed workload', () => {
  const deployment = { kind: 'Deployment', spec: { template: { metadata: { labels: { app: 'demo' } } } } };
  const service = { kind: 'Service', metadata: { name: 'demo', namespace: 'test' }, spec: { selector: { app: 'demo' }, ports: [{ port: 8080 }] } };
  const target = { namespace: 'test', service: 'demo', address: 'http://demo.test.svc:8080/version' };
  bindAccess([service], deployment, target);
  expect(() => bindAccess([service], deployment, { ...target, address: 'http://other.test.svc:8080/version' })).toThrow('does not route');
  expect(() => bindAccess([{ ...service, spec: { ...service.spec, selector: { app: 'other' } } }], deployment, target)).toThrow('does not select');
});
