// OMP 配置编辑（原生 config.yml / models.yml）。内容真源是原始文本：
// 只在内存里保留草稿原样（含注释与未知字段），解析仅用于校验，不回写序列化。
// 凭据默认遮罩，显式“显示凭据”才请求 credentials=include；明文只存在本组件
// state（不入 Query 缓存、不写 localStorage），保存不自动应用。
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Info } from '@phosphor-icons/react';
import { withNetworkGuard } from '../../api/client';
import type { OmpConfigProfile } from './agentconfig/api';
import { createOmpConfig, exportOmpConfig, getOmpConfig, updateOmpConfig } from './agentconfig/api';
import { parseYaml } from '../../shared/yaml';
import { useNavigate } from 'react-router-dom';
import { Dialog, ErrorBanner, Icon, InfoBanner, Loading, YamlEditor, useConfirmation, useUnsavedChanges } from '../../shared/ui';
import { AGENT_CONFIG_PATHS } from './AgentConfigTabs';
import './config-pages.css';

// 新建成功后跳转到编辑页（路由重挂载）时的一次性提示。
let pendingNotice: string | null = null;

const NEW_CONFIG_YAML = `setupVersion: 2
extendedContext: true
compaction:
  thresholdTokens: 300000
  methodOrder:
    - soft
`;
const NEW_MODELS_YAML = `providers: {}
`;

const ID_PATTERN = /^[a-z0-9]([a-z0-9-]{0,47}[a-z0-9])?$/;
const TABS = [
  { key: 'config', file: 'config.yml' },
  { key: 'models', file: 'models.yml' },
] as const;

type TabKey = (typeof TABS)[number]['key'];

