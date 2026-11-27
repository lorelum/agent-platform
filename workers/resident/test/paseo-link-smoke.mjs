import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { request } from 'node:http';
import { createRequire } from 'node:module';
import { setTimeout as delay } from 'node:timers/promises';
import { pathToFileURL } from 'node:url';

const config = JSON.parse(readFileSync(process.argv[2], 'utf8'));
const { DaemonClient } = await import(pathToFileURL(config.stockClient).href);
const WebSocket = createRequire(config.stockClient)('ws');
const [aID, bID] = Object.keys(config.passwords).sort();
const host = (id) => `${id}.${config.suffix}`;
const logger = {debug() {}, info() {}, warn() {}, error() {}};
const clients = [];
function client(id, options = {}) {
  const connection = new DaemonClient({
    url: config.router.replace(/^http/, 'ws') + '/ws', clientId: `stage3-${id}-${clients.length}`,
    clientType: 'cli', password: config.passwords[id], reconnect: {enabled:false}, connectTimeoutMs: 4000, logger,
    webSocketFactory: (url, opts) => new WebSocket(url, opts?.protocols, {headers: {...opts?.headers, Host:host(id)}}),
    ...options,
  });
  clients.push(connection);
  return connection;
}

async function until(check, message, timeout = 9000) {
  const stop = Date.now() + timeout;
  do {
    if (await check()) return;
    await delay(80);
  } while (Date.now() < stop);
  assert.fail(message);
}

async function admin(action) {
  assert.equal((await fetch(`${config.admin}/${action}`, {method:'POST'})).status, 204, action);
}

async function reconnect(id) {
  let connection;
  let reason;
  const deadline = Date.now() + 25_000;
  do {
    const candidate = client(id);
    try {
      await candidate.connect();
      connection = candidate;
      break;
    } catch (error) {
      reason = error;
      await candidate.close();
      await delay(250);
    }
  } while (Date.now() < deadline);
  if (!connection) throw new Error(`worker ${id} did not reconnect`, {cause:reason});
  assert.equal(connection.getLastServerInfoMessage()?.serverId, config.identities[id]);
  return connection;
}

function get(id, path) {
  const { promise, resolve, reject } = Promise.withResolvers();
  const req = request(new URL(path, config.router), {headers:{Host:host(id)}}, (res) => {
    const chunks = [];
    res.on('data', (chunk) => chunks.push(chunk));
    res.once('end', () => resolve({status:res.statusCode, body:Buffer.concat(chunks).toString()}));
    res.once('error', reject);
  });
  req.setTimeout(5000, () => req.destroy(new Error('download timed out')));
  req.once('error', reject);
  req.end();
  return promise;
}

