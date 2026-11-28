import { randomUUID } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { Agent, request } from 'node:https';
import type { ReloadClient } from './reload.js';

const maxResponseBytes = 4 * 1024 * 1024;
const requestMs = 30_000;

function record(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function agent(value: unknown) {
  if (!record(value) || typeof value.id !== 'string' || typeof value.provider !== 'string' ||
      typeof value.cwd !== 'string' || !record(value.labels) ||
      (value.workspaceId !== undefined && typeof value.workspaceId !== 'string') ||
      (value.archivedAt !== undefined && value.archivedAt !== null && typeof value.archivedAt !== 'string') ||
      (value.internal !== undefined && typeof value.internal !== 'boolean')) {
    throw new Error('invalid maintenance agent');
  }
  const labels: Record<string, string> = Object.create(null);
  for (const [k, v] of Object.entries(value.labels)) {
    if (typeof v !== 'string') throw new Error('invalid maintenance agent label');
    labels[k] = v;
  }
  return { id: value.id, provider: value.provider, cwd: value.cwd, workspaceId: value.workspaceId,
    archivedAt: value.archivedAt, internal: value.internal, labels };
}

/** A request-scoped client, never an authenticated public chat session. */
export function connectMaintenancePaseo(grant: string): ReloadClient {
  const origin = new URL(process.env.PASEO_MAINTENANCE_URL ?? '');
  if (origin.protocol !== 'https:' || origin.username || origin.password || origin.search || origin.hash || origin.pathname !== '/') {
    throw new Error('Paseo maintenance URL must be an HTTPS origin');
  }
  const url = new URL('/internal/paseo/v1/maintenance', origin);
  const ca = readFileSync(process.env.PASEO_MAINTENANCE_CA_FILE ?? '/etc/paseo-link/maintenance-ca.crt');
  const pool = new Agent({ ca, keepAlive: true, maxSockets: 1 });
  const closed = new AbortController();
  function call(type: string, params: object = {}): Promise<Record<string, unknown>> {
    const body = JSON.stringify({ ...params, type, requestId: randomUUID() });
    const { promise, resolve, reject } = Promise.withResolvers<Record<string, unknown>>();
    const req = request(url, {
      agent: pool,
      method: 'POST',
      signal: AbortSignal.any([closed.signal, AbortSignal.timeout(requestMs)]),
      headers: { authorization: `Bearer ${grant}`, 'content-type': 'application/json', 'content-length': Buffer.byteLength(body) },
    }, (res) => {
      const chunks: Buffer[] = [];
      let size = 0;
      res.on('error', reject);
      res.on('data', (data: Buffer) => {
        size += data.length;
        if (size > maxResponseBytes) req.destroy(new Error('Paseo maintenance response too large'));
        else chunks.push(data);
      });
      res.on('end', () => {
        if (res.statusCode !== 200) {
          const error = new Error('Paseo maintenance operation not confirmed');
          if (res.statusCode === 422) error.name = 'DaemonRpcError';
          reject(error);
          return;
        }
        try {
          const value: unknown = JSON.parse(Buffer.concat(chunks).toString('utf8'));
          if (!record(value)) throw new Error('invalid Paseo maintenance response');
          resolve(value);
        } catch (error) { reject(error); }
      });
    });
    req.on('error', reject);
    req.end(body);
    return promise;
  }
  return {
    async close() { closed.abort(); pool.destroy(); },
    async fetchAgents(options) {
      const response = await call('fetch_agents_request', options);
      const { entries, pageInfo } = response;
      if (!Array.isArray(entries) || !record(pageInfo) || typeof pageInfo.hasMore !== 'boolean' ||
          (pageInfo.nextCursor !== null && typeof pageInfo.nextCursor !== 'string')) throw new Error('invalid maintenance page');
      return { entries: entries.map((entry: unknown) => {
        if (!record(entry)) throw new Error('invalid maintenance page entry');
        return { agent: agent(entry.agent) };
      }), pageInfo: { hasMore: pageInfo.hasMore, nextCursor: pageInfo.nextCursor } };
    },
    async fetchAgent(options) {
      const response = await call('fetch_agent_request', options);
      return response.agent === null ? null : { agent: agent(response.agent) };
    },
    async refreshProvidersSnapshot(options) {
      const response = await call('refresh_providers_snapshot_request', options);
      if (typeof response.acknowledged !== 'boolean') throw new Error('invalid maintenance provider refresh result');
      return { acknowledged: response.acknowledged };
    },
    async listProviderModels(provider, options) {
      const response = await call('list_provider_models_request', { provider, cwd: options.cwd });
      if ((response.models !== undefined && !Array.isArray(response.models)) ||
          (response.error !== undefined && response.error !== null && typeof response.error !== 'string')) {
        throw new Error('invalid maintenance provider models result');
      }
      return { models: response.models, error: response.error };
    },
    refreshAgent(agentId) { return call('refresh_agent_request', { agentId }); },
  };
}
