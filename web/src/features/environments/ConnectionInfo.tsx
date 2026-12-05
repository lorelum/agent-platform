import { useState } from 'react';
import { PasswordVisibilityIcon } from '../../shared/PasswordVisibilityIcon';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';
import { CopyButton, Dialog, ErrorBanner, Icon } from '../../shared/ui';
import { formatNativeLogin } from './native-login';

export function ConnectionInfo({ id }: { id: string }) {
  const [open, setOpen] = useState(false);
  const [value, setValue] = useState<Schemas['ContainerConnection'] | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [visible, setVisible] = useState(false);
  const login = formatNativeLogin(value?.url);

  function close() {
    setOpen(false);
    setValue(null);
    setVisible(false);
    setError(null);
  }
  return <>
    <button type="button" className="btn btn-small connection-trigger" onClick={async () => {
      setOpen(true); setBusy(true); setError(null); setValue(null); setVisible(false);
      try { setValue(await readJson<Schemas['ContainerConnection']>(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/connection`))); }
      catch (error) { setError(error); } finally { setBusy(false); }
    }}><Icon name="external" size={14} /> 连接信息</button>
    {open ? <Dialog title="Paseo 连接信息" dismissDisabled={busy} onDismiss={close}><div className="stack">
      <ErrorBanner error={error} />
      {busy ? <p role="status">读取中…</p> : null}
      {value ? <>
        <div className="form-field">
          <span>地址</span>
          <div className="connection-address">
            <code className="connection-value">{login?.authority ?? '未配置外部入口'}</code>
            {login ? <CopyButton value={login.authority} label="复制连接地址" /> : null}
          </div>
          {login ? <small className="muted">Paseo Desktop：{login.ssl ? '开启 SSL' : '关闭 SSL'}</small> : null}
        </div>
        <div className="form-field">
          <label htmlFor="connection-password">密码</label>
          <div className="connection-field" onBlur={(event) => {
            if (!event.currentTarget.contains(event.relatedTarget)) setVisible(false);
          }}>
            <input id="connection-password" className="connection-value connection-password" readOnly autoComplete="off" type={visible ? 'text' : 'password'} value={value.password} />
            <div className="connection-controls">
              <button type="button" className="btn btn-ghost btn-icon-only" aria-label={visible ? '隐藏密码' : '显示密码'} title={visible ? '隐藏密码' : '显示密码'} aria-pressed={visible} onClick={() => setVisible(!visible)}>
                <PasswordVisibilityIcon visible={visible} size={16} />
              </button>
              <CopyButton value={value.password} label="复制连接密码" />
            </div>
          </div>
        </div>
      </> : null}
      <div className="dialog-actions"><button className="btn" disabled={busy} onClick={close}>关闭</button></div>
    </div></Dialog> : null}
  </>;
}
