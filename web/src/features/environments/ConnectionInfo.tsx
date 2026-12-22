import { useEffect, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { apiGet } from '@/api/client';
import { getSession } from '@/api/auth';
import { queryKeys } from '@/api/queryKeys';
import { CopyButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { Disclosure } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { formatNativeLogin, formatPaseoConnectionUrl } from './native-login';

const GUIDE_DISMISSED_PREFIX = 'ap-paseo-connect-guide-dismissed';

export type CopyPaseoResult =
  | { status: 'copied'; url: string }
  | { status: 'missing_endpoint'; connection: Schemas['ContainerConnection'] }
  | { status: 'clipboard_failed'; url: string; connection: Schemas['ContainerConnection'] };

/** 获取环境连接信息并尝试写入剪贴板；剪贴板受限时返回连接数据以便弹窗兜底。 */
export async function copyPaseoConnectionUrl(id: string): Promise<CopyPaseoResult> {
  const connection = await apiGet<Schemas['ContainerConnection']>(
    `/v1/containers/${encodeURIComponent(id)}/connection`,
  );
  const url = formatPaseoConnectionUrl(connection.url, connection.password);
  if (!url) return { status: 'missing_endpoint', connection };
  try {
    if (!navigator.clipboard?.writeText) {
      return { status: 'clipboard_failed', url, connection };
    }
    await navigator.clipboard.writeText(url);
    return { status: 'copied', url };
  } catch {
    return { status: 'clipboard_failed', url, connection };
  }
}

function readDismissed(storageKey: string | null): boolean {
  if (!storageKey) return false;
  try {
    return window.localStorage.getItem(storageKey) === '1';
  } catch {
    return false;
  }
}

export function ConnectionInfo({
  id,
  name,
  primary = false,
}: {
  id: string;
  name?: string;
  primary?: boolean;
}) {
  const [open, setOpen] = useState(false);
  return (
    <>
      <button type="button" className={primary ? 'btn btn-primary' : 'btn'} onClick={() => setOpen(true)}>
        <Icon name="external" size={14} /> 连接 Paseo
      </button>
      {open ? <ConnectionDialog key={id} id={id} name={name} close={() => setOpen(false)} /> : null}
    </>
  );
}

export function PaseoQuickConnectCard({ id, name }: { id: string; name: string }) {
  const toast = useToast();
  const session = useQuery({ queryKey: queryKeys.session(), queryFn: getSession, staleTime: Infinity });
  const userId = session.data?.id ?? null;
  const storageKey = userId ? `${GUIDE_DISMISSED_PREFIX}:${userId}` : null;
  const [dismissed, setDismissed] = useState(() => readDismissed(storageKey));
  const [copying, setCopying] = useState(false);
  const [dialogState, setDialogState] = useState<{
    defaultShowManual: boolean;
    initialValue?: Schemas['ContainerConnection'];
  } | null>(null);

  useEffect(() => {
    setDismissed(readDismissed(storageKey));
  }, [storageKey]);

  if (dismissed) return null;

  async function onCopyUrl() {
    if (copying) return;
    setCopying(true);
    try {
      const result = await copyPaseoConnectionUrl(id);
      if (result.status === 'copied') {
        toast.success(`已复制「${name}」的 Paseo 连接链接`);
        return;
      }
      if (result.status === 'missing_endpoint') {
        toast.warning('该环境暂未配置外部连接入口');
        setDialogState({ defaultShowManual: true, initialValue: result.connection });
        return;
      }
      toast.warning('自动复制受限，已打开连接参数弹窗供手动复制');
      setDialogState({ defaultShowManual: false, initialValue: result.connection });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '获取 Paseo 连接信息失败');
    } finally {
      setCopying(false);
    }
  }

  function dismiss() {
    setDismissed(true);
    if (!storageKey) return;
    try {
      window.localStorage.setItem(storageKey, '1');
    } catch {
      // ignore storage errors
    }
  }

  return (
    <section className="card paseo-connect-strip" aria-label="连接 Paseo Desktop">
      <div className="paseo-connect-summary">
        <span className="paseo-connect-icon" aria-hidden="true">
          <Icon name="desktop" size={16} weight="duotone" />
        </span>
        <div className="paseo-connect-copy">
          <strong className="small">环境已就绪，可连接 Paseo Desktop</strong>
          <span className="muted small">复制链接并在本地 Paseo Desktop 添加远程 Host 即可进入云端会话。</span>
        </div>
      </div>
      <div className="row paseo-connect-actions">
        <button
          type="button"
          className="btn btn-primary btn-small"
          disabled={copying}
          onClick={() => void onCopyUrl()}
        >
          <Icon name={copying ? 'spinner' : 'copy'} size={14} className={copying ? 'spin' : undefined} />
          {copying ? '复制中…' : '一键复制 Paseo 链接'}
        </button>
        <button
          type="button"
          className="btn btn-small"
          onClick={() => setDialogState({ defaultShowManual: true })}
        >
          手动参数
        </button>
        <button
          type="button"
          className="btn btn-ghost btn-small"
          onClick={dismiss}
          title="后续仍可随时点击右上角「连接 Paseo」查看"
        >
          收起
        </button>
      </div>

      {dialogState ? (
        <ConnectionDialog
          key={`${id}:${dialogState.defaultShowManual ? 'manual' : 'url'}`}
          id={id}
          name={name}
          defaultShowManual={dialogState.defaultShowManual}
          initialValue={dialogState.initialValue}
          close={() => setDialogState(null)}
        />
      ) : null}
    </section>
  );
}

export function ConnectionDialog({
  id,
  name,
  defaultShowManual = false,
  initialValue,
  close,
}: {
  id: string;
  name?: string;
  defaultShowManual?: boolean;
  initialValue?: Schemas['ContainerConnection'];
  close: () => void;
}) {
  const toast = useToast();
  const [value, setValue] = useState<Schemas['ContainerConnection'] | null>(initialValue ?? null);
  const [busy, setBusy] = useState(!initialValue);
  const [error, setError] = useState<unknown>(null);
  const [visible, setVisible] = useState(false);
  const [copiedUrl, setCopiedUrl] = useState(false);
  const login = formatNativeLogin(value?.url);
  const tcpUrl = formatPaseoConnectionUrl(value?.url, value?.password);

  useEffect(() => {
    if (initialValue) return undefined;
    const request = new AbortController();
    async function load() {
      try {
        const next = await apiGet<Schemas['ContainerConnection']>(
          `/v1/containers/${encodeURIComponent(id)}/connection`,
          { signal: request.signal },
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
  }, [id, initialValue]);

  useEffect(() => {
    if (!copiedUrl) return undefined;
    const timer = window.setTimeout(() => setCopiedUrl(false), 1800);
    return () => window.clearTimeout(timer);
  }, [copiedUrl]);

  async function copyTcpUrl() {
    if (!tcpUrl) return;
    try {
      await navigator.clipboard.writeText(tcpUrl);
      setCopiedUrl(true);
      toast.success(name ? `已复制「${name}」的 Paseo 链接` : '已复制 Paseo 连接链接');
    } catch {
      toast.error('复制失败，请检查浏览器剪贴板权限');
    }
  }

  return (
    <Dialog title="连接 Paseo Desktop" onDismiss={close}>
      <ErrorBanner error={error} />
      {busy ? (
        <p className="muted small" role="status">
          正在读取连接信息…
        </p>
      ) : null}
      {value ? (
        <div className="stack">
          {tcpUrl ? (
            <div className="card-subtle stack-sm">
              <div className="row-between">
                <strong className="small">推荐：一键粘贴连接链接</strong>
                <span className="chip">含地址与密码</span>
              </div>
              <p className="muted small" style={{ margin: 0 }}>
                在 Paseo Desktop 添加远程 Host 时直接粘贴该链接，会自动解析地址、SSL 设置与密码。
              </p>
              <div className="row" style={{ gap: 8 }}>
                <button type="button" className="btn btn-primary btn-small" onClick={() => void copyTcpUrl()}>
                  <Icon name={copiedUrl ? 'check' : 'copy'} size={14} />
                  {copiedUrl ? '已复制链接' : '一键复制 Paseo 链接'}
                </button>
              </div>
            </div>
          ) : null}

          <ol className="paseo-guide-list">
            <li>打开本地 <strong>Paseo Desktop</strong> 客户端</li>
            <li>在侧边栏选择「添加远程 Host / Connect」</li>
            <li>{tcpUrl ? '粘贴刚才复制的链接，或展开下方手动填入地址与密码' : '按下方连接地址与密码手动填入并连接'}</li>
          </ol>

          <Disclosure title="手动填写连接参数（地址、SSL 与密码）" variant="inline" defaultOpen={defaultShowManual || !tcpUrl}>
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
          </Disclosure>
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
