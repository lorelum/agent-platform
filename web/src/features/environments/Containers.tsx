import { useEffect, useState } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
import { keepPreviousData, useQuery } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { withNetworkGuard } from '@/api/client';
import { StatusBadge, statusLabel } from '@/components/Badge';
import { CopyButton } from '@/components/Button';
import { ErrorBanner } from '@/components/Feedback';
import { SearchInput, SegmentedControl } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading, PageHeader, PageShell } from '@/components/Layout';
import { SelectMenu } from '@/components/SelectMenu';
import { listContainers } from '@/api/containers';
import { getSession } from '@/api/auth';
import { OwnerBadge, useOwnerNames } from './OwnerBadge';

const STATUS_OPTIONS = [
  { value: '', label: '全部状态' },
  ...['creating', 'running', 'released', 'deleting', 'failed'].map((value) => ({
    value,
    label: statusLabel(value),
  })),
];
const AGENT_OPTIONS = [
  { value: '', label: '全部 Agent' },
  ...['codex', 'omp'].map((value) => ({ value, label: value })),
];

export default function Containers() {
  const [searchParams, setSearchParams] = useSearchParams();
  const q = searchParams.get('q') ?? '';
  const session = useQuery({ queryKey: ['session'], queryFn: getSession });
  const management = searchParams.get('scope') === 'management';
  const ownerNames = useOwnerNames(management);
  const status = searchParams.get('status') ?? '';
  const agent = searchParams.get('agent') ?? '';
  const [queryInput, setQueryInput] = useState(q);
  const [pageToken, setPageToken] = useState('');
  const [cursorStack, setCursorStack] = useState<string[]>([]);

  // 返回/前进改变 URL 时同步输入框；输入中的抖动不写回 URL（250ms 后合并一次）。
  useEffect(() => {
    setQueryInput(q);
    setPageToken('');
    setCursorStack([]);
  }, [q, status, agent, management]);
  useEffect(() => {
    if (queryInput === q) return undefined;
    const timer = window.setTimeout(() => {
      setSearchParams(
        (current) => {
          const next = new URLSearchParams(current);
          if (queryInput.trim() === '') next.delete('q');
          else next.set('q', queryInput);
          return next;
        },
        { replace: true },
      );
      setPageToken('');
      setCursorStack([]);
    }, 250);
    return () => window.clearTimeout(timer);
  }, [q, queryInput, setSearchParams]);

  const pageQuery = useQuery({
    queryKey: ['environments', management, q, status, agent, pageToken],
    queryFn: () => withNetworkGuard(() => listContainers({ q, status, agent, pageToken, pageSize: 25 })),
    placeholderData: keepPreviousData,
    retry: false,
  });
  const items = pageQuery.data?.items ?? [];
  const hasFilters = q.trim() !== '' || status !== '' || agent !== '';
  const pageNumber = cursorStack.length + 1;

  function setFilter(key: 'status' | 'agent', value: string) {
    setSearchParams(
      (current) => {
        const next = new URLSearchParams(current);
        if (value === '') next.delete(key);
        else next.set(key, value);
        return next;
      },
      { replace: true },
    );
    setPageToken('');
    setCursorStack([]);
  }

  function nextPage() {
    const next = pageQuery.data?.next_page_token;
    if (!next) return;
    setCursorStack((stack) => [...stack, pageToken]);
    setPageToken(next);
  }

  function previousPage() {
    setCursorStack((stack) => {
      if (stack.length === 0) return stack;
      setPageToken(stack[stack.length - 1]);
      return stack.slice(0, -1);
    });
  }

  function clearFilters() {
    setSearchParams(
      (current) => {
        const next = new URLSearchParams(current);
        next.delete('q');
        next.delete('status');
        next.delete('agent');
        return next;
      },
      { replace: true },
    );
    setQueryInput('');
    setPageToken('');
    setCursorStack([]);
  }

  return (
    <PageShell>
      <PageHeader
        title="常驻环境"
        badge={
          session.data?.admin ? (
            <SegmentedControl
              ariaLabel="环境视图"
              value={management ? 'management' : 'personal'}
              onChange={(view) => {
                const next = new URLSearchParams(searchParams);
                next.delete('ownerId');
                if (view === 'management') next.set('scope', view);
                else next.delete('scope');
                setSearchParams(next);
              }}
              options={[
                { value: 'personal', label: '我的环境' },
                { value: 'management', label: '全部环境（管理）' },
              ]}
            />
          ) : null
        }
        actions={
          <>
            <button
              type="button"
              className="btn btn-ghost btn-icon-only btn-refresh"
              aria-label="刷新环境"
              onClick={() => void pageQuery.refetch()}
              disabled={pageQuery.isFetching}
              title="刷新当前页"
            >
              <Icon name="refresh" size={14} className={pageQuery.isFetching ? 'spin' : undefined} />
            </button>
            {!management && (items.length > 0 || hasFilters || !pageQuery.isSuccess) ? (
              <Link className="btn btn-primary" to="/environments/new">
                <Icon name="plus" size={14} /> 新建环境
              </Link>
            ) : null}
          </>
        }
      />

      <div className="page-toolbar" role="search">
        <div className="toolbar-group">
          <SearchInput
            value={queryInput}
            onChange={setQueryInput}
            placeholder="搜索名称或 ID"
            ariaLabel="按名称或 ID 搜索环境"
          />
          <SelectMenu
            ariaLabel="按状态筛选"
            value={status}
            onChange={(value) => setFilter('status', value)}
            options={STATUS_OPTIONS}
          />
          <SelectMenu
            ariaLabel="按实际 Agent 筛选"
            value={agent}
            onChange={(value) => setFilter('agent', value)}
            options={AGENT_OPTIONS}
          />
        </div>
        {hasFilters ? (
          <button type="button" className="btn btn-ghost btn-small" onClick={clearFilters}>
            <Icon name="x" size={14} /> 清空
          </button>
        ) : null}
      </div>

      <ErrorBanner error={pageQuery.error} />

      {pageQuery.isPending ? (
        <Loading label="正在读取环境…" />
      ) : pageQuery.error && !pageQuery.data ? (
        <EmptyState icon="alert">
          <h3>暂时无法读取环境</h3>
          <p>请检查连接，或稍后重试。</p>
          <button type="button" className="btn" onClick={() => void pageQuery.refetch()}>
            重试
          </button>
        </EmptyState>
      ) : items.length === 0 ? (
        <EmptyState icon={hasFilters ? 'search' : 'server'}>
          <h3>{cursorStack.length ? '本页已没有环境' : hasFilters ? '没有匹配的环境' : '还没有环境'}</h3>
          {cursorStack.length ? (
            <button type="button" className="btn" onClick={previousPage}>
              上一页
            </button>
          ) : hasFilters ? (
            <button type="button" className="btn btn-small" onClick={clearFilters}>
              清空筛选
            </button>
          ) : (
            <Link className="btn btn-primary" to="/environments/new">
              <Icon name="plus" size={14} /> 新建环境
            </Link>
          )}
        </EmptyState>
      ) : (
        <>
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>环境</th>
                  {management ? <th>所有者</th> : null}
                  <th>Agent</th>
                  <th>状态</th>
                  <th>运维连接</th>
                  <th className="col-actions" aria-label="打开" />
                </tr>
              </thead>
              <tbody>
                {items.map((environment) => (
                  <EnvironmentRow
                    key={environment.id}
                    environment={environment}
                    management={management}
                    ownerNames={ownerNames}
                  />
                ))}
              </tbody>
            </table>
          </div>
          {(cursorStack.length > 0 || pageQuery.data?.next_page_token) && (
            <div className="row-between">
              <span className="muted small">
                本页 {items.length} 个环境 · 第 {pageNumber} 页{pageQuery.isFetching ? ' · 更新中…' : ''}
              </span>
              <div className="row">
                <button
                  type="button"
                  className="btn btn-ghost btn-small"
                  onClick={previousPage}
                  disabled={cursorStack.length === 0 || pageQuery.isFetching}
                >
                  <Icon name="arrow-left" size={14} /> 上一页
                </button>
                <button
                  type="button"
                  className="btn btn-ghost btn-small"
                  onClick={nextPage}
                  disabled={!pageQuery.data?.next_page_token || pageQuery.isFetching}
                >
                  下一页 <Icon name="arrow-right" size={14} />
                </button>
              </div>
            </div>
          )}
        </>
      )}
    </PageShell>
  );
}

