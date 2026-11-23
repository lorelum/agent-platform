import { existsSync, mkdtempSync, mkdirSync, readdirSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve, sep } from 'node:path';
import { spawnSync } from 'node:child_process';
import { git } from './worktree';

const entrypoints = ['kustomization.yaml', 'kustomization.yml', 'Kustomization'];
const workloadKinds = ['Deployment', 'StatefulSet', 'DaemonSet', 'Job', 'CronJob', 'Pod', 'ReplicaSet', 'ReplicationController'];

export function canonical(value: unknown) {
  return JSON.stringify(value, (_key, entry) => entry && typeof entry === 'object' && !Array.isArray(entry)
    ? Object.fromEntries(Object.entries(entry).sort(([a], [b]) => a.localeCompare(b))) : entry);
}

function object(input: unknown): Record<string, unknown> {
  if (!input || typeof input !== 'object' || Array.isArray(input)) throw new Error('Expected a YAML object');
  return Object.fromEntries(Object.entries(input));
}

function localReferences(root: string, dir: string) {
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) { localReferences(root, path); continue; }
    if (!entrypoints.includes(entry.name)) continue;
    const config = object(Bun.YAML.parse(readFileSync(path, 'utf8')));
    for (const key of ['resources', 'bases', 'components', 'configurations', 'crds', 'generators', 'transformers', 'validators']) {
      if (!(key in config)) continue;
      const refs = config[key];
      if (!Array.isArray(refs) || refs.some(ref => typeof ref !== 'string' || !/^[A-Za-z0-9_.\/-]+$/.test(ref) ||
        !resolve(dir, ref).startsWith(root + sep) || !existsSync(resolve(dir, ref)))) throw new Error('Render requires existing local-only Kustomize references');
    }
    if (config.helmCharts !== undefined || config.helmChartInflationGenerator !== undefined) throw new Error('Helm generation is not enabled in the local renderer');
  }
}

export function renderTree(cwd: string, tree: string, path: string) {
  if (!/^[a-zA-Z0-9][a-zA-Z0-9_./-]*$/.test(path) || path.split('/').some(part => !part || part === '.' || part === '..')) {
    throw new Error('Expected a relative GitOps render root');
  }
  if (/(?:^|\n)(?:120000|160000) /.test(git(cwd, ['ls-tree', '-r', tree]))) throw new Error('Render tree contains a symlink or submodule');
  const temp = mkdtempSync(join(tmpdir(), 'cluster-ops-render-'));
  try {
    const root = join(temp, 'tree');
    mkdirSync(root);
    const env = { GIT_INDEX_FILE: join(temp, 'index') };
    git(cwd, ['read-tree', tree], { env });
    git(cwd, ['checkout-index', '--all', `--prefix=${root.replaceAll('\\', '/')}/`], { env });
    localReferences(root, root);
    const output = spawnSync('kubectl', ['kustomize', join(root, path)], {
      cwd: root, env: { PATH: process.env.PATH, SystemRoot: process.env.SystemRoot, HOME: temp, USERPROFILE: temp, KUBECONFIG: join(temp, 'no-kubeconfig') },
      encoding: 'utf8', timeout: 30_000, maxBuffer: 8 * 1024 * 1024,
    });
    if (output.status !== 0) throw new Error('kubectl kustomize failed on the candidate tree (local resources only; check resource references and YAML)');
    const docs = output.stdout.split(/^---\s*$/m).filter(doc => doc.trim()).map(doc => object(Bun.YAML.parse(doc)));
    return docs;
  } finally { rmSync(temp, { recursive: true, force: true }); }
}

export function workload(docs: Record<string, unknown>[], target: { kind: string; namespace: string; name: string; container: string }, image: string) {
  const selected = docs.filter(doc => doc.kind === target.kind &&
    object(doc.metadata).name === target.name && (object(doc.metadata).namespace ?? 'default') === target.namespace);
  if (selected.length !== 1) throw new Error('Expected one target workload in the rendered application');
  const pod = object(object(object(selected[0].spec).template).spec);
  const containers = Array.isArray(pod.containers) ? pod.containers.map(object) : [];
  if (containers.filter(container => container.name === target.container && container.image === image).length !== 1) {
    throw new Error('Rendered workload does not bind the selected container to the verified image');
  }
  return { workload: selected[0], pod };
}

export function changedWorkloads(before: Record<string, unknown>[], after: Record<string, unknown>[]) {
  const identity = (doc: Record<string, unknown>) => {
    const metadata = object(doc.metadata);
    return `${doc.kind}/${metadata.namespace ?? 'default'}/${metadata.name}`;
  };
  const previous = new Map(before.filter(doc => workloadKinds.includes(String(doc.kind))).map(doc => [identity(doc), canonical(doc)]));
  return after.filter(doc => {
    if (!workloadKinds.includes(String(doc.kind))) return false;
    const key = identity(doc);
    const changed = previous.get(key) !== canonical(doc);
    previous.delete(key);
    return changed;
  }).concat([...previous.keys()].map(key => ({ removedWorkload: key })));
}

export function bindAccess(docs: Record<string, unknown>[], selected: Record<string, unknown>, target: {
  namespace: string; service?: string; address?: string;
}) {
  if (!target.service && !target.address) return;
  const namespaced = docs.filter(doc => {
    const metadata = object(doc.metadata);
    return (metadata.namespace ?? 'default') === target.namespace;
  });
  const services = namespaced.filter(doc => doc.kind === 'Service' && object(doc.metadata).name === target.service);
  if (services.length !== 1) throw new Error('Expected one rendered Service for the requested access');
  const spec = object(services[0].spec);
  const selector = object(spec.selector);
  const labels = object(object(object(object(selected.spec).template).metadata).labels);
  if (Object.keys(selector).length === 0 || Object.entries(selector).some(([key, value]) => labels[key] !== value)) {
    throw new Error('The rendered Service does not select the intended workload');
  }
  if (!target.address) return;
  const url = new URL(target.address);
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password) throw new Error('Expected a plain HTTP(S) service address');
  const port = Number(url.port || (url.protocol === 'https:' ? 443 : 80));
  if (url.hostname === `${target.service}.${target.namespace}.svc` &&
      Array.isArray(spec.ports) && spec.ports.some(p => object(p).port === port)) return;
  const bound = namespaced.filter(doc => doc.kind === 'IngressRoute').some(doc => {
    const routes = object(doc.spec).routes;
    return Array.isArray(routes) && routes.map(object).some(route =>
      route.match === `Host(\`${url.hostname}\`)` && Array.isArray(route.services) &&
      route.services.some(service => object(service).name === target.service &&
        (object(service).namespace ?? target.namespace) === target.namespace));
  });
  if (!bound) throw new Error('The requested HTTP host does not route to the rendered Service');
}

export function requireStateless(pod: Record<string, unknown>) {
  if ((Array.isArray(pod.initContainers) && pod.initContainers.length) ||
      (Array.isArray(pod.volumes) && pod.volumes.some(v => !('configMap' in object(v) || 'emptyDir' in object(v)))) ||
      !Array.isArray(pod.containers) || pod.containers.map(object).some(c =>
        (Array.isArray(c.envFrom) && c.envFrom.some(e => 'secretRef' in object(e))) ||
        (Array.isArray(c.env) && c.env.some(e => { const source = object(e).valueFrom; return source && 'secretKeyRef' in object(source); })))) {
    throw new Error('This candidate declares runtime prerequisites outside the verified stateless path. Use the owning workflow and report its completion evidence before activation.');
  }
}
