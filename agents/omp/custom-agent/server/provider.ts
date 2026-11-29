import { execFile, spawn, type ChildProcessWithoutNullStreams } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { stat } from 'node:fs/promises';
import { homedir } from 'node:os';
import { join, resolve } from 'node:path';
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
const savedSession = z.discriminatedUnion('version', [
  z.object({ version: z.literal(1), data: persistenceData }),
  z.object({ version: z.literal(2), data: persistenceData.extend({ assets: z.record(z.string(), z.string().length(64)) }) }),
]);
const openTimeoutMs = 25_000;
// Paseo 0.17.4 waits two seconds for an interrupt acknowledgement.
const interruptTimeoutMs = 1000;
const run = promisify(execFile);

interface Runner {
  child: ChildProcessWithoutNullStreams;
  closed: Promise<void>;
  ready: boolean;
  shutdown?: Promise<void>;
  turnId?: string;
  interrupt?: { resolve(acknowledged: boolean): void; done: Promise<void> };
  commands?: Set<string>;
}

async function waitForResult<T>(result: Promise<T>, timeout: number) {
  const deadline = Promise.withResolvers<undefined>();
  const timer = setTimeout(deadline.resolve, timeout, undefined);
  try {
    return await Promise.race([result, deadline.promise]);
  } finally {
    clearTimeout(timer);
  }
}

async function stopRunner({ child, closed }: Runner, graceMs: number) {
  if (graceMs > 0) child.stdin.end();
  const exited = closed.then(() => true);
  if (graceMs > 0 && await waitForResult(exited, graceMs)) return;

  if (process.platform === 'win32' || child.pid === undefined) {
    await terminateProcess(child);
  } else {
    const groups = new Set([child.pid]);
    try {
      if (process.platform === 'linux') {
        // OMP stdio children have separate groups inside this Bun session.
        const { stdout } = await run('ps', ['-Ao', 'sid=,pgid='], { timeout: 500 });
        for (const line of stdout.trim().split('\n')) {
          const [session, group] = line.trim().split(/\s+/).map(Number);
          if (session === child.pid && group > 1) groups.add(group);
        }
      }
    } finally {
      for (const group of groups) {
        try {
          process.kill(-group, 'SIGKILL');
        } catch (error) {
          if (!(error instanceof Error && 'code' in error && error.code === 'ESRCH')) throw error;
        }
      }
    }
  }
  if (!await waitForResult(exited, 2000)) throw new Error('OMP runtime did not close after termination');
}

function finish(runner: Runner, graceMs = 3000) {
  return runner.shutdown ??= stopRunner(runner, graceMs);
}

