import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { PassThrough } from 'node:stream';
import { mkdtemp, mkdir, readFile, writeFile, rm, symlink } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setImmediate } from 'node:timers/promises';
import { IpcServer } from '../ipc/index.js';
import { registerInstructionsOperations } from './index.js';
import type { InstructionsDeps } from './index.js';

function record(v: unknown): v is Record<string, unknown> { return typeof v === 'object' && v !== null && !Array.isArray(v); }
function connection(server: IpcServer) {
 const input = new PassThrough(), output = new PassThrough(); let id = 0;
 server.attach(input, output, () => { input.destroy(); output.destroy(); });
 return {
  input,
  close() { input.destroy(); output.destroy(); },
  async call(method: string, params: Record<string, unknown>) {
   const result = new Promise<Record<string, unknown>>((resolve) => output.once('data', (data: Buffer) => { const frame: unknown = JSON.parse(data.toString()); assert.ok(record(frame)); resolve(frame); }));
   input.write(JSON.stringify({ id: ++id, method, params }) + '\n'); return result;
  },
 };
}
async function fixture() {
 const root = await mkdtemp(join(tmpdir(), 'ap-instructions-336-'));
 const codex = join(root, 'codex'), omp = join(root, 'omp'), nativePath = join(root, 'native-omp');
 await mkdir(codex); await mkdir(omp); await symlink(join(omp, 'AGENTS.md'), nativePath);
 const server = new IpcServer('instructions-test'); const reloads: string[] = [];
 const deps: InstructionsDeps = { targets: { codex: { root: codex, nativePath: join(codex, 'AGENTS.md'), inspect: async () => 'override retained' }, omp: { root: omp, nativePath, inspect: async () => 'native selection' } }, reload: async (agent) => { reloads.push(agent); return { discovery: { status: 'succeeded' }, directories: [], sessions: [] }; } };
 return { root, codex, omp, server, deps, reloads };
}
const linux = { skip: process.platform !== 'linux' ? 'Requires Linux fsync and final native symlink layout' : false };
test('exact replacement, empty file and explicit clear preserve unrelated native sources and the other agent', linux, async (t) => {
 const f = await fixture(); t.after(() => rm(f.root, { recursive: true, force: true })); registerInstructionsOperations(f.server, f.deps);
 const client = connection(f.server); t.after(() => client.close());
 await writeFile(join(f.codex, 'AGENTS.override.md'), 'override'); await writeFile(join(f.omp, 'AGENTS.md'), 'other agent');
 const state = await client.call('instructions/inspect', { agent: 'codex' }); assert.ok(record(state.result));
 const base = { agent: 'codex', layout: state.result.layout, clear: false, reload: false };
 for (const content of ['full replacement <>& 中文', '']) {
  await writeFile(join(f.codex, 'AGENTS.md'), 'Pod local edit');
  const result = await client.call('instructions/apply', { ...base, content, digest: createHash('sha256').update(content).digest('hex') });
  assert.ok(record(result.result)); assert.equal(result.result.file, 'succeeded'); assert.equal(result.result.adoption, 'unknown');
  assert.equal(await readFile(join(f.codex, 'AGENTS.md'), 'utf8'), content);
 }
 assert.deepEqual(f.reloads, []);
 await client.call('instructions/apply', { ...base, content: '', digest: createHash('sha256').update('').digest('hex'), clear: true });
 await assert.rejects(readFile(join(f.codex, 'AGENTS.md')), { code: 'ENOENT' });
 assert.equal(await readFile(join(f.codex, 'AGENTS.override.md'), 'utf8'), 'override'); assert.equal(await readFile(join(f.omp, 'AGENTS.md'), 'utf8'), 'other agent');
});
test('lost IPC connection cannot release the old writer; initialization receipt preserves later local changes', linux, async (t) => {
 const f = await fixture(); t.after(() => rm(f.root, { recursive: true, force: true }));
 const entered = Promise.withResolvers<void>(), release = Promise.withResolvers<void>();
 f.deps.beforeWrite = async () => { entered.resolve(); await release.promise; }; registerInstructionsOperations(f.server, f.deps);
 const old = connection(f.server); const inspected = await old.call('instructions/inspect', { agent: 'omp' }); assert.ok(record(inspected.result));
 const req = { agent: 'omp', layout: inspected.result.layout, content: 'first', digest: createHash('sha256').update('first').digest('hex'), clear: false, reload: false, initializationId: 'init-000000000000000000000336' };
 old.input.write(JSON.stringify({ id: 2, method: 'instructions/apply', params: req }) + '\n'); await entered.promise; old.close();
 const current = connection(f.server); t.after(() => current.close());
 const conflict = await current.call('instructions/apply', { ...req, initializationId: undefined }); assert.ok(conflict.error);
 release.resolve(); let complete = false;
 for (let i = 0; i < 1000; i++) { const response = await current.call('instructions/inspect', { agent: 'omp' }); if (record(response.result) && !response.result.busy) { complete = true; break; } await setImmediate(); }
 assert.ok(complete); assert.equal(await readFile(join(f.omp, 'AGENTS.md'), 'utf8'), 'first');
 await writeFile(join(f.omp, 'AGENTS.md'), 'Pod modification');
 const repeated = await current.call('instructions/apply', req); assert.ok(record(repeated.result)); assert.equal(repeated.result.file, 'succeeded');
 assert.equal(await readFile(join(f.omp, 'AGENTS.md'), 'utf8'), 'Pod modification');
});
