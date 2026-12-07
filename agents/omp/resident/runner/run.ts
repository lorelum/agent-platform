import { readFile, readdir, realpath, rename, writeFile } from 'node:fs/promises';
import { basename, join } from 'node:path';
import { createInterface } from 'node:readline';
import type { AssistantMessage } from '@oh-my-pi/pi-ai';
import { ModelRegistry } from '@oh-my-pi/pi-coding-agent/config/model-registry';
import { Settings } from '@oh-my-pi/pi-coding-agent/config/settings';
import { createAgentSession, discoverAuthStorage } from '@oh-my-pi/pi-coding-agent/sdk';
import { SessionManager } from '@oh-my-pi/pi-coding-agent/session/session-manager';
import { reportTool, type ReportTool } from './tools/save-report';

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

async function openHistory(cwd: string, history: string, previous: string, model: string, legacy: boolean) {
  if (!previous) return SessionManager.create(cwd, history);
  let file: string;
  if (legacy) {
    const files = (await readdir(history)).filter(name => name.endsWith('.jsonl'));
    if (files.length !== 1) throw new Error('ambiguous legacy history');
    file = files[0];
  } else {
    const head: unknown = JSON.parse(await readFile(join(history, 'ap-head.json'), 'utf8'));
    if (!object(head) || head.runId !== previous || head.model !== model ||
        typeof head.file !== 'string' || basename(head.file) !== head.file || !head.file.endsWith('.jsonl')) {
      throw new Error('different history head');
    }
    file = head.file;
  }
  const manager = await SessionManager.open(join(history, file), history, undefined, { throwIfMissing: true });
  const context = manager.buildSessionContext();
  if (!context.messages.some(message => message.role === 'user')) throw new Error('missing context');
  if (legacy) {
    const last = context.messages.findLast(message => message.role === 'assistant');
    if (last?.role !== 'assistant' || `${last.provider}/${last.model}` !== model) throw new Error('incompatible history');
  }
  return manager;
}

async function saveHistory(manager: SessionManager, history: string, runId: string, model: string) {
  await manager.flush();
  const file = manager.getSessionFile();
  if (!file) throw new Error('missing saved history');
  await writeFile(join(history, 'ap-head.tmp'), JSON.stringify({ runId, model, file: basename(file) }), { mode: 0o600 });
  await rename(join(history, 'ap-head.tmp'), join(history, 'ap-head.json'));
}

function textOf(message: AssistantMessage) {
  return message.content.flatMap(part => part.type === 'text' ? [part.text] : []).join('\n');
}

