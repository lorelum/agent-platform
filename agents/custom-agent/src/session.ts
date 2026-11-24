import { realpath } from "node:fs/promises";
import { createAgentSession, SessionManager, Settings, type CreateAgentSessionOptions } from "@oh-my-pi/pi-coding-agent";
import { assembleResources } from "./resources";

type LocalSessionOptions = Pick<CreateAgentSessionOptions, "agentDir" | "authStorage" | "model" | "modelPattern"> & {
  cwd: string;
  profilePath: string;
  packageRoot: string;
  allowWriteExec?: boolean;
};

export async function openLocalSession({
  cwd, profilePath, packageRoot, allowWriteExec = false, ...modelOptions
}: LocalSessionOptions) {
  cwd = await realpath(cwd);
  const sessionManager = SessionManager.inMemory(cwd);
  const { name, systemPrompt, customTools, toolNames } = await assembleResources(
    profilePath, packageRoot, { cwd, sessionId: sessionManager.getSessionId() },
  );
  const { session } = await createAgentSession({
    ...modelOptions, cwd, sessionManager, systemPrompt, customTools, toolNames,
    agentDisplayName: name,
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
  return session;
}
