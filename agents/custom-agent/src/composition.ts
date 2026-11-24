import type { SessionManager } from "@oh-my-pi/pi-coding-agent";
import type { Composition } from "./resources";

export const compositionEntry = "agent-platform/custom-agent-composition-v1";
export const restoreNotice = "This session was reopened with fresh tool instances. Prior reviews and pending writes are historical. Before any affected write, read current state and present a fresh review. A bare ‘continue’ does not confirm a write.";

export function previousComposition(manager: SessionManager): unknown {
  const entry = manager.getEntries().findLast(entry => entry.type === "custom" && entry.customType === compositionEntry);
  return entry?.type === "custom" ? entry.data : undefined;
}

export function describeChanges(previous: unknown, current: Composition): string[] {
  if (!previous || typeof previous !== "object") return ["No saved composition is available for comparison."];
  const before = previous as Partial<Composition>;
  const changes: string[] = [];
  if (before.profile !== current.profile || before.profileDigest !== current.profileDigest) {
    changes.push(`Profile changed: ${current.profile}`);
  }
  if (before.root !== current.root) changes.push(`Pack root changed: ${current.root}`);
  for (const group of ["skills", "packs"] as const) {
    const old = before[group];
    if (!Array.isArray(old)) {
      changes.push(`Could not compare saved ${group}.`);
      continue;
    }
    const byName = new Map<string, unknown>();
    for (const item of old) {
      if (!item || typeof item !== "object") continue;
      const name = "path" in item ? item.path : item.id;
      if (typeof name === "string") byName.set(name, item);
    }
    for (const item of current[group]) {
      const name = "path" in item ? item.path : item.id;
      const oldItem = byName.get(name);
      if (!oldItem) changes.push(`${group} added: ${name}`);
      else if (JSON.stringify(oldItem) !== JSON.stringify(item)) changes.push(`${group} changed: ${name}`);
      byName.delete(name);
    }
    for (const name of byName.keys()) changes.push(`${group} removed: ${name}`);
  }
  return changes;
}

export function describeComposition(composition: Composition, active: string[]): string {
  const { name, profile, root, skills, packs } = composition;
  const projectTools = new Map(packs.flatMap(pack => pack.tools.map(tool => [tool, pack.id] as const)));
  const native = active.filter(tool => !projectTools.has(tool));
  const project = active.flatMap(tool => {
    const pack = projectTools.get(tool);
    return pack === undefined ? [] : [`${tool} (${pack})`];
  });
  return [
    `Profile ${name}: ${profile}`,
    `Pack root: ${root}`,
    `Skills: ${skills.map(skill => skill.path).join(", ") || "(none)"}`,
    `Packages: ${packs.map(pack => pack.id).join(", ") || "(none)"}`,
    `Native OMP tools: ${native.join(", ") || "(none)"}`,
    `Project pack tools: ${project.join(", ") || "(none)"}`,
  ].join("\n");
}
