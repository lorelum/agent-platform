import type { Schemas } from '../../api/client';
import { StatusBadge, statusLabel } from '../../shared/ui';
export function NativeApplyEvidence({ result }: {
  result: Pick<Schemas['CatalogActivationResult'], 'file' | 'discovery' | 'directories' | 'sessions'>;
}) {
  return (
    <div className="env-apply-result">
      <div className="env-stage-grid">
        <div className="env-stage">
          <span className="muted">文件</span>
          <StatusBadge value={result.file.status} />
          {result.file.reason ? <span className="muted">{result.file.reason}</span> : null}
        </div>
        <div className="env-stage">
          <span className="muted">目录发现</span>
          <StatusBadge value={result.discovery.status} />
          {result.discovery.reason ? <span className="muted">{result.discovery.reason}</span> : null}
        </div>
      </div>
      <details className="env-disclosure">
        <summary>逐目录与逐会话证据</summary>
        <div className="env-disclosure-body">
          {result.directories.length === 0 ? (
            <p className="muted">没有已确认的目录刷新。</p>
          ) : (
            <div className="table-scroll">
              <table className="table">
                <thead>
                  <tr>
                    <th>cwd</th>
                    <th>状态</th>
                    <th>原因</th>
                  </tr>
                </thead>
                <tbody>
                  {result.directories.map((item, index) => (
                    <tr key={`${item.cwd}-${index}`}>
                      <td className="mono">{item.cwd}</td>
                      <td>{statusLabel(item.status)}</td>
                      <td>{item.reason ?? '—'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
          {result.sessions.length === 0 ? (
            <p className="muted">
              {result.discovery.status === 'succeeded' ? '没有匹配的目标会话。' : '尚未确认目标会话范围。'}
            </p>
          ) : (
            <div className="table-scroll">
              <table className="table">
                <thead>
                  <tr>
                    <th>agentId</th>
                    <th>cwd</th>
                    <th>状态</th>
                    <th>原因</th>
                  </tr>
                </thead>
                <tbody>
                  {result.sessions.map((item, index) => (
                    <tr key={`${item.agentId}-${index}`}>
                      <td className="mono">{item.agentId}</td>
                      <td className="mono">{item.cwd}</td>
                      <td>{statusLabel(item.status)}</td>
                      <td>{item.reason ?? '—'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </details>
    </div>
  );
}