export default function OmpConfigEditor({ id }: { id: string }) {
  const isNew = id === 'new';
  const queryClient = useQueryClient();
  const go = useNavigate();
  const [profile, setProfile] = useState<OmpConfigProfile | null>(null);
  const [name, setName] = useState('');
  const [newId, setNewId] = useState('');
  const [configText, setConfigText] = useState(NEW_CONFIG_YAML);
  const [modelsText, setModelsText] = useState(NEW_MODELS_YAML);
  const [tab, setTab] = useState<TabKey>('config');
  const [revealed, setRevealed] = useState(false);
  const [dirty, setDirty] = useState(isNew);
  const [loading, setLoading] = useState(!isNew);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(() => {
    const carried = pendingNotice;
    pendingNotice = null;
    return carried;
  });
  const [confirmExport, setConfirmExport] = useState(false);
  const busyRef = useRef(false);
  const fileInput = useRef<HTMLInputElement>(null);
  // 请求代号：卸载或发起新读取后，迟到的凭据响应不得落地。
  const requestRef = useRef(0);

  const unsavedChanges = useUnsavedChanges(dirty && !busy);
  const { confirm, confirmation } = useConfirmation();

  const accept = useCallback((next: OmpConfigProfile, credentials: boolean) => {
    setProfile(next);
    setName(next.name);
    setConfigText(next.configYAML);
    setModelsText(next.modelsYAML);
    setRevealed(credentials);
    setDirty(false);
  }, []);

  const load = useCallback(
    async (credentials: boolean) => {
      const ticket = ++requestRef.current;
      busyRef.current = true;
      setBusy(true);
      setLoading(true);
      setError(null);
      try {
        const next = await withNetworkGuard(() => getOmpConfig(id, credentials));
        if (ticket !== requestRef.current) return;
        accept(next, credentials);
        if (pendingNotice !== null) {
          setNotice(pendingNotice);
          pendingNotice = null;
        }
      } catch (err) {
        if (ticket !== requestRef.current) return;
        setError(err);
      } finally {
        if (ticket !== requestRef.current) return;
        busyRef.current = false;
        setBusy(false);
        setLoading(false);
      }
    },
    [id, accept],
  );

  useEffect(() => {
    if (!isNew) void load(false);
  }, [isNew, load]);

  // 卸载即丢弃明文（state 随组件销毁），并让任何在途读取过期。
  useEffect(
    () => () => {
      requestRef.current += 1;
    },
    [],
  );

  // 新建→编辑由路由切换完成，组件实例可能复用：只认当前 id 的已保存快照。
  const saved = profile !== null && profile.id === id ? profile : null;

  const config = useMemo(() => parseYaml(configText), [configText]);
  const models = useMemo(() => parseYaml(modelsText), [modelsText]);

  function changeName(value: string) {
    setName(value);
    setDirty(true);
  }

  function changeYaml(next: TabKey, value: string) {
    if (next === 'config') setConfigText(value);
    else setModelsText(value);
    setDirty(true);
  }

  async function importFile(file: File, target: TabKey) {
    if (busyRef.current) return;
    const current = target === 'config' ? configText : modelsText;
    const initial = target === 'config' ? NEW_CONFIG_YAML : NEW_MODELS_YAML;
    if (current !== initial && !await confirm(`替换 ${target}.yml 的当前内容？`, '替换内容')) return;
    if (busyRef.current) return;
    const ticket = ++requestRef.current;
    busyRef.current = true;
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      const text = await file.text();
      if (ticket !== requestRef.current) return;
      if (parseYaml(text).doc === null) {
        throw new Error(`${target}.yml 必须是有效的 YAML 键值映射。`);
      }
      changeYaml(target, text);
      setNotice(`已导入 ${target}.yml 草稿，尚未保存。`);
    } catch {
      if (ticket === requestRef.current) {
        setError(new Error(`无法导入 ${target}.yml，请检查文件是否可读且为 YAML 键值映射。`));
      }
    } finally {
      if (ticket === requestRef.current) {
        busyRef.current = false;
        setBusy(false);
      }
    }
  }

  function discard() {
    setError(null);
    setNotice(null);
    if (isNew) {
      setName('');
      setNewId('');
      setConfigText(NEW_CONFIG_YAML);
      setModelsText(NEW_MODELS_YAML);
      setDirty(true);
      return;
    }
    setDirty(false);
    void load(false);
  }

  async function save() {
    if (busyRef.current) return;
    setError(null);
    setNotice(null);
    const cleanName = name.trim();
    const cleanId = newId.trim();
    if (cleanName === '') {
      setError(new Error('名称必填。'));
      return;
    }
    if (cleanName.length > 256) {
      setError(new Error('名称最长 256 字符。'));
      return;
    }
    if (isNew && cleanId !== '' && !ID_PATTERN.test(cleanId)) {
      setError(new Error('ID 只能用小写字母、数字和连字符，且首尾必须是字母或数字（最长 49）。'));
      return;
    }
    if (config.doc === null) {
      setError(new Error(`config.yml 语法错误：${config.error}`));
      return;
    }
    if (models.doc === null) {
      setError(new Error(`models.yml 语法错误：${models.error}`));
      return;
    }

    busyRef.current = true;
    setBusy(true);
    try {
      if (isNew) {
        const created = await withNetworkGuard(() =>
          createOmpConfig({
            ...(cleanId === '' ? {} : { id: cleanId }),
            name: cleanName,
            configYAML: configText,
            modelsYAML: modelsText,
          }),
        );
        setDirty(false);
        await queryClient.invalidateQueries({ queryKey: ['omp', 'configs'] });
        pendingNotice = '配置已创建';
        go(AGENT_CONFIG_PATHS.ompConfig(created.id));
        return;
      }
      const next = await withNetworkGuard(() =>
        updateOmpConfig(id, { name: cleanName, configYAML: configText, modelsYAML: modelsText }),
      );
      accept(next, false);
      await queryClient.invalidateQueries({ queryKey: ['omp', 'configs'] });
      setNotice(`已保存 v${next.version}`);
    } catch (err) {
      // 失败保留草稿（含凭据展示状态）；错误按后端 message 呈现。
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
    setConfirmExport(false);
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

  const canTouchSaved = !busy && !dirty && (isNew || saved !== null);
  const readOnly = busy || loading;

  return (
    <div className="page">
      {unsavedChanges}
      {confirmation}
      <button type="button" className="back-link" onClick={() => go(AGENT_CONFIG_PATHS.ompList)}>
        <Icon name="arrow-left" size={15} /> OMP
      </button>
      <div className="page-head">
        <div>
          <h2>{isNew ? '新建 OMP 配置' : (saved?.name ?? id)}</h2>
          {!isNew ? (
            <p className="muted">
              {id}
              {saved !== null ? ` · v${saved.version}` : ''}
            </p>
          ) : null}
        </div>
        <div className="row">
          {!isNew && dirty ? <button type="button" className="btn btn-ghost" onClick={discard} disabled={readOnly}>放弃更改</button> : null}
          <button type="button" className="btn btn-primary" onClick={() => void save()} disabled={readOnly || !dirty}>
            {busy ? '保存中…' : isNew ? '创建配置' : '保存更改'}
          </button>
        </div>
      </div>

      <ErrorBanner error={error} />
      {notice !== null ? <InfoBanner title={notice} /> : null}

      {loading || (!isNew && saved === null && error === null) ? (
        <Loading label="正在读取配置…" />
      ) : !isNew && saved === null ? (
        <div className="stack">
          <p className="muted">配置读取失败。</p>
          <button type="button" className="btn" onClick={() => void load(false)}>
            <Icon name="refresh" size={14} /> 重试
          </button>
        </div>
      ) : (
        <>
          <div className="form-grid">
            <label className="form-field">
              <span>名称</span>
              <input
                value={name}
                maxLength={256}
                onChange={(event) => changeName(event.target.value)}
                disabled={busy}
                  autoFocus={isNew}
              />
            </label>
            {isNew ? (
              <label className="form-field">
                <span>ID（可选）</span>
                <input
                  className="mono"
                  value={newId}
                  onChange={(event) => {
                    setNewId(event.target.value);
                    setDirty(true);
                  }}
                  disabled={busy}
                      autoComplete="off"
                />
              </label>
            ) : null}
          </div>

          {revealed ? (
            <div className="banner banner-warning" role="alert">
              <Icon name="alert" /><span>凭据明文只在本页内存中，离开即丢弃；导出文件请按密钥保管。</span>
            </div>
          ) : null}

          <div className="config-yaml">
            <div className="omp-file-toolbar">
              <div className="omp-tabs" role="tablist" aria-label="OMP 配置文件">
                {TABS.map((entry) => (
                  <button
                    key={entry.key}
                    type="button"
                    role="tab"
                    aria-selected={tab === entry.key}
                    className={`omp-tab${tab === entry.key ? ' active' : ''}`}
                    onClick={() => setTab(entry.key)}
                  >
                    {entry.file}
                    {(entry.key === 'config' ? config : models).doc === null ? (
                      <span className="env-form-error"> · 格式错误</span>
                    ) : null}
                  </button>
                ))}
              </div>
              <button
                type="button"
                className="btn btn-ghost btn-small"
                disabled={readOnly}
                title="导入当前文件的草稿，不自动保存或应用"
                onClick={() => fileInput.current?.click()}
              >
                <Icon name="upload" /> 导入 {tab}.yml
              </button>
              <input
                ref={fileInput}
                type="file"
                hidden
                accept=".yml,.yaml"
                aria-label={`导入 ${tab}.yml`}
                disabled={readOnly}
                onChange={(event) => {
                  const file = event.currentTarget.files?.[0];
                  event.currentTarget.value = '';
                  if (file) void importFile(file, tab);
                }}
              />
            </div>
            <YamlEditor
              value={tab === 'config' ? configText : modelsText}
              onChange={(value) => changeYaml(tab, value)}
              ariaLabel={`${tab}.yml`}
              readOnly={readOnly}
            />
            {tab === 'config' && config.doc === null ? (
              <div className="banner banner-error" role="alert">
                config.yml：{config.error}
              </div>
            ) : null}
            {tab === 'models' && models.doc === null ? (
              <div className="banner banner-error" role="alert">
                models.yml：{models.error}
              </div>
            ) : null}
          </div>

          <div className="row">
          {!isNew ? (
            <>
            <button
              type="button"
              className="btn btn-ghost btn-small"
              disabled={!canTouchSaved}
              title={dirty ? '先保存或放弃草稿' : undefined}
              onClick={() => void load(!revealed)}
            >
              {revealed ? '隐藏凭据' : '显示凭据'}
            </button>
            <button
              type="button"
              className="btn btn-ghost btn-small"
              disabled={!canTouchSaved}
              title={dirty ? '先保存或放弃草稿' : '导出服务端已保存版本（脱敏）'}
              onClick={() => void download(false)}
            >
              导出
            </button>
            <button
              type="button"
              className="btn btn-ghost btn-small config-danger"
              disabled={!canTouchSaved}
              title={dirty ? '先保存或放弃草稿' : '导出服务端已保存版本（含真实凭据）'}
              onClick={() => setConfirmExport(true)}
            >
              导出含凭据
            </button>
            </>
          ) : null}
          </div>
          <div className="banner banner-hint" role="status"><Info size={16} aria-hidden="true" /><span>遮罩占位符保留原凭据；清空或删除凭据字段会移除对应 Secret。保存不自动应用。</span></div>

        </>
      )}

      {confirmExport ? (
        <Dialog title="导出含凭据" onDismiss={() => setConfirmExport(false)} dismissDisabled={busy}>
          <div className="stack">
            <p>
              导出文件包含 <strong>真实凭据</strong>
              ，仅用于离线备份或迁移；请按密钥保管，不要提交到仓库或明文留存。
            </p>
            <div className="row">
              <button
                type="button"
                className="btn btn-danger"
                onClick={() => void download(true)}
                disabled={busy}
              >
                <Icon name="download" size={14} /> 确认导出
              </button>
              <button
                type="button"
                className="btn btn-ghost"
                onClick={() => setConfirmExport(false)}
                disabled={busy}
              >
                取消
              </button>
            </div>
          </div>
        </Dialog>
      ) : null}
    </div>
  );
}
