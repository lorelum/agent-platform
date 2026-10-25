import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { withNetworkGuard } from '../api/client';
import { getResidentCandidate, listAllContainers, registerResidentCandidate } from '../api/endpoints';
import { EmptyState, ErrorBanner, Icon, InfoBanner, Loading, SelectMenu, StatusBadge, statusLabel } from '../ui';
import { CreateContainerDialog } from './CreateContainerDialog';

type ContainerSummary = Schemas['ContainerSummary'];

const STATUS_ORDER: Record<string, number> = {
  running: 0,
  creating: 1,
  failed: 2,
  deleting: 3,
  released: 4,
};

const FRAMEWORKS = ['codex', 'omp', 'pi', 'opencode'] as const;
const STATUSES = ['running', 'creating', 'failed', 'deleting', 'released'] as const;

export default function Containers() {
  const [items, setItems] = useState<ContainerSummary[]>([]);
  const [query, setQuery] = useState('');
  const [framework, setFramework] = useState('');
  const [status, setStatus] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [creating, setCreating] = useState(false);
  // 创建受理回执（#154）：202 无完成信号源，只提示已受理 + 刷新一次，不轮询。
  const [createdNotice, setCreatedNotice] = useState<{ id: string; status: string } | null>(null);
  const inFlight = useRef(false);

  const refresh = useCallback(async () => {
    if (inFlight.current) return;
    inFlight.current = true;
    setRefreshing(true);
    setError(null);
    try {
      // 管理页面需要搜索和排序全量数据，不能只拿第一页。
      setItems(await withNetworkGuard(() => listAllContainers()));
    } catch (err) {
      // 刷新失败时保留旧数据，避免短暂网络抖动让页面变成空白。
      setError(err);
    } finally {
      setLoading(false);
      setRefreshing(false);
      inFlight.current = false;
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const filteredItems = useMemo(() => {
    const needle = query.trim().toLocaleLowerCase();
    return [...items]
      .filter((container) => {
        const matchesQuery = needle === ''
          || container.id.toLocaleLowerCase().includes(needle)
          || container.name.toLocaleLowerCase().includes(needle);
        const matchesFramework = framework === '' || container.framework === framework;
        const matchesStatus = status === '' || container.status === status;
        return matchesQuery && matchesFramework && matchesStatus;
      })
      .sort((a, b) => {
        const byStatus = (STATUS_ORDER[a.status] ?? 99) - (STATUS_ORDER[b.status] ?? 99);
        if (byStatus !== 0) return byStatus;
        return a.name.localeCompare(b.name, 'zh-CN') || a.id.localeCompare(b.id);
      });
  }, [framework, items, query, status]);

  const counts = countStatuses(items);
  const hasFilters = query.trim() !== '' || framework !== '' || status !== '';

  function clearFilters() {
    setQuery('');
    setFramework('');
    setStatus('');
  }

  return (
    <div className="page">
      <div className="page-head page-head-hero">
        <div>
          <p className="eyebrow"><Icon name="server" size={13} /> 运行资源</p>
          <h2>容器</h2>
        </div>
        {/* 两个动作按钮同组靠右（#155 live 反馈：page-head 三子元素 space-between 会把刷新推到中间） */}
        <div className="row">
          <button
            type="button"
            className="btn btn-soft"
            onClick={() => void refresh()}
            disabled={refreshing}
            title="刷新容器列表"
          >
            <Icon name="refresh" className={refreshing ? 'spin' : undefined} />
            <span>{refreshing ? '刷新中…' : '刷新'}</span>
          </button>
          <button type="button" className="btn btn-primary" onClick={() => setCreating(true)} title="新建容器">
            <Icon name="plus" size={14} />
            <span>新建容器</span>
          </button>
        </div>
      </div>
      {createdNotice !== null ? (
        <InfoBanner title="创建已受理（202）">
          <div>
            容器 <span className="mono">{createdNotice.id}</span>（状态 {createdNotice.status}）已登记；列表已刷新，供应链就绪后转为 running。
          </div>
          <div className="banner-meta">无完成信号源——不自动轮询，可点「刷新」查看最新状态。</div>
        </InfoBanner>
      ) : null}
      <ErrorBanner error={error} />
      <ResidentCandidateRegistration />
      {!loading ? (
        <div className="summary-grid">
          <SummaryCard label="全部" value={items.length} />
          <SummaryCard label="运行中" value={counts.running} tone="ok" />
          <SummaryCard label="处理中" value={counts.creating} tone="info" />
          <SummaryCard label="需关注" value={counts.failed + counts.deleting} tone="warn" />
        </div>
      ) : null}

      {!loading && items.length > 0 ? (
        <section className="card container-toolbar" aria-label="筛选容器">
          <div className="search-field">
            <Icon name="search" size={17} />
            <input
              aria-label="搜索容器 ID 或名称"
              value={query}
              onChange={(event) => setQuery(event.target.value)}
              placeholder="搜索名称或容器 ID"
            />
            {query !== '' ? (
              <button type="button" className="icon-button" onClick={() => setQuery('')} title="清空搜索" aria-label="清空搜索">
                <Icon name="x" size={15} />
              </button>
            ) : null}
          </div>
          <div className="filter-field">
            <Icon name="filter" size={15} />
            <SelectMenu
              ariaLabel="按框架筛选"
              className="filter-select"
              value={framework}
              onChange={setFramework}
              options={[
                { value: '', label: '全部框架' },
                ...FRAMEWORKS.map((value) => ({ value, label: value })),
              ]}
            />
          </div>
          <div className="filter-field">
            <SelectMenu
              ariaLabel="按状态筛选"
              className="filter-select"
              value={status}
              onChange={setStatus}
              options={[
                { value: '', label: '全部状态' },
                ...STATUSES.map((value) => ({ value, label: statusLabel(value) })),
              ]}
            />
          </div>
          {hasFilters ? (
            <button type="button" className="btn btn-ghost btn-small clear-filter" onClick={clearFilters}>
              <Icon name="x" size={14} /> 清空筛选
            </button>
          ) : null}
          <span className="filter-result">显示 {filteredItems.length} / {items.length}</span>
        </section>
      ) : null}

      {loading ? (
        <Loading label="正在读取容器列表…" />
      ) : items.length === 0 ? (
        <EmptyState>
          <Icon name="server" size={26} />
          <strong>{error === null ? '暂无容器' : '暂时无法读取容器'}</strong>
          <span>{error === null ? '当前控制面还没有登记 worker。' : '请检查控制面连接后重试。'}</span>
          {error !== null ? <button type="button" className="btn btn-small" onClick={() => void refresh()} disabled={refreshing}><Icon name="refresh" size={14} /> 重试</button> : null}
        </EmptyState>
      ) : filteredItems.length === 0 ? (
        <EmptyState>
          <Icon name="search" size={26} />
          <strong>没有匹配的容器</strong>
          <span>换个关键词或清空筛选条件。</span>
          <button type="button" className="btn btn-small" onClick={clearFilters}><Icon name="x" size={14} /> 清空筛选</button>
        </EmptyState>
      ) : (
        <div className="table-scroll">
          <table className="table container-table">
            <thead>
              <tr>
                <th>名称</th>
                <th>ID</th>
                <th>框架</th>
                <th>状态</th>
                <th>失败原因</th>
                <th aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {filteredItems.map((container) => (
                <tr
                  key={container.id}
                  className={container.status === 'deleting' || container.status === 'failed' ? 'row-muted' : undefined}
                >
                  <td className="strong">{container.name}</td>
                  <td className="mono muted">{container.id}</td>
                  <td><span className="framework-chip">{container.framework}</span></td>
                  <td><StatusBadge value={container.status} /></td>
                  <td>
                    {container.failureReason ? (
                      <span title={container.failureReason}>{statusLabel(container.failureReason)}</span>
                    ) : container.status === 'failed' ? '未知原因' : '—'}
                  </td>
                  <td className="table-actions">
                    <a className="btn btn-small" href={`#/containers/${encodeURIComponent(container.id)}`} title="查看容器详情">
                      <Icon name="arrow-right" size={14} /> 查看详情
                    </a>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {creating ? (
        <CreateContainerDialog
          onCancel={() => setCreating(false)}
          onCreated={(id, status) => {
            setCreating(false);
            setCreatedNotice({ id, status });
            // 受理后立刻刷新一次：列表出现 creating 行（202 的可见回执）。
            void refresh();
          }}
        />
      ) : null}
    </div>
  );
}

function ResidentCandidateRegistration() {
  const [baseRepository, setBaseRepository] = useState('');
  const [baseTag, setBaseTag] = useState('');
  const [codexRepository, setCodexRepository] = useState('');
  const [codexTag, setCodexTag] = useState('');
  const [ompRepository, setOmpRepository] = useState('');
  const [ompTag, setOmpTag] = useState('');
  const [verified, setVerified] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState('');

  async function load() {
    setBusy(true);
    setError(null);
    try {
      const candidate = await withNetworkGuard(getResidentCandidate);
      setBaseRepository(candidate.base.repository);
      setBaseTag(candidate.base.tag);
      setCodexRepository(candidate.agents.codex?.repository ?? '');
      setCodexTag(candidate.agents.codex?.tag ?? '');
      setOmpRepository(candidate.agents.omp?.repository ?? '');
      setOmpTag(candidate.agents.omp?.tag ?? '');
      setVerified(false);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function register() {
    setBusy(true);
    setError(null);
    const agents: Schemas['ResidentCombination']['agents'] = {};
    if (codexRepository.trim() !== '' && codexTag.trim() !== '') {
      agents.codex = { repository: codexRepository.trim(), tag: codexTag.trim() };
    }
    if (ompRepository.trim() !== '' && ompTag.trim() !== '') {
      agents.omp = { repository: ompRepository.trim(), tag: ompTag.trim() };
    }
    if (!agents.codex || !agents.omp) {
      setError(new Error('默认 Codex+OMP 组合需要同时登记两项资产。'));
      setBusy(false);
      return;
    }
    try {
      await withNetworkGuard(() => registerResidentCandidate({
        base: { repository: baseRepository.trim(), tag: baseTag.trim() },
        agents,
      }));
      setNotice('完整候选已原子登记。旧实例与 Pod 不变；仅后续创建和实例“更新整组”使用。');
      setVerified(false);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <details className="card">
      <summary>常驻完整候选登记（管理员）</summary>
      <ErrorBanner error={error} />
      {notice ? <InfoBanner title="登记完成">{notice}</InfoBanner> : null}
      <p className="muted">基座 resident-worker 与 Codex、OMP 资产全部发布且实际组合冒烟通过后才可登记。部分 tag 不构成候选，不修改已有实例。</p>
      <button type="button" className="btn" disabled={busy} onClick={() => void load()}>读取当前完整候选</button>
      <div className="field-grid">
        <label>基座 repository<input value={baseRepository} disabled={busy} onChange={(event) => { setBaseRepository(event.target.value); setVerified(false); }} /></label>
        <label>基座 tag<input value={baseTag} disabled={busy} onChange={(event) => { setBaseTag(event.target.value); setVerified(false); }} /></label>
        <label>Codex 资产 repository<input value={codexRepository} disabled={busy} onChange={(event) => { setCodexRepository(event.target.value); setVerified(false); }} /></label>
        <label>Codex 资产 tag<input value={codexTag} disabled={busy} onChange={(event) => { setCodexTag(event.target.value); setVerified(false); }} /></label>
        <label>OMP 资产 repository<input value={ompRepository} disabled={busy} onChange={(event) => { setOmpRepository(event.target.value); setVerified(false); }} /></label>
        <label>OMP 资产 tag<input value={ompTag} disabled={busy} onChange={(event) => { setOmpTag(event.target.value); setVerified(false); }} /></label>
      </div>
      <p className="muted">
        登记完整 Codex+OMP 候选；旧实例在显式整组更新前仍使用已保存的组合。
      </p>
      <label className="confirm-check"><input type="checkbox" checked={verified} disabled={busy} onChange={(event) => setVerified(event.target.checked)} />确认以上完整产物均已发布，且此组合已通过实际运行冒烟。</label>
      <div className="row"><button type="button" className="btn btn-primary" disabled={busy || !verified} onClick={() => void register()}>原子登记完整候选</button></div>
    </details>
  );
}

function countStatuses(items: ContainerSummary[]) {
  return items.reduce(
    (counts, item) => {
      if (item.status === 'running') counts.running += 1;
      if (item.status === 'creating') counts.creating += 1;
      if (item.status === 'failed') counts.failed += 1;
      if (item.status === 'deleting') counts.deleting += 1;
      return counts;
    },
    { running: 0, creating: 0, failed: 0, deleting: 0 },
  );
}

function SummaryCard({ label, value, tone = 'neutral' }: { label: string; value: number; tone?: string }) {
  return (
    <div className={`summary-card summary-${tone}`}>
      <span>{label}</span>
      <strong>{value}</strong>
    </div>
  );
}
