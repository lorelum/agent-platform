import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import type { Schemas } from '../api/client';
import { getWorkerGitHubConfig, listGitHubConfigs, selectWorkerGitHubConfig } from '../api/endpoints';
import { Dialog, ErrorBanner, InfoBanner, SelectMenu } from '../ui';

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
    <div className="section-head"><h3>GitHub CLI / Git HTTPS</h3><Link to="/external-cli">管理 PAT 配置</Link></div>
    <p>固定 gh：{capable ? '2.97.0（组合声明）' : '未具备受管能力'} · 期望授权：{selection.data?.configId ? current?.name ?? selection.data.configId : '不授权'}</p>
    {!capable ? <p className="muted">旧环境不能直接接入。请在下方“环境维护 → 更新运行组合”中显式完整更新：程序将变化、Pod/会话中断；仅保留角色卷内普通数据和原身份，不保留任意 rootfs 修改，不搬迁旧 gh 登录文件。更新后刷新并选择授权。</p> : <>
      <p className="muted">Codex / OMP 共用所选配置。这里修改引用或断开会替换 Pod，但保持当前程序组合和持久卷。只更换同配置 PAT 请到配置库，不重启 Pod/Paseo。</p>
      <div className="form-field"><span>授权配置</span>
        <SelectMenu ariaLabel="环境 GitHub 配置" value={proposed} onChange={setProposed} disabled={busy}
          options={[{ value: '', label: '不授权（断开）' }, ...(configs.data?.items ?? []).filter((config) => config.credentialAvailable).map((config) => ({ value: config.id, label: `${config.name} · ${config.login}` }))]} />
      </div>
      <button className="btn" disabled={busy || !selection.data || !!configs.error || (detail.status !== 'running' && detail.status !== 'released') || proposed === selection.data.configId} onClick={() => { setError(null); setConfirm(true); }}>维护切换 / 断开</button>
    </>}
    <ErrorBanner error={error ?? selection.error ?? configs.error} />
    {accepted ? <InfoBanner title="资源更新已受理；不表示当前 Pod 已采用。请检查环境重建结果后使用新调用验证。" /> : null}
    <p className="muted">期望选择不是 Pod 已采用的证明。断开实际移除 Secret 供给，等待 Pod 替换；删除 Secret 不保证立即清除旧投影。需要立即失效须到 GitHub 撤销 PAT，影响所有复用者。平台不修改其他 host、作者、签名、remote 或 SSH。</p>
    {confirm ? <Dialog title={proposed ? '确认维护切换 GitHub 授权' : '确认断开 GitHub 授权'} dismissDisabled={busy} onDismiss={() => setConfirm(false)}>
      <div className="stack"><p>将中断 Pod 和活动程序，保持当前程序版本及持久数据/身份。非持久化 rootfs 修改丢失。released 环境保持零副本。不会删除共享配置或撤销 GitHub PAT；不会影响其他环境。</p>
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
