import type { ProviderCommand, ProviderConfigChanges, ProviderConfigState, ProviderTimelineItem, ProviderUsage } from '@getpaseo/plugin/server/provider';
import type { LoadedDefinition } from './definitions.ts';

export const sessionCommands = [
  { name: 'compact', description: '压缩当前会话的上下文', argumentHint: '[压缩要求]' },
  { name: 'assembly', description: '查看当前会话的 Skill、自定义工具和 MCP' },
] as const satisfies readonly ProviderCommand[];

export type RunnerInput =
  | { type: 'open'; content: LoadedDefinition; cwd: string; key: string; resume: boolean; mode?: string; thinking?: string }
  | { type: 'prompt'; text: string; turnId: string }
  | { type: 'command'; name: (typeof sessionCommands)[number]['name']; args: string; turnId: string }
  | { type: 'interrupt'; requestId: string }
  | { type: 'configure'; requestId: string; changes: ProviderConfigChanges }
  | { type: 'permission'; id: string; allow: boolean };

export type RunnerOutput =
  | { type: 'ready'; history: ProviderTimelineItem[]; config: ProviderConfigState }
  | { type: 'configured'; requestId: string; config?: ProviderConfigState; message?: string }
  | { type: 'usage'; turnId?: string; usage: ProviderUsage }
  | { type: 'permission'; id: string; detail: string }
  | { type: 'permission-resolved'; id: string }
  | { type: 'open-failed'; message: string }
  | { type: 'item'; item: ProviderTimelineItem }
  | { type: 'end'; turnId: string; state: 'completed' | 'canceled' | 'failed'; message?: string }
  | { type: 'interrupted'; requestId: string; message?: string };
