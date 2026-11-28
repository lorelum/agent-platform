import { createHash } from 'node:crypto';
import { lstat, stat, readdir, readFile, readlink, mkdir, mkdtemp, open, rename, rm } from 'node:fs/promises';
import { join, dirname } from 'node:path';
import { gunzipSync } from 'node:zlib';
import type { IpcServer } from '../ipc/index.js';
import { connectReloadPaseo } from '../paseo/client.js';
import type { NativeReloadDeps, ReloadResult, ReloadStatus } from '../paseo/reload.js';
import { reloadSessions, summarizeReload } from '../paseo/reload.js';

type File = { path: string; mode: number; data: string };
type Content = { directory: string; files: File[] };
type Receipt = { id: string; digest: string };
type Item = { directory: string; action: 'replace'; status: 'succeeded' | 'failed' | 'unknown'; reason?: string };
export type SkillsDeps = {
 root: string;
 nativePath: string;
 providers: () => Promise<('codex' | 'omp')[]>;
 reload: (provider: 'codex' | 'omp') => Promise<ReloadResult>;
 // Test seam for pausing actual IO while a new IPC connection takes ownership.
 beforeWrite?: () => Promise<void>;
};
function record(value: unknown): value is Record<string, unknown> { return typeof value === 'object' && value !== null && !Array.isArray(value); }
const directoryPattern = /^[a-z0-9][a-z0-9._-]{0,62}$/;
function safePath(value: string): boolean {
 return Buffer.byteLength(value) <= 240 && !/[\\:\x00-\x1f\x7f]/.test(value) &&
  value.split('/').every((part) => part !== '' && part !== '.' && part !== '..');
}
async function syncDirectory(path: string): Promise<void> {
 const handle = await open(path, 'r');
 try { await handle.sync(); } finally { await handle.close(); }
}
async function writeDurable(path: string, data: Buffer, mode: number): Promise<void> {
 const handle = await open(path, 'wx', mode);
 try { await handle.writeFile(data); await handle.sync(); } finally { await handle.close(); }
}
async function inspect(deps: SkillsDeps): Promise<{ providers: ('codex' | 'omp')[]; receipt: Receipt | null }> {
 const root = await lstat(deps.root);
 const skills = await lstat(join(deps.root, 'skills'));
 if (!root.isDirectory() || root.isSymbolicLink() || !skills.isDirectory() || skills.isSymbolicLink() ||
  await readlink(deps.nativePath) !== join(deps.root, 'skills')) throw new Error('skills-layout-unavailable');
 if (deps.root === '/var/lib/worker-content' && !(await readFile('/proc/self/mountinfo', 'utf8')).split('\n').some((line) => line.split(' ')[4] === deps.root)) throw new Error('skills-volume-not-mounted');
 let receipt: Receipt | null = null;
 try {
  const receiptPath = join(deps.root, 'initialization.json');
  const stat = await lstat(receiptPath);
  if (!stat.isFile() || stat.size > 1024) throw new Error('invalid-initialization-receipt');
  const value: unknown = JSON.parse(await readFile(receiptPath, 'utf8'));
  if (!record(value) || typeof value.id !== 'string' || typeof value.digest !== 'string' || !/^[0-9a-f]{64}$/.test(value.digest)) throw new Error('invalid-initialization-receipt');
  receipt = { id: value.id, digest: value.digest };
 } catch (error) {
  if (!record(error) || error.code !== 'ENOENT') throw new Error('initialization-receipt-unavailable');
 }
 return { providers: await deps.providers(), receipt };
}
async function inventory(root: string): Promise<string[]> {
 const names: string[] = [];
 for (const entry of await readdir(join(root, 'skills'), { withFileTypes: true })) {
  if (!entry.isDirectory() && !entry.isSymbolicLink()) continue;
  try {
   if ((await stat(join(root, 'skills', entry.name, 'SKILL.md'))).isFile()) names.push(entry.name);
  } catch (error) {
   if (!record(error) || error.code !== 'ENOENT' && error.code !== 'ENOTDIR') throw error;
  }
 }
 return names.sort();
}
function unpack(encoded: unknown, digest: string): Content[] {
 if (typeof encoded !== 'string' || encoded.length > Math.ceil(2 * 1024 * 1024 / 3) * 4 || !/^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(encoded)) throw new Error('invalid-skills-package');
 const compressed = Buffer.from(encoded, 'base64');
 if (compressed.length > 2 * 1024 * 1024) throw new Error('skills-compressed-limit');
 const raw = gunzipSync(compressed, { maxOutputLength: 8 * 1024 * 1024 });
 if (createHash('sha256').update(raw).digest('hex') !== digest) throw new Error('skills-digest-mismatch');
 const value: unknown = JSON.parse(raw.toString('utf8'));
 if (!Array.isArray(value)) throw new Error('invalid-skills-package');
 const directories = new Set<string>();
 const result: Content[] = [];
 let count = 0, total = 0;
 for (const content of value) {
  if (!record(content) || typeof content.directory !== 'string' || !directoryPattern.test(content.directory) || directories.has(content.directory) || !Array.isArray(content.files)) throw new Error('invalid-skills-target');
  directories.add(content.directory);
  const paths = new Set<string>();
  const files: File[] = [];
  for (const file of content.files) {
   if (!record(file) || typeof file.path !== 'string' || !safePath(file.path) || paths.has(file.path) || (file.mode !== 0o644 && file.mode !== 0o755) || typeof file.data !== 'string' || !/^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(file.data)) throw new Error('invalid-skills-file');
   paths.add(file.path); count++;
   const length = Buffer.from(file.data, 'base64').length; total += length;
   if (count > 1024 || length > 2 * 1024 * 1024 || total > 8 * 1024 * 1024) throw new Error('skills-expanded-limit');
   files.push({ path: file.path, mode: file.mode, data: file.data });
  }
  for (const name of paths) {
   const components = name.split('/'); components.pop();
   while (components.length) { if (paths.has(components.join('/'))) throw new Error('skills-file-ancestor'); components.pop(); }
  }
  if (!paths.has('SKILL.md')) throw new Error('missing-SKILL.md');
  result.push({ directory: content.directory, files });
 }
 return result;
}

