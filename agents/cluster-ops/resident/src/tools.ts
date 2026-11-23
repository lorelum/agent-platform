import { randomUUID } from 'node:crypto';
import type { CustomTool, ExtensionUIContext, Type } from './omp-runtime';
import { deploymentImpact, observeApprovedRelease, reviewApprovedMerge, reviewRelease, saveApprovedRelease, type ApprovedRelease, type DeploymentReview } from './candidate';
import { checkImage } from './check';
import { gh, oid, repoName } from './command';
import { DeploymentPR } from './deploy';
import { publishedTags, releaseRuns, resolveReleaseImage, verifyArtifact, type Artifact } from './release';
import { file } from './github';
import { deploymentContext, openTask } from './task';
import { renderTree } from './render';
import { git, head, prepare, readSource, remoteHead, repository, snapshot, taskBranch } from './worktree';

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
  let task = { pr: new DeploymentPR(anchor), environment: undefined as string | undefined };
  const checkout = () => task.pr.cwd;
  const text = S.String({ minLength: 1, maxLength: 36_000 });
  const small = S.String({ minLength: 1, maxLength: 300 });
  const artifact = S.Object({ repo: small, sha: small, run: S.Integer({ minimum: 1 }), tag: small, image: small });
  const rollout = S.Object({ fluxNamespace: small, source: small, kustomization: small, namespace: small,
    kind: S.Literal('Deployment'), name: small, container: small,
    service: S.Optional(small), address: S.Optional(small), expectedVersion: S.Optional(small) });
  const goal = S.Object({ environment: small, access: small, downtime: small, data: small, ci: small });
  const proposal = { title: small, body: text, impact: goal };
  const confirm = (signal?: AbortSignal) => async (summary: string, patch: string) => {
    const context = ui();
    if (!context || signal?.aborted) return false;
    const id = randomUUID();
    const approved = 'Confirm this reviewed change';
    const question = `${summary}\n\nReview the exact ${rpc ? 'Changes checkout' : 'Git diff checkout'} (${checkout()}).\nFor a changed snapshot, cancel and review again.`;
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
  let reviewed: DeploymentReview | undefined;
  const gitops = () => Boolean(process.env.CLUSTER_OPS_GITOPS_REPO) && repository(checkout()).toLowerCase() === process.env.CLUSTER_OPS_GITOPS_REPO?.toLowerCase();
  function rendered(candidate: { base: string; tree: string }, selectedEnvironment: string) {
    validateDeploymentFiles(checkout(), candidate.base, candidate.tree);
    const changed = git(checkout(), ['diff', '--name-only', '-z', candidate.base, candidate.tree]).split('\0').filter(Boolean);
    if (changed.some(path => !path.startsWith(`apps/${selectedEnvironment}/`))) {
      throw new Error('Deployment changes must stay in the selected GitOps environment');
    }
    return renderTree(checkout(), candidate.tree, 'apps');
  }
  const withReviewedPatch = (kind: 'proposal' | 'merge', signal?: AbortSignal) => async (summary: string, patch: string) => {
    if (reviewed?.operation !== kind || reviewed.local !== head(checkout()) || reviewed.patch !== patch) throw new Error('Run review_task for the current operation before asking for confirmation');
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
        const destination = next.target();
        const remote = next.recover(destination);
        if (!remote.pr && !remote.pushed && destination.repo.toLowerCase() === process.env.CLUSTER_OPS_GITOPS_REPO?.toLowerCase()) {
          const base = remoteHead(path, destination.repo, destination.base);
          if (!base) throw new Error('The target branch no longer exists');
          if (base !== remote.local) {
            git(path, ['fetch', '--no-tags', 'origin', base]);
            try { git(path, ['merge', '--ff-only', base]); } catch {
              throw new Error('Could not advance the local task to the current GitOps base. Preserve the candidate and resolve overlapping local changes before continuing.');
            }
            remote.local = head(path);
            if (remote.local !== base) throw new Error('The local task has commits beyond the current GitOps base. Reprepare the candidate before continuing.');
          }
        }
        task = { pr: next, environment: params.environment };
        reviewed = undefined;
        return result({ path, branch: taskBranch(path), pushRepository: destination.pushRepo, ...remote });
      } },
    { name: 'source', label: 'Inspect source', description: 'Read a committed local source tree at an exact SHA. Without a path, lists files.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ sha: small, path: S.Optional(small), offset: S.Optional(S.Integer({ minimum: 0 })) }), async execute(_id, { sha, path, offset }) { return result(readSource(checkout(), sha, path, offset)); } },
    { name: 'github_source', label: 'Inspect GitHub source', description: 'Read a committed GitHub file or list Git tree paths for an exact SHA. Use the organization GitOps templates and source facts to determine the deployment route.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ repo: small, sha: small, path: S.Optional(small) }), async execute(_id, { repo, sha, path }) {
        if (path) return result(file(checkout(), repo, sha, path));
        if (!repoName.test(repo) || !oid.test(sha)) throw new Error('Expected repository and immutable SHA');
        const tree = gh<{ tree: { path: string }[]; truncated: boolean }>(checkout(), `repos/${repo}/git/trees/${sha}?recursive=1`);
        return result({ paths: tree.tree.slice(0, 500).map(entry => entry.path), truncated: tree.truncated || tree.tree.length > 500 });
      } },
    { name: 'github_revision', label: 'Find source revision', description: 'Resolve a repository’s default branch to an immutable source SHA for investigation.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ repo: small }), async execute(_id, { repo }) {
        if (!repoName.test(repo)) throw new Error('Expected a GitHub repository');
        const revision = gh<{ sha: string; html_url: string }>(checkout(), `repos/${repo}/commits/HEAD`);
        return result({ sha: revision.sha, url: revision.html_url });
      } },
    { name: 'prepare_file', label: 'Prepare local file', description: 'Write text only in the task checkout. No additional approval is needed for this local preparation.',
      approval: { tier: 'write', policy: 'allow' }, loadMode: 'essential',
      parameters: S.Object({ path: small, text }), async execute(_id, params) {
        task.pr.target();
        prepare(checkout(), params.path, params.text);
        reviewed = undefined;
        return result(`Prepared ${params.path} in ${checkout()}`);
      } },
    { name: 'prepare_publish_ci', label: 'Prepare release CI from organization template', description: 'Install the trusted publishing workflow in the local source checkout without remote writes. Check the source build contract first.',
      approval: { tier: 'write', policy: 'allow' }, loadMode: 'essential',
      parameters: S.Object({ service: small }), async execute(_id, { service }) {
        task.pr.target();
        if (gitops()) throw new Error('Release CI belongs in the source worktree');
        prepare(checkout(), '.github/workflows/ci.yml', ciTemplate(checkout(), service));
        reviewed = undefined;
        return result('Prepared the organization CI template. Inspect the source build contract and run review_task.');
      } },
    { name: 'render_task', label: 'Validate GitOps render', description: 'Render the exact candidate GitOps tree locally before review. This does not execute workload code or contact a cluster. Report object identities, without dumping Secret data.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({}), async execute() {
        if (!task.environment || !gitops()) throw new Error('Open a GitOps task for the selected environment');
        const candidate = task.pr.proposal();
        if (!candidate.base || !candidate.tree) throw new Error('Prepare a candidate before rendering');
        const docs = rendered({ base: candidate.base, tree: candidate.tree }, task.environment);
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
      parameters: S.Object({ operation: S.Union([S.Literal('proposal'), S.Literal('merge')]), artifact: S.Optional(artifact), target: S.Optional(rollout), ciService: S.Optional(small) }),
      async execute(_id, params) {
        const { operation } = params;
        const active = task;
        const cwd = active.pr.cwd;
        reviewed = undefined;
        if (operation === 'merge') {
          const target = active.pr.target();
          const state = active.pr.recover(target);
          if (!state.pr) throw new Error('No task PR to review');
          if (state.pr.merged) return result(active.pr.mergedCommit(target, state.pr));
          const base = state.pr.base.sha;
          const current = snapshot(cwd, base);
          if (current.tree !== git(cwd, ['rev-parse', `${state.local}^{tree}`]).trim()) throw new Error('Worktree differs from the PR head');
          const release = gitops() ? reviewApprovedMerge(cwd, base, current.tree) : undefined;
          reviewed = { operation, local: state.local, base, ...current, release };
        } else {
          const candidate = active.pr.proposal();
          if (candidate.pr) return result(candidate.pr);
          const { local, base, tree, patch } = candidate;
          if (!base || !tree || !patch) throw new Error('Prepare a candidate before review');
          let release: ApprovedRelease | undefined;
          if (gitops()) {
            if (!active.environment || !params.artifact || !params.target) throw new Error('Select the GitOps environment, rollout target and artifact when reviewing');
            release = await reviewRelease(cwd, active.environment, base, rendered({ base, tree }, active.environment), params.artifact, params.target);
          } else if (params.ciService) {
            const workflow = git(cwd, ['show', `${tree}:.github/workflows/ci.yml`]);
            if (workflow.replaceAll('\r\n', '\n') !== ciTemplate(cwd, params.ciService).replaceAll('\r\n', '\n')) throw new Error('Publishing workflow differs from the trusted organization template');
            const files = git(cwd, ['diff', '--name-only', '-z', base, tree, '--', '.github']).split('\0').filter(Boolean);
            if (files.some(path => path !== '.github/workflows/ci.yml')) throw new Error('Source proposals must leave unrelated GitHub configuration unchanged');
          }
          if (task !== active) throw new Error('Task changed during review');
          reviewed = { operation, local, base, tree, patch, release, ciService: params.ciService };
        }
        const review = reviewed;
        return result(`Worktree: ${cwd}\nBranch: ${taskBranch(cwd)}\nBase: ${review.base}\nTree: ${review.tree}\n${review.release?.summary ?? ''}\n${review.patch}`);
      } },
    { name: 'propose_deployment', label: 'Confirm and create PR', description: 'After review_task and user review, request approval for the exact candidate, then commit, push and create or recover the PR. For GitOps pass the verified artifact and explain any prerequisite gates; for source CI pass the template service name.', approval: 'write', loadMode: 'essential',
      parameters: S.Object({ ...proposal, ciService: S.Optional(small) }),
      async execute(_id, params, _update, _context, signal) {
        const active = task;
        const review = reviewed;
        const cwd = active.pr.cwd;
        const spec = { title: params.title, body: params.body, impact: review?.release
          ? `Downtime ${params.impact.downtime}\nData ${params.impact.data}\nCI and runner ${params.impact.ci}`
          : impact(params.impact) };
        return result(await active.pr.propose(spec, async (summary, patch) => {
          if (task !== active || review !== reviewed || !review) throw new Error('Review the active task before proposing');
          if (gitops() && !review.release) throw new Error('Review the resolved GitOps deployment first');
          if (!gitops() && !review.ciService) {
            if (!params.ciService) throw new Error('Review the source proposal with the service name');
            const workflow = git(cwd, ['show', `${review.tree}:.github/workflows/ci.yml`]);
            if (workflow.replaceAll('\r\n', '\n') !== ciTemplate(cwd, params.ciService).replaceAll('\r\n', '\n') ||
                git(cwd, ['diff', '--name-only', '-z', review.base, review.tree, '--', '.github']).split('\0').filter(Boolean).some(path => path !== '.github/workflows/ci.yml')) {
              throw new Error('Source proposal differs from the trusted publishing workflow');
            }
          }
          return withReviewedPatch('proposal', signal)(`${summary}\n${review.release?.summary ?? ''}`, patch);
        }, signal, review && { ...review, recordApproval: () => {
          if (review.release) saveApprovedRelease(cwd, review.tree, review.release);
        } }));
      } },
    { name: 'find_release', label: 'Find publication runs', description: 'Find publishing run IDs and status for the exact source SHA on its default branch. Use the source workflow to identify the GHCR package before resolving its release tag.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ repo: small, sha: small }), async execute(_id, { repo, sha }) { return result(releaseRuns(checkout(), repo, sha)); } },
    { name: 'published_tags', label: 'Find published GHCR tags', description: 'Read published tags for a GHCR package and source SHA. Verify the digest and full revision with release_evidence.',
      approval: 'read', loadMode: 'essential',
      parameters: S.Object({ image: small, sha: small }), async execute(_id, { image, sha }) { return result(await publishedTags(checkout(), image, sha)); } },
    { name: 'resolve_release_image', label: 'Resolve immutable image reference', description: 'Resolve a GHCR image and release tag to an immutable digest. This is not provenance; use release_evidence to verify it before preparing GitOps.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({ image: small, tag: small }), async execute(_id, { image, tag }) { return result(await resolveReleaseImage(checkout(), image, tag)); } },
    { name: 'merge', label: 'Confirm and merge PR', description: 'Read checks and server-side merge safety, then request separate user approval for an exact PR head and base. Handoff if GitHub cannot enforce the merge boundary.', approval: 'write', loadMode: 'essential',
      parameters: S.Object({ impact: S.Object({ ...goal.properties, environment: S.Optional(small), access: S.Optional(small) }) }),
      async execute(_id, { impact: value }, _update, _context, signal) {
        const active = task;
        const review = reviewed;
        const deployment = gitops();
        const description = review?.release ? deploymentImpact(review.release, value)
          : deployment ? '' : impact({ ...value, environment: value.environment ?? 'source repository', access: value.access ?? 'unchanged' });
        return result(await active.pr.merge(description, async (summary, patch) => {
          if (task !== active || reviewed !== review || (deployment && !review?.release)) {
            throw new Error('Review the active PR and its approved rollout before merging');
          }
          return withReviewedPatch('merge', signal)(summary, patch);
        }, signal));
      } },
    { name: 'release_evidence', label: 'Verify source and OCI release', description: 'Establish whether an actual source publish finished and validate the release tag, source SHA and immutable digest.', approval: 'read', loadMode: 'essential',
      parameters: artifact, async execute(_id, params: Artifact) { return result(await verifyArtifact(checkout(), params)); } },
    { name: 'deployment_evidence', label: 'Verify GitOps deployment', description: 'After the task GitOps PR is merged, check Flux, target rollout, image identity and optional HTTP version from a configured network.', approval: 'read', loadMode: 'essential',
      parameters: S.Object({}), async execute() {
        if (!gitops()) throw new Error('Open the GitOps task');
        return result(await observeApprovedRelease(task.pr));
      } },
  ];
}
