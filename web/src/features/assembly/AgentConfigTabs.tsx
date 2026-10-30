import { useNavigate } from 'react-router-dom';

const TABS = [
  { key: 'codex', label: 'Codex', path: '/agent-config/codex' },
  { key: 'omp', label: 'OMP', path: '/agent-config/omp' },
] as const;

/** Agent 配置的两个列表共用一条 tab 栏（列表页自己渲染，避免标题重复）。 */
export function AgentConfigTabs({ active }: { active: (typeof TABS)[number]['key'] }) {
  const go = useNavigate();
  return (
    <nav className="config-tabs" aria-label="Agent 配置">
      {TABS.map((tab) => (
        <button
          key={tab.key}
          type="button"
          className={`config-tab${tab.key === active ? ' active' : ''}`}
          aria-current={tab.key === active ? 'page' : undefined}
          onClick={() => {
            if (tab.key !== active) go(tab.path);
          }}
        >
          {tab.label}
        </button>
      ))}
    </nav>
  );
}

export const AGENT_CONFIG_PATHS = {
  codexList: '/agent-config/codex',
  codexNew: '/agent-config/codex/new',
  codexProfile: (id: string) => `/agent-config/codex/${encodeURIComponent(id)}`,
  ompList: '/agent-config/omp',
  ompNew: '/agent-config/omp/new',
  ompConfig: (id: string) => `/agent-config/omp/${encodeURIComponent(id)}`,
} as const;
