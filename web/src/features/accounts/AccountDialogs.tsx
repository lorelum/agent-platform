import { useState } from 'react';
import { Link } from 'react-router-dom';
import type { Schemas } from '@/api/client';
import { apiSend } from '@/api/client';
import type { Account } from '@/api/auth';
import { statusLabel } from '@/components/Badge';
import { CopyButton } from '@/components/Button';
import { ErrorBanner, FeedbackBanner, useToast } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Dialog } from '@/components/Overlay';

export const usernamePattern = '[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}';

export function validPassword(password: string) {
  const bytes = new TextEncoder().encode(password).length;
  return bytes >= 12 && bytes <= 72;
}

export type UserAction =
  | { mode: 'create' }
  | { mode: 'confirm-disable'; user: Account }
  | { mode: 'confirm-enable'; user: Account }
  | { mode: 'confirm-reset'; user: Account }
  | { mode: 'issued'; user: Account; issued: Schemas['PasswordIssue']; created?: boolean }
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
  onTransition,
  onClose,
  onSaved,
}: {
  action: UserAction;
  onTransition: (next: UserAction) => void;
  onClose: () => void;
  onSaved: () => void;
}) {
  const toast = useToast();
  const [username, setUsername] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const issued = action.mode === 'issued' ? action.issued : null;
  const effects = action.mode === 'effects' ? action.result : null;

  const title =
    action.mode === 'create'
      ? '创建用户'
      : action.mode === 'confirm-disable'
        ? `禁用账号「${action.user.username}」？`
        : action.mode === 'confirm-enable'
          ? `启用账号「${action.user.username}」？`
          : action.mode === 'confirm-reset'
            ? `重置「${action.user.username}」的密码？`
            : action.mode === 'issued'
              ? action.created
                ? '创建用户'
                : `重置密码 · ${action.user.username}`
              : `${action.result.user.enabled ? '启用结果' : '禁用结果'} · ${action.user.username}`;
  const exceptions = effects?.workers.filter(workerNeedsAttention) ?? [];

  async function confirmAction() {
    if (busy) return;
    if (action.mode === 'confirm-reset') {
      setBusy(true);
      setError(null);
      try {
        const result = await apiSend<Schemas['PasswordIssue']>(
          `/v1/users/${encodeURIComponent(action.user.id)}/password`,
          'POST',
          {},
        );
        onSaved();
        onTransition({ mode: 'issued', user: action.user, issued: result });
      } catch (err) {
        setError(err);
      } finally {
        setBusy(false);
      }
      return;
    }
    if (action.mode === 'confirm-disable' || action.mode === 'confirm-enable') {
      const enabled = action.mode === 'confirm-enable';
      setBusy(true);
      setError(null);
      try {
        const result = await apiSend<Schemas['UserEnabledResult']>(
          `/v1/users/${encodeURIComponent(action.user.id)}`,
          'PATCH',
          { enabled } satisfies Schemas['SetUserEnabledRequest'],
        );
        onSaved();
        if (result.error || result.workers.length > 0) {
          onTransition({ mode: 'effects', user: action.user, result });
        } else {
          toast.success(
            enabled ? `已启用账号「${action.user.username}」` : `已禁用账号「${action.user.username}」`,
          );
          onClose();
        }
      } catch (err) {
        setError(err);
      } finally {
        setBusy(false);
      }
    }
  }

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
      ) : action.mode === 'confirm-disable' || action.mode === 'confirm-enable' || action.mode === 'confirm-reset' ? (
        <div className="stack">
          <p className="muted">
            {action.mode === 'confirm-disable'
              ? '禁用后将立即吊销该用户的全部登录会话，并自动释放（休眠）其运行中的常驻环境。'
              : action.mode === 'confirm-enable'
                ? '启用后将重新允许该用户登录，并唤醒此前因账号禁用而休眠的环境。'
                : '将立即吊销该用户现有全部登录会话，并生成一次性临时密码（首次登录后必须重新设置密码）。'}
          </p>
          {error ? <ErrorBanner error={error} /> : null}
          <div className="dialog-actions">
            <button type="button" className="btn" disabled={busy} onClick={onClose}>
              取消
            </button>
            <button
              type="button"
              className={`btn ${action.mode === 'confirm-enable' ? 'btn-primary' : 'btn-danger'}`}
              disabled={busy}
              onClick={() => void confirmAction()}
            >
              {busy
                ? action.mode === 'confirm-disable'
                  ? '禁用中…'
                  : action.mode === 'confirm-enable'
                    ? '启用中…'
                    : '重置中…'
                : action.mode === 'confirm-disable'
                  ? '确认禁用'
                  : action.mode === 'confirm-enable'
                    ? '确认启用'
                    : '确认重置密码'}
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
              const result = await apiSend<Schemas['PasswordIssue']>('/v1/users', 'POST', {
                username,
              } satisfies Schemas['RenameAccountRequest']);
              onSaved();
              onTransition({ mode: 'issued', user: result.user, issued: result, created: true });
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
