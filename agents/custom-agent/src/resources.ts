import { createHash } from "node:crypto";
import { readFile, readdir, realpath } from "node:fs/promises";
import { dirname, isAbsolute, relative, resolve, sep } from "node:path";
import { pathToFileURL } from "node:url";
import Ajv, { type ValidateFunction } from "ajv";
import type { Tool } from "@oh-my-pi/pi-coding-agent";
import type {
  CreateTools, JsonValue, PackManifest, Profile, ToolContext, ToolHandler, ToolManifest,
} from "../../../packages/tool-contract";

const validators = new Ajv({ allowUnionTypes: true, addUsedSchema: false, ownProperties: true });
const nonempty = { type: "string", minLength: 1 };
const id = { type: "string", pattern: "^[a-z0-9][a-z0-9-]*$" };
const profileSchema = validators.compile<Profile>({
  type: "object", additionalProperties: false,
  required: ["name", "systemPrompt", "skills", "packages"],
  properties: {
    name: nonempty,
    systemPrompt: { type: "string" },
    skills: { type: "array", items: nonempty },
    packages: { type: "array", items: id, uniqueItems: true },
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

async function containedPath(root: string, path: string): Promise<string> {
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
type CheckedPack = { id: string; entry: string; tools: CheckedTool[] };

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
  packs: { id: string; tools: string[]; digest?: string }[];
  profileDigest?: string;
}

function digest(text: string): string {
  return createHash("sha256").update(text).digest("hex");
}

// Hash the selected pack directory as a unit, including local imports and data.
async function packDigest(dir: string): Promise<string> {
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

// Resolve and validate every selected resource before importing any executable module.
export async function assembleResources(
  profilePath: string,
  packageRoot: string | undefined,
  context: ToolContext,
  options?: { fingerprint?: boolean; assertSession?: () => void },
) {
  const profileFile = await realpath(profilePath).catch(cause => {
    throw new Error(`Cannot open profile ${resolve(profilePath)}. Create it or select a file with --profile.`, { cause });
  });
  let profileDigest: string | undefined;
  const profile = await readJson(profileFile, profileSchema, options?.fingerprint ? text => { profileDigest = digest(text); } : undefined);
  const configuredRoot = resolve(packageRoot ?? resolve(dirname(profileFile), "tools"));
  const root = profile.packages.length ? await realpath(configuredRoot) : configuredRoot;
  const composition: Composition = { profile: profileFile, root, name: profile.name, skills: [], packs: [], profileDigest };
  const systemPrompt = [profile.systemPrompt];
  for (const path of profile.skills) {
    const skill = await containedPath(dirname(profileFile), path);
    const text = await readFile(skill, "utf8");
    systemPrompt.push(`Skill: ${path}\n${text}`);
    composition.skills.push({ path, digest: options?.fingerprint ? digest(text) : undefined });
  }

  const names = new Map<string, string>();
  const packs: CheckedPack[] = [];
  for (const id of profile.packages) {
    const dir = await containedPath(root, id);
    const manifest = await readJson(await containedPath(dir, "manifest.json"), manifestSchema);
    if (manifest.id !== id) throw new Error(`Pack ${id} declares id ${manifest.id}`);
    const entry = await containedPath(dir, manifest.entry);
    if (!/\.(?:ts|mts|js|mjs)$/.test(entry)) throw new Error(`Pack ${id} entry must be a TS or JS module: ${entry}`);
    const tools = manifest.tools.map(spec => {
      const previous = names.get(spec.name);
      if (previous !== undefined) {
        throw new Error(`Duplicate tool name "${spec.name}": project pack ${previous} and project pack ${id}`);
      }
      names.set(spec.name, id);
      try {
        return { spec, validate: validators.compile<Record<string, unknown>>(spec.inputSchema) };
      } catch (cause) {
        throw new Error(`Pack ${id}, tool ${spec.name}: invalid inputSchema`, { cause });
      }
    });
    packs.push({ id, entry, tools });
    composition.packs.push({ id, tools: tools.map(tool => tool.spec.name), digest: options?.fingerprint ? await packDigest(dir) : undefined });
  }

  const customTools: Tool[] = [];
  for (const pack of packs) {
    try {
      // The profile selects an on-disk entry at runtime; there is no static registry.
      const { createTools }: { createTools?: CreateTools } = await import(pathToFileURL(pack.entry).href);
      if (typeof createTools !== "function") throw new Error("missing createTools export");
      const handlers = createTools({ ...context });
      if (!handlers || typeof handlers !== "object" || Array.isArray(handlers)) {
        throw new Error("createTools must return a handler object");
      }
      for (const tool of pack.tools) {
        const name = tool.spec.name;
        if (!Object.hasOwn(handlers, name) || typeof handlers[name] !== "function") {
          throw new Error(`missing handler for ${name}`);
        }
        customTools.push(adapt(tool, handlers[name], options?.assertSession));
      }
      for (const name of Object.keys(handlers)) {
        if (!pack.tools.some(tool => tool.spec.name === name)) throw new Error(`undeclared handler ${name}`);
      }
    } catch (cause) {
      throw new Error(`Unable to instantiate pack ${pack.id}`, { cause });
    }
  }
  return { name: profile.name, systemPrompt, customTools, composition };
}
