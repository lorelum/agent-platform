import { realpath } from 'node:fs/promises';
import { dirname, join, sep } from 'node:path';
import { pathToFileURL } from 'node:url';

// Native discovery only: never import a plugin entry or register its handlers here.
const root = '/opt/agents/omp/node_modules/@oh-my-pi/pi-coding-agent/src';
const load = (file) => import(pathToFileURL(join(root, file)).href);
const { PluginManager } = await load('extensibility/plugins/manager.ts');
const { MarketplaceManager, getMarketplacesRegistryPath, getInstalledPluginsRegistryPath, getMarketplacesCacheDir, getPluginsCacheDir } = await load('extensibility/plugins/marketplace/index.ts');
const manager = new MarketplaceManager({ marketplacesRegistryPath: getMarketplacesRegistryPath(), installedRegistryPath: getInstalledPluginsRegistryPath(), marketplacesCacheDir: getMarketplacesCacheDir(), pluginsCacheDir: getPluginsCacheDir() });
const sources = (await manager.listMarketplaces()).map(s => ({ name: s.name, source: s.sourceUri, path: s.catalogPath }));
const npm = await new PluginManager('/').list();
const marketplace = await manager.listInstalledPlugins();
const manifest = Bun.file(join(dirname(getInstalledPluginsRegistryPath()), 'package.json'));
const dependencies = await manifest.exists() ? (await manifest.json()).dependencies ?? {} : {};
const plugins = [];
for (const p of npm) plugins.push({ id: p.name, name: p.name, path: p.path, version: p.version, enabled: p.enabled, source: dependencies[p.name] ?? await realpath(p.path), scope: 'user' });
for (const p of marketplace.filter(p => p.scope === 'user')) for (const entry of p.entries) plugins.push({ id: p.id, name: p.id.split('@')[0], source: sources.find(s => s.name === p.id.split('@')[1])?.source ?? p.id.split('@')[1], path: entry.installPath, version: entry.version, enabled: entry.enabled !== false, scope: 'user' });
const { getAllPluginHookPaths } = await load('extensibility/plugins/loader.ts');
const { loadCapability } = await load('discovery/index.ts');
let hooks = [], hookDiscovery = 'succeeded';
try {
  const paths = await getAllPluginHookPaths('/');
  const discovered = await loadCapability('hooks', { cwd: '/' });
  const entries = new Map(paths.map(path => [path, 'entry']));
  for (const hook of discovered.items) entries.set(hook.path, `${hook.type}:${hook.tool}`);
  for (const p of plugins) {
    const base = await realpath(p.path);
    const seen = new Set();
    for (const [entry, eventName] of entries) {
      const actual = await realpath(entry);
      if (!seen.has(actual) && (actual === base || actual.startsWith(base + sep))) {
        seen.add(actual);
        hooks.push({ key: p.id + ':' + actual, pluginId: p.id, source: p.source, sourcePath: actual, eventName, trustStatus: 'native', registration: 'unknown', execution: 'unknown' });
      }
    }
  }
} catch { hookDiscovery = 'unknown'; }
process.stdout.write(JSON.stringify({ sources, plugins, hooks, hookDiscovery }));
