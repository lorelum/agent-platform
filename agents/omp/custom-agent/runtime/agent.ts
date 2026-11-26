import { homedir } from 'node:os';
import { mkdir, readdir } from 'node:fs/promises';
import { dirname, join } from 'node:path';
import { createInterface } from 'node:readline';
import { validateAgentToolArguments } from '@oh-my-pi/pi-agent-core';
import { createAgentSession, discoverAuthStorage, ModelRegistry, SessionManager, Settings, type AgentSession } from '@oh-my-pi/pi-coding-agent';
import { initializeExtensions } from '@oh-my-pi/pi-coding-agent/modes/runtime-init';
import { cfgToolsApprovalMode } from '@oh-my-pi/pi-coding-agent/tools/settings';
import { randomUUID } from 'node:crypto';
import { parseConfiguredThinkingLevel, parseThinkingLevel, resolveThinkingLevelForModel } from '@oh-my-pi/pi-tui/thinking';
import type { ProviderCommand, ProviderConfigState, ProviderModel, ProviderTimelineItem } from '@getpaseo/plugin/server/provider';
import { permissionMode, thinkingLevel } from '../shared/agent-definition.ts';
import { sessionCommands, type RunnerInput, type RunnerOutput } from '../server/runner.ts';
import { assembleTools } from './assembly.ts';

const home = process.env.AP_OMP_HOME ?? join(homedir(), '.ap-omp');
const nativeDir = process.env.AP_OMP_NATIVE_DIR ?? join(homedir(), '.omp', 'agent');
const agentDir = join(home, 'omp');

