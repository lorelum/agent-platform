import { gh, oid, pages, repoName } from './command';

export interface Pull {
  number: number;
  html_url: string;
  state: 'open' | 'closed';
  draft: boolean;
  merged?: boolean;
  merged_at: string | null;
  merged_by?: { login: string } | null;
  merge_commit_sha: string | null;
  head: { ref: string; sha: string; repo: { id: number; full_name: string } | null };
  base: { ref: string; sha: string; repo: { id: number; full_name: string } };
}

interface Rule { type: string; ruleset_id: number; parameters?: { strict_required_status_checks_policy?: boolean; required_status_checks?: { context: string; integration_id?: number }[] } }
interface Ruleset {
  id: number;
  target: string;
  enforcement: string;
  current_user_can_bypass?: string;
  bypass_actors?: unknown[];
  conditions?: { ref_name?: { include: string[]; exclude: string[] } };
  rules: Rule[];
}

export interface Target { repo: string; repoId: number; pushRepo: string; pushRepoId: number; base: string }
const path = (repo: string) => `repos/${repo}`;
export const pull = (cwd: string, repo: string, number: number) => gh<Pull>(cwd, `${path(repo)}/pulls/${number}`);
export const repositoryInfo = (cwd: string, repo: string) => gh<{ id: number; full_name: string; default_branch: string; allow_squash_merge?: boolean; parent?: { id: number } }>(cwd, path(repo));

export function file(cwd: string, repo: string, ref: string, path: string) {
  if (!repoName.test(repo) || !oid.test(ref) || !path || path.split('/').some(part => !part || part === '.' || part === '..')) throw new Error('Expected repository, full commit SHA and file path');
  const doc = gh<{ encoding?: string; content?: string; type?: string; size?: number }>(cwd, `repos/${repo}/contents/${path.split('/').map(encodeURIComponent).join('/')}?ref=${ref}`);
  if (doc.type !== 'file' || doc.encoding !== 'base64' || !doc.content || (doc.size ?? Infinity) > 64_000) throw new Error('Expected a small text file');
  return Buffer.from(doc.content, 'base64').toString('utf8');
}

export function findPull(cwd: string, target: Target, branch: string) {
  const owner = target.pushRepo.split('/')[0];
  const list = pages<Pull>(cwd, `${path(target.repo)}/pulls?state=all&head=${encodeURIComponent(`${owner}:${branch}`)}`);
  if (list.length > 1) throw new Error('Multiple PRs use this task branch. Resolve ownership before continuing.');
  return list[0] && pull(cwd, target.repo, list[0].number);
}

export function openPull(cwd: string, target: Target, branch: string, title: string, body: string) {
  const [owner, headRepo] = target.pushRepo.split('/');
  const fork = target.repoId !== target.pushRepoId;
  const head = fork ? `${owner}:${branch}` : branch;
  return gh<Pull>(cwd, `${path(target.repo)}/pulls`, {
    title, body, head, base: target.base,
    ...(fork && owner === target.repo.split('/')[0] ? { head_repo: headRepo } : {}),
  });
}

export function mergeState(cwd: string, repo: string, number: number) {
  const [owner, name] = repo.split('/');
  const result = gh<{ data?: { repository?: { pullRequest?: {
    isMergeQueueEnabled: boolean; isInMergeQueue: boolean; autoMergeRequest: object | null;
    mergeable: string; mergeStateStatus: string; baseRefName: string; baseRefOid: string; headRefOid: string;
    commits: { nodes: { commit: { oid: string; statusCheckRollup: { state: string } | null } }[] };
  } } } }>(cwd, 'graphql', {
    query: `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){pullRequest(number:$number){
      isMergeQueueEnabled isInMergeQueue autoMergeRequest{enabledAt} mergeable mergeStateStatus baseRefName baseRefOid headRefOid
      commits(last:1){nodes{commit{oid statusCheckRollup{state}}}}}}}`,
    variables: { owner, name, number },
  });
  const pr = result.data?.repository?.pullRequest;
  if (!pr || typeof pr.isMergeQueueEnabled !== 'boolean' || typeof pr.isInMergeQueue !== 'boolean') throw new Error('GitHub did not establish the merge state');
  return pr;
}

export function gate(cwd: string, target: Target): string | undefined {
  try {
    if (target.pushRepo === target.repo) return 'Automatic merge needs a separate head fork and an upstream whose only possible base is the reviewed branch.';
    const repo = repositoryInfo(cwd, target.repo);
    if (!repo.allow_squash_merge || repo.default_branch !== target.base) return 'The repository must allow immediate squash merge to its default branch.';
    const active = pages<Rule>(cwd, `${path(target.repo)}/rules/branches/${encodeURIComponent(target.base)}`);
    if (active.some(rule => rule.type === 'merge_queue')) return 'The branch requires a merge queue.';
    const summaries = pages<Ruleset>(cwd, `${path(target.repo)}/rulesets?includes_parents=true`);
    const sets = summaries.filter(rule => rule.target === 'branch' && rule.enforcement === 'active')
      .map(rule => gh<Ruleset>(cwd, `${path(target.repo)}/rulesets/${rule.id}?includes_parents=true`));
    const global = sets.find(rule => rule.current_user_can_bypass === 'never' && rule.bypass_actors?.length === 0 &&
      rule.conditions?.ref_name?.include.join() === '~ALL' && rule.conditions.ref_name.exclude.length === 0 &&
      ['creation', 'deletion', 'non_fast_forward'].every(type => rule.rules.some(candidate => candidate.type === type) &&
        active.some(candidate => candidate.ruleset_id === rule.id && candidate.type === type)));
    if (!global) return 'Cannot establish that another base ref cannot be created or that the base cannot rewind.';
    if (!active.some(rule => rule.type === 'required_status_checks' && rule.parameters?.strict_required_status_checks_policy === true &&
      (rule.parameters.required_status_checks?.length ?? 0) > 0 &&
      sets.some(set => set.id === rule.ruleset_id && set.current_user_can_bypass === 'never'))) {
      return 'No readable, enforced strict required status check for this credential.';
    }
    const branches = pages<{ name: string }>(cwd, `${path(target.repo)}/branches`);
    if (branches.length !== 1 || branches[0].name !== target.base) return 'Concurrent PR retargeting cannot be excluded.';
    return undefined;
  } catch {
    return 'GitHub branch rules or bypass status are unavailable to the current credential. A maintainer must merge.';
  }
}

export function merge(cwd: string, repo: string, number: number, sha: string) {
  if (!oid.test(sha)) throw new Error('Expected a full PR head SHA');
  gh(cwd, `${path(repo)}/pulls/${number}/merge`, { sha, merge_method: 'squash' }, 'PUT');
}