/** One registration owns the guard across every authenticated IPC connection. */
export function registerSkillsOperations(server: IpcServer, deps?: SkillsDeps): void {
 const native: NativeReloadDeps = { connect: connectReloadPaseo, operationWaitMs: 110_000, requestWaitMs: 30_000 };
 deps ??= {
  root: '/var/lib/worker-content', nativePath: '/root/.agents/skills',
  providers: async () => {
   const installed: ('codex' | 'omp')[] = [];
   for (const provider of ['codex', 'omp'] as const) {
    const binary = provider === 'codex' ? '/opt/agents/codex/node_modules/.bin/codex' : '/opt/agents/omp/bin/omp';
    try { if ((await stat(binary)).isFile()) installed.push(provider); }
    catch (error) { if (!record(error) || error.code !== 'ENOENT') throw new Error('installed-provider-inspection-failed'); }
   }
   return installed;
  },
  reload: (provider) => reloadSessions(native, provider),
 };
 const operations = deps;
 let busy = false;
 server.on('skills/inspect', async () => ({ ...await inspect(operations), busy }));
 server.on('skills/inventory', async () => {
  await inspect(operations);
  return { skills: await inventory(operations.root) };
 });
 server.on('skills/apply', async (params) => {
  if (busy) throw new Error('skills-busy; retry explicitly');
  busy = true;
  try {
   const { digest, initializationId, reload } = params;
   if (typeof digest !== 'string' || !/^[0-9a-f]{64}$/.test(digest) || typeof reload !== 'boolean' ||
    (initializationId !== undefined && (typeof initializationId !== 'string' || !/^init-[0-9a-f]{24}$/.test(initializationId)))) throw new Error('invalid-skills-request');
   const contents = unpack(params.package, digest);
   const current = await inspect(operations);
   if (initializationId && current.receipt) {
    if (current.receipt.id !== initializationId || current.receipt.digest !== digest) throw new Error('initialization-receipt-conflict');
    return { items: contents.map((content) => ({ directory: content.directory, action: 'replace', status: 'succeeded' })), receipt: current.receipt };
   }
   await operations.beforeWrite?.();
   const items: Item[] = [];
   for (const content of contents) {
    let staging: string | undefined;
    const item: Item = { directory: content.directory, action: 'replace', status: 'failed' }; items.push(item);
    try {
     staging = await mkdtemp(join(operations.root, '.skills-'));
     for (const file of content.files) {
      const target = join(staging, file.path);
      await mkdir(dirname(target), { recursive: true });
      await writeDurable(target, Buffer.from(file.data, 'base64'), file.mode);
     }
     // Newly created directories contain only validated regular files; never merge into Pod paths.
     const directories = new Set<string>();
     for (const file of content.files) {
      let parent = dirname(file.path);
      while (parent !== '.') { directories.add(parent); parent = dirname(parent); }
     }
     for (const directory of [...directories].sort((a, b) => b.length - a.length)) await syncDirectory(join(staging, directory));
     await syncDirectory(staging);
     const target = join(operations.root, 'skills', content.directory);
     await rm(target, { recursive: true, force: true });
     await rename(staging, target); staging = undefined;
     await syncDirectory(join(operations.root, 'skills')); await syncDirectory(operations.root);
     item.status = 'succeeded';
    } catch { item.reason = 'replace-failed'; }
    finally { if (staging) { try { await rm(staging, { recursive: true, force: true }); } catch { item.reason = 'replace-and-staging-cleanup-failed'; } } }
   }
   let receipt: Receipt | null = null;
   if (initializationId && items.every((item) => item.status === 'succeeded')) {
    receipt = { id: initializationId, digest };
    const pending = join(operations.root, '.initialization.next');
    try {
     await rm(pending, { force: true }); await writeDurable(pending, Buffer.from(JSON.stringify(receipt)), 0o644);
     await rename(pending, join(operations.root, 'initialization.json')); await syncDirectory(operations.root);
    } catch { receipt = null; }
   }
   let reloadStatus: ReloadStatus | undefined;
   if (reload) {
    reloadStatus = current.providers.length ? 'completed' : 'unknown';
    for (const provider of current.providers) {
     let status: ReloadStatus = 'unknown';
     try { status = summarizeReload(await operations.reload(provider)); } catch { /* No replay after an unconfirmed native operation. */ }
     if (status === 'partial' || reloadStatus === 'partial') reloadStatus = 'partial';
     else if (status === 'unknown') reloadStatus = 'unknown';
    }
   }
   return { items, reloadStatus, receipt };
  } finally { busy = false; }
 });
}
