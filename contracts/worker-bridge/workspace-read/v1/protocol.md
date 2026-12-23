# Private Worker workspace protocol, v1

Central calls the Worker directly on the existing private Worker Bridge listener. Both sides use the TLS 1.3 identity and certificate checks in the [Worker Bridge v2 protocol](../../v2/protocol.md). An unauthenticated client fails the TLS handshake. Central selects the registered POSIX workspace path and verifies the Worker certificate against the intended Pod UID. The Worker also compares the request's `podUid` to its own UID before filesystem access.

## Requests

All routes use HTTP/1.1 with URL-encoded query parameters.

| Parameter | Contract |
| --- | --- |
| `podUid` | Required, nonempty, exact match to the Worker Pod UID. |
| `cwd` | Required. An absolute directory path at `/workspace` or below it. For `POST`, this is the parent directory. |
| `path` | `GET` only, relative to `cwd`. Omitted, empty, or `.` selects `cwd` for `entries`. `file` requires a nonempty child path. |
| `maxBytes` | Optional on `file` only. Decimal integer in `1..1048576`, default `1048576`. |
| `name` | Required on `POST` only. One nonempty UTF-8 segment, not `.` or `..`, with no slash or NUL. |

Paths are slash-separated UTF-8 and cannot contain NUL or `..` segments. Symbolic links are refused in both `cwd` and `path`. Names in an `entries` response are single segments. A caller can append a returned name to the current `path` and URL-encode the result. The Linux Worker resolves beneath `/workspace` with descriptor-relative `openat2`. For `file` it checks the inode through `O_PATH` before reopening that same inode for reading through `/proc/self/fd`. Missing support fails closed.

### `GET /v1/workspace/entries`

`200 application/json` with immediate children in ascending bytewise order by `name`. A directory's `size` is `0`. A regular file's `size` is its logical byte length. `modifiedAt` is the UTC RFC 3339 modification time, with fractional seconds when available.

```json
{"entries":[{"name":"README.md","kind":"file","size":24,"modifiedAt":"2026-01-01T00:00:00Z"},{"name":"src","kind":"directory","size":0,"modifiedAt":"2026-01-01T00:00:00Z"}]}
```

Empty results use `{"entries":[]}`. The limit is 512 immediate directory records. Symlinks, special files and names that are not UTF-8 are omitted and count toward the directory limit. A 513th record yields `413`. The response is a single level and is not a filesystem snapshot.

### `GET /v1/workspace/file`

The Worker checks the size and modification time of the pinned regular file before sending headers. If the checked size exceeds the effective byte limit, the response is `413` with a generic error and no file bytes.

`200 application/octet-stream` provides the checked `Content-Length`, UTC RFC 3339 `X-AP-Modified-At`, and `Cache-Control: no-store`. The Worker streams at most the checked length using one buffer of at most 32 KiB. Concurrent appends beyond that length are ignored. Concurrent edits within that length can appear in the response.

After committing `200`, a short read, read/write failure, or cancellation aborts the transfer. Central must treat a body-read error or EOF before `Content-Length` bytes as an incomplete transfer and discard the partial body. HTTP error statuses apply before `200` is committed.

### `HEAD /v1/workspace/directory`

Checks that `cwd` exists and is a directory, without reading its entries. Returns `204` with no body.

### `POST /v1/workspace/directory`

Creates one directory named `name` using `mkdirat` relative to the validated `cwd` directory descriptor. The parent must already exist. Returns `201` with no body; it does not replace existing entries. A request that loses its response to cancellation or a timeout may still have created the directory.

## Errors and limits

| Status | Meaning |
| --- | --- |
| `400` | Invalid query, path, symbolic-link resolution, or target type. |
| `404` | Target does not exist. Unknown routes and methods also return `404`. |
| `409` | Pod UID differs from this Worker, or the new child name already exists. `X-AP-Directory-Error: already_exists` is present only when `mkdirat` returns `EEXIST`. |
| `413` | Directory record count or file size checked before response headers exceeds its limit. |
| `503` | Both workspace request slots are occupied, or the Worker is shutting down. A disconnect or deadline can close the connection before an error response is delivered. |
| `500` | I/O or filesystem support failure before success headers. |

