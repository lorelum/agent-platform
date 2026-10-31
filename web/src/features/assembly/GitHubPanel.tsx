import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { getWorkerGitHubConfig, listGitHubConfigs, selectWorkerGitHubConfig } from './connections/api';
import { Dialog, ErrorBanner, Icon, SelectMenu } from '../../shared/ui';

export function GitHubPanel({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const client = useQueryClient();
  const configs = useQuery({ queryKey: ['github-configs'], queryFn: listGitHubConfigs });
  const selection = useQuery({ queryKey: ['worker-github', detail.id], queryFn: () => getWorkerGitHubConfig(detail.id) });
  const [proposed, setProposed] = useState('');
  const [confirm, setConfirm] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [accepted, setAccepted] = useState(false);
  const capable = detail.resident?.combination?.ghVersion === '2.97.0';
  const current = configs.data?.items.find((config) => config.id === selection.data?.configId);
  return <section className="card stack">
    <div className="section-head"><h3>GitHub CLI / Git HTTPS</h3><button type="button" className="btn btn-ghost btn-small" disabled={busy || configs.isFetching || selection.isFetching} onClick={() => { void configs.refetch(); void selection.refetch(); }}><Icon name="refresh" size={14} className={configs.isFetching || selection.isFetching ? 'spin' : undefined} /> 刷新状态</button></div>
    <p className="muted">期望授权：{selection.data?.configId ? current?.name ?? selection.data.configId : '不授权'}</p>
    {!capable ? <div className="form-field"><span>GitHub CLI</span><span>当前组合不支持</span></div> : <>
      <div className="form-field"><span>授权配置</span>
        <SelectMenu ariaLabel="环境 GitHub 配置" value={proposed} onChange={setProposed} disabled={busy}
          options={[{ value: '', label: '不授权（断开）' }, ...(configs.data?.items ?? []).filter((config) => config.credentialAvailable).map((config) => ({ value: config.id, label: `${config.name} · ${config.login}` }))]} />
      </div>
      <button className="btn" disabled={busy || !selection.data || !!configs.error || (detail.status !== 'running' && detail.status !== 'released') || proposed === selection.data.configId} onClick={() => { setError(null); setConfirm(true); }}>{proposed ? '切换授权' : '断开授权'}</button>
    </>}
    <ErrorBanner error={error ?? selection.error ?? configs.error} />
    {accepted ? <div className="form-field"><span>变更状态</span><span role="status">已受理</span></div> : null}
    {confirm ? <Dialog title={proposed ? '确认切换 GitHub 授权' : '确认断开 GitHub 授权'} dismissDisabled={busy} onDismiss={() => setConfirm(false)}>
      <div className="stack">
        <table className="table"><tbody>
          <tr><th>操作</th><td>重建环境 · 中断会话</td></tr>
          <tr><th>未持久化修改</th><td>丢弃</td></tr>
          <tr><th>版本 / 数据 / 身份</th><td>保留</td></tr>
          <tr><th>已释放环境</th><td>保持停止</td></tr>
          <tr><th>GitHub 授权</th><td>不撤销</td></tr>
        </tbody></table>
        <ErrorBanner error={error} />
        <div className="dialog-actions">
          <button className="btn" disabled={busy} onClick={() => setConfirm(false)}>取消</button>
          <button className="btn btn-danger" disabled={busy} onClick={async () => {
            setBusy(true); setError(null); setAccepted(false);
            try {
              await selectWorkerGitHubConfig(detail.id, proposed, detail.version);
              setConfirm(false); setAccepted(true);
              await Promise.all([selection.refetch(), client.invalidateQueries({ queryKey: ['environment', detail.id] }), client.invalidateQueries({ queryKey: ['github-configs'] })]);
            } catch (err) { setError(err); await selection.refetch(); await client.invalidateQueries({ queryKey: ['environment', detail.id] }); }
            finally { setBusy(false); }
          }}>确认中断并{proposed ? '切换' : '断开'}</button>
        </div>
      </div>
    </Dialog> : null}
  </section>;
}
