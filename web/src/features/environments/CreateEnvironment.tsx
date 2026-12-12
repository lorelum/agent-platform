import { useRef, useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { useQueryClient, useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson, isRecord, withNetworkGuard } from '../../api/client';
import { getContainer } from '../../api/containers';
import { createContainer } from './api';
import { getResidentCandidate } from '../runtime-assets/api';
import { listGitHubConfigs } from '../assembly/connections/api';
import { listLarkConfigs } from '../assembly/lark-api';
import { listOmpConfigs } from '../assembly/agentconfig/api';
import { listProfiles } from '../assembly/catalog/api';
import { listSkillTemplates } from '../assembly/skills-api';
import { snapshotInitialInstruction } from '../assembly/instructions-api';
import { providedBindings as gatewayUpstreams } from '../assembly/provided-models';
import { ErrorBanner, Icon, SelectMenu, YamlEditor, useUnsavedChanges } from '../../shared/ui';
import { parseYaml } from '../../shared/yaml';
import './environments.css';
import { InitialInstructions } from '../assembly/InstructionsPanel';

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
  const [agents, setAgents] = useState<AgentName[]>(['codex']);
  const [showMore, setShowMore] = useState(false);
  const [ompConfigId, setOmpConfigId] = useState('');
  const [customEnabled, setCustomEnabled] = useState(false);
  const githubConfigs = useQuery({ queryKey: ['github-configs'], queryFn: listGitHubConfigs });
  const [larkConfigId, setLarkConfigId] = useState('');
  const larkConfigs = useQuery({ queryKey: ['lark-configs'], queryFn: listLarkConfigs, enabled: showMore || !!larkConfigId });
  const [profileId, setProfileId] = useState('');
  const needsOmp = agents.includes('omp');
  const hasCodex = agents.includes('codex');
  const [resourcesText, setResourcesText] = useState(RESOURCES_TEMPLATE);
  const [configText, setConfigText] = useState('');
  const [skillTemplateId, setSkillTemplateId] = useState('');
  const [instructions, setInstructions] = useState<Partial<Record<string, string>>>({});
  const skillTemplates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates, enabled: showMore });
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
    enabled: needsOmp,
    queryFn: async () => (await withNetworkGuard(listOmpConfigs)).items,
    retry: false,
  });
  const profilesQuery = useQuery({
    queryKey: ['catalog', 'profiles', 'codex'],
    enabled: hasCodex,
    queryFn: async () => (await withNetworkGuard(listProfiles)).items,
    retry: false,
  });
  const upstreamsQuery = useQuery({ queryKey: ['provided', 'bindings', 'responses'], queryFn: () => gatewayUpstreams(), enabled: hasCodex });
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

  const unsavedChanges = useUnsavedChanges(touched && !busy);

  function toggleAgent(agent: AgentName, checked: boolean) {
    setTouched(true);
    setFormError(null);
    setInstructions({});
    setAgents((current) =>
      checked ? [...new Set([...current, agent])] : current.filter((value) => value !== agent),
    );
    if (!checked && agent === 'omp') {
      setOmpConfigId('');
      setCustomEnabled(false);
    }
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
    if (needsOmp && customEnabled) request.customEnabled = true;
    if (hasCodex && profileId !== '') request.catalogProfileId = profileId;
    if (config !== undefined) request.config = config;
    const instructionIds = agents.flatMap((agent) => instructions[agent] || []);
    void send(request, { instructionIds, skillTemplateId });
  }

  async function send(request: Schemas['CreateContainerRequest'], initial?: { instructionIds: string[]; skillTemplateId: string }) {
    busyRef.current = true;
    setBusy(true);
    try {
      if (initial && (initial.instructionIds.length || initial.skillTemplateId)) {
        try {
          const [instructionSnapshots, skillSnapshot] = await Promise.all([
            Promise.all(initial.instructionIds.map(snapshotInitialInstruction)),
            initial.skillTemplateId ? readJson<Schemas['SkillsPreview']>(await authedFetch(`/v1/skill-templates/${encodeURIComponent(initial.skillTemplateId)}/preview`, { method: 'POST' })) : undefined,
          ]);
          if (instructionSnapshots.length) request.instructions = instructionSnapshots;
          if (skillSnapshot) {
            request.skillTemplateId = initial.skillTemplateId;
            request.skillConfirmation = skillSnapshot.confirmation;
          }
        } catch (err) {
          setError(err);
          return;
        }
      }
      const result = await withNetworkGuard(() => createContainer(request, idempotencyKey));
      setTouched(false);
      void queryClient.invalidateQueries({ queryKey: ['environments'] });
      void queryClient.prefetchQuery({
        queryKey: ['environment', result.containerId],
        queryFn: () => withNetworkGuard(() => getContainer(result.containerId)),
        retry: false,
      });
      navigate(`/environments/${encodeURIComponent(result.containerId)}`, {
        replace: true,
        state: { creation: { ...result, name: request.name } },
      });
    } catch (err) {
      setError(err);
      if (err instanceof ApiError && (err.status === 0 || err.status >= 500)) setRetryRequest(request);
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
        {retryRequest ? <div className="env-facts" aria-label="原创建请求">
          <div><span className="resource-meta">环境名称</span><h3>{retryRequest.name}</h3></div>
          <div><span className="resource-meta">Agent</span><p>{[...(retryRequest.agents ?? []), ...(retryRequest.customEnabled ? ['Custom'] : [])].join(' · ')}</p></div>
        </div> : <fieldset className="form-fields stack" disabled={busy}>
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
                  disabled={busy}
                  onChange={(event) => toggleAgent(agent, event.target.checked)}
                />
                {agent === 'codex' ? 'Codex' : 'OMP'}
              </label>
            ))}
            <label className={`env-agent-option${needsOmp && customEnabled ? ' selected' : ''}`} title={!needsOmp ? '需要先选择 OMP' : undefined}>
              <input type="checkbox" checked={needsOmp && customEnabled} disabled={!needsOmp || busy || !!retryRequest}
                onChange={event => { setCustomEnabled(event.target.checked); setTouched(true); }} />
              Custom
            </label>
          </div>
          {candidateQuery.data && agents.some(a => !candidateQuery.data.agents[a]) && <p className="env-form-error">当前运行组合未包含 {agents.filter(a => !candidateQuery.data.agents[a]).join('、')}。</p>}
        </div>

        {needsOmp ? (
          <div className="form-field">
            <div className="section-head">
              <span>OMP 配置 <span className="required-mark" aria-hidden="true">*</span></span>
              <Link className="btn btn-small" to="/agent-config/omp">管理配置</Link>
            </div>
            <SelectMenu
              ariaLabel="选择 OMP 配置"
              popupClassName="env-create-picker"
              value={ompConfigId}
              onChange={(value) => {
                setOmpConfigId(value);
                setTouched(true);
                setFormError(null);
              }}
              disabled={busy || !ompConfigs.length}
              placeholder={ompQuery.isPending ? '读取中…' : ompQuery.isError ? '读取失败' : ompConfigs.length ? '选择配置' : '暂无配置'}
              options={ompConfigs.map((config) => ({
                value: config.id,
                label: config.name,
                note: `v${config.version}`,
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
              popupClassName="env-create-picker"
              value={profileId}
              onChange={(value) => {
                setProfileId(value);
                setTouched(true);
              }}
              disabled={busy || profilesQuery.isPending || profilesQuery.isError || upstreamsQuery.isPending || upstreamsQuery.isError || !activeAlias}
              placeholder={profilesQuery.isPending || upstreamsQuery.isPending ? '读取中…' : '选择模型目录'}
              options={profiles.map((profile) => ({
                value: profile.id,
                label: profile.name,
              }))}
            />
            <ErrorBanner error={profilesQuery.error ?? upstreamsQuery.error} />
            {upstreamsQuery.isSuccess && !activeAlias ? <p className="env-form-error" role="alert">请先配置唯一的 Responses 生效上游。</p> : null}
            {activeAlias && profilesQuery.isSuccess && !profiles.length && <p className="env-form-error">没有与上游「{activeAlias}」匹配的 Codex 模型目录。</p>}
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
          </div> : githubConfigs.isPending ? (
            <span className="muted" role="status">正在读取 GitHub 授权…</span>
          ) : githubConfigs.isSuccess ? (
            <div className="banner banner-warning" role="status"><Icon name="alert" /><span>请先到外部 CLI 授权 GitHub 账号。</span></div>
          ) : null}
          <ErrorBanner error={githubConfigs.error} />
          {candidateQuery.isSuccess && candidateQuery.data.ghVersion !== '2.97.0' ? <p className="env-form-error" role="alert">当前运行组合不支持 GitHub 授权。</p> : null}
        </div>
        <button
          type="button"
          className="btn btn-ghost btn-small"
          onClick={() => setShowMore((value) => !value)}
          aria-expanded={showMore}
        >
          <Icon name="chevron-down" size={14} /> {showMore ? '收起资源与配置' : '资源与高级配置'}
        </button>
        {showMore ? (
          <div className="stack">
            <div className="form-field">
              <div className="section-head">
                <span>Lark 应用</span>
                <Link className="btn btn-small" to="/external-cli">管理配置</Link>
              </div>
              <SelectMenu ariaLabel="Lark 应用" value={larkConfigId} onChange={(value) => { setLarkConfigId(value); setTouched(true); }}
                popupClassName="env-create-picker env-create-picker-optional"
                disabled={busy}
                options={[{ value: '', label: '不注入', triggerLabel: larkConfigs.isPending ? '读取中…' : undefined }, ...larkOptions.map((config) => ({ value: config.id, label: config.name, note: config.appId }))]} />
              {larkConfigs.isError ? <div className="row"><ErrorBanner error={larkConfigs.error} /><button type="button" className="btn btn-small" onClick={() => void larkConfigs.refetch()}>重试</button></div> : null}
              {larkConfigId && candidateQuery.isSuccess && candidateQuery.data.larkVersion !== '1.0.99' ? <p className="env-form-error" role="alert">当前运行组合不支持 Lark。</p> : null}
            </div>
            <div className="form-field">
              <span>Skill 模板</span>
              <SelectMenu ariaLabel="Skill 模板" value={skillTemplateId} onChange={(value) => { setSkillTemplateId(value); setTouched(true); }}
                popupClassName="env-create-picker env-create-picker-optional"
                disabled={busy || skillTemplates.isPending || skillTemplates.isError}
                options={[{ value: '', label: '不注入', triggerLabel: skillTemplates.isPending ? '读取中…' : undefined }, ...(skillTemplates.data?.items ?? []).map((template) => ({ value: template.id, label: template.name }))]} />
            </div>
            <ErrorBanner error={skillTemplates.error} />
            <InitialInstructions agents={agents} value={instructions} disabled={busy} onChange={(agent, id) => {
              setInstructions((current) => ({ ...current, [agent]: id })); setTouched(true);
            }} />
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
        </fieldset>}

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
          {busy ? <span className="muted" role="status">等待控制面受理；受理后将打开环境详情。</span> : null}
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
