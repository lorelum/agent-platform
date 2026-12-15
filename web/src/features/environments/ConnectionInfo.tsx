import { useEffect, useState } from 'react';
import type { Schemas } from '@/api/client';
import { authedFetch, readJson } from '@/api/client';
import { CopyButton } from '@/components/Button';
import { ErrorBanner } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { Dialog } from '@/components/Overlay';
import { formatNativeLogin } from './native-login';

export function ConnectionInfo({ id, primary = false }: { id: string; primary?: boolean }) {
  const [open, setOpen] = useState(false);
  return (
    <>
      <button type="button" className={primary ? 'btn btn-primary' : 'btn'} onClick={() => setOpen(true)}>
        <Icon name="external" size={14} /> 连接信息
      </button>
      {open ? <ConnectionDialog key={id} id={id} close={() => setOpen(false)} /> : null}
    </>
  );
}

function ConnectionDialog({ id, close }: { id: string; close: () => void }) {
  const [value, setValue] = useState<Schemas['ContainerConnection'] | null>(null);
  const [busy, setBusy] = useState(true);
  const [error, setError] = useState<unknown>(null);
  const [visible, setVisible] = useState(false);
  const login = formatNativeLogin(value?.url);

  useEffect(() => {
    const request = new AbortController();
    async function load() {
      try {
        const next = await readJson<Schemas['ContainerConnection']>(
          await authedFetch(`/v1/containers/${encodeURIComponent(id)}/connection`, { signal: request.signal }),
        );
        if (!request.signal.aborted) setValue(next);
      } catch (err) {
        if (!request.signal.aborted) setError(err);
      } finally {
        if (!request.signal.aborted) setBusy(false);
      }
    }
    void load();
    return () => request.abort();
  }, [id]);

  return (
    <Dialog title="Paseo 连接信息" size="compact" onDismiss={close}>
      <ErrorBanner error={error} />
      {busy ? (
        <p className="muted small" role="status">
          读取中…
        </p>
      ) : null}
      {value ? (
        <div className="stack">
          <div className="form-field">
            <div className="form-label-row">
              <span>连接地址</span>
              {login ? (
                <span className="chip">
                  Paseo Desktop：{login.ssl ? '开启 SSL' : '关闭 SSL'}
                </span>
              ) : null}
            </div>
            <div className="copy-field">
              <code className="copy-field-value" title={login?.authority ?? '未配置外部入口'}>
                {login?.authority ?? '未配置外部入口'}
              </code>
              {login ? (
                <div className="copy-field-actions">
                  <CopyButton value={login.authority} label="复制连接地址" />
                </div>
              ) : null}
            </div>
          </div>

          <div className="form-field">
            <label htmlFor="connection-password">连接密码</label>
            <div
              className="copy-field"
              onBlur={(event) => {
                if (!event.currentTarget.contains(event.relatedTarget)) setVisible(false);
              }}
            >
              <input
                id="connection-password"
                readOnly
                autoComplete="off"
                type={visible ? 'text' : 'password'}
                value={value.password}
              />
              <div className="copy-field-actions">
                <button
                  type="button"
                  className="btn btn-ghost btn-icon-only btn-small"
                  aria-label={visible ? '隐藏密码' : '显示密码'}
                  title={visible ? '隐藏密码' : '显示密码'}
                  aria-pressed={visible}
                  onClick={() => setVisible((shown) => !shown)}
                >
                  <Icon name={visible ? 'eye-slash' : 'eye'} size={14} />
                </button>
                <CopyButton value={value.password} label="复制连接密码" />
              </div>
            </div>
          </div>
        </div>
      ) : null}
      <div className="dialog-actions">
        <button type="button" className="btn" onClick={close}>
          关闭
        </button>
      </div>
    </Dialog>
  );
}
