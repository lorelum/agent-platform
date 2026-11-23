import { Database } from 'bun:sqlite';
import { setImmediate } from 'node:timers/promises';
import { gh, oid, repoName } from './command';
import { findPull, gate, merge, mergeState, openPull, pull, repositoryInfo, type Pull, type Target } from './github';
import { diff, git, head, parents, recordCommit, remoteHead, repository, snapshot, taskBranch } from './worktree';

export type Confirm = (summary: string, patch: string) => Promise<boolean>;
export type Proposal = { title: string; body: string; impact: string };

export class DeploymentPR {
  constructor(readonly cwd: string) {}

  target(): Target {
    const repo = repository(this.cwd);
    const allow = (process.env.CLUSTER_OPS_WRITE_REPOS ?? '').toLowerCase().split(',');
    if (!allow.includes(repo.toLowerCase())) throw new Error('This repository is outside the worker write scope');
    const info = repositoryInfo(this.cwd, repo);
    const mappings = (process.env.CLUSTER_OPS_PUSH_FORKS ?? '').toLowerCase().split(',');
    const configured = mappings.filter(pair => pair.startsWith(`${repo.toLowerCase()}=`));
    if (configured.length > 1) throw new Error('Multiple push forks configured for this repository');
    const fork = configured[0]?.split('=')[1] ??
      git(this.cwd, ['config', '--local', '--get', 'cluster-ops.pushRepo'], { allow: [1] }).trim();
    if (configured.length && !repoName.test(fork)) throw new Error('Invalid configured push fork');
    const push = fork ? repositoryInfo(this.cwd, fork) : info;
    if (configured.length && (push.id === info.id || push.parent?.id !== info.id)) throw new Error('Configured push repository is not a fork of the target');
    if (!repoName.test(push.full_name) || !allow.includes(push.full_name.toLowerCase())) throw new Error('The push repository is outside the worker write scope');
    return { repo: info.full_name, repoId: info.id, pushRepo: push.full_name, pushRepoId: push.id, base: info.default_branch };
  }

  async write<T>(fn: () => Promise<T>): Promise<T> {
    const lock = git(this.cwd, ['rev-parse', '--path-format=absolute', '--git-path', 'cluster-ops-write.sqlite']).trim();
    const db = new Database(lock);
    try {
      // Only one writer may reconcile and mutate a task at a time. An OS close
      // releases this transaction, including after a killed session.
      db.exec('BEGIN IMMEDIATE');
      return await fn();
    } finally {
      db.close();
    }
  }

  recover(target = this.target(), branch = taskBranch(this.cwd)) {
    const local = head(this.cwd);
    const pushed = remoteHead(this.cwd, target.pushRepo, branch);
    const pr = findPull(this.cwd, target, branch);
    if (pushed && pushed !== local) throw new Error('Local and remote task commits differ. Inspect the task branch before continuing.');
    if (pr) this.assertPull(target, branch, local, pr);
    return { local, pushed, pr };
  }

  assertPull(target: Target, branch: string, commit: string, pr: Pull) {
    if (pr.base.repo.id !== target.repoId || pr.base.ref !== target.base ||
        pr.head.repo?.id !== target.pushRepoId || pr.head.ref !== branch || pr.head.sha !== commit) {
      throw new Error('The existing PR does not match this task repository, base, head repository, and commit');
    }
  }

  proposal(target = this.target()) {
    const branch = taskBranch(this.cwd);
    const state = this.recover(target, branch);
    if (state.pr) return { ...state, branch };
    const base = remoteHead(this.cwd, target.repo, target.base);
    if (!base) throw new Error('The target branch no longer exists');
    const candidate = snapshot(this.cwd, base);
    if (!candidate.patch) throw new Error('The task has no changes to propose');
    if (state.local !== base && (parents(this.cwd, state.local).join() !== base ||
        git(this.cwd, ['rev-parse', `${state.local}^{tree}`]).trim() !== candidate.tree)) {
      throw new Error('Existing task history or worktree changed. Reprepare a single candidate against the current base and review it.');
    }
    return { ...state, branch, base, ...candidate };
  }

  async propose(spec: Proposal, confirm: Confirm, signal?: AbortSignal,
    expected?: { base: string; tree: string; local: string; recordApproval?: () => void }) {
    const target = this.target();
    const reviewed = this.proposal(target);
    if (reviewed.pr) return reviewed.pr;
    const { base, branch, patch, tree } = reviewed;
    if (!base || !patch || !tree) throw new Error('Proposal snapshot unavailable');
    if (expected && (base !== expected.base || tree !== expected.tree || reviewed.local !== expected.local)) {
      throw new Error('Proposal changed since review. Review and confirm the new candidate.');
    }
    if (!await confirm(`Create PR ${target.repo}:${target.base}\n${spec.title}\n${spec.impact}\n${spec.body}\nBase ${base}\nCandidate tree ${tree}`, patch)) return { state: 'cancelled' };
    return this.write(async () => {
      signal?.throwIfAborted();
      const currentTarget = this.target();
      if (JSON.stringify(currentTarget) !== JSON.stringify(target)) throw new Error('Proposal repository or target changed after review');
      const now = this.proposal(currentTarget);
      if (now.pr) return now.pr;
      if (now.base !== base || now.branch !== branch || now.tree !== tree || now.local !== reviewed.local) {
        throw new Error('Proposal changed after review. Review and confirm the new changes.');
      }
      await setImmediate();
      signal?.throwIfAborted();
      expected?.recordApproval?.();
      const sha = now.local === base ? recordCommit(this.cwd, branch, base, tree, spec.title) : now.local;
      const ref = `refs/heads/${branch}`;
      if (!now.pushed) {
        await setImmediate();
        signal?.throwIfAborted();
        try {
          git(this.cwd, ['push', `--force-with-lease=${ref}:`, `https://github.com/${target.pushRepo}.git`, `${sha}:${ref}`]);
        } catch {
          if (remoteHead(this.cwd, target.pushRepo, branch) !== sha) throw new Error('Push outcome unresolved. Resume to check the task ref before any write.');
        }
      }
      const afterPush = this.recover(target, branch);
      if (afterPush.pr) return afterPush.pr;
      if (afterPush.pushed !== sha || remoteHead(this.cwd, target.repo, target.base) !== base || snapshot(this.cwd, base).tree !== tree) {
        throw new Error('Proposal changed before PR creation. Review and confirm again.');
      }
      await setImmediate();
      signal?.throwIfAborted();
      try { openPull(this.cwd, target, branch, spec.title, spec.body); } catch { /* GitHub may have written before the response failed. */ }
      const pr = this.recover(target, branch).pr;
      if (!pr) throw new Error('PR creation outcome unresolved. Resume to check the task branch before any write.');
      return pr;
    });
  }

