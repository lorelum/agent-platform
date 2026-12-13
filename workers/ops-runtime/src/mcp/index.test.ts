import test from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { createInterface } from 'node:readline';
import { PassThrough } from 'node:stream';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setImmediate } from 'node:timers/promises';
import { IpcServer } from '../ipc/index.js';
import { registerMCPOperations } from './index.js';
import type { MCPDeps } from './index.js';
import { connectLocalPaseo } from '../paseo/client.js';
import { reloadWebSocket } from '../paseo/reload-test-fixture.js';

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
    reload: { operationWaitMs: 1000, requestWaitMs: 100, connect: async () => { reloads++; throw new Error('unexpected reload'); } },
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

function agentEntry(id: string, provider: 'codex' | 'omp', archivedAt?: string) {
  const cwd = '/workspace';
  return {
    agent: { id, provider, cwd, workspaceId: 'original-workspace', model: null, createdAt: '', updatedAt: '', lastUserMessageAt: null,
      status: 'idle', capabilities: { supportsStreaming: false, supportsSessionPersistence: false, supportsDynamicModes: false,
        supportsMcpServers: false, supportsReasoningStream: false, supportsToolInvocations: false },
      currentModeId: null, availableModes: [], pendingPermissions: [], persistence: null, title: null, labels: {}, archivedAt },
    project: { projectKey: cwd, projectName: cwd, checkout: { cwd, isGit: false, currentBranch: null, remoteUrl: null, isPaseoOwnedWorktree: false, mainRepoRoot: null } },
  };
}

for (const scenario of ['healthy', 'disconnect', 'projection-changed'] as const) {
  test(`MCP dual-provider reload: ${scenario}`, { timeout: 5000 }, async (t) => {
    const first = agentEntry('first', 'codex'), late = agentEntry('late', 'omp');
    const moved = agentEntry('moved', 'omp'), archived = agentEntry('archived', 'omp', 'now');
    const discovered: (string | undefined)[] = [], dispatched: string[] = [];
    let current = true, firstDispatched = false, clockOffset = 0;
    const now = Date.now;
    t.mock.method(Date, 'now', () => now() + clockOffset);
    const connections = await reloadWebSocket(t, ({ type, requestId, agentId, expected, page }, send, socket) => {
      if (type === 'fetch_agents_request') {
        const cursor = page?.cursor;
        discovered.push(cursor);
        const more = firstDispatched && cursor === undefined;
        send('fetch_agents_response', { requestId, entries: cursor ? [late, moved, archived] : [first],
          pageInfo: { nextCursor: more ? 'next' : null, prevCursor: null, hasMore: more } });
        return;
      }
      if (type === 'fetch_agent_request') {
        assert.equal(agentId, 'moved');
        send('fetch_agent_response', { requestId, agent: { ...moved.agent, cwd: '/elsewhere', workspaceId: 'new-workspace' }, error: null });
        return;
      }
      dispatched.push(`${type}:${agentId}`);
      assert.equal(type, 'refresh_scoped_active_agent_request');
      assert.deepEqual(expected, { provider: agentId === 'first' ? 'codex' : 'omp', cwd: '/workspace', workspaceId: 'original-workspace' });
      if (agentId === 'first') {
        firstDispatched = true;
        clockOffset += 6000; // Spend A's entire budget after A has dispatched.
        if (scenario === 'projection-changed') current = false;
        if (scenario === 'disconnect') { socket.terminate(); return; }
      } else if (agentId === 'moved') {
        send('rpc_error', { requestId, code: 'unknown_schema', error: 'Unknown request' });
        return;
      }
      send('status', { status: 'agent_refreshed', requestId, agentId, timelineSize: 0 });
    });
    const server = new IpcServer('mcp-test'), digest = '1'.repeat(64);
    registerMCPOperations(server, {
      native: async () => ({ ready: true, digest, delivery: { codex: 'succeeded', omp: 'succeeded' } }),
      current: async () => current,
      reload: { connect: connectLocalPaseo, operationWaitMs: 5000, requestWaitMs: 1000 },
      projectionWaitMs: 0,
    });
    const client = connection(server); t.after(() => client.close());
    const reply = await client.call('mcp/apply', { digest, agents: ['codex', 'omp'], reload: true });
    const changed = scenario === 'projection-changed', disconnected = scenario === 'disconnect';
    const success = { status: 'succeeded' }, confirmed = { discovery: success, directories: [] };
    assert.deepEqual(reply.result, {
      delivery: { codex: 'succeeded', omp: 'succeeded' },
      native: {
        codex: { ...confirmed, sessions: [{ agentId: 'first', cwd: '/workspace', ...(disconnected ? { status: 'unknown', reason: 'native-operation-unconfirmed' } : success) }] },
        ...(changed ? {} : { omp: { ...confirmed, sessions: [
          { agentId: 'late', cwd: '/workspace', ...success },
          { agentId: 'moved', cwd: '/workspace', status: 'skipped', reason: 'scope-changed' },
        ] } }),
      },
      connection: 'unknown', registration: 'unknown', adoption: 'unknown',
      ...(changed ? { reason: 'accepted-projection-changed' } : {}),
    });
    assert.deepEqual(discovered, changed ? [undefined] : [undefined, undefined, 'next', undefined, 'next']);
    assert.deepEqual(dispatched, (changed ? ['first'] : ['first', 'late', 'moved']).map((id) => `refresh_scoped_active_agent_request:${id}`));
    assert.equal(connections.length, disconnected ? 2 : 1);
    await Promise.all(connections.map(({ closed }) => closed));
    if (scenario === 'healthy') {
      const next = await client.call('mcp/apply', { digest, agents: ['codex'], reload: true });
      assert.ok(record(next.result)); assert.ok(record(next.result.native));
      assert.deepEqual(next.result.native.codex, { ...confirmed, sessions: [{ agentId: 'first', cwd: '/workspace', ...success }] });
      assert.equal(connections.length, 2, 'a new request must open its own socket');
      await connections[1].closed;
    }
  });
}

