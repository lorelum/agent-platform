import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';

export async function listMCPSources(): Promise<{ items: Schemas['MCPSource'][] }> {
  return readJson(await authedFetch('/v1/mcp-sources'));
}
