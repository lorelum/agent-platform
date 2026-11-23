import { randomUUID } from 'node:crypto';
import type { CustomTool, ExtensionUIContext } from '../../../omp/resident/node_modules/@oh-my-pi/pi-coding-agent/src/index';
import type { Type } from '../../../omp/resident/node_modules/@oh-my-pi/omptype/src/typebox';
import { checkImage } from './check';
import { gh, oid, repoName } from './command';
import { DeploymentPR } from './deploy';
import { deploymentEvidence, releaseRuns, resolveReleaseImage, verifyArtifact, type Artifact, type Rollout } from './evidence';
import { file } from './github';
import { deploymentContext, openTask } from './task';
import { bindAccess, canonical, changedWorkloads, renderTree, requireStateless, workload } from './render';
import { git, head, prepare, readSource, repository, snapshot, taskBranch } from './worktree';

const template = 'repos/lorelum/infra-gitops/contents/docs/templates/service-repository/ci.yml';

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
      if (('kind' in node && /^(secret|sealedsecret)$/i.test(String(node.kind))) || 'secretGenerator' in node) {
        throw new Error(`${file} defines or generates a Secret. Use the organization's credential configuration process and verify its readiness before activation.`);
      }
      pending.push(...Object.values(node));
    }
  }
}

export function tools(anchor: string, S: typeof Type, ui: () => ExtensionUIContext | undefined, rpc: boolean, session: () => string = () => ''): CustomTool[] {
  let cwd = anchor;
  let pr = new DeploymentPR(cwd);
  let environment: string | undefined;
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
  function rendered(candidate: { base: string; tree: string }, selectedEnvironment: string) {
    validateDeploymentFiles(cwd, candidate.base, candidate.tree);
    const changed = git(cwd, ['diff', '--name-only', '-z', candidate.base, candidate.tree]).split('\0').filter(Boolean);
    if (changed.some(path => !path.startsWith(`apps/${selectedEnvironment}/`))) {
      throw new Error('Deployment changes must stay in the selected GitOps environment');
    }
    return renderTree(cwd, candidate.tree, 'apps');
  }
  const withReviewedPatch = (kind: 'proposal' | 'merge', signal?: AbortSignal) => async (summary: string, patch: string) => {
    if (reviewed?.key !== `${cwd}:${kind}:${head(cwd)}` || reviewed.patch !== patch) throw new Error('Run review_task for the current operation before asking for confirmation');
    reviewed = undefined;
    return confirm(signal)(summary, patch);
  };
  const impact = (value: { environment: string; access: string; downtime: string; data: string; ci: string }) =>
    `Environment ${value.environment}\nAccess ${value.access}\nDowntime ${value.downtime}\nData ${value.data}\nCI and runner ${value.ci}`;
  const result = (value: unknown) => ({ content: [{ type: 'text' as const, text: typeof value === 'string' ? value : JSON.stringify(value, null, 2) }] });

  return [
    { name: 'deployment_context', label: 'Locate deployment environment', description: 'Start a deployment from the user’s environment name. Resolve the current project from Git and read the trusted GitOps environment index and revision.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ environment: small }), async execute(_id, { environment }) { return result(deploymentContext(anchor, environment)); } },
    { name: 'open_task', label: 'Prepare or resume task checkout', description: 'Open a local task checkout for an authorized repository and environment. This never writes to GitHub. Call again on continue to recover the same checkout and remote state. In Paseo open Changes for the returned checkout to review it.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ repo: small, environment: small }), async execute(_id, params) {
        deploymentContext(anchor, params.environment);
        const path = openTask(anchor, params.repo, params.environment, session());
        const next = new DeploymentPR(path);
        const remote = next.recover();
        cwd = path;
        pr = next;
        environment = params.environment;
        reviewed = undefined;
        return result({ path, branch: taskBranch(path), ...remote });
      } },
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
    { name: 'prepare_file', label: 'Prepare local file', description: 'Write text only in the task checkout. No additional approval is needed for this local preparation.',
      approval: { tier: 'write', policy: 'allow' }, loadMode: 'essential',
      parameters: S.Object({ path: small, text }), async execute(_id, params) {
        pr.target();
        prepare(cwd, params.path, params.text);
        reviewed = undefined;
        return result(`Prepared ${params.path} in ${cwd}`);
      } },
    { name: 'prepare_publish_ci', label: 'Prepare release CI from organization template', description: 'Install the trusted publishing workflow in the local source checkout without remote writes. Check the source build contract first.',
      approval: { tier: 'write', policy: 'allow' }, loadMode: 'essential',
      parameters: S.Object({ service: small }), async execute(_id, { service }) {
        pr.target();
        if (gitops()) throw new Error('Release CI belongs in the source worktree');
        prepare(cwd, '.github/workflows/ci.yml', ciTemplate(cwd, service));
        reviewed = undefined;
        return result('Prepared the organization CI template. Inspect the source build contract and run review_task.');
      } },
    { name: 'render_task', label: 'Validate GitOps render', description: 'Render the exact candidate GitOps tree locally before review. This does not execute workload code or contact a cluster. Report object identities, without dumping Secret data.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({}), async execute() {
        if (!environment || !gitops()) throw new Error('Open a GitOps task for the selected environment');
        const candidate = pr.proposal(pr.target());
        if (!candidate.base || !candidate.tree) throw new Error('Prepare a candidate before rendering');
        const docs = rendered({ base: candidate.base, tree: candidate.tree }, environment);
        return result({ tree: candidate.tree, objects: docs.flatMap(doc => {
          const metadata = doc.metadata;
          return metadata && typeof metadata === 'object' && 'name' in metadata
            ? [{ kind: doc.kind, name: metadata.name, namespace: 'namespace' in metadata ? metadata.namespace : undefined }]
            : [];
        }) });
      } },
    { name: 'check_http_image', label: 'Check the image in a credential-free local container', description: 'Run a preloaded immutable image with no mounts, external network or credentials and check its loopback HTTP version. Does not prove target ingress or Flux.',
      approval: { tier: 'write', policy: 'allow' }, loadMode: 'essential',
      parameters: S.Object({ image: small, port: S.Integer({ minimum: 1, maximum: 65535 }), path: small, expectedVersion: small }),
      async execute(_id, { image, port, path, expectedVersion }) { return result(checkImage(image, port, path, expectedVersion)); } },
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
        reviewed = { key: `${cwd}:${operation}:${state.local}`, patch: snapshotNow.patch };
        return result(`Worktree: ${cwd}\nBranch: ${taskBranch(cwd)}\nBase: ${base}\nTree: ${snapshotNow.tree}\n${snapshotNow.patch}`);
      } },
    { name: 'propose_deployment', label: 'Confirm and create PR', description: 'After review_task and user review, request approval for the exact candidate, then commit, push and create or recover the PR. For GitOps pass the verified artifact and explain any prerequisite gates; for source CI pass the template service name.', approval: 'write', loadMode: 'essential',
      parameters: S.Object({ ...proposal, artifact: S.Optional(artifact), target: S.Optional(rollout), ciService: S.Optional(small) }),
      async execute(_id, params, _update, _context, signal) {
        const task = pr;
        let binding = '';
        const candidate = pr.proposal(pr.target());
        if (candidate.pr) return result(candidate.pr);
        if (!candidate.patch || !candidate.base || !candidate.tree) throw new Error('Prepare and review the changes first');
        if (gitops()) {
          if (!environment || environment !== params.impact.environment || !params.artifact || !params.target) {
            throw new Error('Select the GitOps environment and provide the intended workload and artifact');
          }
          const docs = rendered({ base: candidate.base, tree: candidate.tree }, environment);
          const selected = workload(docs, params.target, params.artifact.image);
          const changed = changedWorkloads(renderTree(cwd, candidate.base, 'apps'), docs);
          if (changed.length !== 1 || changed[0] !== selected.workload || params.target.kind !== 'Deployment') {
            throw new Error('The first stateless deployment must change exactly the intended Deployment');
          }
          requireStateless(selected.pod);
          bindAccess(docs, selected.workload, params.target);
          const verified = await verifyArtifact(task.cwd, params.artifact);
          binding = `\nWorkload ${params.target.namespace}/${params.target.kind}/${params.target.name} (${params.target.container})` +
            `\nImage ${verified.image}\nAccess ${params.target.address ?? params.target.service ?? 'no ingress'}` +
            (params.target.expectedVersion ? `\nExpected HTTP version ${params.target.expectedVersion}` : '');
        } else {
          if (!params.ciService) throw new Error('Source proposal must use the organization release CI template');
          const workflow = git(cwd, ['show', `${candidate.tree}:.github/workflows/ci.yml`]);
          if (workflow.replaceAll('\r\n', '\n') !== ciTemplate(cwd, params.ciService).replaceAll('\r\n', '\n')) throw new Error('Publishing workflow differs from the trusted organization template');
          const workflows = git(cwd, ['diff', '--name-only', '-z', candidate.base, candidate.tree, '--', '.github']).split('\0').filter(Boolean);
          if (workflows.some(path => path !== '.github/workflows/ci.yml')) throw new Error('Source proposals must leave unrelated GitHub configuration unchanged');
        }
        const request = { title: params.title, body: params.body, impact: impact(params.impact) };
        return result(await task.propose(request, async (summary, patch) => {
          if (cwd !== task.cwd || patch !== candidate.patch) throw new Error('Task or candidate changed after evidence checks');
          const approved = await withReviewedPatch('proposal', signal)(summary + binding, patch);
          if (approved && params.target && params.artifact && binding) {
            // Evidence binding is not reusable write authorization.
            git(task.cwd, ['config', '--local', 'cluster-ops.rollout', JSON.stringify({
              tree: candidate.tree, artifact: params.artifact, target: params.target,
            })]);
          }
          return approved;
        }, signal));
      } },
    { name: 'find_release', label: 'Find publication runs', description: 'Find publishing run IDs and status for the exact source SHA on its default branch. Use the source workflow to identify the GHCR package before resolving its release tag.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ repo: small, sha: small }), async execute(_id, { repo, sha }) { return result(releaseRuns(cwd, repo, sha)); } },
    { name: 'resolve_release_image', label: 'Resolve immutable image reference', description: 'Resolve a GHCR image and release tag to an immutable digest. This is not provenance; use release_evidence to verify it before preparing GitOps.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ image: small, tag: small }), async execute(_id, { image, tag }) { return result(await resolveReleaseImage(cwd, image, tag)); } },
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
        const checkout = cwd;
        git(checkout, ['fetch', '--no-tags', 'origin', merge.sha]);
        const merged = git(checkout, ['rev-parse', 'FETCH_HEAD']).trim();
        if (merged !== merge.sha) throw new Error('Could not materialize the merged GitOps tree');
        const approved = git(checkout, ['config', '--local', '--get', 'cluster-ops.rollout'], { allow: [1] }).trim();
        const exact = git(checkout, ['rev-parse', `${current.head.sha}^{tree}`]).trim();
        if (!approved || canonical(JSON.parse(approved)) !== canonical({ tree: exact, artifact: params.artifact, target: params.target })) {
          throw new Error('The requested deployment evidence does not match the approved target and artifact');
        }
        const reviewedDocs = renderTree(checkout, exact, 'apps');
        const docs = renderTree(checkout, merged, 'apps');
        const selected = workload(docs, params.target, params.artifact.image);
        if (canonical(selected.workload) !== canonical(workload(reviewedDocs, params.target, params.artifact.image).workload)) {
          throw new Error('Merged workload differs from the approved workload');
        }
        bindAccess(docs, selected.workload, params.target);
        const verified = await verifyArtifact(checkout, params.artifact);
        return result(await deploymentEvidence(checkout, target.repo, target.base, merge, verified, params.target));
      } },
  ];
}
