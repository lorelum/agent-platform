import { useState } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { ErrorBanner, Icon, Loading } from '../../shared/ui';
import { getSession } from '../../shared/auth';
import { canDeleteProfile, profileList, profileRoute, revisionLabel, type Profile } from './api';
import { Capabilities } from './Capabilities';
import { DeleteProfileDialog } from './DeleteProfileDialog';
import './custom-agents.css';

export default function Catalog() {
  const [params, setParams] = useSearchParams();
  const official = params.get('source') === 'official';
  const [search, setSearch] = useState('');
  const [railOpen, setRailOpen] = useState(true);
  const [deleting, setDeleting] = useState<Pick<Profile, 'id' | 'name'> | null>(null);
  const list = useQuery(profileList(official ? 'official' : 'all'));
  const session = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
  const needle = search.trim().toLowerCase();
  const profiles = needle ? list.data?.filter(p => `${p.name} ${p.id} ${p.model}`.toLowerCase().includes(needle)) : list.data;

  return <div className="page ca-catalog">
    <header className="page-head">
      <h2>自定义 Agent</h2>
      <div className="row"><button type="button" className="btn btn-ghost" aria-label={railOpen ? '收起 Custom 资源' : '展开 Custom 资源'}
        title={railOpen ? '收起 Custom 资源' : '展开 Custom 资源'} aria-expanded={railOpen} aria-controls="agent-resource-rail" onClick={() => setRailOpen(open => !open)}>
        <Icon name="sidebar-right" size={18} weight={railOpen ? 'duotone' : 'regular'} /></button>
        <Link className="btn btn-primary" to="/custom-agents/new"><Icon name="plus" size={15} />新建配置</Link></div>
    </header>
    <div className={`ca-workspace${railOpen ? ' with-rail' : ''}`}><div className="ca-library">
    <div className="section-head ca-filterbar">
      <nav className="segmented-control" aria-label="配置来源">
        <button type="button" aria-pressed={!official} onClick={() => setParams({})}>全部</button>
        <button type="button" aria-pressed={official} onClick={() => setParams({ source: 'official' })}>官方</button>
      </nav>
      <label className="ca-search"><Icon name="search" size={16} />
        <input type="search" aria-label="搜索自定义 Agent" placeholder="搜索配置" value={search} onChange={e => setSearch(e.target.value)} />
      </label>
    </div>
    <div className="ca-list-scroll" role="region" aria-label="自定义 Agent 列表" tabIndex={0}>
    <ErrorBanner error={list.error ?? session.error} />
    {list.isError && <button className="btn ca-retry" onClick={() => void list.refetch()}>重新读取</button>}
    {list.isPending ? <Loading label="正在读取配置…" /> : profiles?.length ? (
      <ul className="ca-profiles" aria-label="配置列表">{profiles.map(p => (
        <li className="ca-profile ca-interactive-row" key={p.id}>
          <Link to={profileRoute(p.id)} className="ca-profile-identity">
            <span className={`ca-profile-mark ca-source-${p.source}`}><Icon name={p.source === 'official' ? 'official-agent' : p.source === 'legacy' ? 'package' : 'agent'} size={22} weight="duotone" /></span>
            <span className="ca-name-group"><strong>{p.name}</strong><span className="ca-code">{p.model}</span></span>
          </Link>
          <div className="ca-byline"><span>{p.source === 'official' ? '官方' : session.data?.username ?? '个人'}</span>
            <span>{p.source === 'legacy' ? '旧版 · ' : ''}{revisionLabel(p)}</span></div>
          <div className="row">
            <Link to={`${profileRoute(p.id)}?tab=workers`} className="ca-worker-link" aria-label={`${p.name} 的使用环境：${p.workerCount} 台`}>
              <Icon name="server" size={15} /><span>{p.workerCount} 台环境</span><Icon name="arrow-right" size={13} className="ca-reveal" />
            </Link>
            {canDeleteProfile(p) && <button type="button" className="btn btn-ghost btn-small ca-profile-delete" aria-label={`删除 ${p.name}`}
              title="删除配置" onClick={() => setDeleting(p)}><Icon name="trash" size={15} /></button>}
          </div>
        </li>
      ))}</ul>
    ) : list.isSuccess && <div className="ca-empty">{needle ? <>无匹配配置 <button className="btn btn-small btn-ghost" onClick={() => setSearch('')}>清空搜索</button></> : '暂无配置'}</div>}
    </div></div><aside id="agent-resource-rail" inert={!railOpen} aria-hidden={!railOpen} className="ca-rail">
      <div className="ca-rail-inner"><Capabilities /></div>
    </aside></div>
    {deleting && <DeleteProfileDialog profile={deleting} onDismiss={() => setDeleting(null)} onDeleted={() => setDeleting(null)} />}
  </div>;
}
