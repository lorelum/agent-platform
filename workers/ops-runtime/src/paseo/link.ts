import type { IpcServer } from '../ipc/index.js';
import { connectLocalPaseo } from './client.js';

const version = 'central-v1';
const serverID = /^srv_[A-Za-z0-9_-]{12}$/;

export async function inspectPaseoLink(): Promise<{ serverId: string; linkVersion: string; ready: boolean }> {
  if (process.env.PASEO_LINK_VERSION !== version || !process.env.PASEO_PASSWORD) {
    throw new Error('Worker link is not configured');
  }
  const response = await fetch('http://127.0.0.1:6767/_paseo/local/link-status', {
    headers: { authorization: `Bearer ${process.env.PASEO_PASSWORD}` },
    redirect: 'error', signal: AbortSignal.timeout(1500),
  });
  if (!response.ok) throw new Error('Worker link status unavailable');
  const data: unknown = await response.json();
  if (typeof data !== 'object' || data === null || !('serverId' in data) || typeof data.serverId !== 'string' ||
    !serverID.test(data.serverId) || !('linkVersion' in data) || data.linkVersion !== version ||
    !('ready' in data) || typeof data.ready !== 'boolean') {
    throw new Error('Invalid worker link status');
  }
  return { serverId: data.serverId, linkVersion: data.linkVersion, ready: data.ready };
}

export function registerPaseoLink(server: IpcServer): void {
  const verifyPod = (expected: unknown): void => {
    if (typeof expected !== 'string' || expected.length === 0 || expected.length > 128 || expected !== process.env.POD_UID) {
      throw new Error('Worker Pod UID changed');
    }
  };
  server.on('paseo/inspect', async ({ expectedPodUID }) => {
    verifyPod(expectedPodUID);
    return inspectPaseoLink();
  });
  server.on('paseo/restart', async ({ expectedPodUID, requestId, killTerminals }) => {
    verifyPod(expectedPodUID);
    if (typeof requestId !== 'string' || requestId.length === 0 || requestId.length > 256) throw new Error('Invalid restart request ID');
    if (killTerminals !== undefined && typeof killTerminals !== 'boolean') throw new Error('Invalid terminal restart option');
    const before = await inspectPaseoLink();
    if (!before.ready || before.serverId !== process.env.PASEO_EXPECTED_SERVER_ID) throw new Error('Worker link identity does not match');
    const client = await connectLocalPaseo(1500);
    try {
      await client.restartServer('control-plane', requestId, { timeout: 1500, killTerminals: killTerminals === true });
      return { accepted: true };
    } finally {
      await client.close();
    }
  });
}