function EnvironmentRow({
  environment,
  management,
  ownerNames,
}: {
  environment: Schemas['ContainerSummary'];
  management: boolean;
  ownerNames: ReadonlyMap<string, string>;
}) {
  const agents = environment.agents ?? [];
  const lifecycleNote = environment.failureReason ? statusLabel(environment.failureReason) : null;
  const mutedRow = environment.status === 'deleting' || environment.status === 'failed';
  const detailPath = `/environments/${encodeURIComponent(environment.id)}${management ? '?scope=management' : ''}`;
  return (
    <tr style={mutedRow ? { opacity: 0.72 } : undefined}>
      <td>
        <div className="stack-sm" style={{ gap: 2, minWidth: 180 }}>
          <Link to={detailPath} style={{ fontWeight: 'var(--weight-medium)', overflowWrap: 'anywhere' }}>
            {environment.name}
          </Link>
          <span className="row muted small" style={{ gap: 4, flexWrap: 'nowrap' }}>
            <span className="mono" style={{ overflow: 'hidden', textOverflow: 'ellipsis' }}>
              {environment.id}
            </span>
            <CopyButton value={environment.id} label="复制环境 ID" />
          </span>
        </div>
      </td>
      {management ? (
        <td>
          <OwnerBadge ownerId={environment.ownerUserId} names={ownerNames} />
        </td>
      ) : null}
      <td>
        {agents.length > 0 ? (
          <span className="row" style={{ gap: 6 }}>
            {agents.map((name) => (
              <span key={name} className="chip">
                {name}
              </span>
            ))}
          </span>
        ) : (
          <span className="muted">—</span>
        )}
      </td>
      <td>
        <div className="stack-sm" style={{ gap: 3, alignItems: 'flex-start' }}>
          <StatusBadge value={environment.status} />
          {lifecycleNote ? <span className="muted small">{lifecycleNote}</span> : null}
        </div>
      </td>
      <td>
        {environment.runtime ? <StatusBadge value={environment.runtime.state} /> : <span className="muted">—</span>}
      </td>
      <td className="col-actions">
        <Link className="btn btn-ghost btn-small btn-icon-only" to={detailPath} aria-label={`打开 ${environment.name}`}>
          <Icon name="arrow-right" size={15} />
        </Link>
      </td>
    </tr>
  );
}
