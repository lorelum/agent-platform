import { readFile } from "node:fs/promises";
import { basename, dirname } from "node:path";
import { MCPManager } from "@oh-my-pi/pi-coding-agent/mcp/manager";
import { readMCPConfigFile } from "@oh-my-pi/pi-coding-agent/mcp/config-writer";
import type { LoadMCPConfigsResult } from "@oh-my-pi/pi-coding-agent/mcp/config";
import type { MCPServerConfig } from "@oh-my-pi/pi-coding-agent/mcp/types";
import type { Skill } from "@oh-my-pi/pi-coding-agent/extensibility/skills";
import { containedPath, digest, type SessionProfile } from "./resources";

export async function loadCapabilities(profilePath: string, profile: SessionProfile) {
  const root = dirname(profilePath);
  const revisions: { path: string; digest: string }[] = [];
  const plugins: string[] = [];
  const skills: Skill[] = [];
  const configurations: LoadMCPConfigsResult = { configs: {}, sources: {}, exaApiKeys: [] };
  for (const path of profile.skills) {
    const filePath = await containedPath(root, path);
    const baseDir = dirname(filePath);
    const name = basename(filePath).toLowerCase() === "skill.md" ? basename(baseDir) : basename(filePath, ".md");
    if (skills.some(skill => skill.name === name)) throw new Error(`Duplicate selected skill ${name}`);
    skills.push({ name, description: `Selected profile skill ${name}`, filePath, baseDir, source: "custom-agent" });
  }
  for (const path of profile.plugins ?? []) {
    const entry = await containedPath(root, path);
    if (!/\.(?:ts|mts|js|mjs)$/.test(entry)) throw new Error(`Plugin ${path} must select an OMP extension module`);
    if (plugins.includes(entry)) throw new Error(`Duplicate selected plugin ${path}`);
    plugins.push(entry);
    revisions.push({ path, digest: digest(await readFile(entry, "utf8")) });
  }
  for (const { file, servers } of profile.mcp ?? []) {
    const path = await containedPath(root, file);
    revisions.push({ path: file, digest: digest(await readFile(path, "utf8")) });
    const config = await readMCPConfigFile(path);
    for (const name of servers) {
      if (!/^[a-zA-Z0-9_-]+$/.test(name) || name === "__proto__" || Object.hasOwn(configurations.configs, name)) {
        throw new Error(`Invalid or duplicate selected MCP server ${name}`);
      }
      const server = config.mcpServers && Object.hasOwn(config.mcpServers, name) ? config.mcpServers[name] : undefined;
      if (!server || typeof server !== "object" || config.disabledServers?.includes(name) || server.enabled === false) {
        throw new Error(`Selected MCP server ${name} is missing or disabled in ${file}`);
      }
      const transport = server.type ?? ("command" in server ? "stdio" : "url" in server ? "http" : undefined);
      const selected: MCPServerConfig = { ...server }; // OMP accepts the standard inferred stdio/http forms below.
      if (transport !== "stdio" && transport !== "http" && transport !== "sse") throw new Error(`Unsupported MCP transport for ${name}`);
      selected.type = transport;
      configurations.configs[name] = selected;
      configurations.sources[name] = { provider: "custom-agent", providerName: "Custom agent profile", path, level: "project" };
    }
  }
  return { skills, plugins, configurations, revisions };
}

export async function connectCapabilities(cwd: string, configurations: LoadMCPConfigsResult) {
  if (!Object.keys(configurations.configs).length) return undefined;
  const manager = new MCPManager(cwd, async () => configurations);
  try {
    const connected = await manager.connectServers(configurations.configs, configurations.sources, undefined, 0);
    if (connected.errors.size || connected.connectedServers.length !== Object.keys(configurations.configs).length) {
      throw new Error(`Could not connect selected MCP servers: ${[...connected.errors.keys()].join(", ") || "incomplete connection"}`);
    }
    return { manager, tools: connected.tools };
  } catch (error) {
    await manager.disconnectAll();
    throw error;
  }
}
