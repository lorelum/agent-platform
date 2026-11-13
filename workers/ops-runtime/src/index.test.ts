/** Production entrypoint: no loader, no Codex binary, no session RPC. */
import test, { type TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { createInterface } from 'node:readline';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

type Frame = { id?: number; method?: string; params?: unknown; result?: unknown; error?: { code: number } };
function startRuntime(t: TestContext) {
  const dir = mkdtempSync(join(tmpdir(), 'runtime-stdio-'));
  const child = spawn(process.execPath, [fileURLToPath(new URL('../dist/index.js', import.meta.url)), '--transport', 'stdio'], {
    cwd: dir,
    env: { ...process.env, PATH: '', Path: '', NODE_OPTIONS: '' },
    stdio: ['pipe', 'pipe', 'pipe'],
  });
  const frames: Frame[] = [];
  const lines = createInterface({ input: child.stdout });
  lines.on('line', (line) => frames.push(JSON.parse(line)));
  let stderr = '';
  child.stderr.on('data', (chunk: Buffer) => { stderr += chunk.toString(); });
  const closed = new Promise<number | null>((resolve, reject) => {
    child.once('error', reject);
    child.once('close', (code) => resolve(code));
  });
  t.after(async () => {
    if (child.exitCode === null) child.kill();
    await closed;
    lines.close();
    rmSync(dir, { recursive: true, force: true });
  });
  return { child, frames, closed, stderr: () => stderr, async waitFor(count: number) {
    // The enclosing test owns the timeout, including cold process startup.
    while (frames.length < count) {
      assert.equal(child.exitCode, null, `runtime exited early: ${stderr}`);
      await Promise.race([
        once(lines, 'line', { signal: t.signal }),
        closed.then((code) => assert.fail(`runtime closed before ${count} IPC frames (code ${code}): ${stderr}`)),
      ]);
    }
  } };
}


test('production stdio: ready/hello/ping/status without Codex; session/start methodNotFound', { timeout: 10_000 }, async (t) => {
  const runtime = startRuntime(t);
  await runtime.waitFor(1);
  assert.deepEqual(runtime.frames[0], { method: 'runtime.ready', params: { version: '0.1.0' } });
  for (const [id, method, params] of [
    [1, 'hello', { protocolVersion: 4 }],
    [2, 'ping', {}],
    [3, 'agent/status', {}],
    [4, 'session/start', { cwd: '/unused', input: [] }],
    [5, 'agent/refresh-codex-catalog', {}],
  ] as const) runtime.child.stdin.write(JSON.stringify({ id, method, params }) + '\n');
  await runtime.waitFor(6);
  const byID = new Map(runtime.frames.filter((f) => f.id !== undefined).map((f) => [f.id, f]));
  const hello = byID.get(1)?.result;
  assert.ok(hello && typeof hello === 'object' && 'ok' in hello && 'protocolVersion' in hello);
  assert.equal(hello.ok, true);
  assert.equal(hello.protocolVersion, 4);
  assert.deepEqual(byID.get(2)?.result, { pong: true, version: '0.1.0' });
  assert.deepEqual(byID.get(3)?.result, { connections: 1 });
  assert.equal(byID.get(4)?.error?.code, -32601);
  assert.equal(byID.get(5)?.error?.code, -32601); // TCP-only
  runtime.child.stdin.end();
  assert.equal(await runtime.closed, 0);
  assert.equal(runtime.frames.filter((f) => f.id === undefined).length, 1, 'only runtime.ready is emitted');
  assert.doesNotMatch(runtime.stderr(), /appserver|codex|ENOENT/i);
});
for (const version of [1, 2, 3]) {
  test(`production stdio rejects hello protocolVersion=${version}`, { timeout: 10_000 }, async (t) => {
    const runtime = startRuntime(t);
    await runtime.waitFor(1);
    runtime.child.stdin.write(JSON.stringify({ id: 1, method: 'hello', params: { protocolVersion: version } }) + '\n');
    await runtime.waitFor(2);
    assert.equal(runtime.frames[1]?.error?.code, -32002);
    runtime.child.stdin.end();
    assert.equal(await runtime.closed, 0);
  });
}
