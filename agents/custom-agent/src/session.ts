import { realpath } from "node:fs/promises";
import { resolve } from "node:path";
import { createAgentSession, SessionManager, Settings, type CreateAgentSessionOptions } from "@oh-my-pi/pi-coding-agent";
import { findConfigFile } from "@oh-my-pi/pi-coding-agent/config";
import { discoverSystemPromptOverride, resolvePromptInput } from "@oh-my-pi/pi-coding-agent/system-prompt";
import { SPECIAL_TOOL_NAMES } from "@oh-my-pi/pi-coding-agent/tools";
import { BUILTIN_TOOL_NAMES, HIDDEN_TOOL_NAMES, isMCPToolName, normalizeToolName } from "@oh-my-pi/pi-coding-agent/tools/builtin-names";
import { setProjectDir } from "@oh-my-pi/pi-utils/dirs";
import { compositionEntry, describeChanges, previousComposition, restoreNotice } from "./composition";
import { assembleResources } from "./resources";

const reservedTools = new Set<string>([...BUILTIN_TOOL_NAMES, ...HIDDEN_TOOL_NAMES, ...SPECIAL_TOOL_NAMES]);

type LocalSessionOptions = Pick<CreateAgentSessionOptions, "agentDir" | "authStorage" | "model" | "modelPattern" | "settings"> & {
  cwd?: string;
  profilePath?: string;
  packageRoot?: string;
  terminal?: boolean;
  inspect?: boolean;
  sessionDir?: string;
  resume?: string;
};

export async function prepareLocalSession({
  cwd: requestedCwd, profilePath, packageRoot,
  terminal = false, inspect = false, sessionDir, resume, settings, ...modelOptions
}: LocalSessionOptions) {
  const launchCwd = requestedCwd ?? process.cwd();
  if (resume && !terminal) throw new Error("Resume requires an interactive terminal.");
  const sessionManager = resume
    ? await SessionManager.open(resolve(resume), undefined, undefined, { initialCwd: resolve(launchCwd), throwIfMissing: true })
    : terminal ? SessionManager.create(await realpath(launchCwd), sessionDir) : SessionManager.inMemory(await realpath(launchCwd));
  const recorded = sessionManager.getHeader()?.cwd;
  let cwd: string;
  try {
    cwd = await realpath(resume && recorded ? recorded : launchCwd);
  } catch (cause) {
    throw new Error(`Workspace ${recorded ?? launchCwd} is unavailable. Restore that directory or start a new session with --cwd.`, { cause });
  }
  if (resume && recorded && sessionManager.getCwd() !== recorded) {
    throw new Error(`OMP could not reopen workspace ${recorded}. Restore access to that directory and retry.`);
  }
  if (resume && requestedCwd !== undefined && await realpath(launchCwd) !== cwd) {
    throw new Error(`Session belongs to ${cwd}. Omit --cwd when resuming or use the recorded workspace.`);
  }
  const sessionId = sessionManager.getSessionId();
  const assertSession = () => {
    if (sessionManager.getSessionId() !== sessionId || resolve(sessionManager.getCwd()) !== resolve(cwd)) {
      throw new Error("The session or workspace changed in OMP. Exit and launch the custom agent for that session or workspace.");
    }
  };
  const notices: string[] = [];
  const { name, systemPrompt, customTools, composition } = await assembleResources(
    profilePath ?? resolve(cwd, "custom-agent.json"), packageRoot, { cwd, sessionId }, {
      fingerprint: terminal,
      assertSession: terminal ? assertSession : undefined,
    },
  );
  if (resume) {
    notices.push(...describeChanges(previousComposition(sessionManager), composition));
    notices.push(restoreNotice);
    systemPrompt.push(restoreNotice);
  }
  const interactive = terminal || inspect;
  if (interactive) setProjectDir(cwd);
  const nativeSettings = settings ?? await Settings.init({ cwd, agentDir: modelOptions.agentDir });
  const appendPath = findConfigFile("APPEND_SYSTEM.md", { cwd, user: false }) ??
    findConfigFile("APPEND_SYSTEM.md", { project: false });
  const [override, nativeAppend] = await Promise.all([
    discoverSystemPromptOverride(cwd),
    resolvePromptInput(appendPath, "append system prompt"),
  ]);
  if (nativeAppend) systemPrompt.unshift(nativeAppend);
  const native = await createAgentSession({
    ...modelOptions, cwd, sessionManager,
    settings: nativeSettings,
    customSystemPrompt: override?.kind === "text" ? override.content : undefined,
    systemPromptTemplate: override?.kind === "template" ? override.content : undefined,
    appendSystemPrompt: systemPrompt.join("\n\n"),
    agentDisplayName: name,
    hasUI: interactive,
    allowSessionModelFallback: interactive,
    settingsApproval: interactive,
    tuiTranscript: terminal,
    autoTitle: terminal,
    deferHintCompression: terminal,
  });
  const { session } = native;
  try {
    if (customTools.length) {
      // SDK createAgentSession({ customTools }) replaces same-named native tools.
      // Register against the live roster instead, with the same SDK approval wrapper.
      await session.runToolRegistryMutation(async () => {
        const existing = new Map(session.getAllToolInfos().map(tool => [tool.name, tool.sourceInfo.path]));
        const wireNames = new Map(session.getAllToolNames().flatMap(name => {
          const wire = session.getToolByName(name)?.customWireName;
          return wire ? [[wire, name] as const] : [];
        }));
        for (const pack of composition.packs) {
          for (const tool of pack.tools) {
            const normalized = normalizeToolName(tool);
            const name = wireNames.get(tool) ?? normalized;
            const source = existing.get(name) ?? existing.get(normalized) ??
              (isMCPToolName(tool) ? "OMP MCP namespace" : undefined) ??
              (reservedTools.has(normalized) ? `OMP reserved tool ${normalized}` : undefined);
            if (source) throw new Error(`Duplicate tool name "${tool}": project pack ${pack.id} and ${source}`);
          }
        }
        await session.refreshRpcHostTools(customTools);
      });
    }
    if (terminal) sessionManager.appendCustomEntry(compositionEntry, composition);
    return { ...native, composition, notices, assertSession };
  } catch (error) {
    await session.dispose();
    throw error;
  }
}

export async function openLocalSession(options: LocalSessionOptions) {
  const { session } = await prepareLocalSession(options);
  return session;
}
