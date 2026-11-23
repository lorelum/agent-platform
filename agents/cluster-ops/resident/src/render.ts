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

export function requireEnvironmentNamespace(environment: string, namespace: string) {
  const grants = (process.env.CLUSTER_OPS_ENVIRONMENT_NAMESPACES ?? '').split(',');
  if (!grants.includes(`${environment}:${namespace}`)) throw new Error(`Namespace ${namespace} is outside the authorized ${environment} environment`);
}

export function requireEnvironmentChanges(before: Record<string, unknown>[], after: Record<string, unknown>[], environment: string,
  certificates: readonly { namespace: string; name: unknown; host: string }[] = []) {
  const identity = (doc: Record<string, unknown>) => {
    const metadata = object(doc.metadata);
    const group = String(doc.apiVersion ?? '').split('/').slice(0, -1).join('/');
    return `${group}/${doc.kind}/${metadata.namespace ?? ''}/${metadata.name}`;
  };
  const previous = new Map(before.map(doc => [identity(doc), doc]));
  const additions: Record<string, unknown>[] = [];
  const existing: string[] = [];
  let registration: { namespace: string; name: unknown; host: string } | undefined;
  for (const doc of after) {
    const key = identity(doc);
    const prior = previous.get(key);
    previous.delete(key);
    if (prior) {
      if (canonical(prior) === canonical(doc)) continue;
      const metadata = object(doc.metadata);
      if (!registration && doc.kind === 'Certificate' && doc.apiVersion === 'cert-manager.io/v1') {
        const oldSpec = object(prior.spec);
        const spec = object(doc.spec);
        const dnsNames = spec.dnsNames;
        const binding = certificates.find(cert => cert.namespace === metadata.namespace && cert.name === metadata.name &&
          Array.isArray(oldSpec.dnsNames) && !oldSpec.dnsNames.includes(cert.host) &&
          Array.isArray(dnsNames) && dnsNames.length === oldSpec.dnsNames.length + 1 &&
          canonical({ ...doc, spec: { ...spec, dnsNames: dnsNames.filter(name => name !== cert.host) } }) === canonical(prior));
        if (binding) {
          requireEnvironmentNamespace(environment, binding.namespace);
          registration = binding;
          continue;
        }
      }
      existing.push(`modify ${key}`);
    } else {
      const namespace = object(doc.metadata).namespace;
      if (typeof namespace !== 'string') throw new Error(`First deployment cannot add cluster-scoped resource ${key}`);
      requireEnvironmentNamespace(environment, namespace);
      additions.push(doc);
    }
  }
  for (const key of previous.keys()) existing.push(`delete ${key}`);
  if (existing.length) throw new Error(`First deployment changes existing resources. Review their ownership and impact separately: ${existing.join(', ')}`);
  return { additions, registration };
}

export function requireServiceAdditions(additions: Record<string, unknown>[], deployment: Record<string, unknown>, pod: Record<string, unknown>, access: { services: unknown[] }) {
  const namespace = object(deployment.metadata).namespace;
  const labels = object(object(object(object(deployment.spec).template).metadata).labels);
  const configMaps = new Set<unknown>();
  for (const volume of Array.isArray(pod.volumes) ? pod.volumes.map(object) : []) {
    if (volume.configMap) configMaps.add(object(volume.configMap).name);
  }
  for (const container of Array.isArray(pod.containers) ? pod.containers.map(object) : []) {
    for (const source of Array.isArray(container.envFrom) ? container.envFrom.map(object) : []) {
      if (source.configMapRef) configMaps.add(object(source.configMapRef).name);
    }
    for (const entry of Array.isArray(container.env) ? container.env.map(object) : []) {
      const ref = entry.valueFrom && object(entry.valueFrom).configMapKeyRef;
      if (ref) configMaps.add(object(ref).name);
    }
  }
  for (const doc of additions) {
    if (doc === deployment) continue;
    const metadata = object(doc.metadata);
    const spec = doc.spec ? object(doc.spec) : undefined;
    let owned = false;
    if (metadata.namespace === namespace) {
      if (doc.kind === 'Service') owned = access.services.includes(metadata.name);
      if (doc.kind === 'ConfigMap') owned = configMaps.has(metadata.name);
      if (doc.kind === 'ServiceAccount') owned = pod.serviceAccountName === metadata.name;
      if (doc.kind === 'IngressRoute' && spec && Array.isArray(spec.routes) && spec.routes.length) {
        owned = spec.routes.map(object).every(route => Array.isArray(route.services) && route.services.length &&
          route.services.map(object).every(service =>
            (!service.kind || service.kind === 'Service') && (service.namespace ?? namespace) === namespace && access.services.includes(service.name)));
      }
      if (doc.kind === 'NetworkPolicy' && spec?.podSelector) {
        const selector = object(spec.podSelector);
        const terms = selector.matchLabels ? Object.entries(object(selector.matchLabels)) : [];
        owned = !selector.matchExpressions && terms.length > 0 && terms.every(([key, value]) => labels[key] === value) &&
          canonical(selector.matchLabels) === canonical(object(object(deployment.spec).selector).matchLabels);
      }
    }
    if (!owned) throw new Error(`Cannot establish first-deployment ownership of ${doc.kind} ${metadata.namespace}/${metadata.name}`);
  }
}

