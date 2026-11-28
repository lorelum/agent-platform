import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { startRemoteCentral } from '@getpaseo/server/remote-workers';
import options from './central.ts';
import { startMaintenanceServer } from './maintenance.ts';

const tlsDir = process.env.PASEO_CENTRAL_TLS_DIR ?? '/etc/paseo-central';
const read = (name: string) => readFileSync(join(tlsDir, name));
const host = process.env.PASEO_MAINTENANCE_HOST ?? '0.0.0.0';
const port = Number(process.env.PASEO_MAINTENANCE_PORT ?? 6771);
const cert = read('maintenance.crt');
const key = read('maintenance.key');
const grantPublicKey = read('grant-public.pem');
const central = await startRemoteCentral(options);
let stopMaintenance: () => Promise<void>;
try {
  stopMaintenance = await startMaintenanceServer(central, { host, port, cert, key, grantPublicKey });
} catch (error) {
  await central.close();
  throw error;
}

let closing = false;
function shutdown() {
  if (closing) return;
  closing = true;
  void Promise.all([stopMaintenance(), central.close()]).catch(() => {
    options.logger.error('Paseo Central shutdown failed');
    process.exitCode = 1;
  });
}
process.once('SIGTERM', shutdown);
process.once('SIGINT', shutdown);
