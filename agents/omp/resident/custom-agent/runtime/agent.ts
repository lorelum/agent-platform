import { homedir } from 'node:os';
import { mkdir, readdir } from 'node:fs/promises';
import { basename, dirname, join } from 'node:path';
import { createInterface } from 'node:readline';
import { createAgentSession, discoverAuthStorage, ModelRegistry, SessionManager, Settings, type AgentSession } from '@oh-my-pi/pi-coding-agent';
import { initializeExtensions } from '@oh-my-pi/pi-coding-agent/modes/runtime-init';
import { cfgToolsApprovalMode } from '@oh-my-pi/pi-coding-agent/tools/settings';
import { randomUUID } from 'node:crypto';
import { parseConfiguredThinkingLevel, parseThinkingLevel, resolveThinkingLevelForModel } from '@oh-my-pi/pi-tui/thinking';
import type { ProviderConfigState, ProviderModel, ProviderTimelineItem } from '@getpaseo/plugin/server/provider';
import { permissionMode, thinkingLevel } from '../shared/agent-definition.ts';
import type { RunnerInput, RunnerOutput } from '../server/runner.ts';
import { assembleTools } from './assembly.ts';

const home = process.env.AP_OMP_HOME ?? join(homedir(), '.ap-omp');
const nativeDir = process.env.AP_OMP_NATIVE_DIR ?? join(homedir(), '.omp', 'agent');
const agentDir = join(home, 'omp');

async function loadRegistry() {
  await mkdir(agentDir, { recursive: true });
  const settings = await Settings.loadReadOnly({ cwd: agentDir, agentDir: nativeDir });
  const auth = await discoverAuthStorage(agentDir, { settings, cwd: agentDir });
  const registry = new ModelRegistry(auth, join(nativeDir, 'models.yml'), { settings, cacheDbPath: join(agentDir, 'models.db') });
  await registry.refresh();
  return { settings, auth, registry };
}

function findModel(registry: ModelRegistry, id: string) {
  const separator = id.indexOf('/');
  return registry.find(id.slice(0, separator), id.slice(separator + 1));
}

function describeModel(id: string, model: NonNullable<ReturnType<typeof findModel>>): ProviderModel {
  const options = thinkingLevel.options.filter(level => level === 'off' || (model.reasoning &&
    (level === 'auto' || resolveThinkingLevelForModel(model, parseThinkingLevel(level)) === level)));
  return { id, label: id, contextWindowMaxTokens: model.contextWindow ?? undefined,
    thinkingOptions: options.map(level => ({ id: level, label: level })) };
}

if (process.argv[2] === '--catalog') {
  const { registry } = await loadRegistry();
  const models = process.argv.slice(3).flatMap(id => {
    const model = findModel(registry, id);
    return model ? [describeModel(id, model)] : [];
  });
  console.log(JSON.stringify(models));
  process.exit(0);
}

// Trusted tools may log to the console. Stdout is reserved for runner frames.
console.log = console.info = console.debug = console.error.bind(console);

const lines = createInterface({ input: process.stdin });
let session: AgentSession | undefined;
let manager: SessionManager | undefined;
let mcp: Awaited<ReturnType<typeof assembleTools>>['mcp'];
let active: { turnId: string; text: string; message: number; canceled: boolean } | undefined;
let configure: ((input: Extract<RunnerInput, { type: 'configure' }>) => void) | undefined;
let describeAssembly: (() => string) | undefined;
const approvals = new Map<string, (allow: boolean) => void>();

function reportUsage() {
  const usage = session?.getContextUsage();
  if (usage) send({ type: 'usage', turnId: active?.turnId,
    usage: { contextWindowMaxTokens: usage.contextWindow, contextWindowUsedTokens: usage.tokens } });
}

function send(frame: RunnerOutput) {
  process.stdout.write(JSON.stringify(frame) + '\n');
}

