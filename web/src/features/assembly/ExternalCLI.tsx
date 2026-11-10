import { useEffect, useState, type ReactNode } from 'react';
import { useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import { UserCircleCheck } from '@phosphor-icons/react';
import { ApiError, isRecord, type Schemas } from '../../api/client';
import { cancelGitHubAuthorization, checkGitHubConfig, deleteGitHubConfig, getGitHubAuthorization, listGitHubConfigs, startGitHubAuthorization } from './connections/api';
import { CopyButton, Dialog, EmptyState, ErrorBanner, Field, Icon, Loading } from '../../shared/ui';
import './config-pages.css';
import './external-cli.css';
import LarkCLI from './LarkCLI';

const STATUS: Record<Schemas['GitHubAuthorization']['state'], string> = {
  starting: '正在发起', waiting: '等待网页授权', checking: '正在核验账号与权限', saving: '正在保存凭据',
  succeeded: '凭据已保存', failed: '授权失败', cancelled: '已取消', expired: '已过期', unconfirmed: '保存未确认',
};
function active(state: Schemas['GitHubAuthorization']['state']) {
  return state === 'starting' || state === 'waiting' || state === 'checking' || state === 'saving';
}

function invalidateGitHubDetails(client: QueryClient, configId: string) {
  return client.invalidateQueries({
    queryKey: ['environment'],
    predicate: ({ state }) => isRecord(state.data) && isRecord(state.data.github) && state.data.github.id === configId,
  });
}

function AccountCheckButton({ disabled, onCheck }: { disabled: boolean; onCheck: () => Promise<boolean> }) {
  const [state, setState] = useState<'idle' | 'checking' | 'succeeded' | 'failed'>('idle');
  useEffect(() => {
    if (state !== 'succeeded' && state !== 'failed') return;
    const timer = window.setTimeout(() => setState('idle'), 2000);
    return () => window.clearTimeout(timer);
  }, [state]);
  return <button className="btn btn-small operation-feedback" data-state={state} aria-live="polite" aria-busy={state === 'checking'} disabled={disabled || state === 'checking'} onClick={async () => {
    setState('checking');
    setState(await onCheck() ? 'succeeded' : 'failed');
  }}>
    <UserCircleCheck size={14} weight="regular" className="icon" aria-hidden="true" />
    {state === 'checking' ? '检查中…' : state === 'succeeded' ? '检查成功' : state === 'failed' ? '检查失败' : '检查账号'}
  </button>;
}

export default function ExternalCLI() {
  const [tab, setTab] = useState<'github' | 'lark'>('github');
  const renderHeader = (action: ReactNode) => <>
    <div className="page-head"><h2>外部 CLI</h2>{action}</div>
    <nav className="config-tabs" aria-label="外部 CLI">
      <button type="button" className={`config-tab${tab === 'github' ? ' active' : ''}`} aria-current={tab === 'github' ? 'page' : undefined} onClick={() => setTab('github')}>GitHub CLI</button>
      <button type="button" className={`config-tab${tab === 'lark' ? ' active' : ''}`} aria-current={tab === 'lark' ? 'page' : undefined} onClick={() => setTab('lark')}>Lark CLI</button>
    </nav>
  </>;
  return <div className="page">
    {tab === 'github' ? <GitHubCLI renderHeader={renderHeader} /> : <LarkCLI renderHeader={renderHeader} />}
  </div>;
}

function GitHubCLI({ renderHeader }: { renderHeader: (action: ReactNode) => ReactNode }) {
  const client = useQueryClient();
  const configs = useQuery({ queryKey: ['github-configs'], queryFn: listGitHubConfigs });
  const [editing, setEditing] = useState<Schemas['GitHubConfig'] | 'new' | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [deleting, setDeleting] = useState<Schemas['GitHubConfig'] | null>(null);
  const empty = configs.isSuccess && configs.data.items.length === 0;

  return <>
    {renderHeader(!empty ? <button className="btn btn-primary" disabled={busy} onClick={() => setEditing('new')}><Icon name="plus" size={15} />新建 GitHub 配置</button> : null)}
    <section className="stack" aria-label="GitHub CLI">
      <ErrorBanner error={error ?? configs.error} />
      {configs.isPending ? <Loading /> : empty ? (
        <EmptyState icon="terminal">
          <strong>暂无 GitHub 配置</strong>
          <p>集中管理 GitHub 授权配置，按需关联到环境。</p>
          <button type="button" className="btn btn-primary" disabled={busy} onClick={() => setEditing('new')}>
            <Icon name="plus" size={15} />新建 GitHub 配置
          </button>
        </EmptyState>
      ) : configs.data?.items.length ? (
      <div className="table-scroll"><table className="table github-config-table"><thead><tr><th>命名配置</th><th>账号</th><th>凭据存储</th><th>引用环境</th><th className="table-actions">操作</th></tr></thead>
        <tbody>{configs.data?.items.map((config) => <tr key={config.id}>
          <td>{config.name}<div className="mono muted">{config.id}</div></td>
          <td>{config.login || '—'}<div className="muted">{config.accountId ? `ID ${config.accountId}` : '未绑定'}</div></td>
          <td>{config.credentialAvailable ? 'Secret 已保存' : '待授权'}</td>
          <td>{config.workers.length ? config.workers.map((id) => <div key={id}><Link to={`/environments/${encodeURIComponent(id)}`}>{id}</Link></div>) : '无'}</td>
          <td className="table-actions"><div className="row">
            <AccountCheckButton disabled={busy || !config.credentialAvailable} onCheck={async () => {
              setBusy(true); setError(null);
              try {
                await checkGitHubConfig(config.id);
                void invalidateGitHubDetails(client, config.id);
                await configs.refetch();
                return true;
              } catch (err) {
                setError(err);
                return false;
              } finally { setBusy(false); }
            }} />
            <button className="btn btn-small" disabled={busy} onClick={() => setEditing(config)}><Icon name="edit" size={14} />{config.credentialAvailable ? '重新授权' : '网页授权'}</button>
            <button className="btn btn-small btn-danger" disabled={busy || config.workers.length > 0} onClick={() => { setError(null); setDeleting(config); }}><Icon name="trash" size={14} />删除</button>
          </div></td>
        </tr>)}</tbody></table></div>
      ) : null}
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
  </>;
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
    if (result && !active(result.state)) {
      void client.invalidateQueries({ queryKey: ['github-configs'] });
      void invalidateGitHubDetails(client, result.configId);
    }
  }, [client, result?.state, result?.configId]);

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
      <div className="field-grid github-auth-details">
        <Field label="应用">GitHub CLI</Field>
        <Field label="仓库范围">OAuth repo</Field>
        <Field label="请求权限"><span className="mono">repo, read:org, gist</span></Field>
        <Field label="组织 / SSO">GitHub 审批及现有仓库权限</Field>
        {target !== 'new' ? <><Field label="账号">{target.login || '—'} · ID {target.accountId || '—'}</Field><Field label="共享环境">{target.workers.length}</Field></> : null}
        {result?.grantedScopes ? <div className="span-2"><Field label="实际权限"><span className="mono">{result.grantedScopes.join(', ')}</span></Field></div> : null}
      </div>
      {started ? <div><span className="badge" role="status">{result ? STATUS[result.state] : '结果未确认'}</span></div> : null}
      {result?.user_code && result.verification_uri ? (
        <div className="github-device-code">
          <span className="field-label">验证码</span>
          <div className="github-device-code-value">
            <strong className="mono">{result.user_code}</strong>
            <CopyButton value={result.user_code} label="复制验证码" />
          </div>
          <a className="github-verification-link" href={result.verification_uri} target="_blank" rel="noreferrer">
            {result.verification_uri}<Icon name="external" size={15} />
          </a>
        </div>
      ) : null}
      <ErrorBanner error={error ?? attempt.error ?? (result?.error ? new Error(result.error) : null)} />
      <div className="dialog-actions">
        <button className="btn" disabled={busy || result?.state === 'saving'} onClick={() => void close()}>{!started || (result && active(result.state)) ? '取消' : '关闭'}</button>
        {!started ? <button className="btn btn-primary" disabled={busy || (target === 'new' && !name.trim())} onClick={() => void start()}>网页授权</button> : <button className="btn" disabled={busy || attempt.isFetching} onClick={() => { setError(null); void attempt.refetch(); }}>刷新状态</button>}
      </div>
    </div>
  </Dialog>;
}
