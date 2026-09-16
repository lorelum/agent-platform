import { useCallback, useEffect, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { withNetworkGuard } from '../api/client';
import { listContainers } from '../api/endpoints';
import { EmptyState, ErrorBanner, Loading, StatusBadge, statusLabel } from '../ui';

type ContainerSummary = Schemas['ContainerSummary'];

export default function Containers() {
  const [items, setItems] = useState<ContainerSummary[]>([]);
  const [nextToken, setNextToken] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const inFlight = useRef(false);

  const refresh = useCallback(async () => {
    if (inFlight.current) return;
    inFlight.current = true;
    setRefreshing(true);
    setError(null);
    try {
      const res = await withNetworkGuard(() => listContainers());
      setItems(res.items);
      setNextToken(res.next_page_token);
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

  async function loadMore() {
    if (inFlight.current || nextToken === '') return;
    inFlight.current = true;
    setRefreshing(true);
    setError(null);
    try {
      const res = await withNetworkGuard(() => listContainers(nextToken));
      setItems((prev) => [...prev, ...res.items]);
      setNextToken(res.next_page_token);
    } catch (err) {
      setError(err);
    } finally {
      setRefreshing(false);
      inFlight.current = false;
    }
  }

  const counts = countStatuses(items);

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <p className="eyebrow">运行资源</p>
          <h2>容器</h2>
          <p className="muted">查看控制面登记的 worker 状态。创建容器暂通过 API/协作路径完成。</p>
        </div>
        <button type="button" className="btn" onClick={() => void refresh()} disabled={refreshing}>
          {refreshing ? '刷新中…' : '刷新'}
        </button>
      </div>
      <ErrorBanner error={error} />
      {!loading ? (
        <div className="summary-grid">
          <SummaryCard label="已加载" value={items.length} />
          <SummaryCard label="运行中" value={counts.running} tone="ok" />
          <SummaryCard label="处理中" value={counts.creating} tone="info" />
          <SummaryCard label="需关注" value={counts.failed + counts.deleting} tone="warn" />
        </div>
      ) : null}
      {loading ? (
        <Loading label="正在读取容器列表…" />
      ) : items.length === 0 ? (
        <EmptyState>
          <strong>{error === null ? '暂无容器' : '暂时无法读取容器'}</strong>
          <span>{error === null ? '当前控制面还没有登记 worker。' : '请检查控制面连接后重试。'}</span>
          {error !== null ? <button type="button" className="btn btn-small" onClick={() => void refresh()} disabled={refreshing}>重试</button> : null}
        </EmptyState>
      ) : (
        <div className="table-scroll">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                <th>ID</th>
                <th>框架</th>
                <th>状态</th>
                <th>失败原因</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {items.map((c) => (
                <tr key={c.id}>
                  <td className="strong">{c.name}</td>
                  <td className="mono">{c.id}</td>
                  <td>{c.framework}</td>
                  <td><StatusBadge value={c.status} /></td>
                  <td>
                    {c.failureReason ? (
                      <span title={c.failureReason}>{statusLabel(c.failureReason)}</span>
                    ) : c.status === 'failed' ? '未知原因' : '—'}
                  </td>
                  <td>
                    <a className="btn btn-small" href={`#/containers/${encodeURIComponent(c.id)}`}>
                      查看详情
                    </a>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {nextToken !== '' ? (
        <div className="pagination-bar">
          <span className="muted">列表还有更多结果</span>
          <button type="button" className="btn" onClick={() => void loadMore()} disabled={refreshing}>
            {refreshing ? '加载中…' : '继续加载'}
          </button>
        </div>
      ) : null}
    </div>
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
