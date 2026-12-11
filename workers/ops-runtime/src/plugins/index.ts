import { spawn, type ChildProcess } from 'node:child_process';
import { readFile, readdir, realpath, stat } from 'node:fs/promises';
import { homedir } from 'node:os';
import { join, relative, sep } from 'node:path';
import { createInterface } from 'node:readline';
import type { IpcServer } from '../ipc/index.js';
import { withNativeWriter, writerBusy } from '../native-writer.js';

type Agent = 'codex' | 'omp';
type Row = Record<string, unknown>;
type Plugin = { id: string; name: string; source: string; origin: 'native'; marketplace?: string; path?: string; version?: string; enabled?: boolean; scope: 'user'; recovery: 'persistent' | 'unknown' };
type Hook = { key: string; pluginId: string; source: string; sourcePath: string; eventName: string; command?: string; currentHash?: string; trustStatus: string; enabled?: boolean; isManaged?: boolean; displayOrder?: number; registration: 'unknown'; execution: 'unknown' };
type Inventory = { agent: Agent; scope: 'user'; sources: { name: string; source: string; path?: string; configuredPlugins?: string[] }[]; plugins: Plugin[]; hooks: Hook[]; hookDiscovery: 'succeeded' | 'unknown'; reason?: string };
type Result = { status: 'completed' | 'partial' | 'unknown' | 'failed'; native: 'succeeded' | 'failed' | 'unknown'; persistence: 'succeeded' | 'unknown'; reason?: string; effect: 'new-session' };
function record(value: unknown): value is Row { return value !== null && typeof value === 'object' && !Array.isArray(value); }
function rows(value: unknown): Row[] {
  if (!Array.isArray(value) || !value.every(record)) throw new Error('native-inventory-unconfirmed');
  return value;
}
function text(value: unknown): string {
  if (typeof value !== 'string') throw new Error('native-inventory-unconfirmed');
  return value;
}
function source(value: unknown): string {
  const result = text(value);
  const start = result.search(/(?:https?|ssh):\/\//);
  if (start >= 0) {
    try {
      const url = new URL(result.slice(start));
      if (url.username && url.username !== 'git') url.username = '';
      url.password = ''; url.search = '';
      return result.slice(0, start) + url.toString();
    } catch { return 'native-source-unavailable'; }
  }
  return result;
}
function agent(value: unknown): Agent {
  if (value !== 'codex' && value !== 'omp') throw new Error('invalid-plugin-agent');
  return value;
}
const codexHome = process.env.CODEX_HOME || join(homedir(), '.codex');
const binaries = { codex: '/opt/agents/codex/node_modules/.bin/codex', omp: '/opt/agents/omp/bin/omp' };

function killGroup(child: ChildProcess): void {
  if (!child.pid) return;
  try { process.kill(-child.pid, 'SIGKILL'); } catch { child.kill('SIGKILL'); }
}

// Only fixed executables/argument lists reach this boundary. Kill the whole
// operation group on deadline and await close before releasing writer ownership.
async function run(executable: string, args: string[], signal?: AbortSignal): Promise<string> {
  signal?.throwIfAborted();
  const { promise, resolve, reject } = Promise.withResolvers<string>();
  const child = spawn(executable, args, { cwd: '/', detached: true, stdio: ['ignore', 'pipe', 'ignore'] });
  let output = '', uncertain = false;
  const terminate = () => {
    if (uncertain) return;
    uncertain = true;
    killGroup(child);
  };
  const timer = setTimeout(terminate, 120_000);
  signal?.addEventListener('abort', terminate, { once: true });
  child.stdout.on('data', (chunk: Buffer) => {
    if (uncertain) return;
    output += chunk.toString();
    if (Buffer.byteLength(output) > 2 * 1024 * 1024) terminate();
  });
  child.on('error', terminate);
  child.once('exit', code => { if (code !== 0) terminate(); });
  child.once('close', code => {
    clearTimeout(timer);
    signal?.removeEventListener('abort', terminate);
    if (code !== 0 || uncertain) reject(new Error('native-operation-unconfirmed')); else resolve(output);
  });
  return promise;
}

async function codexRPC<T>(operation: (request: (method: string, params: Row) => Promise<unknown>) => Promise<T>, signal?: AbortSignal): Promise<T> {
  signal?.throwIfAborted();
  const child = spawn(binaries.codex, ['app-server', '--stdio'], { cwd: '/', detached: true, stdio: ['pipe', 'pipe', 'ignore'] });
  let id = 0;
  const pending = new Map<number, { resolve: (value: unknown) => void; reject: (reason: Error) => void }>();
  const { promise: closed, resolve: close } = Promise.withResolvers<void>();
  let failed = false;
  const fail = () => {
    failed = true;
    for (const p of pending.values()) p.reject(new Error('native-rpc-unconfirmed'));
    pending.clear();
  };
  child.once('close', () => { fail(); close(); });
  child.once('exit', code => { if (code !== 0) fail(); });
  child.on('error', fail);
  child.stdin.on('error', fail);
  signal?.addEventListener('abort', fail, { once: true });
  const timer = setTimeout(fail, 30_000);
  createInterface({ input: child.stdout }).on('error', fail).on('line', (line) => {
    try {
      const frame: unknown = JSON.parse(line);
      if (!record(frame) || typeof frame.id !== 'number') return;
      const p = pending.get(frame.id); if (!p) return;
      pending.delete(frame.id);
      if (frame.error) p.reject(new Error('native-rpc-rejected')); else p.resolve(frame.result);
    } catch { fail(); }
  });
  const request = (method: string, params: Row): Promise<unknown> => {
    if (failed) return Promise.reject(new Error('native-rpc-unconfirmed'));
    const { promise, resolve, reject } = Promise.withResolvers<unknown>();
    pending.set(++id, { resolve, reject });
    child.stdin.write(JSON.stringify({ id, method, params }) + '\n');
    return promise;
  };
  try {
    await request('initialize', { clientInfo: { name: 'agent-platform-plugins', version: '1' }, capabilities: { experimentalApi: true } });
    return await operation(request);
  } finally {
    clearTimeout(timer);
    signal?.removeEventListener('abort', fail);
    killGroup(child);
    await closed;
  }
}
async function hooks(request: (method: string, params: Row) => Promise<unknown>): Promise<Row[]> {
  const result = await request('hooks/list', { cwds: ['/'] });
  if (!record(result)) throw new Error('native-hooks-unconfirmed');
  const entries = rows(result.data);
  if (entries.some(entry => rows(entry.errors).length > 0)) throw new Error('native-hooks-unconfirmed');
  return entries.flatMap(entry => rows(entry.hooks)).filter(h => h.source === 'plugin' && typeof h.pluginId === 'string');
}
async function persistentMounts(): Promise<string[]> {
  const mounts = (await readFile('/proc/self/mountinfo', 'utf8')).split('\n');
  return mounts.flatMap(line => {
    const parts = line.split(' '), separator = parts.indexOf('-');
    const path = parts[4], fsType = separator >= 6 ? parts[separator + 1] : undefined;
    return path && fsType && [codexHome, '/var/lib/omp-state', '/workspace', '/var/lib/worker-content'].includes(path) && !['tmpfs', 'ramfs', 'overlay'].includes(fsType) ? [path] : [];
  });
}

async function persistent(path: string, mounts: string[]): Promise<boolean> {
  if (mounts.length === 0) return false;
  const resolved = await realpath(path);
  return mounts.some(mount => resolved === mount || resolved.startsWith(mount + '/'));
}

function codexPluginPath(market: string, name: string, version: string): string | undefined {
  const parts = [market, name, version];
  if (parts.every(part => part !== '.' && part !== '..' && !/[\/\\]/.test(part))) return join(codexHome, 'plugins/cache', ...parts);
}

async function codexInstalled(signal?: AbortSignal): Promise<Row[]> {
  const data: unknown = JSON.parse(await run(binaries.codex, ['plugin', 'list', '--json'], signal));
  if (!record(data)) throw new Error('native-inventory-unconfirmed');
  return rows(data.installed);
}

async function codexMarketplaces(signal: AbortSignal): Promise<Row[]> {
  const data: unknown = JSON.parse(await run(binaries.codex, ['plugin', 'marketplace', 'list', '--json'], signal));
  if (!record(data)) throw new Error('native-inventory-unconfirmed');
  return rows(data.marketplaces);
}

async function codexDetails(signal: AbortSignal) {
  return codexRPC(async request => {
    const config = await request('config/read', {});
    if (!record(config) || !record(config.config)) throw new Error('native-config-unconfirmed');
    const configured = record(config.config.plugins) ? Object.keys(config.config.plugins) : [];
    try {
      const found = (await hooks(request)).map((h): Hook => ({
        key: text(h.key), pluginId: text(h.pluginId), source: text(h.source), sourcePath: text(h.sourcePath),
        eventName: text(h.eventName), command: typeof h.command === 'string' ? h.command : undefined,
        currentHash: text(h.currentHash), trustStatus: text(h.trustStatus), enabled: typeof h.enabled === 'boolean' ? h.enabled : undefined,
        isManaged: h.isManaged === true, displayOrder: typeof h.displayOrder === 'number' ? h.displayOrder : undefined,
        registration: 'unknown', execution: 'unknown',
      }));
      return { configured, found };
    } catch { return { configured, found: undefined }; }
  }, signal).catch(() => undefined);
}

async function codexInventoryInputs() {
  const controller = new AbortController();
  const reads = [codexInstalled(controller.signal), codexMarketplaces(controller.signal), codexDetails(controller.signal)] as const;
  try { return await Promise.all(reads); }
  catch (error) {
    controller.abort();
    await Promise.allSettled(reads);
    throw error;
  }
}

async function inventory(target: Agent): Promise<Inventory> {
  if (target === 'omp') {
    const data: unknown = JSON.parse(await run('/opt/agents/omp/bin/bun', ['/usr/local/lib/omp-plugin-inventory.mjs']));
    if (!record(data)) throw new Error('native-inventory-unconfirmed');
    const sources = rows(data.sources).map(s => ({ name: text(s.name), source: source(s.source), path: typeof s.path === 'string' ? s.path : undefined }));
    const plugins: Plugin[] = [];
    const installed = rows(data.plugins);
    const mounts = installed.length === 0 ? [] : await persistentMounts().catch(() => []);
    for (const p of installed) {
      const path = text(p.path);
      plugins.push({ id: text(p.id), name: text(p.name), source: source(p.source), origin: 'native', path, version: text(p.version), enabled: typeof p.enabled === 'boolean' ? p.enabled : undefined, scope: 'user', recovery: await persistent(path, mounts).catch(() => false) ? 'persistent' : 'unknown' });
    }
    const found = rows(data.hooks).map(h => ({ key: text(h.key), pluginId: text(h.pluginId), source: source(h.source), sourcePath: text(h.sourcePath), eventName: text(h.eventName), trustStatus: 'native', registration: 'unknown' as const, execution: 'unknown' as const }));
    return { agent: target, scope: 'user', sources, plugins, hooks: found, hookDiscovery: data.hookDiscovery === 'succeeded' ? 'succeeded' : 'unknown' };
  }
  const [installed, marketplaces, details] = await codexInventoryInputs();
  const sources: Inventory['sources'] = marketplaces.map(s => {
    const name = text(s.name), path = text(s.root), nativeSource = s.marketplaceSource;
    const configuredPlugins = record(nativeSource) && nativeSource.sourceType === 'git' ? details?.configured.filter(id => id.slice(id.lastIndexOf('@') + 1) === name) : undefined;
    return { name, source: record(nativeSource) ? source(nativeSource.source) : path, path, configuredPlugins };
  });
  const plugins: Plugin[] = [];
  const mounts = installed.length === 0 ? [] : await persistentMounts().catch(() => []);
  for (const p of installed) {
    const name = text(p.name), market = text(p.marketplaceName), version = text(p.version);
    const path = codexPluginPath(market, name, version);
    plugins.push({ id: text(p.pluginId), name, marketplace: market, source: record(p.marketplaceSource) ? source(p.marketplaceSource.source) : market, origin: 'native', path, version, enabled: typeof p.enabled === 'boolean' ? p.enabled : undefined, scope: 'user', recovery: path && await persistent(path, mounts).catch(() => false) ? 'persistent' : 'unknown' });
  }
  if (!details?.found) return { agent: target, scope: 'user', sources, plugins, hooks: [], hookDiscovery: 'unknown', reason: 'native-plugin-details-unconfirmed' };
  return { agent: target, scope: 'user', sources, plugins, hooks: details.found, hookDiscovery: 'succeeded' };
}

async function review(key: unknown, currentHash: unknown) {
  if (typeof key !== 'string' || typeof currentHash !== 'string') throw new Error('invalid-hook-review');
  const found = await codexRPC(hooks);
  const hook = found.find(h => h.key === key && h.currentHash === currentHash);
  if (!hook) throw new Error('native-hook-review-stale');
  const sourcePath = text(hook.sourcePath), pluginId = text(hook.pluginId);
  const plugin = (await codexInstalled()).find(p => p.pluginId === pluginId);
  const path = plugin && codexPluginPath(text(plugin.marketplaceName), text(plugin.name), text(plugin.version));
  if (!path) throw new Error('native-hook-source-unconfirmed');
  const root = await realpath(path);
  const files: { path: string; content: string }[] = [];
  let contentComplete = true, bytes = 0;
  const visited = new Set<string>();
  // Best-effort source display, never an additional fingerprint. Any omitted
  // content makes the review incomplete; native currentHash alone binds trust.
  async function visit(path: string): Promise<void> {
    if (files.length >= 128 || bytes >= 262144) { contentComplete = false; return; }
    const actual = await realpath(path);
    if (actual !== root && !actual.startsWith(root + sep)) { contentComplete = false; return; }
    if (visited.has(actual)) return;
    if (visited.size >= 256) { contentComplete = false; return; }
    visited.add(actual);
    const info = await stat(path);
    if (info.isDirectory()) {
      for (const entry of await readdir(path)) {
        if (['.git', '.venv', '__pycache__', 'node_modules', '.env', '.npmrc', '.netrc'].includes(entry) || /\.(pyc|egg-info)$/.test(entry)) { contentComplete = false; continue; }
        await visit(join(path, entry));
      }
    } else if (info.isFile()) {
      if (info.size + bytes > 262144) { contentComplete = false; return; }
      const content = await readFile(path, 'utf8');
      if (content.includes('\0')) { contentComplete = false; return; }
      files.push({ path: relative(root, path), content }); bytes += info.size;
    }
  }
  try { await visit(root); } catch { contentComplete = false; }
  if (!files.length || !files.some(f => join(root, f.path) === sourcePath)) contentComplete = false;
  if (!(await codexRPC(hooks)).some(h => h.key === key && h.currentHash === currentHash)) throw new Error('native-hook-review-stale');
  return { key, currentHash, pluginId, sourcePath, command: typeof hook.command === 'string' ? hook.command : undefined, files, contentComplete };
}


export function registerPluginOperations(server: IpcServer): void {
  server.on('plugins/list', async p => ({ ...await inventory(agent(p.agent)), busy: writerBusy(server) }));
  server.on('plugins/review', async p => {
    if (agent(p.agent) !== 'codex') throw new Error('native-hook-review-unavailable');
    return review(p.key, p.currentHash);
  });
  server.on('plugins/apply', async p => withNativeWriter(server, async (): Promise<Result> => {
    const target = agent(p.agent);
    if (!['install', 'uninstall', 'trust', 'untrust', 'enable', 'disable', 'plugin-enable', 'plugin-disable', 'update', 'update-marketplace'].includes(text(p.action))) throw new Error('invalid-plugin-action');
    if (p.confirmed !== true) throw new Error('native-plugin-confirmation-required');
    let ack = false, dispatched = false;
    async function setCodexEnabled(pluginId: string, enabled: boolean): Promise<void> {
      await codexRPC(async request => {
        const config = await request('config/read', { includeLayers: true });
        if (!record(config)) throw new Error('native-config-unconfirmed');
        const user = rows(config.layers).find(layer => record(layer.name) && layer.name.type === 'user' && !layer.name.profile);
        if (!user || !record(user.config) || typeof user.version !== 'string') throw new Error('native-config-unconfirmed');
        const settings = record(user.config.plugins) ? user.config.plugins : {};
        const previous = record(settings[pluginId]) ? settings[pluginId] : {};
        dispatched = true;
        await request('config/batchWrite', { edits: [{ keyPath: 'plugins', value: { ...settings, [pluginId]: { ...previous, enabled } }, mergeStrategy: 'replace' }], filePath: null, expectedVersion: user.version, reloadUserConfig: true });
      });
    }
    try {
      if (!await persistent(target === 'codex' ? codexHome : '/var/lib/omp-state', await persistentMounts())) throw new Error('native-state-role-unavailable');
      if (target === 'omp' && await realpath(join(process.env.XDG_DATA_HOME || '/run/omp-data', 'omp/plugins')) !== '/var/lib/omp-state/plugins') throw new Error('native-state-role-unavailable');
      if (['trust', 'untrust', 'enable', 'disable'].includes(text(p.action))) {
        if (target !== 'codex' || typeof p.key !== 'string' || typeof p.currentHash !== 'string') throw new Error('invalid-native-hook-request');
        await codexRPC(async request => {
          const found = (await hooks(request)).find(h => h.key === p.key && h.currentHash === p.currentHash);
          if (!found || found.isManaged === true) throw new Error('native-hook-review-stale');
          if (p.action === 'enable' && found.trustStatus !== 'trusted') throw new Error('native-hook-trust-required');
          const config = await request('config/read', { includeLayers: true });
          if (!record(config)) throw new Error('native-config-unconfirmed');
          const user = rows(config.layers).find(layer => record(layer.name) && layer.name.type === 'user' && !layer.name.profile);
          if (!user || !record(user.config) || typeof user.version !== 'string') throw new Error('native-config-unconfirmed');
          const settings = record(user.config.hooks) && record(user.config.hooks.state) ? user.config.hooks.state : {};
          const key = text(found.key), previous = record(settings[key]) ? settings[key] : {};
          const state = { ...previous };
          if (p.action === 'trust') state.trusted_hash = found.currentHash;
          else if (p.action === 'untrust') delete state.trusted_hash;
          else state.enabled = p.action === 'enable';
          dispatched = true;
          await request('config/batchWrite', { edits: [{ keyPath: 'hooks.state', value: { ...settings, [key]: state }, mergeStrategy: 'replace' }], filePath: null, expectedVersion: user.version, reloadUserConfig: true });
          const observed = (await hooks(request)).find(h => h.key === key && h.currentHash === p.currentHash);
          if (!observed || (p.action === 'trust' ? observed.trustStatus !== 'trusted' : p.action === 'untrust' ? observed.trustStatus === 'trusted' : observed.enabled !== (p.action === 'enable'))) throw new Error('native-operation-unconfirmed');
          ack = true;
        });
      } else {
        const value = text(p.target);
        if (!value || value.length > 2048 || value.startsWith('-') || /[\x00-\x1f]/.test(value)) throw new Error('invalid-plugin-target');
        if (p.action === 'install') {
          let args: string[];
          const before = await inventory(target);
          const installed = before.plugins.find(plugin => plugin.id === value);
          const replacing = p.replaceDefinition === true;
          if (installed && !replacing) throw new Error('native-plugin-already-installed');
          if (typeof p.packageSpec === 'string') {
            const spec = p.packageSpec;
            const name = spec.lastIndexOf('@') > 0 ? spec.slice(0, spec.lastIndexOf('@')) : spec;
            if (target !== 'omp' || spec.length > 512 || !/^(@[A-Za-z0-9_.-]+\/)?[A-Za-z0-9][A-Za-z0-9_.-]*(@[A-Za-z0-9*~^][A-Za-z0-9.+*~^_-]*)?$/.test(spec) || name !== value) throw new Error('invalid-native-plugin-source');
            args = ['plugin', 'install', spec];
            if (installed) args.push('--force');
          } else {
            if (typeof p.marketplace !== 'string' || typeof p.marketplaceName !== 'string' || !/^[A-Za-z0-9_.-]+@[A-Za-z0-9_.-]+$/.test(value) || !value.endsWith('@' + p.marketplaceName)) throw new Error('invalid-native-plugin-selector');
            let httpCatalog = false;
            try {
              const url = new URL(p.marketplace);
              const gitSource = /^https:\/\/github\.com\/[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(p.marketplace) && !url.pathname.endsWith('.json');
              httpCatalog = target === 'omp' && url.protocol === 'https:' && !url.username && !url.password && !url.search && !url.hash && !gitSource;
            } catch { /* Rejected by the source check below. */ }
            if (p.marketplace.length > 2048 || (!httpCatalog && (!/^https:\/\/github\.com\/[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(p.marketplace) || p.marketplace.includes('..')))) throw new Error('invalid-native-plugin-source');
            const registered = before.sources.find(s => s.name === p.marketplaceName);
            const canonical = (input: string) => httpCatalog ? input : input.replace(/^(?:https:\/\/github\.com\/|github:)/, '').replace(/\.git\/?$/, '').replace(/\/$/, '');
            if (registered && canonical(registered.source) !== canonical(p.marketplace)) throw new Error('native-plugin-source-conflict');
            if (!registered) {
              dispatched = true;
              await run(binaries[target], ['plugin', 'marketplace', 'add', p.marketplace]);
            }
            args = ['plugin', target === 'codex' ? 'add' : 'install', value];
            if (target === 'omp') {
              args.push('--scope', 'user');
              if (installed) args.push('--force');
            }
          }
          if (installed && installed.enabled === undefined) throw new Error('native-config-unconfirmed');
          dispatched = true;
          await run(binaries[target], args);
          if (target === 'omp' && installed?.enabled === false) await run(binaries.omp, ['plugin', 'disable', value]);
          if (target === 'codex' && installed?.enabled === false) await setCodexEnabled(value, false);
          const observed = (await inventory(target)).plugins.filter(plugin => plugin.id === value);
          if (observed.length !== 1 || (installed && observed[0]!.enabled !== installed.enabled)) throw new Error('native-operation-unconfirmed');
          ack = true;
        } else if (p.action === 'update-marketplace') {
          if (target !== 'codex') throw new Error('invalid-plugin-target');
          const before = await inventory(target);
          const market = before.sources.find(s => s.name === value && s.configuredPlugins !== undefined);
          if (!market) throw new Error('native-marketplace-not-configured');
          dispatched = true;
          const result: unknown = JSON.parse(await run(binaries.codex, ['plugin', 'marketplace', 'upgrade', value, '--json']));
          if (!record(result) || !Array.isArray(result.selectedMarketplaces) || result.selectedMarketplaces.length !== 1 || result.selectedMarketplaces[0] !== value || !Array.isArray(result.errors) || result.errors.length !== 0) throw new Error('native-operation-unconfirmed');
          const observed = await inventory(target);
          if (!observed.sources.some(s => s.name === value && s.configuredPlugins !== undefined) || market.configuredPlugins!.some(id => !observed.plugins.some(plugin => plugin.id === id))) throw new Error('native-operation-unconfirmed');
          ack = true;
        } else {
          let args: string[];
          const state = await inventory(target);
          const installed = state.plugins.filter(plugin => plugin.id === value);
          if (installed.length !== 1) throw new Error('native-plugin-not-installed');
          const before = installed[0]!;
          if (p.action === 'update' && target !== 'omp') throw new Error('invalid-plugin-target');
          if (p.action === 'plugin-enable' || p.action === 'plugin-disable') {
            const enabled = p.action === 'plugin-enable';
            if (target === 'codex') {
              await setCodexEnabled(value, enabled);
              args = [];
            } else args = ['plugin', enabled ? 'enable' : 'disable', value, '--scope', 'user'];
          } else if (p.action === 'update') {
            if (typeof before.enabled !== 'boolean') throw new Error('native-config-unconfirmed');
            const market = value.slice(value.lastIndexOf('@') + 1);
            if (value.includes('@') && state.sources.some(s => s.name === market)) {
              dispatched = true;
              await run(binaries.omp, ['plugin', 'marketplace', 'update', market]);
            }
            args = ['plugin', 'upgrade', value, '--scope', 'user'];
          } else {
            args = ['plugin', target === 'codex' ? 'remove' : 'uninstall', value];
            if (target === 'omp') args.push('--scope', 'user');
          }
          if (args.length) { dispatched = true; await run(binaries[target], args); }
          const observed = (await inventory(target)).plugins.filter(plugin => plugin.id === value);
          if (p.action === 'uninstall' ? observed.length !== 0 : observed.length !== 1 || (p.action === 'update' ? observed[0]!.enabled !== before.enabled || (value.lastIndexOf('@') > 0 && observed[0]!.source !== before.source) : observed[0]!.enabled !== (p.action === 'plugin-enable'))) throw new Error('native-operation-unconfirmed');
          ack = true;
        }
      }
      await run('/usr/local/bin/mcp-config', ['--persist', target]);
      return { status: 'completed', native: 'succeeded', persistence: 'succeeded', effect: 'new-session' };
    } catch (error) {
      const safeReasons = ['native-state-role-unavailable', 'invalid-native-plugin-source', 'invalid-native-plugin-selector', 'invalid-plugin-target', 'native-plugin-source-conflict', 'native-plugin-not-installed', 'native-plugin-already-installed', 'native-marketplace-not-configured', 'native-hook-review-stale', 'native-hook-trust-required', 'invalid-native-hook-request', 'native-config-unconfirmed'];
      const reason = error instanceof Error && safeReasons.includes(error.message) ? error.message : 'native-operation-unconfirmed';
      return { status: ack ? 'partial' : dispatched || reason === 'native-operation-unconfirmed' ? 'unknown' : 'failed', native: ack ? 'succeeded' : dispatched || reason === 'native-operation-unconfirmed' ? 'unknown' : 'failed', persistence: 'unknown', reason: ack ? 'ordinary-state-persistence-unconfirmed' : reason, effect: 'new-session' };
    }
  }));
}
