import type { Schemas } from '@/api/client';
import { authedFetch, readJson } from '@/api/client';

export async function listMCPSources(): Promise<Schemas['MCPSourceList']> {
  return readJson(await authedFetch('/v1/mcp-sources'));
}
