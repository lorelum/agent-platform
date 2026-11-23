import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { request as httpsRequest } from 'node:https';
import { gh, oid, pages, repoName, resourceName, run } from './command';

export interface Artifact { repo: string; sha: string; run: number; tag: string; image: string }
export interface VerifiedArtifact {
  image: string;
  source: string;
  run: string;
  releaseTag: string;
  platformDigest: string;
  configDigest: string;
}
interface ReleaseRun {
  head_sha: string;
  head_branch: string;
  event: string;
  status: string;
  conclusion: string | null;
  html_url: string;
  repository: { full_name: string; default_branch: string };
}

interface ReleaseJob {
  name: string;
  conclusion: string | null;
  steps?: { name: string; conclusion: string | null }[];
}

export function requireSuccessfulReleaseRun(artifact: Pick<Artifact, 'repo' | 'sha'>, workflow: ReleaseRun) {
  if (workflow.head_sha !== artifact.sha || workflow.event !== 'push' ||
      !workflow.head_branch || workflow.head_branch !== workflow.repository.default_branch ||
      workflow.repository.full_name.toLowerCase() !== artifact.repo.toLowerCase()) {
    throw new Error('Release run does not belong to the requested source commit on the publishing branch');
  }
  if (workflow.status !== 'completed') throw new Error(`Release run ${workflow.status}: ${workflow.html_url}`);
  if (workflow.conclusion !== 'success') throw new Error(`Release run ${workflow.conclusion}: ${workflow.html_url}`);
}

export function requirePublishJob(jobs: ReleaseJob[]) {
  const published = jobs.some(job => job.conclusion === 'success' && (
    /^publish$/i.test(job.name) || job.steps?.some(step =>
      step.conclusion === 'success' && /^(Publish immutable reference|Publish image reference)$/.test(step.name))
  ));
  if (!published) throw new Error('The successful run has no recorded successful publish step');
}
const digest = /^sha256:[a-f0-9]{64}$/;
const imagePattern = /^(ghcr\.io\/[a-z0-9][a-z0-9._/-]+)@(sha256:[a-f0-9]{64})$/;
const timeout = () => AbortSignal.timeout(15_000);
const hash = (data: Uint8Array) => `sha256:${createHash('sha256').update(data).digest('hex')}`;

async function get(url: string, options: RequestInit = {}) {
  const response = await fetch(url, { signal: timeout(), redirect: 'error', ...options });
  if (!response.ok) throw new Error(`Evidence endpoint returned HTTP ${response.status}`);
  return response;
}

export function releaseRuns(cwd: string, repo: string, sha: string) {
  if (!repoName.test(repo) || !oid.test(sha)) throw new Error('Expected source repository and exact SHA');
  const query = `repos/${repo}/actions/runs?head_sha=${sha}&event=push&per_page=30`;
  const { workflow_runs } = gh<{ workflow_runs: (ReleaseRun & { id: number; name: string; run_started_at: string })[] }>(cwd, query);
  return workflow_runs.filter(run => run.head_sha === sha && run.event === 'push' &&
    run.head_branch === run.repository.default_branch && run.repository.full_name.toLowerCase() === repo.toLowerCase()).map(run => ({
      id: run.id, name: run.name, status: run.status, conclusion: run.conclusion, url: run.html_url,
      templateTag: `${run.run_started_at.slice(0, 10).replaceAll('-', '')}-${sha.slice(0, 8)}`,
    }));
}

async function registryAccess(cwd: string, packagePath: string) {
  const tokenURL = `https://ghcr.io/token?service=ghcr.io&scope=${encodeURIComponent(`repository:${packagePath}:pull`)}`;
  let tokenResponse;
  try { tokenResponse = await get(tokenURL); } catch {
    const ghToken = run('gh', ['auth', 'token'], cwd).trim();
    const user = gh<{ login: string }>(cwd, 'user').login;
    tokenResponse = await get(tokenURL, { headers: { Authorization: `Basic ${Buffer.from(`${user}:${ghToken}`).toString('base64')}` } });
  }
  const { token } = await tokenResponse.json() as { token: string };
  return { Authorization: `Bearer ${token}`, Accept: 'application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json' };
}

export async function resolveReleaseImage(cwd: string, image: string, tag: string) {
  const repository = /^ghcr\.io\/([a-z0-9][a-z0-9._/-]+)$/.exec(image);
  if (!repository || !/^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$/.test(tag)) throw new Error('Expected a GHCR repository and OCI tag');
  const headers = await registryAccess(cwd, repository[1]);
  const response = await get(`https://ghcr.io/v2/${repository[1]}/manifests/${tag}`, { headers });
  return `${image}@${hash(new Uint8Array(await response.arrayBuffer()))}`;
}