Errors use generic text and omit paths and underlying system errors. Each Worker admits two concurrent workspace requests without queueing. Each admitted request has a five-second budget except for project clone below. The deadline can interrupt a blocked network write, but a synchronous filesystem call already blocked in the kernel can hold its slot past the deadline. If both slots remain occupied, new workspace requests return `503`. The [process protocol](../../v2/protocol.md) has its own connection limit.

## `POST /v1/workspace/git`

Uses the same Pod-bound mTLS identity. The JSON body (at most 8 KiB) includes `podUid` and `operation`. Existing checkout operations also require `project` (registered root) and `cwd`. Central resolves registration in the admitted Host; it does not forward a client-supplied root as authority. The Worker rechecks paths beneath `/workspace` with no symlinks, then verifies the Git checkout and common directory belong to the project. A managed checkout requires its `workspaceId`. Old bridges return `404`; Central must not execute Git locally or fall back to another target.

**Project clone** is the only networked operation. Central requires `workspace.manage` and advertises `projectGithubClone` only when the admitted Pod's `worktrees-capability` response includes `X-AP-Workspace-Git-Clone: 1`. Older Workers omit it; older Central versions ignore it. `clone` takes an existing parent `cwd` (`~` resolves to `/workspace` in Central) and canonical `url` `https://github.com/<owner>/<repo>.git`, not a registered project. No redirects, arbitrary hosts, embedded credentials, submodules or caller flags. The Worker uses its managed GitHub helper, shares the workspace slots and has a 285-second execution budget. It stages under the parent and publishes without replacement. `200` returns `isGit: true` and `repoRoot` for Central to register. Invalid input returns `400`, missing parent `404`, execution timeout `504`, and `422` carries `X-AP-Workspace-Git-Error: destination_exists` or `clone_failed`. After a lost reply or registration failure check the existing directory before retrying; never remove a published checkout.

The following operations work on existing directories without network access.

| `operation` | Additional fields and result |
| --- | --- |
| `snapshot` | Optional `workspaceId` and `base`. Returns `isGit`, checkout paths, symbolic branch, object ID, tracked upstream and divergence when available, and dirtiness including untracked files. |
| `branches` | Optional `workspaceId`. Returns up to 512 local and remote-tracking refs as `{ref, committerDate}` ordered by commit time (Unix seconds). The operation does not fetch. |
| `validate-branch` | `ref`, optional `workspaceId`. Returns the full existing branch ref in `branch`, or omits `branch` if absent. Fully qualified local and remote-tracking refs are resolved exactly. This operation does not depend on the suggestions limit. |
| `worktrees` | `cwd` in the registered project's primary checkout. Returns up to 512 live, non-symlink checkout roots beneath `/workspace` from `git worktree list --porcelain -z`. Each entry has `path`, nullable `branchName` and `head`, `createdAt` (directory modification time), and `containsCwd`. Central filters out other project placements and managed checkouts without an owner record. |
| `attach` | `cwd` is the exact existing linked worktree root. The Worker checks live worktree membership and matching Git common-dir. Central may register a workspace without taking ownership of the checkout. For managed paths, `workspaceId` identifies the original owner. A plain directory inside the project returns `isGit: false`. |
| `create` | `workspaceId`, `slug`, optional `action` (`branch-off` or `checkout`), `ref`, `base`, and `branch`. Creates a linked worktree at `/workspace/.paseo-worktrees/<workspaceId>/<slug>`, maps the source subdirectory, and copies its `paseo.json` only when absent in the destination. Only existing local or remote-tracking branch refs can be selected. |
| `rename-first-agent` | `workspaceId`, `expectedBranch`, `branch`. Renames only when the managed checkout is still on the expected placeholder. A colliding branch is not overwritten. |
| `diff-meta` | `mode` (`uncommitted`, `base`, or `all`), optional `workspaceId`, `base`, and `ignoreWhitespace`. Read-only Git plumbing returning `diffMeta` (`baseSha`, `headSha`, `mergeBaseSha`, `raw`, `numstat`, `untracked`). `uncommitted` compares `HEAD` (or the empty tree on an unborn `HEAD`) against the working tree plus untracked files. `base` compares `merge-base(base, HEAD)` to `HEAD` (commits only, empty `untracked`). `all` compares `merge-base(base, HEAD)` (or empty tree when unborn) against the working tree plus untracked files. When `base` is omitted for `base`/`all`, falls back to `refs/remotes/origin/HEAD` then the primary checkout's `HEAD`. `raw` (`--raw --no-abbrev -z`), `numstat` (`--numstat -z`, with `-w` when `ignoreWhitespace` is set), and `untracked` (`ls-files --others --exclude-standard -z` for `uncommitted`/`all`) are returned verbatim as NUL-delimited Git plumbing strings; Central parses them and reads untracked file contents via `GET /v1/workspace/file`. A plain directory inside the project returns `isGit: false`. |
| `diff-patch` | `mode` (`uncommitted`, `base`, or `all`), `paths` (1 to 128 non-empty strings without NUL), optional `workspaceId`, `base`, and `ignoreWhitespace`. Read-only Git plumbing returning `patch` (unified diff text with trailing newline preserved) from a single `--literal-pathspecs diff --no-ext-diff --no-textconv --no-color --src-prefix=a/ --dst-prefix=b/ --no-relative --submodule=short -M [-w] --patch <range> -- <paths...>` call. Output exceeding 1 MiB fails with `413` so Central can bisect batches and omit oversized files. A plain directory inside the project returns `isGit: false`. |
| `switch-branch` | `branch`, optional `workspaceId`. Local-only branch switch with zero network access. Requires a clean working tree (`status --porcelain=v1 -z --untracked-files=normal --ignore-submodules=none`). Resolves an existing local branch (`source: "local"`) or creates a local tracking branch from an existing remote-tracking ref (`source: "remote"`, matching the longest configured remote name from `git remote`) without fetching. Already being on the target local branch returns immediately without writable mounts. Returns updated `branch`, `head`, and `source`. |

