// OMP 配置编辑器（#321）：Roles / Providers 与模型 / config.yml / models.yml 四个
// 视图共用同一对 YAML Document。表单只改目标节点，注释与未知字段随 Document 保留；
// 原文非法时表单与保存全部禁用，不拿旧解析结果覆盖。
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { withNetworkGuard } from '../api/client';
import {
  discoverOmpModels,
  exportOmpConfig,
  getOmpConfig,
  updateOmpConfig,
  type OmpModelDiscovery,
} from '../api/endpoints';
import {
  CHAT_ROLE_IDS,
  KIND_ROLE_IDS,
  MODEL_APIS,
  MODEL_TEMPLATE,
  OMP_REDACTED,
  ROLE_LABELS,
  THINKING_EFFORTS,
  THINKING_LEVELS,
  THINKING_MODES,
} from '../omp/constants';
import {
  appendMapping,
  appendSequenceItem,
  deleteValue,
  getBoolean,
  getNumber,
  getString,
  getStringList,
  moveSequenceItem,
  nodeToSelectorText,
  parseYaml,
  recordKeys,
  removeSequenceItem,
  sequenceLength,
  yamlText,
  type YamlPath,
} from '../omp/yaml';
import { navigate } from '../router';
import { ErrorBanner, Icon, InfoBanner, Loading, SelectMenu } from '../ui';
import { isMap, isSeq, isScalar, type Document } from 'yaml';

type Tab = 'roles' | 'providers' | 'config' | 'models';
type DocMutator = (doc: Document.Parsed) => void;

const THINKING_SUFFIX = /:(off|minimal|low|medium|high|xhigh|max|auto|inherit)$/;

