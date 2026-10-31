import { useEffect, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import { ApiError, type Schemas } from '../../api/client';
import { cancelGitHubAuthorization, checkGitHubConfig, deleteGitHubConfig, getGitHubAuthorization, listGitHubConfigs, startGitHubAuthorization } from './connections/api';
import { Dialog, ErrorBanner, Icon, Loading } from '../../shared/ui';
import './config-pages.css';
import './external-cli.css';

const STATUS: Record<Schemas['GitHubAuthorization']['state'], string> = {
  starting: '正在发起', waiting: '等待网页授权', checking: '正在核验账号与权限', saving: '正在保存凭据',
  succeeded: '凭据已保存', failed: '授权失败', cancelled: '已取消', expired: '已过期', unconfirmed: '保存未确认',
};
function active(state: Schemas['GitHubAuthorization']['state']) {
  return state === 'starting' || state === 'waiting' || state === 'checking' || state === 'saving';
}

export default function ExternalCLI() {
  const configs = useQuery({ queryKey: ['github-configs'], queryFn: listGitHubConfigs });
  const [editing, setEditing] = useState<Schemas['GitHubConfig'] | 'new' | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [deleting, setDeleting] = useState<Schemas['GitHubConfig'] | null>(null);

  return <div className="page">
    <div className="page-head"><h2>外部 CLI</h2><button className="btn btn-primary" disabled={busy} onClick={() => setEditing('new')}><Icon name="plus" size={15} />新建 GitHub 配置</button></div>
    <nav className="config-tabs" aria-label="外部 CLI"><button type="button" className="config-tab active" aria-current="page">GitHub CLI</button></nav>
    <section className="stack" aria-label="GitHub CLI">
      {configs.isPending ? <Loading /> : null}
      <ErrorBanner error={error ?? configs.error} />
      <div className="table-scroll"><table className="table github-config-table"><thead><tr><th>命名配置</th><th>账号</th><th>凭据存储</th><th>引用环境</th><th className="table-actions">操作</th></tr></thead>
        <tbody>{configs.data?.items.map((config) => <tr key={config.id}>
          <td>{config.name}<div className="mono muted">{config.id}</div></td>
          <td>{config.login || '—'}<div className="muted">{config.accountId ? `ID ${config.accountId}` : '未绑定'}</div></td>
          <td>{config.credentialAvailable ? 'Secret 已保存' : '待授权'}</td>
          <td>{config.workers.length ? config.workers.map((id) => <div key={id}><Link to={`/environments/${encodeURIComponent(id)}`}>{id}</Link></div>) : '无'}</td>
          <td className="table-actions"><div className="row">
            <button className="btn btn-small" disabled={busy || !config.credentialAvailable} onClick={async () => {
              setBusy(true); setError(null);
              try { await checkGitHubConfig(config.id); await configs.refetch(); }
              catch (err) { setError(err); } finally { setBusy(false); }
            }}><Icon name="refresh" size={14} />检查账号</button>
            <button className="btn btn-small" disabled={busy} onClick={() => setEditing(config)}><Icon name="edit" size={14} />{config.credentialAvailable ? '重新授权' : '网页授权'}</button>
            <button className="btn btn-small btn-danger" disabled={busy || config.workers.length > 0} onClick={() => { setError(null); setDeleting(config); }}><Icon name="trash" size={14} />删除</button>
          </div></td>
        </tr>)}</tbody></table></div>
    </section>
    {editing ? <AuthorizationDialog target={editing} onClose={() => { setEditing(null); void configs.refetch(); }} /> : null}
    {deleting ? <Dialog title="删除 GitHub 配置" dismissDisabled={busy} onDismiss={() => setDeleting(null)}>
      <div className="stack">
        <div className="form-field"><span>配置</span><strong>{deleting.name}</strong></div>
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

function AuthorizationDialog({ target, onClose }: { target: Schemas['GitHubConfig'] | 'new'; onClose: () => void }) {
  const client = useQueryClient();
  const [id] = useState(() => crypto.randomUUID());
  const [name, setName] = useState('');
  const [started, setStarted] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const key = ['github-authorization', id];
  const attempt = useQuery({
    queryKey: key, queryFn: () => getGitHubAuthorization(id), enabled: started, retry: false,
    refetchInterval: (query) => !query.state.error && query.state.data && active(query.state.data.state) ? 1000 : false,
  });
  const missing = attempt.error instanceof ApiError && attempt.error.status === 404;
  const result = missing ? undefined : attempt.data;
  useEffect(() => {
    if (result) setError(null);
    if (result && !active(result.state)) void client.invalidateQueries({ queryKey: ['github-configs'] });
  }, [client, result?.state]);

  async function close() {
    if (!started || missing || (result && !active(result.state))) { onClose(); return; }
    setBusy(true); setError(null);
    try {
      const cancelled = await cancelGitHubAuthorization(id);
      client.setQueryData(key, cancelled);
      if (cancelled.state === 'cancelled' || cancelled.state === 'expired' || cancelled.state === 'failed') onClose();
    } catch (err) { setError(err); }
    finally { setBusy(false); }
  }

  async function start() {
    setBusy(true); setError(null);
    try {
      const accepted = await startGitHubAuthorization(id, target === 'new' ? { name } : { configId: target.id });
      client.setQueryData(key, accepted);
      setStarted(true);
    } catch (err) {
      setError(err);
      // A transport/5xx failure may follow dispatch. Only GET/DELETE may follow;
      // never retry PUT automatically or silently create another attempt.
      if (!(err instanceof ApiError) || err.status >= 500) setStarted(true);
    } finally { setBusy(false); }
  }

  return <Dialog title={target === 'new' ? '新建 GitHub 配置' : `授权 ${target.name}`} dismissDisabled={busy || result?.state === 'saving'} onDismiss={() => void close()}>
    <div className="stack">
      {target === 'new' ? <label className="form-field">名称<input value={name} disabled={busy || started} maxLength={256} onChange={(event) => setName(event.target.value)} autoComplete="off" /></label> : null}
      <table className="table"><tbody>
        <tr><th>应用</th><td>GitHub CLI</td></tr>
        <tr><th>请求权限</th><td className="mono">repo, read:org, gist</td></tr>
        <tr><th>仓库范围</th><td>OAuth repo（非细粒度 PAT 限定仓库）</td></tr>
        <tr><th>组织 / SSO</th><td>GitHub 审批及现有仓库权限</td></tr>
        {target !== 'new' ? <><tr><th>账号</th><td>{target.login || '—'} · ID {target.accountId || '—'}</td></tr><tr><th>共享环境</th><td>{target.workers.length}</td></tr></> : null}
        {started ? <tr><th>本次授权</th><td role="status">{result ? STATUS[result.state] : '结果未确认'}</td></tr> : null}
        {result?.grantedScopes ? <tr><th>实际权限</th><td className="mono">{result.grantedScopes.join(', ')}</td></tr> : null}
      </tbody></table>
      {result?.user_code && result.verification_uri ? <div className="form-field"><span>验证码</span><strong className="mono">{result.user_code}</strong><a href={result.verification_uri} target="_blank" rel="noreferrer">{result.verification_uri}</a></div> : null}
      <ErrorBanner error={error ?? attempt.error ?? (result?.error ? new Error(result.error) : null)} />
      <div className="dialog-actions">
        <button className="btn" disabled={busy || result?.state === 'saving'} onClick={() => void close()}>{!started || (result && active(result.state)) ? '取消' : '关闭'}</button>
        {!started ? <button className="btn btn-primary" disabled={busy || (target === 'new' && !name.trim())} onClick={() => void start()}>网页授权</button> : <button className="btn" disabled={busy || attempt.isFetching} onClick={() => { setError(null); void attempt.refetch(); }}>刷新状态</button>}
      </div>
    </div>
  </Dialog>;
}
