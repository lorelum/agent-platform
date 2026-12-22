// OMP 配置编辑（原生 config.yml / models.yml）。内容真源是原始文本：
// 只在内存里保留草稿原样（含注释与未知字段），解析仅用于校验，不回写序列化。
// 凭据默认遮罩，显式“显示凭据”才请求 credentials=include；明文只存在本组件
// state（不入 Query 缓存、不写 localStorage），保存不自动应用。
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { useNavigate } from 'react-router-dom';
import { withNetworkGuard } from '@/api/client';
import type { OmpConfigProfile } from './api';
import { createOmpConfig, exportOmpConfig, getOmpConfig, updateOmpConfig } from './api';
import { parseYaml } from '@/lib/yaml';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Disclosure, Loading, PageHeader, PageShell, SectionCard } from '@/components/Layout';
import { YamlEditor } from '@/components/YamlEditor';
import { AGENT_CONFIG_PATHS } from '@/features/agent-config/AgentConfigTabs';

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
  const toast = useToast();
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
  const busyRef = useRef(false);
  const fileInput = useRef<HTMLInputElement>(null);
  // 请求代号：卸载或发起新读取后，迟到的凭据响应不得落地。
  const requestRef = useRef(0);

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
    const ticket = ++requestRef.current;
    busyRef.current = true;
    setBusy(true);
    setError(null);
    try {
      const text = await file.text();
      if (ticket !== requestRef.current) return;
      if (parseYaml(text).doc === null) {
        throw new Error(`${target}.yml 必须是有效的 YAML 键值映射。`);
      }
      changeYaml(target, text);
      toast.info(`已导入 ${target}.yml 草稿，尚未保存。`);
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
        toast.success('配置已创建');
        go(AGENT_CONFIG_PATHS.ompConfig(created.id));
        return;
      }
      const next = await withNetworkGuard(() =>
        updateOmpConfig(id, { name: cleanName, configYAML: configText, modelsYAML: modelsText }),
      );
      accept(next, false);
      await queryClient.invalidateQueries({ queryKey: ['omp', 'configs'] });
      toast.success(`已保存 v${next.version}`);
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
    try {
      const { filename, blob } = await withNetworkGuard(() => exportOmpConfig(id, credentials));
      const url = URL.createObjectURL(blob);
      const anchor = document.createElement('a');
      anchor.href = url;
      anchor.download = filename;
      anchor.click();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
      toast.info(credentials ? '已导出含凭据文件，请按密钥保管。' : '已导出脱敏配置。');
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
    <PageShell>
      <PageHeader
        backTo={AGENT_CONFIG_PATHS.ompList}
        backLabel="OMP"
        title={isNew ? '新建 OMP 配置' : (saved?.name ?? id)}
        subtitle={
          !isNew ? (
            <span className="mono">
              {id}
              {saved !== null ? ` · v${saved.version}` : ''}
            </span>
          ) : undefined
        }
        actions={
          <>
            {!isNew && dirty ? (
              <button type="button" className="btn btn-ghost" onClick={discard} disabled={readOnly}>
                放弃更改
              </button>
            ) : null}
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => void save()}
              disabled={readOnly || !dirty}
            >
              {busy ? '保存中…' : isNew ? '创建配置' : '保存更改'}
            </button>
          </>
        }
      />

      <ErrorBanner error={error} />

      {loading || (!isNew && saved === null && error === null) ? (
        <Loading label="正在读取配置…" />
      ) : !isNew && saved === null ? (
        <div className="stack">
          <p className="muted">配置读取失败。</p>
          <div>
            <button type="button" className="btn" onClick={() => void load(false)}>
              <Icon name="refresh" size={14} /> 重试
            </button>
          </div>
        </div>
      ) : (
        <>
          <SectionCard compact>
            <div className="kv-grid">
              <FormField label="名称" htmlFor="omp-config-name">
                <input
                  id="omp-config-name"
                  className="input"
                  value={name}
                  maxLength={256}
                  onChange={(event) => changeName(event.target.value)}
                  disabled={busy}
                  autoFocus={isNew}
                />
              </FormField>
              {isNew ? (
                <FormField label="ID（留空自动生成）" htmlFor="omp-config-id">
                  <input
                    id="omp-config-id"
                    className="input mono"
                    placeholder="留空自动生成"
                    value={newId}
                    onChange={(event) => {
                      setNewId(event.target.value);
                      setDirty(true);
                    }}
                    disabled={busy}
                    autoComplete="off"
                  />
                </FormField>
              ) : null}
            </div>
          </SectionCard>

          {revealed ? (
            <div className="banner banner-warning" role="alert">
              <Icon name="alert" size={16} />
              <div className="banner-body">
                凭据明文只在本页内存中，离开即丢弃；导出文件请按密钥保管。
              </div>
            </div>
          ) : null}

          {isNew ? (
            <Disclosure title="提示：从本地 ~/.omp 导入配置" variant="inline">
              <p className="muted small" style={{ margin: 0 }}>
                可点击下方编辑器右上角「导入 config.yml / models.yml」，直接上传本机 <code className="mono">~/.omp/</code> 下的配置文件作为草稿编辑。
              </p>
            </Disclosure>
          ) : null}

          <section className="omp-editor-workspace" aria-label="OMP 配置文件编辑区">
            <div className="omp-editor-toolbar">
              <div className="tabs" role="tablist" aria-label="OMP 配置文件" style={{ borderBottom: 0 }}>
                {TABS.map((entry) => (
                  <button
                    key={entry.key}
                    type="button"
                    role="tab"
                    aria-selected={tab === entry.key}
                    className={`tab${tab === entry.key ? ' active' : ''}`}
                    onClick={() => setTab(entry.key)}
                  >
                    <span className="mono">{entry.file}</span>
                    {(entry.key === 'config' ? config : models).doc === null ? (
                      <span className="form-error"> · 格式错误</span>
                    ) : null}
                  </button>
                ))}
              </div>
              <div className="row" style={{ gap: 4 }}>
                <button
                  type="button"
                  className="btn btn-ghost btn-small"
                  disabled={readOnly}
                  title="导入当前文件的草稿，不自动保存或应用"
                  onClick={() => fileInput.current?.click()}
                >
                  <Icon name="upload" size={14} /> 导入 {tab}.yml
                </button>
                {!isNew ? (
                  <>
                    <button
                      type="button"
                      className="btn btn-ghost btn-small"
                      disabled={!canTouchSaved}
                      title={dirty ? '先保存或放弃草稿' : undefined}
                      onClick={() => void load(!revealed)}
                    >
                      <Icon name={revealed ? 'eye-slash' : 'eye'} size={14} />
                      {revealed ? '隐藏凭据' : '显示凭据'}
                    </button>
                    <button
                      type="button"
                      className="btn btn-ghost btn-small"
                      disabled={!canTouchSaved}
                      title={dirty ? '先保存或放弃草稿' : '导出服务端已保存版本（脱敏）'}
                      onClick={() => void download(false)}
                    >
                      <Icon name="download" size={14} />
                      导出
                    </button>
                    <button
                      type="button"
                      className="btn btn-danger-ghost btn-small"
                      disabled={!canTouchSaved}
                      title={dirty ? '先保存或放弃草稿' : '导出服务端已保存版本（含真实凭据）'}
                      onClick={() => void download(true)}
                    >
                      <Icon name="download" size={14} />
                      导出含凭据
                    </button>
                  </>
                ) : null}
              </div>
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
              fillHeight
            />

            <div className="omp-editor-footer">
              <span>带星号占位符的密钥会保留原值；清空对应字段将移除密钥。保存后需到常驻环境中点击应用才会生效。</span>
              {tab === 'config' && config.doc === null ? (
                <span className="form-error">config.yml：{config.error}</span>
              ) : tab === 'models' && models.doc === null ? (
                <span className="form-error">models.yml：{models.error}</span>
              ) : (
                <span className="mono">YAML</span>
              )}
            </div>
          </section>
        </>
      )}
    </PageShell>
  );
}
