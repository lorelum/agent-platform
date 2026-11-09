import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { CopyButton, Dialog, ErrorBanner, Field, Icon, Loading } from '../../shared/ui';
import { checkWorkerLark, getWorkerLark, larkAuthorization, logoutWorkerLark } from './lark-api';
import './external-cli.css';

const LABELS: Record<string, string> = {
  ready: '可用', unavailable: '未交付', unknown: '未确认', configured: '已配置', selected: '已选择', not_projected: '未投影', unconfirmed: '未确认', not_running: '未运行',
  current: '已更新', pending: '待更新', missing: '未登录', not_configured: '未配置', needs_refresh: '待原生刷新', verify_failed: '验证失败', error: '异常',
  starting: '正在发起', waiting: '等待授权', succeeded: '成功', partial: '权限不完整', completed: '已完成', failed: '失败', cancelled: '已取消', expired: '已过期',
};

export function LarkPanel({ id, running }: { id: string; running: boolean }) {
  const client = useQueryClient();
  const native = useQuery({ queryKey: ['worker-lark', id], queryFn: () => getWorkerLark(id) });
  const [login, setLogin] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [receipt, setReceipt] = useState('');
  const state = native.data;
  async function check(identity: 'bot' | 'user') {
    setBusy(true); setError(null);
    try { client.setQueryData(['worker-lark', id], await checkWorkerLark(id, identity)); }
    catch (err) { setError(err); } finally { setBusy(false); }
  }
  return <section className="card stack">
    <div className="section-head"><h3>Lark CLI</h3><button className="btn btn-small" disabled={busy || native.isFetching} onClick={() => { setReceipt(''); void native.refetch(); }}><Icon name="refresh" size={14} />刷新状态</button></div>
    <ErrorBanner error={error ?? native.error} />
    {receipt ? <span className="badge">{receipt}</span> : null}
    {state ? <>
      <div className="field-grid">
        <Field label="应用配置"><span className="mono">{state.configId || '未关联'}</span></Field>
        <Field label="程序">{LABELS[state.program]}{state.version ? ` · ${state.version}` : ''}</Field>
        <Field label="原生应用"><span className="mono">{state.appId || '—'}</span> · {LABELS[state.application]}</Field>
        <Field label="Secret 投影">{LABELS[state.secretProjection]}</Field><Field label="密钥实际采用">{LABELS[state.adoption]}</Field><Field label="默认身份">{state.defaultAs === 'bot' ? 'bot' : '未确认'}</Field>
      </div>
      <div className="table-scroll"><table className="table"><thead><tr><th>身份</th><th>状态</th><th>验证</th><th>到期时间</th><th className="table-actions">操作</th></tr></thead><tbody>
        {(['bot', 'user'] as const).map((identity) => <tr key={identity}>
          <td>{identity}{identity === 'user' && state.user.userName ? <div className="muted">{state.user.userName}</div> : null}</td>
          <td>{LABELS[state[identity].status]}</td><td>{state[identity].verified === undefined ? '未验证' : state[identity].verified ? '成功' : '失败'}</td><td>{state[identity].expiresAt || '—'}</td>
          <td className="table-actions"><div className="row">
            <button className="btn btn-small" disabled={busy || !running || state.defaultAs !== 'bot'} onClick={() => void check(identity)}>只读验证</button>
            {identity === 'user' ? <>
              <button className="btn btn-small" disabled={busy || !running || state.busy || state.defaultAs !== 'bot'} onClick={() => setLogin(true)}>用户授权</button>
              <button className="btn btn-small" disabled={busy || !running || state.busy || state.user.status === 'missing'} onClick={async () => {
                setBusy(true); setError(null);
                try { const out = await logoutWorkerLark(id); client.setQueryData(['worker-lark', id], out); setReceipt(`本地退出${LABELS[out.logout ?? 'unknown']}`); }
                catch (err) { setError(err); } finally { setBusy(false); }
              }}>本地退出</button>
            </> : null}
          </div></td>
        </tr>)}
      </tbody></table></div>
      {state.user.scope ? <Field label="用户 Scopes"><span className="mono">{state.user.scope}</span></Field> : null}
      {state.user.refreshExpiresAt ? <Field label="刷新期限">{state.user.refreshExpiresAt}</Field> : null}
      {state.call ? <Field label={`${state.callIdentity ?? 'bot'} 只读调用`}>{LABELS[state.call]}{state.errorCode !== undefined ? ` · ${state.errorCode}` : ''}</Field> : null}
      {state.errorType ? <Field label="调用错误">{state.errorType}</Field> : null}
      {state.missingScopes?.length ? <Field label="缺失权限">{state.missingScopes.join(' ')}</Field> : null}
    </> : native.isPending ? <Loading /> : null}
    {login ? <LoginDialog worker={id} onClose={() => { setLogin(false); void native.refetch(); }} /> : null}
  </section>;
}
function LoginDialog({ worker, onClose }: { worker: string; onClose: () => void }) {
  const [id] = useState(() => crypto.randomUUID());
  const [scopes, setScopes] = useState('');
  const [started, setStarted] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const client = useQueryClient();
  const key = ['lark-authorization', worker, id];
  const attempt = useQuery({ queryKey: key, queryFn: () => larkAuthorization(worker, id, 'GET'), enabled: started && !busy, refetchInterval: (query) => !query.state.data || ['starting', 'waiting'].includes(query.state.data.state) ? 1500 : false, retry: false });
  const result = attempt.data;
  async function close() {
    if (!started) { onClose(); return; }
    setBusy(true); setError(null);
    try { const out = await larkAuthorization(worker, id, 'DELETE'); client.setQueryData(key, out); if (out.native) client.setQueryData(['worker-lark', worker], out.native); onClose(); }
    catch (err) { setError(err); } finally { setBusy(false); }
  }
  return <Dialog title="Lark 用户授权" onDismiss={() => void close()} dismissDisabled={busy}><div className="stack">
    <label className="form-field"><span>Scopes</span><textarea value={scopes} rows={3} onChange={(event) => setScopes(event.target.value)} disabled={started || busy} /></label>
    <ErrorBanner error={error ?? attempt.error} />
    {result ? <Field label="授权状态">{LABELS[result.state]}</Field> : null}
    {result?.userCode ? <div className="github-device-code"><span className="field-label">验证码</span><div className="github-device-code-value"><strong className="mono">{result.userCode}</strong><CopyButton value={result.userCode} label="复制验证码" /></div>{result.verificationUri ? <a className="github-verification-link" href={result.verificationUri} target="_blank" rel="noreferrer">打开授权页面</a> : null}</div> : result?.verificationUri ? <a href={result.verificationUri} target="_blank" rel="noreferrer">打开授权页面</a> : null}
    {result?.granted ? <Field label="已授权">{result.granted.join(' ') || '无'}</Field> : null}{result?.missing?.length ? <Field label="缺失权限">{result.missing.join(' ')}</Field> : null}
    {result?.refreshTokenIssued !== undefined ? <Field label="可刷新">{result.refreshTokenIssued ? '是' : '否'}</Field> : null}
    {result?.reason ? <Field label="操作结果">{result.reason}</Field> : null}
    {result?.native ? <Field label="原生用户状态">{LABELS[result.native.user.status]}</Field> : null}
    <div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => void close()}>{started && (!result || ['starting', 'waiting'].includes(result.state)) ? '取消授权' : '关闭'}</button>{!started ? <button className="btn btn-primary" disabled={busy || !scopes.trim()} onClick={async () => {
      setStarted(true); setBusy(true); setError(null);
      try { const out = await larkAuthorization(worker, id, 'PUT', scopes.trim().split(/[\s,]+/)); client.setQueryData(key, out); }
      catch (err) { setError(err); } finally { setBusy(false); }
    }}>开始授权</button> : null}</div>
  </div></Dialog>;
}
