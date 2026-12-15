import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { CopyButton } from '@/components/Button';
import { ErrorBanner, FeedbackBanner } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Field } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { getWorkerLark, larkAuthorization, logoutWorkerLark } from './lark-api';

const LABELS: Record<string, string> = {
  ready: '已授权',
  unknown: '未确认',
  unconfirmed: '未确认',
  missing: '未授权',
  not_configured: '未授权',
  needs_refresh: '待原生刷新',
  verify_failed: '失效',
  error: '异常',
  starting: '正在发起',
  waiting: '等待授权',
  succeeded: '成功',
  partial: '权限不完整',
  completed: '已完成',
  cancelled: '已取消',
  expired: '已过期',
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
  const native = useQuery({
    queryKey: ['worker-lark', worker],
    queryFn: () => getWorkerLark(worker),
    enabled: Boolean(worker) && !started,
    retry: false,
  });
  const same = config.workers.includes(worker) && native.data?.selection?.id === config.id;
  const key = ['lark-authorization', worker, id];
  const attempt = useQuery({
    queryKey: key,
    queryFn: () => larkAuthorization(worker, id, 'GET'),
    enabled: started && !busy,
    refetchInterval: (query) =>
      !query.state.data || ['starting', 'waiting'].includes(query.state.data.state) ? 1500 : false,
    retry: false,
  });
  const result = attempt.data;
  const waiting = started && (!result || result.state === 'starting' || result.state === 'waiting');
  const blocked =
    native.isSuccess &&
    (!same
      ? '此环境未关联当前应用'
      : native.data.busy
        ? '环境正忙'
        : !native.data.ready
          ? '原生配置未就绪'
          : '');

  async function close() {
    if (!started) {
      onClose();
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const out = await larkAuthorization(worker, id, 'DELETE');
      if (out.native) client.setQueryData(['worker-lark', worker], out.native);
      onClose();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog title={`${config.name} · 用户授权`} onDismiss={() => void close()} dismissDisabled={busy}>
      <div className="stack">
        {!started ? (
          <>
            <FormField label="授权环境">
              <SelectMenu
                ariaLabel="授权环境"
                value={worker}
                options={config.workers.map((workerId) => ({ value: workerId, label: workerId }))}
                onChange={(value) => {
                  setWorker(value);
                  setReceipt('');
                  setError(null);
                }}
                disabled={busy}
              />
            </FormField>
            <div className="card-subtle">
              <div className="kv-grid">
                <Field label="当前用户">
                  {native.isPending
                    ? '读取中…'
                    : native.data
                      ? `${native.data.user.userName || native.data.user.openId || '—'} · ${LABELS[native.data.user.status]}`
                      : '—'}
                </Field>
                {native.data?.user.scope ? <Field label="当前权限">{native.data.user.scope}</Field> : null}
              </div>
            </div>
            <FormField label="申请权限" htmlFor="lark-auth-scopes">
              <textarea
                id="lark-auth-scopes"
                className="textarea"
                value={scopes}
                rows={3}
                placeholder="输入 scope，以空格或逗号分隔"
                onChange={(event) => setScopes(event.target.value)}
                disabled={busy}
              />
            </FormField>
            {blocked ? <FeedbackBanner tone="warning">{blocked}</FeedbackBanner> : null}
          </>
        ) : (
          <div className="section-head">
            <h3>{result ? LABELS[result.state] : error || attempt.error ? '发起结果未确认' : '正在发起授权'}</h3>
            <code className="chip mono">{worker}</code>
          </div>
        )}
        <ErrorBanner error={error ?? (started ? attempt.error : native.error)} />
        {receipt ? (
          <div>
            <span className="badge badge-info">{receipt}</span>
          </div>
        ) : null}
        {waiting && (result?.userCode || result?.verificationUri) ? (
          <div
            className="card-subtle stack-sm"
            style={{
              background: 'var(--info-bg)',
              borderColor: 'color-mix(in srgb, var(--info) 26%, transparent)',
            }}
          >
            {result.userCode ? (
              <>
                <span className="field-label">验证码</span>
                <div className="row" style={{ gap: 12 }}>
                  <strong className="mono" style={{ fontSize: 24, letterSpacing: '0.12em', lineHeight: 1.3 }}>
                    {result.userCode}
                  </strong>
                  <CopyButton value={result.userCode} label="复制验证码" />
                </div>
              </>
            ) : null}
            {result.verificationUri ? (
              <div>
                <a className="btn btn-primary" href={result.verificationUri} target="_blank" rel="noreferrer">
                  <Icon name="external" size={14} />
                  打开授权页面
                </a>
              </div>
            ) : null}
            {result.expiresAt ? (
              <span className="muted small">有效至 {new Date(result.expiresAt).toLocaleString()}</span>
            ) : null}
          </div>
        ) : null}
        {started ? (
          <div className="card-subtle">
            <div className="kv-grid">
              <Field label="申请权限">{result?.scopes?.join(' ') || scopes.trim()}</Field>
              {result?.granted ? <Field label="已授权">{result.granted.join(' ') || '无'}</Field> : null}
              {result?.missing?.length ? <Field label="缺失权限">{result.missing.join(' ')}</Field> : null}
              {result?.refreshTokenIssued !== undefined ? (
                <Field label="可刷新">{result.refreshTokenIssued ? '是' : '否'}</Field>
              ) : null}
              {result?.reason ? <Field label="操作结果">{result.reason}</Field> : null}
              {result?.native ? (
                <Field label="当前用户">
                  {result.native.user.userName || result.native.user.openId || '—'} ·{' '}
                  {LABELS[result.native.user.status]}
                </Field>
              ) : null}
            </div>
          </div>
        ) : null}
        <div className="dialog-actions">
          {!started ? (
            <button
              type="button"
              className="btn"
              style={{ marginRight: 'auto' }}
              disabled={
                busy ||
                !same ||
                native.isPending ||
                native.isError ||
                !native.data ||
                native.data.busy ||
                ['missing', 'not_configured'].includes(native.data.user.status)
              }
              onClick={async () => {
                setBusy(true);
                setError(null);
                setReceipt('');
                try {
                  const out = await logoutWorkerLark(worker);
                  client.setQueryData(['worker-lark', worker], out);
                  setReceipt(`本地退出${LABELS[out.logout ?? 'unknown']}`);
                } catch (err) {
                  setError(err);
                } finally {
                  setBusy(false);
                }
              }}
            >
              本地退出
            </button>
          ) : null}
          <button type="button" className="btn" disabled={busy} onClick={() => void close()}>
            {waiting ? '取消授权' : '关闭'}
          </button>
          {!started ? (
            <button
              type="button"
              className="btn btn-primary"
              disabled={busy || !same || !native.data?.ready || native.data.busy || native.isError || !scopes.trim()}
              onClick={async () => {
                setStarted(true);
                setBusy(true);
                setError(null);
                setReceipt('');
                try {
                  client.setQueryData(key, await larkAuthorization(worker, id, 'PUT', scopes.trim().split(/[\s,]+/)));
                } catch (err) {
                  setError(err);
                } finally {
                  setBusy(false);
                }
              }}
            >
              发起授权
            </button>
          ) : null}
        </div>
      </div>
    </Dialog>
  );
}
