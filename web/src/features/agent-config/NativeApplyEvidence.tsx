import type { Schemas } from '@/api/client';
import { StatusBadge, statusLabel } from '@/components/Badge';
import { Disclosure } from '@/components/Layout';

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

function isIssueStatus(status: string): boolean {
  return status === 'failed' || status === 'partial' || status === 'unknown';
}

export function NativeApplyEvidence({ result }: {
  result: Pick<Schemas['CatalogActivationResult'], 'file' | 'discovery' | 'directories' | 'sessions'>;
}) {
  const nextStart = result.sessions.filter((session) => session.status === 'skipped' && session.reason === 'next-start').length;
  const refreshedSessions = result.sessions.filter((session) => session.status === 'succeeded').length;
  const directoryFailures = result.directories.filter((d) => d.status !== 'succeeded').length;
  const sessionExceptions = result.sessions.filter((s) => s.status !== 'succeeded').length - nextStart;
  const hasStageIssues = isIssueStatus(result.file.status) || isIssueStatus(result.discovery.status);
  const hasIssues = hasStageIssues || directoryFailures > 0 || sessionExceptions > 0;
  const overallStatus =
    result.file.status === 'failed' || result.discovery.status === 'failed'
      ? 'failed'
      : directoryFailures > 0 || sessionExceptions > 0
        ? 'partial'
        : result.file.status === 'unknown' || result.discovery.status === 'unknown'
          ? 'unknown'
          : 'succeeded';
  const summaryMeta = `${result.directories.length} 个目录 · ${result.sessions.length} 个会话`;

  return (
    <div className="env-apply-result stack-sm">
      <div className="row" role="status">
        <StatusBadge value={overallStatus} />
        <span className="chip">文件交付：{statusLabel(result.file.status)}</span>
        <span className="chip">会话发现：{statusLabel(result.discovery.status)}</span>
        {result.sessions.length > 0 ? (
          <span className="chip">会话刷新：{refreshedSessions}/{result.sessions.length}</span>
        ) : null}
        {nextStart > 0 ? (
          <span className="chip">{nextStart} 个会话待下次启动</span>
        ) : null}
        {directoryFailures + sessionExceptions > 0 ? (
          <span className="badge badge-warn">
            <span className="badge-dot" aria-hidden="true" />
            需核实：{[directoryFailures > 0 && `${directoryFailures} 个目录`, sessionExceptions > 0 && `${sessionExceptions} 个会话`].filter(Boolean).join('、')}
          </span>
        ) : null}
      </div>
      <Disclosure key={hasIssues ? 'open' : 'closed'} variant="inline" title="查看应用详情" summaryMeta={summaryMeta} defaultOpen={hasIssues}>
        <div className="stack">
          {result.file.reason || result.discovery.reason ? (
            <div className="stack-sm">
              {result.file.reason ? (
                <p className="muted small">文件交付：{reasonLabel(result.file.reason)}</p>
              ) : null}
              {result.discovery.reason ? (
                <p className="muted small">会话发现：{reasonLabel(result.discovery.reason)}</p>
              ) : null}
            </div>
          ) : null}
          {result.directories.length === 0 ? (
            <p className="muted small">没有已确认的目录刷新。</p>
          ) : (
            <div className="table-wrap">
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
                      <td><StatusBadge value={item.status} /></td>
                      <td className="muted small">{item.reason ? reasonLabel(item.reason) : '—'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
          {result.sessions.length === 0 ? (
            <p className="muted small">
              {result.discovery.status === 'succeeded' ? '没有匹配的目标会话。' : '尚未确认目标会话范围。'}
            </p>
          ) : (
            <div className="table-wrap">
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
                      <td><StatusBadge value={item.status} /></td>
                      <td className="muted small">{item.reason ? reasonLabel(item.reason) : '—'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </Disclosure>
    </div>
  );
}
