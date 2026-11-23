import { createHash } from 'node:crypto';
import { lstatSync, mkdirSync, mkdtempSync, renameSync, rmSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { gh, oid, repoName } from './command';
import { file, repositoryInfo } from './github';
import { git, repository, taskBranch } from './worktree';

export function deploymentContext(cwd: string, environment: string) {
  if (!/^[a-z0-9][a-z0-9-]{0,62}$/.test(environment)) throw new Error('Expected a deployment environment name');
  if (!(process.env.CLUSTER_OPS_ENVIRONMENTS ?? '').split(',').includes(environment)) {
    throw new Error('The target environment is outside this worker’s authorized deployment scope');
  }
  const gitops = process.env.CLUSTER_OPS_GITOPS_REPO ?? '';
  if (!repoName.test(gitops)) throw new Error('No trusted GitOps repository is configured');
  const { sha } = gh<{ sha: string }>(cwd, `repos/${gitops}/commits/HEAD`);
  if (!oid.test(sha)) throw new Error('GitOps revision unavailable');
  const path = `apps/${environment}`;
  const docs = file(cwd, gitops, sha, 'apps/kustomization.yaml');
  const root = Bun.YAML.parse(docs);
  if (!root || typeof root !== 'object' || !('resources' in root) || !Array.isArray(root.resources) ||
      !root.resources.some(entry => entry === environment || entry === `./${environment}`)) {
    throw new Error('The GitOps application root does not reference that environment');
  }
  let project: string | undefined;
  try { project = repository(cwd); } catch { /* The user may have named the project instead. */ }
  return { project, gitops, sha, environment, path, environmentConfig: file(cwd, gitops, sha, `${path}/kustomization.yaml`) };
}

export function openTask(anchor: string, repo: string, environment: string, session: string) {
  if (!repoName.test(repo) || !/^[a-z0-9][a-z0-9-]{0,62}$/.test(environment)) throw new Error('Expected a repository and environment');
  const allowed = (process.env.CLUSTER_OPS_WRITE_REPOS ?? '').toLowerCase().split(',');
  if (!allowed.includes(repo.toLowerCase())) throw new Error('This repository is outside the worker write scope');
  const info = repositoryInfo(anchor, repo);
  if (info.full_name.toLowerCase() !== repo.toLowerCase()) throw new Error('GitHub returned a different repository');
  const key = createHash('sha256').update(JSON.stringify([anchor, info.id, environment, session])).digest('hex').slice(0, 24);
  const branch = `cluster-ops/${key}`;
  const parent = join(process.env.CLUSTER_OPS_WORKSPACE_ROOT || dirname(anchor), '.cluster-ops-tasks');
  mkdirSync(parent, { recursive: true, mode: 0o700 });
  if (!lstatSync(parent).isDirectory()) throw new Error('Task parent must be a real directory');
  const path = join(parent, key);
  if (!lstatSync(path, { throwIfNoEntry: false })) {
    const temp = mkdtempSync(join(parent, 'prepare-'));
    try {
      git(temp, ['clone', '--no-tags', '--single-branch', '--branch', info.default_branch, '--', `https://github.com/${info.full_name}.git`, '.']);
      git(temp, ['switch', '-c', branch]);
      renameSync(temp, path);
    } finally { rmSync(temp, { recursive: true, force: true }); }
  }
  if (!lstatSync(path).isDirectory() || repository(path).toLowerCase() !== repo.toLowerCase() || taskBranch(path) !== branch) {
    throw new Error('Task checkout does not match the selected repository and session');
  }
  return path;
}
