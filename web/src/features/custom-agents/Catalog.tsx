import { useState, type CSSProperties } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { ErrorBanner } from '@/components/Feedback';
import { SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading, PageHeader, PageShell } from '@/components/Layout';
import { getSession } from '@/api/auth';
import { canDeleteProfile, profileList, profileRoute, revisionLabel, type Profile } from './api';
import { Capabilities } from './Capabilities';
import { DeleteProfileDialog } from './DeleteProfileDialog';

export default function Catalog() {
  const [params, setParams] = useSearchParams();
  const official = params.get('source') === 'official';
  const [search, setSearch] = useState('');
  const [railOpen, setRailOpen] = useState(false);
  const [deleting, setDeleting] = useState<Pick<Profile, 'id' | 'name'> | null>(null);
  const list = useQuery(profileList(official ? 'official' : 'all'));
  const session = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
  const needle = search.trim().toLowerCase();
  const profiles = needle ? list.data?.filter((p) => `${p.name} ${p.id} ${p.model}`.toLowerCase().includes(needle)) : list.data;

  return (
    <PageShell>
      <PageHeader
        title="自定义 Agent"
        subtitle="将固定模型、系统指令与工具能力打包为专职助手，可分配到常驻环境按需或定时执行。"
        actions={
          <>
            <button
              type="button"
              className="btn"
              aria-expanded={railOpen}
              aria-controls="ca-capabilities-rail"
              onClick={() => setRailOpen((open) => !open)}
            >
              <Icon name={railOpen ? 'sidebar-right' : 'layers'} size={15} />
              {railOpen ? '收起可用能力' : '可用能力'}
            </button>
            {list.data?.length || official ? (
              <Link className="btn btn-primary" to="/custom-agents/new">
                <Icon name="plus" size={15} />新建配置
              </Link>
            ) : null}
          </>
        }
      />
      <div className="ca-catalog-layout" data-rail={railOpen ? 'open' : 'closed'}>
        <div className="stack" style={{ minWidth: 0 }}>
          <div className="page-toolbar">
            <nav className="segmented-control" aria-label="配置来源">
              <button type="button" className={!official ? 'active' : undefined} aria-pressed={!official} onClick={() => setParams({})}>
                全部
              </button>
              <button type="button" className={official ? 'active' : undefined} aria-pressed={official} onClick={() => setParams({ source: 'official' })}>
                官方
              </button>
            </nav>
            <SearchInput value={search} onChange={setSearch} placeholder="搜索配置" ariaLabel="搜索自定义 Agent" />
          </div>
          <div className="stack" role="region" aria-label="自定义 Agent 列表" tabIndex={0}>
            <ErrorBanner error={list.error ?? session.error} />
            {list.isError ? (
              <div>
                <button type="button" className="btn" onClick={() => void list.refetch()}>重新读取</button>
              </div>
            ) : null}
            {list.isPending ? (
              <Loading label="正在读取配置…" />
            ) : profiles?.length ? (
              <ul className="stack-sm" style={{ listStyle: 'none', padding: 0 }} aria-label="配置列表">
                {profiles.map((p) => {
                  const tone = p.source === 'official' ? 'var(--tone-1)' : p.source === 'legacy' ? 'var(--tone-6)' : 'var(--tone-2)';
                  return (
                    <li className="agent-list-row" key={p.id}>
                      <Link to={profileRoute(p.id)} className="row" style={{ flex: 1, minWidth: 0, gap: 12, flexWrap: 'nowrap' }}>
                        <span className="skill-icon-badge" style={{ '--skill-tone': tone } as CSSProperties}>
                          <Icon name={p.source === 'official' ? 'official-agent' : p.source === 'legacy' ? 'package' : 'agent'} size={18} weight="duotone" />
                        </span>
                        <span className="stack-sm" style={{ gap: 2, minWidth: 0 }}>
                          <strong style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{p.name}</strong>
                          <span className="muted small mono" style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{p.model}</span>
                        </span>
                      </Link>
                      <div className="agent-list-meta">
                        <span className="chip agent-list-meta-source">{p.source === 'official' ? '官方' : session.data?.username ?? '个人'}</span>
                        <span className="muted small mono agent-list-meta-rev">{p.source === 'legacy' ? '旧版 · ' : ''}{revisionLabel(p)}</span>
                        <span className="muted small row agent-list-meta-workers" style={{ gap: 4, flexWrap: 'nowrap' }}>
                          <Icon name="server" size={14} />{p.workerCount} 台环境
                        </span>
                        <span className="agent-list-action-slot">
                          {canDeleteProfile(p) ? (
                            <button
                              type="button"
                              className="btn btn-danger-ghost btn-icon-only btn-small agent-list-delete"
                              aria-label={`删除 ${p.name}`}
                              title="删除配置"
                              onClick={() => setDeleting(p)}
                            >
                              <Icon name="trash" size={15} />
                            </button>
                          ) : null}
                        </span>
                      </div>
                    </li>
                  );
                })}
              </ul>
            ) : list.isSuccess ? (
              <EmptyState icon={needle ? 'search' : 'agent'}>
                <h3>{needle ? '无匹配配置' : official ? '暂无官方预设' : '暂无配置'}</h3>
                {!needle ? (
                  <p>
                    {official
                      ? '当前尚未发布官方预设配置，你可以切换查看全部配置或自行新建个人配置。'
                      : '将模型、系统指令和工具组合为专职助手，可分配到常驻环境中按需或定时执行。'}
                  </p>
                ) : null}
                {needle ? (
                  <button type="button" className="btn btn-small" onClick={() => setSearch('')}>清空搜索</button>
                ) : official ? (
                  <button type="button" className="btn btn-small" onClick={() => setParams({})}>查看全部配置</button>
                ) : (
                  <Link className="btn btn-primary" to="/custom-agents/new">
                    <Icon name="plus" size={14} />新建配置
                  </Link>
                )}
              </EmptyState>
            ) : null}
          </div>
        </div>
        <aside
          id="ca-capabilities-rail"
          className="ca-catalog-rail"
          aria-hidden={!railOpen}
        >
          <div className="ca-catalog-rail-inner">
            <Capabilities />
          </div>
        </aside>
      </div>
      {deleting ? <DeleteProfileDialog profile={deleting} onDismiss={() => setDeleting(null)} onDeleted={() => setDeleting(null)} /> : null}
    </PageShell>
  );
}
