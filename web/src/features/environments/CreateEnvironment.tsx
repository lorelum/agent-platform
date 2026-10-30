import { useRef, useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { useQueryClient, useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson, isRecord, withNetworkGuard } from '../../api/client';
import { createContainer } from './api';
import { getResidentCandidate } from '../runtime-assets/api';
import { listGitHubConfigs } from '../assembly/connections/api';
import { listOmpConfigs } from '../assembly/agentconfig/api';
import { listProfiles } from '../assembly/catalog/api';
import { listSkillTemplates } from '../assembly/skills/api';
import { ErrorBanner, Icon, InfoBanner, Loading, SelectMenu, YamlEditor, useUnsavedChanges } from '../../shared/ui';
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
  const [agents, setAgents] = useState<AgentName[]>(['codex', 'omp']);
  const [ompConfigId, setOmpConfigId] = useState('');
  const [githubConfigId, setGitHubConfigId] = useState('');
  const githubConfigs = useQuery({ queryKey: ['github-configs'], queryFn: listGitHubConfigs });
  const [profileId, setProfileId] = useState('');
  const [showMore, setShowMore] = useState(false);
  const [resourcesText, setResourcesText] = useState(RESOURCES_TEMPLATE);
  const [configText, setConfigText] = useState('');
  const [skillTemplateId, setSkillTemplateId] = useState('');
  const [skillConfirmed, setSkillConfirmed] = useState('');
  const [instructions, setInstructions] = useState<NonNullable<Schemas['CreateContainerRequest']['instructions']>>([]);
  const skillTemplates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates });
  const skillPreview = useQuery({
    queryKey: ['initial-skills-preview', skillTemplateId],
    enabled: !!skillTemplateId,
    queryFn: async () => readJson<Schemas['SkillsPreview']>(await authedFetch(`/v1/skill-templates/${skillTemplateId}/preview`, { method: 'POST' })),
  });
  const [formError, setFormError] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [uncertain, setUncertain] = useState(false);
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
  const ompConfigs = ompQuery.data ?? [];
  const profiles = (profilesQuery.data ?? []).filter((profile) => profile.framework === 'codex');
  const needsOmp = agents.includes('omp');
  const hasCodex = agents.includes('codex');

  const unsavedChanges = useUnsavedChanges(touched && !busy);

  function toggleAgent(agent: AgentName, checked: boolean) {
    setTouched(true);
    setFormError(null);
    setInstructions([]);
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
    const cleanName = name.trim();
    if (cleanName === '') return setFormError('名称必填。');
    if (cleanName.length > 256) return setFormError('名称最长 256 个字符。');
    if (agents.length === 0) return setFormError('至少选择一个 Agent。');
    if (needsOmp && ompConfigId === '') return setFormError('选择 OMP 时必须指定一份 OMP 配置。');
    if (!candidateQuery.data || agents.some((agent) => !candidateQuery.data.agents[agent]))
      return setFormError('当前运行组合未包含所选 Agent。');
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
    };
    if (needsOmp) request.ompConfigId = ompConfigId;
    if (githubConfigId) request.githubConfigId = githubConfigId;
    if (hasCodex && profileId !== '') request.catalogProfileId = profileId;
    if (config !== undefined) request.config = config;
    if (instructions.length) request.instructions = instructions;
    if (skillTemplateId && skillPreview.data) {
      request.skillTemplateId = skillTemplateId;
      request.skillConfirmation = skillPreview.data.confirmation;
    }

    void (async () => {
      busyRef.current = true;
      setBusy(true);
      setUncertain(false);
      try {
        const result = await withNetworkGuard(() => createContainer(request, idempotencyKey));
        setTouched(false);
        void queryClient.invalidateQueries({ queryKey: ['environments'] });
        navigate(`/environments/${encodeURIComponent(result.containerId)}`, { replace: true });
      } catch (err) {
        setError(err);
        // 网络中断/超时无法区分“未发出”与“已受理”：保留同一幂等键，重试安全。
        if (err instanceof ApiError && err.status === 0) setUncertain(true);
      } finally {
        busyRef.current = false;
        setBusy(false);
      }
    })();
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
      {uncertain ? (
        <InfoBanner title="上次提交结果未知">
          保留同一幂等键，可以直接再次提交；相同请求不会重复创建。提交前请核对连接。
        </InfoBanner>
      ) : null}

      <section className="card">
        <label className="form-field">
          <span>名称</span>
          <input
            value={name}
            onChange={(event) => {
              setName(event.target.value);
              setTouched(true);
              setFormError(null);
            }}
            autoComplete="off"
            maxLength={256}
          />
        </label>

        <div className="form-field">
          <span>Agent</span>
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
            <span>OMP 配置</span>
            {ompQuery.isPending ? <Loading label="读取 OMP 配置…" /> : null}
            {ompQuery.error ? <span className="muted">读取 OMP 配置失败；请稍后重试。</span> : null}
            {ompQuery.data ? (
              ompConfigs.length === 0 ? (
                <span className="muted">
                  <Link to="/agent-config/omp/new">新建 OMP 配置</Link>
                </span>
              ) : (
                <SelectMenu
                  ariaLabel="选择 OMP 配置"
                  value={ompConfigId}
                  onChange={(value) => {
                    setOmpConfigId(value);
                    setTouched(true);
                    setFormError(null);
                  }}
                  placeholder="选择配置"
                  searchable
                  searchPlaceholder="搜索名称或 ID"
                  options={ompConfigs.map((config) => ({
                    value: config.id,
                    label: `${config.name}（${config.id}）`,
                    note: `version ${config.version}`,
                  }))}
                />
              )
            ) : null}
          </div>
        ) : null}

        {hasCodex ? (
          <div className="form-field">
            <span>Codex 模型目录（可选）</span>
            {profilesQuery.isPending ? <Loading label="读取 profile…" /> : null}
            {profilesQuery.error ? <span className="muted">读取 profile 失败；可以暂不绑定。</span> : null}
            {profilesQuery.data ? (
              <SelectMenu
                ariaLabel="Codex 模型目录"
                value={profileId}
                onChange={(value) => {
                  setProfileId(value);
                  setTouched(true);
                }}
                placeholder="不绑定，稍后激活"
                searchable
                searchPlaceholder="搜索名称或 ID"
                options={[
                  { value: '', label: '不绑定，稍后激活' },
                  ...profiles.map((profile) => ({
                    value: profile.id,
                    label: `${profile.name}（${profile.id}）`,
                  })),
                ]}
              />
            ) : null}
          </div>
        ) : null}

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
              <span>GitHub 授权（可选，Codex / OMP 共用）</span>
              <SelectMenu ariaLabel="GitHub 授权" value={githubConfigId} onChange={(value) => { setGitHubConfigId(value); setTouched(true); }} disabled={busy}
                options={[{ value: '', label: '不授权' }, ...(candidateQuery.data?.ghVersion === '2.97.0' ? (githubConfigs.data?.items ?? []).filter((config) => config.credentialAvailable).map((config) => ({ value: config.id, label: `${config.name} · ${config.login}` })) : [])]} />
              <span className="muted">{candidateQuery.data?.ghVersion === '2.97.0' ? '可与其他环境显式复用；更换 PAT 将影响全部引用者。' : '当前候选不支持受管 gh，需先登记通过冒烟的完整组合。'} <Link to="/external-cli">管理配置</Link></span>
            </div>
            <ErrorBanner error={githubConfigs.error} />
            <label className="form-field">
              <span>skill 模板（可选）</span>
              <select aria-label="skill 模板" value={skillTemplateId} onChange={(event) => { setSkillTemplateId(event.target.value); setSkillConfirmed(''); setTouched(true); }}>
                <option value="">不注入</option>
                {skillTemplates.data?.items.map((template) => <option key={template.id} value={template.id}>{template.name}</option>)}
              </select>
            </label>
            <ErrorBanner error={skillTemplates.error ?? skillPreview.error} />
            {skillTemplateId && skillPreview.data ? <div>
              <p className="muted">注入目录：{skillPreview.data.replace.join('、') || '无'}</p>
              <label><input type="checkbox" checked={skillConfirmed === skillPreview.data.confirmation} onChange={(event) => setSkillConfirmed(event.target.checked ? skillPreview.data!.confirmation : '')} />确认注入并覆盖同名 skill</label>
              <button type="button" className="btn btn-small" onClick={() => { setSkillConfirmed(''); void skillPreview.refetch(); }}>刷新预览</button>
            </div> : null}
            <InitialInstructions agents={agents} value={instructions} onChange={(value) => { setInstructions(value); setTouched(true); }} />
            <label className="form-field">
              <span>CPU 与内存资源</span>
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
              <span>附加配置（高级，可留空）</span>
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
              busy ||
              !name.trim() ||
              !candidateQuery.data ||
              !agents.length ||
              agents.some((agent) => !candidateQuery.data.agents[agent]) ||
              (needsOmp && !ompConfigId)
            }
          >
            <Icon name={busy ? 'refresh' : 'plus'} size={14} className={busy ? 'spin' : undefined} />
            {busy ? '提交中…' : uncertain ? '重试同一请求' : '创建环境'}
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
