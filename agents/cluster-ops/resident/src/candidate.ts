import { canonical, bindAccess, changedWorkloads, renderTree, requireEnvironmentChanges, requireStateless, workload } from './render';
import { verifyArtifact, type Artifact, type VerifiedArtifact } from './release';
import { deploymentEvidence, type Rollout } from './rollout';
import type { DeploymentPR } from './deploy';
import { git } from './worktree';

export interface ApprovedRelease { artifact: VerifiedArtifact; target: Rollout; environment: string; summary: string }
export interface DeploymentReview {
  operation: 'proposal' | 'merge'; local: string; base: string; tree: string; patch: string;
  release?: ApprovedRelease; ciService?: string;
}

export async function reviewRelease(cwd: string, environment: string, base: string, docs: Record<string, unknown>[], artifact: Artifact, target: Rollout): Promise<ApprovedRelease> {
  const selected = workload(docs, target, artifact.image);
  const previous = renderTree(cwd, base, 'apps');
  requireEnvironmentChanges(previous, docs, environment);
  const changes = changedWorkloads(previous, docs);
  if (changes.length !== 1 || changes[0] !== selected.workload) throw new Error('Expected exactly the intended Deployment change');
  requireStateless(selected.pod);
  const access = bindAccess(docs, selected.workload, target);
  const verified = await verifyArtifact(cwd, artifact);
  return { artifact: verified, target, environment, summary:
    `Environment ${environment}\nDeployment ${target.namespace}/${target.name} (${target.container})\nImage ${verified.image}\n` +
    `Internal ingress ${access.endpoints.map(endpoint => endpoint.origin).join(', ') || 'none'}\nServices ${access.services.join(', ') || 'none'}\n` +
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
