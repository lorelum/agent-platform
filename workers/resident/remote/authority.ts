import { request } from 'node:https';
import type { ConnectionOptions } from 'node:tls';
import { EXECUTION_PATH, WorkerGrantSchema, type WorkerAdmission, type WorkerAuthority } from '@getpaseo/server/remote-workers';

const ownerPermissions = [
  'daemon.read', 'daemon.manage', 'tunnel.manage', 'access.manage', 'workspace.read',
  'workspace.write', 'workspace.manage', 'automation.manage', 'hub.execute',
];
const schedulePermissions = [
  'daemon.read', 'workspace.read', 'workspace.write', 'workspace.manage', 'automation.manage',
] as const;
const maxLeases = 4096;
const maxResponse = 8192;
const leaseActions = {
  session: { admit: 'remote-admit', renew: 'remote-renew', permissions: ownerPermissions },
  schedule: { admit: 'schedule-admit', renew: 'schedule-renew', permissions: schedulePermissions },
  hub: { admit: 'hub-admit', renew: 'hub-renew', permissions: ['hub.execute'] },
} as const;
type Purpose = keyof typeof leaseActions;
type Action = (typeof leaseActions)[Purpose]['admit' | 'renew'] | 'schedule-hosts';
type Lease = { token: string; expiry: NodeJS.Timeout; purpose: Purpose };

