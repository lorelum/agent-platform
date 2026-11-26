import { spawn, type ChildProcessWithoutNullStreams } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { once } from 'node:events';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import type { PluginServerContext } from '@getpaseo/plugin/server';
import { negotiateProviderCapabilities, type ProviderEvent, type ProviderInput } from '@getpaseo/plugin/server/provider';
import { z } from 'zod';
import { definitionRef, listDefinitions, providerId } from './shared/definitions.ts';
import type { RunnerInput, RunnerOutput } from './server/runner.ts';
import { list, loadDefinition } from './server/definitions.ts';

const persistenceData = definitionRef.extend({ key: z.uuid(), fingerprint: z.string().length(64) });
interface Runner {
  child: ChildProcessWithoutNullStreams;
  ready: boolean;
  closing: boolean;
  turnId?: string;
}

async function finish(runner: Runner) {
  runner.closing = true;
  if (runner.child.exitCode !== null || runner.child.signalCode !== null) return;
  const closed = once(runner.child, 'close');
  runner.child.stdin.end();
  const timer = setTimeout(() => runner.child.kill(), 3000);
  try {
    await closed;
  } finally {
    clearTimeout(timer);
  }
}

export default function contribute(server: PluginServerContext) {
  const home = process.env.AP_OMP_HOME;
  const plugin = process.env.AP_OMP_PLUGIN;
  if (!home || !plugin) throw new Error('Start the local OMP daemon with npm start');
  const root = join(home, 'agents');
  const runtime = join(plugin, 'runtime', 'agent.ts');
  const agentDir = join(home, 'omp');
  const dataDir = join(home, 'data');
  server.handle(listDefinitions, () => list(root));
  const allRunners = new Set<Runner>();
  server.registerProvider({
    id: providerId,
    label: 'Custom OMP Agent',
    async connect(request) {
      const capabilities = negotiateProviderCapabilities(request.capabilities, ['prompt.message', 'session.persistence']);
      const runners = new Map<string, Runner>();
      const listeners = new Set<(event: ProviderEvent) => void>();
      function emit(event: ProviderEvent) {
        for (const listener of listeners) listener(event);
      }
      function failed(requestId: string, message: string) {
        emit({ type: 'request.failed', requestId, error: { message } });
      }
      function write(runner: Runner, input: RunnerInput) {
        runner.child.stdin.write(JSON.stringify(input) + '\n');
      }
      async function open(input: Extract<ProviderInput, { type: 'session.open' }>) {
        const { requestId, sessionId, config, persistence, history } = input;
        const ref = definitionRef.parse(config.providerOptions);
        const content = await loadDefinition(root, ref.configId, ref.revision);
        const saved = persistence ? persistenceData.parse(persistence.data) : undefined;
        if (saved && (persistence?.version !== 1 || saved.configId !== ref.configId ||
            saved.revision !== ref.revision || saved.fingerprint !== content.fingerprint)) {
          throw new Error(`Definition ${ref.configId}@${ref.revision} differs from the saved session`);
        }
        if (config.model && config.model !== content.definition.model) throw new Error('The model is fixed by the Agent definition');
        const key = saved?.key ?? randomUUID();
        const child = spawn(process.env.AP_OMP_BUN ?? 'bun', [runtime], {
          cwd: config.cwd, stdio: 'pipe', windowsHide: true,
          env: { ...process.env, PI_CODING_AGENT_DIR: agentDir, XDG_DATA_HOME: dataDir },
        });
        const runner: Runner = { child, ready: false, closing: false };
        runners.set(sessionId, runner);
        allRunners.add(runner);
        child.stderr.pipe(process.stderr, { end: false });
        child.stdin.on('error', () => child.kill());
        const lines = createInterface({ input: child.stdout });
        child.once('close', () => {
          allRunners.delete(runner);
          if (runners.get(sessionId) === runner) runners.delete(sessionId);
          if (runner.closing) return;
          if (runner.ready) emit({ type: 'session.runtime_failed', sessionId, error: { message: 'OMP runtime exited' } });
          else failed(requestId, 'OMP runtime exited before opening the session');
        });
        child.once('error', error => {
          runner.closing = true;
          failed(requestId, error.message);
        });
        lines.on('line', line => {
          let frame: RunnerOutput;
          try {
            frame = JSON.parse(line);
          } catch {
            child.kill();
            return;
          }
          switch (frame.type) {
            case 'ready': {
              runner.ready = true;
              const model = content.definition.model;
              emit({ type: 'session.opened', requestId, sessionId, capabilities, restoration: 'core', cwd: config.cwd,
                persistence: { version: 1, data: { ...ref, key, fingerprint: content.fingerprint } } });
              emit({ type: 'session.config', sessionId, config: { models: [{ id: model, label: model }], modes: [], thinkingOptions: [], model,
                providerOptions: ref } });
              if (history === 'replay') for (const item of frame.history) emit({ type: 'timeline.item', sessionId, item });
              emit({ type: 'session.ready', requestId, sessionId });
              break;
            }
            case 'open-failed':
              runner.closing = true;
              failed(requestId, frame.message);
              child.kill();
              break;
            case 'item':
              emit({ type: 'timeline.item', sessionId, item: frame.item });
              break;
            case 'end':
              runner.turnId = undefined;
              emit({ type: 'session.turn', sessionId, turnId: frame.turnId, state: frame.state,
                ...(frame.message ? { error: { message: frame.message } } : {}) });
              break;
            case 'interrupted':
              if (frame.message) failed(frame.requestId, frame.message);
              else emit({ type: 'request.completed', requestId: frame.requestId });
              break;
          }
        });
        write(runner, { type: 'open', content, cwd: config.cwd, key, resume: Boolean(saved) });
      }
      return {
        version: 1,
        capabilities,
        onEvent(listener) {
          listeners.add(listener);
          return () => { listeners.delete(listener); };
        },
        async close() { await Promise.all([...runners.values()].map(finish)); },
        async send(input) {
          if (input.type === 'catalog') {
            const models = [...new Set((await list(root)).map(definition => definition.model))].map(id => ({ id, label: id }));
            emit({ type: 'catalog', requestId: input.requestId, catalog: { models, modes: [], defaultModel: models[0]?.id } });
            return;
          }
          if (input.type === 'session.open') {
            try { await open(input); }
            catch (error) { failed(input.requestId, error instanceof Error ? error.message : 'Cannot open Agent definition'); }
            return;
          }
          const runner = 'sessionId' in input ? runners.get(input.sessionId) : undefined;
          if (input.type === 'session.prompt') {
            const { sessionId, prompt } = input;
            const parts = prompt.input.type === 'message' ? prompt.input.content : [];
            const text = parts.flatMap(part => part.type === 'text' ? [part.text] : []).join('\n');
            if (!runner?.ready || runner.closing || runner.turnId || !text.trim() || parts.some(part => part.type !== 'text')) {
              emit({ type: 'session.prompt_result', sessionId, clientMessageId: prompt.clientMessageId,
                result: { type: 'failed', error: { message: 'Send a text message when the OMP session is idle' } } });
              return;
            }
            const turnId = randomUUID();
            runner.turnId = turnId;
            emit({ type: 'timeline.item', sessionId, item: { id: `u:${turnId}`, type: 'user_message', text, clientMessageId: prompt.clientMessageId } });
            emit({ type: 'session.prompt_result', sessionId, clientMessageId: prompt.clientMessageId, result: { type: 'turn', turnId } });
            emit({ type: 'session.turn', sessionId, turnId, state: 'started' });
            write(runner, { type: 'prompt', text, turnId });
          } else if (input.type === 'session.interrupt' && runner?.ready) {
            write(runner, { type: 'interrupt', requestId: input.requestId });
          } else if (input.type === 'session.close') {
            if (runner) await finish(runner);
            emit({ type: 'session.closed', sessionId: input.sessionId });
            emit({ type: 'request.completed', requestId: input.requestId });
          } else if ('requestId' in input) {
            failed(input.requestId, `Unsupported OMP provider operation: ${input.type}`);
          }
        },
      };
    },
  });
  return async () => { await Promise.all([...allRunners].map(finish)); };
}
