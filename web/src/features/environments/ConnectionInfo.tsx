import { useState } from 'react';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';
import { CopyButton, Dialog, ErrorBanner, Field } from '../../shared/ui';

export function ConnectionInfo({ id }: { id: string }) {
  const [open, setOpen] = useState(false);
  const [value, setValue] = useState<Schemas['ContainerConnection'] | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [visible, setVisible] = useState(false);
  return <>
    <button className="btn btn-small" onClick={async () => {
      setOpen(true); setBusy(true); setError(null); setValue(null); setVisible(false);
      try { setValue(await readJson<Schemas['ContainerConnection']>(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/connection`))); }
      catch (error) { setError(error); } finally { setBusy(false); }
    }}>查看连接信息</button>
    {open ? <Dialog title="Paseo 连接信息" dismissDisabled={busy} onDismiss={() => { setOpen(false); setValue(null); setVisible(false); }}><div className="stack">
      <p className="form-hint">独立连接密码。仅在此处按需读取；释放保留，唤醒后沿用。请勿转发给其他用户。</p>
      <ErrorBanner error={error} />
      {busy ? <p role="status">读取中…</p> : null}
      {value ? <>
        <Field label="地址"><div className="row"><code>{value.url || '未配置外部入口'}</code>{value.url ? <CopyButton value={value.url} /> : null}</div></Field>
        <label className="form-field"><span>密码</span><div className="row"><input readOnly autoComplete="off" type={visible ? 'text' : 'password'} value={value.password} /><button className="btn btn-small" onClick={() => setVisible(!visible)}>{visible ? '隐藏' : '显示'}</button><CopyButton value={value.password} /></div></label>
      </> : null}
      <div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => { setOpen(false); setValue(null); setVisible(false); }}>关闭</button></div>
    </div></Dialog> : null}
  </>;
}
