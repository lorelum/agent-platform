import { readFile, readdir, realpath, rename, writeFile } from 'node:fs/promises';
import { basename, join } from 'node:path';
import { createInterface } from 'node:readline';
import { shouldCompact } from '@oh-my-pi/pi-agent-core/compaction';
import type { AssistantMessage } from '@oh-my-pi/pi-ai';
import type { CustomTool } from '@oh-my-pi/pi-coding-agent/extensibility/custom-tools/types';
import { classifyDifficulty } from '@oh-my-pi/pi-coding-agent/auto-thinking/classifier';
import { cfgNoJudge } from '@oh-my-pi/pi-coding-agent/config/auxiliary-model-policy';
import { ModelRegistry } from '@oh-my-pi/pi-coding-agent/config/model-registry';
import { Settings } from '@oh-my-pi/pi-coding-agent/config/settings';
import { createAgentSession, discoverAuthStorage } from '@oh-my-pi/pi-coding-agent/sdk';
import { resolveModelCompactionSettings } from '@oh-my-pi/pi-coding-agent/session/model-compaction-threshold';
import { SessionManager } from '@oh-my-pi/pi-coding-agent/session/session-manager';
import { cfgRetryFallbackChains } from '@oh-my-pi/pi-coding-agent/session/settings';
import { parseCliThinkingLevel, resolveConfiguredThinkingLevel } from '@oh-my-pi/pi-coding-agent/thinking/levels';
import { nativeTools as selectedNativeTools, UnsupportedNativeTool } from './native-tools';
import { resultTool, type ResultTool } from './tools/save-result';

// The real bridge owns stdin and the process. Stdout is reserved for frames.
console.log = console.info = console.debug = console.error.bind(console);