async function open(input: Extract<RunnerInput, { type: 'open' }>) {
  const { content, cwd, key, resume } = input;
  const { definition, instructions, skills, assembly } = content;
  const dir = join(home, 'sessions', key);
  if (resume) {
    const files = (await readdir(dir)).filter(name => name.endsWith('.jsonl'));
    if (files.length > 1) throw new Error('Ambiguous OMP session history');
    manager = files.length
      ? await SessionManager.open(join(dir, files[0]), dir, undefined, { throwIfMissing: true })
      : SessionManager.create(cwd, dir);
  } else {
    await mkdir(dir, { recursive: true });
    manager = SessionManager.create(cwd, dir);
  }
  const { settings, auth, registry } = await loadRegistry();
  const defaultMode = definition.permissionMode ?? 'always-ask';
  cfgToolsApprovalMode.override(settings, permissionMode.parse(input.mode ?? defaultMode));
  const nativeModel = findModel(registry, definition.model);
  if (!nativeModel) throw new Error(`Model ${definition.model} is unavailable in the native OMP catalog`);
  if (definition.contextWindow !== undefined && nativeModel.contextWindow !== null && definition.contextWindow > nativeModel.contextWindow) {
    throw new Error(`contextWindow exceeds the model limit (${nativeModel.contextWindow} tokens)`);
  }
  const model = definition.contextWindow === undefined ? nativeModel
    : { ...nativeModel, contextWindow: definition.contextWindow, contextWindowAuthoritative: true };
  const systemPrompt = [instructions, ...skills.map(skill => `Local Skill (${skill.path})\n${skill.text}`)].join('\n\n');
  const assembled = await assembleTools(assembly, cwd);
  mcp = assembled.mcp;
  const result = await createAgentSession({
    cwd, agentDir, settings, authStorage: auth, modelRegistry: registry, model,
    thinkingLevel: parseConfiguredThinkingLevel(definition.thinkingLevel),
    sessionManager: manager, systemPrompt, disableModelFallback: true,
    skills: [], rules: [], contextFiles: [], noContextFiles: true, promptTemplates: [],
    slashCommands: [], preloadedCustomToolPaths: [], disableExtensionDiscovery: true,
    enableMCP: false, enableLsp: false, restrictToolNames: true,
    allowRestrictedCustomTools: true, customTools: assembled.tools,
    toolNames: [...definition.tools, ...assembled.tools.map(tool => tool.name)],
  });
  session = result.session;
  const current = result.session;
  describeAssembly = () => {
    const enabled = new Set(current.getEnabledToolNames());
    const tools = assembled.customTools.filter(tool => enabled.has(tool.name)).map(tool => tool.name);
    const servers = new Set(mcp?.getConnectedServers());
    const mcpTools = assembled.mcpTools
      .filter(tool => tool.mcpServerName && servers.has(tool.mcpServerName) && enabled.has(tool.name))
      .map(tool => `${tool.mcpServerName}/${tool.mcpToolName}`);
    const skillNames = skills.map(skill => basename(dirname(skill.path)));
    return [
      `Skill：${skillNames.join('、') || '无'}`,
      `自定义工具：${tools.join('、') || '无'}`,
      `MCP：${mcpTools.join('、') || '无'}`,
    ].join('\n');
  };
  const defaultThinking = current.configuredThinkingLevel();
  const modelDescription = describeModel(definition.model, model);
  const choices = modelDescription.thinkingOptions ?? [];
  if (input.thinking !== undefined && input.thinking !== defaultThinking) {
    if (!choices.some(choice => choice.id === input.thinking)) throw new Error(`Unsupported thinking level: ${input.thinking}`);
    current.setThinkingLevel(parseConfiguredThinkingLevel(input.thinking));
  }
  const modes = [
    { id: 'always-ask', label: '总是提醒', description: '写入和执行工具需要确认' },
    { id: 'write', label: '允许写入', description: '执行工具需要确认' },
    { id: 'yolo', label: '完全访问', description: '遵循本机 OMP 工具规则', isUnattended: true },
  ];
  function config(): ProviderConfigState {
    return { model: definition.model, models: [modelDescription], modes, mode: cfgToolsApprovalMode.get(settings),
      thinkingOption: current.configuredThinkingLevel() ?? current.thinkingLevel ?? 'off', thinkingOptions: choices };
  }
  configure = ({ requestId, changes }) => {
    try {
      if (changes.model != null && changes.model !== definition.model) throw new Error('The model is fixed by the Agent definition');
      if (Object.keys(changes.providerOptions ?? changes.settings ?? {}).length) throw new Error('The Agent definition is fixed for this session');
      const mode = changes.mode === undefined ? undefined : permissionMode.parse(changes.mode ?? defaultMode);
      const level = changes.thinkingOption === null ? defaultThinking : parseConfiguredThinkingLevel(changes.thinkingOption);
      if (changes.thinkingOption != null && !choices.some(choice => choice.id === changes.thinkingOption)) {
        throw new Error(`Unsupported thinking level: ${changes.thinkingOption}`);
      }
      if (mode !== undefined) cfgToolsApprovalMode.override(settings, mode);
      if (changes.thinkingOption !== undefined) current.setThinkingLevel(level);
      send({ type: 'configured', requestId, config: config() });
    } catch (error) {
      send({ type: 'configured', requestId, message: error instanceof Error ? error.message : 'Could not apply OMP settings' });
    }
  };
  const runner = current.extensionRunner;
  if (!runner) throw new Error('OMP approval runtime is unavailable');
  const ui = {
    ...runner.getUIContext(),
    async approve({ full }: { full: string }, { signal }: { signal?: AbortSignal } = {}) {
      if (!active || signal?.aborted) return 'deny' as const;
      const { promise, resolve } = Promise.withResolvers<'once' | 'deny'>();
      const id = randomUUID();
      const abort = () => approvals.get(id)?.(false);
      approvals.set(id, allow => {
        approvals.delete(id);
        signal?.removeEventListener('abort', abort);
        send({ type: 'permission-resolved', id });
        resolve(allow ? 'once' : 'deny');
      });
      signal?.addEventListener('abort', abort, { once: true });
      send({ type: 'permission', id, detail: full });
      return promise;
    },
  };
  await initializeExtensions(current, {
    mode: 'rpc', uiContext: ui,
    reportSendError: (_action, error) => console.error(error.message),
    reportRuntimeError: error => console.error(error),
  });
  result.setToolUIContext(ui, true);
  const history: ProviderTimelineItem[] = [];
  for (const [index, message] of manager.buildSessionContext().messages.entries()) {
    if (message.role !== 'user' && message.role !== 'assistant') continue;
    const text = typeof message.content === 'string'
      ? message.content
      : message.content.flatMap(part => part.type === 'text' ? [part.text] : []).join('');
    if (text) history.push({ id: `history:${index}`, type: message.role === 'user' ? 'user_message' : 'assistant_message', text });
  }
  session.subscribe(event => {
    if (event.type === 'auto_compaction_end' && event.result && !event.aborted) {
      send({ type: 'item', item: { id: `compact:${randomUUID()}`, type: 'compaction', status: 'completed',
        trigger: 'auto', preTokens: event.result.tokensBefore } });
      reportUsage();
    }
    if (!active) return;
    if (event.type === 'message_end' && event.message.role === 'assistant') reportUsage();
    if (event.type === 'message_start' && event.message.role === 'assistant') {
      active.text = '';
      active.message++;
    }
    if (event.type === 'message_update' && event.assistantMessageEvent.type === 'text_delta') {
      active.text += event.assistantMessageEvent.delta;
      send({ type: 'item', item: { id: `a:${active.turnId}:${active.message}`, type: 'assistant_message', text: active.text } });
    }
    if (event.type === 'tool_execution_start' || event.type === 'tool_execution_end') {
      const id = `tool:${active.turnId}:${event.toolCallId}`;
      const tool = { id, type: 'tool_call' as const, callId: event.toolCallId, name: event.toolName,
        detail: { type: 'plain_text' as const, text: event.toolName } };
      if (event.type === 'tool_execution_start') {
        send({ type: 'item', item: { ...tool, status: 'running', error: null } });
      } else if (event.isError) {
        send({ type: 'item', item: { ...tool, status: 'failed', error: 'OMP tool failed' } });
      } else {
        send({ type: 'item', item: { ...tool, status: 'completed', error: null } });
      }
    }
  });
  send({ type: 'ready', history, config: config() });
  reportUsage();
}