  async merge(impact: string, confirm: Confirm, signal?: AbortSignal) {
    const target = this.target();
    const { pr, local } = this.recover(target);
    if (!pr) throw new Error('No task PR exists');
    if (pr.merged) return this.mergedCommit(target, pr);
    if (pr.state !== 'open') return { state: 'closed', url: pr.html_url };
    let state;
    try { state = mergeState(this.cwd, target.repo, pr.number); } catch {
      return { state: 'handoff', url: pr.html_url, reason: 'Could not read GitHub merge and queue state.' };
    }
    if (state.isInMergeQueue) return { state: 'queued', url: pr.html_url };
    const reason = gate(this.cwd, target);
    if (reason || state.isMergeQueueEnabled || state.autoMergeRequest) return { state: 'handoff', url: pr.html_url, reason: reason ?? 'Queue or auto-merge is enabled.' };
    const base = remoteHead(this.cwd, target.repo, target.base);
    if (!base || pr.base.sha !== base || state.baseRefOid !== base || state.baseRefName !== target.base || state.headRefOid !== local || parents(this.cwd, local).join() !== base) {
      return { state: 'changed', reason: 'Base or head changed. Prepare and review the new candidate.' };
    }
    const check = state.commits.nodes[0]?.commit;
    if (pr.draft || state.mergeable !== 'MERGEABLE' || state.mergeStateStatus !== 'CLEAN' || check?.oid !== local || check.statusCheckRollup?.state !== 'SUCCESS') {
      return { state: 'checks-pending-or-blocked', url: pr.html_url };
    }
    const patch = diff(this.cwd, base, local);
    if (!patch || !await confirm(`Squash merge ${pr.html_url}\n${impact}\nHead ${local}\nBase ${target.base} ${base}`, patch)) return { state: 'cancelled' };
    return this.write(async () => {
      signal?.throwIfAborted();
      const current = this.recover(target).pr;
      if (current?.merged) return this.mergedCommit(target, current);
      if (!current || current.number !== pr.number || current.state !== 'open' || current.base.sha !== base || current.draft ||
          remoteHead(this.cwd, target.repo, target.base) !== base || gate(this.cwd, target)) {
        return { state: 'changed', reason: 'PR or branch rules changed. Review and confirm again.' };
      }
      await setImmediate();
      signal?.throwIfAborted();
      try { merge(this.cwd, target.repo, pr.number, local); } catch { /* Reconcile before making another write. */ }
      const landed = pull(this.cwd, target.repo, pr.number);
      if (landed.merged) return this.mergedCommit(target, landed, { base, head: local });
      if (mergeState(this.cwd, target.repo, pr.number).isInMergeQueue) return { state: 'queued', url: pr.html_url };
      return { state: 'unmerged', url: pr.html_url, reason: 'Merge did not land. Recheck the PR and review and confirm before trying again.' };
    });
  }

  mergedCommit(target: Target, pr: Pull, expected?: { base: string; head: string }) {
    const sha = pr.merge_commit_sha;
    if (!pr.merged || !pr.merged_at || !sha || !oid.test(sha) || pr.base.ref !== target.base || pr.base.repo.id !== target.repoId) {
      throw new Error('GitHub did not establish a merge into the intended target');
    }
    const tip = remoteHead(this.cwd, target.repo, target.base);
    if (!tip) throw new Error('Merged target branch unavailable');
    const result = gh<{ status: string }>(this.cwd, `repos/${target.repo}/compare/${sha}...${tip}`);
    if (!['identical', 'ahead'].includes(result.status)) throw new Error('Merged commit is not reachable from the target branch');
    if (expected) {
      const commit = gh<{ parents: { sha: string }[]; commit: { tree: { sha: string } } }>(this.cwd, `repos/${target.repo}/commits/${sha}`);
      if (commit.parents.map(parent => parent.sha).join() !== expected.base || commit.commit.tree.sha !== git(this.cwd, ['rev-parse', `${expected.head}^{tree}`]).trim()) {
        throw new Error('GitHub returned a merge outside the approved base or tree');
      }
    }
    return { state: 'merged', url: pr.html_url, sha, ...(pr.merged_by?.login && { mergedBy: pr.merged_by.login }) } as const;
  }
}