function podLabels(workload: Record<string, unknown>) {
  if (workload.kind === 'Pod') return object(object(workload.metadata).labels ?? {});
  const spec = object(workload.spec);
  const podSpec = workload.kind === 'CronJob' ? object(object(spec.jobTemplate).spec) : spec;
  const template = object(podSpec.template);
  return object(object(template.metadata ?? {}).labels ?? {});
}

export function bindAccess(docs: Record<string, unknown>[], selected: Record<string, unknown>, target: {
  namespace: string; service?: string; address?: string;
}) {
  const namespaced = docs.filter(doc => (object(doc.metadata).namespace ?? 'default') === target.namespace);
  const labels = podLabels(selected);
  const services = namespaced.filter(doc => {
    if (doc.kind !== 'Service') return false;
    const selector = object(doc.spec).selector;
    if (!selector) return false;
    const terms = Object.entries(object(selector));
    const matches = (candidate: Record<string, unknown>) => terms.every(([key, value]) => candidate[key] === value);
    if (!terms.length || !matches(labels)) return false;
    const conflicts = namespaced.filter(doc => doc !== selected && workloadKinds.includes(String(doc.kind)) && matches(podLabels(doc)));
    if (conflicts.length) {
      const names = conflicts.map(doc => `${doc.kind} ${target.namespace}/${object(doc.metadata).name}`);
      throw new Error(`Service ${target.namespace}/${object(doc.metadata).name} also selects ${names.join(', ')}`);
    }
    return true;
  });
  const portsByService = new Map(services.map(service => {
    const spec = object(service.spec);
    if ((spec.type && spec.type !== 'ClusterIP') || (Array.isArray(spec.externalIPs) && spec.externalIPs.length)) {
      throw new Error('Team-only deployment requires ClusterIP Services without external IPs');
    }
    return [object(service.metadata).name, Array.isArray(spec.ports) ? spec.ports.map(object) : []];
  }));
  const endpoints: { origin: string; namespace: unknown; service: unknown; port: unknown; httpOnly: boolean }[] = [];
  const certificates: { namespace: string; name: unknown; host: string }[] = [];
  for (const doc of docs) {
    const metadata = object(doc.metadata);
    const namespace = metadata.namespace ?? 'default';
    if (doc.kind === 'Ingress' && namespace === target.namespace && portsByService.size) {
      const spec = object(doc.spec);
      const backends = [spec.defaultBackend, ...(Array.isArray(spec.rules) ? spec.rules.flatMap(rule => {
        const http = object(rule).http;
        const paths = http && object(http).paths;
        return Array.isArray(paths) ? paths.map(path => object(path).backend) : [];
      }) : [])];
      if (backends.some(backend => {
        const service = backend && object(backend).service;
        return service && portsByService.has(object(service).name);
      })) throw new Error('Team-only deployment requires the supported internal IngressRoute');
    }
    if (doc.kind !== 'IngressRoute') continue;
    const spec = object(doc.spec);
    if (!Array.isArray(spec.routes)) continue;
    for (const route of spec.routes.map(object)) {
      if (!Array.isArray(route.services)) continue;
      for (const backend of route.services.map(object)) {
        const ports = portsByService.get(backend.name);
        if ((backend.namespace ?? namespace) !== target.namespace || !ports) continue;
        const entrypoints = spec.entryPoints;
        const tls = spec.tls != null;
        const expected = tls ? 'websecureinternal' : 'webinternal';
        const host = typeof route.match === 'string' && /^Host\(`([a-z0-9.-]+)`\)$/.exec(route.match)?.[1];
        const port = ports.find(port => port.port === backend.port || port.name === backend.port);
        if (!Array.isArray(entrypoints) || entrypoints.length !== 1 || entrypoints[0] !== expected || !host || !port) {
          throw new Error('Rendered route is outside team-only access or has an invalid TLS or Service port binding');
        }
        if (tls) {
          const { secretName, options } = object(spec.tls);
          if (!/^[a-z0-9][a-z0-9-]*\.internal\.lorelum\.com$/.test(host) || namespace !== target.namespace ||
              typeof secretName !== 'string' || !options || object(options).name !== 'internal' ||
              (object(options).namespace ?? namespace) !== namespace) {
            throw new Error(`Internal HTTPS for ${host} requires the environment TLS Secret and TLSOption internal`);
          }
          const matching = namespaced.filter(doc => doc.kind === 'Certificate' && doc.apiVersion === 'cert-manager.io/v1' &&
            object(doc.spec).secretName === secretName);
          const dnsNames = matching.length === 1 ? object(matching[0].spec).dnsNames : undefined;
          if (!Array.isArray(dnsNames) || !dnsNames.some(name => name === host || name === '*.internal.lorelum.com')) {
            throw new Error(`Register ${host} in the existing Certificate for ${namespace}/${secretName}. If maintainers own that file, hand off registration and resume this task after it lands.`);
          }
          certificates.push({ namespace, name: object(matching[0].metadata).name, host });
        }
        const annotations = !tls && metadata.annotations ? object(metadata.annotations) : {};
        const httpOnly = annotations['lorelum.com/internal-https'] === 'disabled';
        if (httpOnly) {
          const reason = annotations['lorelum.com/internal-https-reason'];
          if (typeof reason !== 'string' || !reason.trim()) {
            throw new Error(`HTTP-only IngressRoute ${namespace}/${metadata.name} must set lorelum.com/internal-https-reason`);
          }
        }
        endpoints.push({ origin: `${tls ? 'https' : 'http'}://${host}`, namespace, service: backend.name, port: port.port, httpOnly });
      }
    }
  }
  for (const endpoint of endpoints) {
    if (endpoint.httpOnly) continue;
    const https = endpoint.origin.startsWith('https:');
    const pairedOrigin = endpoint.origin.replace(/^https?:/, https ? 'http:' : 'https:');
    if (!endpoints.some(peer => peer.origin === pairedOrigin && peer.namespace === endpoint.namespace &&
        peer.service === endpoint.service && peer.port === endpoint.port)) {
      throw new Error(https
        ? `Internal HTTPS at ${endpoint.origin} requires a paired HTTP route to the same Service port`
        : `Internal HTTP at ${endpoint.origin} requires a paired HTTPS route to the same Service port or an explicit HTTP-only exception with a reason`);
    }
  }
  const access = { services: [...portsByService.keys()], endpoints, certificates };
  if (!target.service && !target.address) {
    if (endpoints.length) throw new Error('Rendered workload has an ingress. Select its Service and address for review');
    return access;
  }
  const ports = portsByService.get(target.service);
  if (!ports) throw new Error('The rendered Service does not select the intended workload');
  if (!target.address) {
    if (endpoints.length) throw new Error('Rendered workload has an ingress. Include its address for review');
    return access;
  }
  const url = new URL(target.address);
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password) throw new Error('Expected a plain HTTP(S) service address');
  const port = Number(url.port || (url.protocol === 'https:' ? 443 : 80));
  const direct = url.hostname === `${target.service}.${target.namespace}.svc` && ports.some(p => p.port === port);
  if (!direct && !endpoints.some(endpoint => endpoint.origin === url.origin && endpoint.service === target.service)) {
    throw new Error('The requested HTTP host does not route to the rendered Service');
  }
  return access;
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
