import { realpath } from "node:fs/promises";
import { join, resolve } from "node:path";
import { createAgentSession, SessionManager, Settings, type AgentSession, type CreateAgentSessionOptions } from "@oh-my-pi/pi-coding-agent";
import { findConfigFile } from "@oh-my-pi/pi-coding-agent/config";
import { discoverSystemPromptOverride, resolvePromptInput } from "@oh-my-pi/pi-coding-agent/system-prompt";
import { loadSessionExtensions } from "@oh-my-pi/pi-coding-agent/sdk";
import { EventBus } from "@oh-my-pi/pi-coding-agent/utils/event-bus";
import { SPECIAL_TOOL_NAMES } from "@oh-my-pi/pi-coding-agent/tools";
import { BUILTIN_TOOL_NAMES, HIDDEN_TOOL_NAMES, isMCPToolName, normalizeToolName } from "@oh-my-pi/pi-coding-agent/tools/builtin-names";
import { setProjectDir } from "@oh-my-pi/pi-utils/dirs";
import { connectCapabilities, loadCapabilities } from "./capabilities";
import { compositionEntry, readSessionBinding, restoreNotice, type SessionBinding } from "./composition";
import { assembleResources } from "./resources";
import { bindWorkflows } from "./workflows/controller";

const reservedTools = new Set<string>([...BUILTIN_TOOL_NAMES, ...HIDDEN_TOOL_NAMES, ...SPECIAL_TOOL_NAMES]);

type LocalSessionOptions = Pick<CreateAgentSessionOptions, "agentDir" | "authStorage" | "model" | "modelPattern" | "settings"> & {
  cwd?: string;
  profilePath?: string;
  packageRoot?: string;
  terminal?: boolean;
  persist?: boolean;
  inspect?: boolean;
  sessionDir?: string;
  resume?: string;
};

