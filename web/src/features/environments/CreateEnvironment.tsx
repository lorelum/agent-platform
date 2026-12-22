import { useEffect, useRef, useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Agent, Schemas } from '@/api/client';
import { ApiError, authedFetch, isRecord, readJson, withNetworkGuard } from '@/api/client';
import { getContainer } from '@/api/containers';
import { queryKeys } from '@/api/queryKeys';
import { createContainer } from './api';
import { getResidentCandidateOptional, listResidentAgents } from '@/features/runtime-assets/api';
import { listGitHubConfigs } from '@/features/external-cli/api';
import { listLarkConfigs } from '@/features/external-cli/lark-api';
import { listOmpConfigs } from '@/features/agent-config/omp/api';
import { createDefaultCodexCatalog, listProfiles } from '@/features/agent-config/codex/api';
import { GitHubAuthorizationDialog } from '@/features/external-cli/ExternalCLI';
import { listSkillTemplates } from '@/features/resources/skills/api';
import { snapshotInitialInstruction } from '@/features/resources/instructions/api';
import { providedBindings as gatewayUpstreams } from '@/features/agent-config/provided-models';
import { ErrorBanner, FeedbackBanner, useToast } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Disclosure, Field, PageHeader, PageShell } from '@/components/Layout';
import { SelectMenu } from '@/components/SelectMenu';
import { InitialInstructions } from '@/features/resources/instructions/InstructionsPanel';

type ResourceSpec = { reqCpu: string; reqMem: string; limCpu: string; limMem: string };

/** 常用计算资源预设；标准预设与后端常驻环境默认资源一致。 */
const RESOURCE_PRESETS: ReadonlyArray<{ id: string; title: string; spec: string; values: ResourceSpec }> = [
  {
    id: 'light',
    title: '轻量',
    spec: '1 核 / 2 GiB',
    values: { reqCpu: '250m', reqMem: '512Mi', limCpu: '1', limMem: '2Gi' },
  },
  {
    id: 'standard',
    title: '标准（推荐）',
    spec: '2 核 / 4 GiB',
    values: { reqCpu: '250m', reqMem: '512Mi', limCpu: '2', limMem: '4Gi' },
  },
  {
    id: 'high',
    title: '高性能',
    spec: '4 核 / 8 GiB',
    values: { reqCpu: '500m', reqMem: '1Gi', limCpu: '4', limMem: '8Gi' },
  },
];

const DEFAULT_RESOURCES: ResourceSpec = RESOURCE_PRESETS[1].values;

const AGENT_DESCRIPTIONS: Readonly<Record<string, { badge?: string; desc: string }>> = {
  codex: {
    badge: '推荐',
    desc: '主力编程与 PR 协作 Agent，可直接使用平台模型网关目录。',
  },
  omp: {
    desc: '支持自定义多模型配置，也是启用自定义 Agent 的运行底座。',
  },
};

