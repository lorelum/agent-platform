import type { JsonValue } from "../tool-contract";

export type { JsonValue } from "../tool-contract";
export type JsonObject = Record<string, JsonValue>;

export interface WorkflowRef {
  id: string;
  version: string;
  digest: string;
}

export type WorkflowEvent =
  | { type: "start" | "continue" }
  | { type: "write-completed"; proposalId: string; result: JsonValue };

export interface WorkflowContext {
  read(tool: string, input: JsonObject): Promise<JsonValue>;
}

export type WorkflowStep =
  | { type: "waiting"; checkpoint: JsonValue; reason: string }
  | { type: "write"; checkpoint: JsonValue; tool: string; input: JsonObject }
  | { type: "succeeded"; result: JsonValue }
  | { type: "failed"; reason: string };

export type AdvanceWorkflow = (
  input: JsonObject, checkpoint: JsonValue, event: WorkflowEvent, ctx: WorkflowContext,
) => WorkflowStep | Promise<WorkflowStep>;

export interface BoundWorkflowTool {
  approval: "read" | "write";
  validate?(input: JsonObject): void;
  authorize?(input: JsonObject): boolean | Promise<boolean>;
  invoke(input: JsonObject, call: { id: string }): JsonValue | Promise<JsonValue>;
  // This operation is read-only. Use the stable call ID to identify this exact write.
  recover?(input: JsonObject, call: { id: string }):
    | { found: true; result: JsonValue } | { found: false }
    | Promise<{ found: true; result: JsonValue } | { found: false }>;
}

export interface BoundWorkflow {
  ref: WorkflowRef;
  validateInput?(input: JsonObject): void;
  advance: AdvanceWorkflow;
  tools: Readonly<Record<string, BoundWorkflowTool>>;
}
