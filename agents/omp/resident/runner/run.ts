import { realpath } from 'node:fs/promises';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { ModelRegistry } from '@oh-my-pi/pi-coding-agent/config/model-registry';
import { Settings } from '@oh-my-pi/pi-coding-agent/config/settings';
import { createAgentSession, discoverAuthStorage } from '@oh-my-pi/pi-coding-agent/sdk';
import { SessionManager } from '@oh-my-pi/pi-coding-agent/session/session-manager';

// The real bridge owns stdin and the process. Stdout is reserved for frames.
console.log = console.info = console.debug = console.error.bind(console);

const maxReportBytes = 128 * 1024;
const frames = createInterface({ input: process.stdin, crlfDelay: Infinity });
const lines = frames[Symbol.asyncIterator]();
const send = (frame: object) => {
  const { promise, resolve, reject } = Promise.withResolvers<void>();
  process.stdout.write(JSON.stringify(frame) + '\n', err => err ? reject(err) : resolve());
  return promise;
};

function object(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

// SDK model authorization and header resolution allow !command values in
// native sessions. No model projection consumed by this runner may invoke one.
function hasCommand(value: unknown, seen = new Set<unknown>()): boolean {
  if (typeof value === 'string') return value.startsWith('!');
  if (object(value) || Array.isArray(value)) {
    if (seen.has(value)) return false;
    seen.add(value);
    return Object.values(value).some(child => hasCommand(child, seen));
  }
  return false;
}

let failure = 'sdk_setup_failed';
try {
  const first = await lines.next();
  const manifest: unknown = first.done ? undefined : JSON.parse(first.value);
  if (!object(manifest) || typeof manifest.model !== 'string' || typeof manifest.systemInstructions !== 'string' ||
      !Array.isArray(manifest.tools) || manifest.tools.length !== 0 || !process.env.HOME || !process.argv[2]) {
    throw new Error('invalid runner bootstrap');
  }
  const separator = manifest.model.indexOf('/');
  const provider = manifest.model.slice(0, separator);
  const modelId = manifest.model.slice(separator + 1);
  const cwd = process.cwd();
  const agentDir = join(process.env.HOME, 'agent');
  const history = process.argv[2];
  // Realpath pins the projected Kubernetes generation. No credentials are
  // copied into the work or history directories.
  failure = 'model_not_configured';
  const modelsPath = await realpath('/etc/omp-config/models.yml');
  const projection: unknown = Bun.YAML.parse(await Bun.file(modelsPath).text());
  if (!object(projection) || !object(projection.providers) || !Object.hasOwn(projection.providers, provider) || hasCommand(projection)) {
    throw new Error('unusable model projection');
  }
  const settings = Settings.isolated();
  const auth = await discoverAuthStorage(agentDir, { settings, cwd });
  try {
    const registry = new ModelRegistry(auth, modelsPath, { settings, cacheDbPath: join(agentDir, 'models.db') });
    const model = registry.find(provider, modelId);
    if (!model || registry.getError()) throw new Error('unavailable model');
    failure = 'sdk_setup_failed';
    const manager = SessionManager.create(cwd, history);
    const { session } = await createAgentSession({
      cwd, agentDir, settings, authStorage: auth, modelRegistry: registry, model,
      sessionManager: manager, systemPrompt: manifest.systemInstructions, disableModelFallback: true,
      skills: [], rules: [], contextFiles: [], noContextFiles: true, promptTemplates: [], slashCommands: [],
      preloadedCustomToolPaths: [], disableExtensionDiscovery: true, enableMCP: false, enableLsp: false,
      restrictToolNames: true, customTools: [], toolNames: [],
    });
    let report: string;
    try {
      failure = 'sdk_tools_present';
      if (session.getEnabledToolNames().length !== 0) throw new Error('SDK exposed tools');
      await send({ type: 'ready' });
      const next = await lines.next();
      const input: unknown = next.done ? undefined : JSON.parse(next.value);
      failure = 'model_request_failed';
      if (typeof input !== 'string' || input.length === 0) throw new Error('invalid input frame');
      // Business input is a literal user message, not an interactive OMP prompt
      // (AgentSession.prompt expands file mentions even with templates disabled).
      await session.agent.prompt(input);
      await session.waitForRunEnd();
      const message = session.getLastAssistantMessage();
      failure = 'history_write_failed';
      await manager.flush();
      failure = 'model_request_failed';
      if (!message || message.stopReason !== 'stop') throw new Error('model did not finish');
      report = message.content.flatMap(part => part.type === 'text' ? [part.text] : []).join('\n');
      failure = 'empty_report';
      if (!report.trim()) throw new Error('empty report');
      failure = 'report_too_large';
      if (Buffer.byteLength(report) > maxReportBytes) throw new Error('large report');
    } finally {
      await session.dispose();
    }
    await send({ type: 'succeeded', report });
  } finally {
    auth.close();
  }
} catch {
  await send({ type: 'failed', failure });
} finally {
  frames.close();
}
