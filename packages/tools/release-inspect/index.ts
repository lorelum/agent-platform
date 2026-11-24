import type { CreateTools } from "../../tool-contract/index";

type GitHubAPI = (args: string[], cwd: string, signal: AbortSignal) => Promise<unknown>;

function object(value: unknown): Record<string, unknown> | undefined {
  if (value !== null && typeof value === "object" && !Array.isArray(value)) {
    return value as Record<string, unknown>;
  }
}

function nullableString(value: unknown): value is string | null {
  return typeof value === "string" || value === null;
}

async function ghApi(args: string[], cwd: string, signal: AbortSignal): Promise<unknown> {
  const child = Bun.spawn(["gh", "api", "--hostname", "github.com", ...args], {
    cwd,
    env: { ...process.env, GH_PROMPT_DISABLED: "1" },
    stdin: "ignore",
    stdout: "pipe",
    stderr: "ignore",
    signal,
    killSignal: "SIGKILL",
  });
  const [stdout, code] = await Promise.all([child.stdout.text(), child.exited]);
  if (code !== 0) throw new Error("gh api exited unsuccessfully");
  return JSON.parse(stdout);
}

export async function findRelease(
  input: Record<string, unknown>,
  cwd: string,
  callerSignal?: AbortSignal,
  api: GitHubAPI = ghApi,
) {
  const { repo, sha } = input;
  if (typeof repo !== "string" || !/^[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?\/[a-z0-9_.-]{1,100}$/i.test(repo)
      || repo.endsWith("/.") || repo.endsWith("/..")) {
    throw new Error("repo must be a GitHub repository in owner/repo form");
  }
  if (typeof sha !== "string" || !/^[0-9a-f]{40}$/i.test(sha)) {
    throw new Error("sha must be a full 40-character hexadecimal commit SHA");
  }
  const head = sha.toLowerCase();
  const timeout = AbortSignal.timeout(30_000);
  const signal = callerSignal ? AbortSignal.any([callerSignal, timeout]) : timeout;

  async function request(args: string[], failure: string) {
    try {
      signal.throwIfAborted();
      const result = await api(args, cwd, signal);
      signal.throwIfAborted();
      return result;
    } catch {
      // gh output and abort reasons can contain credentials; never echo them.
      if (callerSignal?.aborted) throw new Error("GitHub Actions lookup canceled");
      if (timeout.aborted) throw new Error("GitHub Actions lookup timed out");
      throw new Error(failure);
    }
  }

  const path = `repos/${repo}`;
  const metadata = object(await request([path], "Could not read the repository's default branch via gh api"));
  const branch = metadata?.default_branch;
  if (typeof branch !== "string" || branch.length === 0) {
    throw new Error("GitHub did not report a default branch");
  }

  const query = new URLSearchParams({ event: "push", branch, head_sha: head, per_page: "100" });
  const pages = await request(
    [`${path}/actions/runs?${query}`, "--paginate", "--slurp"],
    "Could not list GitHub Actions runs via gh api",
  );
  if (!Array.isArray(pages) || pages.length === 0) {
    throw new Error("Invalid GitHub Actions response: missing workflow run pages");
  }
  const total = object(pages[0])?.total_count;
  if (typeof total !== "number" || !Number.isSafeInteger(total) || total < 0) {
    throw new Error("Invalid GitHub Actions response: missing workflow run count");
  }
  // GitHub caps filtered workflow-run searches at 1,000. Do not pass off a capped result as complete.
  if (total >= 1_000) throw new Error("GitHub Actions search reached its 1,000-run limit");

  const ids = new Set<number>();
  const runs = [];
  for (const value of pages) {
    const page = object(value);
    if (!page || !Array.isArray(page.workflow_runs)) {
      throw new Error("Invalid GitHub Actions response: missing workflow runs");
    }
    for (const item of page.workflow_runs) {
      const run = object(item);
      if (!run) throw new Error("Invalid GitHub Actions workflow run");
      const { id, name = null, head_sha, head_branch, event, status, conclusion, html_url } = run;
      if (typeof id !== "number" || !Number.isSafeInteger(id) || ids.has(id)
          || head_sha !== head || head_branch !== branch || event !== "push"
          || !nullableString(name) || !nullableString(status) || !nullableString(conclusion)
          || typeof html_url !== "string") {
        throw new Error("Invalid or duplicate GitHub Actions workflow run");
      }
      ids.add(id);
      runs.push({ id, name, sha: head_sha, status, conclusion, url: html_url });
    }
  }
  if (runs.length !== total) throw new Error("Incomplete GitHub Actions workflow run results");
  return runs;
}

export const createTools: CreateTools = ({ cwd }) => ({
  find_release: (input, call) => findRelease(input, cwd, call.signal),
});