export default function CreateEnvironment() {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const toast = useToast();
  const [name, setName] = useState('');
  const [agents, setAgents] = useState<Agent[]>(['codex']);
  const [showMore, setShowMore] = useState(false);
  const [ompConfigId, setOmpConfigId] = useState('');
  const [customEnabled, setCustomEnabled] = useState(false);
  const [authorizingGitHub, setAuthorizingGitHub] = useState(false);
  const [creatingCatalog, setCreatingCatalog] = useState(false);
  const githubConfigs = useQuery({ queryKey: ['github-configs'], queryFn: listGitHubConfigs });
  const [larkConfigId, setLarkConfigId] = useState('');
  const larkConfigs = useQuery({
    queryKey: ['lark-configs'],
    queryFn: listLarkConfigs,
    enabled: showMore || !!larkConfigId,
  });
  const [profileId, setProfileId] = useState('');
  const needsOmp = agents.includes('omp');
  const hasCodex = agents.includes('codex');
  const [resourceSpec, setResourceSpec] = useState<ResourceSpec>(DEFAULT_RESOURCES);
  const [skillTemplateId, setSkillTemplateId] = useState('');
  const [instructions, setInstructions] = useState<Partial<Record<string, string>>>({});
  const skillTemplates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates, enabled: showMore });
  const [formError, setFormError] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [retryRequest, setRetryRequest] = useState<Schemas['CreateContainerRequest'] | null>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);
  const profileManuallyChanged = useRef(false);
  const ompManuallyChanged = useRef(false);
  // 一次表单实例一个键：提交失败/超时后重试复用同一键，202 重放不会双建。
  const [idempotencyKey] = useState(() => crypto.randomUUID());

  const candidateQuery = useQuery({
    queryKey: queryKeys.runtimeAssets.resident(),
    queryFn: getResidentCandidateOptional,
  });
  const residentAgentsQuery = useQuery({
    queryKey: queryKeys.runtimeAssets.residentAgents(),
    queryFn: listResidentAgents,
    staleTime: Infinity,
  });
  const availableAgents = residentAgentsQuery.data ?? [];
  const agentsMetadataReady = residentAgentsQuery.isSuccess && availableAgents.length > 0;
  const agentsSelectionValid =
    agentsMetadataReady &&
    agents.length > 0 &&
    agents.every((selected) => availableAgents.some((item) => item.id === selected));
  const instructionCapableAgents = agents.filter((selected) =>
    availableAgents.some((item) => item.id === selected && item.capabilities.instructions),
  );
  const candidate = candidateQuery.data;
  const ompQuery = useQuery({
    queryKey: queryKeys.agentConfig.ompConfigs(),
    enabled: needsOmp,
    queryFn: async () => (await withNetworkGuard(listOmpConfigs)).items,
    retry: false,
  });
  const profilesQuery = useQuery({
    queryKey: queryKeys.agentConfig.catalogProfiles('codex'),
    enabled: hasCodex,
    queryFn: async () => (await withNetworkGuard(listProfiles)).items,
    retry: false,
  });
  const upstreamsQuery = useQuery({
    queryKey: queryKeys.agentConfig.providedBindings('responses'),
    queryFn: () => gatewayUpstreams(),
    enabled: hasCodex,
  });
  const activeAlias = upstreamsQuery.data?.activeAlias;
  const ompConfigs = ompQuery.data ?? [];
  const profiles = (profilesQuery.data ?? []).filter(
    (profile) => profile.framework === 'codex' && !!activeAlias && profile.upstreamAlias === activeAlias,
  );
  const validProfile = profiles.some((profile) => profile.id === profileId);
  const githubItems = githubConfigs.data?.items ?? [];
  const githubOptions = githubItems.filter((config) => config.credentialAvailable);
  const pendingGitHub = githubItems.find((config) => !config.credentialAvailable);
  const githubConfigId = githubOptions[0]?.id ?? '';
  const validGitHub = githubOptions.length === 1;
  const larkOptions = (larkConfigs.data?.items ?? []).filter((config) => config.secretSaved);
  const activePreset =
    RESOURCE_PRESETS.find(
      (preset) =>
        preset.values.reqCpu === resourceSpec.reqCpu.trim() &&
        preset.values.reqMem === resourceSpec.reqMem.trim() &&
        preset.values.limCpu === resourceSpec.limCpu.trim() &&
        preset.values.limMem === resourceSpec.limMem.trim(),
    )?.id ?? null;

  const singleProfileId = hasCodex && profiles.length === 1 ? profiles[0].id : '';
  useEffect(() => {
    if (!profileManuallyChanged.current && singleProfileId && profileId === '') {
      setProfileId(singleProfileId);
    }
  }, [singleProfileId, profileId]);

  const singleOmpConfigId = needsOmp && ompConfigs.length === 1 ? ompConfigs[0].id : '';
  useEffect(() => {
    if (!ompManuallyChanged.current && singleOmpConfigId && ompConfigId === '') {
      setOmpConfigId(singleOmpConfigId);
    }
  }, [singleOmpConfigId, ompConfigId]);

  function toggleAgent(agent: Agent, checked: boolean) {
    setFormError(null);
    setInstructions({});
    setAgents((current) =>
      checked ? [...new Set([...current, agent])] : current.filter((value) => value !== agent),
    );
    if (!checked && agent === 'omp') {
      ompManuallyChanged.current = false;
      setOmpConfigId('');
      setCustomEnabled(false);
    }
    if (!checked && agent === 'codex') {
      profileManuallyChanged.current = false;
      setProfileId('');
    }
  }

  async function onCreateDefaultCatalog() {
    if (!activeAlias || creatingCatalog || busy) return;
    setCreatingCatalog(true);
    setFormError(null);
    setError(null);
    try {
      const created = await createDefaultCodexCatalog(activeAlias);
      await queryClient.invalidateQueries({ queryKey: queryKeys.agentConfig.catalogProfiles('codex') });
      profileManuallyChanged.current = true;
      setProfileId(created.id);
      toast.success(`已生成并选中默认模型目录「${created.name}」`);
    } catch (err) {
      setError(err);
    } finally {
      setCreatingCatalog(false);
    }
  }

  const missingRequirements: string[] = [];
  if (!retryRequest) {
    if (candidateQuery.isSuccess && !candidate) missingRequirements.push('管理员登记常驻运行组合');
    if (!name.trim()) missingRequirements.push('填写环境名称');
    if (residentAgentsQuery.isSuccess && !agentsSelectionValid) missingRequirements.push('至少选择一个可用 Agent');
    if (candidate && agents.some((agent) => !candidate.agents[agent])) {
      missingRequirements.push('调整所选 Agent（当前运行组合未包含）');
    }
    if (hasCodex) {
      if (upstreamsQuery.isSuccess && !activeAlias) missingRequirements.push('模型网关启用 Responses 上游');
      else if (activeAlias && profilesQuery.isSuccess && !validProfile) missingRequirements.push('选择或生成 Codex 模型目录');
    }
    if (needsOmp && !ompConfigId) missingRequirements.push('选择 OMP 配置');
    if (githubConfigs.isSuccess && !validGitHub) missingRequirements.push('完成 GitHub 授权');
    if (candidate && candidate.ghVersion !== '2.97.0') missingRequirements.push('更新至支持 GitHub 的运行组合');
    if (
      Boolean(larkConfigId) &&
      (larkConfigs.isError ||
        !larkOptions.some((config) => config.id === larkConfigId) ||
        (candidate && candidate.larkVersion !== '1.0.99'))
    ) {
      missingRequirements.push('核对所选 Lark 应用配置');
    }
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
    if (!agentsMetadataReady) return setFormError('无法加载受支持的 Agent 清单，请稍后重试。');
    if (agents.length === 0) return setFormError('至少选择一个 Agent。');
    if (!agentsSelectionValid) return setFormError('所选 Agent 不在当前受支持清单内。');
    if (needsOmp && ompConfigId === '') return setFormError('选择 OMP 时必须指定一份 OMP 配置。');
    if (hasCodex && (!validProfile || upstreamsQuery.isError || profilesQuery.isError))
      return setFormError('请选择当前 Responses 上游对应的 Codex 模型目录。');
    if (!validGitHub || githubConfigs.isError || candidate?.ghVersion !== '2.97.0')
      return setFormError('请选择已完成授权的 GitHub 配置，并使用支持 gh 的运行组合。');
    if (
      larkConfigId &&
      (larkConfigs.isError ||
        !larkOptions.some((config) => config.id === larkConfigId) ||
        candidate?.larkVersion !== '1.0.99')
    )
      return setFormError('请选择已保存凭据的 Lark 配置，并使用支持 Lark 的运行组合。');
    if (!candidate || agents.some((agent) => !candidate.agents[agent]))
      return setFormError('当前运行组合未包含所选 Agent。');

    const resources: Record<string, unknown> = {
      requests: { cpu: resourceSpec.reqCpu.trim(), memory: resourceSpec.reqMem.trim() },
      limits: { cpu: resourceSpec.limCpu.trim(), memory: resourceSpec.limMem.trim() },
    };
    const missing = missingResourceFields(resources);
    if (missing.length > 0) return setFormError(`计算资源缺少：${missing.join('、')}。`);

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
    const instructionIds = instructionCapableAgents.flatMap((agent) => instructions[agent] || []);
    void send(request, { instructionIds, skillTemplateId });
  }

  async function send(
    request: Schemas['CreateContainerRequest'],
    initial?: { instructionIds: string[]; skillTemplateId: string },
  ) {
    busyRef.current = true;
    setBusy(true);
    try {
      if (initial && (initial.instructionIds.length || initial.skillTemplateId)) {
        try {
          const [instructionSnapshots, skillSnapshot] = await Promise.all([
            Promise.all(initial.instructionIds.map(snapshotInitialInstruction)),
            initial.skillTemplateId
              ? readJson<Schemas['SkillsPreview']>(
                  await authedFetch(`/v1/skill-templates/${encodeURIComponent(initial.skillTemplateId)}/preview`, {
                    method: 'POST',
                  }),
                )
              : undefined,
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
      void queryClient.invalidateQueries({ queryKey: queryKeys.environments.all() });
      void queryClient.invalidateQueries({ queryKey: queryKeys.environments.injectionTargets() });
      void queryClient.prefetchQuery({
        queryKey: queryKeys.environments.detail(result.containerId),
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
    <PageShell width="narrow" className="env-create">
      <PageHeader
        title="新建环境"
        subtitle="选择 Agent 并确认前置配置，创建完成后可直接用 Paseo Desktop 连接开发。"
        backTo="/environments"
        backLabel="环境"
      />

      <ErrorBanner error={error} />
      <ErrorBanner error={residentAgentsQuery.error} />
      {candidateQuery.isSuccess && candidate === null ? (
        <FeedbackBanner tone="warning">
          <span>
            尚未登记运行组合。{' '}
            <Link to="/runtime-assets" style={{ textDecoration: 'underline', fontWeight: 'var(--weight-medium)' }}>
              前往运行资产
            </Link>
          </span>
        </FeedbackBanner>
      ) : (
        <ErrorBanner error={candidateQuery.error} />
      )}
      {retryRequest ? (
        <FeedbackBanner tone="warning">上次提交结果未知，将使用原内容和操作键重试。</FeedbackBanner>
      ) : null}

      <section className="card stack">
        {retryRequest ? (
          <div className="kv-grid" aria-label="原创建请求">
            <Field label="环境名称">
              <strong>{retryRequest.name}</strong>
            </Field>
            <Field label="Agent">
              <span>
                {[...(retryRequest.agents ?? []), ...(retryRequest.customEnabled ? ['Custom'] : [])].join(' · ')}
              </span>
            </Field>
          </div>
        ) : (
          <fieldset className="stack" style={{ border: 0, padding: 0, margin: 0, minWidth: 0 }} disabled={busy}>
            <FormField
              label={
                <>
                  名称 <span className="required-mark" aria-hidden="true">*</span>
                </>
              }
              htmlFor="env-create-name"
            >
              <input
                id="env-create-name"
                value={name}
                placeholder="例如 dev-workspace"
                onChange={(event) => {
                  setName(event.target.value);
                  setFormError(null);
                }}
                autoComplete="off"
                maxLength={256}
                required
              />
            </FormField>

            <div className="form-field">
              <div className="form-label-row">
                <span>
                  Agent <span className="required-mark" aria-hidden="true">*</span>
                </span>
              </div>
              <div className="agent-option-grid">
                {residentAgentsQuery.isPending ? (
                  <span className="muted small">正在加载可选 Agent…</span>
                ) : residentAgentsQuery.isError ? (
                  <span className="form-error">可选 Agent 清单加载失败，无法确认有效选集。</span>
                ) : (
                  availableAgents.map((entry) => {
                    const selected = agents.includes(entry.id);
                    const meta = AGENT_DESCRIPTIONS[entry.id];
                    return (
                      <label
                        key={entry.id}
                        className={`selection-card env-agent-option${selected ? ' selected' : ''}${busy ? ' disabled' : ''}`}
                      >
                        <input
                          type="checkbox"
                          checked={selected}
                          disabled={busy}
                          onChange={(event) => toggleAgent(entry.id, event.target.checked)}
                        />
                        <span className="env-agent-option-body">
                          <span className="env-agent-option-title">
                            <strong>{entry.displayName}</strong>
                            {meta?.badge ? <span className="chip">{meta.badge}</span> : null}
                          </span>
                          {meta?.desc ? <span className="muted small">{meta.desc}</span> : null}
                        </span>
                      </label>
                    );
                  })
                )}
                {agentsMetadataReady ? (
                  <label
                    className={`selection-card env-agent-option${needsOmp && customEnabled ? ' selected' : ''}${!needsOmp || busy || !!retryRequest ? ' disabled' : ''}`}
                    title={!needsOmp ? '需要先选择 OMP' : undefined}
                  >
                    <input
                      type="checkbox"
                      checked={needsOmp && customEnabled}
                      disabled={!needsOmp || busy || !!retryRequest}
                      onChange={(event) => {
                        setCustomEnabled(event.target.checked);
                      }}
                    />
                    <span className="env-agent-option-body">
                      <span className="env-agent-option-title">
                        <strong>Custom</strong>
                      </span>
                      <span className="muted small">
                        {needsOmp ? '启用自定义 Agent 与自动化运行能力。' : '启用自定义 Agent（需先勾选 OMP）。'}
                      </span>
                    </span>
                  </label>
                ) : null}
              </div>
              {candidate && agents.some((a) => !candidate.agents[a]) ? (
                <span className="form-error">
                  当前运行组合未包含 {agents.filter((a) => !candidate.agents[a]).join('、')}。
                </span>
              ) : null}
            </div>

            {needsOmp ? (
              <FormField
                label={
                  <>
                    OMP 配置 <span className="required-mark" aria-hidden="true">*</span>
                  </>
                }
                action={
                  <Link className="btn btn-ghost btn-small" to="/agent-config/omp">
                    管理配置
                  </Link>
                }
              >
                <SelectMenu
                  ariaLabel="选择 OMP 配置"
                  value={ompConfigId}
                  onChange={(value) => {
                    ompManuallyChanged.current = true;
                    setOmpConfigId(value);
                    setFormError(null);
                  }}
                  disabled={busy || !ompConfigs.length}
                  placeholder={
                    ompQuery.isPending ? '读取中…' : ompQuery.isError ? '读取失败' : ompConfigs.length ? '选择配置' : '暂无配置'
                  }
                  options={ompConfigs.map((config) => ({
                    value: config.id,
                    label: config.name,
                    note: `v${config.version}`,
                  }))}
                />
                <ErrorBanner error={ompQuery.error} />
              </FormField>
            ) : null}

            {hasCodex ? (
              <FormField
                label={
                  <>
                    Codex 模型目录 <span className="required-mark" aria-hidden="true">*</span>
                  </>
                }
                action={
                  <Link className="btn btn-ghost btn-small" to="/agent-config/codex">
                    管理配置
                  </Link>
                }
              >
                <SelectMenu
                  ariaLabel="Codex 模型目录"
                  value={profileId}
                  onChange={(value) => {
                    profileManuallyChanged.current = true;
                    setProfileId(value);
                  }}
                  disabled={
                    busy ||
                    profilesQuery.isPending ||
                    profilesQuery.isError ||
                    upstreamsQuery.isPending ||
                    upstreamsQuery.isError ||
                    !activeAlias
                  }
                  placeholder={profilesQuery.isPending || upstreamsQuery.isPending ? '读取中…' : '选择模型目录'}
                  options={profiles.map((profile) => ({
                    value: profile.id,
                    label: profile.name,
                  }))}
                />
                <ErrorBanner error={profilesQuery.error ?? upstreamsQuery.error} />
                {upstreamsQuery.isSuccess && !activeAlias ? (
                  <span className="form-error" role="alert">
                    模型网关尚未启用 Responses 上游，请联系管理员先在「模型网关」配置上游。
                  </span>
                ) : null}
                {activeAlias && profilesQuery.isSuccess && !profiles.length ? (
                  <div className="env-inline-helper">
                    <span className="muted small">
                      还没有与当前上游 <code className="mono">{activeAlias}</code> 匹配的 Codex 模型目录，可直接一键生成并自动选中。
                    </span>
                    <button
                      type="button"
                      className="btn btn-small"
                      disabled={busy || creatingCatalog}
                      onClick={() => void onCreateDefaultCatalog()}
                    >
                      {creatingCatalog ? <Icon name="spinner" size={13} className="spin" /> : <Icon name="plus" size={13} />}
                      {creatingCatalog ? '生成中…' : '一键生成默认目录'}
                    </button>
                  </div>
                ) : null}
              </FormField>
            ) : null}

            <FormField
              label={
                <>
                  GitHub 授权 <span className="required-mark" aria-hidden="true">*</span>
                </>
              }
              action={
                <Link className="btn btn-ghost btn-small" to="/external-cli">
                  管理配置
                </Link>
              }
            >
              {githubOptions[0] ? (
                <div className="row">
                  <strong style={{ fontWeight: 'var(--weight-medium)' }} title="GitHub 配置名称">
                    {githubOptions[0].name}
                  </strong>
                  <span className="muted" aria-hidden="true">
                    ·
                  </span>
                  <span className="badge mono" title="GitHub 账号">
                    @{githubOptions[0].login}
                  </span>
                </div>
              ) : githubConfigs.isPending ? (
                <span className="muted small" role="status">
                  正在读取 GitHub 授权…
                </span>
              ) : githubConfigs.isSuccess ? (
                <div className="env-inline-helper is-warn">
                  <span className="small">
                    创建环境前需完成 GitHub 账号授权（用于容器内克隆仓库与提 PR），可在此直接完成，不会丢失已填内容。
                  </span>
                  <button
                    type="button"
                    className="btn btn-small"
                    disabled={busy}
                    onClick={() => setAuthorizingGitHub(true)}
                  >
                    <Icon name="external" size={13} /> 立即授权 GitHub
                  </button>
                </div>
              ) : null}
              <ErrorBanner error={githubConfigs.error} />
              {candidate && candidate.ghVersion !== '2.97.0' ? (
                <span className="form-error" role="alert">
                  当前运行组合不支持 GitHub 授权。
                </span>
              ) : null}
            </FormField>

            <div className="disclosure" data-open={showMore ? 'true' : 'false'}>
              <button
                type="button"
                className="disclosure-trigger"
                onClick={() => setShowMore((value) => !value)}
                aria-expanded={showMore}
              >
                <span>{showMore ? '收起资源与配置' : '资源与高级配置'}</span>
                <Icon name="chevron-down" size={14} className="disclosure-chevron" />
              </button>
              {showMore ? (
                <div className="disclosure-content stack">
                  <FormField
                    label="Lark 应用"
                    action={
                      <Link className="btn btn-ghost btn-small" to="/external-cli">
                        管理配置
                      </Link>
                    }
                  >
                    <SelectMenu
                      ariaLabel="Lark 应用"
                      value={larkConfigId}
                      onChange={(value) => {
                        setLarkConfigId(value);
                      }}
                      disabled={busy}
                      options={[
                        { value: '', label: '不注入', triggerLabel: larkConfigs.isPending ? '读取中…' : undefined },
                        ...larkOptions.map((config) => ({ value: config.id, label: config.name, note: config.appId })),
                      ]}
                    />
                    {larkConfigs.isError ? (
                      <div className="row">
                        <ErrorBanner error={larkConfigs.error} />
                        <button type="button" className="btn btn-small" onClick={() => void larkConfigs.refetch()}>
                          重试
                        </button>
                      </div>
                    ) : null}
                    {larkConfigId && candidate && candidate.larkVersion !== '1.0.99' ? (
                      <span className="form-error" role="alert">
                        当前运行组合不支持 Lark。
                      </span>
                    ) : null}
                  </FormField>

                  <FormField label="Skill 模板">
                    <SelectMenu
                      ariaLabel="Skill 模板"
                      value={skillTemplateId}
                      onChange={(value) => {
                        setSkillTemplateId(value);
                      }}
                      disabled={busy || skillTemplates.isPending || skillTemplates.isError}
                      options={[
                        {
                          value: '',
                          label: '不注入',
                          triggerLabel: skillTemplates.isPending ? '读取中…' : undefined,
                        },
                        ...(skillTemplates.data?.items ?? []).map((template) => ({
                          value: template.id,
                          label: template.name,
                        })),
                      ]}
                    />
                    <ErrorBanner error={skillTemplates.error} />
                  </FormField>

                  {instructionCapableAgents.length > 0 ? (
                    <InitialInstructions
                      agents={instructionCapableAgents}
                      value={instructions}
                      disabled={busy}
                      onChange={(agent, id) => {
                        setInstructions((current) => ({ ...current, [agent]: id }));
                      }}
                    />
                  ) : null}

                  <FormField
                    label={
                      <>
                        计算资源 <span className="required-mark" aria-hidden="true">*</span>
                      </>
                    }
                  >
                    <div className="preset-grid" role="group" aria-label="计算资源预设">
                      {RESOURCE_PRESETS.map((preset) => {
                        const selected = activePreset === preset.id;
                        return (
                          <button
                            key={preset.id}
                            type="button"
                            className={`preset-card${selected ? ' active' : ''}`}
                            aria-pressed={selected}
                            disabled={busy}
                            onClick={() => {
                              setResourceSpec(preset.values);
                              setFormError(null);
                            }}
                          >
                            <strong>{preset.title}</strong>
                            <span>{preset.spec}</span>
                          </button>
                        );
                      })}
                    </div>
                    <Disclosure variant="inline" title="自定义 CPU 与内存">
                      <div className="env-two-col">
                        <FormField label="CPU 预留">
                          <input
                            className="input mono"
                            aria-label="CPU 预留"
                            placeholder="250m"
                            value={resourceSpec.reqCpu}
                            onChange={(event) => {
                              setResourceSpec((current) => ({ ...current, reqCpu: event.target.value }));
                              setFormError(null);
                            }}
                          />
                        </FormField>
                        <FormField label="内存预留">
                          <input
                            className="input mono"
                            aria-label="内存预留"
                            placeholder="512Mi"
                            value={resourceSpec.reqMem}
                            onChange={(event) => {
                              setResourceSpec((current) => ({ ...current, reqMem: event.target.value }));
                              setFormError(null);
                            }}
                          />
                        </FormField>
                        <FormField label="CPU 上限">
                          <input
                            className="input mono"
                            aria-label="CPU 上限"
                            placeholder="2"
                            value={resourceSpec.limCpu}
                            onChange={(event) => {
                              setResourceSpec((current) => ({ ...current, limCpu: event.target.value }));
                              setFormError(null);
                            }}
                          />
                        </FormField>
                        <FormField label="内存上限">
                          <input
                            className="input mono"
                            aria-label="内存上限"
                            placeholder="4Gi"
                            value={resourceSpec.limMem}
                            onChange={(event) => {
                              setResourceSpec((current) => ({ ...current, limMem: event.target.value }));
                              setFormError(null);
                            }}
                          />
                        </FormField>
                      </div>
                    </Disclosure>
                  </FormField>
                </div>
              ) : null}
            </div>
          </fieldset>
        )}

        {formError !== null ? (
          <div className="form-error" role="alert">
            {formError}
          </div>
        ) : null}

        <div className="env-submit-bar">
          <button
            type="button"
            className="btn btn-primary"
            onClick={submit}
            disabled={
              busy ||
              (!retryRequest &&
                (!name.trim() ||
                  !candidate ||
                  candidate.ghVersion !== '2.97.0' ||
                  !validGitHub ||
                  githubConfigs.isError ||
                  (Boolean(larkConfigId) &&
                    (larkConfigs.isError ||
                      !larkOptions.some((config) => config.id === larkConfigId) ||
                      candidate.larkVersion !== '1.0.99')) ||
                  (hasCodex && (!validProfile || upstreamsQuery.isError || profilesQuery.isError)) ||
                  !agentsSelectionValid ||
                  agents.some((agent) => !candidate.agents[agent]) ||
                  (needsOmp && !ompConfigId)))
            }
          >
            <Icon name={busy ? 'refresh' : 'plus'} size={14} className={busy ? 'spin' : undefined} />
            {busy ? '提交中…' : retryRequest ? '重试同一请求' : '创建环境'}
          </button>
          {busy ? (
            <span className="muted small" role="status">
              等待控制面受理；受理后将打开环境详情。
            </span>
          ) : !retryRequest && missingRequirements.length > 0 ? (
            <span className="muted small env-missing-hint" role="status">
              还差 {missingRequirements.length} 项即可创建：{missingRequirements.join('、')}
            </span>
          ) : null}
        </div>
      </section>
      {authorizingGitHub ? (
        <GitHubAuthorizationDialog
          target={pendingGitHub ?? 'new'}
          defaultName="默认 GitHub"
          onClose={() => {
            setAuthorizingGitHub(false);
            void queryClient.invalidateQueries({ queryKey: ['github-configs'] });
          }}
        />
      ) : null}
    </PageShell>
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
