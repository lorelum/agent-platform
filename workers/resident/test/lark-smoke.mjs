// Offline final-image proof, not real bot/user authorization or Pod recovery.
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { open, readFile, mkdir, writeFile, symlink, rename } from 'node:fs/promises';
import { promisify } from 'node:util';
import { IpcServer } from '/opt/agent-runtime/dist/ipc/index.js';
import { registerLarkOperations } from '/opt/agent-runtime/dist/lark/index.js';

const exec = promisify(execFile);
const id = 'lark-000000000001';
const source = '/tmp/lark-projection-source';
await assert.rejects(open('/etc/platform-lark/app-secret', 'a'), { code: 'EROFS' });
const server = new IpcServer('lark-offline-smoke');
const stop = registerLarkOperations(server);
try {
  const handler = server.handlers.get('lark/status'); assert.ok(handler);
  const result = await handler({ configId: id, appId: 'cli_offline', revision: 'a'.repeat(64) }, 1);
  assert.equal(result.ready, true); assert.equal(result.delivery, 'succeeded'); assert.equal(result.adoption, 'succeeded');
  assert.match((await exec('/usr/local/bin/lark-cli', ['--version'])).stdout, /\b1[.]0[.]99\b/);
  const native = JSON.parse((await exec('/usr/local/bin/lark-cli', ['auth', 'status', '--json'])).stdout);
  assert.equal(native.defaultAs, 'bot'); assert.equal(native.identities.bot.available, true); assert.equal(native.identities.user.available, false);
  const original = await readFile(`/var/lib/worker-content/lark/${id}/config/config.json`, 'utf8');
  assert.equal(JSON.parse(original).apps[0].appSecret.id, '/proc/self/fd/3');
  assert.equal(original.includes('synthetic-offline-app-secret'), false);
  await mkdir(`${source}/lark-second`);
  await writeFile(`${source}/lark-second/selection.json`, JSON.stringify({ configId: 'lark-000000000002', appId: 'cli_second', brand: 'lark', revision: 'b'.repeat(64) }));
  await writeFile(`${source}/lark-second/app-secret`, 'synthetic-offline-second-secret', { mode: 0o400 });
  await symlink('lark-second', `${source}/..next`); await rename(`${source}/..next`, `${source}/..data`);
  assert.equal((await handler({ configId: id, appId: 'cli_offline', revision: 'a'.repeat(64) }, 2)).delivery, 'unknown');
  const second = JSON.parse((await exec('/usr/local/bin/lark-cli', ['auth', 'status', '--json'])).stdout);
  assert.equal(second.appId, 'cli_second'); assert.equal(second.identities.user.available, false);
  await mkdir(`${source}/lark-empty`);
  await writeFile(`${source}/lark-empty/selection.json`, JSON.stringify({ configId: '', appId: '', brand: '', revision: 'e'.repeat(64) }));
  await writeFile(`${source}/lark-empty/app-secret`, '', { mode: 0o400 });
  await symlink('lark-empty', `${source}/..next`); await rename(`${source}/..next`, `${source}/..data`);
  await assert.rejects(exec('/usr/local/bin/lark-cli', ['auth', 'status', '--json']), error => /Lark application is not configured/.test(error.stderr));
  assert.equal((await handler({ configId: '', appId: '', revision: 'e'.repeat(64) }, 4)).delivery, 'succeeded');
  await symlink('lark-initial', `${source}/..next`); await rename(`${source}/..next`, `${source}/..data`);
  assert.equal((await handler({ configId: id, appId: 'cli_offline', revision: 'a'.repeat(64) }, 3)).ready, true);
  assert.equal(await readFile(`/var/lib/worker-content/lark/${id}/config/config.json`, 'utf8'), original);
  process.stdout.write('Lark 1.0.99: native FD credential reference, dynamic A-B-remove-A projection, isolated config, default bot passed (offline)\n');
} finally { await stop(); }