export async function verifyArtifact(cwd: string, artifact: Artifact): Promise<VerifiedArtifact> {
  const image = imagePattern.exec(artifact.image);
  if (!image || !oid.test(artifact.sha) || !repoName.test(artifact.repo) || !Number.isSafeInteger(artifact.run) || artifact.run < 1) throw new Error('Expected repository, source SHA, Actions run ID, and GHCR digest');
  if (![artifact.sha, `sha-${artifact.sha}`, `sha-${artifact.sha.slice(0, 8)}`].includes(artifact.tag) &&
      !new RegExp(`^\\d{8}-${artifact.sha.slice(0, 8)}$`).test(artifact.tag)) throw new Error('Release tag is not tied to the source SHA');
  const prefix = `repos/${artifact.repo}/actions/runs/${artifact.run}`;
  const workflow = gh<ReleaseRun>(cwd, prefix);
  requireSuccessfulReleaseRun(artifact, workflow);
  const jobs = pages<{ jobs: ReleaseJob[] }>(cwd, `${prefix}/jobs`).flatMap(page => page.jobs);
  requirePublishJob(jobs);
  const packagePath = image[1].slice('ghcr.io/'.length);
  // The organization template names the package after the service, not necessarily the repository.
  if (packagePath.split('/')[0] !== artifact.repo.split('/')[0].toLowerCase()) throw new Error('Image registry owner does not match the source repository');
  const headers = await registryAccess(cwd, packagePath);
  const registry = `https://ghcr.io/v2/${packagePath}`;
  async function manifest(ref: string, expected: string) {
    const bytes = new Uint8Array(await (await get(`${registry}/manifests/${ref}`, { headers })).arrayBuffer());
    if (hash(bytes) !== expected) throw new Error('Registry release digest mismatch');
    return JSON.parse(new TextDecoder().decode(bytes)) as { config?: { digest: string }; manifests?: { digest: string; platform?: { os: string; architecture: string } }[] };
  }
  let manifestData = await manifest(artifact.tag, image[2]);
  const platform = manifestData.manifests?.filter(entry => entry.platform?.os === 'linux' && entry.platform.architecture === 'amd64');
  if (platform && (platform.length !== 1 || !digest.test(platform[0].digest))) throw new Error('Release needs a unique linux/amd64 manifest');
  const platformDigest = platform?.[0].digest ?? image[2];
  if (platform) manifestData = await manifest(platformDigest, platformDigest);
  const blob = manifestData.config?.digest;
  if (!blob || !digest.test(blob)) throw new Error('OCI config digest unavailable');
  // Registry blobs can redirect to signed storage URLs. Fetch strips credentials on cross-origin redirects.
  const bytes = new Uint8Array(await (await get(`${registry}/blobs/${blob}`, { headers, redirect: 'follow' })).arrayBuffer());
  if (hash(bytes) !== blob) throw new Error('OCI config digest mismatch');
  const { config } = JSON.parse(new TextDecoder().decode(bytes));
  const labels = config?.Labels;
  if (labels?.['org.opencontainers.image.revision'] !== artifact.sha || labels['org.opencontainers.image.source']?.toLowerCase() !== `https://github.com/${artifact.repo.toLowerCase()}`) {
    throw new Error('Image provenance labels do not match repository and commit');
  }
  return { image: artifact.image, source: artifact.sha, run: workflow.html_url, releaseTag: artifact.tag, platformDigest, configDigest: blob };
}

export interface Rollout {
  fluxNamespace: string; source: string; kustomization: string;
  namespace: string; kind: 'Deployment' | 'StatefulSet' | 'DaemonSet' | 'Job'; name: string; container: string;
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
    containerStatuses?: { name: string; imageID?: string; ready: boolean; state?: { terminated?: { exitCode: number } } }[];
    observedGeneration?: number; desiredNumberScheduled?: number; updatedNumberScheduled?: number; numberAvailable?: number;
    updatedReplicas?: number; availableReplicas?: number; readyReplicas?: number;
  };
};

function owned(node: Kube, parent: Kube) {
  return node.metadata.ownerReferences?.some(ref => ref.controller && ref.uid === parent.metadata.uid);
}

