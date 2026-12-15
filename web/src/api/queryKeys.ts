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
    skills: () => ['skills'] as const,
    skill: (id: string) => ['skill', id] as const,
    skillTemplates: () => ['skill-templates'] as const,
    workerSkills: (workerId: string) => ['worker-skill-inventory', workerId] as const,

    instructions: () => ['instructions'] as const,
    workerInstructions: (workerId: string) => ['worker-instructions', workerId] as const,

    mcpSources: () => ['mcp-sources'] as const,
    workerMcp: (workerId: string) => ['worker-mcp', workerId] as const,
    workerMcpNative: (workerId: string) => ['worker-mcp-native', workerId] as const,

    plugins: (agent?: string) => (agent ? (['plugin-sources', agent] as const) : (['plugin-sources'] as const)),
    workerPlugins: (workerId: string, agent: string) => ['native-plugins', workerId, agent] as const,

    publicResources: (kind: string) => ['public-resources', kind] as const,
    publicVersion: (id: string) => ['public-version', id] as const,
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

  customAgents: {
    all: () => ['custom-agents'] as const,
    profile: (id: string) => ['custom-agents', 'profile', id] as const,
    versions: (id: string) => ['custom-agents', 'versions', id] as const,
    catalog: (workerId?: string) => ['custom-agents', 'catalog', workerId ?? 'global'] as const,
    run: (id: string) => ['agent-run', id] as const,
  },

  runtimeAssets: {
    resident: () => ['resident-candidate'] as const,
    executions: () => ['execution-environments'] as const,
  },
} as const;
