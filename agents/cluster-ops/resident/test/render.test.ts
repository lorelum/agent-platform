import { expect, test } from 'bun:test';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { git, snapshot } from '../src/worktree';
import { bindAccess, renderTree, requireEnvironmentChanges, requireStateless, workload } from '../src/render';
import { matchesGitHubSource } from '../src/rollout';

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

test('a Deployment rendered into prod is outside the test grant', () => {
  const prior = process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES;
  process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES = 'test:infra-test';
  const cwd = mkdtempSync(join(tmpdir(), 'cluster-ops-namespace-'));
  try {
    git(cwd, ['init', '-b', 'main']);
    git(cwd, ['-c', 'user.name=Test', '-c', 'user.email=test@example.invalid', 'commit', '--allow-empty', '-m', 'Base']);
    mkdirSync(join(cwd, 'apps', 'test'), { recursive: true });
    writeFileSync(join(cwd, 'apps', 'kustomization.yaml'), 'resources: [test]\n');
    writeFileSync(join(cwd, 'apps', 'test', 'kustomization.yaml'), 'resources: [demo.yaml]\nnamespace: infra-prod\n');
    writeFileSync(join(cwd, 'apps', 'test', 'demo.yaml'), 'apiVersion: apps/v1\nkind: Deployment\nmetadata: { name: demo }\n');
    const { tree } = snapshot(cwd, 'HEAD');
    expect(() => requireEnvironmentChanges([], renderTree(cwd, tree, 'apps'), 'test')).toThrow('outside the authorized test');
  } finally {
    rmSync(cwd, { recursive: true, force: true });
    if (prior === undefined) delete process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES;
    else process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES = prior;
  }
});

test('first deployment refuses deletion or modification of another service ConfigMap in the same namespace', () => {
  const prior = process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES;
  process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES = 'test:infra-test';
  try {
    const existing = { apiVersion: 'v1', kind: 'ConfigMap', metadata: { namespace: 'infra-test', name: 'other-service' }, data: { mode: 'live' } };
    const deployment = { apiVersion: 'apps/v1', kind: 'Deployment', metadata: { namespace: 'infra-test', name: 'new-service' } };
    expect(requireEnvironmentChanges([existing], [existing, deployment], 'test')).toEqual([deployment]);
    expect(() => requireEnvironmentChanges([existing], [deployment], 'test')).toThrow('delete /ConfigMap/infra-test/other-service');
    expect(() => requireEnvironmentChanges([existing], [deployment, { ...existing, data: { mode: 'changed' } }], 'test'))
      .toThrow('modify /ConfigMap/infra-test/other-service');
  } finally {
    if (prior === undefined) delete process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES;
    else process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES = prior;
  }
});

test('an omitted address cannot hide ingress and public entrypoints fail team-only review', () => {
  const deployment = { spec: { template: { metadata: { labels: { app: 'demo' } } } } };
  const metadata = { name: 'demo', namespace: 'test' };
  const service = { kind: 'Service', metadata, spec: { selector: { app: 'demo' }, ports: [{ name: 'http', port: 8080 }] } };
  const routes = [{ match: 'Host(`demo.example.invalid`)', services: [{ name: 'demo', port: 'http' }] }];
  const ingress = { kind: 'IngressRoute', metadata, spec: { routes, entryPoints: ['webinternal'] } };
  const target = { namespace: 'test', service: 'demo', address: 'http://demo.example.invalid/version' };
  expect(bindAccess([service, ingress], deployment, target).endpoints).toEqual([{ origin: 'http://demo.example.invalid', service: 'demo' }]);
  expect(() => bindAccess([service, ingress], deployment, { namespace: 'test' })).toThrow('has an ingress');
  expect(() => bindAccess([service, { ...ingress, spec: { routes, entryPoints: ['websecure'] } }], deployment, target)).toThrow('outside team-only access');
});