export function createAuthority(origin: URL, tls: ConnectionOptions): WorkerAuthority {
  if (origin.protocol !== 'https:' || origin.username || origin.password || origin.pathname !== '/' || origin.search || origin.hash) {
    throw new Error('Paseo CP URL must be an HTTPS origin');
  }
  const leases = new Map<string, Lease>();
  const drop = (id: string) => {
    clearTimeout(leases.get(id)?.expiry);
    leases.delete(id);
  };
  function accept(hostname: string, wire: unknown, purpose: Purpose) {
    if (!wire || typeof wire !== 'object' || !('grant' in wire) || typeof wire.grant !== 'string' ||
      !('endpoint' in wire) || typeof wire.endpoint !== 'string' || !('expiresAt' in wire)) {
      throw new Error('Invalid Paseo CP response');
    }
    const token = wire.grant;
    if (!/^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/.test(token) || token.length > 4096) {
      throw new Error('Invalid Paseo CP grant');
    }
    // TLS authenticates the CP response. The opaque signed token is replayed
    // only to the CP, which verifies the signature, account and target on renew.
    const claim = JSON.parse(Buffer.from(token.split('.')[0], 'base64url').toString('utf8'));
    const permissions = new Set<unknown>(Array.isArray(claim.permissions) ? claim.permissions : []);
    const remaining = claim.expiresAt - Date.now();
    const expected = leaseActions[purpose].permissions;
    // A valid token must contain exactly the permissions granted for its purpose.
    if (claim.version !== 1 || claim.purpose !== purpose || !claim.remoteTarget ||
      claim.principalId !== claim.ownerId || claim.expiresAt !== wire.expiresAt ||
      remaining <= 0 || remaining > 60_000 || permissions.size !== expected.length ||
      !expected.every((permission) => permissions.has(permission))) {
      throw new Error('Paseo CP grant does not authorize the requested scope');
    }
    const endpoint = new URL(wire.endpoint);
    if (endpoint.protocol !== 'wss:' || endpoint.username || endpoint.password || endpoint.pathname !== '/' || endpoint.search || endpoint.hash) {
      throw new Error('Invalid Paseo worker execution origin');
    }
    endpoint.pathname = EXECUTION_PATH;
    const grant = WorkerGrantSchema.parse({
      target: {
        workerId: claim.workerId, podUid: claim.podUid, serverId: claim.serverId,
        revision: claim.remoteTarget.revision, endpoint: endpoint.href,
        certFingerprint256: claim.remoteTarget.certFingerprint256,
      },
      hostname, leaseId: claim.leaseId, principalId: claim.principalId, expiresAt: claim.expiresAt,
      scope: purpose === 'session' ? 'owner' : expected,
    });
    if (!hostname.startsWith(`${grant.target.workerId}.`)) throw new Error('Paseo grant host does not match worker');
    return { grant, token, remaining, purpose };
  }
  function remember({ grant, token, remaining, purpose }: ReturnType<typeof accept>) {
    if (!leases.has(grant.leaseId) && leases.size >= maxLeases) throw new Error('Paseo lease limit reached');
    drop(grant.leaseId);
    const expiry = setTimeout(() => drop(grant.leaseId), remaining);
    expiry.unref();
    leases.set(grant.leaseId, { token, expiry, purpose });
    return grant;
  }
  function call(action: Action, body: object, signal: AbortSignal) {
    const limit = action === 'schedule-hosts' ? 1024 * 1024 : maxResponse;
    const bytes = JSON.stringify(body);
    return new Promise<{ status: number; body: unknown }>((resolve, reject) => {
      const req = request(new URL(`/internal/paseo/v1/${action}`, origin), {
        ca: tls.ca, cert: tls.cert, key: tls.key, rejectUnauthorized: true,
        signal: AbortSignal.any([signal, AbortSignal.timeout(4500)]), method: 'POST',
        headers: { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(bytes) },
      }, (res) => {
        let size = 0;
        const chunks: Buffer[] = [];
        res.on('error', reject);
        res.on('data', (chunk: Buffer) => {
          size += chunk.length;
          if (size > limit) req.destroy(new Error('Paseo CP response too large'));
          else chunks.push(chunk);
        });
        res.on('end', () => {
          try {
            resolve({ status: res.statusCode ?? 0, body: JSON.parse(Buffer.concat(chunks).toString('utf8')) });
          } catch (error) { reject(error); }
        });
      });
      req.on('error', reject);
      req.end(bytes);
    });
  }
  async function admit(purpose: Purpose, hostname: string, body: object, signal: AbortSignal): Promise<WorkerAdmission> {
    try {
      const answer = await call(leaseActions[purpose].admit, body, signal);
      const { status } = answer;
      if (status === 404) return { kind: 'unknown_host' };
      if (status === 401 || status === 403) return { kind: 'unauthorized' };
      if (status !== 200) return { kind: 'unavailable' };
      return { kind: 'allowed', grant: remember(accept(hostname, answer.body, purpose)) };
    } catch {
      return { kind: 'unavailable' };
    }
  }
  return {
    async admit(hostname, credential, signal) {
      if (credential.kind !== 'password') return { kind: 'unauthorized' };
      return admit('session', hostname, { host: hostname, password: credential.password }, signal);
    },
    async listScheduleHosts(signal): Promise<string[]> {
      const { status, body } = await call('schedule-hosts', {}, signal);
      if (status !== 200 || !body || typeof body !== 'object' || !('hosts' in body) ||
        !Array.isArray(body.hosts) || !body.hosts.every((host: unknown) => typeof host === 'string')) {
        throw new Error('Paseo CP schedule inventory unavailable');
      }
      return body.hosts;
    },
    admitSchedule(hostname, signal): Promise<WorkerAdmission> {
      return admit('schedule', hostname, { hostname }, signal);
    },
    admitHub(hostname, signal): Promise<WorkerAdmission> {
      return admit('hub', hostname, { hostname }, signal);
    },
    async renew(previous, signal) {
      const lease = leases.get(previous.leaseId);
      if (!lease) return { kind: 'revoked' };
      const { status, body } = await call(leaseActions[lease.purpose].renew, { grant: lease.token }, signal);
      if (status === 404 || status === 409 || (status === 503 && body && typeof body === 'object' && 'code' in body && body.code === 'target_unavailable')) {
        drop(previous.leaseId);
        return { kind: 'revoked' };
      }
      if (status === 401 || status === 403) {
        drop(previous.leaseId);
        return { kind: 'revoked' };
      }
      if (status !== 200) throw new Error('Paseo CP renewal unavailable');
      const next = accept(previous.hostname, body, lease.purpose);
      if (next.grant.leaseId !== previous.leaseId || next.grant.principalId !== previous.principalId ||
        next.grant.target.workerId !== previous.target.workerId || next.grant.target.podUid !== previous.target.podUid ||
        next.grant.target.serverId !== previous.target.serverId || next.grant.target.endpoint !== previous.target.endpoint ||
        next.grant.target.certFingerprint256 !== previous.target.certFingerprint256) {
        drop(previous.leaseId);
        return { kind: 'revoked' };
      }
      return { kind: 'allowed', grant: remember(next) };
    },
  };
}
