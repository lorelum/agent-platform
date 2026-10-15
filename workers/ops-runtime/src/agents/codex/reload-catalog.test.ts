import test from 'node:test';
import assert from 'node:assert/strict';
import { PassThrough } from 'node:stream';
import { createHash } from 'node:crypto';
import { IpcServer } from '../../ipc/index.js';
import { registerReloadCatalog, type ReloadCatalogDeps } from './reload-catalog.js';

const catalog = Buffer.from(JSON.stringify({ models: [{ slug: 'test-model' }] }));
const sha = createHash('sha256').update(catalog).digest('hex');
async function apply(overrides: Partial<ReloadCatalogDeps> = {}, expected = sha, method = 'agent/apply-codex-catalog') {
  const operations: string[] = [];
  const input = new PassThrough();
  const output = new PassThrough();
  const server = new IpcServer('test');
  registerReloadCatalog(server, {
    readCatalog: () => catalog,
    restartPaseo: async () => { operations.push('restart-paseo'); },
    listModels: async () => { operations.push('models'); return [{ id: 'test-model' }]; },
    sleep: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
    hashWaitMs: 3, confirmWaitMs: 3, pollIntervalMs: 1,
    ...overrides,
  });
  server.attach(input, output, () => undefined);
  const response = new Promise<string>((resolve) => output.once('data', (chunk: Buffer) => resolve(chunk.toString())));
  input.write(JSON.stringify({ id: 1, method, params: { catalogSHA256: expected } }) + '\n');
  const frame: unknown = JSON.parse(await response);
  input.end();
  return { frame, operations };
}
test('only file match + Paseo process operation + matching model IDs confirms visibility', async () => {
  const { frame, operations } = await apply();
  assert.deepEqual(operations, ['restart-paseo', 'models']);
  assert.deepEqual(frame, { id: 1, result: { restarted: true, catalogSHA256: sha, verification: 'paseo-model-list' } });
});
test('invalid request, missing file, and projection timeout never restart a process', async () => {
  for (const [overrides, want] of [
    [{}, 'invalid'],
    [{ readCatalog: () => { throw new Error('missing'); } }, sha],
    [{}, '0'.repeat(64)],
  ] satisfies [Partial<ReloadCatalogDeps>, string][]) {
    const { frame, operations } = await apply(overrides, want);
    assert.deepEqual(operations, []);
    assert.match(JSON.stringify(frame), /error/);
  }
});
test('process failure is not confirmation and does not query models', async () => {
  const { frame, operations } = await apply({ restartPaseo: async () => { throw new Error('private details'); } });
  assert.deepEqual(operations, []);
  assert.match(JSON.stringify(frame), /restart failed or unknown/);
  assert.doesNotMatch(JSON.stringify(frame), /private details/);
});
test('daemon alive/command success/old or malformed model results cannot report success', async () => {
  for (const models of [null, [], [{ id: 'old-model' }], [{ slug: 'test-model' }]]) {
    const { frame } = await apply({ listModels: async () => models });
    assert.match(JSON.stringify(frame), /activation unknown/);
  }
});
test('model query failure and file changing during confirmation leave activation unknown', async () => {
  let reads = 0;
  for (const overrides of [
    { listModels: async () => { throw new Error('auth detail'); } },
    { readCatalog: () => ++reads === 1 ? catalog : Buffer.from('changed') },
  ]) {
    const { frame } = await apply(overrides);
    assert.match(JSON.stringify(frame), /activation unknown/);
    assert.doesNotMatch(JSON.stringify(frame), /auth detail/);
  }
});

test('retired reload method is rejected without process operations', async () => {
  const { frame, operations } = await apply({}, sha, 'agent/reload-catalog');
  assert.match(JSON.stringify(frame), /-32601/);
  assert.deepEqual(operations, []);
});

test('concurrent activation is rejected, not queued; explicit same-hash retry restarts again', async () => {
  const input = new PassThrough();
  const output = new PassThrough();
  const server = new IpcServer('test');
  let release: (() => void) | undefined;
  let restarts = 0;
  registerReloadCatalog(server, {
    readCatalog: () => catalog,
    restartPaseo: async () => {
      if (++restarts === 1) await new Promise<void>((resolve) => { release = resolve; });
    },
    listModels: async () => [{ id: 'test-model' }],
    sleep: async () => undefined,
    hashWaitMs: 3, confirmWaitMs: 3, pollIntervalMs: 1,
  });
  server.attach(input, output, () => undefined);
  const response = () => new Promise<string>((resolve) => output.once('data', (chunk: Buffer) => resolve(chunk.toString())));
  const send = (id: number) => input.write(JSON.stringify({ id, method: 'agent/apply-codex-catalog', params: { catalogSHA256: sha } }) + '\n');
  send(1);
  await new Promise<void>((resolve) => setImmediate(resolve));
  const busy = response();
  send(2);
  assert.match(await busy, /already in progress/);
  assert.equal(restarts, 1);
  const first = response();
  assert.ok(release);
  release();
  assert.match(await first, /paseo-model-list/);
  const retry = response();
  send(3);
  assert.match(await retry, /paseo-model-list/);
  assert.equal(restarts, 2);
  input.end();
});