async function loadRegistry() {
  await mkdir(agentDir, { recursive: true });
  const settings = await Settings.loadReadOnly({ cwd: agentDir, agentDir: nativeDir });
  const auth = await discoverAuthStorage(nativeDir, { settings, cwd: agentDir });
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
let toolAssembly: Awaited<ReturnType<typeof assembleTools>> | undefined;
let active: { turnId: string; text: string; message: number; canceled: boolean } | undefined;
let configure: ((input: Extract<RunnerInput, { type: 'configure' }>) => void) | undefined;
let describeAssembly: (() => string) | undefined;
let executeManual: ((turnId: string, name: string, args: Record<string, unknown>) => Promise<void>) | undefined;
let manualRun: { abort: AbortController; done: Promise<void> } | undefined;
const manualCommands = new Map<string, { skillId: string } | { tool: string; server?: string }>();
let manualTool: { name: string; attempted: boolean; succeeded: boolean } | undefined;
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
  const { definition, instructions, assembly } = content;
  const { skills } = assembly;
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
  const systemPrompt = [instructions, ...skills.map(skill =>
    `Skill ${skill.id} (resources: ${dirname(skill.path)})\n${skill.text}`)].join('\n\n');
  const assembled = await assembleTools(assembly, cwd);
  toolAssembly = assembled;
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
  const commands: ProviderCommand[] = [...sessionCommands];
  function addCommand(prefix: string, label: string, command: Omit<ProviderCommand, 'name'>, target: NonNullable<ReturnType<typeof manualCommands.get>>) {
    const slug = label.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '');
    const base = slug ? `${prefix}-${slug}` : prefix;
    let name = base;
    for (let suffix = 2; manualCommands.has(name); suffix++) name = `${base}-${suffix}`;
    manualCommands.set(name, target);
    commands.push({ name, ...command });
  }
  for (const { id } of skills) {
    addCommand('skill', id, { kind: 'skill', description: `使用 Skill ${id}`, argumentHint: '[任务]' }, { skillId: id });
  }
  const enabledTools = new Set(current.getEnabledToolNames());
  for (const tool of assembled.customTools) {
    if (enabledTools.has(tool.name)) {
      addCommand('tool', tool.name, { description: tool.description, argumentHint: '[JSON 参数或自然语言]' }, { tool: tool.name });
    }
  }
  for (const tool of assembled.mcpTools) {
    if (tool.mcpServerName && enabledTools.has(tool.name)) {
      const label = `${tool.mcpServerName}/${tool.mcpToolName}`;
      addCommand('mcp', label, { description: `${label} · ${tool.description}`, argumentHint: '[JSON 参数或自然语言]' },
        { tool: tool.name, server: tool.mcpServerName });
    }
  }
  const beforeToolCall = current.agent.beforeToolCall;
  current.agent.beforeToolCall = (context, signal) => {
    if (manualTool) {
      if (context.tool.name !== manualTool.name || manualTool.attempted) {
        return { block: true, reason: '此命令只允许执行所选工具一次' };
      }
      manualTool.attempted = true;
    }
    return beforeToolCall?.(context, signal);
  };
  describeAssembly = () => {
    const enabled = new Set(current.getEnabledToolNames());
    const tools = assembled.customTools.filter(tool => enabled.has(tool.name)).map(tool => tool.name);
    const servers = new Set(assembled.connectedServers());
    const mcpTools = assembled.mcpTools
      .filter(tool => tool.mcpServerName && servers.has(tool.mcpServerName) && enabled.has(tool.name))
      .map(tool => `${tool.mcpServerName}/${tool.mcpToolName}`);
    const skillNames = skills.map(skill => skill.id);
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
  executeManual = async (turnId, name, args) => {
    const tool = current.agent.state.tools.find(candidate => candidate.name === name);
    if (!tool) throw new Error(`工具 ${name} 当前不可用`);
    const callId = randomUUID();
    const validated = validateAgentToolArguments(tool, { type: 'toolCall', id: callId, name, arguments: args }, 'payload');
    const abort = new AbortController();
    const item = { id: `tool:${turnId}:${callId}`, type: 'tool_call' as const, name, callId };
    send({ type: 'item', item: { ...item, status: 'running', error: null, detail: { type: 'plain_text', text: name } } });
    const done = (async () => {
      try {
        const outcome = await tool.execute(callId, validated, abort.signal, undefined, current.buildAskReanswerContext(ui));
        abort.signal.throwIfAborted();
        const text = outcome.content.map(part => part.type === 'text' ? part.text : '[图像]').join('\n');
        if (outcome.isError) throw new Error(text || 'OMP 工具执行失败');
        await manager?.flush();
        send({ type: 'item', item: { ...item, status: 'completed', error: null, detail: { type: 'plain_text', text } } });
      } catch (error) {
        const message = error instanceof Error ? error.message : 'OMP 工具执行失败';
        const detail = { type: 'plain_text' as const, text: message };
        send({ type: 'item', item: abort.signal.aborted
          ? { ...item, status: 'canceled', detail, error: null }
          : { ...item, status: 'failed', detail, error: message } });
        throw error;
      }
    })();
    manualRun = { abort, done };
    try {
      await done;
    } finally {
      manualRun = undefined;
    }
  };
  const history: ProviderTimelineItem[] = [];
  const pendingTools = new Map<string, number>();
  for (const entry of manager.getBranchView()) {
    const id = `history:${entry.id}`;
    if (entry.type === 'compaction') {
      history.push({ id, type: 'compaction', status: 'completed', preTokens: entry.tokensBefore });
      continue;
    }
    if (entry.type !== 'message') continue;
    const { message } = entry;
    if (message.role === 'toolResult') {
      const { toolCallId: callId, toolName: name } = message;
      const index = pendingTools.get(callId);
      const item = { id: index === undefined ? id : history[index].id, type: 'tool_call' as const, callId, name,
        detail: { type: 'plain_text' as const, text: name } };
      const result: ProviderTimelineItem = message.isError
        ? { ...item, status: 'failed', error: 'OMP tool failed' }
        : { ...item, status: 'completed', error: null };
      if (index === undefined) history.push(result);
      else history[index] = result;
      pendingTools.delete(callId);
      continue;
    }
    if (message.role !== 'user' && message.role !== 'assistant') continue;
    const text = typeof message.content === 'string'
      ? message.content
      : message.content.flatMap(part => part.type === 'text' ? [part.text] : []).join('');
    if (text) history.push({ id, type: message.role === 'user' ? 'user_message' : 'assistant_message', text });
    if (message.role === 'assistant') {
      for (const call of message.content) {
        if (call.type !== 'toolCall') continue;
        pendingTools.set(call.id, history.length);
        history.push({ id: `${id}:${call.id}`, type: 'tool_call', callId: call.id, name: call.name,
          status: 'canceled', error: null, detail: { type: 'plain_text', text: call.name } });
      }
    }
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
      if (event.type === 'tool_execution_end' && manualTool?.name === event.toolName && !event.isError) {
        manualTool.succeeded = true;
      }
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
  send({ type: 'ready', history, config: config(), commands });
  reportUsage();
}

lines.on('line', async line => {
  const input: RunnerInput = JSON.parse(line);
  if (input.type === 'open') {
    try {
      await open(input);
    } catch (error) {
      try {
        await toolAssembly?.dispose();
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
    let modelTurn = input.type === 'prompt';
    try {
      if (input.type === 'command') {
        if (input.name === 'compact') {
          const result = await session.compact(input.args.trim() || undefined);
          await manager?.flush();
          send({ type: 'item', item: { id: `compact:${run.turnId}`, type: 'compaction', status: 'completed',
            trigger: 'manual', preTokens: result.tokensBefore } });
        } else if (input.name === 'assembly' && describeAssembly) {
          send({ type: 'item', item: { id: `assembly:${run.turnId}`, type: 'notification', level: 'info', message: describeAssembly() } });
        } else {
          const target = manualCommands.get(input.name);
          if (!target) throw new Error('该命令未装配到当前会话');
          if ('skillId' in target) {
            modelTurn = true;
            await session.prompt(`请使用已装配的 Skill ${target.skillId}。${input.args.trim() || '请说明它的用途。'}`,
              { expandPromptTemplates: false });
          } else {
            if (target.server && !toolAssembly?.connectedServers().includes(target.server)) {
              throw new Error(`MCP ${target.server} 当前未连接`);
            }
            const args = input.args.trim();
            if (!args || args.startsWith('{') || args.startsWith('[')) {
              let parsed: unknown;
              try {
                parsed = args ? JSON.parse(args) : {};
              } catch {
                throw new Error('工具参数必须是有效的 JSON 对象');
              }
              if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
                throw new Error('工具参数必须是 JSON 对象');
              }
              if (!executeManual) throw new Error('OMP 工具执行器不可用');
              await executeManual(run.turnId, target.tool, Object.fromEntries(Object.entries(parsed)));
            } else {
              manualTool = { name: target.tool, attempted: false, succeeded: false };
              session.setForcedToolChoice(target.tool);
              modelTurn = true;
              await session.prompt(`请调用工具 ${target.tool}。\n参数：${args}`, { expandPromptTemplates: false });
            }
          }
        }
      } else {
        await session.prompt(input.text, { expandPromptTemplates: false });
      }
      if (modelTurn) {
        await session.waitForRunEnd();
        await manager?.flush();
      }
      const reason = modelTurn ? session.getLastAssistantMessage()?.stopReason : undefined;
      reportUsage();
      if (reason === 'error') throw new Error('OMP model request failed');
      if (manualTool && !manualTool.succeeded && !run.canceled && reason !== 'aborted') {
        throw new Error(`工具 ${manualTool.name} 未成功执行，请查看时间线中的工具结果`);
      }
      send({ type: 'end', turnId: run.turnId, state: run.canceled || reason === 'aborted' ? 'canceled' : 'completed' });
    } catch (error) {
      send({ type: 'end', turnId: run.turnId, state: run.canceled ? 'canceled' : 'failed',
        message: error instanceof Error ? error.message : 'OMP turn failed' });
    } finally {
      if (manualTool) {
        session.toolChoiceQueue.removeByLabel('user-force');
        manualTool = undefined;
      }
      active = undefined;
    }
  } else if (input.type === 'interrupt') {
    if (active) active.canceled = true;
    manualRun?.abort.abort();
    for (const resolve of approvals.values()) resolve(false);
    session?.abortCompaction();
    try {
      await session?.abort();
      await manualRun?.done.catch(() => {});
      send({ type: 'interrupted', requestId: input.requestId });
    } catch {
      send({ type: 'interrupted', requestId: input.requestId, message: 'OMP interrupt failed' });
    }
  }
});
lines.on('close', async () => {
  try {
    manualRun?.abort.abort();
    for (const resolve of approvals.values()) resolve(false);
    session?.abortCompaction();
    await Promise.all([
      toolAssembly?.dispose(),
      (async () => {
        await session?.abort();
        await manualRun?.done.catch(() => {});
        await manager?.flush();
        await session?.dispose();
      })(),
    ]);
    process.exit(0);
  } catch (error) {
    console.error(error instanceof Error ? error.message : 'OMP session cleanup failed');
    process.exit(1);
  }
});
