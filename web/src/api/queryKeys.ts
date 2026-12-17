import type { GatewayProtocol } from './client';

/**
 * Centralized TanStack Query key registry so invalidations and cache lookups
 * stay aligned across features and the global Activity Center.
 */
export const queryKeys = {
  session: () => ['session'] as const,

  environments: {
    all: () => ['environments'] as const,
    injectionTargets: () => ['containers', 'injection-targets'] as const,
    detail: (id: string) => ['environment', id] as const,
    logs: (id: string, tail: number | null) => ['environment-logs', id, tail] as const,
    runtimeUpdate: (id: string) => ['resident-observation', id] as const,
    connection: (id: string) => ['connection-info', id] as const,
  },

  resources: {
    workerSkills: (workerId: string) => ['worker-skill-inventory', workerId] as const,
    workerInstructions: (workerId: string) => ['worker-instructions', workerId] as const,
    workerMcp: (workerId: string) => ['worker-mcp', workerId] as const,
    workerMcpNative: (workerId: string) => ['worker-mcp-native', workerId] as const,
  },

  agentConfig: {
    catalogProfiles: (framework = 'codex') => ['catalog', 'profiles', framework] as const,
    catalogActivation: (workerId: string, operationId?: string) =>
      operationId !== undefined
        ? (['catalog-activation', workerId, operationId] as const)
        : (['catalog-activation', workerId] as const),
    ompConfigs: () => ['omp', 'configs'] as const,
    ompApply: (workerId: string, operationId?: string) =>
      operationId !== undefined
        ? (['omp-apply', workerId, operationId] as const)
        : (['omp-apply', workerId] as const),
    providedBindings: (protocol: GatewayProtocol) => ['provided', 'bindings', protocol] as const,
  },

  gateway: {
    overview: () => ['gateway', 'overview'] as const,
    config: (protocol?: GatewayProtocol) =>
      protocol ? (['gateway', 'protocol-config', protocol] as const) : (['gateway', 'protocol-config'] as const),
    upstreams: (protocol?: GatewayProtocol) =>
      protocol ? (['gateway', 'upstreams', protocol] as const) : (['gateway', 'upstreams'] as const),
  },

  runtimeAssets: {
    resident: () => ['resident-candidate'] as const,
    residentAgents: () => ['resident-agents'] as const,
    executions: () => ['execution-environments'] as const,
  },
} as const;
