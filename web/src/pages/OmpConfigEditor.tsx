import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { withNetworkGuard } from '../api/client';
import { exportOmpConfig, getOmpConfig, updateOmpConfig, type OmpConfigProfile } from '../api/endpoints';
import { parseYaml } from '../omp/yaml';
import { navigate } from '../router';
import { ErrorBanner, Icon, InfoBanner, Loading } from '../ui';

export default function OmpConfigEditor({ id }: { id: string }) {
  const [profile, setProfile] = useState<OmpConfigProfile | null>(null);
  const [name, setName] = useState('');
  const [configText, setConfigText] = useState('');
  const [modelsText, setModelsText] = useState('');
  const [tab, setTab] = useState<'config' | 'models'>('config');
  const [revealed, setRevealed] = useState(false);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const config = useMemo(() => parseYaml(configText), [configText]);
  const models = useMemo(() => parseYaml(modelsText), [modelsText]);
  const dirty = profile !== null && (name !== profile.name || configText !== profile.configYAML || modelsText !== profile.modelsYAML);

  function accept(next: OmpConfigProfile, credentials: boolean) {
    setProfile(next);
    setName(next.name);
    setConfigText(next.configYAML);
    setModelsText(next.modelsYAML);
    setRevealed(credentials);
  }

  const load = useCallback(async (credentials: boolean) => {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError(null);
    try {
      accept(await withNetworkGuard(() => getOmpConfig(id, credentials)), credentials);
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }, [id]);

  useEffect(() => { void load(false); }, [load]);

  async function save() {
    if (busyRef.current || config.doc === null || models.doc === null) return;
    busyRef.current = true;
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      const next = await withNetworkGuard(() => updateOmpConfig(id, {
        name: name.trim(), configYAML: configText, modelsYAML: modelsText,
      }));
      accept(next, false);
      setNotice(`已保存 v${next.version}；注入容器后生效。`);
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  async function download(credentials: boolean) {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError(null);
    try {
      const { filename, blob } = await withNetworkGuard(() => exportOmpConfig(id, credentials));
      const url = URL.createObjectURL(blob);
      const anchor = document.createElement('a');
      anchor.href = url;
      anchor.download = filename;
      anchor.click();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
      setNotice(credentials ? '已导出含凭据文件，请按密钥保管。' : '已导出脱敏配置。');
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <button type="button" className="btn btn-small" onClick={() => {
            if (!dirty || window.confirm('放弃未保存修改？')) navigate('/agent-config/omp');
          }}><Icon name="arrow-left" size={14} /> Agent 配置 / OMP</button>
          <h2>{profile?.name ?? id}</h2>
          {profile !== null ? <p className="muted">{id} · v{profile.version} · {profile.updatedAt}</p> : null}
        </div>
        <div className="row">
          <button type="button" className="btn" disabled={busy || dirty || profile === null} onClick={() => void load(!revealed)}>
            {revealed ? '隐藏凭据' : '显示凭据'}
          </button>
          <button type="button" className="btn" disabled={busy || dirty || profile === null} onClick={() => void download(false)}>导出脱敏</button>
          <button type="button" className="btn btn-danger" disabled={busy || dirty || profile === null} onClick={() => void download(true)}>导出含凭据</button>
          <button type="button" className="btn btn-primary" disabled={busy || !dirty || name.trim() === '' || name.trim().length > 256 || config.doc === null || models.doc === null} onClick={() => void save()}>
            {busy ? '处理中…' : '保存'}
          </button>
        </div>
      </div>
      <ErrorBanner error={error} />
      {notice !== null ? <InfoBanner title={notice} /> : null}
      {profile === null ? (busy ? <Loading /> : <button type="button" className="btn" onClick={() => void load(false)}>重试</button>) : <>
        {revealed ? <div className="banner warning" role="alert">凭据明文仅在页面内存中；导出文件请按密钥保管。</div> : null}
        <label className="field-label">名称<input value={name} disabled={busy} maxLength={256} onChange={(event) => setName(event.target.value)} /></label>
        <p className="muted">遮罩保留原凭据；清空或删除凭据字段会移除 Secret 中的值。保存不自动应用。</p>
        <div className="omp-tabs" role="tablist" aria-label="OMP 配置文件">
          {(['config', 'models'] as const).map((value) => <button key={value} type="button" role="tab" aria-selected={tab === value} className={`omp-tab${tab === value ? ' active' : ''}`} onClick={() => setTab(value)}>{value}.yml</button>)}
        </div>
        <section className="card">
          <textarea className="mono textarea omp-yaml-editor" aria-label={`${tab}.yml`} spellCheck={false} rows={28} disabled={busy}
            value={tab === 'config' ? configText : modelsText}
            onChange={(event) => (tab === 'config' ? setConfigText : setModelsText)(event.target.value)} />
          {config.doc === null ? <div className="banner banner-error" role="alert">config.yml：{config.error}</div> : null}
          {models.doc === null ? <div className="banner banner-error" role="alert">models.yml：{models.error}</div> : null}
        </section>
      </>}
    </div>
  );
}