export async function prepareLocalSession({
  cwd: requestedCwd, profilePath, packageRoot,
  terminal = false, persist = terminal, inspect = false, sessionDir, resume, settings, ...modelOptions
}: LocalSessionOptions) {
  const launchCwd = requestedCwd ?? process.cwd();
  if (resume && !persist) throw new Error("Resume requires a persistent session.");
  const sessionManager = resume
    ? await SessionManager.open(resolve(resume), undefined, undefined, { initialCwd: resolve(launchCwd), throwIfMissing: true })
    : persist ? SessionManager.create(await realpath(launchCwd), sessionDir ??
      SessionManager.getDefaultSessionDir(await realpath(launchCwd), modelOptions.agentDir)) : SessionManager.inMemory(await realpath(launchCwd));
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
  let session: AgentSession | undefined;
  let mcp: Awaited<ReturnType<typeof connectCapabilities>>;
  let workflows: Awaited<ReturnType<typeof bindWorkflows>> | undefined;
  try {
    if (resume && (profilePath !== undefined || packageRoot !== undefined)) {
      throw new Error("Resume uses the saved profile selection; omit --profile and --pack-root.");
    }
    if (packageRoot !== undefined && profilePath === undefined) throw new Error("--pack-root requires --profile.");
    const binding = resume ? readSessionBinding(sessionManager) : undefined;
    const saved = binding?.kind === "profile" ? binding : undefined;
    const selected = saved?.composition.profile ?? profilePath;
    const context = { cwd, sessionId };
    const resources = selected === undefined ? undefined : await assembleResources(selected, packageRoot, context, {
      fingerprint: true, assertSession, saved,
    });
    const definition = resources?.definition;
    const composition = resources?.composition;
    const capabilities = resources ? await loadCapabilities(resources.composition.profile, resources.definition) : undefined;
    if (saved && JSON.stringify(capabilities?.revisions) !== JSON.stringify(saved.composition.capabilities)) {
      throw new Error("Selected plugin or MCP configuration revision changed; restore the original resources to resume.");
    }
    const toolNames = definition ? (definition.nativeTools ?? ["read", "grep"]).map(normalizeToolName) : undefined;
    for (const name of toolNames ?? []) {
      if (!BUILTIN_TOOL_NAMES.some(native => native === name)) throw new Error(`Unknown native OMP tool ${name}`);
      if (name === "lsp" && !definition?.mechanisms?.includes("lsp")) throw new Error("Native lsp tool requires the lsp mechanism");
    }
    const interactive = terminal || inspect;
    if (interactive) setProjectDir(cwd);
    const nativeSettings = settings ?? await Settings.init({ cwd, agentDir: modelOptions.agentDir });
    const eventBus = new EventBus();
    const plugins = capabilities?.plugins ?? [];
    const preloadedExtensions = plugins.length ? await loadSessionExtensions({
      additionalExtensionPaths: plugins, disableExtensionDiscovery: true,
    }, cwd, nativeSettings, eventBus) : undefined;
    if (preloadedExtensions?.errors.length) throw new Error(`Could not load selected plugin ${preloadedExtensions.errors[0]?.path}`, {
      cause: preloadedExtensions.errors[0]?.error,
    });
    if (capabilities) mcp = await connectCapabilities(cwd, capabilities.configurations);
    if (resources && composition && capabilities) {
      const artifactDir = persist ? sessionManager.getArtifactsDir() : null;
      if (resources.workflows.length) {
        workflows = await bindWorkflows({
          profilePath: composition.profile, root: composition.root, context, settings: nativeSettings, assertSession,
          allowWrites: () => session !== undefined && session.getPlanModeState()?.enabled !== true,
          dbPath: artifactDir ? join(artifactDir, "workflow-runs.sqlite") : undefined,
        }, resources.workflows, saved?.composition.workflows);
      }
      composition.capabilities = capabilities.revisions;
      composition.plugins = definition?.plugins ?? [];
      composition.mcpServers = Object.keys(capabilities.configurations.configs);
      composition.mechanisms = definition?.mechanisms ?? [];
      composition.workflows = workflows?.entries ?? [];
    }
    const appendPath = findConfigFile("APPEND_SYSTEM.md", { cwd, user: false }) ??
      findConfigFile("APPEND_SYSTEM.md", { project: false });
    const [override, nativeAppend] = await Promise.all([
      discoverSystemPromptOverride(cwd), resolvePromptInput(appendPath, "append system prompt"),
    ]);
    const prompts = [nativeAppend, ...(resources?.systemPrompt ?? []), resume && resources ? restoreNotice : undefined];
    const native = await createAgentSession({
      ...modelOptions, cwd, sessionManager, eventBus,
      settings: nativeSettings,
      customSystemPrompt: override?.kind === "text" ? override.content : undefined,
      systemPromptTemplate: override?.kind === "template" ? override.content : undefined,
      appendSystemPrompt: prompts.filter(Boolean).join("\n\n"),
      agentDisplayName: resources?.name,
      ...(definition && {
        disableExtensionDiscovery: true,
        preloadedCustomToolPaths: [],
        additionalExtensionPaths: plugins,
        preloadedExtensions,
        skills: capabilities?.skills ?? [],
        enableMCP: mcp !== undefined,
        mcpManager: mcp?.manager,
        mcpTools: mcp?.tools,
        enableLsp: definition.mechanisms?.includes("lsp") ?? false,
        enableIrc: definition.mechanisms?.includes("irc") ?? false,
        toolNames,
      }),
      hasUI: interactive,
      allowSessionModelFallback: interactive,
      settingsApproval: interactive,
      tuiTranscript: terminal,
      autoTitle: terminal,
      deferHintCompression: terminal,
    });
    session = native.session;
    const activeSession = session;
    const customTools = [...(resources?.customTools ?? []), ...(workflows?.tools ?? [])];
    if (customTools.length) {
      // Register against the live roster; SDK customTools can replace a native or plugin tool.
      await activeSession.runToolRegistryMutation(async () => {
        const existing = new Map(activeSession.getAllToolInfos().map(tool => [tool.name, tool.sourceInfo.path]));
        const wireNames = new Map(activeSession.getAllToolNames().flatMap(name => {
          const wire = activeSession.getToolByName(name)?.customWireName;
          return wire ? [[wire, name] as const] : [];
        }));
        const groups = [
          ...(composition?.packs.map(pack => ({ source: `project pack ${pack.id}`, tools: pack.tools })) ?? []),
          ...(workflows?.entries.map(entry => ({ source: `workflow ${entry.id}@${entry.version}`, tools: [entry.toolName] })) ?? []),
        ];
        for (const { source, tools } of groups) {
          for (const tool of tools) {
            const normalized = normalizeToolName(tool);
            const name = wireNames.get(tool) ?? normalized;
            const collision = existing.get(name) ?? existing.get(normalized) ??
              (isMCPToolName(tool) ? "OMP MCP namespace" : undefined) ??
              (reservedTools.has(normalized) ? `OMP reserved tool ${normalized}` : undefined);
            if (collision) throw new Error(`Duplicate tool name "${tool}": ${source} and ${collision}`);
            existing.set(normalized, source);
          }
        }
        await activeSession.refreshRpcHostTools(customTools);
      });
    }
    if (persist && !resume) {
      const current: SessionBinding = definition && composition ? { kind: "profile", definition, composition } : { kind: "native" };
      sessionManager.appendCustomEntry(compositionEntry, current);
      await sessionManager.ensureOnDisk();
    }
    if (workflows) session.addDisposer(workflows.close);
    if (mcp) {
      const manager = mcp.manager;
      manager.setOnToolsChanged(tools => activeSession.refreshMCPTools(tools));
      session.addDisposer(() => { void manager.disconnectAll(); });
    }
    return { ...native, composition, assertSession, workflows: workflows?.controller };
  } catch (error) {
    workflows?.close();
    if (session) await session.dispose();
    else await sessionManager.close();
    if (mcp) await mcp.manager.disconnectAll();
    throw error;
  }
}

export async function openLocalSession(options: LocalSessionOptions) {
  const { session } = await prepareLocalSession(options);
  return session;
}
