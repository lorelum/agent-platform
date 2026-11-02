import test from 'node:test';
import assert from 'node:assert/strict';
import { PassThrough } from 'node:stream';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setImmediate } from 'node:timers/promises';
import { IpcServer } from '../ipc/index.js';
import { registerMCPOperations } from './index.js';
import type { MCPDeps } from './index.js';

function record(value: unknown): value is Record<string, unknown> { return value !== null && typeof value === 'object' && !Array.isArray(value); }
function connection(server: IpcServer) {
  const input = new PassThrough(), output = new PassThrough(); let id = 0;
  server.attach(input, output, () => { input.destroy(); output.destroy(); });
  return {
    input,
    close() { input.destroy(); output.destroy(); },
    call(method: string, params: Record<string, unknown>) {
      const response = new Promise<Record<string, unknown>>((resolve) => output.once('data', (data: Buffer) => { const frame: unknown = JSON.parse(data.toString()); assert.ok(record(frame)); resolve(frame); }));
      input.write(JSON.stringify({ id: ++id, method, params }) + '\n');
      return response;
    },
  };
}

test('a disconnected apply-only caller cannot release the native writer or trigger Reload', { timeout: 5000 }, async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'ap-mcp-351-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const entered = Promise.withResolvers<void>(), release = Promise.withResolvers<void>(), written = Promise.withResolvers<void>();
  t.after(() => release.resolve());
  const server = new IpcServer('mcp-test');
  const digest = '1'.repeat(64);
  let reloads = 0;
  const deps: MCPDeps = {
    native: async (args) => {
      if (args[0] === '--inspect') return { ready: true };
      entered.resolve();
      await release.promise;
      await writeFile(join(root, 'native-config'), 'accepted');
      written.resolve();
      return { ready: true, digest, delivery: { codex: 'succeeded' } };
    },
    current: async () => true,
    reload: async () => { reloads++; return { discovery: { status: 'succeeded' }, directories: [], sessions: [] }; },
    projectionWaitMs: 0,
  };
  registerMCPOperations(server, deps);
  const old = connection(server);
  t.after(() => old.close());
  const request = { digest, agents: ['codex'], reload: false };
  old.input.write(JSON.stringify({ id: 1, method: 'mcp/apply', params: request }) + '\n');
  await entered.promise;
  old.close();
  const current = connection(server);
  t.after(() => current.close());
  const conflict = await current.call('mcp/apply', request);
  assert.ok(record(conflict.error));
  assert.equal(conflict.error.code, -32000);
  release.resolve();
  await written.promise;
  await setImmediate();
  const state = await current.call('mcp/inspect', { agents: ['codex'] });
  assert.ok(record(state.result));
  assert.equal(state.result.busy, false);
  assert.equal(await readFile(join(root, 'native-config'), 'utf8'), 'accepted');
  assert.equal(reloads, 0, 'apply-only must not interrupt sessions');
});
