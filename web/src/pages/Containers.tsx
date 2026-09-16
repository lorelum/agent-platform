import { useEffect, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { withNetworkGuard } from '../api/client';
import { listContainers } from '../api/endpoints';
import { ErrorBanner, Loading, StatusBadge } from '../ui';

type ContainerSummary = Schemas['ContainerSummary'];

export default function Containers() {
  const [items, setItems] = useState<ContainerSummary[]>([]);
  const [nextToken, setNextToken] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);
  const loadingMore = useRef(false);

  // 加载第一页（重置）。StrictMode 双执行由 inFlight ref 挡住第二次。
  useEffect(() => {
    if (loadingMore.current) return;
    loadingMore.current = true;
    void (async () => {
      setLoading(true);
      setError(null);
      try {
        const res = await withNetworkGuard(() => listContainers());
        setItems(res.items);
        setNextToken(res.next_page_token);
      } catch (err) {
        setError(err);
      } finally {
        setLoading(false);
        loadingMore.current = false;
      }
    })();
  }, []);

  // 分页纪律（#137）：next_page_token 非空 = 还有下一页，提供"继续加载"，
  // 不得静默只展示第一页（后端默认 page_size 50）。
  async function loadMore() {
    if (loadingMore.current || nextToken === '') return;
    loadingMore.current = true;
    setError(null);
    try {
      const res = await withNetworkGuard(() => listContainers(nextToken));
      setItems((prev) => [...prev, ...res.items]);
      setNextToken(res.next_page_token);
    } catch (err) {
      setError(err);
    } finally {
      loadingMore.current = false;
    }
  }

  return (
    <div className="page">
      <div className="page-head">
        <h2>容器</h2>
        <button
          type="button"
          className="btn"
          onClick={() => {
            window.location.reload();
          }}
        >
          刷新
        </button>
      </div>
      <ErrorBanner error={error} />
      {loading ? (
        <Loading />
      ) : (
        <>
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
              {items.length === 0 ? (
                <tr>
                  <td colSpan={6} className="muted">
                    暂无容器
                  </td>
                </tr>
              ) : (
                items.map((c) => (
                  <tr key={c.id}>
                    <td>{c.name}</td>
                    <td className="mono">{c.id}</td>
                    <td>{c.framework}</td>
                    <td>
                      <StatusBadge value={c.status} />
                    </td>
                    <td>{c.failureReason ?? (c.status === 'failed' ? '—' : '')}</td>
                    <td>
                      <a className="btn btn-small" href={`#/containers/${encodeURIComponent(c.id)}`}>
                        详情
                      </a>
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
          {nextToken !== '' ? (
            <div className="mt">
              <button type="button" className="btn" onClick={() => void loadMore()}>
                继续加载（还有下一页）
              </button>
            </div>
          ) : null}
        </>
      )}
    </div>
  );
}
