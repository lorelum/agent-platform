import { execFile, spawn, type ChildProcessWithoutNullStreams } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { homedir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { promisify } from 'node:util';
import { terminateProcess } from '@getpaseo/plugin/server';
import type { PluginServerContext } from '@getpaseo/plugin/server';
import { negotiateProviderCapabilities, type ProviderEvent, type ProviderInput, type ProviderModel } from '@getpaseo/plugin/server/provider';
import { z } from 'zod';
import { definitionRef } from '../shared/agent-definition.ts';
import { listDefinitions, providerId } from '../shared/definitions.ts';
import type { RunnerInput, RunnerOutput } from './runner.ts';
import { listDefinitionsOnHost, loadDefinition } from './definitions.ts';
import runtime from './build/runtime.json';

const persistenceData = definitionRef.extend({ key: z.uuid(), fingerprint: z.string().length(64) });
interface Runner {
  child: ChildProcessWithoutNullStreams;
  closed: Promise<void>;
  ready: boolean;
  closing: boolean;
  shutdown?: Promise<void>;
  turnId?: string;
  commands?: Set<string>;
}

async function waitForClose(closed: Promise<void>, timeout: number) {
  const deadline = Promise.withResolvers<false>();
  const timer = setTimeout(deadline.resolve, timeout, false);
  try {
    return await Promise.race([closed.then(() => true), deadline.promise]);
  } finally {
    clearTimeout(timer);
  }
}

async function stopRunner({ child, closed }: Runner) {
  child.stdin.end();
  if (await waitForClose(closed, 3000)) return;

  if (process.platform === 'win32' || child.pid === undefined) {
    await terminateProcess(child);
  } else {
    try {
      process.kill(-child.pid, 'SIGKILL');
    } catch (error) {
      if (!(error instanceof Error && 'code' in error && error.code === 'ESRCH')) throw error;
    }
  }
  if (!await waitForClose(closed, 2000)) throw new Error('OMP runtime did not close after termination');
}

function finish(runner: Runner) {
  runner.closing = true;
  return runner.shutdown ??= stopRunner(runner);
}

export default function contribute(server: PluginServerContext) {
  const home = process.env.AP_OMP_HOME ?? join(homedir(), '.ap-omp');
  const nativeDir = process.env.AP_OMP_NATIVE_DIR ?? join(homedir(), '.omp', 'agent');
  const root = join(home, 'agents');
  const agentDir = join(home, 'omp');
  const dataDir = join(home, 'data');
  const bun = process.env.AP_OMP_BUN ?? 'bun';
  const runnerEnv = { ...process.env, PI_CODING_AGENT_DIR: agentDir, XDG_DATA_HOME: dataDir };
  const run = promisify(execFile);
  server.handle(listDefinitions, () => listDefinitionsOnHost(root));
  const allRunners = new Set<Runner>();
  server.registerProvider({
    id: providerId,
    label: 'Custom OMP Agent',
    icon: 'client/agentplatform.svg',
    async connect(request) {
      const capabilities = negotiateProviderCapabilities(request.capabilities, ['prompt.message', 'prompt.command', 'session.persistence', 'session.configure', 'permission']);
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
        const content = await loadDefinition(root, ref.configId, ref.revision, nativeDir);
        const saved = persistence ? persistenceData.parse(persistence.data) : undefined;
        if (saved && (persistence?.version !== 1 || saved.configId !== ref.configId ||
            saved.revision !== ref.revision || saved.fingerprint !== content.fingerprint)) {
          throw new Error(`Definition ${ref.configId}@${ref.revision} differs from the saved session`);
        }
        if (config.model && config.model !== content.definition.model) throw new Error('The model is fixed by the Agent definition');
        const key = saved?.key ?? randomUUID();
        const child = spawn(bun, [runtime.entry], {
          cwd: config.cwd, stdio: 'pipe', windowsHide: true, env: runnerEnv, detached: process.platform !== 'win32',
        });
        const closed = Promise.withResolvers<void>();
        const runner: Runner = { child, closed: closed.promise, ready: false, closing: false };
        runners.set(sessionId, runner);
        allRunners.add(runner);
        child.stderr.pipe(process.stderr, { end: false });
        child.stdin.on('error', () => child.kill());
        const lines = createInterface({ input: child.stdout });
        child.once('close', () => {
          closed.resolve();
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
              runner.commands = new Set(frame.commands.map(command => command.name));
              emit({ type: 'session.opened', requestId, sessionId, capabilities, restoration: 'core', cwd: config.cwd,
                persistence: { version: 1, data: { ...ref, key, fingerprint: content.fingerprint } } });
              emit({ type: 'session.config', sessionId, config: { ...frame.config, providerOptions: ref } });
              if (capabilities.includes('prompt.command')) {
                emit({ type: 'session.commands', sessionId, commands: frame.commands });
              }
              if (history === 'replay') for (const item of frame.history) emit({ type: 'timeline.item', sessionId, item });
              emit({ type: 'session.ready', requestId, sessionId });
              break;
            }
            case 'configured':
              if (frame.config) {
                emit({ type: 'session.config', sessionId, config: { ...frame.config, providerOptions: ref } });
                emit({ type: 'request.completed', requestId: frame.requestId });
              } else failed(frame.requestId, frame.message ?? 'OMP configuration failed');
              break;
            case 'usage':
              emit({ type: 'session.usage', sessionId, turnId: frame.turnId, usage: frame.usage });
              break;
            case 'permission':
              if (capabilities.includes('permission')) {
                emit({ type: 'session.permission', sessionId, request: {
                  id: frame.id, name: 'OMP', kind: 'tool', title: '确认执行 OMP 工具',
                  detail: { type: 'plain_text', text: frame.detail },
                  actions: [
                    { id: 'once', label: '允许一次', behavior: 'allow', variant: 'primary' },
                    { id: 'deny', label: '拒绝', behavior: 'deny' },
                  ],
                } });
              } else write(runner, { type: 'permission', id: frame.id, allow: false });
              break;
            case 'permission-resolved':
              if (capabilities.includes('permission')) emit({ type: 'session.permission_resolved', sessionId, permissionId: frame.id });
              break;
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
        write(runner, { type: 'open', content, cwd: config.cwd, key, resume: Boolean(saved), mode: config.mode, thinking: config.thinkingOption });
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
            try {
              const { definitions } = await listDefinitionsOnHost(root);
              const ids = [...new Set(definitions.map(definition => definition.model))];
              const models: ProviderModel[] = ids.length ? JSON.parse((await run(bun, [runtime.entry, '--catalog', ...ids], {
                env: runnerEnv, windowsHide: true, timeout: 8000,
              })).stdout) : [];
              emit({ type: 'catalog', requestId: input.requestId, catalog: { models, modes: [], defaultModel: models[0]?.id } });
            } catch {
              failed(input.requestId, 'Could not read the OMP model catalog');
            }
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
            const request = prompt.input;
            const parts = request.type === 'message' ? request.content : [];
            const text = parts.flatMap(part => part.type === 'text' ? [part.text] : []).join('\n');
            const isCommand = request.type === 'command';
            if (!runner?.ready || runner.closing || runner.turnId ||
                (isCommand ? !runner.commands?.has(request.name) : !text.trim() || parts.some(part => part.type !== 'text'))) {
              emit({ type: 'session.prompt_result', sessionId, clientMessageId: prompt.clientMessageId,
                result: { type: 'failed', error: { message: isCommand && !runner?.commands?.has(request.name)
                  ? '该命令未装配到当前会话' : '请在 OMP 会话空闲时发送文字或命令' } } });
              return;
            }
            const turnId = randomUUID();
            runner.turnId = turnId;
            const display = request.type === 'command' ? `/${request.name}${request.arguments ? ` ${request.arguments}` : ''}` : text;
            emit({ type: 'timeline.item', sessionId, item: { id: `u:${turnId}`, type: 'user_message', text: display, clientMessageId: prompt.clientMessageId } });
            emit({ type: 'session.prompt_result', sessionId, clientMessageId: prompt.clientMessageId, result: { type: 'turn', turnId } });
            emit({ type: 'session.turn', sessionId, turnId, state: 'started' });
            if (isCommand) write(runner, { type: 'command', name: request.name, args: request.arguments, turnId });
            else write(runner, { type: 'prompt', text, turnId });
          } else if (input.type === 'session.configure') {
            if (!runner?.ready || runner.closing || runner.turnId) failed(input.requestId, 'Change OMP settings when the session is idle');
            else write(runner, { type: 'configure', requestId: input.requestId, changes: input.changes });
          } else if (input.type === 'session.permission' && runner?.ready && !runner.closing) {
            write(runner, { type: 'permission', id: input.permissionId, allow: input.response.behavior === 'allow' });
            if (input.response.behavior === 'deny' && input.response.interrupt) {
              write(runner, { type: 'interrupt', requestId: input.permissionId });
            }
          } else if (input.type === 'session.interrupt' && runner?.ready) {
            write(runner, { type: 'interrupt', requestId: input.requestId });
          } else if (input.type === 'session.close') {
            try {
              if (runner) await finish(runner);
            } catch (error) {
              failed(input.requestId, error instanceof Error ? error.message : 'Could not close OMP runtime');
              return;
            }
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
