// Offline final-image proof, not real bot/user authorization or Pod recovery.
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { open } from 'node:fs/promises';
import { promisify } from 'node:util';
import { IpcServer } from '/opt/agent-runtime/dist/ipc/index.js';
import { registerLarkOperations } from '/opt/agent-runtime/dist/lark/index.js';

const exec = promisify(execFile);
const id = 'lark-000000000001';
Object.assign(process.env, {
  PLATFORM_LARK_CONFIG_ID: id, PLATFORM_LARK_APP_ID: 'cli_offline', PLATFORM_LARK_BRAND: 'feishu',
  LARKSUITE_CLI_CONFIG_DIR: `/var/lib/worker-content/lark/${id}/config`,
  LARKSUITE_CLI_DATA_DIR: `/var/lib/worker-content/lark/${id}/data`,
  LARKSUITE_CLI_NO_UPDATE_NOTIFIER: '1', LARKSUITE_CLI_NO_SKILLS_NOTIFIER: '1',
});
await exec('node', ['/usr/local/lib/lark-config.mjs'], { env: process.env });
await assert.rejects(open('/etc/platform-lark/app-secret', 'a'), { code: 'EROFS' });
const server = new IpcServer('lark-offline-smoke');
const stop = registerLarkOperations(server);
try {
  const handler = server.handlers.get('lark/status'); assert.ok(handler);
  const result = await handler({ configId: id, appId: 'cli_offline' }, 1);
  assert.equal(result.ready, true);
  assert.match((await exec('/usr/local/bin/lark-cli', ['--version'], { env: process.env })).stdout, /\b1[.]0[.]99\b/);
  const native = JSON.parse((await exec('/usr/local/bin/lark-cli', ['auth', 'status', '--json'], { env: process.env })).stdout);
  assert.equal(native.defaultAs, 'bot'); assert.equal(native.identities.bot.available, true); assert.equal(native.identities.user.available, false);
  process.stdout.write('Lark 1.0.99: actual native config/status + read-only Secret reference + default bot without user passed (offline)\n');
} finally { await stop(); }
