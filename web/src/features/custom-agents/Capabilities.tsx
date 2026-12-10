import { useQuery } from '@tanstack/react-query';
import { ErrorBanner, Icon, Loading, type IconName } from '../../shared/ui';
import { catalog, type Catalog } from './api';
import './custom-agents.css';

type Capability = Catalog['capabilities'][number];
const kinds: { kind: Capability['kind']; label: string; icon: IconName }[] = [
  { kind: 'nativeTool', label: '原生工具', icon: 'tool' },
  { kind: 'skill', label: 'Skill', icon: 'skill' },
  { kind: 'tool', label: '工具', icon: 'tool' },
  { kind: 'mcp', label: 'MCP', icon: 'mcp' },
];
const exceptions: Record<string, string> = { unconfigured: '未配置', unconfirmed: '未确认' };

export function Capabilities({ workerId }: { workerId?: string }) {
  const result = useQuery(catalog(workerId));
  const records = result.data?.capabilities;
  const observed = workerId ? records?.filter(c => c.status === 'installed' || c.status === 'configured') : records;
  const unresolved = workerId ? records?.filter(c => c.status !== 'installed' && c.status !== 'configured') : undefined;
  const title = workerId ? 'Worker 实测能力' : 'Custom 资源';
  return <section className={workerId ? 'card stack ca-worker' : 'ca-capabilities'} aria-label={title}>
    <header className="section-head"><h3>{title}</h3>
      <button className="btn btn-ghost btn-icon-only btn-small" aria-label={`刷新 ${title}`} title="刷新" disabled={result.isFetching} onClick={() => void result.refetch()}><Icon name="refresh" size={15} /></button>
    </header>
    <ErrorBanner error={result.error} />
    {result.isPending ? <Loading /> : records && <>
      {!!observed?.length && <div className="ca-groups" {...(!workerId && {role: 'region', 'aria-label': 'Custom 资源列表', tabIndex: 0})}>{kinds.map(({ kind, label, icon }) => {
        const items = observed.filter(c => c.kind === kind);
        if (!items.length) return null;
        return <section className={`ca-group ca-kind-${kind}`} key={kind} aria-label={label}>
          <h4><span className="ca-kind-mark"><Icon name={icon} size={16} weight="duotone" /></span>{label}</h4>
          <ul>{items.map(c => <li key={`${c.sourceId ?? ''}:${c.name}`}>
            <span className="ca-resource-pill"><span className="ca-cap-name">{c.name}</span>
              {c.policy === 'ask' && <span className="ca-resource-version">默认需审批</span>}
              {c.version && (c.status === 'declared' || c.status === 'installed' || c.status === 'configured') &&
                <span className="ca-resource-version" title={c.version}>{kind === 'mcp' ? `协议 ${c.version}` : c.version.startsWith(`${c.name}/`) ? c.version.slice(c.name.length + 1) : c.version}</span>}
            </span>
          </li>)}</ul>
        </section>;
      })}</div>}
      {!records.length && <p className="ca-empty">{workerId ? '尚无已确认的能力' : '暂无 Custom 资源'}</p>}
      {!!unresolved?.length && <details className="ca-unconfirmed" open={!observed?.length}>
        <summary>未确认或未配置（{unresolved.length}）</summary>
        <ul>{unresolved.map(c => <li key={`${c.kind}:${c.sourceId ?? ''}:${c.name}`}><span className="ca-code">{c.name}</span>
          <span>{exceptions[c.status] ?? '未确认'}</span>{c.reason && <small>{c.reason}</small>}</li>)}</ul>
      </details>}
    </>}
  </section>;
}
