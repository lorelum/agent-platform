import { useRef, useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { useQueryClient, useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson, isRecord, withNetworkGuard } from '../../api/client';
import { createContainer } from './api';
import { getResidentCandidate } from '../runtime-assets/api';
import { listGitHubConfigs } from '../assembly/connections/api';
import { listLarkConfigs } from '../assembly/lark-api';
import { listOmpConfigs } from '../assembly/agentconfig/api';
import { listProfiles } from '../assembly/catalog/api';
import { listSkillTemplates } from '../assembly/skills-api';
import { providedBindings as gatewayUpstreams } from '../assembly/provided-models';
import { ErrorBanner, Icon, SelectMenu, YamlEditor, useUnsavedChanges } from '../../shared/ui';
import { parseYaml } from '../../shared/yaml';
import './environments.css';
import { InitialInstructions } from '../assembly/InstructionsPanel';
import { InitialMCP } from '../assembly/MCPPanel';
import { InitialPublicResources } from '../assembly/PublicLibrary';

/** 与后端常驻环境默认资源一致；只作为可编辑模板。 */
const RESOURCES_TEMPLATE = `requests:
  cpu: 250m
  memory: 512Mi
limits:
  cpu: "2"
  memory: 4Gi
`;

type AgentName = 'codex' | 'omp';

export default function CreateEnvironment() {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [name, setName] = useState('');
  const [agents, setAgents] = useState<AgentName[]>(['codex', 'omp']);
  const [ompConfigId, setOmpConfigId] = useState('');
  const githubConfigs = useQuery({ queryKey: ['github-configs'], queryFn: listGitHubConfigs });
  const [larkConfigId, setLarkConfigId] = useState('');
  const larkConfigs = useQuery({ queryKey: ['lark-configs'], queryFn: listLarkConfigs });
  const [profileId, setProfileId] = useState('');
  const [showMore, setShowMore] = useState(false);
  const [resourcesText, setResourcesText] = useState(RESOURCES_TEMPLATE);
  const [configText, setConfigText] = useState('');
  const [skillTemplateId, setSkillTemplateId] = useState('');
  const [skillConfirmed, setSkillConfirmed] = useState('');
  const [publicSkillID, setPublicSkillID] = useState('');
  const [publicSkillConfirmation, setPublicSkillConfirmation] = useState('');
  const [instructions, setInstructions] = useState<NonNullable<Schemas['CreateContainerRequest']['instructions']>>([]);
  const [mcp, setMCP] = useState<Schemas['MCPSelection'][]>([]);
  const skillTemplates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates });
  const skillPreview = useQuery({
    queryKey: ['initial-skills-preview', skillTemplateId],
    enabled: !!skillTemplateId,
    queryFn: async () => readJson<Schemas['SkillsPreview']>(await authedFetch(`/v1/skill-templates/${skillTemplateId}/preview`, { method: 'POST' })),
  });
  const [formError, setFormError] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [retryRequest, setRetryRequest] = useState<Schemas['CreateContainerRequest'] | null>(null);
  const [busy, setBusy] = useState(false);
  const [touched, setTouched] = useState(false);
  const busyRef = useRef(false);
  // 一次表单实例一个键：提交失败/超时后重试复用同一键，202 重放不会双建。
  const [idempotencyKey] = useState(() => crypto.randomUUID());

  const candidateQuery = useQuery({
    queryKey: ['resident-candidate'],
    queryFn: getResidentCandidate,
  });
  const ompQuery = useQuery({
    queryKey: ['omp', 'configs'],
    queryFn: async () => (await withNetworkGuard(listOmpConfigs)).items,
    retry: false,
  });
  const profilesQuery = useQuery({
    queryKey: ['catalog', 'profiles', 'codex'],
    queryFn: async () => (await withNetworkGuard(listProfiles)).items,
    retry: false,
  });
  const upstreamsQuery = useQuery({ queryKey: ['provided', 'bindings', 'responses'], queryFn: () => gatewayUpstreams() });
  const activeAlias = upstreamsQuery.data?.activeAlias;
  const ompConfigs = ompQuery.data ?? [];
  const profiles = (profilesQuery.data ?? []).filter(
    (profile) => profile.framework === 'codex' && !!activeAlias && profile.upstreamAlias === activeAlias,
  );
  const validProfile = profiles.some((profile) => profile.id === profileId);
  const githubOptions = (githubConfigs.data?.items ?? []).filter((config) => config.credentialAvailable);
  const githubConfigId = githubOptions[0]?.id ?? '';
  const validGitHub = githubOptions.length === 1;
  const larkOptions = (larkConfigs.data?.items ?? []).filter((config) => config.secretSaved);
  const needsOmp = agents.includes('omp');
  const hasCodex = agents.includes('codex');

  const unsavedChanges = useUnsavedChanges(touched && !busy);

  function toggleAgent(agent: AgentName, checked: boolean) {
    setTouched(true);
    setFormError(null);
    setInstructions([]);
    setMCP([]);
    setAgents((current) =>
      checked ? [...new Set([...current, agent])] : current.filter((value) => value !== agent),
    );
    if (!checked && agent === 'omp') setOmpConfigId('');
    if (!checked && agent === 'codex') setProfileId('');
  }

  function submit() {
    if (busyRef.current) return;
    setFormError(null);
    setError(null);
    if (retryRequest) {
      void send(retryRequest);
      return;
    }
    const cleanName = name.trim();
    if (cleanName === '') return setFormError('名称必填。');
    if (cleanName.length > 256) return setFormError('名称最长 256 个字符。');
    if (agents.length === 0) return setFormError('至少选择一个 Agent。');
    if (needsOmp && ompConfigId === '') return setFormError('选择 OMP 时必须指定一份 OMP 配置。');
    if (hasCodex && (!validProfile || upstreamsQuery.isError || profilesQuery.isError))
      return setFormError('请选择当前 Responses 上游对应的 Codex 模型目录。');
    if (!validGitHub || githubConfigs.isError || candidateQuery.data?.ghVersion !== '2.97.0')
      return setFormError('请选择已完成授权的 GitHub 配置，并使用支持 gh 的运行组合。');
    if (larkConfigId && (larkConfigs.isError || !larkOptions.some((config) => config.id === larkConfigId) || candidateQuery.data?.larkVersion !== '1.0.99'))
      return setFormError('请选择已保存凭据的 Lark 配置，并使用支持 Lark 的运行组合。');
    if (!candidateQuery.data || agents.some((agent) => !candidateQuery.data.agents[agent]))
      return setFormError('当前运行组合未包含所选 Agent。');
    if (mcp.length && candidateQuery.data?.mcpVersion !== '1') return setFormError('请选择已验证 MCP 的运行组合。');
    if (skillTemplateId && (!skillPreview.data || skillConfirmed !== skillPreview.data.confirmation))
      return setFormError('请确认所选 skill 模板。');

    const resourcesParsed = parseYaml(resourcesText);
    if (resourcesParsed.error !== null) return setFormError(`resources：${resourcesParsed.error}`);
    const resources: unknown = resourcesParsed.doc.toJS();
    if (!isRecord(resources)) return setFormError('资源配置必须是映射。');
    const missing = missingResourceFields(resources);
    if (missing.length > 0) return setFormError(`resources 缺少：${missing.join('、')}。`);

    let config: Record<string, unknown> | undefined;
    if (configText.trim() !== '') {
      const configParsed = parseYaml(configText);
      if (configParsed.error !== null) return setFormError(`config：${configParsed.error}`);
      const parsed: unknown = configParsed.doc.toJS();
      if (!isRecord(parsed)) return setFormError('初始配置必须是映射。');
      config = parsed;
    }

    const request: Schemas['CreateContainerRequest'] = {
      name: cleanName,
      agents,
      resources,
      githubConfigId,
    };
    if (larkConfigId) request.larkConfigId = larkConfigId;
    if (needsOmp) request.ompConfigId = ompConfigId;
    if (hasCodex && profileId !== '') request.catalogProfileId = profileId;
    if (config !== undefined) request.config = config;
    if (instructions.length) request.instructions = instructions;
    if (mcp.length) request.mcp = mcp;
    if (publicSkillID) { request.publicSkillId = publicSkillID; request.skillConfirmation = publicSkillConfirmation; }
    if (skillTemplateId && skillPreview.data) {
      request.skillTemplateId = skillTemplateId;
      request.skillConfirmation = skillPreview.data.confirmation;
    }

    void send(request);
  }

  async function send(request: Schemas['CreateContainerRequest']) {
    busyRef.current = true;
    setBusy(true);
    try {
      const result = await withNetworkGuard(() => createContainer(request, idempotencyKey));
      setTouched(false);
      void queryClient.invalidateQueries({ queryKey: ['environments'] });
      navigate(`/environments/${encodeURIComponent(result.containerId)}`, { replace: true });
    } catch (err) {
      setError(err);
      setRetryRequest(err instanceof ApiError && err.status === 0 ? request : null);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  return (
    <div className="page env-create">
      {unsavedChanges}
      <div className="page-head">
        <div>
          <Link className="back-link" to="/environments">
            <Icon name="arrow-left" size={14} /> 环境
          </Link>
          <h2>新建环境</h2>
        </div>
      </div>

      <ErrorBanner error={error} />
      {candidateQuery.error instanceof ApiError && candidateQuery.error.status === 404 ? (
        <p>
          尚未登记运行组合。
          <Link className="back-link" to="/runtime-assets">
            前往运行资产
          </Link>
        </p>
      ) : (
        <ErrorBanner error={candidateQuery.error} />
      )}
      {retryRequest ? (
        <div className="banner banner-warning" role="status">
          <Icon name="alert" /><span>上次提交结果未知，将使用原内容和操作键重试。</span>
        </div>
      ) : null}

      <section className="card">
        <label className="form-field">
          <span>名称 <span className="required-mark" aria-hidden="true">*</span></span>
          <input
            value={name}
            onChange={(event) => {
              setName(event.target.value);
              setTouched(true);
              setFormError(null);
            }}
            autoComplete="off"
            maxLength={256}
            required
          />
        </label>

        <div className="form-field">
          <span>Agent <span className="required-mark" aria-hidden="true">*</span></span>
          <div className="env-agent-picker">
            {(['codex', 'omp'] as const).map((agent) => (
              <label key={agent} className={`env-agent-option${agents.includes(agent) ? ' selected' : ''}`}>
                <input
                  type="checkbox"
                  checked={agents.includes(agent)}
                  onChange={(event) => toggleAgent(agent, event.target.checked)}
                />
                {agent}
              </label>
            ))}
          </div>
        </div>

        {needsOmp ? (
          <div className="form-field">
            <div className="section-head">
              <span>OMP 配置 <span className="required-mark" aria-hidden="true">*</span></span>
              <Link className="btn btn-small" to="/agent-config/omp">管理配置</Link>
            </div>
            <SelectMenu
              ariaLabel="选择 OMP 配置"
              value={ompConfigId}
              onChange={(value) => {
                setOmpConfigId(value);
                setTouched(true);
                setFormError(null);
              }}
              disabled={busy || !ompConfigs.length}
              placeholder={ompQuery.isPending ? '读取中…' : ompQuery.isError ? '读取失败' : ompConfigs.length ? '选择配置' : '暂无配置'}
              searchable
              searchPlaceholder="搜索名称或 ID"
              options={ompConfigs.map((config) => ({
                value: config.id,
                label: config.name,
                note: `${config.id} · v${config.version}`,
              }))}
            />
            <ErrorBanner error={ompQuery.error} />
          </div>
        ) : null}

        {hasCodex ? (
          <div className="form-field">
            <div className="section-head">
              <span>Codex 模型目录 <span className="required-mark" aria-hidden="true">*</span></span>
              <Link className="btn btn-small" to="/agent-config/codex">管理配置</Link>
            </div>
            <SelectMenu
              ariaLabel="Codex 模型目录"
              value={profileId}
              onChange={(value) => {
                setProfileId(value);
                setTouched(true);
              }}
              disabled={busy || profilesQuery.isPending || profilesQuery.isError || upstreamsQuery.isPending || upstreamsQuery.isError || !activeAlias}
              placeholder="选择模型目录"
              searchable
              searchPlaceholder="搜索名称或 ID"
              options={profiles.map((profile) => ({
                value: profile.id,
                label: profile.name,
                note: profile.id,
              }))}
            />
            <ErrorBanner error={profilesQuery.error ?? upstreamsQuery.error} />
            {upstreamsQuery.isSuccess && !activeAlias ? <p className="env-form-error" role="alert">请先配置唯一的 Responses 生效上游。</p> : null}
          </div>
        ) : null}

        <div className="form-field">
          <div className="section-head">
            <span>GitHub 授权 <span className="required-mark" aria-hidden="true">*</span></span>
            <Link className="btn btn-small" to="/external-cli">管理配置</Link>
          </div>
          {githubOptions[0] ? <div className="row">
            <span className="resource-name" title="GitHub 配置名称">{githubOptions[0].name}</span>
            <span className="muted" aria-hidden="true">·</span>
            <span className="badge mono" title="GitHub 账号">@{githubOptions[0].login}</span>
          </div> : <div className="banner banner-warning" role="status"><Icon name="alert" /><span>请先到外部 CLI 授权 GitHub 账号。</span></div>}
          <ErrorBanner error={githubConfigs.error} />
          {candidateQuery.isSuccess && candidateQuery.data.ghVersion !== '2.97.0' ? <p className="env-form-error" role="alert">当前运行组合不支持 GitHub 授权。</p> : null}
        </div>
        <div className="form-field">
          <div className="section-head">
            <span>Lark 应用（可选）</span>
            <Link className="btn btn-small" to="/external-cli">管理配置</Link>
          </div>
          <SelectMenu ariaLabel="Lark 应用" value={larkConfigId} onChange={(value) => { setLarkConfigId(value); setTouched(true); }}
            disabled={busy}
            placeholder="不注入 Lark" searchable searchPlaceholder="搜索名称或 ID"
            options={[{ value: '', label: '不注入 Lark' }, ...larkOptions.map((config) => ({ value: config.id, label: `${config.name} · ${config.appId}`, note: config.id }))]} />
          {larkConfigs.isError ? <p className="env-form-error" role="alert">Lark 配置列表读取失败；不选择 Lark 仍可创建环境。<button type="button" className="btn btn-small" onClick={() => void larkConfigs.refetch()}>重试</button></p> : null}
          {larkConfigId && candidateQuery.isSuccess && candidateQuery.data.larkVersion !== '1.0.99' ? <p className="env-form-error" role="alert">当前运行组合不支持 Lark。</p> : null}
        </div>
        <button
          type="button"
          className="btn btn-ghost btn-small"
          onClick={() => setShowMore((value) => !value)}
        >
          <Icon name="chevron-down" size={14} /> {showMore ? '收起资源与配置' : '资源与高级配置'}
        </button>
        {showMore ? (
          <div className="stack">
            <div className="form-field">
              <span>Skill 模板</span>
              <SelectMenu ariaLabel="Skill 模板" value={skillTemplateId} onChange={(value) => { setSkillTemplateId(value); setSkillConfirmed(''); setPublicSkillID(''); setPublicSkillConfirmation(''); setTouched(true); }}
                disabled={busy || skillTemplates.isPending || skillTemplates.isError}
                searchable searchPlaceholder="搜索名称或 ID"
                options={[{ value: '', label: '不注入' }, ...(skillTemplates.data?.items ?? []).map((template) => ({ value: template.id, label: template.name, note: template.id }))]} />
            </div>
            <ErrorBanner error={skillTemplates.error ?? skillPreview.error} />
            {skillTemplateId && skillPreview.data ? <div>
              <p className="muted">注入目录：{skillPreview.data.replace.join('、') || '无'}</p>
              <label><input type="checkbox" checked={skillConfirmed === skillPreview.data.confirmation} onChange={(event) => setSkillConfirmed(event.target.checked ? skillPreview.data!.confirmation : '')} />确认注入并覆盖同名 skill</label>
              <button type="button" className="btn btn-small" onClick={() => { setSkillConfirmed(''); void skillPreview.refetch(); }}>刷新预览</button>
            </div> : null}
            <InitialInstructions agents={agents} value={instructions} onChange={(value) => { setInstructions(value); setTouched(true); }} />
            <InitialMCP agents={agents} value={mcp} onChange={(value) => { setMCP(value); setTouched(true); }} />
            <InitialPublicResources agents={agents} skillID={publicSkillID} onSkill={(id, confirmation) => { setPublicSkillID(id); setPublicSkillConfirmation(confirmation); setSkillTemplateId(''); setSkillConfirmed(''); setTouched(true); }} instructions={instructions} onInstructions={(value) => { setInstructions(value); setTouched(true); }} mcp={mcp} onMCP={(value) => { setMCP(value); setTouched(true); }} />
            <label className="form-field">
              <span>CPU 与内存资源 <span className="required-mark" aria-hidden="true">*</span></span>
              <YamlEditor
                value={resourcesText}
                onChange={(value) => {
                  setResourcesText(value);
                  setTouched(true);
                  setFormError(null);
                }}
                ariaLabel="resources YAML"
                compact
              />
            </label>
            <div className="form-field">
              <span>附加配置</span>
              <small>平台保存并投影的 JSON 对象，不会修改 Codex 或 OMP 原生配置。</small>
              <YamlEditor
                value={configText}
                onChange={(value) => {
                  setConfigText(value);
                  setTouched(true);
                  setFormError(null);
                }}
                ariaLabel="初始附加配置 YAML"
                compact
              />
            </div>
          </div>
        ) : null}

        {formError !== null ? (
          <div className="env-form-error" role="alert">
            {formError}
          </div>
        ) : null}

        <div className="row">
          <button
            type="button"
            className="btn btn-primary"
            onClick={submit}
            disabled={
              busy || (!retryRequest && (
                !name.trim() ||
                !candidateQuery.data ||
                candidateQuery.data.ghVersion !== '2.97.0' ||
                !validGitHub || githubConfigs.isError ||
                (Boolean(larkConfigId) && (larkConfigs.isError || !larkOptions.some((config) => config.id === larkConfigId) || candidateQuery.data.larkVersion !== '1.0.99')) ||
                (hasCodex && (!validProfile || upstreamsQuery.isError || profilesQuery.isError)) ||
                !agents.length ||
                agents.some((agent) => !candidateQuery.data.agents[agent]) ||
                (needsOmp && !ompConfigId)
              ))
            }
          >
            <Icon name={busy ? 'refresh' : 'plus'} size={14} className={busy ? 'spin' : undefined} />
            {busy ? '提交中…' : retryRequest ? '重试同一请求' : '创建环境'}
          </button>
        </div>
      </section>
    </div>
  );
}

/** 四项缺一后端即 422；前端点名缺项，不用“无效 JSON”笼统报错。 */
function missingResourceFields(resources: Record<string, unknown>): string[] {
  const missing: string[] = [];
  for (const [group, fields] of [
    ['requests', ['cpu', 'memory']],
    ['limits', ['cpu', 'memory']],
  ] as const) {
    const node = resources[group];
    if (!isRecord(node)) {
      missing.push(`${group}.*`);
      continue;
    }
    for (const field of fields) {
      const value = node[field];
      if (typeof value !== 'string' || value.trim() === '') missing.push(`${group}.${field}`);
    }
  }
  return missing;
}
