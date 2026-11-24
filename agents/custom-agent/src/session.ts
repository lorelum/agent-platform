import { realpath } from "node:fs/promises";
import { resolve } from "node:path";
import { createAgentSession, SessionManager, Settings, type CreateAgentSessionOptions } from "@oh-my-pi/pi-coding-agent";
import { compositionEntry, describeChanges, previousComposition, restoreNotice } from "./composition";
import { assembleResources } from "./resources";

type LocalSessionOptions = Pick<CreateAgentSessionOptions, "agentDir" | "authStorage" | "model" | "modelPattern"> & {
  cwd?: string;
  profilePath?: string;
  packageRoot?: string;
  allowWriteExec?: boolean;
  terminal?: boolean;
  sessionDir?: string;
  resume?: string;
};

export async function prepareLocalSession({
  cwd: requestedCwd, profilePath, packageRoot, allowWriteExec = false,
  terminal = false, sessionDir, resume, ...modelOptions
}: LocalSessionOptions) {
  const launchCwd = requestedCwd ?? process.cwd();
  if (resume && !terminal) throw new Error("Resume requires an interactive terminal.");
  if (terminal && allowWriteExec) throw new Error("Interactive sessions use per-call OMP approval.");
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
  const { name, systemPrompt, customTools, toolNames, composition } = await assembleResources(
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
  const { session, setToolUIContext } = await createAgentSession({
    ...modelOptions, cwd, sessionManager, systemPrompt, customTools, toolNames,
    agentDisplayName: name,
    hasUI: terminal,
    allowSessionModelFallback: false,
    settings: Settings.isolated({ "tools.approvalMode": allowWriteExec ? "yolo" : "always-ask" }),
    bindProcessState: false,
    restrictToolNames: true,
    allowRestrictedCustomTools: true,
    disableModelFallback: true,
    disableExtensionDiscovery: true,
    noContextFiles: true,
    enableMCP: false,
    enableLsp: false,
    skipPythonPreflight: true,
    skills: [], rules: [], promptTemplates: [], slashCommands: [], preloadedCustomToolPaths: [],
    deferHintCompression: true,
  });
  // A pinned SDK can still normalize aliases or reserve names for special tools.
  // Refuse a mismatched tool set before admitting a prompt.
  const active = new Set(session.getActiveToolNames());
  if (active.size !== toolNames.length || toolNames.some(tool => !active.has(tool))) {
    await session.dispose();
    throw new Error(`OMP did not activate exactly the declared tools (expected: ${toolNames.join(", ")}; actual: ${[...active].join(", ")})`);
  }
  if (terminal) sessionManager.appendCustomEntry(compositionEntry, composition);
  return { session, setToolUIContext, composition, notices, assertSession };
}

export async function openLocalSession(options: LocalSessionOptions) {
  const { session } = await prepareLocalSession(options);
  return session;
}
