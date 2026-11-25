import { createHash } from "node:crypto";
import { readFile, readdir, realpath } from "node:fs/promises";
import { dirname, isAbsolute, relative, resolve, sep } from "node:path";
import { pathToFileURL } from "node:url";
import Ajv, { type ValidateFunction } from "ajv";
import type { Tool } from "@oh-my-pi/pi-coding-agent";
import type {
  CreateRecoveryHandlers, CreateTools, PackManifest, Profile, ToolContext, ToolHandler, ToolManifest, ToolRecoveryHandler,
} from "../../../packages/tool-contract";

const validators = new Ajv({ allowUnionTypes: true, addUsedSchema: false, ownProperties: true });
const nonempty = { type: "string", minLength: 1 };
const id = { type: "string", pattern: "^[a-z0-9][a-z0-9-]*$" };
const version = { type: "string", pattern: "^[A-Za-z0-9][A-Za-z0-9._-]*$" };
const paths = { type: "array", items: nonempty, uniqueItems: true };

export interface SessionProfile extends Profile {
  nativeTools?: string[];
  mechanisms?: ("lsp" | "irc")[];
  plugins?: string[];
  mcp?: { file: string; servers: string[] }[];
  workflows?: { id: string; version: string }[];
}

export const profileSchema = validators.compile<SessionProfile>({
  type: "object", additionalProperties: false,
  required: ["name", "systemPrompt", "skills", "packages"],
  properties: {
    name: nonempty,
    systemPrompt: { type: "string" },
    skills: { type: "array", items: nonempty },
    packages: { type: "array", uniqueItems: true, items: { anyOf: [id, {
      type: "object", additionalProperties: false, required: ["id", "version"], properties: { id, version },
    }] } },
    nativeTools: paths,
    mechanisms: { type: "array", items: { enum: ["lsp", "irc"] }, uniqueItems: true },
    plugins: paths,
    mcp: { type: "array", items: {
      type: "object", additionalProperties: false, required: ["file", "servers"],
      properties: { file: nonempty, servers: { ...paths, minItems: 1 } },
    } },
    workflows: { type: "array", uniqueItems: true, items: {
      type: "object", additionalProperties: false, required: ["id", "version"],
      properties: { id, version },
    } },
  },
});
const manifestSchema = validators.compile<PackManifest>({
  type: "object", additionalProperties: false,
  required: ["contractVersion", "id", "entry", "tools"],
  properties: {
    contractVersion: { const: 1 }, id, entry: nonempty,
    tools: {
      type: "array",
      items: {
        type: "object", additionalProperties: false,
        required: ["name", "description", "approval", "inputSchema"],
        properties: {
          name: { type: "string", pattern: "^[A-Za-z0-9_-]{1,64}$" },
          description: nonempty,
          approval: { enum: ["read", "write", "exec"] },
          inputSchema: { type: "object", required: ["type"], properties: { type: { const: "object" } } },
        },
      },
    },
  },
});

export async function containedPath(root: string, path: string): Promise<string> {
  if (isAbsolute(path)) throw new Error(`Expected a relative resource path: ${path}`);
  const target = await realpath(resolve(root, path));
  const rel = relative(root, target);
  if (!rel || rel === ".." || rel.startsWith(`..${sep}`) || isAbsolute(rel)) {
    throw new Error(`Resource ${path} escapes its root ${root}`);
  }
  return target;
}

async function readJson<T>(path: string, validate: ValidateFunction<T>, onRead?: (text: string) => void): Promise<T> {
  try {
    const text = await readFile(path, "utf8");
    const data: unknown = JSON.parse(text);
    if (!validate(data)) throw new Error(validators.errorsText(validate.errors));
    onRead?.(text);
    return data;
  } catch (cause) {
    throw new Error(`Invalid JSON resource ${path}`, { cause });
  }
}

type CheckedTool = {
  spec: ToolManifest;
  validate: ValidateFunction<Record<string, unknown>>;
};
type CheckedPack = { id: string; entry: string; tools: CheckedTool[]; digest?: string };

function adapt({ spec, validate }: CheckedTool, handler: ToolHandler, assertSession?: () => void): Tool {
  return {
    name: spec.name,
    label: spec.name,
    description: spec.description,
    approval: spec.approval,
    parameters: spec.inputSchema,
    loadMode: "essential",
    async execute(id, input, signal) {
      assertSession?.();
      if (!validate(input)) throw new Error(`${spec.name}: ${validators.errorsText(validate.errors)}`);
      const details = await handler(input, { id, signal });
      const text = JSON.stringify(details);
      if (text === undefined) throw new Error(`${spec.name} did not return a JSON value`);
      return { content: [{ type: "text", text }], details };
    },
  };
}

