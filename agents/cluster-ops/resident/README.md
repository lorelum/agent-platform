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
- `CLUSTER_OPS_ENVIRONMENTS` lists the environment names the worker may prepare (for example `test`). Each must already be referenced by `apps/kustomization.yaml` in the configured GitOps repository.
- `CLUSTER_OPS_ENVIRONMENT_NAMESPACES` grants rendered target namespaces, for example `test:infra-test,test:onboarding-test`. A GitOps proposal requires both an authorized environment and an explicitly granted namespace.
- `CLUSTER_OPS_PUSH_FORKS` maps upstream repositories to their approved push forks, for example `owner/gitops=owner/gitops-trial`. Include both repositories in `CLUSTER_OPS_WRITE_REPOS`. `open_task` reports the selected destination.

The daemon and its terminal are operator access surfaces. Restrict this dedicated endpoint and its password to the authorized requester. The cluster observation token is projected into that Pod only. The general resident Deployment keeps service-account automount disabled. In an isolated cluster, verify both the allowed reads and forbidden `secrets`, `pods/exec`, and Kubernetes mutation using the dedicated identity. Confirm the generic worker cannot see the volume or authenticate to the dedicated daemon.

## Worktree and review

Open the terminal or Paseo session in the project checkout, or identify the project in the request. `deployment_context` reads the configured GitOps environment at its exact source revision; `open_task` prepares a dedicated checkout under the workspace volume and returns its path and existing remote state. Reopening the same session and task recovers that checkout.

- Local file preparation and `render_task` need no approval. The renderer uses `kubectl kustomize` against the Git candidate tree (including untracked files), without a kubeconfig or project code execution. This is not a runtime test.
- A trusted local CLI or Paseo operator can set `CLUSTER_OPS_CHECK_DOCKER` to the absolute Docker executable and `CLUSTER_OPS_CHECK_PROBE_IMAGE` to a preloaded immutable Node image. `check_http_image` runs a preloaded application image without host mounts, inherited credentials or external networking, and compares a loopback HTTP version. It does not replay Kubernetes configuration or prove target access. Do not mount a Docker socket into the Kubernetes worker; without a local runner it reports this test as unavailable.
- Review the task checkout in Paseo Changes, or the full diff from `review_task` in the terminal. Open the checkout path returned by the tool, not the original project checkout. Confirm that exact diff before the worker creates the commit, branch and PR.
- Safe automatic merge requires a configured push fork. With no mapping, an authorized same-repository task branch requires maintainer merge.
- Review the actual PR changes and confirm merge separately after checks pass. Immediate merge requires a single-parent candidate from the reviewed base, squash enabled, a readable strict required check that the caller cannot bypass, and an upstream on which branch rules prevent retargeting to an alternate base. Rules that cannot be verified, repositories requiring queue, and unprotected targets go to maintainer handoff. An existing queue entry is reported as waiting.
- For missing CI, prepare and land the organization workflow in the source repository. Find the publish run by source SHA and resolve the GHCR tag to its digest; the worker verifies the publish result and image provenance before proposing GitOps.
- The first stateless path requires the exact rendered Deployment to select the verified image and binds its Service and access address. Declared runtime data or Secret dependencies fail closed; a model assertion does not establish readiness.
- First deployment accepts new resources tied to the selected Deployment. A Service that also selects another rendered workload in the same namespace blocks review and identifies the conflict.
- For paired internal HTTP and HTTPS routes to the same Service port, the review permits adding one exact Host to the existing environment Certificate referenced through its TLS Secret. The confirmation names the Certificate and Host. Other edits or deletions of existing resources block approval. If maintainers manage the Certificate separately, hand off the registration and resume the same task after it lands.
- An internal HTTP route requires a matching HTTPS route unless its annotations set `lorelum.com/internal-https: disabled` and provide a nonblank `lorelum.com/internal-https-reason`.
- GitOps merge review reloads the approved release for the PR head tree and revalidates the rendered additions. The merge confirmation uses the recorded environment, image and ingress.
- After merge, `deployment_evidence` re-renders the landed Git tree and checks its target against the approved release before reading Flux, rollout and Pod image identity. HTTPS and GitHub SSH sources must identify the same repository and branch. HTTP access is verified only from an allowed probe origin against the expected version.

## Checks

`bun agents/cluster-ops/resident/test/local-smoke.ts` exercises immutable Git snapshots and the OMP RPC source tool over a loopback model fixture. `bun agents/cluster-ops/resident/test/paseo-smoke.ts` starts the pinned local Paseo daemon and checks untracked files through its Changes API.

For issue #417 acceptance, use a provisioned one-off GitHub repository and fork with effective strict status checks, an independent Kubernetes context with real Flux, and the pinned container combination. Keep the PR, merge SHA, Flux revision, Pod image identity, and HTTP version from the same release. Reproduce base advancement after approval, untracked-content change after review, lost PR creation response, and the pushed-but-unapproved resume case.
- Exercise internal HTTPS with a new Host and another application in the same namespace. Check the Certificate registration, the Service's ready EndpointSlice targets and the expected version from the team network on the same release.