for (const scenario of ['immediate-ready', 'delayed-ready', 'timeout'] as const) {
  test(`MCP projection timing stderr log: ${scenario}`, { timeout: 5000 }, async (t) => {
    const stderr: string[] = [];
    t.mock.method(process.stderr, 'write', (chunk: string | Uint8Array) => {
      stderr.push(typeof chunk === 'string' ? chunk : Buffer.from(chunk).toString('utf8'));
      return true;
    });
    const digest = 'a'.repeat(64);
    let monotonicMs = 10_000;
    let polls = 0, sleeps = 0, nativeCalls = 0;
    const server = new IpcServer('mcp-timing-test');
    registerMCPOperations(server, {
      native: async () => {
        nativeCalls++;
        return { ready: true, digest, delivery: { codex: 'succeeded' } };
      },
      current: async () => {
        polls++;
        if (scenario === 'immediate-ready') return true;
        if (scenario === 'delayed-ready') {
          if (polls < 3) throw new Error(`https://secret.example.invalid/mcp?token=topsecret ${digest}`);
          return true;
        }
        return false;
      },
      reload: { operationWaitMs: 1000, requestWaitMs: 100, connect: async () => { throw new Error('unexpected reload'); } },
      projectionWaitMs: scenario === 'immediate-ready' ? 0 : 2500,
      now: () => monotonicMs,
      sleep: async (ms) => {
        sleeps++;
        monotonicMs += ms;
      },
    });
    const client = connection(server);
    t.after(() => client.close());
    const reply = await client.call('mcp/apply', { digest, agents: ['codex'], reload: false });
    const wantStatus = scenario === 'timeout' ? 'timeout' : 'ready';
    const wantMs = scenario === 'immediate-ready' ? 0 : scenario === 'delayed-ready' ? 2000 : 3000;
    const timingLines = stderr.filter((line) => line.includes('[paseo] native projection timing'));
    assert.equal(timingLines.length, 1);
    const match = /^\[paseo\] native projection timing provider=mcp projection_ms=(\d+) status=(ready|timeout)\n$/.exec(timingLines[0]);
    assert.ok(match, `unexpected timing line: ${JSON.stringify(timingLines[0])}`);
    assert.equal(Number(match[1]), wantMs);
    assert.equal(match[2], wantStatus);
    const allStderr = stderr.join('');
    assert.doesNotMatch(allStderr, new RegExp(digest));
    assert.doesNotMatch(allStderr, /secret\.example\.invalid|topsecret|Bearer|Authorization/i);
    if (scenario === 'timeout') {
      assert.equal(nativeCalls, 0);
      assert.equal(sleeps, 3);
      assert.deepEqual(reply.result, {
        delivery: { codex: 'unknown' },
        native: {},
        connection: 'unknown',
        registration: 'unknown',
        adoption: 'unknown',
        reason: 'accepted-projection-timeout',
      });
    } else {
      assert.equal(nativeCalls, 1);
      assert.equal(sleeps, scenario === 'delayed-ready' ? 2 : 0);
      assert.deepEqual(reply.result, {
        delivery: { codex: 'succeeded' },
        native: {},
        connection: 'unknown',
        registration: 'unknown',
        adoption: 'unknown',
      });
    }
  });
}

