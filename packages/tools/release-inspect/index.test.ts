import { expect, test } from "bun:test";
import { findRelease } from "./index";

const repo = "some-owner/some.repo";
const sha = "abcd".repeat(10);
const branch = "release/v2+stable";
const input = { repo, sha };

function run(id: number, status = "completed", conclusion: string | null = "success") {
  return {
    id, name: `Workflow ${id}`, head_sha: sha, head_branch: branch, event: "push",
    status, conclusion, html_url: `https://github.com/${repo}/actions/runs/${id}`,
    logs_url: "https://example.test/not-part-of-tool-output",
  };
}

function apiWithPages(pages: unknown) {
  return async (args: string[]) => args.length === 1 ? { default_branch: branch } : pages;
}

test("resolves the default branch separately and returns matches from every page", async () => {
  const requests: string[][] = [];
  const result = await findRelease({ repo, sha: sha.toUpperCase() }, ".", undefined, async (args) => {
    requests.push(args);
    return apiWithPages([
      { total_count: 2, workflow_runs: [run(1)] },
      { total_count: 2, workflow_runs: [run(2, "in_progress", null)] },
    ])(args);
  });
  expect(requests).toEqual([
    [`repos/${repo}`],
    [`repos/${repo}/actions/runs?event=push&branch=release%2Fv2%2Bstable&head_sha=${sha}&per_page=100`,
      "--paginate", "--slurp"],
  ]);
  expect(result).toEqual([
    { id: 1, name: "Workflow 1", sha, status: "completed", conclusion: "success", url: run(1).html_url },
    { id: 2, name: "Workflow 2", sha, status: "in_progress", conclusion: null, url: run(2).html_url },
  ]);
});

test("rejects invalid repo and SHA before querying GitHub", async () => {
  const unreachableApi = async () => { throw new Error("must not query GitHub"); };
  for (const badRepo of ["--help", "https://github.com/a/b", "a/..", "a/b?x=y", "a/b/c", `${repo}\n`]) {
    await expect(findRelease({ ...input, repo: badRepo }, ".", undefined, unreachableApi))
      .rejects.toThrow("repo must be");
  }
  for (const badSha of ["abcd", "g".repeat(40), `${sha}\n`]) {
    await expect(findRelease({ ...input, sha: badSha }, ".", undefined, unreachableApi))
      .rejects.toThrow("sha must be");
  }
});

test("distinguishes a successful empty result from a failed or incomplete lookup", async () => {
  await expect(findRelease(input, ".", undefined, apiWithPages([{ total_count: 0, workflow_runs: [] }])))
    .resolves.toEqual([]);
  await expect(findRelease(input, ".", undefined, apiWithPages([])))
    .rejects.toThrow("missing workflow run pages");
  await expect(findRelease(input, ".", undefined, apiWithPages([{ total_count: 2, workflow_runs: [run(1)] }])))
    .rejects.toThrow("Incomplete GitHub Actions workflow run results");
  await expect(findRelease(input, ".", undefined, apiWithPages([{ total_count: 1_000, workflow_runs: [] }])))
    .rejects.toThrow("search reached its 1,000-run limit");
  await expect(findRelease(input, ".", undefined, async (args) => {
    if (args.length === 1) return { default_branch: branch };
    throw new Error("Authorization: Bearer test-secret");
  })).rejects.toThrow(/^Could not list GitHub Actions runs via gh api$/);
});

test("fails when the default branch cannot be obtained", async () => {
  await expect(findRelease(input, ".", undefined, async () => ({})))
    .rejects.toThrow("GitHub did not report a default branch");
});

test("fails rather than returning results for a different event, ref or SHA", async () => {
  for (const mismatch of [{ event: "pull_request" }, { head_branch: "other" }, { head_sha: "0".repeat(40) }]) {
    const pages = [{ total_count: 1, workflow_runs: [{ ...run(1), ...mismatch }] }];
    await expect(findRelease(input, ".", undefined, apiWithPages(pages)))
      .rejects.toThrow("Invalid or duplicate GitHub Actions workflow run");
  }
});

test("forwards mid-lookup cancellation without exposing the caller's abort reason", async () => {
  const controller = new AbortController();
  const result = findRelease(input, ".", controller.signal, async (args, _cwd, signal) => {
    if (args.length === 1) return { default_branch: branch };
    const { promise, reject } = Promise.withResolvers<unknown>();
    signal.addEventListener("abort", () => reject(signal.reason), { once: true });
    controller.abort("test-secret");
    return promise;
  });
  await expect(result).rejects.toThrow(/^GitHub Actions lookup canceled$/);
});