const maxResultBytes = 128 * 1024;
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
  // The active context can be entirely summarized; its persisted branch still
  // contains the original entries used for history ownership and legacy checks.
  const branch = manager.getBranchView();
  if (!branch.some(entry => entry.type === 'message' && entry.message.role === 'user')) throw new Error('missing context');
  if (legacy) {
    const last = branch.findLast(entry => entry.type === 'message' && entry.message.role === 'assistant');
    if (last?.type !== 'message' || last.message.role !== 'assistant' ||
        `${last.message.provider}/${last.message.model}` !== model) throw new Error('incompatible history');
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

const skillName = /^[a-z0-9][a-z0-9._-]{0,62}$/;
const maxInlineSkillMDBytes = 32 * 1024;
const maxTotalInlineSkillMDBytes = 64 * 1024;
const reservedCommand = /^(?:\/(?:skill|tool|mcp):|\/compact(?:\s|$))/;
type FactoryContext = { conversationId: string; runId: string; send: typeof send };
type FactoryTool = { tool: CustomTool; decide?: ResultTool['decide'] };
type ToolFactory = (context: FactoryContext) => FactoryTool;
type ToolDecision = { decision: string; reason?: string };
type MCPReply = { result?: string; error?: string };
type LoadedSkillDir = { directory: string; name: string; description: string; content: string };

function truncateUtf8(text: string, maxBytes: number): { text: string; truncated: boolean } {
  if (maxBytes <= 0) return { text: '', truncated: text.length > 0 };
  const buf = Buffer.from(text, 'utf8');
  if (buf.length <= maxBytes) return { text, truncated: false };
  let end = maxBytes;
  while (end > 0 && (buf[end] & 0xc0) === 0x80) end--;
  return { text: buf.subarray(0, end).toString('utf8'), truncated: true };
}

function parseSkillFrontmatter(markdown: string, fallbackName: string): { name: string; description: string } {
  const lines = markdown.replace(/^\ufeff/, '').replace(/\r\n/g, '\n').split('\n');
  if (lines[0] !== '---') return { name: fallbackName, description: '' };
  let closeLine = -1;
  for (let i = 1; i < lines.length; i++) {
    if (lines[i] === '---') {
      closeLine = i;
      break;
    }
  }
  if (closeLine === -1) return { name: fallbackName, description: '' };
  try {
    const parsed: unknown = Bun.YAML.parse(lines.slice(1, closeLine).join('\n'));
    if (!object(parsed)) return { name: fallbackName, description: '' };
    const name = typeof parsed.name === 'string' && parsed.name.trim() ? parsed.name.trim() : fallbackName;
    const description = typeof parsed.description === 'string' ? parsed.description.trim() : '';
    return { name, description };
  } catch {
    return { name: fallbackName, description: '' };
  }
}

export function buildSkillDirPromptSections(skills: readonly LoadedSkillDir[], hasReadTool: boolean): string[] {
  if (skills.length === 0) return [];
  if (hasReadTool) {
    return skills.map(s => {
      const summary = s.description || s.name || s.directory;
      return `Skill ${s.directory} (path: /run/agent/skills/${s.directory}/SKILL.md): ${summary}\nUse the read tool on /run/agent/skills/${s.directory}/SKILL.md and any referenced files under /run/agent/skills/${s.directory}/ when this skill applies.`;
    });
  }
  const sections: string[] = [];
  let remaining = maxTotalInlineSkillMDBytes;
  for (const s of skills) {
    const limit = Math.min(maxInlineSkillMDBytes, remaining);
    const { text, truncated } = truncateUtf8(s.content, limit);
    remaining -= Buffer.byteLength(text, 'utf8');
    const suffix = truncated ? '\n\n[SKILL.md truncated due to inline prompt budget]' : '';
    sections.push(`Skill ${s.directory}:\n${text}${suffix}`);
    if (remaining <= 0) break;
  }
  return sections;
}

export function formatExplicitSkillDirPrompt(skill: LoadedSkillDir, hasReadTool: boolean, userInput?: string): string {
  const { text, truncated } = truncateUtf8(skill.content, maxInlineSkillMDBytes);
  const parts = [`Apply the approved skill ${skill.directory}:\n\n${text}`];
  if (truncated) {
    parts.push(hasReadTool
      ? `[SKILL.md truncated at 32 KiB; use the read tool on /run/agent/skills/${skill.directory}/SKILL.md for the full content.]`
      : '[SKILL.md truncated at 32 KiB.]');
  }
  if (hasReadTool) {
    parts.push(`Additional files for this skill (references, scripts, assets) are mounted read-only under /run/agent/skills/${skill.directory}/.`);
  }
  if (userInput) {
    parts.push(`User input:\n${userInput}`);
  }
  return parts.join('\n\n');
}

export const registeredTools: Readonly<Record<string, ToolFactory>> = {
  save_result: ({ conversationId, runId, send }) => resultTool(conversationId, runId, send),
};

class BridgeRequests<Reply> {
  #pending = new Map<string, (reply: Reply | undefined) => void>();

  async request(callId: string, frame: object, signal?: AbortSignal): Promise<Reply> {
    if (!/^[!-~]{1,128}$/.test(callId) || this.#pending.has(callId)) throw new Error('invalid tool call identity');
    signal?.throwIfAborted();
    const waiting = Promise.withResolvers<Reply | undefined>();
    const abort = () => waiting.resolve(undefined);
    this.#pending.set(callId, waiting.resolve);
    signal?.addEventListener('abort', abort, { once: true });
    try {
      await send(frame);
      const reply = await waiting.promise;
      signal?.throwIfAborted();
      if (reply === undefined) throw new Error('missing bridge reply');
      return reply;
    } finally {
      this.#pending.delete(callId);
      signal?.removeEventListener('abort', abort);
    }
  }

  receive(callId: string, reply: Reply) {
    this.#pending.get(callId)?.(reply);
  }
}

function customTool(factory: ToolFactory, context: FactoryContext, name: string, decisions: BridgeRequests<ToolDecision>): FactoryTool {
  const registration = factory(context);
  if (registration.tool.name !== name || Boolean(registration.decide) !== (name === 'save_result')) {
    throw new Error('invalid custom tool registration');
  }
  if (registration.decide) return registration;
  const { tool } = registration;
  return { tool: {
    ...tool,
    async execute(...args) {
      const [callId, , , , signal] = args;
      const reply = await decisions.request(callId, { type: 'tool_request', callId, toolName: name }, signal);
      if (reply.decision !== 'allow') throw new Error(reply.reason || 'tool_policy_denied');
      return tool.execute(...args);
    },
  } };
}

function managedMCP(selection: unknown) {
  if (!Array.isArray(selection)) throw new Error('invalid managed MCP selection');
  const calls = new BridgeRequests<MCPReply>();
  const tools: CustomTool<Record<string, unknown>>[] = [];
  for (const binding of selection) {
    if (!object(binding) || typeof binding.sourceId !== 'string' || !binding.sourceId ||
        typeof binding.toolName !== 'string' || !binding.toolName ||
        typeof binding.name !== 'string' || !/^[a-zA-Z0-9_-]{1,64}$/.test(binding.name) ||
        typeof binding.description !== 'string' || !object(binding.inputSchema) ||
        binding.inputSchema.type !== 'object') throw new Error('invalid managed MCP tool');
    const { sourceId, toolName, name, description, inputSchema } = binding;
    tools.push({
      name, label: `${sourceId}/${toolName}`, description, parameters: inputSchema, loadMode: 'essential',
      async execute(callId, args, _update, _context, signal) {
        if (!object(args)) throw new Error('invalid managed MCP arguments');
        const reply = await calls.request(callId, { type: 'mcp_call', callId, sourceId, toolName, arguments: args }, signal);
        if (reply.error !== undefined) throw new Error(reply.error);
        if (reply.result === undefined) throw new Error('invalid managed MCP reply');
        return { content: [{ type: 'text', text: reply.result }], details: {} };
      },
    });
  }
  return { tools, calls };
}

export async function run(factories = registeredTools, skillDirsRoot = '/run/agent/skills') {
  const frames = createInterface({ input: process.stdin, crlfDelay: Infinity });
  const lines = frames[Symbol.asyncIterator]();
  let failure = 'sdk_setup_failed';
  try {
    const first = await lines.next();
    const manifest: unknown = first.done ? undefined : JSON.parse(first.value);
    if (!object(manifest) || typeof manifest.model !== 'string' || typeof manifest.systemInstructions !== 'string' ||
        typeof manifest.runId !== 'string' || !Array.isArray(manifest.tools) ||
        !process.env.HOME || !process.argv[2]) {
      throw new Error('invalid runner bootstrap');
    }
    const eventDelta = manifest.eventDelta === true;
    const thinking = typeof manifest.thinkingLevel === 'string' ? parseCliThinkingLevel(manifest.thinkingLevel) : undefined;
    if (manifest.thinkingLevel !== undefined && (!thinking || thinking !== manifest.thinkingLevel)) {
      failure = 'thinking_level_unsupported';
      throw new Error('invalid thinking level');
    }
    const selected = manifest.tools;
    const capabilitySelection = manifest.nativeTools !== undefined;
    const skills = manifest.skills;
    if (skills !== undefined &&
        (!object(skills) || Object.entries(skills).some(([name, body]) =>
          !skillName.test(name) || typeof body !== 'string' || !body.trim()))) {
      throw new Error('invalid inline skills');
    }
    const rawSkillDirs = manifest.skillDirs;
    const loadedSkillDirs: LoadedSkillDir[] = [];
    const skillDirByName = new Map<string, LoadedSkillDir>();
    if (rawSkillDirs !== undefined) {
      if (!capabilitySelection || !Array.isArray(rawSkillDirs)) {
        throw new Error('invalid skill directories');
      }
      for (const dir of rawSkillDirs) {
        if (typeof dir !== 'string' || !skillName.test(dir) ||
            skillDirByName.has(dir) || (object(skills) && Object.hasOwn(skills, dir))) {
          throw new Error('invalid skill directory entry');
        }
        let content: string;
        try {
          content = await readFile(join(skillDirsRoot, dir, 'SKILL.md'), 'utf8');
        } catch {
          failure = 'skill_directory_unavailable';
          throw new Error(`missing mounted SKILL.md for ${dir}`);
        }
        const meta = parseSkillFrontmatter(content, dir);
        const loaded: LoadedSkillDir = { directory: dir, name: meta.name, description: meta.description, content };
        loadedSkillDirs.push(loaded);
        skillDirByName.set(dir, loaded);
      }
    }
    let resultDecision: ResultTool['decide'] | undefined;
    const selectedCustomTools: CustomTool[] = [];
    const toolDecisions = new BridgeRequests<ToolDecision>();
    if (selected.length !== 0) {
      const { conversationId, runId, toolPolicies, mode } = manifest;
      if (typeof conversationId !== 'string' || !object(toolPolicies) || Object.keys(toolPolicies).length !== selected.length ||
          (mode !== 'interactive' && mode !== 'unattended')) throw new Error('invalid custom tool policies');
      for (const name of selected) {
        if (typeof name !== 'string' || (!capabilitySelection && name !== 'save_result') || !Object.hasOwn(factories, name)) {
          failure = 'custom_tool_unsupported';
          throw new Error('unknown runner custom tool');
        }
        const policy = Object.hasOwn(toolPolicies, name) ? toolPolicies[name] : undefined;
        if (policy !== 'allow' && policy !== 'deny' && policy !== 'ask') throw new Error('invalid custom tool policy');
        const { tool, decide } = customTool(factories[name], { conversationId, runId, send }, name, toolDecisions);
        selectedCustomTools.push(tool);
        if (name === 'save_result') resultDecision = decide;
      }
    } else if (manifest.toolPolicies !== undefined) {
      throw new Error('unexpected zero-tool policy');
    }
    const nativeTools = capabilitySelection ? manifest.nativeTools : [];
    if (!Array.isArray(nativeTools)) {
      failure = 'native_tool_unsupported';
      throw new Error('unknown native tool selection');
    }
    if (!capabilitySelection && manifest.managedMCPTools !== undefined) throw new Error('managed MCP requires capability selection');
    const mcp = managedMCP(manifest.managedMCPTools ?? []);
    const mcpNames = new Set(mcp.tools.map(tool => tool.name));
    const nativeCalls = new BridgeRequests<{ result?: string; error?: string }>();
    const native = selectedNativeTools(nativeTools, async (toolName, callId, args, signal) => {
      const reply = await nativeCalls.request(callId, { type: 'native_call', callId, toolName, arguments: args }, signal);
      if (reply.error || !reply.result) throw new Error(reply.error || 'Invalid native tool executor response');
      const body: unknown = JSON.parse(reply.result);
      if (object(body) && typeof body.error === 'string') throw new Error(body.error);
      if (object(body) && object(body.result) && Array.isArray(body.result.content)) {
        return { content: body.result.content, details: body.result.details };
      }
      throw new Error('Invalid native tool executor response');
    });
    const customTools = [...native, ...selectedCustomTools, ...mcp.tools];
    const toolNames = customTools.map(tool => tool.name);
    const selectedNames = new Set(toolNames);
    if (selectedNames.size !== toolNames.length) throw new Error('duplicate runner tool selection');
    const hasReadTool = nativeTools.includes('read');
    const inlineSkillSections = capabilitySelection && object(skills)
      ? Object.entries(skills).map(([id, text]) => `Skill ${id}:\n${text}`)
      : [];
    const dirSkillSections = capabilitySelection
      ? buildSkillDirPromptSections(loadedSkillDirs, hasReadTool)
      : [];
    const systemPrompt = [manifest.systemInstructions, ...inlineSkillSections, ...dirSkillSections].join('\n\n');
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
      if (thinking !== undefined) {
        failure = 'thinking_level_unsupported';
        const effective = resolveConfiguredThinkingLevel(model, thinking);
        // On some OpenAI-compatible models the SDK implements "off" by sending
        // the lowest non-zero effort. That is not the bound profile's choice.
        const cannotDisable = model.reasoning && (model.thinking?.requiresEffort ||
          (model.compat && 'reasoningDisableMode' in model.compat && model.compat.reasoningDisableMode === 'lowest-effort'));
        if (thinking === 'auto' ? !effective : effective !== thinking || (thinking === 'off' && cannotDisable)) {
          throw new Error('model cannot apply requested thinking level');
        }
        if (thinking === 'auto') {
          settings.overrideModelRoles({ judge: manifest.model });
          cfgRetryFallbackChains.override(settings, { judge: [] });
          cfgNoJudge.override(settings, true);
        }
      }
      failure = 'history_incompatible';
      const manager = await openHistory(cwd, history, typeof manifest.previousRunId === 'string' ? manifest.previousRunId : '', manifest.model, manifest.legacyHistory === true);
      failure = 'sdk_setup_failed';
      const { session } = await createAgentSession({
        cwd, agentDir, settings, authStorage: auth, modelRegistry: registry, model,
        thinkingLevel: thinking,
        sessionManager: manager, systemPrompt, disableModelFallback: true,
        skills: [], rules: [], contextFiles: [], noContextFiles: true, promptTemplates: [], slashCommands: [],
        preloadedCustomToolPaths: [], disableExtensionDiscovery: true, enableMCP: false, enableLsp: false,
        restrictToolNames: true, allowRestrictedCustomTools: customTools.length !== 0,
        // Capability selection grants native tools inside the run sandbox.
        // Result file and managed MCP authorizations still belong to the bridge.
        autoApprove: toolNames.length !== 0,
        customTools, toolNames,
      });
      let terminal: { type: 'succeeded'; result: string } | { type: 'cancelled' };
      try {
        if (thinking !== undefined && session.configuredThinkingLevel() !== thinking) {
          failure = 'thinking_level_unsupported';
          throw new Error('SDK did not apply the bound thinking level');
        }
        failure = 'sdk_tools_present';
        const enabled = session.getEnabledToolNames();
        if (enabled.length !== selectedNames.size || enabled.some(name => !selectedNames.has(name))) {
          throw new Error('SDK tool set differs from manifest');
        }
        await send({ type: 'ready' });
        const next = await lines.next();
        const input: unknown = next.done ? undefined : JSON.parse(next.value);
        failure = 'model_request_failed';
        if (typeof input !== 'string' || input.length === 0) throw new Error('invalid input frame');
        // Only interpret the small set of AP-approved commands. In particular,
        // no SDK command, skill, model mention or @file discovery sees user text.
        const manualCompact = input === '/compact';
        const toolCommand = /^\/tool:([a-z0-9][a-z0-9_-]*)\s+(\S[\s\S]*)$/.exec(input);
        const forced = toolCommand && selectedNames.has(toolCommand[1]) && !mcpNames.has(toolCommand[1]) ? toolCommand : undefined;
        const skill = /^\/skill:([a-z0-9][a-z0-9._-]{0,62})(?:\s+([\s\S]*))?$/.exec(input);
        const body = skill && object(skills) && Object.hasOwn(skills, skill[1]) ? skills[skill[1]] : undefined;
        const dirSkill = skill ? skillDirByName.get(skill[1]) : undefined;
        if (reservedCommand.test(input) && !manualCompact && !forced && typeof body !== 'string' && !dirSkill) {
          failure = 'run_command_not_selected';
          throw new Error('reserved command was not authorized by the bridge');
        }
        const prompt = {
          role: 'user' as const,
          content: [{
            type: 'text' as const,
            text: forced ? forced[2] : skill && typeof body === 'string'
              ? `Apply the approved skill ${skill[1]}:\n\n${body}${skill[2] ? `\n\nUser input:\n${skill[2]}` : ''}`
              : skill && dirSkill
                ? formatExplicitSkillDirPrompt(dirSkill, hasReadTool, skill[2])
                : input,
          }],
          timestamp: Date.now(),
        };
        let currentItem = 0;
        let published = '';
        let publishedForItem = false;
        let nextUpdate = 0;
        let interrupted = false;
        let compaction: AbortController | undefined;
        let lastAssistant: AssistantMessage | undefined;
        let forcedInvoked = false;
        let finished = false;
        let inputTokens = 0, outputTokens = 0, cacheReadTokens = 0, cacheWriteTokens = 0;
        const publish = (text: string, withUsage = false) => {
          const context = withUsage ? session.getContextUsage() : undefined;
          const useDelta = eventDelta && publishedForItem && text.startsWith(published);
          const payload = useDelta ? { textDelta: text.slice(published.length) } : { text };
          published = text;
          publishedForItem = true;
          const event = {
            type: 'assistant', id: `${manifest.runId}:assistant:${currentItem || 1}`, ...payload,
            ...(withUsage ? { usage: {
              ...(lastAssistant ? { inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens } : {}),
              contextWindowUsedTokens: context?.tokens,
              contextWindowMaxTokens: context?.contextWindow,
              thinkingLevel: session.thinkingLevel,
            } } : {}),
          };
          void send({ type: 'event', event }).catch(() => session.agent.abort());
        };
        const unsubscribe = session.agent.subscribe(event => {
          if (event.type === 'tool_execution_start' || event.type === 'tool_execution_end') {
            // Unknown calls still get SDK tool-error results, but are not local executions.
            if (!selectedNames.has(event.toolName) || mcpNames.has(event.toolName)) return;
            if (event.type === 'tool_execution_start' && event.toolName === forced?.[1]) forcedInvoked = true;
            // Tool arguments can contain the entire result file. Only publish lifecycle metadata.
            void send({ type: 'event', event: {
              type: 'tool', id: event.toolCallId, toolName: event.toolName,
              status: event.type === 'tool_execution_start' ? 'running' : event.isError ? 'failed' : 'completed',
            } }).catch(() => session.agent.abort());
            return;
          }
          if ((event.type !== 'message_start' && event.type !== 'message_update' && event.type !== 'message_end') ||
              event.message.role !== 'assistant') return;
          if (event.type === 'message_update' && event.assistantMessageEvent.type !== 'text_delta' &&
              event.assistantMessageEvent.type !== 'text_end') return;
          if (event.type === 'message_start') {
            currentItem++;
            published = '';
            publishedForItem = false;
            nextUpdate = 0;
          }
          if (event.type === 'message_end') {
            lastAssistant = event.message;
            const { input, output, cacheRead, cacheWrite } = event.message.usage;
            inputTokens += input;
            outputTokens += output;
            cacheReadTokens += cacheRead;
            cacheWriteTokens += cacheWrite;
          }
          const now = Date.now();
          if (event.type !== 'message_end' && now < nextUpdate) return;
          const text = textOf(event.message);
          if (text === published || Buffer.byteLength(text) > maxResultBytes) return;
          nextUpdate = now + 250;
          publish(text);
        });
        const controls = async () => {
          while (!finished) {
            const next = await lines.next();
            if (next.done || finished) return;
            const request: unknown = JSON.parse(next.value);
            if (!object(request)) continue;
            if (request.action === 'result_decision' && typeof request.callId === 'string' &&
                typeof request.decision === 'string' && typeof request.reason === 'string') {
              resultDecision?.(request.callId, { decision: request.decision, reason: request.reason });
              continue;
            }
            if (request.action === 'tool_decision' && typeof request.callId === 'string' &&
                typeof request.decision === 'string') {
              toolDecisions.receive(request.callId, {
                decision: request.decision, reason: typeof request.reason === 'string' ? request.reason : undefined,
              });
              continue;
            }
            if (request.action === 'mcp_result' && typeof request.callId === 'string') {
              mcp.calls.receive(request.callId, {
                result: typeof request.result === 'string' ? request.result : undefined,
                error: typeof request.error === 'string' ? request.error : undefined,
              });
              continue;
            }
            if (request.action === 'native_result' && typeof request.callId === 'string') {
              nativeCalls.receive(request.callId, {
                result: typeof request.result === 'string' ? request.result : undefined,
                error: typeof request.error === 'string' ? request.error : undefined,
              });
              continue;
            }
            if (typeof request.messageId !== 'string') continue;
            let accepted = false;
            if (!interrupted && request.action === 'cancel' && (session.agent.state.isStreaming || compaction)) {
              interrupted = true;
              session.agent.clearAllQueues();
              compaction?.abort();
              session.agent.abort();
              accepted = true;
            } else if (!interrupted && session.agent.state.isStreaming &&
                       request.action === 'steer' && typeof request.input === 'string' && request.input.length > 0 &&
                       !reservedCommand.test(request.input)) {
              // Do not route live steering through any SDK input expansion.
              session.agent.steer({ role: 'user', content: [{ type: 'text', text: request.input }], timestamp: Date.now() });
              accepted = true;
            }
            await send({ type: accepted ? 'control_accepted' : 'control_conflict', messageId: request.messageId });
          }
        };
        let compacted = false;
        try {
          void controls().catch(() => {
            compaction?.abort();
            session.agent.abort();
          });
          // AgentSession.prompt preflights compaction but unconditionally reads
          // @file mentions. Core prompting keeps input literal, and SDK hooks still
          // own mid-turn and post-turn maintenance. Add its missing pre-turn pass.
          const branch = manager.getBranchView();
          if (manualCompact && branch.length === 0) {
            failure = 'compaction_failed';
            throw new Error('no context to compact');
          }
          const context = manualCompact || branch.length === 0 ? undefined
            : session.getContextBreakdown({ pendingMessages: [prompt] });
          if (manualCompact || (context && shouldCompact(
            context.usedTokens, context.contextWindow, resolveModelCompactionSettings(settings, session.model),
          ))) {
            failure = 'compaction_failed';
            compaction = new AbortController();
            try {
              await session.compact(undefined, { signal: compaction.signal, suppressContinuation: true });
              compacted = true;
            } catch (error) {
              if (!interrupted && !(error instanceof Error && error.name === 'ManualCompactionNoOpError')) throw error;
            } finally {
              compaction = undefined;
            }
          }
          if (thinking === 'auto' && !manualCompact && !interrupted) {
            // Core prompting keeps @files literal but bypasses AgentSession.prompt's
            // per-turn classifier. Never send the input to a different model.
            failure = 'thinking_classification_failed';
            const effort = await classifyDifficulty({ request: prompt.content[0].text }, {
              settings, registry, model, sessionId: manager.getSessionId(), signal: AbortSignal.timeout(4000),
            });
            if (!effort) throw new Error('no supported automatic effort');
            session.setThinkingLevel(effort);
          }
          failure = 'model_request_failed';
          if (!manualCompact && !interrupted) {
            if (forced) session.setForcedToolChoice(forced[1]);
            await session.agent.prompt(prompt);
            await session.waitForRunEnd();
          }
        } finally {
          finished = true;
          session.agent.clearAllQueues();
          unsubscribe();
        }
        const finalText = manualCompact && !interrupted ? (compacted ? 'Context compacted.' : 'Nothing to compact.') : published;
        if (currentItem !== 0 || finalText) publish(finalText, true);
        failure = 'history_write_failed';
        await saveHistory(manager, history, manifest.runId, manifest.model);
        failure = 'model_request_failed';
        if (interrupted && (lastAssistant?.stopReason === 'aborted' || !lastAssistant)) {
          terminal = { type: 'cancelled' };
        } else if (manualCompact) {
          terminal = { type: 'succeeded', result: published };
        } else {
          const message = lastAssistant;
          if (!message || message.stopReason !== 'stop' || (forced && !forcedInvoked)) throw new Error('model did not finish');
          const resultText = textOf(message);
          failure = 'empty_result';
          if (!resultText.trim()) throw new Error('empty result');
          failure = 'result_too_large';
          if (Buffer.byteLength(resultText) > maxResultBytes) throw new Error('large result');
          terminal = { type: 'succeeded', result: resultText };
        }
      } finally {
        await session.dispose();
      }
      await send(terminal);
    } finally {
      auth.close();
    }
  } catch (error) {
    await send({ type: 'failed', failure: error instanceof UnsupportedNativeTool ? 'native_tool_unsupported' : failure });
  } finally {
    frames.close();
  }
}

if (import.meta.main) await run();
