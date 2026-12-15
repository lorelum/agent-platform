import { useState } from 'react';
import { Link } from 'react-router-dom';
import type { Schemas } from '@/api/client';
import { authedFetch, readJson } from '@/api/client';
import type { Account } from '@/api/auth';
import { statusLabel } from '@/components/Badge';
import { CopyButton } from '@/components/Button';
import { ErrorBanner, FeedbackBanner } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Dialog } from '@/components/Overlay';

export const usernamePattern = '[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}';

export function validPassword(password: string) {
  const bytes = new TextEncoder().encode(password).length;
  return bytes >= 12 && bytes <= 72;
}

export async function send(path: string, method: string, body: unknown) {
  return authedFetch(path, {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
}

export type UserAction =
  | { mode: 'create' }
  | { mode: 'issued'; user: Account; issued: Schemas['PasswordIssue'] }
  | { mode: 'effects'; user: Account; result: Schemas['UserEnabledResult'] };

export function workerNeedsAttention(worker: Schemas['WorkerAccountEffect']) {
  return (
    worker.outcome === 'manual' ||
    worker.outcome === 'busy' ||
    worker.outcome === 'failed' ||
    worker.scale === 'failed' ||
    !!worker.error
  );
}

const OUTCOME_LABEL: Record<Schemas['WorkerAccountEffect']['outcome'], string> = {
  unchanged: '未变化',
  accepted: '已提交',
  busy: '处理中',
  failed: '失败',
  manual: '需手动处理',
};

function outcomeTone(outcome: Schemas['WorkerAccountEffect']['outcome']): string {
  switch (outcome) {
    case 'failed':
    case 'manual':
      return 'badge-error';
    case 'busy':
      return 'badge-warn';
    case 'accepted':
      return 'badge-info';
    default:
      return 'badge-neutral';
  }
}

function scaleSummary(scale?: Schemas['WorkerAccountEffect']['scale']): string {
  if (!scale) return '';
  if (scale === 'requested') return '正在休眠环境';
  if (scale === 'failed') return '休眠失败，请稍后核对';
  return '无需休眠';
}

export function UserDialog({
  action,
  onClose,
  onSaved,
}: {
  action: UserAction;
  onClose: () => void;
  onSaved: () => void;
}) {
  const [username, setUsername] = useState('');
  const [issued, setIssued] = useState<Schemas['PasswordIssue'] | null>(
    action.mode === 'issued' ? action.issued : null,
  );
  const effects = action.mode === 'effects' ? action.result : null;
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const title =
    action.mode === 'create'
      ? '创建用户'
      : action.mode === 'issued'
        ? `重置密码 · ${action.user.username}`
        : `${action.result.user.enabled ? '启用结果' : '禁用结果'} · ${action.user.username}`;
  const exceptions = effects?.workers.filter(workerNeedsAttention) ?? [];

  return (
    <Dialog
      title={title}
      size={effects?.workers.length ? 'wide' : 'compact'}
      onDismiss={onClose}
      dismissDisabled={busy}
    >
      {effects ? (
        <div className="stack">
          <div className="section-head">
            <h3>{effects.user.enabled ? '账号已启用' : '账号已禁用'}</h3>
            <span className="muted small">
              {effects.workers.length} 台环境
              {exceptions.length ? ` · ${exceptions.length} 台需处理` : ''}
            </span>
          </div>
          {effects.error ? <FeedbackBanner tone="danger">{effects.error}</FeedbackBanner> : null}
          {effects.workers.length > 0 ? (
            <div className="table-wrap">
              <table className="table">
                <thead>
                  <tr>
                    <th>环境</th>
                    <th>结果</th>
                    <th>环境状态</th>
                    <th>说明</th>
                  </tr>
                </thead>
                <tbody>
                  {[...exceptions, ...effects.workers.filter((w) => !workerNeedsAttention(w))].map((worker) => {
                    const statusText = worker.status ? statusLabel(worker.status) : '状态待确认';
                    const scaleText = scaleSummary(worker.scale);
                    const stateLine = [statusText, scaleText].filter(Boolean).join(' · ');
                    const detailParts = [
                      worker.restorePending ? '待手动恢复' : '无需恢复',
                      worker.error || '',
                    ].filter(Boolean);
                    return (
                      <tr key={worker.id}>
                        <td style={{ whiteSpace: 'nowrap' }}>
                          <Link
                            to={`/environments/${encodeURIComponent(worker.id)}?scope=management`}
                            className="mono"
                            style={{ color: 'var(--signal)' }}
                          >
                            {worker.id}
                          </Link>
                        </td>
                        <td style={{ whiteSpace: 'nowrap' }}>
                          <span className={`badge ${outcomeTone(worker.outcome)}`}>
                            <span className="badge-dot" aria-hidden="true" />
                            {OUTCOME_LABEL[worker.outcome]}
                          </span>
                        </td>
                        <td>{stateLine}</td>
                        <td>{detailParts.join('；')}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          ) : null}
          <div className="dialog-actions">
            <button type="button" className="btn btn-primary" onClick={onClose}>
              关闭
            </button>
          </div>
        </div>
      ) : issued ? (
        <div className="stack">
          <FeedbackBanner tone="info">
            <span>
              <strong>{issued.user.username}</strong> 的临时密码已生成，首次登录后必须设置个人密码。
            </span>
          </FeedbackBanner>
          <FormField label="临时密码（仅此次显示）" htmlFor="issued-temp-password">
            <div className="copy-field">
              <input
                id="issued-temp-password"
                aria-label="临时密码"
                readOnly
                autoComplete="off"
                value={issued.temporaryPassword}
              />
              <div className="copy-field-actions">
                <CopyButton label="复制临时密码" value={issued.temporaryPassword} />
              </div>
            </div>
          </FormField>
          <FeedbackBanner tone="warning">
            <span>请安全转交给用户。关闭后不能再次查看，遗失时重新重置。</span>
          </FeedbackBanner>
          <div className="dialog-actions">
            <button type="button" className="btn btn-primary" onClick={onClose}>
              完成
            </button>
          </div>
        </div>
      ) : (
        <form
          className="stack"
          onSubmit={async (event) => {
            event.preventDefault();
            if (busy) return;
            setBusy(true);
            setError(null);
            try {
              setIssued(
                await readJson<Schemas['PasswordIssue']>(
                  await send('/v1/users', 'POST', { username } satisfies Schemas['RenameAccountRequest']),
                ),
              );
              onSaved();
            } catch (err) {
              setError(err);
            } finally {
              setBusy(false);
            }
          }}
        >
          <fieldset
            className="stack"
            disabled={busy}
            style={{ border: 0, padding: 0, margin: 0, minWidth: 0 }}
          >
            <FormField
              label="用户名"
              htmlFor="create-username"
              hint="1–64 位英文字母、数字或 . _ -，以字母或数字开头。"
            >
              <input
                id="create-username"
                autoComplete="off"
                autoFocus
                required
                pattern={usernamePattern}
                maxLength={64}
                value={username}
                onChange={(event) => setUsername(event.target.value)}
              />
            </FormField>
            <ErrorBanner error={error} />
            <div className="dialog-actions">
              <button className="btn" type="button" onClick={onClose} disabled={busy}>
                取消
              </button>
              <button type="submit" className="btn btn-primary" disabled={busy}>
                {busy ? '处理中…' : '创建用户'}
              </button>
            </div>
          </fieldset>
        </form>
      )}
    </Dialog>
  );
}