try {
  const [a, b] = await Promise.all([reconnect(aID), reconnect(bID)]);
  await assert.rejects(client(aID, {password: 'incorrect'}).connect(), /incorrect password/i);
  await assert.rejects(client(bID, {password: config.passwords[aID]}).connect(), /incorrect password/i);
  assert.notEqual(config.identities[aID], config.identities[bID]);
  const readOnly = client(aID, {sessionPermissions:['daemon.read']});
  await readOnly.connect();
  assert.deepEqual(readOnly.getLastServerInfoMessage()?.permissions, ['daemon.read']);
  await assert.rejects(readOnly.restartServer('must deny', 'read-only-restart', {timeout:3000}), /not accepted|permission/i);
  await a.ping({timeoutMs:2500});
  const token = await a.requestDownloadToken('/workspace', 'private.txt');
  assert.ok(token.token);
  const path = `/api/files/download?token=${encodeURIComponent(token.token)}`;
  const foreignDownload = await get(bID, path);
  assert.equal(foreignDownload.status, 403, `cross-worker download: ${foreignDownload.body}`);
  assert.deepEqual(await get(aID, path), {status:200, body:aID});
  for (const path of ['/mcp/agents', '/_paseo/worker/lease', '/_paseo/local/link-status', '/preview']) {
    assert.equal((await get(aID, path)).status, 404);
  }
  const workspace = await a.createWorkspace({source:{kind:'directory', path:'/workspace'}});
  assert.ok(workspace.workspace?.id, 'worker A created its own native workspace');
  const preview = await a.startWorkspaceScriptWithStatus(workspace.workspace.id, 'preview');
  assert.equal(preview.error, null);
  assert.ok(preview.script.port > 0);
  for (const field of ['proxyUrl', 'localProxyUrl', 'publicProxyUrl']) {
    assert.equal(preview.script[field] ?? null, null, field);
  }
  await until(async () => {
    const local = await fetch(`${config.admin}/local-preview?hostname=${encodeURIComponent(preview.script.hostname)}`);
    return local.status === 200 && await local.text() === aID;
  }, 'worker A native loopback preview was unavailable');
  await a.stopWorkspaceScript(workspace.workspace.id, 'preview');
  const workerBWorkspace = await b.createWorkspace({source:{kind:'directory', path:'/workspace'}});
  assert.ok(workerBWorkspace.workspace?.id, 'worker B created its own native workspace');
  const started = await b.createTerminal('/workspace', 'lease-isolation', 'lease-isolation-pty', {
    workspaceId: workerBWorkspace.workspace.id,
    command:'/bin/sh', args:['-c', 'i=0; while :; do i=$((i+1)); printf "B-tick-%d\\n" "$i"; sleep 0.15; done'],
  });
  assert.equal(started.error, null);
  const terminalId = started.terminal?.id;
  assert.ok(terminalId, 'worker B returned a real terminal');
  const chunks = [];
  const observation = b.observeTerminal(terminalId, (event) => {
    if (event.type === 'output') chunks.push(Buffer.from(event.data).toString());
  });
  await observation.ready;
  const tick = () => Math.max(-1, ...Array.from(chunks.join('').matchAll(/B-tick-(\d+)/g), (match) => Number(match[1])));
  await until(() => tick() >= 1, 'before revocation, B PTY produced no output');
  const before = tick();
  await admin('disable-a');
  await until(() => !a.isConnected && !readOnly.isConnected, 'A was not disconnected after owner revocation');
  await until(() => tick() > before + 2, 'B PTY did not continue through A revocation');
  assert.equal(b.isConnected, true);
  const denied = client(aID);
  await assert.rejects(denied.connect());
  await admin('enable-a');
  const restored = client(aID);
  await restored.connect();
  const target = await restored.createTerminal('/workspace', 'restart-target', 'restart-target-pty', {
    workspaceId: workspace.workspace.id,
    command:'/bin/sleep', args:['60'],
  });
  assert.equal(target.error, null);
  assert.ok(target.terminal?.id);
  await restored.restartServer('link smoke', 'restart-a', {timeout:4500, killTerminals:true});
  await until(() => !restored.isConnected, 'A did not disconnect on targeted restart');
  const after = tick();
  await until(() => tick() > after + 2, 'B PTY did not continue through A restart');
  assert.equal(b.isConnected, true);
  const aAfterRestart = await reconnect(aID);
  assert.equal((await aAfterRestart.listTerminals(undefined, undefined, {workspaceId:workspace.workspace.id})).terminals.some((entry) => entry.id === target.terminal.id), false);

  // The PTY remains active beyond one grant lifetime while renewal is healthy.
  const renewing = tick();
  await until(() => tick() > renewing + 56, 'B failed to stream past the original 8s lease', 11_000);
  await admin('pause-renewal');
  const lastRenewal = tick();
  await until(() => tick() > lastRenewal + 3, 'temporary CP error disconnected B early');
  await until(() => !b.isConnected, 'B remained connected after the lease expired');
  await admin('resume-renewal');

  const bAfterOutage = await reconnect(bID);
  assert.equal((await bAfterOutage.listTerminals(undefined, undefined, {workspaceId:workerBWorkspace.workspace.id})).terminals.some((entry) => entry.id === terminalId), true);
  await admin('restart-central');
  await until(() => !bAfterOutage.isConnected, 'B transport did not close on central restart');
  const bAfterRestart = await reconnect(bID);
  const resumed = bAfterRestart.observeTerminal(terminalId, (event) => {
    if (event.type === 'output') chunks.push(Buffer.from(event.data).toString());
  });
  await resumed.ready;
  const beforeResume = tick();
  await until(() => tick() > beforeResume + 2, 'original B PTY did not resume after central restart');
  await resumed.release();
  await bAfterRestart.killTerminal(terminalId);
  console.log('stock SDK confirmed scoped restart denial, password and download isolation, A revocation and restart, B PTY streaming across renewals and central restart, and bounded renewal failure');
} finally {
  await Promise.allSettled(clients.map((entry) => entry.close()));
}
