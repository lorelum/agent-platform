import { defineRpc } from '@getpaseo/plugin';
import { z } from 'zod';

export const providerId = 'ap-omp';
export const definitionRef = z.object({
  configId: z.string().regex(/^[a-z0-9][a-z0-9-]*$/),
  revision: z.number().int().positive(),
});
export const definitionSummary = definitionRef.extend({
  name: z.string().min(1),
  model: z.string().regex(/^[^/\s]+\/\S+$/),
});
export type DefinitionSummary = z.infer<typeof definitionSummary>;

export const listDefinitions = defineRpc({
  name: 'definitions.list',
  input: z.object({}),
  output: z.array(definitionSummary),
});
