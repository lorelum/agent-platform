import { homedir } from 'node:os';
import { mkdir, readdir } from 'node:fs/promises';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { createAgentSession, discoverAuthStorage, ModelRegistry, SessionManager, Settings, type AgentSession } from '@oh-my-pi/pi-coding-agent';
import { parseConfiguredThinkingLevel } from '@oh-my-pi/pi-tui/thinking';
import type { ProviderTimelineItem } from '@getpaseo/plugin/server/provider';
import type { RunnerInput, RunnerOutput } from '../server/runner.ts';

const home = process.env.AP_OMP_HOME ?? join(homedir(), '.ap-omp');
const nativeDir = process.env.AP_OMP_NATIVE_DIR ?? join(homedir(), '.omp', 'agent');
const agentDir = join(home, 'omp');
const lines = createInterface({ input: process.stdin });
let session: AgentSession | undefined;
let manager: SessionManager | undefined;
let active: { turnId: string; text: string; message: number; canceled: boolean } | undefined;

function send(frame: RunnerOutput) {
  process.stdout.write(JSON.stringify(frame) + '\n');
}

async function open(input: Extract<RunnerInput, { type: 'open' }>) {
  const { content, cwd, key, resume } = input;
  const { definition, instructions, skills } = content;
  const dir = join(home, 'sessions', key);
  await mkdir(agentDir, { recursive: true });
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
  const settings = await Settings.loadReadOnly({ cwd: agentDir, agentDir: nativeDir });
  const auth = await discoverAuthStorage(agentDir, { settings, cwd: agentDir });
  const registry = new ModelRegistry(auth, join(nativeDir, 'models.yml'), { settings, cacheDbPath: join(agentDir, 'models.db') });
  await registry.refresh();
  const separator = definition.model.indexOf('/');
  const model = registry.find(definition.model.slice(0, separator), definition.model.slice(separator + 1));
  if (!model) throw new Error(`Model ${definition.model} is unavailable in the native OMP catalog`);
  const systemPrompt = [instructions, ...skills.map(skill => `Local Skill (${skill.path})\n${skill.text}`)].join('\n\n');
  const result = await createAgentSession({
    cwd, agentDir, settings, authStorage: auth, modelRegistry: registry, model,
    thinkingLevel: parseConfiguredThinkingLevel(definition.thinkingLevel),
    sessionManager: manager, systemPrompt, disableModelFallback: true,
    skills: [], rules: [], contextFiles: [], noContextFiles: true, promptTemplates: [],
    slashCommands: [], preloadedCustomToolPaths: [], disableExtensionDiscovery: true,
    enableMCP: false, enableLsp: false, restrictToolNames: true, toolNames: definition.tools,
  });
  session = result.session;
  const history: ProviderTimelineItem[] = [];
  for (const [index, message] of manager.buildSessionContext().messages.entries()) {
    if (message.role !== 'user' && message.role !== 'assistant') continue;
    const text = typeof message.content === 'string'
      ? message.content
      : message.content.flatMap(part => part.type === 'text' ? [part.text] : []).join('');
    if (text) history.push({ id: `history:${index}`, type: message.role === 'user' ? 'user_message' : 'assistant_message', text });
  }
  session.subscribe(event => {
    if (!active) return;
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
  send({ type: 'ready', history });
}

lines.on('line', async line => {
  const input: RunnerInput = JSON.parse(line);
  if (input.type === 'open') {
    try {
      await open(input);
    } catch (error) {
      send({ type: 'open-failed', message: error instanceof Error ? error.message : 'Could not open OMP session' });
    }
  } else if (input.type === 'prompt' && session) {
    const run = { turnId: input.turnId, text: '', message: 0, canceled: false };
    active = run;
    try {
      await session.prompt(input.text, { expandPromptTemplates: false });
      await session.waitForRunEnd();
      await manager?.flush();
      const reason = session.getLastAssistantMessage()?.stopReason;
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
    await session?.abort();
    await manager?.flush();
    await session?.dispose();
    process.exit(0);
  } catch (error) {
    console.error(error instanceof Error ? error.message : 'OMP session cleanup failed');
    process.exit(1);
  }
});
