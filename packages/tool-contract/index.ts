export type JsonValue = null | boolean | number | string | JsonValue[] | { [key: string]: JsonValue };

export type Approval = "read" | "write" | "exec";
export type ObjectInputSchema = { type: "object"; [keyword: string]: JsonValue };

export interface ToolManifest {
  name: string;
  description: string;
  approval: Approval;
  inputSchema: ObjectInputSchema;
}

export interface PackManifest {
  contractVersion: 1;
  id: string;
  entry: string;
  tools: ToolManifest[];
}

export interface Profile {
  name: string;
  systemPrompt: string;
  skills: string[];
  packages: (string | { id: string; version: string })[];
}

export interface ToolContext {
  cwd: string;
  sessionId: string;
}

export interface ToolCall {
  id: string;
  signal?: AbortSignal;
}

export type ToolHandler = (input: Record<string, unknown>, call: ToolCall) => JsonValue | Promise<JsonValue>;
export type CreateTools = (context: ToolContext) => Record<string, ToolHandler>;

export type ToolRecoveryHandler = (input: Record<string, unknown>, call: ToolCall) =>
  { found: true; result: JsonValue } | { found: false } |
  Promise<{ found: true; result: JsonValue } | { found: false }>;

export type CreateRecoveryHandlers = (context: ToolContext) => Record<string, ToolRecoveryHandler>;
