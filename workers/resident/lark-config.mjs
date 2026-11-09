import { mkdir, readFile, writeFile, rename, lstat } from 'node:fs/promises';

const id = process.env.PLATFORM_LARK_CONFIG_ID;
if (id) {
  if (!/^lark-[0-9a-f]{12}$/.test(id) || !/^cli_[A-Za-z0-9]+$/.test(process.env.PLATFORM_LARK_APP_ID ?? '') || !['feishu', 'lark'].includes(process.env.PLATFORM_LARK_BRAND ?? '')) throw new Error('invalid-lark-projection');
  const root = `/var/lib/worker-content/lark/${id}`;
  if (process.env.LARKSUITE_CLI_CONFIG_DIR !== `${root}/config` || process.env.LARKSUITE_CLI_DATA_DIR !== `${root}/data`) throw new Error('invalid-lark-native-path');
  // Credential directories are never linked to HOME or exported as ordinary configuration.
  for (const path of ['/var/lib/worker-content/lark', root, `${root}/config`, `${root}/data`]) {
    await mkdir(path, { mode: 0o700 }).catch((error) => { if (error.code !== 'EEXIST') throw error; });
    const stat = await lstat(path);
    if (!stat.isDirectory() || (stat.mode & 0o077) !== 0) throw new Error('unsafe-lark-native-directory');
  }
  const path = `${root}/config/config.json`;
  let config;
  try { config = JSON.parse(await readFile(path, 'utf8')); }
  catch (error) {
    if (error.code !== 'ENOENT') throw new Error('invalid-lark-native-config');
    config = { currentApp: id, apps: [{ name: id, appId: process.env.PLATFORM_LARK_APP_ID, brand: process.env.PLATFORM_LARK_BRAND, defaultAs: 'bot', appSecret: { source: 'file', id: '/etc/platform-lark/app-secret' }, users: [] }] };
    await writeFile(`${path}.next`, `${JSON.stringify(config)}\n`, { mode: 0o600 });
    await rename(`${path}.next`, path);
  }
  const app = config.apps?.find((item) => item.name === id);
  if (config.currentApp !== id || config.apps.length !== 1 || app?.appId !== process.env.PLATFORM_LARK_APP_ID || app.brand !== process.env.PLATFORM_LARK_BRAND || app.defaultAs !== 'bot' || app.appSecret?.source !== 'file' || app.appSecret.id !== '/etc/platform-lark/app-secret') throw new Error('lark-native-config-conflicts-with-selection');
}