export default function contribute(server: PluginServerContext) {
  const home = process.env.AP_OMP_HOME ?? join(homedir(), '.ap-omp');
  const nativeDir = process.env.AP_OMP_NATIVE_DIR ?? join(homedir(), '.omp', 'agent');
  const root = join(home, 'agents');
  const agentDir = process.env.AP_OMP_RUNTIME_DIR ?? join(home, 'omp');
  const dataDir = process.env.AP_OMP_RUNTIME_DIR ? join(agentDir, 'data') : join(home, 'data');
  const bun = process.env.AP_OMP_BUN ?? 'bun';
  const runnerEnv = { ...process.env, PI_CODING_AGENT_DIR: agentDir, XDG_DATA_HOME: dataDir };
  const allRunners = new Set<Runner>();
  let warm: { cwd: string; runner: Runner; expires: ReturnType<typeof setTimeout> } | undefined;
  let disposed = false;
  async function modelIds() {
    const { definitions } = await listDefinitionsOnHost(root);
    return [...new Set(definitions.map(definition => definition.model))];
  }

  async function configIdentity(name: string) {
    try {
      const file = await stat(join(nativeDir, name), { bigint: true });
      return `${file.dev}:${file.ino}:${file.size}:${file.mtimeNs}`;
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code === 'ENOENT') return null;
      throw error;
    }
  }

  function takeWarm() {
    const reserved = warm;
    warm = undefined;
    if (reserved) clearTimeout(reserved.expires);
    return reserved?.runner;
  }
  function startRunner(cwd: string): Runner {
    const child = spawn(bun, [runtime.entry], {
      cwd, stdio: 'pipe', windowsHide: true, env: runnerEnv, detached: process.platform !== 'win32',
    });
    const closed = Promise.withResolvers<void>();
    const runner: Runner = { child, closed: closed.promise, ready: false };
    allRunners.add(runner);
    child.stderr.pipe(process.stderr, { end: false });
    child.stdin.on('error', () => child.kill());
    child.once('error', error => {
      if (warm?.runner === runner) console.error('Could not prepare OMP runtime', error.message);
    });
    child.once('close', () => {
      closed.resolve();
      allRunners.delete(runner);
      if (warm?.runner === runner) takeWarm();
    });
    return runner;
  }
  server.handle(listDefinitions, async ({ workspaceId }, { paseo }) => {
    const [catalog, workspace] = await Promise.all([
      listDefinitionsOnHost(root),
      workspaceId ? paseo.workspaces.ref(workspaceId).refresh().catch(() => null) : null,
    ]);
    if (!disposed && catalog.definitions.length && workspace?.workspaceDirectory && !warm) {
      const cwd = resolve(workspace.workspaceDirectory);
      const runner = startRunner(cwd);
      const expires = setTimeout(() => {
        takeWarm();
        void finish(runner).catch(error => console.error('Could not close prepared OMP runtime', error));
      }, 15_000);
      warm = { cwd, runner, expires };
    }
    return catalog;
  });
  server.registerProvider({
    id: providerId,
    label: 'Custom OMP Agent',
    icon: 'client/agentplatform.svg',
    async getCatalogCacheKey() {
      // OMP model discovery uses the host configuration and definitions, independent of cwd.
      const inputs = await Promise.all([
        modelIds(), configIdentity('models.yml'), configIdentity('config.yml'),
      ]);
      return JSON.stringify(inputs);
    },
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
      function interrupt(runner: Runner, sessionId: string) {
        if (runner.interrupt) return runner.interrupt.done;
        if (runner.shutdown) return runner.shutdown;
        if (!runner.turnId) return Promise.resolve();

        const reply = Promise.withResolvers<boolean>();
        const done = (async () => {
          try {
            write(runner, { type: 'interrupt' });
            const acknowledged = await waitForResult(reply.promise, interruptTimeoutMs);
            if (acknowledged) return;
            if (runner.shutdown) return await runner.shutdown;
            if (runners.get(sessionId) !== runner) throw new Error('OMP runtime exited during interruption');

            const turnId = runner.turnId;
            try {
              await finish(runner, 0);
              if (turnId) emit({ type: 'session.turn', sessionId, turnId, state: 'canceled' });
            } finally {
              emit({ type: 'session.runtime_failed', sessionId, error: { message: 'OMP did not acknowledge interruption. Reopen the session to continue.' } });
            }
          } finally {
            runner.interrupt = undefined;
          }
        })();
        runner.interrupt = { resolve: reply.resolve, done };
        return done;
      }
      async function open(input: Extract<ProviderInput, { type: 'session.open' }>) {
        const { requestId, sessionId, config, persistence, history } = input;
        const ref = definitionRef.parse(config.providerOptions);
        const saved = persistence ? savedSession.parse(persistence).data : undefined;
        if (saved && (saved.configId !== ref.configId || saved.revision !== ref.revision)) {
          throw new Error(`Definition ${ref.configId}@${ref.revision} differs from the saved session`);
        }
        const content = await loadDefinition(root, ref.configId, ref.revision, nativeDir, saved);
        if (config.model && config.model !== content.definition.model) throw new Error('The model is fixed by the Agent definition');
        const key = saved?.key ?? randomUUID();
        const cwd = resolve(config.cwd);
        const prepared = warm?.cwd === cwd ? takeWarm() : undefined;
        const runner = prepared?.child.exitCode === null && prepared.child.signalCode === null ? prepared : startRunner(cwd);
        const { child } = runner;
        const startup = Promise.withResolvers<true>();
        runners.set(sessionId, runner);
        const lines = createInterface({ input: child.stdout });
        child.once('close', () => {
          runner.interrupt?.resolve(false);
          if (runners.get(sessionId) === runner) runners.delete(sessionId);
          if (!runner.ready) startup.reject(new Error('OMP runtime exited before opening the session'));
          else if (!runner.shutdown) emit({ type: 'session.runtime_failed', sessionId, error: { message: 'OMP runtime exited' } });
        });
        child.once('error', error => {
          if (!runner.ready) startup.reject(error);
        });
        lines.on('line', line => {
          if (runner.shutdown) return;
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
                persistence: { version: 2, data: { ...ref, key, fingerprint: content.fingerprint, assets: content.assets } } });
              emit({ type: 'session.config', sessionId, config: { ...frame.config, providerOptions: ref } });
              if (capabilities.includes('prompt.command')) {
                emit({ type: 'session.commands', sessionId, commands: frame.commands });
              }
              for (const item of frame.history) emit({ type: 'timeline.item', sessionId, item });
              emit({ type: 'session.ready', requestId, sessionId });
              startup.resolve(true);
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
              startup.reject(new Error(frame.message));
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
              runner.interrupt?.resolve(frame.ok);
              break;
          }
        });
        try {
          write(runner, { type: 'open', content, cwd: config.cwd, key, resume: Boolean(saved), history,
            mode: config.mode, thinking: config.thinkingOption });
          if (!await waitForResult(startup.promise, openTimeoutMs)) throw new Error('OMP session open timed out');
        } catch (error) {
          await finish(runner).catch(cleanup => console.error('Could not close OMP runtime after open failure', cleanup));
          throw error;
        }
      }
      return {
        version: 1,
        capabilities,
        onEvent(listener) {
          listeners.add(listener);
          return () => { listeners.delete(listener); };
        },
        async close() { await Promise.all([...runners.values()].map(runner => finish(runner))); },
        async send(input) {
          if (input.type === 'catalog') {
            try {
              const ids = await modelIds();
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
            if (!runner?.ready || runner.shutdown || runner.turnId || runner.interrupt ||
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
            if (!runner?.ready || runner.shutdown || runner.turnId) failed(input.requestId, 'Change OMP settings when the session is idle');
            else write(runner, { type: 'configure', requestId: input.requestId, changes: input.changes });
          } else if (input.type === 'session.permission' && runner?.ready && !runner.shutdown) {
            write(runner, { type: 'permission', id: input.permissionId, allow: input.response.behavior === 'allow' });
            if (input.response.behavior === 'deny' && input.response.interrupt) {
              void interrupt(runner, input.sessionId).catch(error => console.error('Could not interrupt OMP after permission denial', error));
            }
          } else if (input.type === 'session.interrupt') {
            try {
              if (runner) await interrupt(runner, input.sessionId);
              emit({ type: 'request.completed', requestId: input.requestId });
            } catch (error) {
              failed(input.requestId, error instanceof Error ? error.message : 'Could not interrupt OMP runtime');
            }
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
  return async () => {
    disposed = true;
    takeWarm();
    await Promise.all([...allRunners].map(runner => finish(runner)));
  };
}
