import { z } from 'zod';

export const definitionRef = z.object({
  configId: z.string().regex(/^[a-z0-9][a-z0-9-]*$/),
  revision: z.number().int().positive(),
});

export const definitionSummary = definitionRef.extend({
  name: z.string().min(1),
  model: z.string().regex(/^[^/\s]+\/\S+$/),
});
export type DefinitionSummary = z.infer<typeof definitionSummary>;

export const permissionMode = z.enum(['always-ask', 'write', 'yolo']);
export const thinkingLevel = z.enum(['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max', 'auto']);

export const capabilityId = z.string().regex(/^[a-z][a-z0-9_-]*$/);
const selection = z.array(z.string().min(1)).min(1);

export const agentDefinition = definitionSummary.omit({ configId: true }).extend({
  schemaVersion: z.literal(1),
  id: definitionRef.shape.configId,
  description: z.string().optional(),
  thinkingLevel: thinkingLevel.optional(),
  permissionMode: permissionMode.optional(),
  contextWindow: z.number().int().positive().optional(),
  instructions: z.string().min(1),
  skills: z.array(z.string().min(1)).default([]),
  tools: z.array(z.enum(['read', 'write', 'edit', 'bash'])),
  customTools: z.array(capabilityId).optional(),
  mcp: z.record(capabilityId, selection).optional(),
}).strict();

export type AgentDefinition = z.infer<typeof agentDefinition>;