let failure = 'sdk_setup_failed';
try {
  const first = await lines.next();
  const manifest: unknown = first.done ? undefined : JSON.parse(first.value);
  if (!object(manifest) || typeof manifest.model !== 'string' || typeof manifest.systemInstructions !== 'string' ||
      typeof manifest.runId !== 'string' || !Array.isArray(manifest.tools) ||
      !process.env.HOME || !process.argv[2]) {
    throw new Error('invalid runner bootstrap');
  }
  const selected = manifest.tools;
  let reports: ReportTool | undefined;
  if (selected.length !== 0) {
    if (selected.length !== 1 || selected[0] !== 'save_report' || typeof manifest.conversationId !== 'string' ||
        !object(manifest.toolPolicies) || Object.keys(manifest.toolPolicies).length !== 1 ||
        (manifest.toolPolicies.save_report !== 'allow' && manifest.toolPolicies.save_report !== 'deny' &&
          manifest.toolPolicies.save_report !== 'ask') ||
        (manifest.mode !== 'interactive' && manifest.mode !== 'unattended')) throw new Error('unknown runner tool selection');
    reports = reportTool(manifest.conversationId, manifest.runId, send);
  } else if (manifest.toolPolicies !== undefined) {
    throw new Error('unexpected zero-tool policy');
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
    failure = 'history_incompatible';
    const manager = await openHistory(cwd, history, typeof manifest.previousRunId === 'string' ? manifest.previousRunId : '', manifest.model, manifest.legacyHistory === true);
    failure = 'sdk_setup_failed';
    const { session } = await createAgentSession({
      cwd, agentDir, settings, authStorage: auth, modelRegistry: registry, model,
      sessionManager: manager, systemPrompt: manifest.systemInstructions, disableModelFallback: true,
      skills: [], rules: [], contextFiles: [], noContextFiles: true, promptTemplates: [], slashCommands: [],
      preloadedCustomToolPaths: [], disableExtensionDiscovery: true, enableMCP: false, enableLsp: false,
      restrictToolNames: true, allowRestrictedCustomTools: reports !== undefined,
      // The isolated SDK has no second operator channel. The bridge owns the
      // authorization of the only configured tool at its execution boundary.
      autoApprove: reports !== undefined,
      customTools: reports ? [reports.tool] : [], toolNames: reports ? [reports.tool.name] : [],
    });
    let terminal: { type: 'succeeded'; report: string } | { type: 'cancelled' };
    try {
      failure = 'sdk_tools_present';
      const enabled = session.getEnabledToolNames();
      if (enabled.length !== selected.length || enabled.some(name => !selected.includes(name))) throw new Error('SDK tool set differs from manifest');
      await send({ type: 'ready' });
      const next = await lines.next();
      const input: unknown = next.done ? undefined : JSON.parse(next.value);
      failure = 'model_request_failed';
      if (typeof input !== 'string' || input.length === 0) throw new Error('invalid input frame');
      let currentItem = 0;
      let published = '';
      let nextUpdate = 0;
      let interrupted = false;
      let lastStop: string | undefined;
      let finished = false;
      const unsubscribe = session.agent.subscribe(event => {
        if ((event.type !== 'message_start' && event.type !== 'message_update' && event.type !== 'message_end') ||
            event.message.role !== 'assistant') return;
        if (event.type === 'message_start') {
          currentItem++;
          published = '';
          nextUpdate = 0;
        }
        const now = Date.now();
        if (event.type === 'message_end') lastStop = event.message.stopReason;
        if (event.type !== 'message_end' && now < nextUpdate) return;
        const text = textOf(event.message);
        if (text === published || Buffer.byteLength(text) > maxReportBytes) return;
        published = text;
        nextUpdate = now + 250;
        void send({ type: 'event', event: { type: 'assistant', id: `${manifest.runId}:assistant:${currentItem}`, text } })
          .catch(() => session.agent.abort());
      });
      const controls = async () => {
        while (!finished) {
          const next = await lines.next();
          if (next.done || finished) return;
          const request: unknown = JSON.parse(next.value);
          if (!object(request)) continue;
          if (request.action === 'report_decision' && typeof request.callId === 'string' &&
              typeof request.decision === 'string' && typeof request.reason === 'string') {
            reports?.decide(request.callId, { decision: request.decision, reason: request.reason });
            continue;
          }
          if (typeof request.messageId !== 'string') continue;
          let accepted = false;
          if (!interrupted && session.agent.state.isStreaming) {
            if (request.action === 'steer' && typeof request.input === 'string' && request.input.length > 0) {
              // SDK 19.1.1 joinActiveTurn requires AgentSession.prompt and expands file
              // mentions. Core steering keeps the input literal and does not drain an idle queue.
              session.agent.steer({ role: 'user', content: [{ type: 'text', text: request.input }], timestamp: Date.now() });
              accepted = true;
            } else if (request.action === 'cancel') {
              interrupted = true;
              session.agent.clearAllQueues();
              session.agent.abort();
              accepted = true;
            }
          }
          await send({ type: accepted ? 'control_accepted' : 'control_conflict', messageId: request.messageId });
        }
      };
      try {
        // AgentSession.prompt expands file mentions even with templates disabled.
        const running = session.agent.prompt(input);
        void controls().catch(() => session.agent.abort());
        await running;
        await session.waitForRunEnd();
      } finally {
        finished = true;
        session.agent.clearAllQueues();
        unsubscribe();
      }
      failure = 'history_write_failed';
      await saveHistory(manager, history, manifest.runId, manifest.model);
      failure = 'model_request_failed';
      if (interrupted && lastStop === 'aborted') {
        terminal = { type: 'cancelled' };
      } else {
        const message = session.getLastAssistantMessage();
        if (!message || lastStop !== 'stop' || message.stopReason !== 'stop') throw new Error('model did not finish');
        const report = textOf(message);
        failure = 'empty_report';
        if (!report.trim()) throw new Error('empty report');
        failure = 'report_too_large';
        if (Buffer.byteLength(report) > maxReportBytes) throw new Error('large report');
        terminal = { type: 'succeeded', report };
      }
    } finally {
      await session.dispose();
    }
    await send(terminal);
  } finally {
    auth.close();
  }
} catch {
  await send({ type: 'failed', failure });
} finally {
  frames.close();
}
