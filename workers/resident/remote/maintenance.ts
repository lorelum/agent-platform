import { createPublicKey, verify } from 'node:crypto';
import { createServer } from 'node:https';
import type { IncomingMessage } from 'node:http';
import { EXECUTION_PATH, WorkerGrantSchema, WorkerMaintenanceOperationSchema, WorkerOperationError, type startRemoteCentral } from '@getpaseo/server/remote-workers';

const maxGrantLifetimeMs = 7 * 60_000; // MaintenanceTTL in internal/native/paseo/link.go
const maxRequestBytes = 64 * 1024;

type Central = Awaited<ReturnType<typeof startRemoteCentral>>;

function record(input: unknown): input is Record<string, unknown> {
  return input !== null && typeof input === 'object' && !Array.isArray(input);
}

function grantVerifier(publicPEM: Buffer) {
  const key = createPublicKey(publicPEM);
  if (key.asymmetricKeyType !== 'ed25519') throw new Error('Paseo maintenance authority must be Ed25519');
  return (authorization: string | undefined) => {
    if (!authorization?.startsWith('Bearer ') || authorization.length > 4103) return null;
    const token = authorization.slice(7);
    if (!/^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/.test(token)) return null;
    const [encoded, signature] = token.split('.');
    if (!verify(null, Buffer.from(encoded), key, Buffer.from(signature, 'base64url'))) return null;
    const claim: unknown = JSON.parse(Buffer.from(encoded, 'base64url').toString('utf8'));
    if (!record(claim) || claim.version !== 1 || claim.purpose !== 'maintenance' || typeof claim.endpoint !== 'string' ||
        !record(claim.remoteTarget) || typeof claim.expiresAt !== 'number' || !Array.isArray(claim.permissions)) return null;
    const remaining = claim.expiresAt - Date.now();
    if (remaining <= 0 || remaining > maxGrantLifetimeMs) return null;
    const endpoint = new URL(claim.endpoint);
    if (endpoint.protocol !== 'wss:' || endpoint.username || endpoint.password || endpoint.pathname !== '/' || endpoint.search || endpoint.hash) return null;
    endpoint.pathname = EXECUTION_PATH;
    return WorkerGrantSchema.parse({
      target: { workerId: claim.workerId, podUid: claim.podUid, serverId: claim.serverId, revision: claim.remoteTarget.revision,
        endpoint: endpoint.href, certFingerprint256: claim.remoteTarget.certFingerprint256 },
      hostname: claim.hostname, leaseId: claim.leaseId, principalId: claim.principalId,
      scope: claim.permissions, expiresAt: claim.expiresAt,
    });
  };
}

async function readBody(req: IncomingMessage): Promise<unknown> {
  const chunks: Buffer[] = [];
  let bytes = 0;
  for await (const data of req) {
    if (!Buffer.isBuffer(data)) throw new Error('invalid maintenance body');
    bytes += data.length;
    if (bytes > maxRequestBytes) throw new Error('maintenance body too large');
    chunks.push(data);
  }
  return JSON.parse(Buffer.concat(chunks).toString('utf8'));
}

/** Separate TLS listener, never mounted on the public Paseo vhost handler. */
export async function startMaintenanceServer(central: Central, options: { host: string; port: number; cert: Buffer; key: Buffer; grantPublicKey: Buffer }) {
  const readGrant = grantVerifier(options.grantPublicKey);
  const server = createServer({ key: options.key, cert: options.cert, minVersion: 'TLSv1.2', maxHeaderSize: 8192,
    requestTimeout: 35_000, headersTimeout: 5_000 }, async (req, res) => {
    res.setHeader('cache-control', 'no-store');
    if (req.method !== 'POST' || req.url !== '/internal/paseo/v1/maintenance') {
      res.writeHead(404).end();
      return;
    }
    let grant;
    try { grant = readGrant(req.headers.authorization); } catch { grant = null; }
    if (!grant) { res.writeHead(403).end(); return; }
    const lifetime = new AbortController();
    res.once('close', () => lifetime.abort());
    try {
      const operation = WorkerMaintenanceOperationSchema.parse(await readBody(req));
      const result = await central.maintenance(grant, operation, AbortSignal.any([lifetime.signal, AbortSignal.timeout(30_000)]));
      res.writeHead(200, { 'content-type': 'application/json' }).end(JSON.stringify(result));
    } catch (error: unknown) {
      if (!res.destroyed) res.writeHead(error instanceof WorkerOperationError && error.message === 'agent_refresh_failed' ? 422 : 503).end();
    }
  });
  const { promise, resolve, reject } = Promise.withResolvers<void>();
  server.once('error', reject);
  server.listen(options.port, options.host, () => { server.removeListener('error', reject); resolve(); });
  await promise;
  return async () => {
    const done = Promise.withResolvers<void>();
    server.close(() => done.resolve());
    server.closeAllConnections();
    await done.promise;
  };
}