`worktrees-capability` takes `podUid` and `operation`. After the Pod UID check, a supporting bridge returns `204` with `X-AP-Workspace-Worktrees: 1`, `X-AP-Workspace-Git-Diff: 1`, and `X-AP-Workspace-Git-Switch-Branch: 1`. Central advertises each capability only after this probe succeeds for the admitted Pod. Reads and `switch-branch` on external linked checkouts require a registered `workspaceId`; for any linked worktree (`worktreeRoot != repoRoot`), the Worker verifies live worktree membership via `git worktree list` and matching common-dir.

Central uses `validate-branch` before saving a comparison base on the active Paseo-owned worktree record. It verifies the returned checkout and primary repository match the registered placement. Snapshot requests use that record's full ref as `base`; aliases of the same managed checkout use the owning record. Saving the comparison base does not change Git refs or checkout files.

Local Git operations in the table run in the Worker namespace with the checkout volume and Git runtime, without bridge or agent credentials, host configuration, system/global attributes, network access, hooks, pager, external diff drivers, or fsmonitor. They share the two-slot concurrency pool and five-second budget with `/v1/workspace/*`, and Git stdout exceeding 1 MiB fails with `413`. The checkout volume is read-only except for the minimal verified paths needed by a mutation: `create` and `rename-first-agent` mount only the verified repository metadata and destination; `switch-branch` mounts the checkout root on a primary checkout (re-mounting `/workspace/.paseo-worktrees` read-only whenever the checkout root is `/workspace` directly so switching branches cannot modify managed worktrees), or `[gitDir, worktreeRoot]` (local switch) / `[commonDir, worktreeRoot]` (remote-tracking switch) on a linked worktree after verifying `gitDir` is an immediate child directory of `<commonDir>/worktrees`. Unknown fields, invalid modes, invalid path lists, or invalid paths/refs return `400`, target mismatch `409`, and Git refusal `422` with a generic body and optional machine-readable `X-AP-Workspace-Git-Error` header (`dirty_working_tree`, `branch_not_found`) without leaking paths, refs, or Git stderr. A canceled mutation may already have changed Git; do not retry it against a different placement. Explicit non-goals: fetch, pull, push, forge lookups, change-request checkouts, worktree deletion, or resident `inotify` / file-watcher loops.
