import { createHash } from "node:crypto";
import { readFile } from "node:fs/promises";
import { dirname, join } from "node:path";
import Ajv from "ajv";
import type { Settings, Tool } from "@oh-my-pi/pi-coding-agent";
import {
  approvalRestrictions, resolveApproval, resolveApprovalFromContext,
} from "@oh-my-pi/pi-coding-agent/tools/approval";
import type { ObjectInputSchema, ToolContext } from "../../../../packages/tool-contract";
import type {
  AdvanceWorkflow, BoundWorkflow, BoundWorkflowTool, JsonObject, WorkflowRef,
} from "../../../../packages/workflow-contract";
import {
  containedPath, importPinned, packDigest, prepareToolPack, type InstantiatedPack, type PreparedToolPack,
} from "../resources";

export interface WorkflowSelection {
  id: string;
  version: string;
}

export interface WorkflowEntry extends WorkflowRef {
  toolName: string;
}

interface WorkflowManifest extends WorkflowSelection {
  contractVersion: 1;
  entry: string;
  toolName: string;
  description: string;
  inputSchema: ObjectInputSchema;
  tools: { pack: string; version: string; name: string }[];
}

const schemas = new Ajv({ allowUnionTypes: true, addUsedSchema: false, ownProperties: true });
const id = { type: "string", pattern: "^[a-z0-9][a-z0-9-]*$" };
const version = { type: "string", pattern: "^(?:0|[1-9][0-9]*)\\.(?:0|[1-9][0-9]*)\\.(?:0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\\.[0-9A-Za-z-]+)*)?(?:\\+[0-9A-Za-z-]+(?:\\.[0-9A-Za-z-]+)*)?$" };
const toolName = { type: "string", pattern: "^[A-Za-z0-9_-]{1,64}$" };
const nonempty = { type: "string", minLength: 1 };
const validateSelection = schemas.compile<WorkflowSelection>({
  type: "object", required: ["id", "version"], properties: { id, version },
});
const validateManifest = schemas.compile<WorkflowManifest>({
  type: "object", additionalProperties: false,
  required: ["contractVersion", "id", "version", "entry", "toolName", "description", "inputSchema", "tools"],
  properties: {
    contractVersion: { const: 1 }, id, version, entry: nonempty, toolName, description: nonempty,
    inputSchema: { type: "object", required: ["type"], properties: { type: { const: "object" } } },
    tools: {
      type: "array",
      items: {
        type: "object", additionalProperties: false, required: ["pack", "version", "name"],
        properties: { pack: id, version, name: toolName },
      },
    },
  },
});

export interface LoaderOptions {
  profilePath: string;
  root: string;
  context: ToolContext;
  settings: Settings;
  assertSession: () => void;
  allowWrites: () => boolean;
}

function policy(tool: Pick<Tool, "name" | "approval">, input: JsonObject, { settings, context }: LoaderOptions) {
  const { approvalMode, userPolicies } = resolveApprovalFromContext({ settings });
  return resolveApproval(tool, input, approvalMode, userPolicies, undefined, approvalRestrictions(settings, context.cwd)).policy;
}

export async function loadWorkflow(options: LoaderOptions, selection: WorkflowSelection, expectedDigest?: string) {
  options.assertSession();
  if (!validateSelection(selection)) throw new Error(`Invalid workflow reference: ${schemas.errorsText(validateSelection.errors)}`);
  const { id, version } = selection;
  const name = `${id}@${version}`;
  try {
    const dir = await containedPath(dirname(options.profilePath), join("workflows", id, version));
    const manifestPath = await containedPath(dir, "manifest.json");
    const manifest: unknown = JSON.parse(await readFile(manifestPath, "utf8"));
    if (!validateManifest(manifest)) throw new Error(schemas.errorsText(validateManifest.errors));
    if (manifest.id !== id || manifest.version !== version) {
      throw new Error(`Manifest declares ${manifest.id}@${manifest.version}`);
    }
    const path = await containedPath(dir, manifest.entry);
    if (!/\.(?:ts|mts|js|mjs)$/.test(path)) throw new Error("Entry must be a TS or JS module");
    const validate = schemas.compile<JsonObject>(manifest.inputSchema);
    const validateInput = (input: JsonObject) => {
      if (!validate(input)) throw new Error(`${manifest.toolName}: ${schemas.errorsText(validate.errors)}`);
    };

    const checked = new Map<string, PreparedToolPack>();
    for (const dep of manifest.tools) {
      const key = `${dep.pack}@${dep.version}`;
      if (!checked.has(key)) {
        checked.set(key, await prepareToolPack(options.root, dep.pack, dep.version, options.context, options.assertSession));
      }
    }
    const workflowDigest = await packDigest(dir);
    const digest = createHash("sha256")
      .update(JSON.stringify([workflowDigest, [...checked].map(([key, pack]) => [key, pack.digest]).sort()]))
      .digest("hex");
    if (expectedDigest !== undefined && expectedDigest !== digest) {
      throw new Error(`Content changed for ${name}: expected ${expectedDigest}, found ${digest}. Restore the original package and dependencies.`);
    }
    const dependencies = new Map<string, InstantiatedPack>();
    for (const [key, pack] of checked) dependencies.set(key, await pack.instantiate());
    const tools: Record<string, BoundWorkflowTool> = Object.create(null);
    for (const dep of manifest.tools) {
      if (Object.hasOwn(tools, dep.name)) throw new Error(`Duplicate dependency tool ${dep.name}`);
      const key = `${dep.pack}@${dep.version}`;
      const pack = dependencies.get(key);
      if (!pack) throw new Error(`Dependency ${key} is unavailable`);
      const tool = pack.tools.find(tool => tool.name === dep.name);
      if (!tool) throw new Error(`Dependency ${key} does not declare tool ${dep.name}`);
      const approval = tool.approval;
      if (approval !== "read" && approval !== "write") throw new Error(`Dependency ${key}/${dep.name} must be a read or write tool`);
      const recover = pack.recover.get(dep.name);
      if (approval === "write" && !recover) throw new Error(`Write dependency ${key}/${dep.name} lacks a recovery handler`);
      const validateTool = schemas.compile<JsonObject>(tool.parameters);
      tools[dep.name] = {
        approval,
        validate(input) {
          if (!validateTool(input)) throw new Error(`${key}/${dep.name}: ${schemas.errorsText(validateTool.errors)}`);
        },
        authorize(input) {
          options.assertSession();
          const decision = policy(tool, input, options);
          return approval === "write" ? options.allowWrites() && decision !== "deny" : decision === "allow";
        },
        async invoke(input, call) {
          // Tool adapter validates invocation using the pack's own schema.
          const result = await tool.execute(call.id, input);
          return result.details;
        },
        ...(recover ? {
          async recover(input: JsonObject, call: { id: string }) {
            options.assertSession();
            if (policy({ name: tool.name, approval: "read" }, input, options) !== "allow") {
              throw new Error(`Recovery permission denied for ${key}/${dep.name}`);
            }
            return recover(input, call);
          },
        } : {}),
      };
    }

    const { advance }: { advance?: AdvanceWorkflow } = await importPinned(path, workflowDigest);
    if (typeof advance !== "function") throw new Error("Missing advance export");
    const ref = { id, version, digest };
    const bound: BoundWorkflow = { ref, validateInput, advance, tools };
    return { bound, entry: { ...ref, toolName: manifest.toolName }, manifest };
  } catch (cause) {
    throw new Error(`Cannot load workflow ${name}: ${cause instanceof Error ? cause.message : cause}`, { cause });
  }
}
