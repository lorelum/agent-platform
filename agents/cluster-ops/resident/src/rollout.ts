import { readFileSync } from 'node:fs';
import { request as httpsRequest } from 'node:https';
import { gh, repoName, resourceName } from './command';
import type { VerifiedArtifact } from './release';

const timeout = () => AbortSignal.timeout(15_000);

export interface Rollout {
  fluxNamespace: string; source: string; kustomization: string;
  namespace: string; kind: 'Deployment'; name: string; container: string;
  service?: string; address?: string; expectedVersion?: string;
}

export function matchesGitHubSource(url: string | undefined, repo: string) {
  if (!url || !repoName.test(repo)) return false;
  const remote = /^(?:https:\/\/github\.com\/|ssh:\/\/git@github\.com(?::22)?\/|git@github\.com:)([a-z0-9][a-z0-9-]*\/[a-z0-9_.-]+)$/i.exec(url);
  return remote?.[1].replace(/\.git$/i, '').toLowerCase() === repo.toLowerCase();
}

type Kube = {
  metadata: { uid: string; name: string; generation?: number; deletionTimestamp?: string; ownerReferences?: { uid: string; controller?: boolean }[] };
  spec?: {
    url?: string; ref?: { branch?: string };
    sourceRef?: { kind: string; name: string; namespace?: string };
    template?: { spec?: { containers?: { name: string; image: string }[] } };
    selector?: { matchLabels?: Record<string, string> };
    replicas?: number; ports?: { port: number }[];
  };
  status?: {
    artifact?: { revision: string }; lastAppliedRevision?: string; inventory?: { entries: { id: string }[] };
    conditions?: { type: string; status: string; observedGeneration?: number }[];
    containerStatuses?: { name: string; imageID?: string; ready: boolean }[];
    observedGeneration?: number; updatedReplicas?: number; availableReplicas?: number;
  };
};

function owned(node: Kube, parent: Kube) {
  return node.metadata.ownerReferences?.some(ref => ref.controller && ref.uid === parent.metadata.uid);
}

type Observation = { status: string; reason?: string };

