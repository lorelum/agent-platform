import type { IconName } from '@/components/Icon';
import type { Catalog } from './api';

export type Capability = Catalog['capabilities'][number];
type Kind = Capability['kind'];
export const capabilityKinds: { kind: Kind; label: string; icon: IconName }[] = [
  { kind: 'skill', label: 'Skill', icon: 'skill' },
  { kind: 'tool', label: '自定义工具', icon: 'tool' },
  { kind: 'mcp', label: 'MCP', icon: 'mcp' },
  { kind: 'nativeTool', label: '原生工具', icon: 'terminal' },
];