export async function deploymentEvidence(cwd: string, repo: string, branch: string, merge: { sha: string; url: string }, artifact: VerifiedArtifact, target: Rollout) {
  for (const name of [target.fluxNamespace, target.source, target.kustomization, target.namespace, target.name, target.container, ...(target.service ? [target.service] : [])]) {
    if (!resourceName.test(name)) throw new Error('Invalid target resource name');
  }
  const root = process.env.CLUSTER_OPS_SA_DIR || '/var/run/cluster-ops/kube';
  const token = readFileSync(`${root}/token`, 'utf8').trim();
  const ca = readFileSync(`${root}/ca.crt`);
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
  const report = { github: merge, flux: { status: 'pending' } as object, workload: { status: 'pending' } as object,
    access: { status: target.address ? 'reachability-unverified' : 'no-ingress', address: target.address } as object };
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
    if (!Array.isArray(inventory) || !inventory.some(entry => entry.id === `${target.namespace}_${target.name}_${target.kind === 'Job' ? 'batch' : 'apps'}_${target.kind}`)) throw new Error('Target is absent from the Flux inventory');
    report.flux = { status: 'applied', revision: applied, sourceRevision: source.status?.artifact?.revision };
    const plural = { Deployment: 'deployments', StatefulSet: 'statefulsets', DaemonSet: 'daemonsets', Job: 'jobs' }[target.kind];
    const workload = await kube<Kube>(`/apis/${target.kind === 'Job' ? 'batch' : 'apps'}/v1${ns}/${plural}/${target.name}`);
    const container = workload.spec?.template?.spec?.containers?.find(item => item.name === target.container);
    if (container?.image !== artifact.image) throw new Error('Flux workload does not declare the expected immutable image');
    const selector = workload.spec?.selector?.matchLabels ?? {};
    if (!Object.keys(selector).length) throw new Error('Workload has no usable Pod selector');
    const query = `?labelSelector=${encodeURIComponent(Object.entries(selector).map(([key, value]) => `${key}=${value}`).join(','))}`;
    const replicas = target.kind === 'Deployment' ? (await kube<{ items: Kube[] }>(`/apis/apps/v1${ns}/replicasets${query}`)).items.filter(item => owned(item, workload)) : [workload];
    const pods = (await kube<{ items: Kube[] }>(`/api/v1${ns}/pods${query}`)).items.filter(item => !item.metadata.deletionTimestamp && replicas.some(parent => owned(item, parent)));
    const healthy = pods.filter(pod => {
      const status = pod.status?.containerStatuses?.find(item => item.name === target.container);
      const imageID = status?.imageID?.match(/sha256:[a-f0-9]{64}$/)?.[0];
      return imageID !== undefined && [artifact.platformDigest, artifact.configDigest, artifact.image.split('@')[1]].includes(imageID) &&
        (target.kind === 'Job' ? status?.state?.terminated?.exitCode === 0 : status?.ready && pod.status?.conditions?.some(item => item.type === 'Ready' && item.status === 'True'));
    });
    const status = workload.status ?? {};
    const desired = target.kind === 'DaemonSet' ? status.desiredNumberScheduled : workload.spec?.replicas ?? 1;
    const complete = target.kind === 'Job' ? status.conditions?.some(item => item.type === 'Complete' && item.status === 'True') :
      status.observedGeneration === workload.metadata.generation && desired !== undefined && desired > 0 && healthy.length === desired && pods.length === desired &&
      (target.kind === 'DaemonSet' ? status.updatedNumberScheduled === desired && status.numberAvailable === desired :
        status.updatedReplicas === desired && (target.kind === 'Deployment' ? status.availableReplicas : status.readyReplicas) === desired);
    if (!complete || healthy.length === 0) {
      const events = await kube<{ items: Kube[] }>(`/api/v1${ns}/events?fieldSelector=${encodeURIComponent(`involvedObject.uid=${workload.metadata.uid}`)}`);
      report.workload = { status: 'pending', events: events.items.map(event => event.metadata.name).slice(-10) };
      return report;
    }
    report.workload = { status: target.kind === 'Job' ? 'completed' : 'ready', image: artifact.image, pods: healthy.map(item => ({ uid: item.metadata.uid, name: item.metadata.name })) };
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
    } catch { /* Configured address and rollout remain distinct from access evidence. */ }
    return report;
  } catch (error) {
    const reason = error instanceof Error ? error.message : 'Evidence read failed';
    if ('pods' in report.workload) report.access = { ...report.access, reason };
    else if ('revision' in report.flux) report.workload = { status: 'unverified', reason };
    else report.flux = { status: 'unverified', reason };
    return report;
  }
}