export default function OmpConfigEditor({ id }: { id: string }) {
  const [loaded, setLoaded] = useState(false);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [name, setName] = useState('');
  const [configText, setConfigText] = useState('');
  const [modelsText, setModelsText] = useState('');
  const [savedAt, setSavedAt] = useState<{ version: number; updatedAt: string } | null>(null);
  const [baseline, setBaseline] = useState({ name: '', configText: '', modelsText: '' });
  const [tab, setTab] = useState<Tab>('roles');
  const [revealed, setRevealed] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const busyRef = useRef(false);
  const importInputRef = useRef<HTMLInputElement | null>(null);

  const parsedConfig = useMemo(() => parseYaml(configText), [configText]);
  const parsedModels = useMemo(() => parseYaml(modelsText), [modelsText]);
  const dirty = name !== baseline.name || configText !== baseline.configText || modelsText !== baseline.modelsText;

  const load = useCallback(
    async (includeCredentials: boolean): Promise<boolean> => {
      setLoadError(null);
      try {
        const profile = await withNetworkGuard(() => getOmpConfig(id, includeCredentials));
        setName(profile.name);
        setConfigText(profile.configYAML);
        setModelsText(profile.modelsYAML);
        setSavedAt({ version: profile.version, updatedAt: profile.updatedAt });
        setBaseline({ name: profile.name, configText: profile.configYAML, modelsText: profile.modelsYAML });
        setRevealed(includeCredentials);
        return true;
      } catch (err) {
        setLoadError(err);
        return false;
      } finally {
        setLoaded(true);
      }
    },
    [id],
  );

  useEffect(() => {
    void load(false);
  }, [load]);

  function mutateConfig(mutate: DocMutator): void {
    const parsed = parseYaml(configText);
    if (parsed.doc === null) return;
    mutate(parsed.doc);
    setConfigText(yamlText(parsed.doc));
  }

  function mutateModels(mutate: DocMutator): void {
    const parsed = parseYaml(modelsText);
    if (parsed.doc === null) return;
    mutate(parsed.doc);
    setModelsText(yamlText(parsed.doc));
  }

  // 仅新增模型可补 enabledModels；编辑既有模型不会走这里，不会重新启用已禁项。
  function addModel(providerId: string, modelId: string, enableModel: boolean): void {
    const clean = modelId.trim();
    if (clean === '') return;
    const current = parseYaml(modelsText);
    if (current.doc !== null) {
      const models = current.doc.getIn(['providers', providerId, 'models']);
      if (isSeq(models)) {
        const exists = models.items.some((model) => {
          const id = isMap(model) ? model.get('id', true) : null;
          return isScalar(id) && String(id.value) === clean;
        });
        if (exists) return;
      }
    }
    const selector = `${providerId}/${clean}`;
    mutateModels((doc) => {
      appendMapping(doc, ['providers', providerId, 'models'], { id: clean, ...MODEL_TEMPLATE });
    });
    if (!enableModel) return;
    mutateConfig((doc) => {
      // 路径作用域 map 条目保留；非数组形状不转换、不覆盖。
      if (doc.hasIn(['enabledModels']) && !isSeq(doc.getIn(['enabledModels']))) return;
      if (getStringList(doc, ['enabledModels']).includes(selector)) return;
      if (!doc.hasIn(['enabledModels'])) doc.setIn(['enabledModels'], []);
      appendSequenceItem(doc, ['enabledModels'], selector);
    });
  }

  function enableAllModels(): void {
    mutateConfig((doc) => {
      doc.setIn(['enabledModels'], []);
    });
    setNotice('已清空 enabledModels allow-list：原生语义下这表示全部可用模型；已从 allow-list 移除的模型也会重新可用。');
  }

  async function onReveal(): Promise<void> {
    if (dirty) {
      setFormError('有未保存修改：请先保存或放弃修改后再显示真实凭据，避免用服务端内容覆盖草稿。');
      return;
    }
    setBusy(true);
    setError(null);
    setFormError(null);
    try {
      if (await load(true)) {
        setNotice('已载入真实凭据，仅存在于本次页面状态；不写入 localStorage，也不会自动导出。');
      }
    } finally {
      setBusy(false);
    }
  }

  async function onHide(): Promise<void> {
    if (dirty) {
      setFormError('有未保存修改：请先保存或放弃修改后再恢复脱敏视图。');
      return;
    }
    setBusy(true);
    setError(null);
    setFormError(null);
    try {
      if (await load(false)) setNotice('已恢复脱敏视图。');
    } finally {
      setBusy(false);
    }
  }

  async function onImportFile(file: File): Promise<void> {
    if (busyRef.current) return;
    setError(null);
    setFormError(null);
    setNotice(null);
    try {
      const raw: unknown = JSON.parse(await file.text());
      if (typeof raw !== 'object' || raw === null || Array.isArray(raw)) throw new Error('invalid import');
      const record = raw as { configYAML?: unknown; modelsYAML?: unknown; name?: unknown };
      if (typeof record.configYAML !== 'string' || typeof record.modelsYAML !== 'string') throw new Error('invalid import');
      if (record.name !== undefined && typeof record.name !== 'string') throw new Error('invalid import');
      if (busyRef.current) return;
      setConfigText(record.configYAML);
      setModelsText(record.modelsYAML);
      if (typeof record.name === 'string') setName(record.name);
      setNotice('已导入当前内存草稿（尚未保存、未应用）。文件可能含真实凭据；保存前不会写入后端。');
    } catch {
      setError(new Error('导入文件无效：需要导出的 JSON，且包含 configYAML、modelsYAML 字符串。'));
    } finally {
      if (importInputRef.current !== null) importInputRef.current.value = '';
    }
  }

  async function onSave(): Promise<void> {
    if (busyRef.current) return;
    setError(null);
    setFormError(null);
    setNotice(null);
    if (name.trim() === '') {
      setFormError('名称不能为空。');
      return;
    }
    if (name.trim().length > 256) {
      setFormError('名称最长 256 字符。');
      return;
    }
    if (parsedConfig.doc === null || parsedModels.doc === null) {
      setFormError('当前 YAML 非法：表单与保存已禁用，请先修正原文。');
      return;
    }
    busyRef.current = true;
    setBusy(true);
    try {
      const profile = await withNetworkGuard(() =>
        updateOmpConfig(id, { name: name.trim(), configYAML: configText, modelsYAML: modelsText }),
      );
      setName(profile.name);
      setConfigText(profile.configYAML);
      setModelsText(profile.modelsYAML);
      setBaseline({ name: profile.name, configText: profile.configYAML, modelsText: profile.modelsYAML });
      setSavedAt({ version: profile.version, updatedAt: profile.updatedAt });
      setRevealed(false);
      setNotice(`已保存配置（version ${profile.version}）。保存不广播；请在容器上用“应用并重载”生效。`);
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  async function onExport(includeCredentials: boolean): Promise<void> {
    setError(null);
    try {
      const { filename, blob } = await withNetworkGuard(() => exportOmpConfig(id, includeCredentials));
      const url = URL.createObjectURL(blob);
      const anchor = document.createElement('a');
      anchor.href = url;
      anchor.download = filename;
      document.body.append(anchor);
      anchor.click();
      anchor.remove();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
      setNotice(includeCredentials ? '已导出含真实凭据的 JSON（请按密钥处理，勿留普通存储）。' : '已导出脱敏 JSON。');
    } catch (err) {
      setError(err);
    }
  }

  function onBack(): void {
    if (dirty && !window.confirm('有未保存修改，确定返回列表？')) return;
    navigate('/omp');
  }

  const formsDisabled = parsedConfig.doc === null || parsedModels.doc === null;

  if (!loaded) return <Loading label="正在读取 OMP 配置…" />;

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <button type="button" className="btn btn-small" onClick={onBack}>
            <Icon name="arrow-left" size={14} /> 返回 OMP 配置
          </button>
          <p className="eyebrow">OMP 配置</p>
          <h2>{name || id}</h2>
          <p className="muted">
            <span className="mono">{id}</span>
            {savedAt !== null ? <> · version {savedAt.version} · 更新于 {savedAt.updatedAt}（UTC）</> : null}
            {dirty ? <span className="alias-hit">未保存</span> : null}
            {revealed ? <span className="alias-hit">凭据明文显示中</span> : null}
          </p>
        </div>
        <div className="row">
          <input
            ref={importInputRef}
            type="file"
            accept=".json,application/json"
            hidden
            disabled={busy}
            onChange={(event) => {
              const file = event.target.files?.[0];
              if (file === undefined) {
                event.target.value = '';
                return;
              }
              void onImportFile(file);
            }}
          />
          <button
            type="button"
            className="btn"
            onClick={() => importInputRef.current?.click()}
            disabled={busy}
            title="导入导出 JSON 中的 YAML 到当前草稿；文件可能含真实凭据，保存前不会写入后端"
          >
            导入配置（仅草稿）
          </button>
          <button type="button" className="btn" onClick={() => void onExport(false)} disabled={dirty || busy}>
            <Icon name="download" /> 导出脱敏
          </button>
          <button type="button" className="btn btn-danger" onClick={() => void onExport(true)} disabled={dirty || busy}>
            <Icon name="download" /> 导出含凭据
          </button>
          {revealed ? (
            <button type="button" className="btn" onClick={() => void onHide()} disabled={busy}>
              恢复脱敏视图
            </button>
          ) : (
            <button type="button" className="btn" onClick={() => void onReveal()} disabled={busy}>
              显示真实凭据
            </button>
          )}
          <button type="button" className="btn btn-primary" onClick={() => void onSave()} disabled={busy || !dirty || formsDisabled}>
            <Icon name={busy ? 'refresh' : 'check'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '保存中…' : '保存'}
          </button>
        </div>
      </div>

      <ErrorBanner error={loadError ?? error} />
      {notice !== null ? <InfoBanner title="操作结果">{notice}</InfoBanner> : null}
      {revealed ? (
        <div className="banner warning" role="alert">
          当前页面显示真实凭据（仅内存）。保存时会把输入框中的值写入平台 Secret；导出含凭据文件请自行妥善处理。
        </div>
      ) : null}
      {formsDisabled ? (
        <div className="banner banner-error" role="alert">
          当前 YAML 非法，表单与保存已禁用；下方只有原文编辑可用，修正后自动恢复。
        </div>
      ) : null}

      <section className="card">
        <div className="field-grid">
          <label className="field-label">
            ID（只读）
            <input className="mono" value={id} readOnly />
          </label>
          <label className="field-label">
            名称
            <input value={name} onChange={(event) => setName(event.target.value)} />
          </label>
        </div>
        <p className="muted">
          普通加载仅显示脱敏凭据（<span className="mono">{OMP_REDACTED}</span>）；保存未修改的遮罩字段会保留
          Secret 原值。清空 apiKey（置空字符串）或删除字段表示显式移除；填入新值表示替换。
        </p>
        <p className="muted">
          导入配置只替换当前内存草稿中的 YAML 与可选名称，不自动保存或应用，也不会拉取凭据；
          导出的 JSON 文件可能含真实凭据，请按密钥处理。
        </p>
      </section>

      <div className="omp-tabs" role="tablist" aria-label="OMP 配置视图">
        {([
          ['roles', '角色'],
          ['providers', 'Provider 与模型'],
          ['config', 'config.yml'],
          ['models', 'models.yml'],
        ] as Array<[Tab, string]>).map(([value, label]) => (
          <button
            key={value}
            type="button"
            role="tab"
            aria-selected={tab === value}
            className={`omp-tab${tab === value ? ' active' : ''}`}
            onClick={() => setTab(value)}
          >
            {label}
          </button>
        ))}
      </div>

      {tab === 'roles' ? (
        parsedConfig.doc === null || parsedModels.doc === null ? (
          <div className="banner banner-error" role="alert">
            {parsedConfig.doc === null ? `config.yml 解析失败：${parsedConfig.error}` : `models.yml 解析失败：${parsedModels.error}`}
          </div>
        ) : (
          <RolesTab doc={parsedConfig.doc} modelsDoc={parsedModels.doc} onChange={mutateConfig} />
        )
      ) : null}

      {tab === 'providers' ? (
        parsedModels.doc === null || parsedConfig.doc === null ? (
          <div className="banner banner-error" role="alert">
            {parsedModels.doc === null ? `models.yml 解析失败：${parsedModels.error}` : `config.yml 解析失败：${parsedConfig.error}`}
          </div>
        ) : (
          <ProvidersTab
            configDoc={parsedConfig.doc}
            modelsDoc={parsedModels.doc}
            configId={id}
            dirty={dirty}
            revealed={revealed}
            onModelsChange={mutateModels}
            onAddModel={addModel}
            onEnableAll={enableAllModels}
            onReveal={() => void onReveal()}
          />
        )
      ) : null}

      {tab === 'config' ? (
        <section className="card">
          <div className="section-head">
            <h3>config.yml</h3>
            <span className="muted">原文编辑；非法时不会写入任何表单状态。</span>
          </div>
          <textarea
            className="mono textarea omp-yaml-editor"
            aria-label="config.yml"
            value={configText}
            onChange={(event) => setConfigText(event.target.value)}
            spellCheck={false}
            rows={26}
          />
          {parsedConfig.doc === null ? <div className="banner banner-error" role="alert">{parsedConfig.error}</div> : null}
        </section>
      ) : null}

      {tab === 'models' ? (
        <section className="card">
          <div className="section-head">
            <h3>models.yml</h3>
            <span className="muted">
              {revealed ? '当前显示真实凭据。' : '凭据默认脱敏；需要明文时用“显示真实凭据”。'}
            </span>
          </div>
          <textarea
            className="mono textarea omp-yaml-editor"
            aria-label="models.yml"
            value={modelsText}
            onChange={(event) => setModelsText(event.target.value)}
            spellCheck={false}
            rows={26}
          />
          {parsedModels.doc === null ? <div className="banner banner-error" role="alert">{parsedModels.error}</div> : null}
          {revealed ? (
            <div className="row">
              <button
                type="button"
                className="btn"
                onClick={() => void navigator.clipboard.writeText(modelsText)}
              >
                复制含凭据 models.yml
              </button>
            </div>
          ) : null}
        </section>
      ) : null}

      {formError !== null ? <div className="banner banner-error" role="alert">{formError}</div> : null}
    </div>
  );
}

function RolesTab({
  doc,
  modelsDoc,
  onChange,
}: {
  doc: Document.Parsed;
  modelsDoc: Document.Parsed | null;
  onChange: (mutate: DocMutator) => void;
}) {
  const assignedRoles = recordKeys(doc, ['modelRoles']);
  const taggedRoles = recordKeys(doc, ['modelTags']);
  const cycleRoles = getStringList(doc, ['cycleOrder']);
  const customRoles = [...new Set([...assignedRoles, ...taggedRoles, ...cycleRoles])].filter(
    (role) => ROLE_LABELS[role] === undefined,
  );
  const roleOptions = [...CHAT_ROLE_IDS, ...KIND_ROLE_IDS, ...customRoles];
  const [customName, setCustomName] = useState('');
  const [customModel, setCustomModel] = useState('');
  const [fallbackDraft, setFallbackDraft] = useState<Record<string, string>>({});
  const [roleError, setRoleError] = useState<string | null>(null);

  const modelSelectors: string[] = [];
  if (modelsDoc !== null) {
    for (const providerId of recordKeys(modelsDoc, ['providers'])) {
      const models = modelsDoc.getIn(['providers', providerId, 'models']);
      if (!isSeq(models)) continue;
      for (const model of models.items) {
        const modelId = isMap(model) ? model.get('id', true) : null;
        if (isScalar(modelId) && modelId.value != null) modelSelectors.push(`${providerId}/${String(modelId.value)}`);
      }
    }
  }

  function addFallback(role: string): void {
    const value = (fallbackDraft[role] ?? '').trim();
    if (value === '') return;
    onChange((yaml) => appendSequenceItem(yaml, ['retry', 'fallbackChains', role], value));
    setFallbackDraft((drafts) => ({ ...drafts, [role]: '' }));
  }

  function removeCustomRole(role: string): void {
    onChange((yaml) => {
      deleteValue(yaml, ['modelRoles', role]);
      deleteValue(yaml, ['modelTags', role]);
      deleteValue(yaml, ['retry', 'fallbackChains', role]);
      const order = getStringList(yaml, ['cycleOrder']).filter((item) => item !== role);
      if (order.length > 0) yaml.setIn(['cycleOrder'], order);
      else deleteValue(yaml, ['cycleOrder']);
    });
  }

  function addCustomRole(): void {
    setRoleError(null);
    const role = customName.trim();
    const model = customModel.trim();
    if (role === '') {
      setRoleError('自定义角色名不能为空。');
      return;
    }
    if (model === '') {
      setRoleError('自定义角色需要同时指定模型 selector。');
      return;
    }
    if (roleOptions.includes(role)) {
      setRoleError(`角色「${role}」已存在。`);
      return;
    }
    if (role.includes('/') || role.includes('@') || role.includes(':')) {
      setRoleError('角色名不能包含 /、@ 或 :。');
      return;
    }
    onChange((yaml) => yaml.setIn(['modelRoles', role], model));
    setCustomName('');
    setCustomModel('');
  }

  const modelChainKeys = recordKeys(doc, ['retry', 'fallbackChains']).filter((key) => key.includes('/'));

  return (
    <div className="stack">
      <section className="card">
        <div className="section-head">
          <h3>角色（modelRoles）</h3>
          <span className="muted">未设置 = 自动（原生继承/优先级）；显式值可带思考后缀。</span>
        </div>
        <div className="omp-role-list">
          {CHAT_ROLE_IDS.map((role) => (
            <RoleRow
              key={role}
              doc={doc}
              role={role}
              kind="chat"
              onChange={onChange}
            />
          ))}
        </div>
        <h4 className="omp-subhead">Model-kind 角色</h4>
        <p className="muted">这些角色选择图像/搜索/语音/判定 runner，不使用聊天思考后缀。</p>
        <div className="omp-role-list">
          {KIND_ROLE_IDS.map((role) => (
            <RoleRow
              key={role}
              doc={doc}
              role={role}
              kind="kind"
              onChange={onChange}
            />
          ))}
        </div>
        {customRoles.length > 0 ? (
          <>
            <h4 className="omp-subhead">自定义角色</h4>
            <div className="omp-role-list">
              {customRoles.map((role) => (
                <RoleRow
                  key={role}
                  doc={doc}
                  role={role}
                  kind="chat"
                  onChange={onChange}
                  onRemove={() => removeCustomRole(role)}
                />
              ))}
            </div>
          </>
        ) : null}
        <div className="omp-inline-form">
          <label className="field-label">
            新角色名
            <input value={customName} onChange={(event) => setCustomName(event.target.value)} placeholder="如 reviewer" />
          </label>
          <label className="field-label">
            模型 selector
            <input
              className="mono"
              list="omp-model-selectors"
              value={customModel}
              onChange={(event) => setCustomModel(event.target.value)}
              placeholder="provider/model 或 @role"
            />
          </label>
          <button type="button" className="btn btn-small" onClick={addCustomRole}>
            <Icon name="plus" size={14} /> 添加自定义角色
          </button>
        </div>
        {roleError !== null ? <div className="banner banner-error" role="alert">{roleError}</div> : null}
        <datalist id="omp-model-selectors">
          {modelSelectors.map((selector) => <option key={selector} value={selector} />)}
        </datalist>
        {taggedRoles.length > 0 ? (
          <p className="muted">modelTags 中保留角色元数据：{taggedRoles.join('、')}。修改标签请编辑 config.yml。</p>
        ) : null}
      </section>

      <section className="card">
        <div className="section-head">
          <h3>Fallback 链（retry.fallbackChains）</h3>
          <span className="muted">有序；显式空列表 = 无 fallback，未设置 = 原生内置优先级。</span>
        </div>
        <div className="omp-role-list">
          {roleOptions.map((role) => {
            const length = sequenceLength(doc, ['retry', 'fallbackChains', role]);
            const chain = getStringList(doc, ['retry', 'fallbackChains', role]);
            return (
              <div key={role} className="omp-chain-row">
                <div className="row">
                  <strong className="mono">{role}</strong>
                  <span className="muted">
                    {length === null ? '未设置（沿用内置）' : length === 0 ? '显式无 fallback' : `${length} 项`}
                  </span>
                  <span className="spacer" />
                  {length === null ? (
                    <button
                      type="button"
                      className="btn btn-small"
                      onClick={() => onChange((yaml) => yaml.setIn(['retry', 'fallbackChains', role], []))}
                    >
                      显式无 fallback
                    </button>
                  ) : (
                    <button
                      type="button"
                      className="btn btn-small"
                      onClick={() => onChange((yaml) => deleteValue(yaml, ['retry', 'fallbackChains', role]))}
                    >
                      恢复内置
                    </button>
                  )}
                </div>
                {chain.length > 0 ? (
                  <ol className="omp-chain">
                    {chain.map((entry, index) => (
                      <li key={`${entry}-${index}`}>
                        <span className="mono">{entry}</span>
                        <span className="row">
                          <button
                            type="button"
                            className="btn btn-small btn-icon-only"
                            aria-label="上移"
                            disabled={index === 0}
                            onClick={() => onChange((yaml) => moveSequenceItem(yaml, ['retry', 'fallbackChains', role], index, index - 1))}
                          >
                            ↑
                          </button>
                          <button
                            type="button"
                            className="btn btn-small btn-icon-only"
                            aria-label="下移"
                            disabled={index === chain.length - 1}
                            onClick={() => onChange((yaml) => moveSequenceItem(yaml, ['retry', 'fallbackChains', role], index, index + 1))}
                          >
                            ↓
                          </button>
                          <button
                            type="button"
                            className="btn btn-small btn-danger btn-icon-only"
                            aria-label="移除"
                            onClick={() => onChange((yaml) => removeSequenceItem(yaml, ['retry', 'fallbackChains', role], index))}
                          >
                            <Icon name="trash" size={13} />
                          </button>
                        </span>
                      </li>
                    ))}
                  </ol>
                ) : null}
                <div className="omp-inline-form">
                  <input
                    className="mono"
                    list="omp-model-selectors"
                    value={fallbackDraft[role] ?? ''}
                    onChange={(event) => setFallbackDraft((drafts) => ({ ...drafts, [role]: event.target.value }))}
                    placeholder="provider/model:high 或 @role"
                  />
                  <button type="button" className="btn btn-small" onClick={() => addFallback(role)} disabled={(fallbackDraft[role] ?? '').trim() === ''}>
                    <Icon name="plus" size={14} /> 追加
                  </button>
                </div>
              </div>
            );
          })}
        </div>
        {modelChainKeys.length > 0 ? (
          <p className="muted">
            模型/provider 定向链条保留原样：<span className="mono">{modelChainKeys.join('、')}</span>（可在 config.yml 中编辑）。
          </p>
        ) : null}
      </section>
    </div>
  );
}

function RoleRow({
  doc,
  role,
  kind,
  onChange,
  onRemove,
}: {
  doc: Document.Parsed;
  role: string;
  kind: 'chat' | 'kind';
  onChange: (mutate: DocMutator) => void;
  onRemove?: () => void;
}) {
  const value = nodeToSelectorText(doc.getIn(['modelRoles', role], true));
  const suffix = THINKING_SUFFIX.exec(value);
  const selector = suffix === null ? value : value.slice(0, suffix.index);
  const level = suffix === null ? '' : suffix[1];
  return (
    <div className="omp-role-row">
      <div className="omp-role-name">
        <strong>{ROLE_LABELS[role] ?? role}</strong>
        {ROLE_LABELS[role] !== undefined ? <span className="mono muted">{role}</span> : null}
        {onRemove !== undefined ? (
          <button type="button" className="btn btn-small btn-danger btn-icon-only" title="删除自定义角色" onClick={onRemove}>
            <Icon name="trash" size={13} />
          </button>
        ) : null}
      </div>
      <div className="row omp-role-controls">
        <input
          className="mono"
          list="omp-model-selectors"
          value={selector}
          placeholder="未设置（自动）"
          onChange={(event) => onChange((yaml) => {
            const next = event.target.value.trim();
            if (next === '') deleteValue(yaml, ['modelRoles', role]);
            else yaml.setIn(['modelRoles', role], level === '' ? next : `${next}:${level}`);
          })}
        />
        {kind === 'chat' ? (
          <SelectMenu
            ariaLabel={`${role} 思考后缀`}
            className="form-select"
            value={level}
            onChange={(nextLevel) => onChange((yaml) => {
              if (selector.trim() === '') return;
              yaml.setIn(['modelRoles', role], nextLevel === '' ? selector : `${selector}:${nextLevel}`);
            })}
            options={[
              { value: '', label: '后缀：继承' },
              ...THINKING_LEVELS.map((item) => ({ value: item, label: `:${item}` })),
            ]}
            disabled={selector.trim() === ''}
          />
        ) : null}
      </div>
    </div>
  );
}

function ProvidersTab({
  configDoc,
  modelsDoc,
  configId,
  dirty,
  revealed,
  onModelsChange,
  onAddModel,
  onEnableAll,
  onReveal,
}: {
  configDoc: Document.Parsed;
  modelsDoc: Document.Parsed;
  configId: string;
  dirty: boolean;
  revealed: boolean;
  onModelsChange: (mutate: DocMutator) => void;
  onAddModel: (providerId: string, modelId: string, enableModel: boolean) => void;
  onEnableAll: () => void;
  onReveal: () => void;
}) {
  const [newProvider, setNewProvider] = useState({ id: '', baseUrl: '', api: 'openai-completions', apiKey: '' });
  const [providerError, setProviderError] = useState<string | null>(null);
  const [discovery, setDiscovery] = useState<OmpModelDiscovery | null>(null);
  const [discovering, setDiscovering] = useState<string | null>(null);
  const [discoveryError, setDiscoveryError] = useState<unknown>(null);
  const [confirmEnableAll, setConfirmEnableAll] = useState(false);
  const [enableNewModels, setEnableNewModels] = useState(true);

  const providerIDs = recordKeys(modelsDoc, ['providers']);
  const enabled = getStringList(configDoc, ['enabledModels']);
  const enabledLength = sequenceLength(configDoc, ['enabledModels']);

  function addProvider(): void {
    setProviderError(null);
    const id = newProvider.id.trim();
    if (id === '') {
      setProviderError('provider id 不能为空。');
      return;
    }
    if (providerIDs.includes(id)) {
      setProviderError(`provider「${id}」已存在。`);
      return;
    }
    onModelsChange((doc) => {
      const provider: Record<string, unknown> = {};
      if (newProvider.baseUrl.trim() !== '') provider.baseUrl = newProvider.baseUrl.trim();
      if (newProvider.api.trim() !== '') provider.api = newProvider.api.trim();
      if (newProvider.apiKey !== '') provider.apiKey = newProvider.apiKey;
      doc.setIn(['providers', id], provider);
    });
    setNewProvider({ id: '', baseUrl: '', api: 'openai-completions', apiKey: '' });
  }

  async function runDiscovery(providerId: string): Promise<void> {
    setDiscoveryError(null);
    setDiscovering(providerId);
    try {
      setDiscovery(await withNetworkGuard(() => discoverOmpModels(configId, providerId)));
    } catch (err) {
      setDiscovery(null);
      setDiscoveryError(err);
    } finally {
      setDiscovering(null);
    }
  }

  return (
    <div className="stack">
      <section className="card">
        <div className="section-head">
          <h3>enabledModels 启用范围</h3>
          <span className="muted">
            {enabledLength === null || enabledLength === 0
              ? '全部可用（未设置 allow-list）'
              : `仅启用 allow-list 中的 ${enabledLength} 项`}
          </span>
        </div>
        <p className="muted">
          仅新增模型可追加精确 selector；编辑既有模型不会改动 allow-list，也不会重新启用手动禁用项。路径作用域
          map 条目保留，非数组形状不会被转换。
        </p>
        <label className="confirm-check">
          <input
            type="checkbox"
            checked={enableNewModels}
            onChange={(event) => setEnableNewModels(event.target.checked)}
          />
          同时启用新模型（默认勾选）
        </label>
        <p className="muted">
          勾选时：新模型会追加到 enabledModels；若当前未设置或为空（原生语义 = 全部可用），会创建只含新模型的
          精确 allow-list（其他模型因此不再自动启用）。取消勾选只写入模型定义，保留原有或独立编辑的全部启用范围。
        </p>
        {confirmEnableAll ? (
          <div className="confirm-box">
            <div className="confirm-title">确认清空 enabledModels？</div>
            <p className="muted">原生语义下空数组 = 全部可用；这会重新启用之前从 allow-list 移除的模型。</p>
            <div className="row mt">
              <button type="button" className="btn btn-danger" onClick={() => { setConfirmEnableAll(false); onEnableAll(); }}>
                确认全部启用
              </button>
              <button type="button" className="btn" onClick={() => setConfirmEnableAll(false)}>取消</button>
            </div>
          </div>
        ) : (
          <button
            type="button"
            className="btn btn-small"
            onClick={() => setConfirmEnableAll(true)}
            disabled={enabledLength === null || enabledLength === 0}
          >
            全部启用（清空 allow-list）
          </button>
        )}
      </section>

      {providerIDs.length === 0 ? (
        <div className="empty-state">
          <strong>还没有 provider</strong>
          <span>先按模板添加 provider（id / baseUrl / api / apiKey），再获取或手工添加显式模型。</span>
        </div>
      ) : null}

      {providerIDs.map((providerId) => (
        <ProviderCard
          key={providerId}
          providerId={providerId}
          modelsDoc={modelsDoc}
          revealed={revealed}
          dirty={dirty}
          discovering={discovering === providerId}
          discovery={discovery?.providerId === providerId ? discovery : null}
          onModelsChange={onModelsChange}
          onAddModel={(providerId, modelId) => onAddModel(providerId, modelId, enableNewModels)}
          onDiscover={() => void runDiscovery(providerId)}
          onReveal={onReveal}
          addedSelectors={enabled}
        />
      ))}

      {discovering !== null ? <Loading label={`正在获取 ${discovering} 的上游模型名单…`} /> : null}
      <ErrorBanner error={discoveryError} />

      <section className="card">
        <div className="section-head">
          <h3>添加 provider（模板）</h3>
          <span className="muted">apiKey 可留空稍后填写；保存后由平台 Secret 持有。</span>
        </div>
        <div className="field-grid">
          <label className="field-label">
            provider id
            <input
              className="mono"
              value={newProvider.id}
              onChange={(event) => setNewProvider({ ...newProvider, id: event.target.value })}
              placeholder="如 openai / my-proxy"
            />
          </label>
          <label className="field-label">
            baseUrl
            <input
              className="mono"
              value={newProvider.baseUrl}
              onChange={(event) => setNewProvider({ ...newProvider, baseUrl: event.target.value })}
              placeholder="https://api.example.com/v1"
            />
          </label>
          <label className="field-label">
            api
            <SelectMenu
              ariaLabel="provider api"
              value={newProvider.api}
              onChange={(value) => setNewProvider({ ...newProvider, api: value })}
              options={MODEL_APIS.map((api) => ({ value: api, label: api }))}
            />
          </label>
          <label className="field-label">
            apiKey
            <input
              type="password"
              autoComplete="off"
              value={newProvider.apiKey}
              onChange={(event) => setNewProvider({ ...newProvider, apiKey: event.target.value })}
              placeholder="可留空"
            />
          </label>
        </div>
        {providerError !== null ? <div className="banner banner-error" role="alert">{providerError}</div> : null}
        <div className="row">
          <button type="button" className="btn btn-primary" onClick={addProvider}>
            <Icon name="plus" size={14} /> 添加 provider
          </button>
        </div>
        <p className="muted">
          provider 级 api 是显式模型的默认传输；模型级 api 可覆盖。未知字段（headers、discovery、compat 等）保留在 YAML 中。
        </p>
      </section>
    </div>
  );
}

function ProviderCard({
  providerId,
  modelsDoc,
  revealed,
  dirty,
  discovering,
  discovery,
  onModelsChange,
  onAddModel,
  onDiscover,
  onReveal,
  addedSelectors,
}: {
  providerId: string;
  modelsDoc: Document.Parsed;
  revealed: boolean;
  dirty: boolean;
  discovering: boolean;
  discovery: OmpModelDiscovery | null;
  onModelsChange: (mutate: DocMutator) => void;
  onAddModel: (providerId: string, modelId: string) => void;
  onDiscover: () => void;
  onReveal: () => void;
  addedSelectors: string[];
}) {
  const basePath: YamlPath = ['providers', providerId];
  const baseUrl = getString(modelsDoc, [...basePath, 'baseUrl']) ?? '';
  const api = getString(modelsDoc, [...basePath, 'api']) ?? '';
  const apiKeyField = modelsDoc.hasIn([...basePath, 'api_key']) && !modelsDoc.hasIn([...basePath, 'apiKey']) ? 'api_key' : 'apiKey';
  const apiKey = getString(modelsDoc, [...basePath, apiKeyField]) ?? '';
  const masked = apiKey === OMP_REDACTED;
  const modelsNode = modelsDoc.getIn([...basePath, 'models']);
  const modelItems = isSeq(modelsNode) ? modelsNode.items : [];
  const modelCount = modelItems.length;
  const modelIds = new Set<string>();
  for (const model of modelItems) {
    const node = isMap(model) ? model.get('id', true) : null;
    if (isScalar(node) && node.value != null) modelIds.add(String(node.value));
  }
  const [manualModel, setManualModel] = useState('');
  const [copied, setCopied] = useState(false);

  function setField(field: string, value: string): void {
    onModelsChange((doc) => {
      if (value === '') doc.deleteIn([...basePath, field]);
      else doc.setIn([...basePath, field], value);
    });
  }

  function clearKey(): void {
    if (!window.confirm('确认清除该 provider 的 apiKey？保存后为显式移除（空字符串）。')) return;
    onModelsChange((doc) => doc.setIn([...basePath, apiKeyField], ''));
  }

  async function copyKey(): Promise<void> {
    if (!revealed) return;
    await navigator.clipboard.writeText(apiKey);
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1500);
  }

  return (
    <section className="card omp-provider-card">
      <div className="section-head">
        <h3 className="mono">{providerId}</h3>
        <span className="muted">{modelCount} 个显式模型</span>
      </div>
      <div className="field-grid">
        <label className="field-label">
          baseUrl
          <input className="mono" value={baseUrl} onChange={(event) => setField('baseUrl', event.target.value)} />
        </label>
        <label className="field-label">
          api（provider 默认）
          <SelectMenu
            ariaLabel={`${providerId} api`}
            value={api}
            onChange={(value) => setField('api', value)}
            options={[{ value: '', label: '— 未设置 —' }, ...MODEL_APIS.map((item) => ({ value: item, label: item }))]}
          />
        </label>
        <div className="field-label">
          <span>apiKey</span>
          {masked ? (
            <div className="row">
              <input className="mono" value="已配置（脱敏）" readOnly />
              <button type="button" className="btn btn-small" onClick={onReveal} disabled={dirty}>显示</button>
            </div>
          ) : (
            <div className="row">
              <input
                className="mono"
                type="text"
                autoComplete="off"
                value={apiKey}
                onChange={(event) => setField(apiKeyField, event.target.value)}
                placeholder="留空 = 显式清除"
              />
              <button type="button" className="btn btn-small" onClick={() => void copyKey()} disabled={apiKey === ''}>
                {copied ? '已复制' : '复制'}
              </button>
              <button type="button" className="btn btn-small btn-danger" onClick={clearKey} disabled={apiKey === ''}>
                清除
              </button>
            </div>
          )}
          <span className="muted">
            普通加载只显示遮罩；保存未修改的遮罩会保留 Secret 原值。当前：{masked ? '遮罩值' : apiKey === '' ? '未配置' : '明文（仅本次页面）'}
          </span>
          <span className="muted">清空不会切换认证方式；自定义模型仍需原生可用认证，否则目录刷新或应用会失败。</span>
        </div>
      </div>

      <div className="row omp-provider-actions">
        <button type="button" className="btn btn-small" onClick={onDiscover} disabled={discovering || dirty}>
          <Icon name="refresh" size={14} className={discovering ? 'spin' : undefined} />
          {discovering ? '获取中…' : '获取上游模型名单'}
        </button>
        <span className="muted">
          {dirty ? '先保存再发现（后端读取已保存的 models.yml）。' : '直接请求该 provider baseUrl/models，不经过网关；失败不阻止手工填写。'}
        </span>
      </div>

      {discovery !== null ? (
        <div className="model-quick-add">
          <span className="muted">上游返回 {discovery.models.length} 个模型；点击补充为显式模型（模板 reasoning/contextWindow/maxTokens/thinking）。</span>
          <div className="model-quick-list">
            {discovery.models.map((modelId) => {
              const selector = `${providerId}/${modelId}`;
              const added = addedSelectors.includes(selector) || modelIds.has(modelId);
              return (
                <button
                  key={modelId}
                  type="button"
                  className={`model-chip${added ? ' added' : ''}`}
                  disabled={added}
                  onClick={() => onAddModel(providerId, modelId)}
                  title={added ? '已是显式模型或已启用' : `添加 ${modelId}`}
                >
                  <span className="mono">{modelId}</span>
                  <Icon name={added ? 'check' : 'plus'} size={13} />
                </button>
              );
            })}
          </div>
        </div>
      ) : null}

      <div className="omp-model-list">
        {modelItems.length > 0 ? (
          modelItems.map((_, index) => (
            <ModelRow
              key={`${providerId}-${index}`}
              doc={modelsDoc}
              providerId={providerId}
              index={index}
              onChange={onModelsChange}
            />
          ))
        ) : (
          <p className="muted">还没有显式模型。可获取上游名单，或手工添加模型 id。</p>
        )}
      </div>

      <div className="omp-inline-form">
        <input
          className="mono"
          value={manualModel}
          onChange={(event) => setManualModel(event.target.value)}
          placeholder="手工添加模型 id"
        />
        <button
          type="button"
          className="btn btn-small btn-primary"
          disabled={manualModel.trim() === ''}
          onClick={() => {
            onAddModel(providerId, manualModel);
            setManualModel('');
          }}
        >
          <Icon name="plus" size={14} /> 添加显式模型
        </button>
      </div>
    </section>
  );
}

