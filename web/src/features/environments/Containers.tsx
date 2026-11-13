import { useEffect, useState } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
import { keepPreviousData, useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { withNetworkGuard } from '../../api/client';
import {
  CopyButton,
  EmptyState,
  ErrorBanner,
  Icon,
  Loading,
  SelectMenu,
  StatusBadge,
  statusLabel,
} from '../../shared/ui';
import { listContainers } from './api';
import { getSession } from '../../shared/auth';
import './environments.css';

const STATUS_OPTIONS = [
  { value: '', label: '全部生命周期' },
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
  const users = useQuery({ queryKey: ['users'], queryFn: async () => { const { authedFetch, readJson } = await import('../../api/client'); return readJson<Schemas['AccountList']>(await authedFetch('/v1/users')); }, enabled: management && session.data?.admin === true });
  const ownerId = searchParams.get('ownerId') ?? '';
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
  }, [q, status, agent, management, ownerId]);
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
    queryKey: ['environments', management, ownerId, q, status, agent, pageToken],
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
    <div className="page">
      <div className="page-head">
        <div>
          <h2>常驻环境</h2>
        </div>
        <div className="row">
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
        </div>
      </div>

      {session.data?.admin ? <div className="row">
        <SelectMenu ariaLabel="环境视图" value={management ? 'management' : 'personal'} onChange={(value) => { const next = new URLSearchParams(searchParams); if (value === 'management') next.set('scope', value); else { next.delete('scope'); next.delete('ownerId'); } setSearchParams(next); }} options={[{ value: 'personal', label: '我的环境' }, { value: 'management', label: '全部环境（管理）' }]} />
        {management ? <SelectMenu ariaLabel="按所有者筛选" value={ownerId} onChange={(value) => { const next = new URLSearchParams(searchParams); if (value) next.set('ownerId', value); else next.delete('ownerId'); setSearchParams(next); }} options={[{ value: '', label: '全部所有者' }, ...(users.data?.items ?? []).map((user) => ({ value: user.id, label: user.username, note: user.id })), ...(session.data ? [{ value: session.data.id, label: '管理员本人' }] : [])]} /> : null}
      </div> : null}
      <div className="env-toolbar" role="search">
        <label className="env-search">
          <Icon name="search" size={16} />
          <input
            aria-label="按名称或 ID 搜索环境"
            value={queryInput}
            onChange={(event) => setQueryInput(event.target.value)}
            placeholder="搜索名称或 ID"
          />
          {queryInput !== '' ? (
            <button
              type="button"
              className="btn btn-ghost btn-small"
              onClick={() => setQueryInput('')}
              title="清空搜索"
              aria-label="清空搜索"
            >
              <Icon name="x" size={14} />
            </button>
          ) : null}
        </label>
        <SelectMenu
          ariaLabel="按生命周期筛选"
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
        <div className="env-toolbar-tail">
          {hasFilters ? (
            <button type="button" className="btn btn-ghost btn-small" onClick={clearFilters}>
              <Icon name="x" size={14} /> 清空
            </button>
          ) : null}
        </div>
      </div>

      <ErrorBanner error={pageQuery.error} />

      {pageQuery.isPending ? (
        <Loading label="正在读取环境…" />
      ) : pageQuery.error && !pageQuery.data ? (
        <EmptyState icon="alert">
          <strong>暂时无法读取环境</strong>
          <p>请检查连接，或稍后重试。</p>
          <button className="btn" onClick={() => void pageQuery.refetch()}>
            重试
          </button>
        </EmptyState>
      ) : items.length === 0 ? (
        <EmptyState icon={hasFilters ? 'search' : 'server'}>
          <strong>{hasFilters ? '没有匹配的环境' : '还没有环境'}</strong>
          <p>
            {hasFilters ? '调整搜索条件或清空筛选，查看其他环境。' : '创建独立的运行空间，为 Agent 准备就绪。'}
          </p>
          {hasFilters ? (
            <button type="button" className="btn btn-small" onClick={clearFilters}>
              清空筛选
            </button>
          ) : (
            <Link className="btn btn-primary" to="/environments/new">
              <Icon name="plus" /> 新建环境
            </Link>
          )}
        </EmptyState>
      ) : (
        <>
          <div className="table-scroll">
            <table className="table env-table">
              <thead>
                <tr>
                  <th>环境</th>
                  <th className="env-col-secondary">Agent</th>
                  <th>生命周期</th>
                  <th className="env-col-secondary">运维连接</th>
                  <th aria-label="打开" />
                </tr>
              </thead>
              <tbody>
                {items.map((environment) => (
                  <EnvironmentRow key={environment.id} environment={environment} management={management} />
                ))}
              </tbody>
            </table>
          </div>
          <div className="env-pager">
            <span className="muted">
              本页 {items.length} 个环境 · 第 {pageNumber} 页{pageQuery.isFetching ? ' · 更新中…' : ''}
            </span>
            <div className="env-pager-actions">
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
        </>
      )}
    </div>
  );
}

function EnvironmentRow({ environment, management }: { environment: Schemas['ContainerSummary']; management: boolean }) {
  const agents = environment.agents ?? [];
  const lifecycleNote = environment.failureReason ? statusLabel(environment.failureReason) : null;
  return (
    <tr
      className={
        environment.status === 'deleting' || environment.status === 'failed' ? 'env-row-muted' : undefined
      }
    >
      <td>
        <div className="env-name-cell">
          <Link className="env-name-link" to={`/environments/${encodeURIComponent(environment.id)}${management ? '?scope=management' : ''}`}>
            {environment.name}
          </Link>
          {management ? <span className="muted">所有者：{environment.ownerUserId || '待迁移'}</span> : null}
          <span className="env-id">
            <span className="mono">{environment.id}</span>
            <CopyButton value={environment.id} label="复制环境 ID" />
          </span>
          <span className="env-mobile-meta">
            <span>{agents.length > 0 ? agents.join(' + ') : 'Agents 未知'}</span>
            <span>IPC {environment.runtime ? statusLabel(environment.runtime.state) : '未上报'}</span>
          </span>
        </div>
      </td>
      <td className="env-col-secondary">
        {agents.length > 0 ? (
          <span className="env-agent-list">
            {agents.map((name) => (
              <span key={name} className="env-agent">
                {name}
              </span>
            ))}
          </span>
        ) : (
          <span className="muted">—</span>
        )}
      </td>
      <td>
        <StatusBadge value={environment.status} />
        {lifecycleNote ? <div className="env-lifecycle-note">{lifecycleNote}</div> : null}
      </td>
      <td className="env-col-secondary">
        {environment.runtime ? (
          <StatusBadge value={environment.runtime.state} />
        ) : (
          <span className="muted">—</span>
        )}
      </td>
      <td className="table-actions">
        <Link
          className="btn btn-ghost btn-small"
          to={`/environments/${encodeURIComponent(environment.id)}${management ? '?scope=management' : ''}`}
          aria-label={`打开 ${environment.name}`}
        >
          <Icon name="arrow-right" size={15} />
        </Link>
      </td>
    </tr>
  );
}
