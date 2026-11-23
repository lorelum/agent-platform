# cluster-ops resident

`cluster-ops` uses the same OMP SDK session and deployment tools in the terminal and Paseo. Its dedicated resident image consumes the pinned `resident-worker` and `omp-assets` images. It starts its own Paseo daemon in the dedicated Pod. The SDK dependency tree lives outside the ordinary OMP provider installation directory.

## Isolated installation

Build the two existing images using the root build context and follow with the dedicated image. Use exact local image references in the test overlay.

```sh
docker build -f workers/resident/Dockerfile -t agent-platform/resident-worker:local .
docker build -f agents/omp/resident/Dockerfile -t agent-platform/omp-assets:local .
docker build -f agents/cluster-ops/resident/Dockerfile \
  --build-arg RESIDENT_IMAGE=agent-platform/resident-worker:local \
  --build-arg OMP_ASSETS_IMAGE=agent-platform/omp-assets:local \
  -t agent-platform/cluster-ops:local .
kubectl kustomize agents/cluster-ops/resident/install
```

The install directory is a base for an independently managed test or operator deployment. The installer supplies these objects in the `cluster-ops` namespace through the existing secret and configuration process.

- `cluster-ops-paseo` Secret with `daemon-keypair.json` and `password` for this daemon only.
- `cluster-ops-github` Secret with `token`, using the resident GitHub projection format and authorized solely for the intended repositories.
- `cluster-ops-models` Secret with OMP `models.yml` for the selected model gateway.
- `cluster-ops-settings` ConfigMap with `CLUSTER_OPS_WRITE_REPOS` as a comma-separated `owner/repo` list and `CLUSTER_OPS_GITOPS_REPO` as the GitOps repository. `CLUSTER_OPS_PROBE_ORIGINS` lists the exact HTTP origins reachable from the intended network. The Pod needs normal Git author configuration for commits, supplied as `GIT_AUTHOR_NAME`, `GIT_AUTHOR_EMAIL`, `GIT_COMMITTER_NAME`, and `GIT_COMMITTER_EMAIL`.

The daemon and its terminal are operator access surfaces. Restrict this dedicated endpoint and its password to the authorized requester. The cluster observation token is projected into that Pod only. The general resident Deployment keeps service-account automount disabled. In an isolated cluster, verify both the allowed reads and forbidden `secrets`, `pods/exec`, and Kubernetes mutation using the dedicated identity. Confirm the generic worker cannot see the volume or authenticate to the dedicated daemon.

## Worktree and review

Open the SDK session at the actual task worktree root so Paseo Changes and the tool use the same checkout. In Paseo start `cluster-ops` in that workspace. In a terminal run `cluster-ops --model <provider/model>` from the same directory.

- Use a fresh task branch named `cluster-ops/<unique-task-id>` from the remote default branch. Use an HTTPS GitHub origin. For automatic merge, set `cluster-ops.pushRepo` to the dedicated head fork in the local Git configuration. A source PR and a GitOps PR use their respective task worktrees.
- Run `review_task` and review the complete diff. Paseo Changes must show the same tracked and untracked files. Confirm the proposal to create the task commit, push, and open the PR. Start a new session at the same worktree to recover any completed Git operations.
- Review the actual PR changes and confirm merge separately after checks pass. Immediate merge requires a single-parent candidate from the reviewed base, squash enabled, a readable strict required check that the caller cannot bypass, and an upstream on which branch rules prevent retargeting to an alternate base. Rules that cannot be verified, repositories requiring queue, and unprotected targets go to maintainer handoff. An existing queue entry is reported as waiting.
- For missing CI, use the organization template and the source PR first. Match the published GHCR digest to the source SHA and the completed push run before preparing GitOps. Stop for unmet data and secret prerequisites and tell the requester how to establish readiness.
- After merge, `deployment_evidence` reads the approved repository and corresponding GitHub merge commit, Flux application, workload and Pod image identity. Set an approved address and exact version response to verify HTTP from the worker network when it represents the expected access network.

## Checks

`bun agents/cluster-ops/resident/test/local-smoke.ts` exercises immutable Git snapshots and the OMP RPC source tool over a loopback model fixture. `bun agents/cluster-ops/resident/test/paseo-smoke.ts` starts the pinned local Paseo daemon and checks untracked files through its Changes API.

For issue #417 acceptance, use a provisioned one-off GitHub repository and fork with effective strict status checks, an independent Kubernetes context with real Flux, and the pinned container combination. Keep the PR, merge SHA, Flux revision, Pod image identity, and HTTP version from the same release. Reproduce base advancement after approval, untracked-content change after review, lost PR creation response, and the pushed-but-unapproved resume case.
