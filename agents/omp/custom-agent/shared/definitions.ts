import { defineRpc } from '@getpaseo/plugin';
import { z } from 'zod';
import { definitionRef, definitionSummary } from './agent-definition.ts';

export const providerId = 'ap-omp';

export const listDefinitions = defineRpc({
  name: 'definitions.list',
  input: z.object({ workspaceId: z.string().min(1).optional() }),
  output: z.object({
    definitions: z.array(definitionSummary),
    unavailable: z.array(definitionRef.extend({ message: z.string() })),
  }),
});

export type DefinitionList = z.infer<typeof listDefinitions.output>;
