import { lstatSync, mkdirSync, readFileSync, realpathSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import pino from 'pino';
import { loadConfig } from '@getpaseo/server/configuration';
import { createNativeExecution, WorkerBindingSchema, type ResidentExecutionOptions } from '@getpaseo/server/remote-workers';
import paseo from '../package.json' with { type: 'json' };

const paseoHome = process.env.PASEO_HOME ?? '/root/.paseo';
const binding = WorkerBindingSchema.parse({
  workerId: process.env.PASEO_WORKER_ID,
  podUid: process.env.POD_UID,
  serverId: process.env.PASEO_EXPECTED_SERVER_ID,
});
const serverId = join(paseoHome, 'server-id');
if (!lstatSync(serverId, { throwIfNoEntry: false }) && process.env.PASEO_INIT_SERVER_ID === '1') {
  writeFileSync(serverId, `${binding.serverId}\n`, { flag: 'wx', mode: 0o600 });
}
if (!lstatSync(serverId, { throwIfNoEntry: false })?.isFile() || readFileSync(serverId, 'utf8').trim() !== binding.serverId) {
  throw new Error('Resident Paseo server identity mismatch');
}

const tlsDir = process.env.PASEO_LINK_TLS_DIR ?? '/etc/paseo-link';
const read = (name: string) => readFileSync(join(tlsDir, name));
const logger = pino({}, process.stderr);
const config = loadConfig(paseoHome);
const settings = config.agentProviderSettings;
const worktrees = join(realpathSync(paseoHome), 'worktrees');
mkdirSync(worktrees, { recursive: true, mode: 0o700 });
if (realpathSync(worktrees) !== worktrees) {
  throw new Error('Resident Paseo worktree directory must not be redirected');
}
const runtime = createNativeExecution({
  paseoHome,
  workspaceRoots: ['/workspace', worktrees],
  worktreesRoot: config.worktreesRoot,
  logger,
  providers: {
    ...(lstatSync('/opt/agents/codex/node_modules/.bin/codex', { throwIfNoEntry: false }) &&
      config.providerOverrides?.codex?.enabled !== false && { codex: settings?.codex ?? {} }),
    ...(lstatSync('/opt/agents/omp/bin/omp', { throwIfNoEntry: false }) &&
      config.providerOverrides?.omp?.enabled !== false && { omp: settings?.omp ?? {} }),
  },
  ...(config.pluginsEnabled && { plugins: { daemonVersion: paseo.version, providerSettings: settings } }),
});

const options: ResidentExecutionOptions = {
  binding,
  paseoHome,
  listen: { host: '0.0.0.0', port: 7771 },
  tls: { key: read('tls.key'), cert: read('tls.crt'), ca: read('central-client-ca.crt') },
  // The execution listener authenticates the client against the dedicated Central CA.
  authorizeCentral: (fingerprint) => /^(?:[0-9A-F]{2}:){31}[0-9A-F]{2}$/.test(fingerprint),
  openRuntime: runtime.openRuntime,
  shutdownRuntime: runtime.close,
  onError: () => logger.error('Paseo resident execution channel failed'),
};
export default options;