lines.on('line', async line => {
  const input: RunnerInput = JSON.parse(line);
  if (input.type === 'open') {
    try {
      await open(input);
    } catch (error) {
      try {
        await mcp?.disconnectAll();
      } catch (cleanupError) {
        console.error(cleanupError);
      }
      send({ type: 'open-failed', message: error instanceof Error ? error.message : 'Could not open OMP session' });
    }
  } else if (input.type === 'configure' && configure) {
    configure(input);
  } else if (input.type === 'permission') {
    approvals.get(input.id)?.(input.allow);
  } else if ((input.type === 'prompt' || input.type === 'command') && session) {
    const run = { turnId: input.turnId, text: '', message: 0, canceled: false };
    active = run;
    try {
      if (input.type === 'command') {
        if (input.name === 'compact') {
          const result = await session.compact(input.args.trim() || undefined);
          await manager?.flush();
          send({ type: 'item', item: { id: `compact:${run.turnId}`, type: 'compaction', status: 'completed',
            trigger: 'manual', preTokens: result.tokensBefore } });
        } else if (describeAssembly) {
          send({ type: 'item', item: { id: `assembly:${run.turnId}`, type: 'notification', level: 'info', message: describeAssembly() } });
        }
      } else {
        await session.prompt(input.text, { expandPromptTemplates: false });
        await session.waitForRunEnd();
        await manager?.flush();
      }
      const reason = input.type === 'prompt' ? session.getLastAssistantMessage()?.stopReason : undefined;
      reportUsage();
      if (reason === 'error') throw new Error('OMP model request failed');
      send({ type: 'end', turnId: run.turnId, state: run.canceled || reason === 'aborted' ? 'canceled' : 'completed' });
    } catch (error) {
      send({ type: 'end', turnId: run.turnId, state: run.canceled ? 'canceled' : 'failed',
        message: error instanceof Error ? error.message : 'OMP turn failed' });
    } finally {
      active = undefined;
    }
  } else if (input.type === 'interrupt') {
    if (active) active.canceled = true;
    for (const resolve of approvals.values()) resolve(false);
    session?.abortCompaction();
    try {
      await session?.abort();
      send({ type: 'interrupted', requestId: input.requestId });
    } catch {
      send({ type: 'interrupted', requestId: input.requestId, message: 'OMP interrupt failed' });
    }
  }
});
lines.on('close', async () => {
  try {
    for (const resolve of approvals.values()) resolve(false);
    session?.abortCompaction();
    await session?.abort();
    await manager?.flush();
    await session?.dispose();
    await mcp?.disconnectAll();
    process.exit(0);
  } catch (error) {
    console.error(error instanceof Error ? error.message : 'OMP session cleanup failed');
    process.exit(1);
  }
});
