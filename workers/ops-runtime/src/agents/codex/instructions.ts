import { readFile, stat } from 'node:fs/promises';

export const codexInstructions = {
 root: '/root/.codex', nativePath: '/root/.codex/AGENTS.md', mount: '/root/.codex',
 async inspect(): Promise<string> {
  if (process.env.CODEX_HOME && process.env.CODEX_HOME !== '/root/.codex') throw new Error('non-default-codex-home');
  await stat('/opt/agents/codex/node_modules/.bin/codex');
  try {
   const override = await readFile('/root/.codex/AGENTS.override.md', 'utf8');
   if (override.trim()) return 'AGENTS.override.md shadows AGENTS.md; override retained';
  } catch (error) { if (!(error instanceof Error && 'code' in error && error.code === 'ENOENT')) throw error; }
  return 'Native adoption unconfirmed; project instructions and other native settings remain in effect';
 },
};
