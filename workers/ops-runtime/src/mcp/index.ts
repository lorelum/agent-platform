import { execFile } from 'node:child_process';
import { createHash } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { setTimeout as sleep } from 'node:timers/promises';
import { promisify } from 'node:util';
import type { IpcServer } from '../ipc/index.js';
import { MAX_FRAME_BYTES } from '../ipc/index.js';
import { connectLocalPaseo } from '../paseo/client.js';
import { reloadSessions } from '../paseo/reload.js';
import type { ReloadResult } from '../paseo/reload.js';

type Agent = 'codex' | 'omp';
type Inspection = { ready: boolean; digest?: string; delivery?: Partial<Record<Agent, string>> };
function record(value: unknown): value is Record<string, unknown> { return value !== null && typeof value === 'object' && !Array.isArray(value); }
function agents(value: unknown): Agent[] {
  if (!Array.isArray(value) || value.length < 1 || value.length > 2) throw new Error('invalid-mcp-agents');
  const result: Agent[] = [];
  for (const agent of value) {
    if ((agent !== 'codex' && agent !== 'omp') || result.includes(agent)) throw new Error('invalid-mcp-agents');
    result.push(agent);
  }
  return result;
}
const execute = promisify(execFile);
async function native(args: string[]): Promise<Inspection> {
  let output: string;
  try { output = (await execute('/usr/local/bin/mcp-config', args, { timeout: 10_000, maxBuffer: 16_384, encoding: 'utf8' })).stdout; }
  catch { throw new Error('mcp-native-file-operation-unconfirmed'); }
  const value: unknown = JSON.parse(output);
  if (!record(value)) throw new Error('mcp-native-result-unconfirmed');
  const delivery: Partial<Record<Agent, string>> = {};
  if (record(value.delivery)) for (const agent of ['codex', 'omp'] as const) {
    const status = value.delivery[agent];
    if (status === 'succeeded' || status === 'failed' || status === 'unknown') delivery[agent] = status;
  }
  return { ready: value.ready === true, digest: typeof value.digest === 'string' ? value.digest : undefined, delivery };
}
export type MCPDeps = {
  native: (args: string[]) => Promise<Inspection>;
  current: (digest: string) => Promise<boolean>;
  reload: (agent: Agent) => Promise<ReloadResult>;
  projectionWaitMs: number;
};
export function registerMCPOperations(server: IpcServer, deps: MCPDeps = {
  native,
  current: async (digest) => createHash('sha256').update(await readFile(`/etc/platform-mcp/${digest}.json`)).digest('hex') === digest && (await readFile('/etc/codex-config/mcp-digest', 'utf8')).trim() === digest,
  reload: (agent) => reloadSessions({ connect: connectLocalPaseo, operationWaitMs: 110_000, requestWaitMs: 30_000 }, agent),
  projectionWaitMs: 120_000,
}): void {
  // Registration owns the writer across TCP reconnects and caller deadlines.
  let busy = false;
  server.on('mcp/inspect', async (params) => ({ ...await deps.native(['--inspect', ...agents(params.agents)]), busy }));
  server.on('mcp/apply', async (params) => {
    const target = agents(params.agents);
    if (typeof params.digest !== 'string' || !/^[0-9a-f]{64}$/.test(params.digest) || typeof params.reload !== 'boolean') throw new Error('invalid-mcp-request');
    if (busy) throw new Error('mcp-writer-busy');
    busy = true;
    try {
      const digest = params.digest;
      const delivery: Partial<Record<Agent, string>> = Object.fromEntries(target.map((agent) => [agent, 'unknown']));
      const result: { delivery: Partial<Record<Agent, string>>; native: Partial<Record<Agent, ReloadResult>>; connection: 'unknown'; registration: 'unknown'; adoption: 'unknown'; reason?: string } = { delivery, native: {}, connection: 'unknown', registration: 'unknown', adoption: 'unknown' };
      const current = async () => { try { return await deps.current(digest); } catch { return false; } };
      const deadline = Date.now() + deps.projectionWaitMs;
      while (!await current()) {
        if (Date.now() >= deadline) return { ...result, reason: 'accepted-projection-timeout' };
        await sleep(1000);
      }
      let files: Inspection;
      try { files = await deps.native(['--apply', digest, ...target]); }
      catch { return { ...result, reason: 'native-file-operation-unconfirmed' }; }
      if (files.digest !== digest || !await current()) return { ...result, reason: 'accepted-projection-changed' };
      for (const agent of target) delivery[agent] = files.delivery?.[agent] ?? 'unknown';
      if (params.reload) for (const agent of target) {
        if (delivery[agent] !== 'succeeded') continue;
        if (!await current()) { result.reason = 'accepted-projection-changed'; break; }
        try { result.native[agent] = await deps.reload(agent); }
        catch { result.reason = 'native-reload-unconfirmed'; }
      }
      // Neither Reload ACK nor a model catalog proves MCP async registration.
      if (Buffer.byteLength(JSON.stringify(result)) >= MAX_FRAME_BYTES - 1024) return { delivery, connection: 'unknown', registration: 'unknown', adoption: 'unknown', reason: 'native-results-exceed-frame; reload-outcomes-unconfirmed' };
      return result;
    } finally { busy = false; }
  });
}