export interface Composition {
  profile: string;
  name: string;
  root: string;
  skills: { path: string; digest?: string }[];
  packs: { id: string; version?: string; tools: string[]; digest?: string }[];
  profileDigest?: string;
  capabilities?: { path: string; digest: string }[];
  plugins?: string[];
  mcpServers?: string[];
  mechanisms?: string[];
  workflows?: { id: string; version: string; digest: string; toolName: string }[];
}

export function digest(text: string): string {
  return createHash("sha256").update(text).digest("hex");
}

// Hash the selected pack directory as a unit, including local imports and data.
export async function packDigest(dir: string): Promise<string> {
  const hash = createHash("sha256");
  async function visit(path: string): Promise<void> {
    const entries = await readdir(path, { withFileTypes: true });
    for (const entry of entries.sort((a, b) => a.name < b.name ? -1 : a.name > b.name ? 1 : 0)) {
      if (entry.name === ".git" || entry.name === "node_modules") continue;
      const child = resolve(path, entry.name);
      if (entry.isDirectory()) await visit(child);
      else if (entry.isFile()) {
        const bytes = await readFile(child);
        hash.update(JSON.stringify([relative(dir, child).split(sep).join("/"), bytes.length])).update(bytes);
      } else throw new Error(`Unsupported pack resource ${child}. Use a regular file inside the pack directory.`);
    }
  }
  await visit(dir);
  return hash.digest("hex");
}

const importedDigests = new Map<string, string>();

export async function importPinned(path: string, fingerprint: string | undefined) {
  const prior = importedDigests.get(path);
  if (prior !== undefined && prior !== fingerprint) throw new Error(`Module changed in this process: ${path}. Restart the host.`);
  if (fingerprint !== undefined) importedDigests.set(path, fingerprint);
  return import(pathToFileURL(path).href);
}

async function checkPack(root: string, id: string, release: string | undefined, fingerprint: boolean): Promise<CheckedPack> {
  const dir = await containedPath(root, id);
  const revision = release === undefined ? dir : await containedPath(dir, release);
  const manifest = await readJson(await containedPath(revision, "manifest.json"), manifestSchema);
  if (manifest.id !== id) throw new Error(`Pack ${id} declares id ${manifest.id}`);
  const entry = await containedPath(revision, manifest.entry);
  if (!/\.(?:ts|mts|js|mjs)$/.test(entry)) throw new Error(`Pack ${id} entry must be a TS or JS module: ${entry}`);
  const names = new Set<string>();
  const tools = manifest.tools.map(spec => {
    if (names.has(spec.name)) throw new Error(`Duplicate tool name "${spec.name}" in project pack ${id}`);
    names.add(spec.name);
    try {
      return { spec, validate: validators.compile<Record<string, unknown>>(spec.inputSchema) };
    } catch (cause) {
      throw new Error(`Pack ${id}, tool ${spec.name}: invalid inputSchema`, { cause });
    }
  });
  return { id, entry, tools, digest: fingerprint ? await packDigest(revision) : undefined };
}

async function instantiatePack(pack: CheckedPack, context: ToolContext, assertSession?: () => void, internal = false) {
  try {
    const module: {
      createTools?: CreateTools;
      createRecoveryHandlers?: CreateRecoveryHandlers;
    } = await importPinned(pack.entry, pack.digest);
    if (typeof module.createTools !== "function") throw new Error("missing createTools export");
    const handlers = module.createTools({ ...context });
    if (!handlers || typeof handlers !== "object" || Array.isArray(handlers)) {
      throw new Error("createTools must return a handler object");
    }
    const tools = pack.tools.map(tool => {
      const name = tool.spec.name;
      if (!Object.hasOwn(handlers, name) || typeof handlers[name] !== "function") {
        throw new Error(`missing handler for ${name}`);
      }
      return adapt(tool, handlers[name], assertSession);
    });
    const declared = new Map(pack.tools.map(tool => [tool.spec.name, tool]));
    for (const name of Object.keys(handlers)) {
      if (!declared.has(name)) throw new Error(`undeclared handler ${name}`);
    }
    const recover = new Map<string, ToolRecoveryHandler>();
    if (internal && module.createRecoveryHandlers !== undefined) {
      const recovery = module.createRecoveryHandlers({ ...context });
      for (const [name, handler] of Object.entries(recovery)) {
        const tool = declared.get(name);
        if (!tool || tool.spec.approval !== "write" || typeof handler !== "function") {
          throw new Error(`invalid recovery handler for ${name}`);
        }
        recover.set(name, (input, call) => {
          assertSession?.();
          if (!tool.validate(input)) throw new Error(`${name}: ${validators.errorsText(tool.validate.errors)}`);
          return handler(input, call);
        });
      }
    }
    return { tools, recover };
  } catch (cause) {
    throw new Error(`Unable to instantiate pack ${pack.id}`, { cause });
  }
}

