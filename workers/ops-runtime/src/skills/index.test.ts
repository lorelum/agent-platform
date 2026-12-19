import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { gzipSync } from 'node:zlib';
import { PassThrough } from 'node:stream';
import { mkdtemp, mkdir, readdir, readFile, writeFile, rm, symlink, chmod } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setTimeout } from 'node:timers/promises';
import { IpcServer } from '../ipc/index.js';
import { registerSkillsOperations } from './index.js';
import type { SkillsDeps } from './index.js';
import { reloadSessions, summarizeReload } from '../paseo/reload.js';
import type { ReloadResult } from '../paseo/reload.js';
import { reloadFixture } from '../paseo/reload-test-fixture.js';

function frame(value: unknown): value is Record<string, unknown> {
 return typeof value === 'object' && value !== null && !Array.isArray(value);
}
function connection(server: IpcServer) {
 const input = new PassThrough(), output = new PassThrough();
 server.attach(input, output, () => { input.destroy(); output.destroy(); });
 let sequence = 0;
 return {
  input,
  close() { input.destroy(); output.destroy(); },
  async call(method: string, params: Record<string, unknown> = {}): Promise<Record<string, unknown>> {
   const id = ++sequence;
   const response = new Promise<Record<string, unknown>>((resolve) => output.once('data', (data: Buffer) => {
    const value: unknown = JSON.parse(data.toString());
    assert.ok(frame(value)); resolve(value);
   }));
   input.write(JSON.stringify({ id, method, params }) + '\n');
   return response;
  },
 };
}
function packet(files = [{ path: 'SKILL.md', mode: 420, data: Buffer.from('original').toString('base64') }, { path: 'references/helper', mode: 420, data: Buffer.from('helper-bytes').toString('base64') }], directories = ['demo']) {
 const raw = Buffer.from(JSON.stringify(directories.map((directory) => ({ directory, files }))));
 return { package: gzipSync(raw).toString('base64'), digest: createHash('sha256').update(raw).digest('hex'), reload: false };
}
async function layout() {
 const scratch = await mkdtemp(join(tmpdir(), 'ap-skills-334-'));
 const root = join(scratch, 'volume'), nativePath = join(scratch, 'native');
 await mkdir(join(root, 'skills'), { recursive: true }); await symlink(join(root, 'skills'), nativePath, process.platform === 'win32' ? 'junction' : 'dir');
 const reloads: string[] = [];
 const native = reloadFixture('codex');
 const deps: SkillsDeps = {
  root, nativePath, providers: async () => ['codex', 'omp'],
  reload: { operationWaitMs: 1000, requestWaitMs: 50, connect: async () => { reloads.push('connect'); return native.client; } },
 };
 const server = new IpcServer('test');
 return { scratch, root, deps, server, reloads, native };
}
const linux = { skip: process.platform !== 'linux' ? 'Requires Linux directory fsync and native symlink layout; exercised in isolated Linux container.' : false };
test('lost response retains actual write; new connection rejects overlap until old handler finishes', linux, async (t) => {
 const f = await layout(); t.after(() => rm(f.scratch, { recursive: true, force: true }));
 const entered = Promise.withResolvers<void>(), release = Promise.withResolvers<void>();
 f.deps.beforeWrite = async () => { entered.resolve(); await release.promise; };
 registerSkillsOperations(f.server, f.deps);
 await mkdir(join(f.root, 'skills', 'unrelated')); await writeFile(join(f.root, 'skills', 'unrelated', 'keep'), 'keep');
 const old = connection(f.server);
 old.input.write(JSON.stringify({ id: 1, method: 'skills/apply', params: packet() }) + '\n');
 await entered.promise; old.close();
 const current = connection(f.server); t.after(() => current.close());
 const rejected = await current.call('skills/apply', packet());
 assert.ok(rejected.error && JSON.stringify(rejected.error).includes('skills-busy'));
 release.resolve();
 let finished = false;
 const deadline = Date.now() + 5000;
 while (Date.now() < deadline) { const state = await current.call('skills/inspect'); if (JSON.stringify(state.result).includes('"busy":false')) { finished = true; break; } await setTimeout(10); }
 assert.ok(finished, 'old filesystem handler never released its guard');
 assert.equal(await readFile(join(f.root, 'skills', 'demo', 'references', 'helper'), 'utf8'), 'helper-bytes');
 assert.equal(await readFile(join(f.root, 'skills', 'unrelated', 'keep'), 'utf8'), 'keep');
 assert.deepEqual(f.reloads, []);
});
test('initial completion receipt never overwrites later Pod modifications', linux, async (t) => {
 const f = await layout(); t.after(() => rm(f.scratch, { recursive: true, force: true })); registerSkillsOperations(f.server, f.deps);
 const client = connection(f.server); t.after(() => client.close());
 const request = { ...packet(), initializationId: 'init-000000000000000000000001' };
 const applied = await client.call('skills/apply', request); assert.equal(applied.error, undefined);
 const saved = JSON.parse(await readFile(join(f.root, 'initialization.json'), 'utf8')); assert.equal(saved.id, request.initializationId); assert.equal(saved.digest, request.digest);
 await writeFile(join(f.root, 'skills', 'demo', 'SKILL.md'), 'Pod modified');
 await symlink('broken', join(f.root, 'skills', 'broken'), 'dir');
 const inspection = await client.call('skills/inspect');
 assert.ok(frame(inspection.result)); assert.deepEqual(inspection.result.receipt, saved);
 const recovered = await client.call('skills/apply', request); assert.equal(recovered.error, undefined);
 assert.equal(await readFile(join(f.root, 'skills', 'demo', 'SKILL.md'), 'utf8'), 'Pod modified');
 const unrelated = await client.call('skills/apply', packet(undefined, ['other'])); assert.equal(unrelated.error, undefined);
 assert.equal(await readFile(join(f.root, 'skills', 'other', 'SKILL.md'), 'utf8'), 'original');
 const inventory = await client.call('skills/inventory');
 assert.ok(frame(inventory.error)); assert.equal(inventory.error.code, -32000);
 assert.deepEqual(f.reloads, []);
});
test('successive batches preserve other skills and replace same-name directories completely', linux, async (t) => {
 const f = await layout(); t.after(() => rm(f.scratch, { recursive: true, force: true })); registerSkillsOperations(f.server, f.deps);
 const client = connection(f.server); t.after(() => client.close());
 await mkdir(join(f.root, 'skills', 'local')); await writeFile(join(f.root, 'skills', 'local', 'SKILL.md'), 'user-installed');
 const first = await client.call('skills/apply', packet(undefined, ['foo', 'bar'])); assert.equal(first.error, undefined);
 await writeFile(join(f.root, 'skills', 'bar', 'local-only'), 'extra');
 for (const provider of ['codex', 'omp']) f.native.agents.set(provider, { id: provider, provider, cwd: '/workspace', workspaceId: 'fixture', labels: {} });
 f.native.client.refreshActiveAgent = async (id) => {
  f.native.reloaded.push(id);
  return id === 'codex' ? 'rejected' : 'refreshed';
 };
 const second = await client.call('skills/apply', { ...packet([{ path: 'SKILL.md', mode: 420, data: Buffer.from('updated').toString('base64') }], ['bar', 'baz']), reload: true });
 assert.equal(second.error, undefined);
 assert.ok(frame(second.result)); assert.equal(second.result.reloadStatus, 'partial');
 assert.equal(await readFile(join(f.root, 'skills', 'foo', 'references', 'helper'), 'utf8'), 'helper-bytes');
 assert.equal(await readFile(join(f.root, 'skills', 'local', 'SKILL.md'), 'utf8'), 'user-installed');
 for (const directory of ['bar', 'baz']) assert.equal(await readFile(join(f.root, 'skills', directory, 'SKILL.md'), 'utf8'), 'updated');
 await assert.rejects(readFile(join(f.root, 'skills', 'bar', 'local-only')), { code: 'ENOENT' });
 await assert.rejects(readFile(join(f.root, 'skills', 'bar', 'references', 'helper')), { code: 'ENOENT' });
 assert.deepEqual(f.reloads, ['connect']);
 assert.deepEqual(f.native.reloaded, ['codex', 'omp']);
});
test('invalid Skill packages preserve existing and absent targets and leave no receipt', async (t) => {
 const f = await layout(); t.after(() => rm(f.scratch, { recursive: true, force: true })); registerSkillsOperations(f.server, f.deps);
 const client = connection(f.server); t.after(() => client.close());
 const skills = join(f.root, 'skills');
 await mkdir(join(skills, 'demo'));
 await writeFile(join(skills, 'demo', 'SKILL.md'), 'original');
 const raw = Buffer.alloc(8 * 1024 * 1024 + 1, 0x20);
 const good = packet(undefined, ['new', 'demo']);
 for (const [request, error] of [
  [{ ...good, digest: '0'.repeat(64) }, /skills-digest-mismatch/],
  [{ ...good, package: gzipSync(raw).toString('base64'), digest: createHash('sha256').update(raw).digest('hex') }, /larger than/],
  [packet([{ path: 'SKILL.md', mode: 420, data: Buffer.alloc(2 * 1024 * 1024 + 1).toString('base64') }]), /skills-expanded-limit/],
  [packet([{ path: 'SKILL.md', mode: 420, data: 'eA==' }, { path: '../escape', mode: 420, data: 'eA==' }]), /invalid-skills-file/],
 ] as const) {
  const result = await client.call('skills/apply', { ...request, initializationId: 'init-000000000000000000000001', reload: true });
  assert.match(JSON.stringify(result.error), error);
  assert.equal(await readFile(join(skills, 'demo', 'SKILL.md'), 'utf8'), 'original');
  assert.deepEqual(await readdir(skills), ['demo']);
  assert.deepEqual(await readdir(f.root), ['skills']);
 }
 assert.deepEqual(f.reloads, []);
});
test('partial filesystem failure preserves per-directory outcomes and never writes a complete initialization receipt', { skip: process.platform !== 'linux' || process.getuid?.() === 0 ? 'Requires non-root Linux permission fault; run the image test as UID 65534.' : false }, async (t) => {
 const f = await layout(), blocked = join(f.root, 'skills', 'blocked');
 await mkdir(blocked); await writeFile(join(blocked, 'keep'), 'not-replaced'); await chmod(blocked, 0);
 t.after(async () => { await chmod(blocked, 0o700); await rm(f.scratch, { recursive: true, force: true }); });
 registerSkillsOperations(f.server, f.deps);
 const client = connection(f.server); t.after(() => client.close());
 const response = await client.call('skills/apply', { ...packet(undefined, ['demo', 'blocked']), initializationId: 'init-000000000000000000000002' });
 assert.ok(frame(response.result)); assert.ok(Array.isArray(response.result.items));
 assert.deepEqual(response.result.items.map((item: unknown) => { assert.ok(frame(item)); return [item.directory, item.action, item.status]; }), [['demo', 'replace', 'succeeded'], ['blocked', 'replace', 'failed']]);
 assert.equal(await readFile(join(f.root, 'skills', 'demo', 'references', 'helper'), 'utf8'), 'helper-bytes');
 await assert.rejects(readFile(join(f.root, 'initialization.json')), { code: 'ENOENT' });
 await chmod(blocked, 0o700); assert.equal(await readFile(join(blocked, 'keep'), 'utf8'), 'not-replaced');
});
test('skills reuse pagination and scope recheck without touching catalog model confirmation', async () => {
 const f = reloadFixture('codex');
 for (const agent of [{ id: 'a' }, { id: 'b', cwd: '/b' }, { id: 'archived', archivedAt: 'now' }, { id: 'internal', internal: true }, { id: 'child', labels: { 'paseo.parent-agent-id': 'a' } }, { id: 'other', provider: 'omp' }]) f.agents.set(agent.id, { provider: 'codex', cwd: '/workspace', workspaceId: 'ws-fixture', labels: {}, ...agent });
 f.client.listProviderModels = async () => { throw new Error('skills must not inspect model catalogs'); };
 f.client.refreshProvidersSnapshot = async () => { throw new Error('skills must not refresh model catalogs'); };
 const result = await reloadSessions({ connect: async () => f.client, operationWaitMs: 1000, requestWaitMs: 50 }, 'codex');
 assert.deepEqual(f.reloaded, ['a', 'b']); assert.deepEqual(result.sessions.map((session) => session.status), ['succeeded', 'succeeded']); assert.deepEqual(result.directories, []);
});

