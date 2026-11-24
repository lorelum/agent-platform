import { readFile, realpath } from "node:fs/promises";
import { dirname, isAbsolute, relative, resolve, sep } from "node:path";
import { pathToFileURL } from "node:url";
import Ajv, { type ValidateFunction } from "ajv";
import type { CustomTool } from "@oh-my-pi/pi-coding-agent";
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

async function readJson<T>(path: string, validate: ValidateFunction<T>): Promise<T> {
  try {
    const data: unknown = JSON.parse(await readFile(path, "utf8"));
    if (!validate(data)) throw new Error(validators.errorsText(validate.errors));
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

function adapt({ spec, validate }: CheckedTool, handler: ToolHandler): CustomTool<ToolManifest["inputSchema"], JsonValue> {
  return {
    name: spec.name,
    label: spec.name,
    description: spec.description,
    approval: spec.approval,
    parameters: spec.inputSchema,
    loadMode: "essential",
    async execute(id, input, _onUpdate, _sdkContext, signal) {
      if (!validate(input)) throw new Error(`${spec.name}: ${validators.errorsText(validate.errors)}`);
      const details = await handler(input, { id, signal });
      const text = JSON.stringify(details);
      if (text === undefined) throw new Error(`${spec.name} did not return a JSON value`);
      return { content: [{ type: "text", text }], details };
    },
  };
}

// Resolve and validate every selected resource before importing any executable module.
export async function assembleResources(profilePath: string, packageRoot: string, context: ToolContext) {
  const profileFile = await realpath(profilePath);
  const profile = await readJson(profileFile, profileSchema);
  const root = await realpath(packageRoot);
  const systemPrompt = [profile.systemPrompt];
  for (const path of profile.skills) {
    const skill = await containedPath(dirname(profileFile), path);
    systemPrompt.push(`Skill: ${path}\n${await readFile(skill, "utf8")}`);
  }

  const names = new Set<string>();
  const packs: CheckedPack[] = [];
  for (const id of profile.packages) {
    const dir = await containedPath(root, id);
    const manifest = await readJson(await containedPath(dir, "manifest.json"), manifestSchema);
    if (manifest.id !== id) throw new Error(`Pack ${id} declares id ${manifest.id}`);
    const entry = await containedPath(dir, manifest.entry);
    if (!/\.(?:ts|mts|js|mjs)$/.test(entry)) throw new Error(`Pack ${id} entry must be a TS or JS module: ${entry}`);
    const tools = manifest.tools.map(spec => {
      if (names.has(spec.name)) throw new Error(`Duplicate tool name: ${spec.name}`);
      names.add(spec.name);
      try {
        return { spec, validate: validators.compile<Record<string, unknown>>(spec.inputSchema) };
      } catch (cause) {
        throw new Error(`Pack ${id}, tool ${spec.name}: invalid inputSchema`, { cause });
      }
    });
    packs.push({ id, entry, tools });
  }

  const customTools: CustomTool[] = [];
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
        customTools.push(adapt(tool, handlers[name]));
      }
      for (const name of Object.keys(handlers)) {
        if (!pack.tools.some(tool => tool.spec.name === name)) throw new Error(`undeclared handler ${name}`);
      }
    } catch (cause) {
      throw new Error(`Unable to instantiate pack ${pack.id}`, { cause });
    }
  }
  return { name: profile.name, systemPrompt, customTools, toolNames: [...names] };
}