test('MCP projection timing writes only to stderr and preserves real subprocess stdout NDJSON IPC', { timeout: 10_000 }, async (t) => {
  const digest = 'a'.repeat(64);
  const ipcUrl = new URL('../../dist/ipc/index.js', import.meta.url).href;
  const mcpUrl = new URL('../../dist/mcp/index.js', import.meta.url).href;
  const script = `
    import { IpcServer } from ${JSON.stringify(ipcUrl)};
    import { registerMCPOperations } from ${JSON.stringify(mcpUrl)};
    const server = new IpcServer('mcp-stdio-check');
    registerMCPOperations(server, {
      native: async () => ({ ready: true, digest: ${JSON.stringify(digest)}, delivery: { codex: 'succeeded' } }),
      current: async () => true,
      reload: { operationWaitMs: 1000, requestWaitMs: 100, connect: async () => { throw new Error('unexpected reload'); } },
      projectionWaitMs: 0,
      now: () => 42,
    });
    server.attach(process.stdin, process.stdout, () => {});
  `;
  const child = spawn(process.execPath, ['--input-type=module', '-e', script], {
    env: { ...process.env, NODE_OPTIONS: '' },
    stdio: ['pipe', 'pipe', 'pipe'],
  });
  t.after(() => { if (child.exitCode === null) child.kill(); });
  const stdoutLines: string[] = [];
  const rl = createInterface({ input: child.stdout });
  rl.on('line', (line) => stdoutLines.push(line));
  let stderr = '';
  child.stderr.on('data', (chunk: Buffer) => { stderr += chunk.toString('utf8'); });
  child.stdin.write(JSON.stringify({ id: 1, method: 'mcp/apply', params: { digest, agents: ['codex'], reload: false } }) + '\n');
  child.stdin.end();
  const [code] = await once(child, 'close');
  rl.close();
  assert.equal(code, 0, `subprocess exited ${code}: ${stderr}`);
  assert.equal(stdoutLines.length, 1, `unexpected stdout lines: ${JSON.stringify(stdoutLines)}`);
  const frame: unknown = JSON.parse(stdoutLines[0]);
  assert.ok(record(frame));
  assert.equal(frame.id, 1);
  assert.deepEqual(frame.result, {
    delivery: { codex: 'succeeded' },
    native: {},
    connection: 'unknown',
    registration: 'unknown',
    adoption: 'unknown',
  });
  assert.match(stderr, /^\[paseo\] native projection timing provider=mcp projection_ms=0 status=ready\n$/);
});
