import { mkdir, mkdtemp, readFile, writeFile } from 'node:fs/promises';
import { dirname, join } from 'node:path';
import { createInterface } from 'node:readline';
import { ProviderInputSchema, type ProviderInput } from '@getpaseo/plugin/server/provider';
import { z } from 'zod';
import { agentDefinition, definitionRef } from '../shared/agent-definition.ts';
import { createCustomOMPProvider } from '../server/provider.ts';

const [agentId, configId, rawRevision] = process.argv.slice(2);
const ref = definitionRef.parse({ configId, revision: Number(rawRevision) });
if (!/^[a-zA-Z0-9_-]{1,64}$/.test(agentId)) throw new Error('Invalid Paseo Agent ID');

const bundleIdentity = z.object({ definition: z.object({ id: z.string(), revision: z.number() }).loose() }).loose();
const bundleSchema = z.object({ definition: agentDefinition, files: z.record(z.string(), z.string()) });
const capabilities = ['prompt.message', 'prompt.command', 'session.persistence', 'session.configure', 'permission'] as const;
const input = createInterface({ input: process.stdin });
const lines = input[Symbol.asyncIterator]();
const first = await lines.next();
if (first.done) process.exit(0);
const open = ProviderInputSchema.parse(JSON.parse(first.value));
if (open.type !== 'session.open' || open.sessionId !== agentId) throw new Error('Custom OMP runner requires its registered Paseo Agent ID');

async function run(open: Extract<ProviderInput, { type: 'session.open' }>) {
  const catalog = await readFile('/etc/codex-config/custom-omp.json', 'utf8').catch(error => {
    if (error?.code === 'ENOENT') return '[]';
    throw error;
  });
  const bundles = z.array(bundleIdentity).parse(JSON.parse(catalog));
  const selected = bundles.find(bundle => bundle.definition.id === ref.configId && bundle.definition.revision === ref.revision);
  if (!selected) throw new Error(`Definition ${ref.configId}@${ref.revision} is unavailable on this Worker`);
  const bundle = bundleSchema.parse(selected);
  const home = await mkdtemp('/tmp/ap-omp-');
  const revisionRoot = `agents/${ref.configId}/${ref.revision}`;
  for (const [path, text] of Object.entries({ ...bundle.files, [`${revisionRoot}/agent.yml`]: JSON.stringify(bundle.definition) })) {
    if (path.includes('\\') || path.split('/').some(part => !part || part === '.' || part === '..') ||
        (!path.startsWith(`${revisionRoot}/`) && !path.startsWith('assembly/'))) {
      throw new Error(`Invalid asset path in ${ref.configId}@${ref.revision}`);
    }
    const destination = join(home, path);
    await mkdir(dirname(destination), { recursive: true });
    await writeFile(destination, text, { mode: 0o444, flag: 'wx' });
  }
  process.env.AP_OMP_HOME = home;
  process.env.AP_OMP_NATIVE_DIR = '/root/.omp/agent';
  process.env.AP_OMP_PROJECTED_MCP = '/run/platform-mcp/omp.json';
  process.env.AP_OMP_RUNTIME_DIR = join(home, 'runtime');
  process.env.AP_OMP_SESSION_ROOT = join('/var/lib/omp-state/ap-omp/sessions', agentId);
  process.env.AP_OMP_BUN = '/opt/agents/omp/bin/bun';
  const provider = createCustomOMPProvider();
  const connection = await provider.registration.connect({ versions: [1], capabilities });
  const unsubscribe = connection.onEvent(event => process.stdout.write(`${JSON.stringify(event)}\n`));
  try {
    await connection.send({ ...open, config: {
      cwd: process.cwd(), model: bundle.definition.model, mode: open.config.mode,
      thinkingOption: open.config.thinkingOption, persist: true, providerOptions: ref,
      env: {}, mcpServers: {}, settings: {},
    } });
    for await (const line of { [Symbol.asyncIterator]: () => lines }) {
      const frame = ProviderInputSchema.parse(JSON.parse(line));
      if ('sessionId' in frame && frame.sessionId === open.sessionId && frame.type !== 'session.open') {
        await connection.send(frame);
      }
    }
  } finally {
    unsubscribe();
    await connection.close();
  }
}

try {
  await run(open);
} catch (error) {
  const message = error instanceof Error ? error.message : 'Custom OMP Worker failed to open';
  process.stdout.write(`${JSON.stringify({ type: 'request.failed', requestId: open.requestId, error: { message } })}\n`);
} finally {
  input.close();
}
