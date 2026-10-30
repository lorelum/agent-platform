import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import type { Schemas } from '../api/client';
import { checkGitHubConfig, createGitHubConfig, deleteGitHubConfig, listGitHubConfigs, rotateGitHubPAT } from '../api/endpoints';
import { Dialog, ErrorBanner, Icon, InfoBanner, Loading, useEditorDismiss } from '../ui';
import './external-cli.css';

export default function ExternalCLI() {
  const configs = useQuery({ queryKey: ['github-configs'], queryFn: listGitHubConfigs });
  const [editing, setEditing] = useState<Schemas['GitHubConfig'] | 'new' | null>(null);
  const [name, setName] = useState('');
  const [pat, setPat] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState('');
  const [deleting, setDeleting] = useState<Schemas['GitHubConfig'] | null>(null);
  const dirty = editing !== null && (pat !== '' || (editing === 'new' && name !== ''));
  const { dismiss, protection } = useEditorDismiss(dirty, busy, () => {
    setEditing(null);
    setPat('');
    setName('');
  });

  async function save() {
    if (!editing || busy) return;
    const target = editing;
    const entered = pat;
    setPat(''); // Never retain a submitted PAT in query/mutation caches or storage.
    setBusy(true); setError(null);
    try {
      const result = target === 'new' ? await createGitHubConfig(name, entered) : await rotateGitHubPAT(target.id, entered);
      setEditing(null);
      setNotice(`${result.login}（账号 ID ${result.accountId}）检查通过，Secret 已保存。投影到位后全部引用者的新调用采用；不代表 worker 已采用或仓库权限已验证。`);
      await configs.refetch();
    } catch (err) { setError(err); }
    finally { setBusy(false); }
  }

  return <div className="page">
    <div className="page-head"><h2>外部 CLI</h2><button className="btn btn-primary" disabled={busy} onClick={() => { setName(''); setPat(''); setError(null); setEditing('new'); }}><Icon name="plus" size={15} />新建 GitHub 配置</button></div>
    <section className="card stack">
      <h3>GitHub CLI</h3>
      {configs.isPending ? <Loading /> : null}
      <p>公共基座固定交付 gh {configs.data?.ghVersion ?? '2.97.0'}，仅支持 github.com。各环境的可用能力见环境详情；旧组合须显式完整更新。</p>
      <p className="muted">先在 GitHub 创建 PAT，再安全录入一次。按仓库和用途授予最小权限并设置有效期；账号检查不证明 clone/fetch/push 权限。Codex / OMP 共用所选配置，不选不授权。</p>
      <ErrorBanner error={error ?? configs.error} />
      {notice ? <InfoBanner title={notice} /> : null}
      <div className="table-scroll"><table className="table github-config-table"><thead><tr><th>命名配置</th><th>账号</th><th>凭据存储</th><th>引用环境</th><th className="table-actions">操作</th></tr></thead>
        <tbody>{configs.data?.items.map((config) => <tr key={config.id}>
          <td>{config.name}<div className="mono muted">{config.id}</div></td>
          <td>{config.login}<div className="muted">ID {config.accountId}</div></td>
          <td>{config.credentialAvailable ? 'Secret 已保存（有效性未确认）' : '凭据缺失，不可接入'}</td>
          <td>{config.workers.length ? config.workers.map((id) => <div key={id}><Link to={`/environments/${encodeURIComponent(id)}`}>{id}</Link></div>) : '无'}</td>
          <td className="table-actions"><div className="row">
            <button className="btn btn-small" disabled={busy} onClick={async () => {
              setBusy(true); setError(null);
              try { const checked = await checkGitHubConfig(config.id); setNotice(`当前账号检查通过：${checked.login}（ID ${checked.accountId}）。未验证仓库权限或 worker 投影。`); }
              catch (err) { setError(err); } finally { setBusy(false); }
            }}><Icon name="refresh" size={14} />检查账号</button>
            <button className="btn btn-small" disabled={busy} onClick={() => { setPat(''); setError(null); setEditing(config); }}><Icon name="edit" size={14} />更换 PAT</button>
            <button className="btn btn-small btn-danger" disabled={busy || config.workers.length > 0} onClick={() => { setError(null); setDeleting(config); }}><Icon name="trash" size={14} />删除</button>
          </div></td>
        </tr>)}</tbody></table></div>
      <p className="muted">轮换影响所有引用者。平台断开/删除不等于 GitHub 撤销；需要立即使旧 PAT 无效，请在 GitHub 撤销。受管入口不阻止用户显式覆盖 helper、绝对路径或自带凭据。</p>
    </section>
    {editing ? <Dialog title={editing === 'new' ? '新建 GitHub 配置' : `更换 ${editing.name} 的 PAT`} dismissDisabled={busy} onDismiss={dismiss}>
      {protection}
      <div className="stack">
        {editing === 'new' ? <label className="form-field">名称<input value={name} disabled={busy} maxLength={256} onChange={(event) => setName(event.target.value)} autoComplete="off" /></label> : <p>必须属于 {editing.login}（ID {editing.accountId}）。影响全部引用环境：{editing.workers.join('、') || '无'}。不重启 Pod/Paseo，不升级程序；Kubernetes 投影最终一致，不保证立即传播或在途刷新。</p>}
        <label className="form-field">PAT<input type="password" value={pat} disabled={busy} onChange={(event) => setPat(event.target.value)} autoComplete="new-password" spellCheck={false} /></label>
        <ErrorBanner error={error} />
        <div className="dialog-actions">
          <button className="btn" disabled={busy} onClick={dismiss}>取消</button>
          <button className="btn btn-primary" disabled={busy || !pat || (editing === 'new' && !name.trim())} onClick={() => void save()}>{busy ? '检查并保存中…' : '检查账号并保存'}</button>
        </div>
      </div>
    </Dialog> : null}
    {deleting ? <Dialog title="删除 GitHub 配置" dismissDisabled={busy} onDismiss={() => setDeleting(null)}>
      <div className="stack">
        <p>删除 {deleting.name} 及平台 Secret；不在 GitHub 撤销 PAT。被引用时服务器仍会拒绝。</p>
        <ErrorBanner error={error} />
        <div className="dialog-actions">
          <button className="btn" disabled={busy} onClick={() => setDeleting(null)}>取消</button>
          <button className="btn btn-danger" disabled={busy} onClick={async () => {
            setBusy(true); setError(null);
            try { await deleteGitHubConfig(deleting.id); setDeleting(null); await configs.refetch(); }
            catch (err) { setError(err); } finally { setBusy(false); }
          }}>确认删除</button>
        </div>
      </div>
    </Dialog> : null}
  </div>;
}
