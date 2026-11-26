import { mkdir, writeFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';

// Paseo evaluates a bundled server entry without its installation directory.
const buildDir = new URL('../server/build/', import.meta.url);
await mkdir(buildDir, { recursive: true });
await writeFile(new URL('runtime.json', buildDir), JSON.stringify({
  entry: fileURLToPath(new URL('./agent.ts', import.meta.url)),
}) + '\n');
