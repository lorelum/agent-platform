import { randomUUID } from 'node:crypto';
import type { CustomTool, ExtensionUIContext } from '../../../omp/resident/node_modules/@oh-my-pi/pi-coding-agent/src/index';
import type { Type } from '../../../omp/resident/node_modules/@oh-my-pi/omptype/src/typebox';
import { gh, oid, repoName } from './command';
import { DeploymentPR } from './deploy';
import { deploymentEvidence, verifyArtifact, type Artifact, type Rollout } from './evidence';
import { git, head, prepare, readSource, repository, snapshot, taskBranch } from './worktree';

const template = 'repos/lorelum/infra-gitops/contents/docs/templates/service-repository/ci.yml';

function file(cwd: string, repo: string, ref: string, path: string) {
  if (!repoName.test(repo) || !oid.test(ref) || !path || path.split('/').some(part => !part || part === '.' || part === '..')) throw new Error('Expected repository, full commit SHA and file path');
  const doc = gh<{ encoding?: string; content?: string; type?: string; size?: number }>(cwd, `repos/${repo}/contents/${path.split('/').map(encodeURIComponent).join('/')}?ref=${ref}`);
  if (doc.type !== 'file' || doc.encoding !== 'base64' || !doc.content || (doc.size ?? Infinity) > 64_000) throw new Error('Expected a small text file');
  return Buffer.from(doc.content, 'base64').toString('utf8');
}

function ciTemplate(cwd: string, service: string) {
  if (!/^[a-z0-9][a-z0-9-]{0,62}$/.test(service)) throw new Error('Invalid service name');
  const doc = gh<{ content: string; encoding: string }>(cwd, template);
  if (doc.encoding !== 'base64') throw new Error('Organization template unavailable');
  return Buffer.from(doc.content, 'base64').toString('utf8').replaceAll('__SERVICE_NAME__', service);
}

function validateDeploymentFiles(cwd: string, base: string, tree: string) {
  const files = git(cwd, ['diff', '--name-only', '-z', base, tree, '--']).split('\0').filter(Boolean);
  if (files.some(path => !/\.ya?ml$/.test(path) || path.toLowerCase().startsWith('.github/'))) {
    throw new Error('GitOps proposals may only change deployment YAML');
  }
  for (const file of files) {
    const contents = git(cwd, ['ls-tree', '--name-only', tree, '--', `:(literal)${file}`]).trim();
    if (!contents) continue; // This manifest was deleted.
    const parsed: unknown = Bun.YAML.parse(git(cwd, ['show', `${tree}:${file}`]));
    const pending = Array.isArray(parsed) ? [...parsed] : [parsed];
    const seen = new Set<object>();
    while (pending.length > 0) {
      const node: unknown = pending.pop();
      if (!node || typeof node !== 'object' || seen.has(node)) continue;
      seen.add(node);
      if ('kind' in node && /^(secret|sealedsecret)$/i.test(String(node.kind))) {
        throw new Error(`${file} defines a Secret. Use the organization's credential configuration process and verify its readiness before activation.`);
      }
      pending.push(...Object.values(node));
    }
  }
}

