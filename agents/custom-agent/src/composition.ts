import type { SessionManager } from "@oh-my-pi/pi-coding-agent";
import { profileSchema, type Composition, type SessionProfile } from "./resources";

export const compositionEntry = "agent-platform/custom-agent-composition-v2";
export const restoreNotice = "Ordinary continuation does not confirm writes. A Workflow proposal needs a separate explicit decision.";

export type SessionBinding =
  | { kind: "native" }
  | { kind: "profile"; definition: SessionProfile; composition: Composition };

export function readSessionBinding(manager: SessionManager): SessionBinding {
  const previous = manager.getEntries().findLast(entry => entry.type === "custom" && entry.customType === compositionEntry);
  if (previous?.type !== "custom") {
    if (manager.getEntries().some(entry => entry.type === "custom" && entry.customType === "agent-platform/custom-agent-composition-v1")) {
      throw new Error("This transcript predates saved profile revisions; start a new custom-agent session");
    }
    return { kind: "native" };
  }
  const data = previous.data;
  if (data && typeof data === "object" && "kind" in data) {
    if (data.kind === "native") return { kind: "native" };
    if (data.kind === "profile" && "definition" in data && profileSchema(data.definition) &&
        "composition" in data && data.composition && typeof data.composition === "object") {
      const composition = data.composition as Partial<Composition>;
      if (typeof composition.profile === "string" && typeof composition.root === "string" &&
          typeof composition.name === "string" && typeof composition.profileDigest === "string" &&
          Array.isArray(composition.skills) && Array.isArray(composition.packs) &&
          Array.isArray(composition.capabilities) && Array.isArray(composition.workflows)) {
        return { kind: "profile", definition: data.definition, composition: {
          ...composition, profile: composition.profile, root: composition.root, name: composition.name,
          skills: composition.skills, packs: composition.packs,
        } };
      }
    }
  }
  throw new Error("Invalid saved custom-agent session binding");
}

export function describeComposition(composition: Composition | undefined, active: string[]): string {
  const project = new Map(composition?.packs.flatMap(pack => pack.tools.map(tool => [tool, pack.id] as const)));
  const workflows = new Set(composition?.workflows?.map(entry => entry.toolName));
  const isMcp = (name: string) => name.startsWith("mcp__");
  const unselected = composition ? "(none)" : "(OMP settings)";
  return [
    composition ? `Profile ${composition.name}: ${composition.profile} (${composition.profileDigest})` : "Profile: (native OMP)",
    `Pack root: ${composition?.root ?? "(none)"}`,
    `Skills: ${composition?.skills.map(skill => skill.path).join(", ") || unselected}`,
    `Packages: ${composition?.packs.map(pack => pack.version ? `${pack.id}@${pack.version}` : pack.id).join(", ") || "(none)"}`,
    `Mechanisms: ${composition?.mechanisms?.join(", ") || unselected}`,
    `Plugins: ${composition?.plugins?.join(", ") || unselected}`,
    `MCP servers: ${composition?.mcpServers?.join(", ") || unselected}`,
    `MCP tools: ${active.filter(isMcp).join(", ") || "(none)"}`,
    `Workflows: ${composition?.workflows?.map(entry => `${entry.toolName} (${entry.id}@${entry.version})`).join(", ") || "(none)"}`,
    `OMP and plugin tools: ${active.filter(name => !project.has(name) && !workflows.has(name) && !isMcp(name)).join(", ") || "(none)"}`,
    `Project pack tools: ${active.filter(name => project.has(name)).map(name => `${name} (${project.get(name)})`).join(", ") || "(none)"}`,
  ].join("\n");
}