export async function deploymentEvidence(cwd: string, repo: string, branch: string, merge: { sha: string; url: string }, artifact: VerifiedArtifact, target: Rollout) {
  const report: { github: typeof merge; flux: Observation & { revision?: string; sourceRevision?: string };
    workload: Observation & { image?: string; pods?: { uid: string; name: string }[]; events?: string[] };
    access: Observation & { address?: string; service?: string; ports?: number[]; http?: number; version?: string } } = {
    github: merge, flux: { status: 'pending' }, workload: { status: 'pending' },
    access: { status: target.address || target.service ? 'reachability-unverified' : 'no-ingress', address: target.address },
  };
  let phase: 'flux' | 'workload' | 'access' = 'flux';
  for (const name of [target.fluxNamespace, target.source, target.kustomization, target.namespace, target.name, target.container, ...(target.service ? [target.service] : [])]) {
    if (!resourceName.test(name)) throw new Error('Invalid target resource name');
  }
  const root = process.env.CLUSTER_OPS_SA_DIR || '/var/run/cluster-ops/kube';
  let token: string;
  let ca: Buffer;
  try {
    token = readFileSync(`${root}/token`, 'utf8').trim();
    ca = readFileSync(`${root}/ca.crt`);
    if (!token || !ca.length) throw new Error('Empty observation credentials');
  } catch {
    report.flux = { status: 'unverified', reason: 'Kubernetes observation identity is unavailable' };
    report.workload = { status: 'unverified', reason: 'Flux application is unverified' };
    return report;
  }
  const kube = <T>(path: string): Promise<T> => {
    const { promise, resolve, reject } = Promise.withResolvers<T>();
    const request = httpsRequest(`https://kubernetes.default.svc${path}`, {
      ca, headers: { Authorization: `Bearer ${token}` }, signal: timeout(),
    }, async response => {
      if (response.statusCode !== 200) {
        response.resume();
        reject(new Error(`Kubernetes read returned HTTP ${response.statusCode}`));
        return;
      }
      try {
        const chunks: Buffer[] = [];
        for await (const chunk of response) chunks.push(chunk);
        resolve(JSON.parse(Buffer.concat(chunks).toString('utf8')));
      } catch { reject(new Error('Kubernetes response could not be read')); }
    });
    request.once('error', () => reject(new Error('Kubernetes read failed')));
    request.end();
    return promise;
  };
  const flux = `/namespaces/${target.fluxNamespace}`;
  const ns = `/namespaces/${target.namespace}`;
  try {
    const source = await kube<Kube>(`/apis/source.toolkit.fluxcd.io/v1${flux}/gitrepositories/${target.source}`);
    const release = await kube<Kube>(`/apis/kustomize.toolkit.fluxcd.io/v1${flux}/kustomizations/${target.kustomization}`);
    if (!matchesGitHubSource(source.spec?.url, repo) || source.spec?.ref?.branch !== branch || release.spec?.sourceRef?.kind !== 'GitRepository' ||
      release.spec.sourceRef.name !== target.source || (release.spec.sourceRef.namespace ?? target.fluxNamespace) !== target.fluxNamespace) throw new Error('Flux source does not match the merged repository and branch');
    const applied = release.status?.lastAppliedRevision;
    const appliedSha = typeof applied === 'string' ? applied.match(/(?:^|@sha1:)([a-f0-9]{40})$/)?.[1] : undefined;
    const ready = release.status?.conditions?.some(condition => condition.type === 'Ready' && condition.status === 'True' && condition.observedGeneration === release.metadata.generation);
    if (!ready || !appliedSha || (appliedSha !== merge.sha && gh<{ status: string }>(cwd, `repos/${repo}/compare/${merge.sha}...${appliedSha}`).status !== 'ahead')) return report;
    const inventory = release.status?.inventory?.entries;
    if (!Array.isArray(inventory) || !inventory.some(entry => entry.id === `${target.namespace}_${target.name}_apps_Deployment`)) throw new Error('Target is absent from the Flux inventory');
    report.flux = { status: 'applied', revision: applied, sourceRevision: source.status?.artifact?.revision };
    phase = 'workload';
    const workload = await kube<Kube>(`/apis/apps/v1${ns}/deployments/${target.name}`);
    const container = workload.spec?.template?.spec?.containers?.find(item => item.name === target.container);
    if (container?.image !== artifact.image) throw new Error('Flux workload does not declare the expected immutable image');
    const selector = workload.spec?.selector?.matchLabels ?? {};
    if (!Object.keys(selector).length) throw new Error('Workload has no usable Pod selector');
    const query = `?labelSelector=${encodeURIComponent(Object.entries(selector).map(([key, value]) => `${key}=${value}`).join(','))}`;
    const replicas = (await kube<{ items: Kube[] }>(`/apis/apps/v1${ns}/replicasets${query}`)).items.filter(item => owned(item, workload));
    const pods = (await kube<{ items: Kube[] }>(`/api/v1${ns}/pods${query}`)).items.filter(item => !item.metadata.deletionTimestamp && replicas.some(parent => owned(item, parent)));
    const healthy = pods.filter(pod => {
      const status = pod.status?.containerStatuses?.find(item => item.name === target.container);
      const imageID = status?.imageID?.match(/sha256:[a-f0-9]{64}$/)?.[0];
      return imageID !== undefined && [artifact.platformDigest, artifact.configDigest, artifact.image.split('@')[1]].includes(imageID) &&
        status?.ready && pod.status?.conditions?.some(item => item.type === 'Ready' && item.status === 'True');
    });
    const status = workload.status ?? {};
    const desired = workload.spec?.replicas ?? 1;
    const complete = status.observedGeneration === workload.metadata.generation && desired > 0 && healthy.length === desired &&
      pods.length === desired && status.updatedReplicas === desired && status.availableReplicas === desired;
    if (!complete || healthy.length === 0) {
      const events = await kube<{ items: Kube[] }>(`/api/v1${ns}/events?fieldSelector=${encodeURIComponent(`involvedObject.uid=${workload.metadata.uid}`)}`);
      report.workload = { status: 'pending', events: events.items.map(event => event.metadata.name).slice(-10) };
      return report;
    }
    report.workload = { status: 'ready', image: artifact.image, pods: healthy.map(item => ({ uid: item.metadata.uid, name: item.metadata.name })) };
    phase = 'access';
    if (target.service) {
      const service = await kube<Kube>(`/api/v1${ns}/services/${target.service}`);
      report.access = { ...report.access, service: `${service.metadata.name}.${target.namespace}.svc`, ports: service.spec?.ports?.map(port => port.port) };
    }
    if (!target.address || !target.expectedVersion) return report;
    const address = new URL(target.address);
    if (!['https:', 'http:'].includes(address.protocol) || address.username || address.password || !process.env.CLUSTER_OPS_PROBE_ORIGINS?.split(',').includes(address.origin)) return report;
    try {
      const result = await fetch(address, { method: 'GET', signal: timeout(), redirect: 'error' });
      const version = (await result.text()).trim();
      report.access = { ...report.access, status: result.ok && version === target.expectedVersion ? 'verified' : 'unexpected-response', http: result.status,
        ...(version === target.expectedVersion && { version }) };
    } catch { report.access.reason = 'HTTP probe failed from the worker network'; }
    return report;
  } catch (error) {
    const reason = error instanceof Error ? error.message : 'Evidence read failed';
    report[phase] = { ...report[phase], status: 'unverified', reason };
    return report;
  }
}
