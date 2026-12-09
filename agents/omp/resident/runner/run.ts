import { readFile, readdir, realpath, rename, writeFile } from 'node:fs/promises';
import { basename, join } from 'node:path';
import { createInterface } from 'node:readline';
import { shouldCompact } from '@oh-my-pi/pi-agent-core/compaction';
import type { AssistantMessage } from '@oh-my-pi/pi-ai';
import { classifyDifficulty } from '@oh-my-pi/pi-coding-agent/auto-thinking/classifier';
import { cfgNoJudge } from '@oh-my-pi/pi-coding-agent/config/auxiliary-model-policy';
import { ModelRegistry } from '@oh-my-pi/pi-coding-agent/config/model-registry';
import { Settings } from '@oh-my-pi/pi-coding-agent/config/settings';
import { createAgentSession, discoverAuthStorage } from '@oh-my-pi/pi-coding-agent/sdk';
import { resolveModelCompactionSettings } from '@oh-my-pi/pi-coding-agent/session/model-compaction-threshold';
import { SessionManager } from '@oh-my-pi/pi-coding-agent/session/session-manager';
import { cfgRetryFallbackChains } from '@oh-my-pi/pi-coding-agent/session/settings';
import { parseCliThinkingLevel, resolveConfiguredThinkingLevel } from '@oh-my-pi/pi-tui/thinking';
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

const skillName = /^[a-z0-9][a-z0-9_-]*$/;
const reservedCommand = /^(?:\/(?:skill|tool|mcp):|\/compact(?:\s|$))/;

let failure = 'sdk_setup_failed';
try {
  const first = await lines.next();
  const manifest: unknown = first.done ? undefined : JSON.parse(first.value);
  if (!object(manifest) || typeof manifest.model !== 'string' || typeof manifest.systemInstructions !== 'string' ||
      typeof manifest.runId !== 'string' || !Array.isArray(manifest.tools) ||
      !process.env.HOME || !process.argv[2]) {
    throw new Error('invalid runner bootstrap');
  }
  const thinking = typeof manifest.thinkingLevel === 'string' ? parseCliThinkingLevel(manifest.thinkingLevel) : undefined;
  if (manifest.thinkingLevel !== undefined && (!thinking || thinking !== manifest.thinkingLevel)) {
    failure = 'thinking_level_unsupported';
    throw new Error('invalid thinking level');
  }
  const selected = manifest.tools;
  const skills = manifest.skills;
  if (skills !== undefined &&
      (!object(skills) || Object.entries(skills).some(([name, body]) =>
        !skillName.test(name) || typeof body !== 'string' || !body.trim()))) {
    throw new Error('invalid inline skills');
  }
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
      if (thinking !== undefined && session.configuredThinkingLevel() !== thinking) {
        failure = 'thinking_level_unsupported';
        throw new Error('SDK did not apply the bound thinking level');
      }
      failure = 'sdk_tools_present';
      const enabled = session.getEnabledToolNames();
      if (enabled.length !== selected.length || enabled.some(name => !selected.includes(name))) throw new Error('SDK tool set differs from manifest');
      await send({ type: 'ready' });
      const next = await lines.next();
      const input: unknown = next.done ? undefined : JSON.parse(next.value);
      failure = 'model_request_failed';
      if (typeof input !== 'string' || input.length === 0) throw new Error('invalid input frame');
      // Only interpret the small set of AP-approved commands. In particular,
      // no SDK command, skill, model mention or @file discovery sees user text.
      const manualCompact = input === '/compact';
      const forced = reports && /^\/tool:save_report\s+(\S[\s\S]*)$/.exec(input);
      const skill = /^\/skill:([a-z0-9][a-z0-9_-]*)(?:\s+([\s\S]*))?$/.exec(input);
      const body = skill && object(skills) && Object.hasOwn(skills, skill[1]) ? skills[skill[1]] : undefined;
      if (reservedCommand.test(input) && !manualCompact && !forced && typeof body !== 'string') {
        failure = 'run_command_not_selected';
        throw new Error('reserved command was not authorized by the bridge');
      }
      const prompt = {
        role: 'user' as const,
        content: [{
          type: 'text' as const,
          text: forced ? forced[1] : skill && typeof body === 'string'
            ? `Apply the approved skill ${skill[1]}:\n\n${body}${skill[2] ? `\n\nUser input:\n${skill[2]}` : ''}`
            : input,
        }],
        timestamp: Date.now(),
      };
      let currentItem = 0;
      let published = '';
      let nextUpdate = 0;
      let interrupted = false;
      let compaction: AbortController | undefined;
      let lastAssistant: AssistantMessage | undefined;
      let forcedInvoked = false;
      let finished = false;
      let inputTokens = 0, outputTokens = 0, cacheReadTokens = 0, cacheWriteTokens = 0;
      const publish = (text: string, withUsage = false) => {
        const context = withUsage ? session.getContextUsage() : undefined;
        const event = {
          type: 'assistant', id: `${manifest.runId}:assistant:${currentItem || 1}`, text,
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
          if (event.type === 'tool_execution_start' && event.toolName === 'save_report') forcedInvoked = true;
          // Tool arguments can contain the entire report. Only publish lifecycle metadata.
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
        if (text === published || Buffer.byteLength(text) > maxReportBytes) return;
        published = text;
        nextUpdate = now + 250;
        publish(text);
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
          if (forced) session.setForcedToolChoice('save_report');
          await session.agent.prompt(prompt);
          await session.waitForRunEnd();
        }
      } finally {
        finished = true;
        session.agent.clearAllQueues();
        unsubscribe();
      }
      if (manualCompact && !interrupted) published = compacted ? 'Context compacted.' : 'Nothing to compact.';
      if (currentItem !== 0 || published) publish(published, true);
      failure = 'history_write_failed';
      await saveHistory(manager, history, manifest.runId, manifest.model);
      failure = 'model_request_failed';
      if (interrupted && (lastAssistant?.stopReason === 'aborted' || !lastAssistant)) {
        terminal = { type: 'cancelled' };
      } else if (manualCompact) {
        terminal = { type: 'succeeded', report: published };
      } else {
        const message = lastAssistant;
        if (!message || message.stopReason !== 'stop' || (forced && !forcedInvoked)) throw new Error('model did not finish');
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