export function tools(cwd: string, S: typeof Type, ui: () => ExtensionUIContext | undefined, rpc: boolean): CustomTool[] {
  const pr = new DeploymentPR(cwd);
  const text = S.String({ minLength: 1, maxLength: 36_000 });
  const small = S.String({ minLength: 1, maxLength: 300 });
  const artifact = S.Object({ repo: small, sha: small, run: S.Integer({ minimum: 1 }), tag: small, image: small });
  const rollout = S.Object({ fluxNamespace: small, source: small, kustomization: small, namespace: small,
    kind: S.Union([S.Literal('Deployment'), S.Literal('StatefulSet'), S.Literal('DaemonSet'), S.Literal('Job')]), name: small, container: small,
    service: S.Optional(small), address: S.Optional(small), expectedVersion: S.Optional(small) });
  const goal = S.Object({ environment: small, access: small, downtime: small, data: small, ci: small });
  const proposal = { title: small, body: text, impact: goal };
  const confirm = (signal?: AbortSignal) => async (summary: string, patch: string) => {
    const context = ui();
    if (!context || signal?.aborted) return false;
    const id = randomUUID();
    const approved = 'Confirm this reviewed change';
    const question = `${summary}\n\n${rpc ? `Review the exact task worktree in Changes (${cwd}).` : `Review the exact Git diff from review_task first (${cwd}).`}\nFor a changed snapshot, cancel and review again.`;
    if (!context.askDialog) {
      const choice = await context.select(question, ['Cancel', approved, 'Other (type your own)']);
      return !signal?.aborted && choice === approved;
    }
    const result = await context.askDialog([{
      id, header: 'Deployment confirmation',
      question,
      options: [{ label: 'Cancel' }, { label: approved, preview: patch }],
    }]);
    if (signal?.aborted || result?.kind !== 'submit' || result.results.length !== 1) return false;
    const answer = result.results[0];
    return answer.id === id && answer.selectedOptions.length === 1 && answer.selectedOptions[0] === approved &&
      answer.customInput === undefined && !answer.customInputImages?.length && !answer.note && !answer.noteImages?.length && !answer.timedOut;
  };
  // A review is local to this process and authorizes no write on its own.
  let reviewed: { key: string; patch: string } | undefined;
  const gitops = () => Boolean(process.env.CLUSTER_OPS_GITOPS_REPO) && repository(cwd).toLowerCase() === process.env.CLUSTER_OPS_GITOPS_REPO?.toLowerCase();
  function verifyActivation(input: Artifact, patch: string) {
    if (!patch.split('\n').some(line => /^\+\s*image:\s*/.test(line) && line.trim().replace(/^.*?image:\s*['"]?/, '').replace(/['"]$/, '') === input.image)) {
      throw new Error('The proposed GitOps changes do not declare the verified image');
    }
    if (/^\+\s*(?:kind:\s*['"]?(?:Secret|SealedSecret)['"]?|stringData:|secretData:)\s*$/mi.test(patch)) throw new Error('Secret creation requires the organization’s prerequisite process');
    return verifyArtifact(cwd, input);
  }
  const withReviewedPatch = (kind: 'proposal' | 'merge', signal?: AbortSignal) => async (summary: string, patch: string) => {
    if (reviewed?.key !== `${kind}:${head(cwd)}` || reviewed.patch !== patch) throw new Error('Run review_task for the current operation before asking for confirmation');
    reviewed = undefined;
    return confirm(signal)(summary, patch);
  };
  const impact = (value: { environment: string; access: string; downtime: string; data: string; ci: string }) =>
    `Environment ${value.environment}\nAccess ${value.access}\nDowntime ${value.downtime}\nData ${value.data}\nCI and runner ${value.ci}`;
  const result = (value: unknown) => ({ content: [{ type: 'text' as const, text: typeof value === 'string' ? value : JSON.stringify(value, null, 2) }] });

  return [
    { name: 'source', label: 'Inspect source', description: 'Read a committed local source tree at an exact SHA. Without a path, lists files.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ sha: small, path: S.Optional(small) }), async execute(_id, { sha, path }) { return result(readSource(cwd, sha, path)); } },
    { name: 'github_source', label: 'Inspect GitHub source', description: 'Read a committed GitHub file or list Git tree paths for an exact SHA. Use the organization GitOps templates and source facts to determine the deployment route.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ repo: small, sha: small, path: S.Optional(small) }), async execute(_id, { repo, sha, path }) {
        if (path) return result(file(cwd, repo, sha, path));
        if (!repoName.test(repo) || !oid.test(sha)) throw new Error('Expected repository and immutable SHA');
        const tree = gh<{ tree: { path: string }[]; truncated: boolean }>(cwd, `repos/${repo}/git/trees/${sha}?recursive=1`);
        return result({ paths: tree.tree.slice(0, 500).map(entry => entry.path), truncated: tree.truncated || tree.tree.length > 500 });
      } },
    { name: 'github_revision', label: 'Find source revision', description: 'Resolve a repository’s default branch to an immutable source SHA for investigation.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ repo: small }), async execute(_id, { repo }) {
        if (!repoName.test(repo)) throw new Error('Expected a GitHub repository');
        const revision = gh<{ sha: string; html_url: string }>(cwd, `repos/${repo}/commits/HEAD`);
        return result({ sha: revision.sha, url: revision.html_url });
      } },
    { name: 'prepare_file', label: 'Prepare local file', description: 'Write a text file in the current actual cluster-ops task worktree. This does not commit or publish.', approval: 'write', loadMode: 'essential',
      parameters: S.Object({ path: small, text }), async execute(_id, params) {
        pr.target();
        prepare(cwd, params.path, params.text);
        reviewed = undefined;
        return result(`Prepared ${params.path} in ${cwd}`);
      } },
    { name: 'prepare_publish_ci', label: 'Prepare release CI from organization template', description: 'In the task worktree of a source repo with missing publishing CI, install the organization single-image CI template. Check source build and make ci requirements first.', approval: 'write', loadMode: 'essential',
      parameters: S.Object({ service: small }), async execute(_id, { service }) {
        pr.target();
        if (gitops()) throw new Error('Release CI belongs in the source worktree');
        prepare(cwd, '.github/workflows/ci.yml', ciTemplate(cwd, service));
        reviewed = undefined;
        return result('Prepared the organization CI template. Inspect the source build contract and run review_task.');
      } },
    { name: 'review_task', label: 'Review exact Git diff', description: 'Recover the task PR if present. Display the exact Git diff, including untracked text files, before proposal or merge approval.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ operation: S.Union([S.Literal('proposal'), S.Literal('merge')]) }), async execute(_id, { operation }) {
        reviewed = undefined;
        const target = pr.target();
        const state = pr.recover(target);
        if (operation === 'proposal' && state.pr) return result(state.pr);
        const candidate = operation === 'proposal' ? pr.proposal(target) : undefined;
        if (operation === 'merge' && !state.pr) throw new Error('No task PR to review');
        if (state.pr?.merged) return result(pr.mergedCommit(target, state.pr));
        const base = candidate?.base ?? state.pr?.base.sha;
        if (!base) throw new Error('Base unavailable');
        const snapshotNow = snapshot(cwd, base);
        if (operation === 'merge' && snapshotNow.tree !== git(cwd, ['rev-parse', `${state.local}^{tree}`]).trim()) throw new Error('Worktree differs from the PR head. Review a clean task worktree.');
        reviewed = { key: `${operation}:${state.local}`, patch: snapshotNow.patch };
        return result(`Worktree: ${cwd}\nBranch: ${taskBranch(cwd)}\nBase: ${base}\nTree: ${snapshotNow.tree}\n${snapshotNow.patch}`);
      } },
    { name: 'propose_deployment', label: 'Confirm and create PR', description: 'After review_task and user review, request approval for the exact candidate, then commit, push and create or recover the PR. For GitOps pass the verified artifact and explain any prerequisite gates; for source CI pass the template service name.', approval: 'write', loadMode: 'essential',
      parameters: S.Object({ ...proposal, artifact: S.Optional(artifact), ciService: S.Optional(small),
        prerequisites: S.Union([S.Literal('ready'), S.Literal('blocked')]) }),
      async execute(_id, params, _update, _context, signal) {
        const candidate = pr.proposal(pr.target());
        if (candidate.pr) return result(candidate.pr);
        if (!candidate.patch || !candidate.base || !candidate.tree) throw new Error('Prepare and review the changes first');
        if (gitops()) {
          if (params.prerequisites !== 'ready' || !params.artifact) throw new Error('GitOps activation is blocked by deployment prerequisites or missing artifact evidence');
          validateDeploymentFiles(cwd, candidate.base, candidate.tree);
          await verifyActivation(params.artifact, candidate.patch);
        } else {
          if (!params.ciService) throw new Error('Source proposal must use the organization release CI template');
          const workflow = git(cwd, ['show', `${candidate.tree}:.github/workflows/ci.yml`]);
          if (workflow.replaceAll('\r\n', '\n') !== ciTemplate(cwd, params.ciService).replaceAll('\r\n', '\n')) throw new Error('Publishing workflow differs from the trusted organization template');
          const workflows = git(cwd, ['diff', '--name-only', '-z', candidate.base, candidate.tree, '--', '.github']).split('\0').filter(Boolean);
          if (workflows.some(path => path !== '.github/workflows/ci.yml')) throw new Error('Source proposals must leave unrelated GitHub configuration unchanged');
        }
        const request = { title: params.title, body: params.body, impact: impact(params.impact) };
        return result(await pr.propose(request, async (summary, patch) => {
          if (patch !== candidate.patch) throw new Error('Candidate changed after evidence checks');
          return withReviewedPatch('proposal', signal)(summary, patch);
        }, signal));
      } },
    { name: 'merge', label: 'Confirm and merge PR', description: 'Read checks and server-side merge safety, then request separate user approval for an exact PR head and base. Handoff if GitHub cannot enforce the merge boundary.', approval: 'write', loadMode: 'essential',
      parameters: S.Object({ impact: goal }), async execute(_id, params, _update, _context, signal) { return result(await pr.merge(impact(params.impact), withReviewedPatch('merge', signal), signal)); } },
    { name: 'release_evidence', label: 'Verify source and OCI release', description: 'Establish whether an actual source publish finished and validate the release tag, source SHA and immutable digest.', approval: 'read', loadMode: 'essential',
      parameters: artifact, async execute(_id, params: Artifact) { return result(await verifyArtifact(cwd, params)); } },
    { name: 'deployment_evidence', label: 'Verify GitOps deployment', description: 'After the task GitOps PR is merged, check Flux, target rollout, image identity and optional HTTP version from a configured network.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ artifact, target: rollout }), async execute(_id, params: { artifact: Artifact; target: Rollout }) {
        if (!gitops()) throw new Error('Open the actual GitOps task worktree');
        const target = pr.target();
        const { pr: current } = pr.recover(target);
        if (!current?.merged) throw new Error('The PR has not merged. Cluster evidence checks are not started.');
        const merge = pr.mergedCommit(target, current);
        const landed = gh<{ files?: { filename: string; patch?: string }[] }>(cwd, `repos/${target.repo}/commits/${merge.sha}`);
        const patch = landed.files?.filter(file => /\.ya?ml$/.test(file.filename)).map(file => file.patch ?? '').join('\n');
        if (!patch) throw new Error('The merged GitOps manifest changes could not be verified');
        const verified = await verifyActivation(params.artifact, patch);
        return result(await deploymentEvidence(cwd, target.repo, target.base, merge, verified, params.target));
      } },
  ];
}