function ModelRow({
  doc,
  providerId,
  index,
  onChange,
}: {
  doc: Document.Parsed;
  providerId: string;
  index: number;
  onChange: (mutate: DocMutator) => void;
}) {
  const base: YamlPath = ['providers', providerId, 'models', index];
  const modelId = getString(doc, [...base, 'id']) ?? '';
  const name = getString(doc, [...base, 'name']) ?? '';
  const api = getString(doc, [...base, 'api']) ?? '';
  const reasoning = getBoolean(doc, [...base, 'reasoning']);
  const contextWindow = getNumber(doc, [...base, 'contextWindow']);
  const maxTokens = getNumber(doc, [...base, 'maxTokens']);
  const inputValues = getStringList(doc, [...base, 'input']);
  const thinkingMode = getString(doc, [...base, 'thinking', 'mode']) ?? '';
  const efforts = getStringList(doc, [...base, 'thinking', 'efforts']);
  const defaultLevel = getString(doc, [...base, 'thinking', 'defaultLevel']) ?? '';

  function setString(field: YamlPath, value: string): void {
    onChange((yaml) => {
      if (value === '') deleteValue(yaml, field);
      else yaml.setIn(field, value);
    });
  }

  function setNumberField(field: YamlPath, raw: string): void {
    onChange((yaml) => {
      const value = Number(raw);
      if (raw.trim() !== '' && Number.isFinite(value) && value > 0) yaml.setIn(field, value);
      else deleteValue(yaml, field);
    });
  }

  return (
    <details className="omp-model-row">
      <summary>
        <span className="mono">{modelId || '未命名模型'}</span>
        <span className="muted">
          {contextWindow === null ? '上下文未设置' : `context ${contextWindow}`}
          {' · '}
          {reasoning === true ? 'reasoning' : '无 reasoning'}
        </span>
        <button
          type="button"
          className="btn btn-small btn-danger btn-icon-only"
          aria-label={`删除模型 ${modelId}`}
          onClick={(event) => {
            event.preventDefault();
            onChange((yaml) => {
              removeSequenceItem(yaml, ['providers', providerId, 'models'], index);
            });
          }}
        >
          <Icon name="trash" size={13} />
        </button>
      </summary>
      <div className="field-grid">
        <label className="field-label">
          id
          <input className="mono" value={modelId} onChange={(event) => setString([...base, 'id'], event.target.value.trim())} />
        </label>
        <label className="field-label">
          name
          <input value={name} onChange={(event) => setString([...base, 'name'], event.target.value)} />
        </label>
        <label className="field-label">
          api（可覆盖 provider）
          <SelectMenu
            ariaLabel={`${modelId} api`}
            value={api}
            onChange={(value) => setString([...base, 'api'], value)}
            options={[{ value: '', label: '— 继承 provider —' }, ...MODEL_APIS.map((item) => ({ value: item, label: item }))]}
          />
        </label>
        <label className="field-label">
          contextWindow
          <input
            type="number"
            value={contextWindow ?? ''}
            onChange={(event) => setNumberField([...base, 'contextWindow'], event.target.value)}
          />
        </label>
        <label className="field-label">
          maxTokens
          <input
            type="number"
            value={maxTokens ?? ''}
            onChange={(event) => setNumberField([...base, 'maxTokens'], event.target.value)}
          />
        </label>
        <label className="field-label">
          input（逗号分隔）
          <input
            className="mono"
            value={inputValues.join(', ')}
            onChange={(event) => {
              const values = event.target.value.split(',').map((item) => item.trim()).filter((item) => item !== '');
              onChange((yaml) => {
                if (values.length === 0) deleteValue(yaml, [...base, 'input']);
                else yaml.setIn([...base, 'input'], values);
              });
            }}
            placeholder="text, image"
          />
        </label>
        <label className="field-label">
          reasoning
          <span className="row">
            <input
              type="checkbox"
              checked={reasoning === true}
              onChange={(event) => onChange((yaml) => {
                if (event.target.checked) yaml.setIn([...base, 'reasoning'], true);
                else deleteValue(yaml, [...base, 'reasoning']);
              })}
            />
            <span className="muted">模板默认 true</span>
          </span>
        </label>
        <label className="field-label">
          thinking.mode
          <SelectMenu
            ariaLabel={`${modelId} thinking mode`}
            value={thinkingMode}
            onChange={(value) => setString([...base, 'thinking', 'mode'], value)}
            options={[{ value: '', label: '— 未设置 —' }, ...THINKING_MODES.map((mode) => ({ value: mode, label: mode }))]}
          />
        </label>
        <label className="field-label">
          thinking.efforts（从低到高）
          <input
            className="mono"
            value={efforts.join(', ')}
            onChange={(event) => {
              const values = event.target.value.split(',').map((item) => item.trim()).filter((item) => item !== '');
              onChange((yaml) => {
                if (values.length === 0) deleteValue(yaml, [...base, 'thinking', 'efforts']);
                else yaml.setIn([...base, 'thinking', 'efforts'], values);
              });
            }}
            placeholder="low, medium, high, xhigh, max"
          />
        </label>
        <label className="field-label">
          thinking.defaultLevel
          <SelectMenu
            ariaLabel={`${modelId} 默认思考强度`}
            value={defaultLevel}
            onChange={(value) => setString([...base, 'thinking', 'defaultLevel'], value)}
            options={[{ value: '', label: '— 未设置 —' }, ...THINKING_EFFORTS.map((effort) => ({ value: effort, label: effort }))]}
          />
        </label>
      </div>
      <p className="muted">
        额外参数（cost、headers、compat、maxContextWindow 等）保留在 models.yml；表单不覆盖未知字段。
      </p>
    </details>
  );
}
