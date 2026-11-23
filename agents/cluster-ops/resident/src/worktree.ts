import { mkdtempSync, rmSync, realpathSync, lstatSync, writeFileSync, mkdirSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, isAbsolute, join, relative, resolve } from 'node:path';
import { oid, repoName, run } from './command';

export const git = (cwd: string, args: string[], options?: Parameters<typeof run>[3]) =>
  run('git', ['-c', 'core.hooksPath=/dev/null', '-c', 'core.fsmonitor=false', ...args], cwd, options);

export function repository(cwd: string) {
  const root = realpathSync(git(cwd, ['rev-parse', '--show-toplevel']).trim());
  if (root !== realpathSync(cwd)) throw new Error('Open the session at the root of the actual task worktree');
  const origin = git(cwd, ['remote', 'get-url', 'origin']).trim();
  const repo = origin.replace(/^https:\/\/github\.com\//, '').replace(/\.git$/, '');
  if (!origin.startsWith('https://github.com/') || !repoName.test(repo)) throw new Error('Use a GitHub HTTPS origin');
  return repo;
}

export function taskBranch(cwd: string) {
  const ref = git(cwd, ['symbolic-ref', '--quiet', 'HEAD']).trim();
  if (!/^refs\/heads\/cluster-ops\/[a-z0-9][a-z0-9-]{7,80}$/.test(ref)) throw new Error('Open a dedicated cluster-ops task branch');
  return ref.slice('refs/heads/'.length);
}

export function remoteHead(cwd: string, repo: string, branch: string) {
  const ref = `refs/heads/${branch}`;
  const row = git(cwd, ['ls-remote', `https://github.com/${repo}.git`, ref]).trim();
  if (!row) return undefined;
  const [sha, name] = row.split('\t');
  if (!oid.test(sha) || name !== ref) throw new Error('Unexpected remote branch response');
  return sha;
}

export function head(cwd: string) {
  return git(cwd, ['rev-parse', 'HEAD']).trim();
}

export function parents(cwd: string, sha: string) {
  return git(cwd, ['show', '--no-patch', '--format=%P', sha]).trim().split(' ').filter(Boolean);
}

export function snapshot(cwd: string, base: string) {
  const temp = mkdtempSync(join(tmpdir(), 'cluster-ops-index-'));
  const env = { GIT_INDEX_FILE: join(temp, 'index') };
  try {
    git(cwd, ['read-tree', 'HEAD'], { env });
    git(cwd, ['add', '-A', '--', '.'], { env });
    const tree = git(cwd, ['write-tree'], { env }).trim();
    const patch = diff(cwd, base, tree);
    return { tree, patch };
  } finally {
    rmSync(temp, { recursive: true, force: true });
  }
}

export function diff(cwd: string, base: string, tree: string) {
  const patch = git(cwd, ['diff', '--no-ext-diff', '--no-textconv', '--no-color', '--full-index', '--binary', '--no-renames', base, tree, '--']);
  if (patch.length > 36_000 || /^GIT binary patch$/m.test(patch) || /^(?:new file|new|old|deleted file) mode (?:120000|160000)$/m.test(patch)) {
    throw new Error('Changes must be fully reviewable text; split or hand off this proposal');
  }
  return patch;
}

function inWorktree(cwd: string, path: string) {
  const root = realpathSync(cwd);
  if (path.includes('\\') || isAbsolute(path) || path.split('/').some(part => !part || part === '.' || part === '..' || part.toLowerCase() === '.git' || part.endsWith('.') || part.endsWith(' ') || part.includes(':'))) {
    throw new Error('Expected a relative repository file path');
  }
  const file = resolve(root, path);
  const rel = relative(root, file);
  if (!rel || rel.startsWith('..') || isAbsolute(rel)) throw new Error('File outside worktree');
  let entry = root;
  for (const part of path.split('/')) {
    entry = join(entry, part);
    const stat = lstatSync(entry, { throwIfNoEntry: false });
    if (stat?.isSymbolicLink() || (stat?.isFile() && stat.nlink !== 1)) throw new Error('Linked file is outside the tool boundary');
  }
  return file;
}

export function readSource(cwd: string, revision: string, path?: string, offset = 0) {
  if (!oid.test(revision)) throw new Error('Use a full source commit SHA');
  if (path) inWorktree(cwd, path);
  const data = path ? git(cwd, ['show', `${revision}:${path}`]) : git(cwd, ['ls-tree', '-r', '--name-only', revision]);
  const end = offset + 36_000;
  return end < data.length ? { text: data.slice(offset, end), truncated: true, nextOffset: end } : data.slice(offset);
}

export function prepare(cwd: string, path: string, text: string) {
  repository(cwd);
  taskBranch(cwd);
  const file = inWorktree(cwd, path);
  mkdirSync(dirname(file), { recursive: true });
  writeFileSync(file, text, 'utf8');
}

export function recordCommit(cwd: string, branch: string, base: string, tree: string, subject: string) {
  const sha = git(cwd, ['commit-tree', tree, '-p', base, '-m', subject]).trim();
  git(cwd, ['update-ref', `refs/heads/${branch}`, sha, base]);
  git(cwd, ['read-tree', '--reset', sha]);
  return sha;
}
