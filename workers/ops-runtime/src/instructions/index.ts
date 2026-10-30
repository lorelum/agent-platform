import { createHash } from 'node:crypto';
import { lstat, readFile, readlink, open, rename, rm, realpath, mkdtemp } from 'node:fs/promises';
import { join } from 'node:path';
import { codexInstructions } from '../agents/codex/instructions.js';
import { ompInstructions } from '../agents/omp/instructions.js';
import { MAX_FRAME_BYTES } from '../ipc/index.js';
import type { IpcServer } from '../ipc/index.js';
import { connectLocalPaseo } from '../paseo/client.js';
import { reloadSessions } from '../paseo/reload.js';
import type { ReloadResult } from '../paseo/reload.js';

type Agent = 'codex' | 'omp';
type Receipt = { id: string; digest: string };
type Target = { root: string; nativePath: string; mount?: string; inspect: () => Promise<string> };
export type InstructionsDeps = {
 targets: Record<Agent, Target>;
 reload: (agent: Agent) => Promise<ReloadResult>;
 beforeWrite?: () => Promise<void>;
};
function record(v: unknown): v is Record<string, unknown> { return typeof v === 'object' && v !== null && !Array.isArray(v); }
async function durable(path: string, content: string): Promise<void> {
 const fd = await open(path, 'wx', 0o600);
 try { await fd.writeFile(content); await fd.sync(); } finally { await fd.close(); }
}
async function sync(root: string): Promise<void> {
 const fd = await open(root, 'r'); try { await fd.sync(); } finally { await fd.close(); }
}
async function inspect(target: Target) {
 const info = await lstat(target.root);
 if (!info.isDirectory() || info.isSymbolicLink() || await realpath(target.root) !== target.root) throw new Error('instructions-root-unavailable');
 if (target.mount && !(await readFile('/proc/self/mountinfo', 'utf8')).split('\n').some((line) => line.split(' ')[4] === target.mount)) throw new Error('instructions-volume-not-mounted');
 const path = join(target.root, 'AGENTS.md');
 if (path !== target.nativePath && await readlink(target.nativePath) !== path) throw new Error('instructions-native-layout-unavailable');
 // Refuse arbitrary symlink destinations; replacing a regular target does not follow it.
 try { if (!(await lstat(path)).isFile()) throw new Error('instructions-target-not-regular'); } catch (error) { if (!record(error) || error.code !== 'ENOENT') throw error; }
 const warning = await target.inspect();
 let receipt: Receipt | null = null;
 try {
  const receiptPath = join(target.root, '.platform-instructions-initial.json');
  const info = await lstat(receiptPath);
  if (!info.isFile() || info.size > 1024) throw new Error('instructions-receipt-invalid');
  const value: unknown = JSON.parse(await readFile(receiptPath, 'utf8'));
  if (!record(value) || typeof value.id !== 'string' || typeof value.digest !== 'string') throw new Error('instructions-receipt-invalid');
  receipt = { id: value.id, digest: value.digest };
 } catch (error) { if (!record(error) || error.code !== 'ENOENT') throw error; }
 const layout = createHash('sha256').update(JSON.stringify({ root: target.root, nativePath: target.nativePath, warning })).digest('hex');
 return { layout, warning, receipt };
}

/** The registration, not the connection, owns the single writer until IO and Reload finish. */
export function registerInstructionsOperations(server: IpcServer, deps: InstructionsDeps = {
 targets: { codex: codexInstructions, omp: ompInstructions },
 reload: (agent) => reloadSessions({ connect: connectLocalPaseo, operationWaitMs: 110_000, requestWaitMs: 30_000 }, agent),
}): void {
 let busy = false;
 server.on('instructions/inspect', async ({ agent }) => {
  if (agent !== 'codex' && agent !== 'omp') throw new Error('invalid-instructions-agent');
  return { ...await inspect(deps.targets[agent]), busy };
 });
 server.on('instructions/apply', async (params) => {
  if (busy) throw new Error('instructions-busy; retry explicitly');
  busy = true;
  try {
   const { agent, content, clear, reload, digest, layout, initializationId } = params;
   if ((agent !== 'codex' && agent !== 'omp') || typeof content !== 'string' || Buffer.byteLength(content) > 64 * 1024 || content.includes('\0') || typeof clear !== 'boolean' || typeof reload !== 'boolean' || digest !== createHash('sha256').update(content).digest('hex') || typeof layout !== 'string' || (clear && content !== '') ||
    (initializationId !== undefined && (typeof initializationId !== 'string' || !/^init-[0-9a-f]{24}$/.test(initializationId) || clear || reload))) throw new Error('invalid-instructions-request');
   const target = deps.targets[agent];
   const current = await inspect(target);
   if (layout !== current.layout) throw new Error('instructions-layout-changed; confirm again');
   if (initializationId && current.receipt) {
    if (current.receipt.id !== initializationId || current.receipt.digest !== digest) throw new Error('instructions-initialization-conflict');
    return { file: 'succeeded', receipt: current.receipt, adoption: 'unknown' };
   }
   await deps.beforeWrite?.();
   let staging: string | undefined;
   let file = 'unknown', reason = '';
   let receipt: Receipt | null = null;
   try {
    const path = join(target.root, 'AGENTS.md');
    // Recheck after a paused handler; no detached writes may escape the guard.
    if ((await inspect(target)).layout !== layout) throw new Error('instructions-layout-changed');
    if (clear) await rm(path, { force: true });
    else {
     staging = await mkdtemp(join(target.root, '.instructions-'));
     await durable(join(staging, 'AGENTS.md'), content);
     await rename(join(staging, 'AGENTS.md'), path);
    }
    await sync(target.root); file = 'succeeded';
    if (initializationId) {
     staging ??= await mkdtemp(join(target.root, '.instructions-'));
     receipt = { id: initializationId, digest };
     await durable(join(staging, 'receipt.json'), JSON.stringify(receipt));
     await rename(join(staging, 'receipt.json'), join(target.root, '.platform-instructions-initial.json'));
     await sync(target.root);
    }
   } catch { reason = file === 'succeeded' ? 'initialization-receipt-unconfirmed' : 'file-operation-unconfirmed'; receipt = null; }
   finally { if (staging) { try { await rm(staging, { recursive: true, force: true }); } catch { reason = 'staging-cleanup-failed'; } } }
   let native: ReloadResult | undefined;
   if (reload && file === 'succeeded') {
    try { native = await deps.reload(agent); } catch { reason = 'reload-unconfirmed'; }
   }
   const result = { file, reason, native, receipt, adoption: 'unknown' };
   if (Buffer.byteLength(JSON.stringify({ id: Number.MAX_SAFE_INTEGER, result })) >= MAX_FRAME_BYTES) return { file, reason: 'reload-response-exceeds-frame; outcomes-unconfirmed', receipt, adoption: 'unknown' };
   return result;
  } finally { busy = false; }
 });
}
