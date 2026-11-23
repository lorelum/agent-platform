import { canonical, bindAccess, changedWorkloads, renderTree, requireEnvironmentChanges, requireServiceAdditions, requireStateless, workload } from './render';
import { verifyArtifact, type Artifact, type VerifiedArtifact } from './release';
import { deploymentEvidence, type Rollout } from './rollout';
import type { DeploymentPR } from './deploy';
import { git } from './worktree';

export interface ApprovedRelease { artifact: VerifiedArtifact; target: Rollout; environment: string; summary: string }
export interface DeploymentReview {
  operation: 'proposal' | 'merge'; local: string; base: string; tree: string; patch: string;
  release?: ApprovedRelease; ciService?: string;
}

export function deploymentImpact(release: ApprovedRelease, impact: { downtime: string; data: string; ci: string }) {
  return `${release.summary}\nDowntime ${impact.downtime}\nData ${impact.data}\nCI and runner ${impact.ci}`;
}

function validateFirstRelease(cwd: string, environment: string, base: string, docs: Record<string, unknown>[], image: string, target: Rollout) {
  const selected = workload(docs, target, image);
  const previous = renderTree(cwd, base, 'apps');
  const changes = changedWorkloads(previous, docs);
  if (changes.length !== 1 || changes[0] !== selected.workload) throw new Error('Expected exactly the intended Deployment addition');
  requireStateless(selected.pod);
  const access = bindAccess(docs, selected.workload, target);
  const { additions, registration } = requireEnvironmentChanges(previous, docs, environment, access.certificates);
  requireServiceAdditions(additions, selected.workload, selected.pod, access);
  return { ...access, registration };
}

export async function reviewRelease(cwd: string, environment: string, base: string, docs: Record<string, unknown>[], artifact: Artifact, target: Rollout): Promise<ApprovedRelease> {
  const access = validateFirstRelease(cwd, environment, base, docs, artifact.image, target);
  const verified = await verifyArtifact(cwd, artifact);
  return { artifact: verified, target, environment, summary:
    `Environment ${environment}\nDeployment ${target.namespace}/${target.name} (${target.container})\nImage ${verified.image}\n` +
    `Internal ingress ${access.endpoints.map(endpoint => endpoint.origin).join(', ') || 'none'}\nServices ${access.services.join(', ') || 'none'}\n` +
    (access.registration ? `Certificate ${access.registration.namespace}/${access.registration.name} adds DNS name ${access.registration.host}\n` : '') +
    `Probe ${target.address ?? 'unset'}\nExpected version ${target.expectedVersion ?? 'unset'}` };
}

export function saveApprovedRelease(cwd: string, tree: string, release: ApprovedRelease) {
  git(cwd, ['config', '--local', 'cluster-ops.rollout', JSON.stringify({ tree, ...release })]);
}

export function approvedRelease(cwd: string, tree: string) {
  const saved = git(cwd, ['config', '--local', '--get', 'cluster-ops.rollout'], { allow: [1] }).trim();
  const record = saved ? JSON.parse(saved) as { tree: string } & ApprovedRelease : undefined;
  if (!record?.artifact?.configDigest || !record.target || !record.environment || record.tree !== tree) {
    throw new Error('Approved rollout record is unavailable for this PR head');
  }
  return record;
}

export function reviewApprovedMerge(cwd: string, base: string, tree: string) {
  const release = approvedRelease(cwd, tree);
  validateFirstRelease(cwd, release.environment, base, renderTree(cwd, tree, 'apps'), release.artifact.image, release.target);
  return release;
}

export async function observeApprovedRelease(pr: DeploymentPR) {
  const target = pr.target();
  const { pr: current } = pr.recover(target);
  if (!current?.merged) return { github: current ?? { state: 'no-pr' }, flux: { status: 'unverified', reason: 'GitOps PR has not merged' },
    workload: { status: 'unverified' }, access: { status: 'unverified' } };
  const merge = pr.mergedCommit(target, current);
  const cwd = pr.cwd;
  try {
    const approved = approvedRelease(cwd, git(cwd, ['rev-parse', `${current.head.sha}^{tree}`]).trim());
    git(cwd, ['fetch', '--no-tags', 'origin', merge.sha]);
    const docs = renderTree(cwd, merge.sha, 'apps');
    const selected = workload(docs, approved.target, approved.artifact.image);
    const prior = renderTree(cwd, approved.tree, 'apps');
    const before = workload(prior, approved.target, approved.artifact.image);
    if (canonical(selected.workload) !== canonical(before.workload) ||
        canonical(bindAccess(docs, selected.workload, approved.target)) !== canonical(bindAccess(prior, before.workload, approved.target))) {
      throw new Error('Merged workload or access differs from the approved rollout');
    }
    return await deploymentEvidence(cwd, target.repo, target.base, merge, approved.artifact, approved.target);
  } catch (error) {
    return { github: merge, flux: { status: 'unverified', reason: error instanceof Error ? error.message : 'Could not establish approved rollout' },
      workload: { status: 'unverified' }, access: { status: 'unverified' } };
  }
}
