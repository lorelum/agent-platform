import { defineRpc } from '@getpaseo/plugin';
import { z } from 'zod';
import { definitionSummary } from './agent-definition.ts';

export const providerId = 'ap-omp';

export const listDefinitions = defineRpc({
  name: 'definitions.list',
  input: z.object({}),
  output: z.array(definitionSummary),
});
