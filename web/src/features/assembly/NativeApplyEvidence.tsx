import type { Schemas } from '../../api/client';
import { StatusBadge, statusLabel } from '../../shared/ui';
import '../../shared/apply-panels.css';

function reasonLabel(reason: string): string {
  switch (reason) {
    case 'projection-timeout': return '等待目标文件投影超时，未开始 Paseo 发现。';
    case 'projection-changed': return '应用期间文件投影发生变化。';
    case 'paseo-connection-failed': return '无法连接目标环境的 Paseo，未开始发现或会话刷新。';
    case 'next-start': return '会话已停止，等待下次启动。';
    case 'protected-refresh-unavailable': return '当前 Paseo 版本不支持受保护的会话刷新。';
    default: return reason;
  }
}

export function NativeApplyEvidence({ result }: {
  result: Pick<Schemas['CatalogActivationResult'], 'file' | 'discovery' | 'directories' | 'sessions'>;
}) {
  const nextStart = result.sessions.filter((session) => session.status === 'skipped' && session.reason === 'next-start').length;
  const directoryFailures = result.directories.filter(d => d.status !== 'succeeded').length;
  const sessionExceptions = result.sessions.filter(s => s.status !== 'succeeded').length - nextStart;
  return (
    <div className="env-apply-result">
      <div className="env-stage-grid">
        <div className="env-stage">
          <span className="muted">目标文件交付</span>
          <StatusBadge value={result.file.status} />
          {result.file.reason ? <span className="muted">{reasonLabel(result.file.reason)}</span> : null}
        </div>
        <div className="env-stage">
          <span className="muted">Paseo 会话发现</span>
          <StatusBadge value={result.discovery.status} />
          {result.discovery.reason ? <span className="muted">{reasonLabel(result.discovery.reason)}</span> : null}
        </div>
      </div>
      {nextStart > 0 ? <p className="muted">{nextStart} 个已停止的会话等待下次启动。</p> : null}
      {directoryFailures + sessionExceptions > 0 && <p className="banner banner-warning">需核实：{[directoryFailures > 0 && `${directoryFailures} 个目录`, sessionExceptions > 0 && `${sessionExceptions} 个会话`].filter(Boolean).join('、')}，详见下方证据。</p>}
      <details className="env-disclosure">
        <summary>目录模型可见性与会话刷新证据</summary>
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
                      <td>{item.reason ? reasonLabel(item.reason) : '—'}</td>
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
                      <td>{item.reason ? reasonLabel(item.reason) : '—'}</td>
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