test('Reload summaries retain failed and unconfirmed outcomes without session tables', () => {
 const result: ReloadResult = { discovery: { status: 'succeeded' }, directories: [], sessions: [] };
 assert.equal(summarizeReload(result), 'completed');
 result.sessions.push({ agentId: 'failed', cwd: '/workspace', status: 'failed' }, { agentId: 'uncertain', cwd: '/workspace', status: 'unknown' });
 assert.equal(summarizeReload(result), 'partial');
 result.sessions = [{ agentId: 'not-reloaded', cwd: '/workspace', status: 'skipped' }];
 assert.equal(summarizeReload(result), 'unknown');
});

test('inventory includes unmanaged and linked Skill directories, not ownership records or ordinary folders', async (t) => {
 const f = await layout(); t.after(() => rm(f.scratch, { recursive: true, force: true }));
 for (const name of ['platform-skill', 'ManualSkill']) {
  await mkdir(join(f.root, 'skills', name));
  await writeFile(join(f.root, 'skills', name, 'SKILL.md'), '# Skill');
 }
 await mkdir(join(f.root, 'skills', 'not-a-skill'));
 await writeFile(join(f.root, 'skills', 'notes.txt'), 'not a Skill');
 const external = join(f.scratch, 'external');
 await mkdir(external); await writeFile(join(external, 'SKILL.md'), '# Linked Skill');
 await symlink(external, join(f.root, 'skills', 'linked-skill'), process.platform === 'win32' ? 'junction' : 'dir');
 registerSkillsOperations(f.server, f.deps);
 const client = connection(f.server); t.after(() => client.close());
 const response = await client.call('skills/inventory');
 assert.ok(frame(response.result));
 assert.deepEqual(response.result.skills, ['ManualSkill', 'linked-skill', 'platform-skill']);
 await rm(join(f.root, 'skills', 'ManualSkill'), { recursive: true });
 const updated = await client.call('skills/inventory');
 assert.ok(frame(updated.result));
 assert.deepEqual(updated.result.skills, ['linked-skill', 'platform-skill']);
});