export interface InstantiatedPack {
  tools: Tool[];
  recover: ReadonlyMap<string, ToolRecoveryHandler>;
}

export interface PreparedToolPack {
  digest: string;
  instantiate(): Promise<InstantiatedPack>;
}

export async function prepareToolPack(
  root: string, id: string, release: string, context: ToolContext, assertSession: () => void,
): Promise<PreparedToolPack> {
  if (!/^[a-z0-9][a-z0-9-]*$/.test(id) || !/^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(release)) {
    throw new Error(`Invalid pack reference ${id}@${release}`);
  }
  const pack = await checkPack(await realpath(root), id, release, true);
  if (!pack.digest) throw new Error(`Pack revision unavailable: ${id}@${release}`);
  return { digest: pack.digest, instantiate: () => instantiatePack(pack, context, assertSession, true) };
}

// Resolve and validate every selected resource before importing any executable pack.
export async function assembleResources(
  profilePath: string,
  packageRoot: string | undefined,
  context: ToolContext,
  options?: {
    fingerprint?: boolean;
    assertSession?: () => void;
    saved?: { definition: SessionProfile; composition: Composition };
  },
) {
  const profileFile = options?.saved?.composition.profile ?? await realpath(profilePath).catch(cause => {
    throw new Error(`Cannot open profile ${resolve(profilePath)}. Select a file with --profile.`, { cause });
  });
  let profileDigest = options?.saved?.composition.profileDigest;
  const profile = options?.saved?.definition ??
    await readJson(profileFile, profileSchema, text => { profileDigest = digest(text); });
  const fingerprint = options?.fingerprint === true || options?.saved !== undefined;
  const configuredRoot = options?.saved?.composition.root ?? resolve(packageRoot ?? resolve(dirname(profileFile), "tools"));
  const root = profile.packages.length ? await realpath(configuredRoot) : configuredRoot;
  const composition: Composition = { profile: profileFile, root, name: profile.name, skills: [], packs: [], profileDigest };
  const systemPrompt = [profile.systemPrompt];
  for (const path of profile.skills) {
    const skill = await containedPath(dirname(profileFile), path);
    const text = await readFile(skill, "utf8");
    systemPrompt.push(`Skill: ${path}\n${text}`);
    composition.skills.push({ path, digest: fingerprint ? digest(text) : undefined });
  }

  const names = new Map<string, string>();
  const packs: CheckedPack[] = [];
  for (const selection of profile.packages) {
    const { id, version } = typeof selection === "string" ? { id: selection, version: undefined } : selection;
    const pack = await checkPack(root, id, version, true);
    for (const { spec } of pack.tools) {
      const previous = names.get(spec.name);
      if (previous !== undefined) {
        throw new Error(`Duplicate tool name "${spec.name}": project pack ${previous} and project pack ${id}`);
      }
      names.set(spec.name, id);
    }
    packs.push(pack);
    composition.packs.push({ id, version, tools: pack.tools.map(tool => tool.spec.name), digest: fingerprint ? pack.digest : undefined });
  }
  const saved = options?.saved?.composition;
  if (saved && (root !== saved.root || JSON.stringify(composition.skills) !== JSON.stringify(saved.skills) ||
      JSON.stringify(composition.packs) !== JSON.stringify(saved.packs))) {
    throw new Error(`Selected skill or tool pack revision changed for ${profileFile}. Restore the original resources to resume, or start a new session.`);
  }
  const customTools: Tool[] = [];
  for (const pack of packs) {
    customTools.push(...(await instantiatePack(pack, context, options?.assertSession)).tools);
  }
  return { name: profile.name, systemPrompt, customTools, composition, definition: profile, workflows: profile.workflows ?? [] };
}
