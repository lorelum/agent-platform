import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { CopyButton, Dialog, ErrorBanner, Field, SelectMenu } from '../../shared/ui';
import { getWorkerLark, larkAuthorization, logoutWorkerLark } from './lark-api';
import './external-cli.css';

const LABELS: Record<string, string> = {
  ready: '已授权', unknown: '未确认', unconfirmed: '未确认', missing: '未授权', not_configured: '未授权', needs_refresh: '待原生刷新', verify_failed: '失效', error: '异常',
  starting: '正在发起', waiting: '等待授权', succeeded: '成功', partial: '权限不完整', completed: '已完成', cancelled: '已取消', expired: '已过期',
};

export function LarkAuthorizationDialog({ config, onClose }: { config: Schemas['LarkConfig']; onClose: () => void }) {
  const [worker, setWorker] = useState(config.workers[0] ?? '');
  const [id] = useState(() => crypto.randomUUID());
  const [scopes, setScopes] = useState('');
  const [started, setStarted] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [receipt, setReceipt] = useState('');
  const client = useQueryClient();
  const native = useQuery({ queryKey: ['worker-lark', worker], queryFn: () => getWorkerLark(worker), enabled: Boolean(worker) && !started, retry: false });
  const same = config.workers.includes(worker) && native.data?.selection?.id === config.id;
  const key = ['lark-authorization', worker, id];
  const attempt = useQuery({ queryKey: key, queryFn: () => larkAuthorization(worker, id, 'GET'), enabled: started && !busy, refetchInterval: (query) => !query.state.data || ['starting', 'waiting'].includes(query.state.data.state) ? 1500 : false, retry: false });
  const result = attempt.data;
  const waiting = started && (!result || result.state === 'starting' || result.state === 'waiting');
  const blocked = native.isSuccess && (!same ? '此环境未关联当前应用' : native.data.busy ? '环境正忙' : !native.data.ready ? '原生配置未就绪' : '');
  async function close() {
    if (!started) { onClose(); return; }
    setBusy(true); setError(null);
    try {
      const out = await larkAuthorization(worker, id, 'DELETE');
      if (out.native) client.setQueryData(['worker-lark', worker], out.native);
      onClose();
    } catch (err) { setError(err); } finally { setBusy(false); }
  }
  return <Dialog title={`${config.name} · 用户授权`} onDismiss={() => void close()} dismissDisabled={busy}><div className="stack">
    {!started ? <>
      <div className="form-field"><span>授权环境</span><SelectMenu ariaLabel="授权环境" value={worker} options={config.workers.map(id => ({ value: id, label: id }))} onChange={value => { setWorker(value); setReceipt(''); setError(null); }} disabled={busy} /></div>
      <Field label="当前用户">{native.isPending ? '读取中…' : native.data ? `${native.data.user.userName || native.data.user.openId || '—'} · ${LABELS[native.data.user.status]}` : '—'}</Field>
      {native.data?.user.scope ? <Field label="当前权限">{native.data.user.scope}</Field> : null}
      <label className="form-field"><span>申请权限</span><textarea value={scopes} rows={3} placeholder="输入 scope，以空格或逗号分隔" onChange={event => setScopes(event.target.value)} disabled={busy} /></label>
      {blocked && <p className="env-form-error" role="status">{blocked}</p>}
    </> : <div className="section-head"><h3>{result ? LABELS[result.state] : error || attempt.error ? '发起结果未确认' : '正在发起授权'}</h3><code className="resource-meta">{worker}</code></div>}
    <ErrorBanner error={error ?? (started ? attempt.error : native.error)} />
    {receipt ? <span className="badge">{receipt}</span> : null}
    {waiting && (result?.userCode || result?.verificationUri) && <div className="github-device-code">
      {result.userCode && <><span className="field-label">验证码</span><div className="github-device-code-value"><strong className="mono">{result.userCode}</strong><CopyButton value={result.userCode} label="复制验证码" /></div></>}
      {result.verificationUri && <a className="btn btn-primary" href={result.verificationUri} target="_blank" rel="noreferrer">打开授权页面</a>}
      {result.expiresAt && <span className="resource-meta">有效至 {new Date(result.expiresAt).toLocaleString()}</span>}
    </div>}
    {started && <Field label="申请权限">{result?.scopes?.join(' ') || scopes.trim()}</Field>}
    {result?.granted ? <Field label="已授权">{result.granted.join(' ') || '无'}</Field> : null}
    {result?.missing?.length ? <Field label="缺失权限">{result.missing.join(' ')}</Field> : null}
    {result?.refreshTokenIssued !== undefined ? <Field label="可刷新">{result.refreshTokenIssued ? '是' : '否'}</Field> : null}
    {result?.reason ? <Field label="操作结果">{result.reason}</Field> : null}
    {result?.native ? <Field label="当前用户">{result.native.user.userName || result.native.user.openId || '—'} · {LABELS[result.native.user.status]}</Field> : null}
    <div className="dialog-actions">
      {!started ? <button className="btn" disabled={busy || !same || native.isPending || native.isError || !native.data || native.data.busy || ['missing', 'not_configured'].includes(native.data.user.status)} onClick={async () => {
        setBusy(true); setError(null); setReceipt('');
        try {
          const out = await logoutWorkerLark(worker);
          client.setQueryData(['worker-lark', worker], out);
          setReceipt(`本地退出${LABELS[out.logout ?? 'unknown']}`);
        } catch (err) { setError(err); } finally { setBusy(false); }
      }}>本地退出</button> : null}
      <button className="btn" disabled={busy} onClick={() => void close()}>{waiting ? '取消授权' : '关闭'}</button>
      {!started ? <button className="btn btn-primary" disabled={busy || !same || !native.data?.ready || native.data.busy || native.isError || !scopes.trim()} onClick={async () => {
        setStarted(true); setBusy(true); setError(null); setReceipt('');
        try { client.setQueryData(key, await larkAuthorization(worker, id, 'PUT', scopes.trim().split(/[\s,]+/))); }
        catch (err) { setError(err); } finally { setBusy(false); }
      }}>发起授权</button> : null}
    </div>
  </div></Dialog>;
}
