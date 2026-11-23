import { createHash } from 'node:crypto';
import { gh, oid, pages, repoName, run } from './command';
import { repositoryInfo } from './github';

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
  repository: { full_name: string };
}

interface ReleaseJob {
  name: string;
  conclusion: string | null;
  steps?: { name: string; conclusion: string | null }[];
}

export function requireSuccessfulReleaseRun(artifact: Pick<Artifact, 'repo' | 'sha'>, workflow: ReleaseRun, branch: string) {
  if (workflow.head_sha !== artifact.sha || workflow.event !== 'push' ||
      !branch || workflow.head_branch !== branch ||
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
  const branch = repositoryInfo(cwd, repo).default_branch;
  const query = `repos/${repo}/actions/runs?head_sha=${sha}&event=push&per_page=30`;
  const { workflow_runs } = gh<{ workflow_runs: (ReleaseRun & { id: number; name: string })[] }>(cwd, query);
  return workflow_runs.filter(run => run.head_sha === sha && run.event === 'push' &&
    branch && run.head_branch === branch && run.repository.full_name.toLowerCase() === repo.toLowerCase()).map(run => ({
      id: run.id, name: run.name, sha: run.head_sha, status: run.status, conclusion: run.conclusion, url: run.html_url,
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

export async function publishedTags(cwd: string, image: string, sha: string) {
  const repository = /^ghcr\.io\/([a-z0-9][a-z0-9._/-]+)$/.exec(image);
  if (!repository || !oid.test(sha)) throw new Error('Expected a GHCR package and full source SHA');
  const headers = await registryAccess(cwd, repository[1]);
  const url = new URL(`https://ghcr.io/v2/${repository[1]}/tags/list?n=100`);
  const tags: string[] = [];
  for (let page = 0; page < 20; page++) {
    const response = await get(url.href, { headers });
    const record = await response.json() as { tags?: string[] | null };
    tags.push(...(record.tags ?? []).filter(tag => tag === sha || tag === `sha-${sha}` ||
      tag === `sha-${sha.slice(0, 8)}` || new RegExp(`^\\d{8}-${sha.slice(0, 8)}$`).test(tag)));
    const next = /<([^>]+)>;\s*rel="next"/.exec(response.headers.get('link') ?? '')?.[1];
    if (!next) return tags;
    const location = new URL(next, url);
    if (location.origin !== url.origin || location.pathname !== url.pathname) throw new Error('Unexpected registry pagination target');
    url.search = location.search;
  }
  throw new Error('Registry tag listing exceeded the discovery limit');
}

export async function verifyArtifact(cwd: string, artifact: Artifact): Promise<VerifiedArtifact> {
  const image = imagePattern.exec(artifact.image);
  if (!image || !oid.test(artifact.sha) || !repoName.test(artifact.repo) || !Number.isSafeInteger(artifact.run) || artifact.run < 1) throw new Error('Expected repository, source SHA, Actions run ID, and GHCR digest');
  if (![artifact.sha, `sha-${artifact.sha}`, `sha-${artifact.sha.slice(0, 8)}`].includes(artifact.tag) &&
      !new RegExp(`^\\d{8}-${artifact.sha.slice(0, 8)}$`).test(artifact.tag)) throw new Error('Release tag is not tied to the source SHA');
  const prefix = `repos/${artifact.repo}/actions/runs/${artifact.run}`;
  const workflow = gh<ReleaseRun>(cwd, prefix);
  requireSuccessfulReleaseRun(artifact, workflow, repositoryInfo(cwd, artifact.repo).default_branch);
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

